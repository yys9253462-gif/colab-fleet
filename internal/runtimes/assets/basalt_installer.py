"""星穹算力台：锁版本受审 Basalt v0.12.0（NVIDIA Blackwell sm_120/sm_121 专属）安全安装器。"""
import contextlib, hashlib, json, os, re, shutil, subprocess, sys, tarfile, tempfile, urllib.request
from pathlib import Path
from urllib.parse import urlsplit

PINNED_VERSION, USER_AGENT, INSTALL_LOCK_NAME = "v0.12.0", "colab-nexus-basalt/2.2.92", ".nexus_basalt_install.lock"
ALLOWED_HOSTS = {"github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"}
MAX_DOWNLOAD_BYTES, MAX_EXTRACT_BYTES, MAX_EXTRACT_MEMBERS = int(0.5 * (1024 ** 3)), int(2.0 * (1024 ** 3)), 30000
DEFAULT_MIN_INSTALL_DISK_BYTES = int(2.0 * (1024 ** 3))
MIN_COMPUTE_CAP, MIN_DRIVER_VERSION = (12, 0), (580, 95, 5)
EXIT_ARCH_INCOMPATIBLE, EXIT_DRIVER_INCOMPATIBLE = 78, 21

# 锁死官方 Basalt v0.12.0 受审归档清单（与上游 Release 逐字节对齐）
BASALT_ARCHIVE = {
    "name": "basalt-v0.12.0-linux-x64.tar.gz", "version": "v0.12.0", "bytes": 88526560,
    "url": "https://github.com/jesdga95/basalt/releases/download/v0.12.0/basalt-v0.12.0-linux-x64.tar.gz",
    "sha256": "c8366c300cf896b3bf5221b9a15a52dae27735c1429af51ae7b4712e5f948244",
}

class ArchIncompatibleError(RuntimeError):
    """宿主机主显卡非 NVIDIA Blackwell（compute_cap < 12.0）时抛出，对应退出码 78。"""

class DriverIncompatibleError(RuntimeError):
    """宿主机 NVIDIA 驱动缺失或低于 580.95.05 时抛出，对应退出码 21。"""

def is_safe_url(url):
    try:
        p = urlsplit((url or "").strip()); port = p.port
    except ValueError: return False
    return p.scheme == "https" and p.username is None and p.password is None and port in (None, 443) and (p.hostname or "").lower() in ALLOWED_HOSTS

class _SafeRedirectHandler(urllib.request.HTTPRedirectHandler):
    """逐跳校验 HTTP 重定向目标仍处于官方受审域名白名单内。"""
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not is_safe_url(newurl): raise ValueError(f"下载被重定向到白名单外地址，已拦截: {newurl}")
        return super().redirect_request(req, fp, code, msg, headers, newurl)

def _safe_urlopen(req, timeout=180):
    return urllib.request.build_opener(_SafeRedirectHandler()).open(req, timeout=timeout)

def _safe_resolve(path):
    try: return Path(path).resolve()
    except (OSError, RuntimeError): return None

def _has_symlink_in_chain(path):
    for cur in (Path(path), *Path(path).parents):
        try:
            if cur.is_symlink(): return True
        except OSError: return True
    return False

def _is_safe_writable_dir(path, my_uid=None, create_mode=0o700):
    p, raw = Path(path), str(Path(path))
    if not p.is_absolute() or ".." in p.parts or raw.startswith("//") or p in (Path("/"), Path("/tmp")): return False
    chain = list(reversed((p, *p.parents)))
    for anc in chain:
        try:
            if anc.is_symlink() or (anc != p and anc.exists() and my_uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0): return False
        except OSError: return False
    try:
        for d in (x for x in chain if not x.exists()):
            if d.is_symlink(): return False
            d.mkdir(mode=create_mode, exist_ok=True)
            if os.name == "posix": os.chmod(d, create_mode)
        if p.is_symlink() or not p.is_dir() or (my_uid is not None and (p.lstat().st_uid != my_uid or (p.lstat().st_mode & 0o022) != 0)): return False
        os.rmdir(tempfile.mkdtemp(prefix=".nexus-probe-", dir=str(p)))
        return True
    except OSError: return False

def resolve_install_root(primary=None, my_uid=None):
    """优先安装至 /opt/nexus-basalt，无写权时回退 $HOME/.local/opt/nexus-basalt 与私有目录。"""
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    prim = Path(primary) if primary is not None else Path("/opt/nexus-basalt")
    if _is_safe_writable_dir(prim, my_uid=uid): return prim
    try: home = Path.home()
    except RuntimeError: home = None
    if home is not None and home.is_absolute() and home not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(home) and home.is_dir():
        try: owner_ok = uid is None or home.lstat().st_uid == uid
        except OSError: owner_ok = False
        if owner_ok and _is_safe_writable_dir(fb := home / ".local" / "opt" / "nexus-basalt", my_uid=uid): return fb
    if (run_dir := (os.environ.get("NEXUS_RUN_DIR") or "").strip()) and _is_safe_writable_dir(rb := Path(run_dir) / "basalt-bin", my_uid=uid): return rb
    u = uid if uid is not None else 0
    fb_tmp = Path(f"/tmp/colab-nexus-basalt-{u}") if os.name == "posix" else Path(tempfile.gettempdir()) / f"colab-nexus-basalt-{u}"
    if _is_safe_writable_dir(fb_tmp, my_uid=uid): return fb_tmp
    raise RuntimeError("未能找到当前用户安全可写的 Basalt 安装目录")

def open_install_lock(base_root):
    try: import fcntl
    except ImportError: return None
    fd = os.open(str(Path(base_root) / INSTALL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try: fcntl.flock(fd, fcntl.LOCK_EX)
    except OSError: os.close(fd); raise
    return fd

def parse_compute_cap(text):
    m = re.search(r"\b(\d{1,2})\.(\d{1,2})\b", str(text or ""))
    return (int(m.group(1)), int(m.group(2))) if m else None

def parse_driver_version(text):
    m = re.search(r"\b(\d{3,4})\.(\d{1,3})(?:\.(\d{1,3}))?\b", str(text or ""))
    return (int(m.group(1)), int(m.group(2)), int(m.group(3) or 0)) if m else None

def detect_primary_gpu():
    """调用 nvidia-smi 查询主显卡的 compute_cap、驱动版本与型号名称。"""
    cmd = ["nvidia-smi", "--query-gpu=compute_cap,driver_version,name", "--format=csv,noheader"]
    with contextlib.suppress(Exception):
        res = subprocess.run(cmd, capture_output=True, text=True, timeout=8, check=False)
        for ln in (res.stdout or "").splitlines():
            parts = [s.strip() for s in ln.split(",", 2)]
            if len(parts) >= 2:
                cap, drv, name = parse_compute_cap(parts[0]), parse_driver_version(parts[1]), (parts[2] if len(parts) >= 3 else "")
                if cap is not None or drv is not None: return cap, drv, name
    return None, None, ""

SM100_GPU_RE = re.compile(r"(?:^|[^a-z0-9])(?:g?b[123]00|b40|sm_?10[03])(?:$|[^a-z0-9])", re.IGNORECASE)
SM120_GPU_RE = re.compile(r"(?:^|[^a-z0-9])(?:g4|rtx\s*pro\s*6000|pro\s*6000|rtx\s*50\d{2}|rtx50\d{2}|rtx\s*50|gb10|dgx\s*spark|sm_?12[01])(?:$|[^a-z0-9])", re.IGNORECASE)

def is_sm120_gpu_name(gpu_name):
    """严格判定显卡型号名是否属于 SM120/SM121 Blackwell（硬拒绝 B100/B200/B300/GB200/GB300/B40 及泛词 Blackwell）。"""
    label = str(gpu_name or "").strip()
    if not label or SM100_GPU_RE.search(label):
        return False
    return bool(SM120_GPU_RE.search(label))

def check_hardware_gate(compute_cap, driver_ver, gpu_name=""):
    """强制校验 SM120/SM121 Blackwell 架构门槛（compute_cap >= 12.0，硬拒 SM100/103 B/GB 系列，退出码 78）与驱动门槛（>= 580.95.05）。"""
    label = str(gpu_name or "").strip() or "未知显卡"
    if SM100_GPU_RE.search(label):
        raise ArchIncompatibleError(f"架构不兼容：检测到主卡 {label} 属于数据中心 SM100/SM103 架构（B100/B200/B300/GB200/GB300/B40），Basalt v0.12.0 仅支持 SM120/SM121（compute_cap >= 12.0，如 G4/RTX PRO 6000/RTX 50 系列），请改用 Strata 或 GGUF 配方")
    if compute_cap is None:
        raise ArchIncompatibleError("架构不兼容：未检测到可用的 NVIDIA SM120/SM121 显卡，Basalt v0.12.0 严格要求 compute_cap >= 12.0（sm_120/sm_121），请改用 G4 Blackwell 云卡或换用 Strata/GGUF 配方")
    if compute_cap < MIN_COMPUTE_CAP:
        raise ArchIncompatibleError(f"架构不兼容：检测到主卡 {label} 计算能力为 {compute_cap[0]}.{compute_cap[1]}（低于 SM120 门槛 12.0 / sm_120），Basalt v0.12.0 仅支持 NVIDIA SM120/SM121 Blackwell（G4/RTX PRO 6000/RTX 50 系列）显卡，请改用 Strata 或 GGUF 配方")
    if driver_ver is None:
        raise DriverIncompatibleError("驱动不兼容：未检测到 NVIDIA 显卡驱动，Basalt v0.12.0 要求 Linux 驱动版本 >= 580.95.05（too old for Basalt），请升级驱动或更换云卡")
    if driver_ver < MIN_DRIVER_VERSION:
        drv_str = f"{driver_ver[0]}.{driver_ver[1]:02d}.{driver_ver[2]:02d}"
        raise DriverIncompatibleError(f"驱动版本过旧：当前宿主机 NVIDIA 驱动 {drv_str} 低于 Basalt v0.12.0 最低要求 580.95.05（too old for Basalt），请升级驱动至 >= 580.95.05 后重试")

def find_cublas13_dirs(extra_roots=()):
    """搜索系统 CUDA 13 库目录与私有虚拟环境中的 libcublas.so.13 所在目录。"""
    cands = [Path(d) for d in (os.environ.get("LD_LIBRARY_PATH") or "").split(":") if d.strip()]
    cands.extend([Path("/usr/lib64-nvidia"), Path("/usr/local/cuda/lib64"), Path("/usr/lib/x86_64-linux-gnu"), Path("/usr/lib64")])
    for base in (Path("/usr/local"), Path("/usr/lib"), Path("/usr/local/lib")):
        if base.is_dir():
            with contextlib.suppress(OSError):
                cands.extend(sorted(base.glob("cuda-13*/lib64")))
                cands.extend(sorted(base.glob("python*/dist-packages/nvidia/*/lib")))
    for root in extra_roots or ():
        if (rp := Path(root)).is_dir():
            with contextlib.suppress(OSError):
                cands.extend(hit.parent for hit in sorted(rp.rglob("libcublas.so.13")))
    found, seen = [], set()
    for d in cands:
        if (d / "libcublas.so.13").exists() and (key := str(d)) not in seen:
            seen.add(key); found.append(key)
    return found

def ensure_cublas13(base_root, basalt_dir=None):
    """探测 libcublas.so.13；若系统缺失则在私有 .venv 自动安装 nvidia-cublas-cu13 并返回库目录。"""
    venv_dir = Path(base_root) / ".cublas13-venv"
    if (dirs := find_cublas13_dirs([p for p in (basalt_dir, venv_dir) if p is not None])): return dirs
    uv_bin = shutil.which("uv")
    print("[Basalt 安装] 未在系统路径检测到 libcublas.so.13，正在私有虚拟环境自动安装 nvidia-cublas-cu13...", flush=True)
    vpy = venv_dir / "bin" / "python"
    if uv_bin:
        if not vpy.exists(): subprocess.run([uv_bin, "venv", str(venv_dir)], check=True)
        subprocess.run([uv_bin, "pip", "install", "--python", str(vpy), "nvidia-cublas-cu13"], check=True)
    else:
        if not vpy.exists(): subprocess.run([sys.executable, "-m", "venv", str(venv_dir)], check=True)
        subprocess.run([str(vpy), "-m", "pip", "install", "--disable-pip-version-check", "--no-input", "-q", "nvidia-cublas-cu13"], check=True)
    dirs = find_cublas13_dirs([p for p in (venv_dir, basalt_dir) if p is not None])
    if not dirs: raise RuntimeError("已尝试安装 nvidia-cublas-cu13 但仍未定位到 libcublas.so.13，请确认网络或 CUDA 13 运行库")
    return dirs

def download_stream(url, dst_path, want_sha256, expected_bytes=0, opener=None):
    """白名单流式下载并边写边算 64 位 SHA-256，强校验哈希与精确字节数。"""
    if not is_safe_url(url): raise ValueError(f"下载地址不在官方白名单内: {url}")
    want = str(want_sha256 or "").strip().lower()
    if not re.fullmatch(r"[0-9a-f]{64}", want): raise ValueError("缺少合法 64 位 SHA-256 锁定摘要，拒绝安装未验签二进制")
    req, open_fn = urllib.request.Request(url, headers={"User-Agent": USER_AGENT}), (opener or _safe_urlopen)
    total, hasher, dst = 0, hashlib.sha256(), Path(dst_path)
    try:
        with open_fn(req, timeout=180) as resp, open(dst, "wb") as fp:
            final_url = resp.geturl() if hasattr(resp, "geturl") else url
            if not is_safe_url(final_url): raise ValueError(f"下载被重定向到白名单外地址: {final_url}")
            while (chunk := resp.read(131072)):
                total += len(chunk)
                if total > MAX_DOWNLOAD_BYTES: raise ValueError(f"下载包体积超过 {MAX_DOWNLOAD_BYTES / (1024 ** 2):.0f} MiB 安全上限")
                hasher.update(chunk); fp.write(chunk)
        got_sha = hasher.hexdigest().lower()
        if got_sha != want: raise ValueError(f"checksum mismatch：Basalt 下载包 SHA-256 校验失败（期望 {want[:16]}...，实际 {got_sha[:16]}...）")
        if expected_bytes > 0 and total != int(expected_bytes): raise ValueError(f"checksum mismatch：Basalt 下载包字节数不符（期望 {expected_bytes}，实际 {total}）")
    except Exception:
        with contextlib.suppress(OSError): dst.unlink()
        raise
    print(f"[Basalt 安装] 预编译包 SHA-256 验签通过（{total / (1024 ** 2):.1f} MiB）", flush=True)

def safe_extract(archive_path, target_dir):
    """防路径穿越、防越界软硬链、防设备节点与体积熔断的安全 tar.gz 解包。"""
    dest_real = _safe_resolve(target_dir)
    if dest_real is None: raise ValueError("解压目标路径异常")
    dest_real.mkdir(parents=True, exist_ok=True); dest_str = str(dest_real)
    def _inside(p):
        try: return p is not None and os.path.commonpath([dest_str, str(p)]) == dest_str
        except ValueError: return False
    def _no_sym_anc(tp):
        cur = dest_real
        for part in tp.relative_to(dest_real).parts[:-1]:
            cur = cur / part
            if cur.is_symlink(): raise ValueError(f"解压中间目录命中符号链接，已拦截: {cur}")
    def _prep(tp):
        _no_sym_anc(tp); tp.parent.mkdir(parents=True, exist_ok=True)
        if tp.is_symlink() or tp.exists(): tp.unlink()
    with tarfile.open(str(archive_path), "r:gz") as tf:
        members = tf.getmembers()
        if len(members) > MAX_EXTRACT_MEMBERS: raise ValueError(f"归档成员数超限（{len(members)} > {MAX_EXTRACT_MEMBERS}）")
        validated, header_bytes = [], 0
        for m in members:
            if m.isdev() or m.ischr() or m.isblk() or m.isfifo(): raise ValueError(f"归档包含非法设备或管道节点: {m.name}")
            raw_name = (m.name or "").strip()
            if not raw_name or raw_name in {".", "./"}: continue
            if raw_name.startswith(("/", "\\")) or "\\" in raw_name or ":" in raw_name: raise ValueError(f"归档包含非法绝对或跨盘路径: {raw_name}")
            parts = [s for s in raw_name.split("/") if s and s != "."]
            if not parts or any(s == ".." for s in parts): raise ValueError(f"路径穿越拦截: {raw_name}")
            tp = dest_real.joinpath(*parts)
            if not _inside(Path(os.path.normpath(str(tp)))): raise ValueError(f"越界成员拦截: {raw_name}")
            if m.issym():
                lr = (m.linkname or "").strip()
                if not lr or lr.startswith(("/", "\\")) or "\\" in lr or ":" in lr or not _inside(Path(os.path.normpath(str(tp.parent / lr)))):
                    raise ValueError(f"非法或越界符号链接拦截: {raw_name} -> {lr}")
            elif m.islnk():
                lr = (m.linkname or "").strip()
                lp = [s for s in lr.split("/") if s and s != "."]
                if not lr or lr.startswith(("/", "\\")) or "\\" in lr or ":" in lr or any(s == ".." for s in lp) or not _inside(Path(os.path.normpath(str(dest_real.joinpath(*lp))))):
                    raise ValueError(f"非法或越界硬链接拦截: {raw_name} -> {lr}")
            elif m.isfile():
                header_bytes += max(0, int(m.size or 0))
                if header_bytes > MAX_EXTRACT_BYTES: raise ValueError(f"解压体积超过 {MAX_EXTRACT_BYTES / (1024 ** 3):.1f} GiB 安全上限")
            validated.append((m, tp))
        written = 0
        for m, tp in validated:
            if m.isdir():
                _no_sym_anc(tp)
                if tp.is_symlink(): raise ValueError(f"目录位置存在符号链接: {m.name}")
                tp.mkdir(parents=True, exist_ok=True)
            elif m.isfile():
                _prep(tp)
                if (sf := tf.extractfile(m)) is not None:
                    with sf, open(tp, "wb") as df:
                        while (buf := sf.read(65536)):
                            written += len(buf)
                            if written > MAX_EXTRACT_BYTES: raise ValueError("流式解压体积超限，已熔断")
                            df.write(buf)
                    if (mb := int(m.mode or 0o644) & 0o755):
                        with contextlib.suppress(OSError): os.chmod(tp, mb)
            elif m.issym():
                _prep(tp); os.symlink(m.linkname, tp)
                if not _inside(_safe_resolve(tp)):
                    with contextlib.suppress(OSError): tp.unlink()
                    raise ValueError(f"链式越界符号链接拦截: {m.name}")
            elif m.islnk():
                lt = _safe_resolve(dest_real.joinpath(*[s for s in m.linkname.split("/") if s and s != "."]))
                if lt is not None and _inside(lt) and lt.exists() and not lt.is_symlink(): _prep(tp); os.link(lt, tp)

def _build_env(lib_dirs):
    env, clean = dict(os.environ), [str(d) for d in (lib_dirs or ()) if str(d).strip()]
    if clean: env["LD_LIBRARY_PATH"] = ":".join(clean) + (":" + env["LD_LIBRARY_PATH"] if env.get("LD_LIBRARY_PATH") else "")
    return env

def _locate_basalt(root):
    bins = sorted([p for p in Path(root).rglob("basalt") if p.is_file() and not p.is_symlink() and p.parent.name == "bin"], key=lambda p: len(str(p)))
    if not bins: raise RuntimeError("Basalt 解压结果缺少 bin/basalt 可执行文件")
    b_bin = bins[0]; os.chmod(b_bin, 0o755)
    return b_bin, b_bin.parent.parent

def _sync_and_doctor(basalt_bin, basalt_dir, lib_dirs):
    env, uv_bin = _build_env(lib_dirs), shutil.which("uv")
    if uv_bin and ((basalt_dir / "pyproject.toml").is_file() or (basalt_dir / "uv.lock").is_file()):
        print("[Basalt 安装] 正在执行 uv sync 对齐 Python 辅助依赖...", flush=True)
        res_sync = subprocess.run([uv_bin, "sync", "--no-dev"], cwd=str(basalt_dir), env=env, capture_output=True, text=True, timeout=300, check=False)
        if res_sync.returncode != 0:
            detail = ((res_sync.stderr or res_sync.stdout or "").strip().splitlines() or [f"exit={res_sync.returncode}"])[0][:200]
            raise RuntimeError(f"Basalt uv sync 依赖同步失败: {detail}")
    print("[Basalt 安装] 正在执行 bin/basalt doctor 环境与显卡自检...", flush=True)
    res_doc = subprocess.run([str(basalt_bin), "doctor"], cwd=str(basalt_dir), env=env, capture_output=True, text=True, timeout=45, check=False)
    if res_doc.returncode != 0:
        detail = ((res_doc.stderr or res_doc.stdout or "").strip().splitlines() or [f"exit={res_doc.returncode}"])[0][:220]
        raise RuntimeError(f"bin/basalt doctor 自检未通过: {detail}")

def _write_json_atomic(path, obj):
    p = Path(path)
    if _has_symlink_in_chain(p.parent) or p.is_symlink(): raise ValueError(f"元数据输出路径存在符号链接: {p}")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(p.parent), prefix=f".{p.name}.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix": os.chmod(tmp_path, 0o600)
            tf.write((json.dumps(obj, ensure_ascii=False, indent=2) + "\n").encode("utf-8"))
        os.replace(tmp_path, p); tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError): os.unlink(tmp_path)

def main():
    cap, drv, gpu_name = detect_primary_gpu()
    check_hardware_gate(cap, drv, gpu_name)
    drv_str = f"{drv[0]}.{drv[1]:02d}.{drv[2]:02d}"
    print(f"[Basalt 安装] 硬件门禁通过：主卡 {gpu_name or 'Blackwell'}（compute_cap={cap[0]}.{cap[1]}，驱动={drv_str}），锁定版本 {PINNED_VERSION}", flush=True)
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    base_root = resolve_install_root(my_uid=my_uid)
    lock_fd = open_install_lock(base_root)
    try:
        install_root, marker, reused = base_root / f"basalt-{PINNED_VERSION}", base_root / f"basalt-{PINNED_VERSION}" / ".nexus_installed.json", False
        if install_root.is_dir() and not install_root.is_symlink() and marker.is_file() and not marker.is_symlink():
            with contextlib.suppress(Exception):
                if json.loads(marker.read_text(encoding="utf-8")).get("sha256") == BASALT_ARCHIVE["sha256"]:
                    b_bin, b_dir = _locate_basalt(install_root); lib_dirs = ensure_cublas13(base_root, b_dir)
                    _sync_and_doctor(b_bin, b_dir, lib_dirs)
                    print(f"[Basalt 安装] 复用已验签 Basalt {PINNED_VERSION}：{b_bin}", flush=True); reused = True
        if not reused:
            if (free_b := shutil.disk_usage(str(base_root)).free) < DEFAULT_MIN_INSTALL_DISK_BYTES:
                raise RuntimeError(f"磁盘空间不足（当前 {free_b / (1024 ** 3):.2f} GB，安装 Basalt 至少需 {DEFAULT_MIN_INSTALL_DISK_BYTES / (1024 ** 3):.2f} GB）")
            staging = Path(tempfile.mkdtemp(prefix=".staging-basalt-", dir=str(base_root)))
            if os.name == "posix": os.chmod(staging, 0o700)
            try:
                with tempfile.TemporaryDirectory(prefix="nexus-basalt-dl-", dir=str(base_root)) as td:
                    tar_p = Path(td) / BASALT_ARCHIVE["name"]
                    print(f"[Basalt 安装] 正在下载受审包 {BASALT_ARCHIVE['name']}...", flush=True)
                    download_stream(BASALT_ARCHIVE["url"], tar_p, BASALT_ARCHIVE["sha256"], BASALT_ARCHIVE["bytes"])
                    safe_extract(tar_p, staging); _locate_basalt(staging); backup = None
                    if install_root.exists():
                        backup = base_root / f".backup-basalt-{os.getpid()}"; shutil.rmtree(backup, ignore_errors=True); os.replace(install_root, backup)
                    try:
                        os.replace(staging, install_root); staging = None
                        b_bin, b_dir = _locate_basalt(install_root); lib_dirs = ensure_cublas13(base_root, b_dir)
                        _sync_and_doctor(b_bin, b_dir, lib_dirs)
                        _write_json_atomic(marker, {"sha256": BASALT_ARCHIVE["sha256"], "version": PINNED_VERSION, "basalt_bin": str(b_bin), "basalt_dir": str(b_dir), "cublas_lib_dirs": lib_dirs})
                    except Exception:
                        if install_root.exists(): shutil.rmtree(install_root, ignore_errors=True)
                        if backup is not None and backup.exists():
                            with contextlib.suppress(OSError): os.replace(backup, install_root)
                        raise
                    if backup is not None: shutil.rmtree(backup, ignore_errors=True)
            finally:
                if staging is not None and staging.exists(): shutil.rmtree(staging, ignore_errors=True)
        meta = {"pinned_version": PINNED_VERSION, "install_root": str(base_root), "basalt_dir": str(b_dir), "basalt_bin": str(b_bin), "cublas_lib_dirs": lib_dirs, "ld_library_path": ":".join(lib_dirs), "compute_cap": f"{cap[0]}.{cap[1]}", "driver_version": drv_str, "gpu_name": gpu_name}
        if (meta_file := (os.environ.get("NEXUS_BASALT_INSTALL_META") or "").strip()): _write_json_atomic(meta_file, meta)
        print(f"[Basalt 安装] 锁定版本 {PINNED_VERSION} 就绪：{meta['basalt_bin']}", flush=True)
    finally:
        if lock_fd is not None:
            with contextlib.suppress(OSError): os.close(lock_fd)

if __name__ == "__main__":
    try: main()
    except ArchIncompatibleError as exc: print(f"[架构不兼容] {exc}", file=sys.stderr, flush=True); sys.exit(EXIT_ARCH_INCOMPATIBLE)
    except DriverIncompatibleError as exc: print(f"[硬件不兼容] {exc}", file=sys.stderr, flush=True); sys.exit(EXIT_DRIVER_INCOMPATIBLE)
    except Exception as exc: print(f"[Basalt 安装失败] {type(exc).__name__}: {str(exc)[:240]}", file=sys.stderr, flush=True); sys.exit(1)
