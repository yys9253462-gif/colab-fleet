"""星穹算力台：锁版本受审 Strata 控制包与形态引擎安全安装器（严禁下载执行远端 install.sh）。"""
import contextlib, hashlib, json, os, re, shutil, subprocess, sys, tarfile, tempfile, urllib.request
from pathlib import Path
from urllib.parse import urlsplit

PINNED_VERSION, USER_AGENT, INSTALL_LOCK_NAME = "v0.2.44", "colab-nexus-strata/2.2.83", ".nexus_strata_install.lock"
ALLOWED_HOSTS = {"github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"}
MAX_DOWNLOAD_BYTES, MAX_EXTRACT_BYTES, MAX_EXTRACT_MEMBERS = int(1.6 * (1024 ** 3)), int(3.5 * (1024 ** 3)), 40000
DEFAULT_MIN_INSTALL_DISK_BYTES = int(4.0 * (1024 ** 3))
DRIVER_MIN_CUDA13, DRIVER_MIN_CUDA12, EXIT_DRIVER_INCOMPATIBLE = (580, 65), (575, 51), 21

# 锁死官方 v0.2.44 受审二进制清单（与官方 SHA256SUMS.txt / strata-feed.json 逐字节对齐）
CONTROL_SPEC = {
    "name": "strata-control-0.1.96-linux-x86_64.tar.gz", "version": "0.1.96", "bytes": 97197199,
    "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.44/strata-control-0.1.96-linux-x86_64.tar.gz",
    "sha256": "44ed657d2937d18c30d934616429eb80455b0022ce7f9cb01dc7719a65bfdc88",
}
ENGINE_SPECS = {
    "nemochonk": {
        "bin_names": ("strata-nemochonk",), "version": "0.1.96",
        "cuda13": {
            "name": "strata-nemochonk-0.1.96-linux-x86_64-cuda-cuda13.tar.gz", "bytes": 592561907, "min_driver": DRIVER_MIN_CUDA13,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.44/strata-nemochonk-0.1.96-linux-x86_64-cuda-cuda13.tar.gz",
            "sha256": "c37467ac11654083f82c10183945128e0c2c4d12ed39cd00698f7277f2c62441",
        },
        "cuda12": {
            "name": "strata-nemochonk-0.1.96-linux-x86_64-cuda-cuda12.tar.gz", "bytes": 867255115, "min_driver": DRIVER_MIN_CUDA12,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.44/strata-nemochonk-0.1.96-linux-x86_64-cuda-cuda12.tar.gz",
            "sha256": "4d4bc77cd6c532816a37cbff185d5536a8717e30c2da6ed9f9a650ffed94df08",
        },
    },
    "qwen38": {
        "bin_names": ("strata-engine", "strata"), "version": "0.1.94",
        "cuda13": {
            "name": "strata-engine-0.1.94-linux-x86_64-cuda-cuda13.tar.gz", "bytes": 627649630, "min_driver": DRIVER_MIN_CUDA13,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.42/strata-engine-0.1.94-linux-x86_64-cuda-cuda13.tar.gz",
            "sha256": "67a45d7d7e1c9b5e15f13ee402eae61053db774ef8bf48f707d7fbeb00120740",
        },
        "cuda12": {
            "name": "strata-engine-0.1.94-linux-x86_64-cuda-cuda12.tar.gz", "bytes": 932841966, "min_driver": DRIVER_MIN_CUDA12,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.42/strata-engine-0.1.94-linux-x86_64-cuda-cuda12.tar.gz",
            "sha256": "d0e042c84f7033902ebb42336cf31bd5330564ad9edef7791a0fafae67aa1260",
        },
    },
    "hy4": {
        "bin_names": ("strata-hy4",), "version": "0.1.95",
        "cuda13": {
            "name": "strata-hy4-0.1.95-linux-x86_64-cuda-cuda13.tar.gz", "bytes": 603867607, "min_driver": DRIVER_MIN_CUDA13,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.43/strata-hy4-0.1.95-linux-x86_64-cuda-cuda13.tar.gz",
            "sha256": "ae293c55eaab9684e52d5f39f22a1ea230ee590da3f6c2a71ff51d2216675a38",
        },
        "cuda12": {
            "name": "strata-hy4-0.1.95-linux-x86_64-cuda-cuda12.tar.gz", "bytes": 870332066, "min_driver": DRIVER_MIN_CUDA12,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.43/strata-hy4-0.1.95-linux-x86_64-cuda-cuda12.tar.gz",
            "sha256": "d1dc1681f3b7be39ffaeafec9090a17e76827085593beee34f4717e35a4b08b2",
        },
    },
    "ling32": {
        "bin_names": ("strata-ling32",), "version": "0.1.83",
        "cuda13": {
            "name": "strata-ling32-0.1.83-linux-x86_64-cuda-cuda13.tar.gz", "bytes": 53905012, "min_driver": DRIVER_MIN_CUDA13,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.33/strata-ling32-0.1.83-linux-x86_64-cuda-cuda13.tar.gz",
            "sha256": "1651e35c220a65a66128c80ea9a659bf7778bdbd1640b1a132ac6f414182c110",
        },
        "cuda12": {
            "name": "strata-ling32-0.1.83-linux-x86_64-cuda-cuda12.tar.gz", "bytes": 89316668, "min_driver": DRIVER_MIN_CUDA12,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.33/strata-ling32-0.1.83-linux-x86_64-cuda-cuda12.tar.gz",
            "sha256": "bfe47d3ed4df47f8fdf7ac42e4124b6fabb51ed32ad46b1dfca4f5bc7c78def0",
        },
    },
    "dsv41": {
        "bin_names": ("strata-dsv41",), "version": "0.1.94",
        "cuda13": {
            "name": "strata-dsv41-0.1.94-linux-x86_64-cuda-cuda13.tar.gz", "bytes": 476366818, "min_driver": DRIVER_MIN_CUDA13,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.42/strata-dsv41-0.1.94-linux-x86_64-cuda-cuda13.tar.gz",
            "sha256": "27101289dbaf8c0158a03def55feb7ae481880bcb7b6e93f94ed0e565de1922a",
        },
        "cuda12": {
            "name": "strata-dsv41-0.1.94-linux-x86_64-cuda-cuda12.tar.gz", "bytes": 684673995, "min_driver": DRIVER_MIN_CUDA12,
            "url": "https://github.com/Niko1221/Strata/releases/download/v0.2.42/strata-dsv41-0.1.94-linux-x86_64-cuda-cuda12.tar.gz",
            "sha256": "969c024c3317b0ed38a1f83aceb833b55339874e3805cd86045eafcefcb59c4a",
        },
    },
}

class DriverIncompatibleError(RuntimeError):
    """宿主机 NVIDIA 驱动缺失或低于 575.51 时抛出，对应退出码 21。"""

def is_safe_url(url):
    try:
        p = urlsplit((url or "").strip())
        port = p.port
    except ValueError:
        return False
    return p.scheme == "https" and p.username is None and p.password is None and port in (None, 443) and (p.hostname or "").lower() in ALLOWED_HOSTS

class _SafeRedirectHandler(urllib.request.HTTPRedirectHandler):
    """逐跳校验 HTTP 重定向目标仍处于官方受审域名白名单，杜绝中间站劫持。"""
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not is_safe_url(newurl):
            raise ValueError(f"下载被重定向到白名单外地址，已拦截: {newurl}")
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
        except OSError:
            return True
    return False

def _is_safe_writable_dir(path, my_uid=None, create_mode=0o700):
    p, raw = Path(path), str(Path(path))
    if not p.is_absolute() or ".." in p.parts or raw.startswith("//") or p in (Path("/"), Path("/tmp")):
        return False
    chain = list(reversed((p, *p.parents)))
    for anc in chain:
        try:
            if anc.is_symlink() or (anc != p and anc.exists() and my_uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0):
                return False
        except OSError:
            return False
    try:
        for d in (x for x in chain if not x.exists()):
            if d.is_symlink(): return False
            d.mkdir(mode=create_mode, exist_ok=True)
            if os.name == "posix": os.chmod(d, create_mode)
        if p.is_symlink() or not p.is_dir() or (my_uid is not None and (p.lstat().st_uid != my_uid or (p.lstat().st_mode & 0o022) != 0)):
            return False
        os.rmdir(tempfile.mkdtemp(prefix=".nexus-probe-", dir=str(p)))
        return True
    except OSError:
        return False

def resolve_install_root(primary=None, my_uid=None):
    """优先安装至 /opt/nexus-strata，无写权或不安全时回退 $HOME/.local/opt/nexus-strata 与私有目录。"""
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    prim = Path(primary) if primary is not None else Path("/opt/nexus-strata")
    if _is_safe_writable_dir(prim, my_uid=uid, create_mode=0o700):
        return prim
    try: home = Path.home()
    except RuntimeError: home = None
    if home is not None and home.is_absolute() and home not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(home) and home.is_dir():
        try: owner_ok = uid is None or home.lstat().st_uid == uid
        except OSError: owner_ok = False
        fb = home / ".local" / "opt" / "nexus-strata"
        if owner_ok and _is_safe_writable_dir(fb, my_uid=uid, create_mode=0o700):
            return fb
    if (run_dir := (os.environ.get("NEXUS_RUN_DIR") or "").strip()) and _is_safe_writable_dir(Path(run_dir) / "strata-bin", my_uid=uid, create_mode=0o700):
        return Path(run_dir) / "strata-bin"
    u = uid if uid is not None else 0
    fb_tmp = Path(f"/tmp/colab-nexus-strata-{u}") if os.name == "posix" else Path(tempfile.gettempdir()) / f"colab-nexus-strata-{u}"
    if _is_safe_writable_dir(fb_tmp, my_uid=uid, create_mode=0o700):
        return fb_tmp
    raise RuntimeError("未能找到当前用户安全可写的 Strata 安装目录")

def open_install_lock(base_root):
    """在安装根目录持 O_NOFOLLOW + flock 排他锁，防止多端口并发部署竞争破坏安装树。"""
    try: import fcntl
    except ImportError: return None
    fd = os.open(str(Path(base_root) / INSTALL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try: fcntl.flock(fd, fcntl.LOCK_EX)
    except OSError:
        os.close(fd); raise
    return fd

def parse_driver_version(text):
    raw = str(text or "")
    m = re.search(r"Driver\s+Version\s*:\s*(\d+)\.(\d+)", raw, re.IGNORECASE) or re.search(r"\b(\d{3,4})\.(\d{1,3})(?:\.\d+)?\b", raw)
    return (int(m.group(1)), int(m.group(2))) if m else None

def detect_driver_version():
    for cmd in (["nvidia-smi", "--query-gpu=driver_version", "--format=csv,noheader"], ["nvidia-smi"]):
        with contextlib.suppress(Exception):
            res = subprocess.run(cmd, capture_output=True, text=True, timeout=8, check=False)
            if (ver := parse_driver_version((res.stdout or "") + "\n" + (res.stderr or ""))) is not None:
                return ver
    return None

def select_cuda_variant(driver_ver):
    """依据宿主机 NVIDIA 驱动版本选择 cuda13/cuda12，低于 575.51 强制拒绝。"""
    if driver_ver is None:
        raise DriverIncompatibleError("未检测到 NVIDIA 显卡驱动（too old for Strata），Strata 要求驱动版本 >= 575.51")
    if driver_ver >= DRIVER_MIN_CUDA13: return "cuda13"
    if driver_ver >= DRIVER_MIN_CUDA12: return "cuda12"
    raise DriverIncompatibleError(f"当前宿主机 NVIDIA 驱动 {driver_ver[0]}.{driver_ver[1]} 过旧（低于最低要求 575.51，too old for Strata），请升级驱动或更换云卡")

def download_stream(url, dst_path, want_sha256, expected_bytes=0, opener=None):
    """白名单流式下载并边写边算 64 位 SHA-256，强校验哈希与 1.6 GiB 体积熔断。"""
    if not is_safe_url(url):
        raise ValueError(f"下载地址不在受审官方白名单内: {url}")
    want = str(want_sha256 or "").strip().lower()
    if not re.fullmatch(r"[0-9a-f]{64}", want):
        raise ValueError("缺少合法 64 位 SHA-256 锁定摘要，拒绝安装未验签二进制")
    req = urllib.request.Request(url, headers={"User-Agent": USER_AGENT})
    open_fn = opener if opener is not None else _safe_urlopen
    total, hasher, dst = 0, hashlib.sha256(), Path(dst_path)
    try:
        with open_fn(req, timeout=180) as resp, open(dst, "wb") as fp:
            final_url = resp.geturl() if hasattr(resp, "geturl") else url
            if not is_safe_url(final_url):
                raise ValueError(f"下载被重定向到白名单外地址: {final_url}")
            while (chunk := resp.read(131072)):
                total += len(chunk)
                if total > MAX_DOWNLOAD_BYTES:
                    raise ValueError(f"下载包体积超过 {MAX_DOWNLOAD_BYTES / (1024 ** 3):.1f} GiB 安全上限")
                hasher.update(chunk); fp.write(chunk)
        got_sha = hasher.hexdigest().lower()
        if got_sha != want:
            raise ValueError(f"checksum mismatch：下载包 SHA-256 校验失败（期望 {want[:16]}...，实际 {got_sha[:16]}...），已拒绝安装")
        if expected_bytes > 0 and total != int(expected_bytes):
            raise ValueError(f"checksum mismatch：下载包字节数不符（期望 {expected_bytes}，实际 {total}），已拒绝安装")
    except Exception:
        with contextlib.suppress(OSError): dst.unlink()
        raise
    print(f"[Strata 安装] 预编译包 SHA-256 验签通过（{total / (1024 ** 2):.1f} MiB）", flush=True)

def safe_extract(archive_path, target_dir):
    """防路径穿越、防越界软硬链、防设备节点与 3.5 GiB 解压熔断的安全 tar.gz 解包。"""
    dest_real = _safe_resolve(target_dir)
    if dest_real is None: raise ValueError("解压目标路径异常")
    dest_real.mkdir(parents=True, exist_ok=True)
    dest_str = str(dest_real)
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
        if len(members) > MAX_EXTRACT_MEMBERS:
            raise ValueError(f"归档成员数超限（{len(members)} > {MAX_EXTRACT_MEMBERS}）")
        validated, header_bytes = [], 0
        for m in members:
            if m.isdev() or m.ischr() or m.isblk() or m.isfifo():
                raise ValueError(f"归档包含非法设备或管道节点: {m.name}")
            raw_name = (m.name or "").strip()
            if not raw_name or raw_name in {".", "./"}: continue
            if raw_name.startswith(("/", "\\")) or "\\" in raw_name or ":" in raw_name:
                raise ValueError(f"归档包含非法绝对或跨盘路径: {raw_name}")
            parts = [s for s in raw_name.split("/") if s and s != "."]
            if not parts or any(s == ".." for s in parts):
                raise ValueError(f"路径穿越拦截: {raw_name}")
            tp = dest_real.joinpath(*parts)
            if not _inside(Path(os.path.normpath(str(tp)))):
                raise ValueError(f"越界成员拦截: {raw_name}")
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
                if header_bytes > MAX_EXTRACT_BYTES:
                    raise ValueError(f"解压体积超过 {MAX_EXTRACT_BYTES / (1024 ** 3):.1f} GiB 安全上限")
            validated.append((m, tp))
        written_bytes = 0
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
                            written_bytes += len(buf)
                            if written_bytes > MAX_EXTRACT_BYTES: raise ValueError("流式解压体积超限，已熔断")
                            df.write(buf)
                    if (mb := int(m.mode or 0o644) & 0o755):
                        with contextlib.suppress(OSError): os.chmod(tp, mb)
            elif m.issym():
                _prep(tp); os.symlink(m.linkname, tp)
                if not _inside(_safe_resolve(tp)):
                    with contextlib.suppress(OSError): tp.unlink()
                    raise ValueError(f"链式越界符号链接拦截: {m.name}")
            elif m.islnk():
                lp = [s for s in m.linkname.split("/") if s and s != "."]
                lt = _safe_resolve(dest_real.joinpath(*lp))
                if lt is not None and _inside(lt) and lt.exists() and not lt.is_symlink():
                    _prep(tp); os.link(lt, tp)

def _safe_strata_env(extra_lib_dirs=()):
    env = dict(os.environ)
    env.update({"STRATA_NO_AUTO_UPDATE": "1", "STRATA_UPDATE_CHECK": "0", "STRATA_NO_ACQUIRE": "1", "STRATA_BIND": "127.0.0.1", "STRATA_RESIDENT_PIN": "0"})
    if extra_lib_dirs:
        prefix = ":".join(str(d) for d in extra_lib_dirs)
        env["LD_LIBRARY_PATH"] = prefix + (":" + env["LD_LIBRARY_PATH"] if env.get("LD_LIBRARY_PATH") else "")
    return env

def _locate_control(root):
    bins = sorted([p for p in Path(root).rglob("strata") if p.is_file() and not p.is_symlink() and p.parent.name == "bin"], key=lambda p: len(str(p)))
    if not bins: raise RuntimeError("控制包解压结果缺少 bin/strata 可执行文件")
    strata_bin = bins[0]; os.chmod(strata_bin, 0o755); ctrl_dir = strata_bin.parent.parent
    py_cands = [ctrl_dir / "python" / "bin" / "python3"] + sorted([p for p in ctrl_dir.rglob("python3") if p.is_file() and p.parent.name == "bin"], key=lambda p: len(str(p)))
    ctrl_py = next((p for p in py_cands if p.exists()), None)
    if ctrl_py is None: raise RuntimeError("控制包解压结果缺少内置 python/bin/python3")
    res = subprocess.run([str(strata_bin), "--version"], capture_output=True, text=True, env=_safe_strata_env(), timeout=20, check=False)
    if res.returncode != 0:
        detail = ((res.stderr or res.stdout or "").strip().splitlines() or [f"exit={res.returncode}"])[0][:180]
        raise RuntimeError(f"strata --version 预检失败: {detail}")
    return {"ctrl_dir": str(ctrl_dir), "strata_bin": str(strata_bin), "ctrl_python": str(ctrl_py)}

def _locate_engine(root, bin_names):
    chosen = next((sorted(c, key=lambda p: len(str(p)))[0] for b in bin_names if (c := [p for p in Path(root).rglob(b) if p.is_file() and not p.is_symlink()])), None)
    if chosen is None: raise RuntimeError(f"引擎包解压结果未找到预期二进制 {bin_names}")
    os.chmod(chosen, 0o755); eng_dir = chosen.parent; ok, last_detail = False, ""
    for flag in ("--version", "--help"):
        res = subprocess.run([str(chosen), flag], capture_output=True, text=True, env=_safe_strata_env([eng_dir]), timeout=20, check=False)
        out = ((res.stderr or "") + "\n" + (res.stdout or "")).strip()
        if "GLIBC_" in out or "cannot open shared object" in out:
            raise RuntimeError(f"引擎运行库预检失败: {out.splitlines()[0][:180]}")
        if res.returncode == 0: ok = True; break
        last_detail = (out.splitlines() or [f"exit={res.returncode}"])[0][:180]
    if not ok: raise RuntimeError(f"引擎二进制预检未通过（{chosen.name}）: {last_detail}")
    return {"engine_dir": str(eng_dir), "engine_bin": str(chosen)}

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

def _install_component(base_root, dir_name, spec, verifier):
    install_root, marker = base_root / dir_name, base_root / dir_name / ".nexus_installed.json"
    if install_root.is_dir() and not install_root.is_symlink() and marker.is_file() and not marker.is_symlink():
        with contextlib.suppress(Exception):
            if json.loads(marker.read_text(encoding="utf-8")).get("sha256") == spec["sha256"]:
                info = verifier(install_root)
                print(f"[Strata 安装] 复用已验签组件 {dir_name}（版本锁定 {PINNED_VERSION}）", flush=True)
                return info
    staging_root = Path(tempfile.mkdtemp(prefix=f".staging-{dir_name}-", dir=str(base_root)))
    if os.name == "posix": os.chmod(staging_root, 0o700)
    try:
        with tempfile.TemporaryDirectory(prefix="nexus-strata-dl-", dir=str(base_root)) as td:
            tar_path = Path(td) / spec["name"]
            print(f"[Strata 安装] 正在下载受审包 {spec['name']}...", flush=True)
            download_stream(spec["url"], tar_path, spec["sha256"], spec.get("bytes", 0))
            safe_extract(tar_path, staging_root)
            verifier(staging_root)
            backup_root = None
            if install_root.exists():
                backup_root = base_root / f".backup-{dir_name}-{os.getpid()}"
                shutil.rmtree(backup_root, ignore_errors=True); os.replace(install_root, backup_root)
            try:
                os.replace(staging_root, install_root); staging_root = None
                info = verifier(install_root)
                _write_json_atomic(install_root / ".nexus_installed.json", {"sha256": spec["sha256"], "name": spec["name"], **info})
            except Exception:
                if install_root.exists(): shutil.rmtree(install_root, ignore_errors=True)
                if backup_root is not None and backup_root.exists():
                    with contextlib.suppress(OSError): os.replace(backup_root, install_root)
                raise
            if backup_root is not None: shutil.rmtree(backup_root, ignore_errors=True)
            return info
    finally:
        if staging_root is not None and staging_root.exists(): shutil.rmtree(staging_root, ignore_errors=True)

def main():
    family = (os.environ.get("NEXUS_STRATA_FAMILY") or "").strip().lower()
    if family not in ENGINE_SPECS:
        raise ValueError(f"不支持的 Strata 引擎家族: {family!r}（仅支持 {', '.join(sorted(ENGINE_SPECS))}）")
    driver_ver = detect_driver_version()
    cuda_variant = select_cuda_variant(driver_ver)
    drv_str = f"{driver_ver[0]}.{driver_ver[1]}"
    print(f"[Strata 安装] 检测到宿主机 NVIDIA 驱动 {drv_str}，选定锁定 {PINNED_VERSION} / {family} / {cuda_variant}", flush=True)
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    base_root = resolve_install_root(my_uid=my_uid)
    lock_fd = open_install_lock(base_root)
    try:
        min_disk = DEFAULT_MIN_INSTALL_DISK_BYTES
        if (raw_min := (os.environ.get("NEXUS_STRATA_MIN_DISK_BYTES") or "").strip()):
            with contextlib.suppress(ValueError): min_disk = max(0, int(raw_min))
        if min_disk > 0 and (free_b := shutil.disk_usage(str(base_root)).free) < min_disk:
            raise RuntimeError(f"磁盘剩余空间不足（当前 {free_b / (1024 ** 3):.2f} GB，安装 Strata 至少需 {min_disk / (1024 ** 3):.2f} GB）")
        ctrl_info = _install_component(base_root, f"control-{CONTROL_SPEC['version']}", CONTROL_SPEC, _locate_control)
        fam_spec = ENGINE_SPECS[family]
        eng_info = _install_component(base_root, f"engine-{family}-{fam_spec['version']}-{cuda_variant}", fam_spec[cuda_variant], lambda r: _locate_engine(r, fam_spec["bin_names"]))
        meta = {"pinned_version": PINNED_VERSION, "install_root": str(base_root), "family": family, "cuda_variant": cuda_variant, "driver_version": drv_str, **ctrl_info, **eng_info}
        if (meta_file := (os.environ.get("NEXUS_STRATA_INSTALL_META") or "").strip()):
            _write_json_atomic(meta_file, meta)
        print(f"[Strata 安装] 锁定版本组件就绪：{meta['strata_bin']} | 引擎：{meta['engine_bin']}", flush=True)
    finally:
        if lock_fd is not None:
            with contextlib.suppress(OSError): os.close(lock_fd)

if __name__ == "__main__":
    try:
        main()
    except DriverIncompatibleError as exc:
        print(f"[硬件不兼容] {exc}", file=sys.stderr, flush=True); sys.exit(EXIT_DRIVER_INCOMPATIBLE)
    except Exception as exc:
        print(f"[Strata 安装失败] {type(exc).__name__}: {str(exc)[:240]}", file=sys.stderr, flush=True); sys.exit(1)
