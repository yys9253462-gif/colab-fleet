import os
import re
import shutil
import sys
import threading
import time
from pathlib import Path

EXCLUDE_TOKEN_RE = re.compile(r"(?:^|[/_.-])(?:patch|draft|lora|adapter|mtp|dspark|eagle|mmproj)(?:$|[/_.-])", re.IGNORECASE)
SHARD_RE = re.compile(r"^(?P<base>.+)-(?P<idx>\d{5})-of-(?P<total>\d{5})\.gguf$", re.IGNORECASE)
MAIN_WEIGHT_MIN_BYTES = 2 * 1024 * 1024 * 1024
TINY_PATCH_MAX_BYTES = 100 * 1024 * 1024
FALLBACK_ORDER = (
    "Q4_K_M", "Q4_K_S", "IQ4_XS", "Q5_K_M", "Q3_K_M", "IQ3_S",
    "Q2_K", "IQ2_XXS", "UD-IQ1_M", "UD-IQ1_S", "IQ1_S", "IQ1_M", "Q6_K", "Q8_0",
)

def is_excluded(rel_path):
    low = rel_path.lower()
    if not low.endswith(".gguf"):
        return True
    if any(t in low for t in ("mmproj", "imatrix", ".key", "projector", "vocab", "-lora")):
        return True
    return bool(EXCLUDE_TOKEN_RE.search(low))

def match_quant(text, tag, strict=True):
    ct = (tag or "").strip().lower()
    if not ct:
        return False
    low = (text or "").lower()
    if strict:
        return bool(re.search(r"(?:^|[^a-z0-9])" + re.escape(ct) + r"(?:$|[^a-z0-9])", low))
    return ct in low

def select_gguf_files(repo_files, preferred_quant="", file_sizes=None):
    clean = []
    for raw in repo_files:
        norm = str(raw or "").strip().replace("\\", "/")
        if not norm or norm.startswith("/") or ".." in norm.split("/"):
            continue
        if not is_excluded(norm):
            clean.append(norm)
    if not clean:
        return "", [], ""
    buckets = {}
    groups = []
    for p in sorted(set(clean)):
        m = SHARD_RE.fullmatch(p)
        if m:
            base = m.group("base")
            idx = int(m.group("idx"))
            total = int(m.group("total"))
            b = buckets.setdefault(base.lower(), {"base": base, "total": total, "shards": {}})
            b["shards"][idx] = p
            b["total"] = max(int(b["total"]), total)
        else:
            sz = int((file_sizes or {}).get(p, 0) or 0)
            groups.append({"group_key": p[:-5], "entry_file": p, "files": [p], "is_complete": True, "is_sharded": False, "total_bytes": sz})
    for b in buckets.values():
        sm = b["shards"]
        idxs = sorted(sm.keys())
        files = [sm[i] for i in idxs]
        tot = int(b["total"])
        has1 = 1 in sm
        comp = has1 and len(files) == tot and idxs == list(range(1, tot + 1))
        sz = sum(int((file_sizes or {}).get(fp, 0) or 0) for fp in files)
        groups.append({"group_key": b["base"], "entry_file": sm[1] if has1 else files[0], "files": files, "is_complete": comp, "is_sharded": True, "total_bytes": sz})
    if file_sizes and any(int(g["total_bytes"]) >= MAIN_WEIGHT_MIN_BYTES for g in groups):
        f_groups = [g for g in groups if g["is_sharded"] or int(g["total_bytes"]) == 0 or int(g["total_bytes"]) >= TINY_PATCH_MAX_BYTES]
        if f_groups:
            groups = f_groups
    complete = [g for g in groups if g["is_complete"]]
    pool = complete if complete else groups
    pool.sort(key=lambda g: (len(g["entry_file"]), g["entry_file"].lower()))
    def pick(tag):
        s_hits = [g for g in pool if match_quant(g["group_key"], tag, True)]
        if s_hits:
            return s_hits[0]
        l_hits = [g for g in pool if match_quant(g["group_key"], tag, False)]
        return l_hits[0] if l_hits else None
    pref = (preferred_quant or "").strip()
    if pref:
        h = pick(pref)
        if h:
            return h["entry_file"], list(h["files"]), pref
    for fb in FALLBACK_ORDER:
        h = pick(fb)
        if h:
            lbl = f"{fb}（仓库无 {pref}，已自动回退）" if pref else fb
            return h["entry_file"], list(h["files"]), lbl
    c = pool[0]
    lbl = f"默认可用主权重（仓库无 {pref}，已自动回退）" if pref else "默认可用主权重"
    return c["entry_file"], list(c["files"]), lbl

def dir_bytes(root_path):
    total = 0
    try:
        for dp, _dn, fns in os.walk(str(root_path)):
            for fn in fns:
                fp = os.path.join(dp, fn)
                try:
                    if not os.path.islink(fp):
                        total += os.path.getsize(fp)
                except OSError:
                    pass
    except OSError:
        pass
    return total

def fmt_progress(dl, tot, spd):
    spd_mb = max(0.0, float(spd or 0.0)) / (1024 * 1024)
    if tot > 0:
        shown = min(dl, tot)
        pct = min(100.0, (shown / tot) * 100.0)
        if spd > 1024 and shown < tot:
            eta = int((tot - shown) / spd)
            eta_s = f"{eta // 60} 分 {eta % 60} 秒" if eta >= 60 else f"{eta} 秒"
        elif shown >= tot:
            eta_s = "即将完成"
        else:
            eta_s = "计算中"
        return f"[下载进度] 已下载 {shown / (1024 ** 3):.2f} / {tot / (1024 ** 3):.2f} GB ({pct:.1f}%) ｜ 实时速率 {spd_mb:.1f} MB/s ｜ 预计剩余 {eta_s} (downloading)"
    return f"[下载进度] 已下载 {dl / (1024 ** 3):.2f} GB ｜ 实时速率 {spd_mb:.1f} MB/s (downloading)"

def active_protected_dirs(cache_root, path_glob):
    """扫描当前运行目录与历史 /tmp 中登记的活跃模型路径文件，避免共存下载清理误删在跑模型目录。"""
    protected = set()
    root_resolved = Path(cache_root).resolve()
    search_dirs = []
    run_dir = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
    if run_dir:
        search_dirs.append(Path(run_dir))
    home = (os.environ.get("HOME") or "").strip().rstrip("/")
    if home and home != "/tmp" and not os.path.islink(home) and os.path.isdir(home):
        search_dirs.append(Path(home) / ".cache" / "colab-nexus" / "run")
    if hasattr(os, "getuid"):
        search_dirs.append(Path(f"/tmp/colab-nexus-run-{os.getuid()}"))
    search_dirs.append(Path("/tmp"))
    for sdir in search_dirs:
        try:
            if not sdir.is_dir() or sdir.is_symlink():
                continue
            for pf in sdir.glob(path_glob):
                if pf.is_symlink() or not pf.is_file():
                    continue
                raw = pf.read_text(encoding="utf-8", errors="ignore").strip()
                if not raw:
                    continue
                cand = Path(raw).resolve()
                if cand == root_resolved:
                    continue
                for cur in (cand, *cand.parents):
                    if cur.parent == root_resolved:
                        protected.add(cur)
                        break
        except OSError:
            continue
    return protected


def main():
    repo_id = (os.environ.get("NEXUS_GGUF_REPO") or "").strip()
    quant_tag = (os.environ.get("NEXUS_GGUF_QUANT") or "").strip()
    path_file = (os.environ.get("NEXUS_GGUF_PATH_FILE") or "").strip()
    cache_root = (os.environ.get("NEXUS_GGUF_CACHE_DIR") or "/tmp/nexus_gguf_models").strip()
    if not repo_id or not path_file:
        raise ValueError("缺少必要的 GGUF 仓库或输出路径环境变量")

    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "gguf_model"
    target_dir = Path(cache_root) / safe_slug
    if safe_slug in (".", "..") or target_dir.is_symlink():
        raise ValueError("模型缓存目录不合法")
    try:
        import hf_transfer  # noqa: F401
    except Exception:
        os.environ["HF_HUB_ENABLE_HF_TRANSFER"] = "0"

    from huggingface_hub import HfApi, snapshot_download

    print(f"[星穹GGUF] 正在检索仓库 {repo_id} 的完整文件树与精确大小...", flush=True)
    api = HfApi()
    size_map = {}
    repo_files = []
    try:
        info = api.repo_info(repo_id=repo_id, files_metadata=True)
        for sib in (getattr(info, "siblings", None) or []):
            rf = getattr(sib, "rfilename", None)
            if rf:
                repo_files.append(str(rf))
                sz = getattr(sib, "size", None)
                if sz is None and getattr(sib, "lfs", None):
                    lfs_obj = getattr(sib, "lfs")
                    sz = lfs_obj.get("size") if isinstance(lfs_obj, dict) else getattr(lfs_obj, "size", 0)
                size_map[str(rf)] = int(sz or 0)
    except Exception:
        repo_files = []
    if not repo_files:
        repo_files = list(api.list_repo_files(repo_id=repo_id))

    entry_file, selected_files, label = select_gguf_files(repo_files, quant_tag, file_sizes=size_map or None)
    if not entry_file or not selected_files:
        raise ValueError(f"仓库 {repo_id} 未找到任何可用的主模型 .gguf 权重文件（已自动过滤 mmproj/patch/draft/lora/.key）")

    target_dir.mkdir(parents=True, exist_ok=True)

    existing_bytes = sum(
        (target_dir / f).stat().st_size
        for f in selected_files
        if (target_dir / f).is_file() and not (target_dir / f).is_symlink()
    )
    total_bytes = sum(int(size_map.get(f, 0) or 0) for f in selected_files)
    remain_needed = max(0, total_bytes - existing_bytes)
    free_bytes = shutil.disk_usage(str(target_dir)).free
    if remain_needed > 0 and free_bytes < int(remain_needed * 1.05):
        # 空间不足时先按最久未使用顺序清理其他未在用模型的缓存目录（当前模型与共存运行中模型绝不删除），清够为止。
        protected = active_protected_dirs(cache_root, "nexus_gguf_path_*.txt")
        protected.add(target_dir.resolve())
        others = []
        for d in Path(cache_root).iterdir():
            if d.is_dir() and not d.is_symlink() and d.resolve() not in protected:
                try:
                    others.append((d.stat().st_mtime, d))
                except OSError:
                    pass
        for _mt, d in sorted(others):
            if free_bytes >= int(remain_needed * 1.05):
                break
            print(f"[GGUF 下载] 磁盘不足，清理最久未用的模型缓存：{d.name}", flush=True)
            shutil.rmtree(d, ignore_errors=True)
            free_bytes = shutil.disk_usage(str(target_dir)).free
    if remain_needed > 0 and free_bytes < int(remain_needed * 1.05):
        req_gb = remain_needed / (1024 ** 3)
        need_gb = (remain_needed * 1.05) / (1024 ** 3)
        free_gb = free_bytes / (1024 ** 3)
        raise RuntimeError(
            f"磁盘空间不足拦截：目标权重需约 {req_gb:.2f} GB（含 5% 冗余需 {need_gb:.2f} GB），"
            f"但当前云卡仅剩 {free_gb:.2f} GB，已提前中止避免白等爆盘；请改选体积更小的量化档位或清理旧缓存后重试。"
        )

    tot_gb_note = f"，总大小 {total_bytes / (1024 ** 3):.2f} GB，云卡剩盘 {free_bytes / (1024 ** 3):.2f} GB" if total_bytes > 0 else ""
    print(
        f"[星穹GGUF] 已选定档位 {label}（共 {len(selected_files)} 个文件，入口 {entry_file}{tot_gb_note}），"
        f"正在下载模型权重 (downloading .gguf)...",
        flush=True,
    )

    stop_evt = threading.Event()
    def _monitor():
        last_b = dir_bytes(target_dir)
        last_t = time.monotonic()
        while not stop_evt.wait(3.0):
            cur_b = dir_bytes(target_dir)
            cur_t = time.monotonic()
            dt = max(0.1, cur_t - last_t)
            spd = max(0.0, (cur_b - last_b) / dt)
            print(fmt_progress(cur_b, total_bytes, spd), flush=True)
            last_b, last_t = cur_b, cur_t

    mon_thread = threading.Thread(target=_monitor, daemon=True)
    mon_thread.start()
    try:
        snapshot_download(
            repo_id=repo_id,
            allow_patterns=selected_files,
            local_dir=str(target_dir),
            max_workers=8,
        )
    finally:
        stop_evt.set()
        mon_thread.join(timeout=1.0)

    local_entry = (target_dir / entry_file).resolve()
    if not local_entry.is_file():
        raise RuntimeError(f"模型权重下载完成后未找到预期入口文件: {local_entry}")
    pf = Path(path_file)
    if pf.is_symlink():
        pf.unlink()
    pf.write_text(str(local_entry), encoding="utf-8")
    print(f"[星穹GGUF] 权重下载就绪（{dir_bytes(target_dir) / (1024 ** 3):.2f} GB）：{local_entry}", flush=True)

if __name__ == "__main__":
    main()
