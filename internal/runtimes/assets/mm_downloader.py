import fnmatch
import os
import re
import shutil
import sys
import threading
import time
from pathlib import Path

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

def is_ignored(rel_path, patterns):
    clean_rel = str(rel_path or "").lstrip("./")
    for pat in patterns:
        if not pat:
            continue
        has_glob = any(ch in pat for ch in ("*", "?", "["))
        if "/" not in pat and not has_glob:
            if clean_rel == pat:
                return True
        else:
            if fnmatch.fnmatch(clean_rel, pat):
                return True
            if "/" not in pat and fnmatch.fnmatch(os.path.basename(clean_rel), pat):
                return True
    return False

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
    repo_id = (os.environ.get("NEXUS_MM_REPO") or "").strip()
    path_file = (os.environ.get("NEXUS_MM_PATH_FILE") or "").strip()
    cache_root = (os.environ.get("NEXUS_MM_CACHE_DIR") or "/tmp/nexus_mm_models").strip()
    raw_ignore = (os.environ.get("NEXUS_MM_IGNORE_PATTERNS") or "").strip()
    ignore_patterns = [p.strip() for p in raw_ignore.split(",") if p.strip()]
    prefer_fp16 = (os.environ.get("NEXUS_MM_PREFER_FP16_VARIANT") or "0").strip().lower() in {"1", "true", "yes"}
    if not repo_id or not path_file:
        raise ValueError("缺少必要的多模态仓库或输出路径环境变量")

    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "mm_model"
    target_dir = Path(cache_root) / safe_slug
    if safe_slug in (".", "..") or target_dir.is_symlink():
        raise ValueError("模型缓存目录不合法")
    try:
        import hf_transfer  # noqa: F401
    except Exception:
        os.environ["HF_HUB_ENABLE_HF_TRANSFER"] = "0"

    from huggingface_hub import HfApi, snapshot_download

    print(f"[星穹多模态] 正在检索仓库 {repo_id} 文件元数据与磁盘水位...", flush=True)
    api = HfApi()
    total_bytes = 0
    file_count = 0
    wanted_sizes = {}
    try:
        info = api.repo_info(repo_id=repo_id, files_metadata=True)
        siblings = list(getattr(info, "siblings", None) or [])
        if prefer_fp16 and siblings:
            # 当仓库组件子目录完整提供 .fp16.safetensors 时，自动跳过同组件全精度 .safetensors 副本，减半盘占与内存峰值
            all_rfs = {str(getattr(s, "rfilename", "") or "") for s in siblings}
            paired_fp32 = []
            for rf in sorted(all_rfs):
                if "/" not in rf or not rf.endswith(".fp16.safetensors"):
                    continue
                if is_ignored(rf, ignore_patterns):
                    continue
                fp32_sibling = rf[:-len(".fp16.safetensors")] + ".safetensors"
                if fp32_sibling in all_rfs and fp32_sibling not in ignore_patterns:
                    paired_fp32.append(fp32_sibling)
            if paired_fp32:
                ignore_patterns.extend(paired_fp32)
                print(
                    f"[星穹多模态] 检测到 {len(paired_fp32)} 组半精度 fp16 变体权重，已自动跳过同组件全精度副本以降低盘占与内存峰值",
                    flush=True,
                )
        for sib in siblings:
            rf = str(getattr(sib, "rfilename", "") or "")
            if not rf or is_ignored(rf, ignore_patterns):
                continue
            sz = getattr(sib, "size", None)
            if sz is None and getattr(sib, "lfs", None):
                lfs_obj = getattr(sib, "lfs")
                sz = lfs_obj.get("size") if isinstance(lfs_obj, dict) else getattr(lfs_obj, "size", 0)
            total_bytes += int(sz or 0)
            file_count += 1
            wanted_sizes[rf] = int(sz or 0)
    except Exception:
        total_bytes = 0

    target_dir.mkdir(parents=True, exist_ok=True)

    # 只按本次需要且已完整落盘的文件计算已有体积：被忽略的文件与 .cache 里的半截下载不能抵扣剩余需求。
    if wanted_sizes:
        existing_bytes = 0
        for rf, sz in wanted_sizes.items():
            fp = target_dir / rf
            try:
                if fp.is_file() and not fp.is_symlink() and (sz <= 0 or fp.stat().st_size == sz):
                    existing_bytes += fp.stat().st_size
            except OSError:
                pass
    else:
        existing_bytes = dir_bytes(target_dir)
    remain_needed = max(0, total_bytes - existing_bytes)
    free_bytes = shutil.disk_usage(str(target_dir)).free
    if remain_needed > 0 and free_bytes < int(remain_needed * 1.05):
        # 空间不足时先按最久未使用顺序清理其他未在用模型的缓存目录（当前模型与共存运行中模型绝不删除），清够为止。
        protected = active_protected_dirs(cache_root, "nexus_mm_path_*.txt")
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
            print(f"[星穹多模态] 磁盘不足，清理最久未用的模型缓存：{d.name}", flush=True)
            shutil.rmtree(d, ignore_errors=True)
            free_bytes = shutil.disk_usage(str(target_dir)).free
    if remain_needed > 0 and free_bytes < int(remain_needed * 1.05):
        req_gb = remain_needed / (1024 ** 3)
        need_gb = (remain_needed * 1.05) / (1024 ** 3)
        free_gb = free_bytes / (1024 ** 3)
        raise RuntimeError(
            f"磁盘空间不足拦截：目标权重需约 {req_gb:.2f} GB（含 5% 冗余需 {need_gb:.2f} GB），"
            f"但当前云卡仅剩 {free_gb:.2f} GB，已提前中止避免白等爆盘；请改选体积更小的模型或清理旧缓存后重试。"
        )

    tot_note = f"总大小 {total_bytes / (1024 ** 3):.2f} GB（{file_count} 个文件，剩盘 {free_bytes / (1024 ** 3):.2f} GB）" if total_bytes > 0 else "按需拉取"
    ign_note = f"，已跳过冗余文件 {','.join(ignore_patterns)}" if ignore_patterns else ""
    print(f"[星穹多模态] 正在下载模型权重：{repo_id}（{tot_note}{ign_note}）(downloading)...", flush=True)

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
        kwargs = {"repo_id": repo_id, "local_dir": str(target_dir), "max_workers": 8}
        if ignore_patterns:
            kwargs["ignore_patterns"] = ignore_patterns
        snapshot_download(**kwargs)
    except Exception as exc:
        err_l = f"{type(exc).__name__} {exc}".lower()
        if any(k in err_l for k in ("gatedrepo", "gated repo", "401", "403", "access to model")):
            raise RuntimeError(
                f"门控模型拦截：目标仓库 {repo_id} 需要访问授权，请先在 Hugging Face 同意许可并在目标节点配置有效 HF_TOKEN 后重试。"
            ) from exc
        raise
    finally:
        stop_evt.set()
        mon_thread.join(timeout=1.0)

    pf = Path(path_file)
    if pf.is_symlink():
        pf.unlink()
    pf.write_text(str(target_dir.resolve()), encoding="utf-8")
    print(f"[星穹多模态] 权重下载就绪（{dir_bytes(target_dir) / (1024 ** 3):.2f} GB）：{target_dir.resolve()}", flush=True)

if __name__ == "__main__":
    main()
