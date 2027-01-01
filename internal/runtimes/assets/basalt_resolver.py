"""星穹算力台：Basalt .basalt 模型包安全检索器与下载器（精确匹配 NVFP4/MXFP8/STQ，精确字节与修订校验）。"""
import contextlib, glob, inspect, json, os, re, shutil, sys, tempfile, threading, time
from pathlib import Path

# __NEXUS_HF_RETRY__
if "hf_fetch" not in globals():
    def hf_fetch(operation): return operation(token=False)

DL_LOCK_NAME, PACK_META_NAME = ".nexus_download.lock", ".nexus_pack_meta.json"
SKIP_PATH_RE = re.compile(r"(?:^|/)(?:delta|mtp_patch|patches?|drafts?)(?:/|$)", re.IGNORECASE)
SKIP_TOKEN_RE = re.compile(r"(?:^|[/_.-])(?:delta|mtp_patch|patch)(?:$|[/_.-])", re.IGNORECASE)
VARIANT_ORDER = ("NVFP4", "MXFP8", "STQ-3.50BPW", "STQ-3.00BPW", "STQ-2.50BPW", "STQ-2.00BPW")

def _safe_resolve(path):
    with contextlib.suppress(OSError, RuntimeError): return Path(path).resolve()
    return None

def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink(): return True
        except OSError: return True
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
    if not raw: raise ValueError("Basalt 模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw
    root = Path(norm)
    if not root.is_absolute() or ".." in root.parts or norm.startswith("//") or root in (Path("/"), Path("/tmp")):
        raise ValueError("Basalt 模型缓存根目录非法")
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink(): raise ValueError(f"模型缓存路径存在非法符号链接: {anc}")
        if anc != root and anc.exists() and uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0:
            raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        for d in (p for p in chain if not p.exists()):
            if d.is_symlink(): raise ValueError(f"模型缓存目录存在符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix": os.chmod(d, 0o700)
    if root.is_symlink() or not root.is_dir(): raise ValueError("模型缓存根目录不存在或非合法目录")
    if uid is not None:
        st = root.lstat()
        if st.st_uid != uid or (st.st_mode & 0o022) != 0: raise ValueError("模型缓存根目录属主或权限异常")
    return root

def open_dir_lock(d):
    try: import fcntl
    except ImportError: return None
    fd = os.open(str(Path(d) / DL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try: fcntl.flock(fd, fcntl.LOCK_EX)
    except OSError: os.close(fd); raise
    return fd

def _write_file_atomic(dest_path, text, my_uid=None):
    pf = Path(dest_path)
    if _has_symlink_in_chain(pf.parent) or pf.is_symlink(): raise ValueError(f"输出文件存在符号链接: {pf}")
    if my_uid is not None and pf.parent.exists():
        st_p = pf.parent.lstat()
        if st_p.st_uid not in (0, my_uid) or (st_p.st_mode & 0o002) != 0: raise ValueError("输出文件父目录属主或权限异常")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(pf.parent), prefix=f".{pf.name}.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix": os.chmod(tmp_path, 0o600)
            tf.write(text.encode("utf-8"))
        os.replace(tmp_path, pf); tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError): os.unlink(tmp_path)

def _match_variant(rel_path, variant):
    vl = (variant or "").strip().lower()
    if not vl: return False
    stem = rel_path[:-7].lower() if rel_path.lower().endswith(".basalt") else rel_path.lower()
    return bool(re.search(r"(?:^|[^a-z0-9_])" + re.escape(vl) + r"(?:$|[^a-z0-9_])", stem))

def select_basalt_pack(repo_files, variant="NVFP4", file_sizes=None):
    """按 NVFP4 / MXFP8 精确筛选 .basalt 完整模型包，自动跳过 delta/、mtp_patch/ 与非目标精度。"""
    clean = sorted({p for raw in (repo_files or ()) if (p := str(raw or "").strip().replace("\\", "/")) and not p.startswith("/") and ".." not in p.split("/") and p.lower().endswith(".basalt") and not SKIP_PATH_RE.search(p) and not SKIP_TOKEN_RE.search(p[:-7])})
    if not clean: return "", "", 0
    sizes = file_sizes or {}
    clean.sort(key=lambda p: (len(p.split("/")), len(p), p.lower()))
    req = (variant or "").strip().upper()
    if req:
        hits = [p for p in clean if _match_variant(p, req)]
        return (hits[0], req, int(sizes.get(hits[0], 0) or 0)) if hits else ("", req, 0)
    for cand_var in VARIANT_ORDER:
        if (hits := [p for p in clean if _match_variant(p, cand_var)]):
            return hits[0], cand_var, int(sizes.get(hits[0], 0) or 0)
    return clean[0], "DEFAULT", int(sizes.get(clean[0], 0) or 0)

def _repo_metadata_ext(api_cls, repo_id):
    size_map, oid_map, files, revision = {}, {}, [], ""
    try:
        info = hf_fetch(lambda **auth: api_cls(**auth).repo_info(repo_id=repo_id, files_metadata=True))
        revision = str(getattr(info, "sha", "") or "").strip()
        for sib in (getattr(info, "siblings", None) or []):
            if not (rf := getattr(sib, "rfilename", None)): continue
            rfs = str(rf); files.append(rfs); lfs = getattr(sib, "lfs", None)
            sz = getattr(sib, "size", None)
            if sz is None and lfs: sz = lfs.get("size") if isinstance(lfs, dict) else getattr(lfs, "size", 0)
            size_map[rfs] = int(sz or 0)
            oid = (lfs.get("sha256") or lfs.get("oid")) if isinstance(lfs, dict) else (getattr(lfs, "sha256", None) or getattr(lfs, "oid", None))
            oid_map[rfs] = str(oid or getattr(sib, "blob_id", "") or "").strip()
    except Exception:
        files = list(hf_fetch(lambda **auth: api_cls(**auth).list_repo_files(repo_id=repo_id)))
    return files, size_map, oid_map, revision

def _repo_metadata(api_cls, repo_id):
    files, size_map, _, _ = _repo_metadata_ext(api_cls, repo_id)
    return files, size_map

def _safe_unlink_in_dir(path, root_real):
    with contextlib.suppress(OSError, RuntimeError, ValueError):
        if root_real is None or path.is_symlink() or not path.is_file(): return
        resolved = _safe_resolve(path)
        if resolved is not None and os.path.commonpath([str(root_real), str(resolved)]) == str(root_real):
            path.unlink()

def _read_pack_meta(target_dir, manifest_file, rel_pack):
    for cand in (target_dir / PACK_META_NAME, Path(manifest_file) if manifest_file else None):
        if cand is None: continue
        with contextlib.suppress(Exception):
            if cand.is_file() and not cand.is_symlink():
                doc = json.loads(cand.read_text(encoding="utf-8"))
                if isinstance(doc, dict):
                    if isinstance(doc.get("files"), dict) and isinstance(doc["files"].get(rel_pack), dict): return doc["files"][rel_pack]
                    if doc.get("entry_file") == rel_pack: return doc
    return {}

def _snapshot_with_retry(snapshot_fn, repo_id, rel_file, local_dir, revision="", sleep_fn=time.sleep):
    pat = glob.escape(rel_file) if any(c in rel_file for c in "*?[") else rel_file
    workers = 8 if (os.environ.get("HF_TOKEN") or os.environ.get("HUGGING_FACE_HUB_TOKEN") or "").strip() else 4
    extra = {}
    if revision:
        with contextlib.suppress(TypeError, ValueError):
            ps = inspect.signature(snapshot_fn).parameters
            if "revision" in ps or any(p.kind == inspect.Parameter.VAR_KEYWORD for p in ps.values()): extra["revision"] = revision
    for attempt in range(3):
        try:
            hf_fetch(lambda **auth: snapshot_fn(repo_id=repo_id, allow_patterns=[pat], local_dir=str(local_dir), max_workers=workers, **extra, **auth))
            return
        except Exception as exc:
            err_s = f"{type(exc).__name__} {exc}".lower()
            if any(k in err_s for k in ("gatedrepo", "gated repo", "401", "403", "access to model")):
                raise RuntimeError(f"门控模型拦截：目标仓库 {repo_id} 需要访问授权，请配置有效 HF_TOKEN 后重试。") from exc
            if any(k in err_s for k in ("404", "repositorynotfound", "repository not found")) or attempt >= 2: raise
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
    repo_id, variant = (os.environ.get("NEXUS_BASALT_REPO") or "").strip(), (os.environ.get("NEXUS_BASALT_VARIANT") or "NVFP4").strip().upper()
    path_file, manifest_file, raw_cache = (os.environ.get("NEXUS_BASALT_PATH_FILE") or "").strip(), (os.environ.get("NEXUS_BASALT_MANIFEST_FILE") or "").strip(), (os.environ.get("NEXUS_BASALT_CACHE_DIR") or "").strip()
    if not repo_id or not path_file: raise ValueError("缺少必要的 NEXUS_BASALT_REPO 或 NEXUS_BASALT_PATH_FILE 环境变量")
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    cache_root = ensure_safe_cache_root(raw_cache if raw_cache else resolve_default_cache_dir(uid=my_uid), my_uid=my_uid, create=True)
    safe_slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo_id).strip("_")[:100] or "basalt_model"
    target_dir = cache_root / safe_slug
    c_res, t_res = _safe_resolve(cache_root), _safe_resolve(target_dir)
    if safe_slug in (".", "..") or target_dir.is_symlink() or c_res is None or t_res is None or t_res.parent != c_res:
        raise ValueError("Basalt 模型缓存子目录非法")
    target_dir.mkdir(mode=0o700, exist_ok=True)
    if os.name == "posix": os.chmod(target_dir, 0o700)
    lock_fd = open_dir_lock(target_dir)
    try:
        from huggingface_hub import HfApi, snapshot_download
        print(f"[Basalt 下载] 正在检索仓库 {repo_id} 的 .basalt 模型包（目标精度={variant}）...", flush=True)
        repo_files, size_map, oid_map, revision = _repo_metadata_ext(HfApi, repo_id)
        rel_pack, resolved_var, expected_bytes = select_basalt_pack(repo_files, variant=variant, file_sizes=size_map)
        if not rel_pack:
            raise ValueError(f"仓库 {repo_id} 未匹配到目标精度 {variant} 的完整 .basalt 模型包（已自动忽略 delta/ 与 mtp_patch/）")
        expected_oid, local_raw = oid_map.get(rel_pack, ""), target_dir / rel_pack
        prev_meta = _read_pack_meta(target_dir, manifest_file, rel_pack)
        rev_changed = bool((revision and prev_meta.get("revision") and prev_meta.get("revision") != revision) or (expected_oid and prev_meta.get("lfs_sha256") and prev_meta.get("lfs_sha256") != expected_oid))
        cached_ok = False
        if local_raw.is_file() and not local_raw.is_symlink():
            st_sz = int(local_raw.lstat().st_size)
            if rev_changed:
                print(f"[Basalt 下载][告警] 本地缓存修订已变更（旧={prev_meta.get('revision') or prev_meta.get('lfs_sha256')}，新={revision or expected_oid}），重新下载校验", flush=True)
                _safe_unlink_in_dir(local_raw, t_res)
            elif expected_bytes > 0:
                if st_sz == expected_bytes: cached_ok = True
                else:
                    print(f"[Basalt 下载][告警] 本地缓存字节数不符（预期 {expected_bytes} 字节，实际 {st_sz} 字节），已清理异常缓存准备重下", flush=True)
                    _safe_unlink_in_dir(local_raw, t_res)
            elif st_sz > 0: cached_ok = True
        if cached_ok:
            note = "已精确字节校验复用" if expected_bytes > 0 else "未取得元数据预期长度，仅校验非空复用"
            print(f"[Basalt 下载] {note}本地模型包（{resolved_var}，{local_raw.lstat().st_size / (1024 ** 3):.2f} GiB）：{local_raw}", flush=True)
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
                            if p.is_file() and not p.is_symlink(): tot += int(p.lstat().st_size)
                return min(tot, expected_bytes) if expected_bytes > 0 else tot
            def _monitor():
                last_b, last_t = _cur_bytes(), time.monotonic()
                while not stop_evt.wait(3.0):
                    cur_b, cur_t = _cur_bytes(), time.monotonic()
                    print(format_byte_progress(cur_b, expected_bytes, max(0.0, (cur_b - last_b) / max(0.1, cur_t - last_t))), flush=True)
                    last_b, last_t = cur_b, cur_t
            mon = threading.Thread(target=_monitor, daemon=True); mon.start()
            try: _snapshot_with_retry(snapshot_download, repo_id, rel_pack, target_dir, revision=revision)
            finally: stop_evt.set(); mon.join(timeout=1.0)
        local_pack, t_real = _safe_resolve(local_raw), _safe_resolve(target_dir)
        if t_real is None or local_pack is None or local_raw.is_symlink() or not local_pack.is_file() or os.path.commonpath([str(t_real), str(local_pack)]) != str(t_real):
            raise RuntimeError(f"Basalt 模型包下载后安全校验失败: {rel_pack}")
        actual_bytes = int(local_pack.lstat().st_size)
        if actual_bytes <= 0 or (expected_bytes > 0 and actual_bytes != expected_bytes):
            _safe_unlink_in_dir(local_raw, t_real)
            raise RuntimeError(f"Basalt 模型包完整性校验失败（{rel_pack}）：预期 {expected_bytes} 字节，实际 {actual_bytes} 字节，已清理异常文件并拒绝发布清单")
        size_verified = expected_bytes > 0
        manifest = {"repo_id": repo_id, "entry_file": rel_pack, "model_dir": str(t_real), "model_path": str(local_pack), "variant": resolved_var, "size_bytes": actual_bytes, "expected_bytes": expected_bytes, "size_verified": size_verified, "revision": revision, "lfs_sha256": expected_oid}
        with contextlib.suppress(Exception):
            _write_file_atomic(target_dir / PACK_META_NAME, json.dumps({"files": {rel_pack: {"size_bytes": actual_bytes, "revision": revision, "lfs_sha256": expected_oid}}}, ensure_ascii=False) + "\n", my_uid=my_uid)
        _write_file_atomic(path_file, str(t_real) + "\n", my_uid=my_uid)
        if manifest_file: _write_file_atomic(manifest_file, json.dumps(manifest, ensure_ascii=False, indent=2) + "\n", my_uid=my_uid)
        v_note = f"精确校验通过 {actual_bytes} 字节" if size_verified else f"未取得元数据长度，仅校验非空 {actual_bytes} 字节"
        print(f"[Basalt 下载] 模型包就绪（精度={resolved_var}，{v_note}）：{local_pack}", flush=True)
        print(json.dumps(manifest, ensure_ascii=False), flush=True)
    finally:
        if lock_fd is not None:
            with contextlib.suppress(OSError): os.close(lock_fd)

if __name__ == "__main__":
    cmd_resolve()
