"""星穹算力台：Basalt .basalt 模型包安全检索器与下载器（精确匹配 NVFP4/MXFP8，自动跳过 delta/ 与 mtp_patch/）。"""
import contextlib, glob, json, os, re, shutil, sys, tempfile, threading, time
from pathlib import Path

# __NEXUS_HF_RETRY__
if "hf_fetch" not in globals():
    def hf_fetch(operation):
        return operation(token=False)

DL_LOCK_NAME = ".nexus_download.lock"
SKIP_PATH_RE = re.compile(r"(?:^|/)(?:delta|mtp_patch|patches?|drafts?)(?:/|$)", re.IGNORECASE)
SKIP_TOKEN_RE = re.compile(r"(?:^|[/_.-])(?:delta|mtp_patch|patch)(?:$|[/_.-])", re.IGNORECASE)
VARIANT_ORDER = ("NVFP4", "MXFP8")


def _safe_resolve(path):
    with contextlib.suppress(OSError, RuntimeError):
        return Path(path).resolve()
    return None


def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink():
                return True
        except OSError:
            return True
    return False


def resolve_default_cache_dir(env=None, uid=None):
    """返回统一 Basalt 模型缓存根：$HOME/.cache/colab-nexus/basalt_models，不安全时回退 /tmp 私有目录。"""
    src = os.environ if env is None else env
    my_uid = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    h = (src.get("HOME") or "").strip()
    h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(hp) and hp.is_dir():
            if uid is not None or my_uid is None or hp.lstat().st_uid == my_uid:
                return hp / ".cache" / "colab-nexus" / "basalt_models"
    u = my_uid if my_uid is not None else 0
    return Path(f"/tmp/colab-nexus-basalt-models-{u}") if (uid is not None or os.name == "posix") else Path(tempfile.gettempdir()) / f"colab-nexus-basalt-models-{u}"


def ensure_safe_cache_root(raw_path, my_uid=None, create=True):
    raw = str(raw_path or "").strip()
    if not raw:
        raise ValueError("Basalt 模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw
    root = Path(norm)
    if not root.is_absolute() or ".." in root.parts or norm.startswith("//") or root in (Path("/"), Path("/tmp")):
        raise ValueError("Basalt 模型缓存根目录非法")
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink():
            raise ValueError(f"模型缓存路径存在非法符号链接: {anc}")
        if anc != root and anc.exists() and uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0:
            raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        for d in (p for p in chain if not p.exists()):
            if d.is_symlink():
                raise ValueError(f"模型缓存目录存在符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix":
                os.chmod(d, 0o700)
    if root.is_symlink() or not root.is_dir():
        raise ValueError("模型缓存根目录不存在或非合法目录")
    if uid is not None:
        st = root.lstat()
        if st.st_uid != uid or (st.st_mode & 0o022) != 0:
            raise ValueError("模型缓存根目录属主或权限异常")
    return root


def open_dir_lock(d):
    try:
        import fcntl
    except ImportError:
        return None
    fd = os.open(str(Path(d) / DL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
    except OSError:
        os.close(fd)
        raise
    return fd


def _write_file_atomic(dest_path, text, my_uid=None):
    pf = Path(dest_path)
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink():
        raise ValueError(f"输出文件存在符号链接: {pf}")
    if my_uid is not None and pf.parent.exists():
        st_p = pf.parent.lstat()
        if st_p.st_uid not in (0, my_uid) or (st_p.st_mode & 0o002) != 0:
            raise ValueError("输出文件父目录属主或权限异常")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(pf.parent), prefix=f".{pf.name}.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix":
                os.chmod(tmp_path, 0o600)
            tf.write(text.encode("utf-8"))
        os.replace(tmp_path, pf)
        tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError):
                os.unlink(tmp_path)


def _match_variant(rel_path, variant):
    vl = (variant or "").strip().lower()
    if not vl:
        return False
    stem = rel_path[:-7].lower() if rel_path.lower().endswith(".basalt") else rel_path.lower()
    return bool(re.search(r"(?:^|[^a-z0-9_])" + re.escape(vl) + r"(?:$|[^a-z0-9_])", stem))


def select_basalt_pack(repo_files, variant="NVFP4", file_sizes=None):
    """按 NVFP4 / MXFP8 精确筛选 .basalt 完整模型包，自动跳过 delta/、mtp_patch/ 与非目标精度。"""
    clean = sorted({
        p for raw in (repo_files or ())
        if (p := str(raw or "").strip().replace("\\", "/"))
        and not p.startswith("/") and ".." not in p.split("/")
        and p.lower().endswith(".basalt")
        and not SKIP_PATH_RE.search(p)
        and not SKIP_TOKEN_RE.search(p[:-7])
    })
    if not clean:
        return "", "", 0
    sizes = file_sizes or {}
    clean.sort(key=lambda p: (len(p.split("/")), len(p), p.lower()))
    req = (variant or "").strip().upper()
    if req:
        hits = [p for p in clean if _match_variant(p, req)]
        if not hits:
            return "", req, 0
        chosen = hits[0]
        return chosen, req, int(sizes.get(chosen, 0) or 0)
    for cand_var in VARIANT_ORDER:
        hits = [p for p in clean if _match_variant(p, cand_var)]
        if hits:
            return hits[0], cand_var, int(sizes.get(hits[0], 0) or 0)
    return clean[0], "DEFAULT", int(sizes.get(clean[0], 0) or 0)


def _repo_metadata(api_cls, repo_id):
    size_map, files = {}, []
    try:
        info = hf_fetch(lambda **auth: api_cls(**auth).repo_info(repo_id=repo_id, files_metadata=True))
        for sib in (getattr(info, "siblings", None) or []):
            if not (rf := getattr(sib, "rfilename", None)):
                continue
            files.append(str(rf))
            sz = getattr(sib, "size", None)
            if sz is None and (lfs := getattr(sib, "lfs", None)):
                sz = lfs.get("size") if isinstance(lfs, dict) else getattr(lfs, "size", 0)
            size_map[str(rf)] = int(sz or 0)
    except Exception:
        files = list(hf_fetch(lambda **auth: api_cls(**auth).list_repo_files(repo_id=repo_id)))
    return files, size_map


def _snapshot_with_retry(snapshot_fn, repo_id, rel_file, local_dir, sleep_fn=time.sleep):
    pat = glob.escape(rel_file) if any(c in rel_file for c in "*?[") else rel_file
    workers = 8 if (os.environ.get("HF_TOKEN") or os.environ.get("HUGGING_FACE_HUB_TOKEN") or "").strip() else 4
    for attempt in range(3):
        try:
            hf_fetch(lambda **auth: snapshot_fn(repo_id=repo_id, allow_patterns=[pat], local_dir=str(local_dir), max_workers=workers, **auth))
            return
        except Exception as exc:
            err_s = f"{type(exc).__name__} {exc}".lower()
            if any(k in err_s for k in ("gatedrepo", "gated repo", "401", "403", "access to model")):
                raise RuntimeError(f"门控模型拦截：目标仓库 {repo_id} 需要访问授权，请配置有效 HF_TOKEN 后重试。") from exc
            if any(k in err_s for k in ("404", "repositorynotfound", "repository not found")) or attempt >= 2:
                raise
            if any(k in err_s for k in ("429", "too many requests", "cas client error", "xet")):
                os.environ["HF_HUB_DISABLE_XET"], os.environ["HF_HUB_ENABLE_HF_TRANSFER"], workers = "1", "0", 2
            wait_s = 3 if attempt == 0 else 8
            print(f"[Basalt 下载][警告] 第 {attempt + 1} 轮异常（{type(exc).__name__}），{wait_s}s 后降级重试...", flush=True)
            sleep_fn(wait_s)


def format_byte_progress(cur_b, tot_b, spd_bps):
    spd_mb = max(0.0, float(spd_bps or 0.0)) / (1024 * 1024)
    if tot_b > 0:
        shown = min(cur_b, tot_b)
        return f"[权重下载进度] bytes {shown / (1024 ** 3):.2f}/{tot_b / (1024 ** 3):.2f} GB ({min(100.0, (shown / tot_b) * 100.0):.1f}%) ｜ 实时速率 {spd_mb:.1f} MB/s"
    return f"[权重下载进度] bytes {cur_b / (1024 ** 3):.2f} GB ｜ 实时速率 {spd_mb:.1f} MB/s"


def cmd_resolve():
    repo_id = (os.environ.get("NEXUS_BASALT_REPO") or "").strip()
    variant = (os.environ.get("NEXUS_BASALT_VARIANT") or "NVFP4").strip().upper()
    path_file = (os.environ.get("NEXUS_BASALT_PATH_FILE") or "").strip()
    manifest_file = (os.environ.get("NEXUS_BASALT_MANIFEST_FILE") or "").strip()
    raw_cache = (os.environ.get("NEXUS_BASALT_CACHE_DIR") or "").strip()
    if not repo_id or not path_file:
        raise ValueError("缺少必要的 NEXUS_BASALT_REPO 或 NEXUS_BASALT_PATH_FILE 环境变量")
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    cache_root = ensure_safe_cache_root(raw_cache if raw_cache else resolve_default_cache_dir(uid=my_uid), my_uid=my_uid, create=True)
    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "basalt_model"
    target_dir = cache_root / safe_slug
    c_res, t_res = _safe_resolve(cache_root), _safe_resolve(target_dir)
    if safe_slug in (".", "..") or target_dir.is_symlink() or c_res is None or t_res is None or t_res.parent != c_res:
        raise ValueError("Basalt 模型缓存子目录非法")
    target_dir.mkdir(mode=0o700, exist_ok=True)
    if os.name == "posix":
        os.chmod(target_dir, 0o700)
    lock_fd = open_dir_lock(target_dir)
    try:
        from huggingface_hub import HfApi, snapshot_download
        print(f"[Basalt 下载] 正在检索仓库 {repo_id} 的 .basalt 模型包（目标精度={variant}）...", flush=True)
        repo_files, size_map = _repo_metadata(HfApi, repo_id)
        rel_pack, resolved_var, expected_bytes = select_basalt_pack(repo_files, variant=variant, file_sizes=size_map)
        if not rel_pack:
            raise ValueError(f"仓库 {repo_id} 未匹配到目标精度 {variant} 的完整 .basalt 模型包（已自动忽略 delta/ 与 mtp_patch/）")
        local_raw = target_dir / rel_pack
        cached_ok = False
        if local_raw.is_file() and not local_raw.is_symlink():
            st_sz = int(local_raw.lstat().st_size)
            cached_ok = (st_sz >= expected_bytes) if expected_bytes > 0 else (st_sz > 0)
        if cached_ok:
            print(f"[Basalt 下载] 复用本地已完整落盘模型包（{resolved_var}，{local_raw.lstat().st_size / (1024 ** 3):.2f} GiB）：{local_raw}", flush=True)
        else:
            free_b = shutil.disk_usage(str(target_dir)).free
            if expected_bytes > 0 and free_b < int(expected_bytes * 1.05):
                raise RuntimeError(f"磁盘空间不足拦截：目标 .basalt 包需约 {expected_bytes / (1024 ** 3):.2f} GiB，当前仅剩 {free_b / (1024 ** 3):.2f} GiB")
            stop_evt = threading.Event()
            def _cur_bytes():
                tot = int(local_raw.lstat().st_size) if local_raw.is_file() and not local_raw.is_symlink() else 0
                dl_dir = target_dir / ".cache" / "huggingface" / "download"
                if dl_dir.is_dir() and not dl_dir.is_symlink():
                    for p in dl_dir.rglob("*.incomplete"):
                        with contextlib.suppress(OSError):
                            if p.is_file() and not p.is_symlink():
                                tot += int(p.lstat().st_size)
                return min(tot, expected_bytes) if expected_bytes > 0 else tot
            def _monitor():
                last_b, last_t = _cur_bytes(), time.monotonic()
                while not stop_evt.wait(3.0):
                    cur_b, cur_t = _cur_bytes(), time.monotonic()
                    print(format_byte_progress(cur_b, expected_bytes, max(0.0, (cur_b - last_b) / max(0.1, cur_t - last_t))), flush=True)
                    last_b, last_t = cur_b, cur_t
            mon = threading.Thread(target=_monitor, daemon=True)
            mon.start()
            try:
                _snapshot_with_retry(snapshot_download, repo_id, rel_pack, target_dir)
            finally:
                stop_evt.set(); mon.join(timeout=1.0)
        local_pack, t_real = _safe_resolve(local_raw), _safe_resolve(target_dir)
        if t_real is None or local_pack is None or local_raw.is_symlink() or not local_pack.is_file() or os.path.commonpath([str(t_real), str(local_pack)]) != str(t_real):
            raise RuntimeError(f"Basalt 模型包下载后安全校验失败: {rel_pack}")
        actual_bytes = int(local_pack.lstat().st_size)
        manifest = {
            "repo_id": repo_id, "entry_file": rel_pack, "model_dir": str(t_real),
            "model_path": str(local_pack), "variant": resolved_var, "size_bytes": actual_bytes,
        }
        _write_file_atomic(path_file, str(t_real) + "\n", my_uid=my_uid)
        if manifest_file:
            _write_file_atomic(manifest_file, json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", my_uid=my_uid)
        print(f"[Basalt 下载] 模型包就绪（精度={resolved_var}，{actual_bytes / (1024 ** 3):.2f} GiB）：{local_pack}", flush=True)
        print(json.dumps(manifest, ensure_ascii=False), flush=True)
    finally:
        if lock_fd is not None:
            with contextlib.suppress(OSError):
                os.close(lock_fd)


if __name__ == "__main__":
    cmd_resolve()
