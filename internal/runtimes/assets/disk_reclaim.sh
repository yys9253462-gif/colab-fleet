# 星穹算力台二代：部署前磁盘水位自检与跨引擎非活跃旧缓存安全回收模块
_nexus_disk_reclaim() {
  local req_gb="${NEXUS_REQUIRED_DISK_GB:-0}" cur_repo="${NEXUS_CURRENT_REPO:-}" _dr_dir="${NEXUS_RUN_DIR:-/tmp}" _dr_py="" _dr_rc=0
  case "${req_gb:-0}" in ""|0|0.0|0.00) return 0 ;; esac
  command -v python3 >/dev/null 2>&1 || return 0
  [ -d "$_dr_dir" ] && [ -w "$_dr_dir" ] || _dr_dir="${TMPDIR:-/tmp}"
  _dr_py="$(mktemp "${_dr_dir}/.nexus_dr_XXXXXX.py" 2>/dev/null)" || return 0
  cat <<'__NEXUS_DISK_RECLAIM__' > "$_dr_py"
import contextlib, fnmatch, json, os, re, shutil, stat, sys
from pathlib import Path

try:
    req_gb = max(0.0, float((os.environ.get("NEXUS_REQUIRED_DISK_GB") or "0").strip() or "0"))
except ValueError:
    req_gb = 0.0
if req_gb <= 0.0:
    sys.exit(0)

home = Path.home()
my_uid = os.getuid() if hasattr(os, "getuid") else None
run_dir = Path((os.environ.get("NEXUS_RUN_DIR") or "").strip() or (home / ".cache/colab-nexus/run"))
repo = (os.environ.get("NEXUS_CURRENT_REPO") or "").strip()
slug = re.sub(r"[^A-Za-z0-9._-]", "_", repo).strip("._") or ""
hf_dir_name = ("models--" + repo.replace("/", "--")) if "/" in repo else ""

def _safe_res(p):
    try:
        return Path(p).resolve()
    except (OSError, RuntimeError):
        return None

def _tree_bytes(p):
    tot = 0
    for root, _, files in os.walk(str(p), followlinks=False):
        for fn in files:
            with contextlib.suppress(OSError):
                fp = os.path.join(root, fn)
                if not os.path.islink(fp):
                    tot += os.path.getsize(fp)
    return tot

def _is_owned_dir(d):
    try:
        if d.is_symlink() or not d.is_dir():
            return False
        st = d.lstat()
        return my_uid is None or (st.st_uid == my_uid and (st.st_mode & 0o002) == 0)
    except OSError:
        return False

def _is_owned_reg(f):
    try:
        if f.is_symlink() or not f.is_file():
            return False
        st = f.lstat()
        return stat.S_ISREG(st.st_mode) and (my_uid is None or st.st_uid == my_uid)
    except OSError:
        return False

def _read_pid_file(p):
    try:
        fd = os.open(str(p), os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0))
    except OSError:
        return "", 0.0
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or (my_uid is not None and st.st_uid != my_uid):
            return "", 0.0
        raw = os.read(fd, 32).decode("ascii", errors="ignore").strip()
    except OSError:
        return "", 0.0
    finally:
        with contextlib.suppress(OSError):
            os.close(fd)
    if not (raw.isascii() and raw.isdigit()) or len(raw) > 7:
        return "", 0.0
    val = int(raw)
    return (str(val), st.st_mtime) if 1 < val <= 4194304 else ("", 0.0)

def _load_listen_ports(proc_root="/proc"):
    tables = [Path(proc_root, "net", n) for n in ("tcp", "tcp6")]
    if not any(t.is_file() for t in tables):
        return None
    ports = set()
    for t in tables:
        if not t.is_file():
            continue
        with contextlib.suppress(OSError):
            for ln in t.read_text(encoding="ascii", errors="ignore").splitlines()[1:]:
                cols = ln.split()
                if len(cols) > 3 and cols[3] == "0A" and ":" in cols[1]:
                    with contextlib.suppress(ValueError):
                        ports.add(int(cols[1].rsplit(":", 1)[1], 16))
    return ports

def _boot_time(proc_root="/proc"):
    p = Path(proc_root, "stat")
    if not p.is_file():
        return 0
    with contextlib.suppress(OSError, ValueError):
        for ln in p.read_text(encoding="ascii", errors="ignore").splitlines():
            if ln.startswith("btime "):
                return int(ln.split()[1])
    return 0

_listen_ports = _load_listen_ports()
_sys_btime = _boot_time()
_clk_tck = max(1, os.sysconf("SC_CLK_TCK") if hasattr(os, "sysconf") else 100)

def _port_is_active(port, pid_dirs, proc_root="/proc"):
    """与 mm_downloader._stale_path_file 同口径：仅监听中或存在未退出/未复用的同属主 PID 进程时视为活跃。"""
    if _listen_ports is None:
        return True
    if port in _listen_ports:
        return True
    for d in pid_dirs:
        pid, pid_mtime = _read_pid_file(d / f"nexus_port_{port}.pid")
        if not pid:
            continue
        pdir = Path(proc_root, pid)
        try:
            if not pdir.is_dir() or (my_uid is not None and pdir.lstat().st_uid != my_uid):
                continue
            pstat = pdir / "stat"
            if not pstat.is_file():
                continue
            fields = pstat.read_bytes().rsplit(b")", 1)[1].split()
            if not fields or fields[0] in (b"Z", b"X", b"x"):
                continue
            if _sys_btime > 0 and len(fields) > 19:
                if _sys_btime + int(fields[19]) / _clk_tck > pid_mtime + 2.0:
                    continue
            return True
        except (OSError, ValueError, IndexError):
            continue
    return False

def _is_locked(d):
    lp = d / ".nexus_download.lock"
    if not lp.exists() or lp.is_symlink():
        return False
    try:
        import fcntl
        fd = os.open(str(lp), os.O_RDWR | getattr(os, "O_NOFOLLOW", 0))
    except (ImportError, OSError):
        return False
    try:
        fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        fcntl.flock(fd, fcntl.LOCK_UN)
        return False
    except BlockingIOError:
        return True
    except OSError:
        return False
    finally:
        with contextlib.suppress(OSError):
            os.close(fd)

hf_hub = Path(os.environ.get("HF_HUB_CACHE") or (Path(os.environ["HF_HOME"]) / "hub" if os.environ.get("HF_HOME") else home / ".cache/huggingface/hub"))
def _existing_ancestor(p):
    cur = p
    for _ in range(16):
        if cur.exists():
            return cur
        if cur.parent == cur:
            break
        cur = cur.parent
    return home if home.exists() else Path("/")

probe_path = _existing_ancestor(hf_hub)
target_dev = probe_path.stat().st_dev
model_roots = [
    home / ".cache/colab-nexus/mm_models",
    home / ".cache/colab-nexus/gguf_models",
    home / ".cache/colab-nexus/strata_models",
    home / ".cache/colab-nexus/basalt_models",
    hf_hub,
    home / ".cache/modelscope/hub",
    Path("/tmp/nexus_mm_models"),
    Path("/tmp/nexus_gguf_models"),
    Path("/tmp/nexus_strata_models"),
    Path("/tmp/nexus_basalt_models"),
]
if my_uid is not None:
    model_roots.extend([
        Path(f"/tmp/colab-nexus-mm-models-{my_uid}"),
        Path(f"/tmp/colab-nexus-gguf-models-{my_uid}"),
        Path(f"/tmp/colab-nexus-strata-models-{my_uid}"),
        Path(f"/tmp/colab-nexus-basalt-models-{my_uid}"),
    ])
resolved_roots = {r for root in model_roots if _is_owned_dir(root) and (r := _safe_res(root)) is not None}

# 估算当前目标模型已缓存字节数（兼容新版 huggingface_hub 顶层共享 hub/blobs/<xx>/<hash> 软链架构），避免已命中缓存的大模型被误判缺盘。
hf_hub_res = _safe_res(hf_hub)
hf_shared_blobs_res = _safe_res(hf_hub / "blobs") if _is_owned_dir(hf_hub / "blobs") else None

def _hf_repo_cached_bytes(repo_dir):
    tot = _tree_bytes(repo_dir)
    if hf_shared_blobs_res is None:
        return tot
    seen_targets = set()
    blobs_d = repo_dir / "blobs"
    if _is_owned_dir(blobs_d):
        with contextlib.suppress(OSError):
            for entry in blobs_d.iterdir():
                if not entry.is_symlink():
                    continue
                tgt = _safe_res(entry)
                if tgt is None or tgt in seen_targets:
                    continue
                if os.path.commonpath([str(hf_shared_blobs_res), str(tgt)]) != str(hf_shared_blobs_res):
                    continue
                if _is_owned_reg(tgt):
                    seen_targets.add(tgt)
                    tot += tgt.lstat().st_size
    return tot

def _gc_orphan_hf_shared_blobs():
    """仅回收不再被任何存活 HF 仓库目录（models--*/datasets--*/spaces--*）引用的孤儿共享 blob，绝不伤害当前或共存模型缓存。"""
    if hf_hub_res is None or not _is_owned_dir(hf_hub / "blobs"):
        return 0
    s_blobs = _safe_res(hf_hub / "blobs")
    if s_blobs is None or s_blobs.parent != hf_hub_res:
        return 0
    live = set()
    with contextlib.suppress(OSError):
        for rd in hf_hub.iterdir():
            if not _is_owned_dir(rd) or not rd.name.startswith(("models--", "datasets--", "spaces--")):
                continue
            bd = rd / "blobs"
            if not _is_owned_dir(bd):
                continue
            for entry in bd.iterdir():
                if entry.is_symlink():
                    tgt = _safe_res(entry)
                    if tgt is not None and os.path.commonpath([str(s_blobs), str(tgt)]) == str(s_blobs):
                        live.add(tgt)
    freed = 0
    for root_d, _, files in os.walk(str(s_blobs), followlinks=False):
        for fn in files:
            if fn.endswith((".incomplete", ".lock")):
                continue
            fp = Path(root_d, fn)
            if not _is_owned_reg(fp):
                continue
            fp_res = _safe_res(fp)
            if fp_res is None or fp_res in live:
                continue
            with contextlib.suppress(OSError):
                sz = fp.lstat().st_size
                fp.unlink()
                freed += sz
    return freed

existing_bytes = 0
protected = set()
if hf_shared_blobs_res is not None:
    protected.add(hf_shared_blobs_res)
for root in model_roots:
    if not _is_owned_dir(root):
        continue
    r_res = _safe_res(root)
    is_hf_hub = (hf_hub_res is not None and r_res == hf_hub_res)
    for cand_name in filter(None, {slug, hf_dir_name}):
        cd = root / cand_name
        if _is_owned_dir(cd) and (r := _safe_res(cd)) is not None:
            protected.add(r)
            existing_bytes += (_hf_repo_cached_bytes(cd) if is_hf_hub else _tree_bytes(cd))

def _protect_path_under_roots(raw_path):
    cand = _safe_res(raw_path) if raw_path else None
    if cand is None:
        return
    for cur in (cand, *cand.parents):
        if cur.parent in resolved_roots:
            protected.add(cur)
            return

def _protect_model_id(mid):
    ms = re.sub(r"[^A-Za-z0-9._-]", "_", mid).strip("._")
    mh = ("models--" + mid.replace("/", "--")) if "/" in mid else ""
    for root in model_roots:
        for cn in filter(None, {ms, mh}):
            if (rp := _safe_res(root / cn)) is not None:
                protected.add(rp)

# 仅保护真正在监听或进程存活的同卡共存模型（覆盖私有运行目录与 /tmp/nexus_model_<port>.json），
# 对已死亡端口遗留的路径与元数据文件直接放行回收，杜绝旧模型爆盘卡死。
priv_run_dirs = []
for cand_dir in (run_dir, home / ".cache/colab-nexus/run", Path(f"/tmp/colab-nexus-run-{my_uid}") if my_uid is not None else None):
    if cand_dir is not None and _is_owned_dir(cand_dir) and cand_dir not in priv_run_dirs:
        priv_run_dirs.append(cand_dir)

scan_dirs = list(priv_run_dirs)
if Path("/tmp").is_dir() and not Path("/tmp").is_symlink() and Path("/tmp") not in scan_dirs:
    scan_dirs.append(Path("/tmp"))

for sdir in scan_dirs:
    pid_dirs = [sdir] + [d for d in priv_run_dirs if d != sdir]
    for pat in ("nexus_mm_path_*.txt", "nexus_strata_path_*.txt", "nexus_basalt_path_*.txt", "nexus_gguf_path_*.txt", "nexus_gguf_lora_*.txt", "nexus_gguf_draft_*.txt", "nexus_gguf_mmproj_*.txt"):
        with contextlib.suppress(OSError):
            for pf in sdir.glob(pat):
                m = re.fullmatch(r"nexus_(?:mm_path|strata_path|basalt_path|gguf_(?:path|lora|draft|mmproj))_(\d+)\.txt", pf.name)
                if not m or not _is_owned_reg(pf) or not _port_is_active(int(m.group(1)), pid_dirs):
                    continue
                with contextlib.suppress(OSError):
                    _protect_path_under_roots(pf.read_text(encoding="utf-8", errors="ignore").strip()[:4096])
    with contextlib.suppress(OSError):
        for smf in sdir.glob("nexus_strata_manifest_*.json"):
            m = re.fullmatch(r"nexus_strata_manifest_(\d+)\.json", smf.name)
            if not m or not _is_owned_reg(smf) or not _port_is_active(int(m.group(1)), pid_dirs):
                continue
            with contextlib.suppress(OSError, ValueError):
                s_raw = str(json.loads(smf.read_text(encoding="utf-8", errors="ignore")).get("shm_dir") or "").strip()
                if s_raw and (sp := _safe_res(s_raw)) is not None:
                    protected.add(sp)
    with contextlib.suppress(OSError):
        for mf in sdir.glob("nexus_model_*.json"):
            m = re.fullmatch(r"nexus_model_(\d+)\.json", mf.name)
            if not m or not _is_owned_reg(mf) or not _port_is_active(int(m.group(1)), pid_dirs):
                continue
            with contextlib.suppress(OSError, ValueError):
                mid = str(json.loads(mf.read_text(encoding="utf-8", errors="ignore")).get("model") or "").strip()
                if mid:
                    _protect_model_id(mid)

def _calc_remote_repo_bytes(siblings, is_gguf=False, ignore_pats=(), allow_pats=()):
    """按实际会拉取的文件估算远端体积：GGUF 桶或多量化 .gguf 仓严禁累加全仓（只下载单个量化档位），多模态仓严格按 allow_patterns 白名单与 ignore_patterns 黑名单过滤；含顶层 safetensors 权重仓自动忽略 original/* 与冗余旧格式大文件。"""
    if is_gguf or not siblings:
        return 0
    gguf_cnt = 0
    tot = 0
    allows = [p.strip() for p in (allow_pats or ()) if p and p.strip()]
    pats = [p.strip() for p in (ignore_pats or ()) if p and p.strip()]
    has_std_safetensors = any(
        (str(getattr(_s, "rfilename", None) or "").strip().lower().endswith(".safetensors")
         and not str(getattr(_s, "rfilename", None) or "").strip().lower().startswith("original/"))
        for _s in siblings
    )
    auto_redundant_pats = ("original/*", "*.gguf", "*.onnx", "*.msgpack", "*.h5", "flax_model*", "tf_model*", "*.bin", "*.pt", "*.pth", "consolidated.*") if (has_std_safetensors and not allows) else ()
    for _sib in siblings:
        fn = str(getattr(_sib, "rfilename", None) or "").strip()
        if fn and allows:
            base = fn.rsplit("/", 1)[-1]
            if not any(fnmatch.fnmatch(fn, pat) or fnmatch.fnmatch(base, pat) for pat in allows):
                continue
        if fn.lower().endswith(".gguf") and not allows:
            gguf_cnt += 1
            if gguf_cnt > 1:
                return 0
        if fn and (pats or auto_redundant_pats):
            base = fn.rsplit("/", 1)[-1]
            if any(fnmatch.fnmatch(fn, pat) or fnmatch.fnmatch(base, pat) for pat in pats):
                continue
            if auto_redundant_pats and any(fnmatch.fnmatch(fn.lower(), pat) or fnmatch.fnmatch(base.lower(), pat) for pat in auto_redundant_pats):
                continue
        _sz = getattr(_sib, "size", None)
        if _sz is None and isinstance(getattr(_sib, "lfs", None), dict):
            _sz = _sib.lfs.get("size", 0)
        tot += int(_sz or 0)
    return tot

is_gguf_bucket = bool((os.environ.get("NEXUS_GGUF_REPO") or os.environ.get("NEXUS_GGUF_QUANT") or "").strip())
is_strata_bucket = bool((os.environ.get("NEXUS_STRATA_REPO") or os.environ.get("NEXUS_STRATA_VARIANT") or "").strip())
is_basalt_bucket = bool((os.environ.get("NEXUS_BASALT_REPO") or os.environ.get("NEXUS_BASALT_VARIANT") or "").strip())
# 若存在旧版异常退出遗留的空闲 Strata /dev/shm 内存盘分载目录，无论根盘水位如何均优先回收，避免白占几十 GiB 系统内存。
_shm_root = Path((os.environ.get("NEXUS_STRATA_SHM_DIR") or "").strip() or "/dev/shm/colab-nexus-strata-shm")
if _is_owned_dir(_shm_root) and (_shm_res := _safe_res(_shm_root)) is not None:
    with contextlib.suppress(OSError):
        for _sd in _shm_root.iterdir():
            if not _is_owned_dir(_sd) or (slug and _sd.name == slug):
                continue
            _sd_res = _safe_res(_sd)
            if _sd_res is None or _sd_res.parent != _shm_res or _sd_res in protected or _is_locked(_sd):
                continue
            _ssz = _tree_bytes(_sd)
            shutil.rmtree(_sd, ignore_errors=True)
            if _ssz > 0:
                print(f"[磁盘预检] 已回收空闲 Strata 内存盘分载缓存 {_sd.name}（约 {_ssz / (1024 ** 3):.1f} GB）", flush=True)
allow_pats = [p.strip() for p in (os.environ.get("NEXUS_MM_ALLOW_PATTERNS") or "").split(",") if p.strip()]
ignore_pats = [p.strip() for p in (os.environ.get("NEXUS_MM_IGNORE_PATTERNS") or "").split(",") if p.strip()]
remote_bytes = 0
if not is_gguf_bucket and not is_strata_bucket and not is_basalt_bucket and repo and "/" in repo and req_gb < 50000:
    try:
        from huggingface_hub import HfApi
        _info = HfApi().repo_info(repo_id=repo, files_metadata=True, timeout=5)
        remote_bytes = _calc_remote_repo_bytes(getattr(_info, "siblings", None) or [], is_gguf=False, ignore_pats=ignore_pats, allow_pats=allow_pats)
    except Exception:
        remote_bytes = 0
req_bytes = max(int(req_gb * (1024 ** 3)), remote_bytes)
need_bytes = max(0, req_bytes - existing_bytes)
need_threshold = int(need_bytes * 1.05) if need_bytes > 0 else 0
free_bytes = shutil.disk_usage(str(probe_path)).free
if need_threshold <= 0 or free_bytes >= need_threshold:
    sys.exit(0)

print(f"[磁盘预检] 当前剩盘 {free_bytes / (1024 ** 3):.1f} GB，模型预计尚需 {need_threshold / (1024 ** 3):.1f} GB（需求 {req_bytes / (1024 ** 3):.1f} GB，已缓存 {existing_bytes / (1024 ** 3):.1f} GB），自动清理旧缓存...", flush=True)

# 1. 优先清理同分区包管理器与 Xet 下载缓存（uv / pip / xet），零风险释放数十 GB 空间。
_xet_env = (os.environ.get("HF_XET_CACHE") or "").strip()
_pkg_cands = [home / ".cache/uv", home / ".cache/pip", home / ".cache/huggingface/xet", hf_hub.parent / "xet"]
if _xet_env:
    _pkg_cands.append(Path(_xet_env))
_seen_pkg = set()
for pkg_cache in _pkg_cands:
    if free_bytes >= need_threshold:
        break
    if _is_owned_dir(pkg_cache) and (p_res := _safe_res(pkg_cache)) is not None and p_res not in _seen_pkg and pkg_cache.lstat().st_dev == target_dev:
        _seen_pkg.add(p_res)
        sz = _tree_bytes(pkg_cache)
        if sz > 0:
            shutil.rmtree(pkg_cache, ignore_errors=True)
            free_bytes = shutil.disk_usage(str(probe_path)).free
            print(f"[磁盘预检] 已清理临时工具缓存 {pkg_cache.name}（约 {sz / (1024 ** 3):.1f} GB），现剩 {free_bytes / (1024 ** 3):.1f} GB", flush=True)

# 2. 按最旧优先安全清理同分区非当前、非活跃、未持锁的旧模型缓存目录（HF Hub 仅允许清理 models--*/datasets--*/spaces--*，严禁整删共享 blobs/.locks 系统目录）。
if free_bytes < need_threshold:
    cands = []
    for root in model_roots:
        if not _is_owned_dir(root) or root.lstat().st_dev != target_dev:
            continue
        r_res = _safe_res(root)
        if r_res is None:
            continue
        is_hf_hub = (hf_hub_res is not None and r_res == hf_hub_res)
        with contextlib.suppress(OSError):
            for d in root.iterdir():
                if not _is_owned_dir(d):
                    continue
                if is_hf_hub and not d.name.startswith(("models--", "datasets--", "spaces--")):
                    continue
                d_res = _safe_res(d)
                if d_res is None or d_res.parent != r_res or d_res in protected:
                    continue
                if d.lstat().st_dev != target_dev or _is_locked(d):
                    continue
                cands.append((d.lstat().st_mtime, d, is_hf_hub))
    cands.sort(key=lambda item: item[0])
    removed_hf_repo = False
    for _, old_dir, is_hf_repo in cands:
        if free_bytes >= need_threshold:
            break
        if _is_locked(old_dir):
            continue
        sz = _hf_repo_cached_bytes(old_dir) if is_hf_repo else _tree_bytes(old_dir)
        shutil.rmtree(old_dir, ignore_errors=True)
        if is_hf_repo:
            removed_hf_repo = True
            _gc_orphan_hf_shared_blobs()
        free_bytes = shutil.disk_usage(str(probe_path)).free
        print(f"[磁盘预检] 已回收旧模型缓存 {old_dir.name}（约 {sz / (1024 ** 3):.1f} GB），现剩 {free_bytes / (1024 ** 3):.1f} GB", flush=True)
    if free_bytes < need_threshold and not removed_hf_repo:
        orphan_freed = _gc_orphan_hf_shared_blobs()
        if orphan_freed > 0:
            free_bytes = shutil.disk_usage(str(probe_path)).free
            print(f"[磁盘预检] 已清理无引用的孤儿共享权重对象（约 {orphan_freed / (1024 ** 3):.1f} GB），现剩 {free_bytes / (1024 ** 3):.1f} GB", flush=True)

if free_bytes < need_threshold:
    print(f"[磁盘预检] 磁盘空间不足拦截：模型预计尚需约 {need_threshold / (1024 ** 3):.1f} GB（标称 {req_gb:.1f} GB），自动回收旧缓存后云卡仍仅剩 {free_bytes / (1024 ** 3):.1f} GB，已提前中止避免爆盘。", file=sys.stderr, flush=True)
    sys.exit(22)
__NEXUS_DISK_RECLAIM__
  NEXUS_REQUIRED_DISK_GB="$req_gb" NEXUS_CURRENT_REPO="$cur_repo" NEXUS_RUN_DIR="${NEXUS_RUN_DIR:-}" python3 "$_dr_py" || _dr_rc=$?
  rm -f -- "$_dr_py" 2>/dev/null || true
  return "$_dr_rc"
}
