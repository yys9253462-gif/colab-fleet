import fnmatch, os, re, shutil, sys, tempfile, threading, time
from pathlib import Path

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

def _has_symlink_in_chain(path):
    p = Path(path)
    for cur in (p, *p.parents):
        if cur.is_symlink():
            return True
    return False

def resolve_default_cache_dir(env=None, uid=None):
    """返回当前用户私有隔离的 0700 多模态模型缓存目录，避免共享 /tmp 固定目录遭跨用户劫持或误删。"""
    src = os.environ if env is None else env
    my_uid = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    h = (src.get("HOME") or "").strip()
    h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(hp) and hp.is_dir():
            if uid is not None or my_uid is None or hp.lstat().st_uid == my_uid:
                return hp / ".cache" / "colab-nexus" / "mm_models"
    u = my_uid if my_uid is not None else 0
    if uid is not None or os.name == "posix":
        return Path(f"/tmp/colab-nexus-mm-models-{u}")
    return Path(tempfile.gettempdir()) / f"colab-nexus-mm-models-{u}"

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
    # 逐级从根到目标校验：绝不允许符号链接，也不允许非粘滞公共祖先他人可写。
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


LEGACY_CACHE_ROOT = "/tmp/nexus_mm_models"


def legacy_cache_root(my_uid):
    """升级前版本的默认缓存目录。仅在未自定义缓存目录、目录存在、非符号链接且属于当前用户时返回。"""
    p = Path(LEGACY_CACHE_ROOT)
    try:
        if p.is_symlink() or not p.is_dir():
            return None
        st = p.lstat()
        if my_uid is not None and (st.st_uid != my_uid or (st.st_mode & 0o002) != 0):
            return None
        return p
    except OSError:
        return None


def adopt_legacy_dir(legacy_root, target_dir, my_uid):
    """新缓存目录尚无该模型时，把升级前旧目录里的同名模型整体移入，避免整份重新下载。"""
    if legacy_root is None or target_dir.exists():
        return
    old = legacy_root / target_dir.name
    try:
        if old.is_symlink() or not old.is_dir():
            return
        if my_uid is not None and old.lstat().st_uid != my_uid:
            return
        if old.resolve() in active_protected_dirs(str(legacy_root), "nexus_mm_path_*.txt"):
            return
        os.rename(old, target_dir)
        print(f"[星穹多模态] 复用升级前的模型缓存：{old.name}", flush=True)
    except OSError:
        pass


DL_LOCK_NAME = ".nexus_download.lock"

def open_dir_lock(d, blocking):
    """打开目录内下载锁并加 fcntl.flock 独占锁；非阻塞拿不到时返回 None。无 fcntl 时抛 ImportError。"""
    import fcntl
    flags = os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0)
    fd = os.open(str(Path(d) / DL_LOCK_NAME), flags, 0o600)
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
    repo_id = (os.environ.get("NEXUS_MM_REPO") or "").strip()
    path_file = (os.environ.get("NEXUS_MM_PATH_FILE") or "").strip()
    raw_cache = (os.environ.get("NEXUS_MM_CACHE_DIR") or "").strip()
    raw_ignore = (os.environ.get("NEXUS_MM_IGNORE_PATTERNS") or "").strip()
    ignore_patterns = [p.strip() for p in raw_ignore.split(",") if p.strip()]
    prefer_fp16 = (os.environ.get("NEXUS_MM_PREFER_FP16_VARIANT") or "0").strip().lower() in {"1", "true", "yes"}
    if not repo_id or not path_file:
        raise ValueError("缺少必要的多模态仓库或输出路径环境变量")

    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "mm_model"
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
        # 空间不足时按最久未使用顺序回收未在用、归属当前用户且未被下载锁占用的缓存目录；先算够再删。
        ensure_safe_cache_root(cache_root_path, my_uid=my_uid, create=False)
        protected = active_protected_dirs(cache_root, "nexus_mm_path_*.txt")
        protected.add(target_dir.resolve())
        others = []
        # 升级前的 /tmp 旧缓存目录同样参与清理，否则旧版下载的大模型会一直占满磁盘。
        roots = [(cache_root_path, protected)]
        if legacy_root is not None:
            roots.append((legacy_root, active_protected_dirs(str(legacy_root), "nexus_mm_path_*.txt")))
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
                    if d_res.parent != root_resolved or d_res in root_protected:
                        continue
                    others.append((st_d.st_mtime, d))
                except OSError:
                    pass
        if reclaim_cache_dirs(others, int(remain_needed * 1.05), free_bytes, "[星穹多模态]", free_fn=lambda: shutil.disk_usage(str(target_dir)).free):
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
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink():
        raise ValueError("模型输出路径文件存在非法符号链接")
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0)
    fd = os.open(str(pf), flags, 0o600)
    with os.fdopen(fd, "wb") as fh:
        fh.write(str(target_dir.resolve()).encode("utf-8"))
    print(f"[星穹多模态] 权重下载就绪（{dir_bytes(target_dir) / (1024 ** 3):.2f} GB）：{target_dir.resolve()}", flush=True)

if __name__ == "__main__":
    main()
