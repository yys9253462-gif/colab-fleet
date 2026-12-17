import os, re, shutil, sys, tempfile, threading, time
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
    """统计目录真实磁盘占用字节（POSIX 按 min(st_size, st_blocks*512) 避免稀疏半截文件虚算，跳过软链与锁文件）。"""
    total = 0
    try:
        for dp, _dn, fns in os.walk(str(root_path)):
            for fn in fns:
                if fn == DL_LOCK_NAME:
                    continue
                try:
                    st = os.lstat(os.path.join(dp, fn))
                    if (st.st_mode & 0o170000) == 0o100000:
                        blk = getattr(st, "st_blocks", None)
                        total += min(st.st_size, blk * 512) if blk is not None else st.st_size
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

def _has_symlink_in_chain(path):
    p = Path(path)
    for cur in (p, *p.parents):
        if cur.is_symlink():
            return True
    return False

def resolve_default_cache_dir(env=None, uid=None):
    """返回当前用户私有隔离的 0700 GGUF 模型缓存目录，避免共享 /tmp 固定目录遭跨用户劫持或误删。"""
    src = os.environ if env is None else env
    my_uid = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    h = (src.get("HOME") or "").strip()
    h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(hp) and hp.is_dir():
            if uid is not None or my_uid is None or hp.lstat().st_uid == my_uid:
                return hp / ".cache" / "colab-nexus" / "gguf_models"
    u = my_uid if my_uid is not None else 0
    if uid is not None or os.name == "posix":
        return Path(f"/tmp/colab-nexus-gguf-models-{u}")
    return Path(tempfile.gettempdir()) / f"colab-nexus-gguf-models-{u}"

def ensure_safe_cache_root(raw_path, my_uid=None, create=True):
    """全链校验缓存根目录非符号链接、属主一致且无组/他人写权限，按需以 0700 安全创建。"""
    raw = str(raw_path or "").strip()
    if not raw:
        raise ValueError("模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw
    root = Path(norm)
    if not root.is_absolute() or ".." in root.parts or norm.startswith("//") or root in (Path("/"), Path("/tmp")):
        raise ValueError("模型缓存根目录路径非法")
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink():
            raise ValueError(f"模型缓存目录链路存在非法符号链接: {anc}")
        if anc != root and anc.exists():
            st = anc.lstat()
            if uid is not None and (st.st_mode & 0o1000) == 0 and (st.st_mode & 0o002) != 0:
                raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        missing = [p for p in chain if not p.exists()]
        for d in missing:
            if d.is_symlink():
                raise ValueError(f"模型缓存目录存在非法符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix":
                os.chmod(d, 0o700)
    if root.is_symlink() or not root.is_dir():
        raise ValueError("模型缓存根目录不存在或非合法目录")
    if uid is not None:
        st = root.lstat()
        if st.st_uid != uid:
            raise ValueError("模型缓存根目录属主与当前用户不一致")
        if (st.st_mode & 0o022) != 0:
            raise ValueError("模型缓存根目录存在组或他人写权限，已安全拦截")
    return root

def _read_pid_file(pidf, my_uid):
    try:
        lst = pidf.lstat()
        if (lst.st_mode & 0o170000) != 0o100000 or (my_uid is not None and lst.st_uid != my_uid):
            return "", 0.0
        fd = os.open(str(pidf), os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0))
    except OSError:
        return "", 0.0
    try:
        st, real = os.fstat(fd), isinstance(lst, os.stat_result)
        if (st.st_mode & 0o170000) != 0o100000 or st.st_size > 64 or (real and ((my_uid is not None and st.st_uid != my_uid) or (st.st_dev, st.st_ino) != (lst.st_dev, lst.st_ino))):
            return "", 0.0
        raw = os.read(fd, 32)
    except OSError:
        return "", 0.0
    finally:
        os.close(fd)
    try:
        pid = raw.decode("ascii").strip()
    except UnicodeDecodeError:
        return "", 0.0
    if not (pid.isascii() and pid.isdigit()) or len(pid) > 7:
        return "", 0.0
    val = int(pid)
    return (str(val), st.st_mtime) if 1 < val <= 4194304 else ("", 0.0)

def _stale_path_file(pf, my_uid, proc_root="/proc"):
    """端口未监听且同端口进程已退出/僵尸/PID复用或 PID 文件无效时为停服残留；读不到监听表时保守视为在用。"""
    try:
        m, tables = re.match(r"nexus_(?:mm|gguf)_path_(\d+)\.txt$", pf.name), [Path(proc_root, "net", n) for n in ("tcp", "tcp6")]
        rows = [r.split() for t in tables if t.is_file() for r in t.read_text(encoding="ascii", errors="ignore").splitlines()[1:]]
        if not m or not any(t.is_file() for t in tables) or any(len(r) > 3 and r[3] == "0A" and r[1].upper().endswith(":%04X" % int(m.group(1))) for r in rows):
            return False
        pid, pid_mtime = _read_pid_file(pf.parent / f"nexus_port_{m.group(1)}.pid", my_uid)
        if not pid:
            return True
        pdir = Path(proc_root, pid)
        if not pdir.is_dir() or (my_uid is not None and pdir.lstat().st_uid != my_uid):
            return True
        pstat, sys_stat = pdir / "stat", Path(proc_root, "stat")
        if pstat.is_file():
            try:
                fields = pstat.read_bytes().rsplit(b")", 1)[1].split()
            except (FileNotFoundError, ProcessLookupError):
                return True
            if not fields or fields[0] in (b"Z", b"X", b"x"):
                return True
            if sys_stat.is_file() and len(fields) > 19:
                btime = next((int(ln.split()[1]) for ln in sys_stat.read_text(encoding="ascii", errors="ignore").splitlines() if ln.startswith("btime ")), 0)
                if btime > 0 and btime + int(fields[19]) / max(1, os.sysconf("SC_CLK_TCK") if hasattr(os, "sysconf") else 100) > pid_mtime + 2.0:
                    return True
        elif sys_stat.is_file():
            return True
        return False
    except (OSError, ValueError):
        return False


def active_protected_dirs(cache_root, path_glob):
    """扫描当前用户私有运行目录与历史 /tmp 中归属当前用户的活跃模型路径文件，避免误删在跑模型且防他人伪造。"""
    protected, root_path = set(), Path(cache_root)
    if _has_symlink_in_chain(root_path):
        return protected
    root_resolved, my_uid = root_path.resolve(), (os.getuid() if hasattr(os, "getuid") else None)
    search_dirs, run_dir, home = [], (os.environ.get("NEXUS_RUN_DIR") or "").strip(), (os.environ.get("HOME") or "").strip().rstrip("/")
    if run_dir:
        search_dirs.append(Path(run_dir))
    if home and home != "/tmp" and not _has_symlink_in_chain(home) and os.path.isdir(home):
        search_dirs.append(Path(home) / ".cache" / "colab-nexus" / "run")
    if my_uid is not None:
        search_dirs.append(Path(f"/tmp/colab-nexus-run-{my_uid}"))
    search_dirs.append(Path("/tmp"))
    for sdir in search_dirs:
        try:
            if _has_symlink_in_chain(sdir) or not sdir.is_dir() or (sdir != Path("/tmp") and my_uid is not None and sdir.lstat().st_uid != my_uid):
                continue
            for pf in sdir.glob(path_glob):
                if pf.is_symlink() or not pf.is_file() or (my_uid is not None and pf.lstat().st_uid != my_uid) or _stale_path_file(pf, my_uid):
                    continue
                raw = pf.read_text(encoding="utf-8", errors="ignore").strip()
                if not raw:
                    continue
                cand = Path(raw).resolve()
                if cand == root_resolved:
                    continue
                for cur in (cand, *cand.parents):
                    if cur.parent == root_resolved:
                        if not cur.is_symlink() and (my_uid is None or not cur.exists() or cur.lstat().st_uid == my_uid):
                            protected.add(cur)
                        break
        except OSError:
            continue
    return protected

LEGACY_CACHE_ROOT = "/tmp/nexus_gguf_models"

def legacy_cache_root(my_uid):
    """升级前版本的默认缓存目录。仅在未自定义缓存目录、目录存在、非符号链接且属于当前用户时返回。"""
    p = Path(LEGACY_CACHE_ROOT)
    try:
        if p.is_symlink() or not p.is_dir():
            return None
        st = p.lstat()
        return None if (my_uid is not None and (st.st_uid != my_uid or (st.st_mode & 0o002) != 0)) else p
    except OSError:
        return None


def adopt_legacy_dir(legacy_root, target_dir, my_uid):
    """新缓存目录尚无该模型时，把升级前旧目录里的同名模型整体移入，避免整份重新下载。"""
    if legacy_root is None or target_dir.exists():
        return
    old = legacy_root / target_dir.name
    try:
        if old.is_symlink() or not old.is_dir() or (my_uid is not None and old.lstat().st_uid != my_uid) or old.resolve() in active_protected_dirs(str(legacy_root), "nexus_gguf_path_*.txt"):
            return
        os.rename(old, target_dir)
        print(f"[GGUF 下载] 复用升级前的模型缓存：{old.name}", flush=True)
    except OSError:
        pass

DL_LOCK_NAME = ".nexus_download.lock"

def open_dir_lock(d, blocking):
    """打开目录内下载锁并加 fcntl.flock 独占锁；非阻塞拿不到时返回 None。无 fcntl 时抛 ImportError。"""
    import fcntl
    fd = os.open(str(Path(d) / DL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX if blocking else (fcntl.LOCK_EX | fcntl.LOCK_NB))
    except OSError:
        os.close(fd)
        if blocking:
            raise
        return None
    return fd

def reclaim_cache_dirs(candidates, need_free, free_bytes, log_prefix, free_fn=None):
    """按最久未用顺序多轮挑选可加锁且具真实物理占用的目录，确认够用再删；跳过 0 字节空壳与纯稀疏目录。"""
    remaining, any_reclaimed = sorted(candidates), False
    while free_bytes < need_free and remaining:
        picked, gain, next_rem = [], 0, []
        try:
            for idx, (_mt, d) in enumerate(remaining):
                if free_bytes + gain >= need_free:
                    next_rem.extend(remaining[idx:])
                    break
                try:
                    if d.is_symlink() or not d.is_dir():
                        continue
                    fd = open_dir_lock(d, blocking=False)
                except (OSError, ImportError):
                    continue
                if fd is None:
                    continue
                sz = dir_bytes(d)
                if sz <= 0:
                    os.close(fd)
                    continue
                picked.append((d, fd))
                gain += sz
            if not picked or free_bytes + gain < need_free:
                return any_reclaimed
            for d, _fd in picked:
                print(f"{log_prefix} 磁盘不足，清理最久未用的模型缓存：{d.name}", flush=True)
                for child in d.iterdir():
                    if child.name == DL_LOCK_NAME:
                        continue
                    if child.is_dir() and not child.is_symlink():
                        shutil.rmtree(child, ignore_errors=True)
                    else:
                        try:
                            child.unlink()
                        except OSError:
                            pass
            any_reclaimed = True
        finally:
            for _d, fd in picked:
                os.close(fd)
        if free_fn is None:
            return True
        free_bytes, remaining = free_fn(), next_rem
    return any_reclaimed or free_bytes >= need_free

def main():
    repo_id = (os.environ.get("NEXUS_GGUF_REPO") or "").strip()
    quant_tag = (os.environ.get("NEXUS_GGUF_QUANT") or "").strip()
    path_file = (os.environ.get("NEXUS_GGUF_PATH_FILE") or "").strip()
    raw_cache = (os.environ.get("NEXUS_GGUF_CACHE_DIR") or "").strip()
    if not repo_id or not path_file:
        raise ValueError("缺少必要的 GGUF 仓库或输出路径环境变量")

    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "gguf_model"
    if safe_slug in (".", ".."):
        raise ValueError("模型缓存目录不合法")
    cache_root_path = ensure_safe_cache_root(raw_cache if raw_cache else resolve_default_cache_dir(), create=True)
    cache_root = str(cache_root_path)
    target_dir = cache_root_path / safe_slug
    if target_dir.is_symlink() or target_dir.resolve().parent != cache_root_path.resolve():
        raise ValueError("模型缓存目录不合法")
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    if target_dir.exists():
        if not target_dir.is_dir():
            raise ValueError("模型缓存目录不合法")
        if my_uid is not None:
            st_t = target_dir.lstat()
            if st_t.st_uid != my_uid or (st_t.st_mode & 0o022) != 0:
                raise ValueError("模型缓存子目录属主或权限异常")
    legacy_root = None if raw_cache else legacy_cache_root(my_uid)
    adopt_legacy_dir(legacy_root, target_dir, my_uid)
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

    target_dir.mkdir(mode=0o700, exist_ok=True)
    if target_dir.is_symlink() or not target_dir.is_dir() or (my_uid is not None and target_dir.lstat().st_uid != my_uid):
        raise ValueError("模型缓存子目录安全校验失败")
    if os.name == "posix":
        os.chmod(target_dir, 0o700)
    # 下载全程持有目标目录锁（进程退出才释放），其他节点进程清理缓存时会跳过本目录。
    try:
        _dl_lock_fd = open_dir_lock(target_dir, blocking=True)
    except ImportError:
        _dl_lock_fd = None

    existing_bytes = sum((target_dir / f).stat().st_size for f in selected_files if (target_dir / f).is_file() and not (target_dir / f).is_symlink())
    total_bytes = sum(int(size_map.get(f, 0) or 0) for f in selected_files)
    remain_needed, free_bytes = max(0, total_bytes - existing_bytes), shutil.disk_usage(str(target_dir)).free
    if remain_needed > 0 and free_bytes < int(remain_needed * 1.05):
        # 空间不足时按最久未使用顺序回收未在用、归属当前用户且未被下载锁占用的缓存目录；先算够再删。
        ensure_safe_cache_root(cache_root_path, my_uid=my_uid, create=False)
        protected = active_protected_dirs(cache_root, "nexus_gguf_path_*.txt")
        protected.add(target_dir.resolve())
        others, roots = [], [(cache_root_path, protected)]
        if legacy_root is not None:
            roots.append((legacy_root, active_protected_dirs(str(legacy_root), "nexus_gguf_path_*.txt")))
        for root_dir, root_protected in roots:
            root_resolved = root_dir.resolve()
            for d in root_dir.iterdir():
                if d.is_symlink() or not d.is_dir():
                    continue
                try:
                    st_d = d.lstat()
                    if my_uid is not None and (st_d.st_uid != my_uid or (st_d.st_mode & 0o002) != 0):
                        continue
                    d_res = d.resolve()
                    if d_res.parent == root_resolved and d_res not in root_protected:
                        others.append((st_d.st_mtime, d))
                except OSError:
                    pass
        if reclaim_cache_dirs(others, int(remain_needed * 1.05), free_bytes, "[GGUF 下载]", free_fn=lambda: shutil.disk_usage(str(target_dir)).free):
            free_bytes = shutil.disk_usage(str(target_dir)).free
    if remain_needed > 0 and free_bytes < int(remain_needed * 1.05):
        req_gb, need_gb, free_gb = remain_needed / (1024 ** 3), (remain_needed * 1.05) / (1024 ** 3), free_bytes / (1024 ** 3)
        raise RuntimeError(f"磁盘空间不足拦截：目标权重需约 {req_gb:.2f} GB（含 5% 冗余需 {need_gb:.2f} GB），但当前云卡仅剩 {free_gb:.2f} GB，已提前中止避免白等爆盘；请改选体积更小的量化档位或清理旧缓存后重试。")

    tot_gb_note = f"，总大小 {total_bytes / (1024 ** 3):.2f} GB，云卡剩盘 {free_bytes / (1024 ** 3):.2f} GB" if total_bytes > 0 else ""
    print(f"[星穹GGUF] 已选定档位 {label}（共 {len(selected_files)} 个文件，入口 {entry_file}{tot_gb_note}），正在下载模型权重 (downloading .gguf)...", flush=True)

    stop_evt = threading.Event()
    def _monitor():
        last_b, last_t = dir_bytes(target_dir), time.monotonic()
        while not stop_evt.wait(3.0):
            cur_b, cur_t = dir_bytes(target_dir), time.monotonic()
            print(fmt_progress(cur_b, total_bytes, max(0.0, (cur_b - last_b) / max(0.1, cur_t - last_t))), flush=True)
            last_b, last_t = cur_b, cur_t

    mon_thread = threading.Thread(target=_monitor, daemon=True)
    mon_thread.start()
    try:
        snapshot_download(repo_id=repo_id, allow_patterns=selected_files, local_dir=str(target_dir), max_workers=8)
    finally:
        stop_evt.set()
        mon_thread.join(timeout=1.0)

    local_entry = (target_dir / entry_file).resolve()
    if not local_entry.is_file():
        raise RuntimeError(f"模型权重下载完成后未找到预期入口文件: {local_entry}")
    pf = Path(path_file)
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink():
        raise ValueError("模型输出路径文件存在非法符号链接")
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0)
    fd = os.open(str(pf), flags, 0o600)
    with os.fdopen(fd, "wb") as fh:
        fh.write(str(local_entry).encode("utf-8"))
    print(f"[星穹GGUF] 权重下载就绪（{dir_bytes(target_dir) / (1024 ** 3):.2f} GB）：{local_entry}", flush=True)

if __name__ == "__main__":
    main()
