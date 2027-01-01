import contextlib, errno, fnmatch, glob, os, re, shutil, sys, tempfile, threading, time
from pathlib import Path

DL_LOCK_NAME = ".nexus_download.lock"
LEGACY_CACHE_ROOT = "/tmp/nexus_mm_models"
DEFAULT_UNKNOWN_MIN_FREE_BYTES = 2 * 1024 * 1024 * 1024

_WEIGHT_EXTS = (".safetensors", ".bin", ".ckpt", ".gguf", ".pt", ".pth", ".onnx")
def _safe_resolve(path):
    try: return Path(path).resolve()
    except (OSError, RuntimeError): return None
def _resolve_unknown_min_free_bytes():
    raw = (os.environ.get("NEXUS_MIN_UNKNOWN_FREE_BYTES") or "").strip()
    try: return v if raw and (v := int(raw)) > 0 else DEFAULT_UNKNOWN_MIN_FREE_BYTES
    except ValueError: return DEFAULT_UNKNOWN_MIN_FREE_BYTES
def _phys_size(st):
    blk = getattr(st, "st_blocks", None)
    return min(st.st_size, blk * 512) if blk is not None else st.st_size
def dir_bytes(root_path):
    """统计目录真实磁盘占用字节（POSIX 按 min(st_size, st_blocks*512) 避免稀疏半截文件虚算，跳过软链与锁文件）。"""
    total = 0
    with contextlib.suppress(OSError):
        for dp, _dn, fns in os.walk(str(root_path)):
            for fn in fns:
                if fn != DL_LOCK_NAME:
                    with contextlib.suppress(OSError):
                        st = os.lstat(os.path.join(dp, fn))
                        if (st.st_mode & 0o170000) == 0o100000: total += _phys_size(st)
    return total

def _safe_existing_bytes(target_dir, file_items):
    """按目标文件清单统计真实已落盘物理字节：拦截父目录软链逃逸，精确校对体积并按 st_blocks 防稀疏虚抵。"""
    target_res = _safe_resolve(target_dir)
    if target_res is None:
        return 0
    t_str, total = str(target_res), 0
    for rf, expected_sz in file_items:
        norm = str(rf or "").strip().replace("\\", "/")
        if not norm or norm.startswith("/") or ".." in norm.split("/"):
            continue
        cur, bad = target_dir, False
        for part in (s for s in norm.split("/") if s and s != "."):
            cur = cur / part
            try:
                if cur.is_symlink():
                    bad = True; break
            except OSError:
                bad = True; break
        if bad or (fp_res := _safe_resolve(cur)) is None:
            continue
        with contextlib.suppress(OSError, ValueError):
            if os.path.commonpath([t_str, str(fp_res)]) == t_str:
                st = cur.lstat()
                if (st.st_mode & 0o170000) == 0o100000 and (expected_sz <= 0 or st.st_size == expected_sz):
                    total += _phys_size(st)
    return total

def fmt_progress(dl, tot, spd):
    spd_mb = max(0.0, float(spd or 0.0)) / (1024 * 1024)
    if tot > 0:
        shown, pct = min(dl, tot), min(100.0, (min(dl, tot) / tot) * 100.0)
        if spd > 1024 and shown < tot:
            eta = int((tot - shown) / spd)
            eta_s = f"{eta // 60} 分 {eta % 60} 秒" if eta >= 60 else f"{eta} 秒"
        else:
            eta_s = "即将完成" if shown >= tot else "计算中"
        return f"[下载进度] 已下载 {shown / (1024 ** 3):.2f} / {tot / (1024 ** 3):.2f} GB ({pct:.1f}%) ｜ 实时速率 {spd_mb:.1f} MB/s ｜ 预计剩余 {eta_s} (downloading)"
    return f"[下载进度] 已下载 {dl / (1024 ** 3):.2f} GB ｜ 实时速率 {spd_mb:.1f} MB/s (downloading)"

def is_ignored(rel_path, patterns):
    clean_rel = str(rel_path or "").lstrip("./")
    for pat in patterns:
        if not pat: continue
        if "/" not in pat and not any(ch in pat for ch in ("*", "?", "[")):
            if clean_rel == pat: return True
        elif fnmatch.fnmatch(clean_rel, pat) or ("/" not in pat and fnmatch.fnmatch(os.path.basename(clean_rel), pat)): return True
    return False
def is_allowed(rel_path, patterns): return (not patterns) or is_ignored(rel_path, patterns)
def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink(): return True
        except OSError: return True
    return False
def resolve_default_cache_dir(env=None, uid=None):
    """返回当前用户私有隔离的 0700 多模态模型缓存目录，避免共享 /tmp 固定目录遭跨用户劫持或误删。"""
    src, my_uid = (os.environ if env is None else env), (uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None))
    h = (src.get("HOME") or "").strip(); h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(hp) and hp.is_dir() and (uid is not None or my_uid is None or hp.lstat().st_uid == my_uid):
            return hp / ".cache" / "colab-nexus" / "mm_models"
    u = my_uid if my_uid is not None else 0
    return Path(f"/tmp/colab-nexus-mm-models-{u}") if (uid is not None or os.name == "posix") else Path(tempfile.gettempdir()) / f"colab-nexus-mm-models-{u}"
def ensure_safe_cache_root(raw_path, my_uid=None, create=True):
    """全链校验缓存根目录非符号链接、属主一致且无组/他人写权限，按需以 0700 安全创建。"""
    raw = str(raw_path or "").strip()
    if not raw: raise ValueError("模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw; root = Path(norm)
    if not root.is_absolute() or ".." in root.parts or norm.startswith("//") or root in (Path("/"), Path("/tmp")): raise ValueError("模型缓存根目录路径非法")
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink(): raise ValueError(f"模型缓存目录链路存在非法符号链接: {anc}")
        if anc != root and anc.exists() and uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0: raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        for d in (p for p in chain if not p.exists()):
            if d.is_symlink(): raise ValueError(f"模型缓存目录存在非法符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix": os.chmod(d, 0o700)
    if root.is_symlink() or not root.is_dir(): raise ValueError("模型缓存根目录不存在或非合法目录")
    if uid is not None:
        st = root.lstat()
        if st.st_uid != uid: raise ValueError("模型缓存根目录属主与当前用户不一致")
        if (st.st_mode & 0o022) != 0: raise ValueError("模型缓存根目录存在组或他人写权限，已安全拦截")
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
    """扫描当前用户私有运行目录与历史 /tmp 中归属当前用户的活跃模型路径文件；单文件异常与 ELOOP 均隔离不中止全目录。"""
    protected, root_path = set(), Path(cache_root)
    if _has_symlink_in_chain(root_path) or (root_resolved := _safe_resolve(root_path)) is None:
        return protected
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    run_dir, home = (os.environ.get("NEXUS_RUN_DIR") or "").strip(), (os.environ.get("HOME") or "").strip().rstrip("/")
    search_dirs = ([Path(run_dir)] if run_dir else []) + (
        [Path(home) / ".cache" / "colab-nexus" / "run"] if (home and home != "/tmp" and not _has_symlink_in_chain(home) and os.path.isdir(home)) else []
    ) + ([Path(f"/tmp/colab-nexus-run-{my_uid}")] if my_uid is not None else []) + [Path("/tmp")]
    for sdir in search_dirs:
        try:
            if _has_symlink_in_chain(sdir) or not sdir.is_dir() or (sdir != Path("/tmp") and my_uid is not None and sdir.lstat().st_uid != my_uid):
                continue
            entries = list(sdir.glob(path_glob))
        except (OSError, RuntimeError):
            continue
        for pf in entries:
            with contextlib.suppress(OSError, RuntimeError):
                if pf.is_symlink() or not pf.is_file() or (my_uid is not None and pf.lstat().st_uid != my_uid) or _stale_path_file(pf, my_uid):
                    continue
                raw = pf.read_text(encoding="utf-8", errors="ignore").strip()[:4096]
                cand = _safe_resolve(raw) if raw else None
                if cand is None or cand == root_resolved:
                    continue
                for cur in (cand, *cand.parents):
                    if cur.parent == root_resolved:
                        if not cur.is_symlink() and (my_uid is None or not cur.exists() or cur.lstat().st_uid == my_uid):
                            protected.add(cur)
                        break
    return protected

def legacy_cache_root(my_uid):
    """升级前版本的默认缓存目录。仅在未自定义缓存目录、目录存在、非符号链接且属于当前用户无组/他写时返回。"""
    p = Path(LEGACY_CACHE_ROOT)
    try:
        if p.is_symlink() or not p.is_dir():
            return None
        st = p.lstat()
        return None if (my_uid is not None and (st.st_uid != my_uid or (st.st_mode & 0o022) != 0)) else p
    except OSError:
        return None

def adopt_legacy_dir(legacy_root, target_dir, my_uid):
    """新缓存目录尚无该模型时，把升级前旧目录里的同名模型整体移入，避免整份重新下载。"""
    if legacy_root is None or target_dir.exists():
        return
    old = legacy_root / target_dir.name
    try:
        if old.is_symlink() or not old.is_dir() or (my_uid is not None and old.lstat().st_uid != my_uid):
            return
        old_res = _safe_resolve(old)
        if old_res is None or old_res in active_protected_dirs(str(legacy_root), "nexus_mm_path_*.txt"):
            return
        os.rename(old, target_dir)
        print(f"[星穹多模态] 复用升级前的模型缓存：{old.name}", flush=True)
    except OSError as exc:
        if exc.errno == errno.EXDEV:
            print(f"[星穹多模态] 提示：旧缓存 {old} 与新缓存跨文件系统，无法原地迁移，将按需重新拉取", flush=True)
    except RuntimeError:
        pass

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
                    next_rem.extend(remaining[idx:]); break
                try:
                    if d.is_symlink() or not d.is_dir():
                        continue
                    fd = open_dir_lock(d, blocking=False)
                except (OSError, ImportError):
                    continue
                if fd is None:
                    continue
                if (sz := dir_bytes(d)) <= 0:
                    os.close(fd); continue
                picked.append((d, fd)); gain += sz
            if not picked or free_bytes + gain < need_free:
                return any_reclaimed
            for d, _fd in picked:
                print(f"{log_prefix} 磁盘不足，清理最久未用的模型缓存：{d.name}", flush=True)
                for child in d.iterdir():
                    if child.name != DL_LOCK_NAME:
                        if child.is_dir() and not child.is_symlink():
                            shutil.rmtree(child, ignore_errors=True)
                        else:
                            with contextlib.suppress(OSError):
                                child.unlink()
            any_reclaimed = True
        finally:
            for _d, fd in picked:
                os.close(fd)
        if free_fn is None:
            return True
        free_bytes, remaining = free_fn(), next_rem
    return any_reclaimed or free_bytes >= need_free

def _write_path_file_atomic(path_file, payload_text, my_uid=None):
    pf = Path(path_file)
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink():
        raise ValueError("模型输出路径文件存在非法符号链接")
    if my_uid is not None and pf.parent.exists():
        st_p = pf.parent.lstat()
        if st_p.st_uid not in (0, my_uid) or (st_p.st_mode & 0o002) != 0:
            raise ValueError("模型输出路径父目录属主或权限异常")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(pf.parent), prefix=f".{pf.name}.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix":
                os.chmod(tmp_path, 0o600)
            tf.write(payload_text.encode("utf-8"))
        os.replace(tmp_path, pf)
        tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError):
                os.unlink(tmp_path)

def main():
    repo_id, path_file = (os.environ.get("NEXUS_MM_REPO") or "").strip(), (os.environ.get("NEXUS_MM_PATH_FILE") or "").strip()
    raw_cache, raw_ignore = (os.environ.get("NEXUS_MM_CACHE_DIR") or "").strip(), (os.environ.get("NEXUS_MM_IGNORE_PATTERNS") or "").strip()
    raw_allow = (os.environ.get("NEXUS_MM_ALLOW_PATTERNS") or "").strip()
    allow_patterns = [p.strip() for p in raw_allow.split(",") if p.strip()]
    ignore_patterns = [p.strip() for p in raw_ignore.split(",") if p.strip()]
    prefer_fp16 = (os.environ.get("NEXUS_MM_PREFER_FP16_VARIANT") or "0").strip().lower() in {"1", "true", "yes"}
    if not repo_id or not path_file:
        raise ValueError("缺少必要的多模态仓库或输出路径环境变量")
    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "mm_model"
    cache_root_path = ensure_safe_cache_root(raw_cache if raw_cache else resolve_default_cache_dir(), create=True)
    cache_root, target_dir = str(cache_root_path), cache_root_path / safe_slug
    cache_res, target_res = _safe_resolve(cache_root_path), _safe_resolve(target_dir)
    if safe_slug in (".", "..") or target_dir.is_symlink() or cache_res is None or target_res is None or target_res.parent != cache_res:
        raise ValueError("模型缓存目录不合法")
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    if target_dir.exists() and (not target_dir.is_dir() or (my_uid is not None and (target_dir.lstat().st_uid != my_uid or (target_dir.lstat().st_mode & 0o022) != 0))):
        raise ValueError("模型缓存子目录属主或权限异常")
    legacy_root = None if raw_cache else legacy_cache_root(my_uid)
    adopt_legacy_dir(legacy_root, target_dir, my_uid)
    try:
        import hf_transfer  # noqa: F401
    except Exception:
        os.environ["HF_HUB_ENABLE_HF_TRANSFER"] = "0"
    from huggingface_hub import HfApi, snapshot_download

    print(f"[星穹多模态] 正在检索仓库 {repo_id} 文件元数据与磁盘水位...", flush=True)
    api, total_bytes, file_count, wanted_sizes, meta_ok, saw_siblings, repo_has_weights = HfApi(), 0, 0, {}, False, False, False
    for attempt in range(2):
        try:
            siblings = list(getattr(api.repo_info(repo_id=repo_id, files_metadata=True), "siblings", None) or [])
            saw_siblings = bool(siblings)
            all_rfs = {str(getattr(s, "rfilename", "") or "") for s in siblings if getattr(s, "rfilename", None)}
            repo_has_weights = any(rf.lower().endswith(_WEIGHT_EXTS) for rf in all_rfs)
            if prefer_fp16 and siblings:
                # 仅当替代 FP16 变体与对应全精度权重均属于当前显式 allow/ignore 有效集合时，才跳过全精度副本
                paired_fp32 = [
                    glob.escape(fp32) for rf in sorted(all_rfs)
                    if "/" in rf and rf.endswith(".fp16.safetensors")
                    and is_allowed(rf, allow_patterns) and not is_ignored(rf, ignore_patterns)
                    and (fp32 := rf[:-len(".fp16.safetensors")] + ".safetensors") in all_rfs
                    and is_allowed(fp32, allow_patterns) and not is_ignored(fp32, ignore_patterns)
                ]
                if paired_fp32:
                    ignore_patterns.extend(paired_fp32)
                    print(f"[星穹多模态] 检测到 {len(paired_fp32)} 组半精度 fp16 变体权重，已自动跳过同组件全精度副本以降低盘占与内存峰值", flush=True)
            for sib in siblings:
                rf = str(getattr(sib, "rfilename", "") or "")
                if not rf or not is_allowed(rf, allow_patterns) or is_ignored(rf, ignore_patterns): continue
                sz = getattr(sib, "size", None)
                if sz is None and (lfs_obj := getattr(sib, "lfs", None)):
                    sz = lfs_obj.get("size") if isinstance(lfs_obj, dict) else getattr(lfs_obj, "size", 0)
                total_bytes += int(sz or 0); file_count += 1; wanted_sizes[rf] = int(sz or 0)
            meta_ok = total_bytes > 0; break
        except Exception as exc:
            total_bytes, file_count, wanted_sizes, saw_siblings, repo_has_weights = 0, 0, {}, False, False
            if attempt == 0: time.sleep(0.5)
            else: print(f"[星穹多模态][警告] 元数据查询失败（{type(exc).__name__}: {str(exc)[:120]}），将执行保守防爆盘体检", flush=True)
    if saw_siblings:
        if not wanted_sizes: raise RuntimeError(f"模型下载规则冲突：仓库 {repo_id} 在当前 allow/ignore 筛选下未匹配到任何文件，已拒绝标记就绪")
        if repo_has_weights and not any(rf.lower().endswith(_WEIGHT_EXTS) for rf in wanted_sizes):
            raise RuntimeError(f"模型下载规则冲突：仓库 {repo_id} 存在权重文件但当前 allow/ignore 规则排除了全部权重，已拒绝标记就绪")

    target_dir.mkdir(mode=0o700, exist_ok=True)
    if target_dir.is_symlink() or not target_dir.is_dir() or (my_uid is not None and target_dir.lstat().st_uid != my_uid):
        raise ValueError("模型缓存子目录安全校验失败")
    if os.name == "posix":
        os.chmod(target_dir, 0o700)
    try:
        _dl_lock_fd = open_dir_lock(target_dir, blocking=True)
    except ImportError:
        _dl_lock_fd = None

    existing_bytes = _safe_existing_bytes(target_dir, wanted_sizes.items()) if wanted_sizes else dir_bytes(target_dir)
    remain_needed = max(0, total_bytes - existing_bytes) if meta_ok else 0
    min_unknown_free = _resolve_unknown_min_free_bytes()
    need_threshold = int(remain_needed * 1.05) if meta_ok else min_unknown_free
    if not meta_ok:
        print(f"[星穹多模态][警告] 未能获取仓库精确体积元数据，按最低安全余量 {min_unknown_free / (1024 ** 3):.2f} GB 执行防爆盘体检与旧缓存回收", flush=True)
    free_bytes = shutil.disk_usage(str(target_dir)).free
    if need_threshold > 0 and free_bytes < need_threshold:
        ensure_safe_cache_root(cache_root_path, my_uid=my_uid, create=False)
        protected = active_protected_dirs(cache_root, "nexus_mm_path_*.txt")
        if (t_res := _safe_resolve(target_dir)) is not None:
            protected.add(t_res)
        target_dev = target_dir.stat().st_dev
        same_dev_legacy = legacy_root is not None and (lambda: (legacy_root.stat().st_dev == target_dev))()
        others, roots = [], [(cache_root_path, protected)] + ([(legacy_root, active_protected_dirs(str(legacy_root), "nexus_mm_path_*.txt"))] if same_dev_legacy else [])
        for root_dir, root_protected in roots:
            if (root_resolved := _safe_resolve(root_dir)) is None:
                continue
            try:
                sub_entries = list(root_dir.iterdir())
            except (OSError, RuntimeError):
                continue
            for d in sub_entries:
                with contextlib.suppress(OSError, RuntimeError):
                    if not d.is_symlink() and d.is_dir():
                        st_d = d.lstat()
                        if my_uid is None or (st_d.st_uid == my_uid and (st_d.st_mode & 0o002) == 0):
                            if (d_res := _safe_resolve(d)) is not None and d_res.parent == root_resolved and d_res not in root_protected:
                                others.append((st_d.st_mtime, d))
        if reclaim_cache_dirs(others, need_threshold, free_bytes, "[星穹多模态]", free_fn=lambda: shutil.disk_usage(str(target_dir)).free):
            free_bytes = shutil.disk_usage(str(target_dir)).free
    if need_threshold > 0 and free_bytes < need_threshold:
        free_gb = free_bytes / (1024 ** 3)
        if meta_ok:
            raise RuntimeError(f"磁盘空间不足拦截：目标权重需约 {remain_needed / (1024 ** 3):.2f} GB（含 5% 冗余需 {need_threshold / (1024 ** 3):.2f} GB），但当前云卡仅剩 {free_gb:.2f} GB，已提前中止避免白等爆盘；请改选体积更小的模型或清理旧缓存后重试。")
        raise RuntimeError(f"磁盘空间不足拦截：未能获取仓库体积元数据且当前云卡剩余空间仅 {free_gb:.2f} GB（低于最低安全阈值 {need_threshold / (1024 ** 3):.2f} GB），已提前中止避免爆盘。")

    tot_note = f"总大小 {total_bytes / (1024 ** 3):.2f} GB（{file_count} 个文件，剩盘 {free_bytes / (1024 ** 3):.2f} GB）" if total_bytes > 0 else f"按需拉取（剩盘 {free_bytes / (1024 ** 3):.2f} GB）"
    print(f"[星穹多模态] 正在下载模型权重：{repo_id}（{tot_note}{f'，已跳过冗余文件 {chr(44).join(ignore_patterns)}' if ignore_patterns else ''}）(downloading)...", flush=True)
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
        has_tok = bool((os.environ.get("HF_TOKEN") or os.environ.get("HUGGING_FACE_HUB_TOKEN") or "").strip())
        try:
            workers = max(1, min(8, int((os.environ.get("NEXUS_MM_MAX_WORKERS") or "").strip() or (6 if has_tok else 4))))
        except ValueError:
            workers = 4
        kwargs = {"repo_id": repo_id, "local_dir": str(target_dir), "max_workers": workers, **({"allow_patterns": allow_patterns} if allow_patterns else {}), **({"ignore_patterns": ignore_patterns} if ignore_patterns else {})}
        for dl_try in range(3):
            try:
                snapshot_download(**kwargs)
                break
            except Exception as exc:
                err_s = f"{type(exc).__name__} {exc}".lower()
                if any(k in err_s for k in ("gatedrepo", "gated repo", "401", "403", "access to model")):
                    raise RuntimeError(f"门控模型拦截：目标仓库 {repo_id} 需要访问授权，请先在 Hugging Face 同意许可并在目标节点配置有效 HF_TOKEN 后重试。") from exc
                if any(k in err_s for k in ("404", "repositorynotfound", "repository not found")) or dl_try >= 2:
                    __import__("traceback").print_exc(); sys.stderr.flush(); raise
                wait_s = 3 if dl_try == 0 else 8
                is_xet_or_429 = any(k in err_s for k in ("429", "too many requests", "cas client error", "xet", "xorbs"))
                print(f"[星穹多模态][警告] 第 {dl_try + 1} 轮下载异常（{type(exc).__name__}: {str(exc)[:180]}），{wait_s}s 后{'禁用 Xet 回退标准 HTTP 通道并' if is_xet_or_429 else ''}降级并发重试...", flush=True)
                os.environ["HF_XET_HIGH_PERFORMANCE"] = "0"; _mods = __import__("sys").modules
                if is_xet_or_429 or dl_try == 1:
                    os.environ["HF_HUB_DISABLE_XET"] = "1"; os.environ["HF_HUB_ENABLE_HF_TRANSFER"] = "0"
                for _m in (_mods.get("huggingface_hub.constants"), getattr(_mods.get("huggingface_hub"), "constants", None), _mods.get("huggingface_hub.file_download"), _mods.get("huggingface_hub.utils._runtime")):
                    if _m is None: continue
                    if hasattr(_m, "HF_XET_HIGH_PERFORMANCE"): setattr(_m, "HF_XET_HIGH_PERFORMANCE", False)
                    if (is_xet_or_429 or dl_try == 1) and hasattr(_m, "HF_HUB_DISABLE_XET"): setattr(_m, "HF_HUB_DISABLE_XET", True)
                    if (is_xet_or_429 or dl_try == 1) and hasattr(_m, "HF_HUB_ENABLE_HF_TRANSFER"): setattr(_m, "HF_HUB_ENABLE_HF_TRANSFER", False)
                    if (is_xet_or_429 or dl_try == 1) and hasattr(getattr(_m, "is_xet_available", None), "cache_clear"): _m.is_xet_available.cache_clear()
                kwargs["max_workers"] = min(2 if is_xet_or_429 else (4 if dl_try == 0 else 2), workers)
                time.sleep(wait_s)
    finally:
        stop_evt.set(); mon_thread.join(timeout=1.0)
    if (final_res := _safe_resolve(target_dir)) is None: raise RuntimeError("模型缓存目录路径解析异常")
    if wanted_sizes:
        missing = []
        for rf in wanted_sizes:
            fp = target_dir / rf
            fp_res = _safe_resolve(fp)
            if fp.is_symlink() or fp_res is None or not fp_res.is_file(): missing.append(rf); continue
            with contextlib.suppress(ValueError):
                if os.path.commonpath([str(final_res), str(fp_res)]) != str(final_res): missing.append(rf); continue
            st_fn = getattr(fp_res, "lstat", fp_res.stat)
            if int(getattr(st_fn(), "st_size", 0) or 0) <= 0: missing.append(rf)
        if missing: raise RuntimeError(f"模型下载完成后必需文件缺失或为空，已拒绝标记就绪：{', '.join(missing[:6])}")
    _write_path_file_atomic(path_file, str(final_res), my_uid=my_uid)
    print(f"[星穹多模态] 权重下载就绪（{dir_bytes(target_dir) / (1024 ** 3):.2f} GB）：{final_res}", flush=True)
if __name__ == "__main__":
    try: main()
    except Exception as exc:
        msg = f"{type(exc).__name__}: {exc}"; print(f"[星穹多模态] 错误：{msg}", file=sys.stderr, flush=True)
        sys.exit(22 if any(k in msg.lower() for k in ("磁盘空间不足拦截", "门控模型拦截", "401", "403", "404", "repositorynotfound", "repository not found")) else 1)
