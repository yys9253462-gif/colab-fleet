import contextlib, hashlib, json, os, re, shlex, shutil, subprocess, sys, tarfile, tempfile, urllib.request
from pathlib import Path
from urllib.parse import urlsplit

ALLOWED_HOSTS = {"github.com", "api.github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"}
CUDA_ASSET_RE = re.compile(r"^llama-b\d+-bin-ubuntu-cuda-(\d+)\.(\d+)-x64\.tar\.gz$", re.IGNORECASE)
CPU_ASSET_RE = re.compile(r"^llama-b\d+-bin-ubuntu-x64\.tar\.gz$", re.IGNORECASE)
CUDART_ASSET_RE = re.compile(r"^cudart-llama-b\d+-bin-ubuntu-cuda-(\d+)\.(\d+)-x64\.tar\.gz$", re.IGNORECASE)
SMI_CUDA_RE = re.compile(r"CUDA\s+Version\s*:\s*(\d+)\.(\d+)", re.IGNORECASE)
USER_AGENT, INSTALL_LOCK_NAME, LAUNCHER_LOCK_NAME = "colab-nexus/2.2.65", ".nexus_install.lock", ".nexus_llama_launcher.lock"
MAX_DOWNLOAD_BYTES, MAX_EXTRACT_BYTES, MAX_EXTRACT_MEMBERS, MAX_META_BYTES = 1024 ** 3, 2 * (1024 ** 3), 10000, 4 * 1024 * 1024
DEFAULT_MIN_INSTALL_DISK_BYTES = int(3.5 * (1024 ** 3))

def is_safe_url(url):
    try:
        p = urlsplit((url or "").strip())
        port = p.port
    except ValueError:
        return False
    return p.scheme == "https" and p.username is None and p.password is None and port in (None, 443) and (p.hostname or "").lower() in ALLOWED_HOSTS

class _SafeRedirectHandler(urllib.request.HTTPRedirectHandler):
    """逐跳核验重定向目标处于官方白名单内，杜绝经中间站或非白名单域跳转。"""
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        if not is_safe_url(newurl):
            raise ValueError(f"下载被重定向到白名单外地址: {newurl}")
        return super().redirect_request(req, fp, code, msg, headers, newurl)

def _safe_urlopen(req, timeout=15):
    return urllib.request.build_opener(_SafeRedirectHandler()).open(req, timeout=timeout)

def _safe_resolve(path):
    try:
        return Path(path).resolve()
    except (OSError, RuntimeError):
        return None

def _env_with_libs(lib_dirs):
    env = dict(os.environ)
    libs_str = ":".join(lib_dirs)
    env["LD_LIBRARY_PATH"] = libs_str + (":" + env["LD_LIBRARY_PATH"] if env.get("LD_LIBRARY_PATH") else "")
    return env

def detect_driver_cuda():
    with contextlib.suppress(Exception):
        res = subprocess.run(["nvidia-smi"], capture_output=True, text=True, timeout=8, check=False)
        if (m := SMI_CUDA_RE.search((res.stdout or "") + "\n" + (res.stderr or ""))):
            return int(m.group(1)), int(m.group(2))
    return None

def _parse_release_assets(rel):
    cuda_mains, cudart_map, cpu_main = [], {}, None
    for a in (rel.get("assets") or []):
        if not isinstance(a, dict):
            continue
        name, url = str(a.get("name") or "").strip(), str(a.get("browser_download_url") or "").strip()
        if not name or not is_safe_url(url):
            continue
        if (mc := CUDA_ASSET_RE.fullmatch(name)):
            cuda_mains.append(((int(mc.group(1)), int(mc.group(2))), name, url))
        elif (mr := CUDART_ASSET_RE.fullmatch(name)):
            cudart_map[(int(mr.group(1)), int(mr.group(2)))] = (name, url)
        elif CPU_ASSET_RE.fullmatch(name):
            cpu_main = (name, url)
    return str(rel.get("tag_name") or "").strip(), cuda_mains, cudart_map, cpu_main

def select_assets(releases, drv_cuda):
    ordered = [r for r in releases if isinstance(r, dict) and not r.get("draft")]
    parsed = [_parse_release_assets(rel) for rel in ([r for r in ordered if not r.get("prerelease")] + [r for r in ordered if r.get("prerelease")])]
    if drv_cuda is not None:
        for tag, cuda_mains, cudart_map, _cpu_main in parsed:
            compat = sorted((x for x in cuda_mains if x[0] <= drv_cuda), key=lambda x: x[0], reverse=True)
            if compat:
                ver, mname, murl = compat[0]
                rt = cudart_map.get(ver)
                return tag, mname, murl, (rt[0] if rt else None), (rt[1] if rt else None), f"{ver[0]}.{ver[1]}"
    for tag, _cm, _rm, cpu_main in parsed:
        if cpu_main:
            return tag, cpu_main[0], cpu_main[1], None, None, None
    return None, None, None, None, None, None

def safe_extract(archive_path, target_dir):
    dest_real = _safe_resolve(target_dir)
    if dest_real is None:
        raise ValueError("解压目标路径异常")
    dest_real.mkdir(parents=True, exist_ok=True)
    dest_str = str(dest_real)
    def inside(p):
        try:
            return p is not None and os.path.commonpath([dest_str, str(p)]) == dest_str
        except ValueError:
            return False
    def _prep(tp):
        tp.parent.mkdir(parents=True, exist_ok=True)
        if tp.is_symlink() or tp.exists():
            tp.unlink()
    with tarfile.open(str(archive_path), "r:gz") as tf:
        members = tf.getmembers()
        if len(members) > MAX_EXTRACT_MEMBERS:
            raise ValueError(f"归档成员数超限（{len(members)} > {MAX_EXTRACT_MEMBERS}）")
        validated, total_size = [], 0
        for m in members:
            if m.isdev() or m.ischr() or m.isblk() or m.isfifo():
                raise ValueError(f"非法设备文件: {m.name}")
            raw_name = (m.name or "").strip()
            if not raw_name or raw_name in {".", "./"}:
                continue
            if raw_name.startswith(("/", "\\")) or "\\" in raw_name or ":" in raw_name:
                raise ValueError(f"非法绝对路径: {raw_name}")
            parts = [s for s in raw_name.split("/") if s and s != "."]
            if not parts or any(s == ".." for s in parts):
                raise ValueError(f"路径穿越拦截: {raw_name}")
            tp = _safe_resolve(dest_real / Path(*parts))
            if not inside(tp):
                raise ValueError(f"越界成员拦截: {raw_name}")
            if m.issym():
                lr = (m.linkname or "").strip()
                if not lr or lr.startswith(("/", "\\")) or "\\" in lr or ":" in lr or ".." in lr.split("/") or not inside(_safe_resolve(tp.parent / lr)):
                    raise ValueError(f"非法或越界符号链接: {raw_name}")
            elif m.islnk():
                lr = (m.linkname or "").strip()
                lp = [s for s in lr.split("/") if s and s != "."]
                if not lr or lr.startswith(("/", "\\")) or "\\" in lr or ":" in lr or any(s == ".." for s in lp) or not inside(_safe_resolve(dest_real / Path(*lp))):
                    raise ValueError(f"非法或越界硬链接: {raw_name}")
            elif m.isfile():
                total_size += max(0, int(m.size or 0))
                if total_size > MAX_EXTRACT_BYTES:
                    raise ValueError("解压体积超限")
            validated.append((m, tp))
        for m, tp in validated:
            if m.isdir():
                tp.mkdir(parents=True, exist_ok=True)
            elif m.isfile():
                _prep(tp)
                if (sf := tf.extractfile(m)) is not None:
                    with sf, open(tp, "wb") as df:
                        shutil.copyfileobj(sf, df, length=65536)
                    if (mb := int(m.mode or 0o644) & 0o755):
                        with contextlib.suppress(OSError):
                            os.chmod(tp, mb)
            elif m.issym():
                _prep(tp)
                os.symlink(m.linkname, tp)
            elif m.islnk():
                lt = _safe_resolve(dest_real / Path(*[s for s in m.linkname.split("/") if s and s != "."]))
                if lt is not None and lt.exists():
                    _prep(tp)
                    os.link(lt, tp)

def asset_digest(releases, name, tag=None):
    for rel in releases or []:
        if not isinstance(rel, dict) or (tag is not None and str(rel.get("tag_name") or "").strip() != str(tag).strip()):
            continue
        for a in (rel.get("assets") or []):
            if isinstance(a, dict) and a.get("name") == name:
                d = str(a.get("digest") or "")
                if d.lower().startswith("sha256:") and re.fullmatch(r"[0-9a-fA-F]{64}", d[7:]):
                    return d[7:].lower()
    return ""

def download_stream(url, dst_path, want_sha256=""):
    if not is_safe_url(url):
        raise ValueError(f"下载地址不在官方白名单: {url}")
    total, hasher = 0, hashlib.sha256()
    with _safe_urlopen(urllib.request.Request(url, headers={"User-Agent": USER_AGENT}), timeout=120) as resp, open(dst_path, "wb") as fp:
        if not is_safe_url(resp.geturl()):
            raise ValueError(f"下载被重定向到白名单外地址: {resp.geturl()}")
        while (chunk := resp.read(131072)):
            total += len(chunk)
            if total > MAX_DOWNLOAD_BYTES:
                raise ValueError("下载包体积超过 1 GB 安全上限")
            hasher.update(chunk)
            fp.write(chunk)
    if want_sha256:
        if hasher.hexdigest() != want_sha256:
            raise ValueError("下载包 sha256 与官方发布摘要不一致，已拒绝安装")
        print("[引擎安装] 预编译包 sha256 校验通过", flush=True)
    else:
        print("[引擎安装] 官方发布信息未提供 sha256 摘要（走了发布页兜底解析），本次仅依赖 HTTPS 与域名白名单", flush=True)

def collect_lib_dirs(root_dir):
    import glob as _glob
    dirs = []
    for p in Path(root_dir).rglob("*.so*"):
        if (pr := _safe_resolve(p.parent)) is not None and str(pr) not in dirs:
            dirs.append(str(pr))
    for fixed_d in ("/usr/lib64-nvidia", "/usr/local/cuda/lib64"):
        if Path(fixed_d).is_dir() and fixed_d not in dirs:
            dirs.append(fixed_d)
    for pattern in ("/usr/local/lib/python*/dist-packages/nvidia/*/lib", "/usr/lib/python*/dist-packages/nvidia/*/lib", "/usr/local/cuda-*/lib64"):
        for matched in sorted(_glob.glob(pattern)):
            if Path(matched).is_dir() and matched not in dirs:
                dirs.append(matched)
    return dirs

def fetch_releases_via_html():
    candidate_tags = []
    with contextlib.suppress(Exception):
        with _safe_urlopen(urllib.request.Request("https://github.com/ggml-org/llama.cpp/releases", headers={"User-Agent": USER_AGENT}), timeout=15) as resp:
            if is_safe_url(resp.geturl()):
                for t in re.findall(r"/ggml-org/llama\.cpp/releases/tag/(b\d+)", resp.read(MAX_META_BYTES).decode("utf-8", errors="ignore")):
                    if t not in candidate_tags:
                        candidate_tags.append(t)
                    if len(candidate_tags) >= 6:
                        break
    if not candidate_tags:
        with contextlib.suppress(Exception):
            with _safe_urlopen(urllib.request.Request("https://github.com/ggml-org/llama.cpp/releases/latest", headers={"User-Agent": USER_AGENT}), timeout=15) as resp:
                final_url = str(resp.geturl() or "")
            if is_safe_url(final_url) and (m_tag := re.search(r"/releases/tag/([^/?#]+)", final_url)) and re.fullmatch(r"[A-Za-z0-9._-]{1,64}", m_tag.group(1).strip()):
                candidate_tags.append(m_tag.group(1).strip())
    out_rels = []
    for tag in candidate_tags:
        with contextlib.suppress(Exception):
            with _safe_urlopen(urllib.request.Request(f"https://github.com/ggml-org/llama.cpp/releases/expanded_assets/{tag}", headers={"User-Agent": USER_AGENT}), timeout=15) as resp:
                if not is_safe_url(resp.geturl()):
                    continue
                html = resp.read(MAX_META_BYTES).decode("utf-8", errors="ignore")
            assets, seen = [], set()
            for href in re.findall(r'href="(/ggml-org/llama\.cpp/releases/download/[^"]+)"', html):
                dl_url, name = "https://github.com" + href, href.rsplit("/", 1)[-1].split("?", 1)[0]
                if name and name not in seen and is_safe_url(dl_url):
                    seen.add(name)
                    assets.append({"name": name, "browser_download_url": dl_url})
            if assets:
                out_rels.append({"tag_name": tag, "draft": False, "prerelease": False, "assets": assets})
    return out_rels

def _has_symlink_in_chain(path):
    p = Path(path)
    for cur in (p, *p.parents):
        try:
            if cur.is_symlink():
                return True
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
            if d.is_symlink():
                return False
            d.mkdir(mode=create_mode, exist_ok=True)
            if os.name == "posix":
                os.chmod(d, create_mode)
        if p.is_symlink() or not p.is_dir() or (my_uid is not None and (p.lstat().st_uid != my_uid or (p.lstat().st_mode & 0o022) != 0)):
            return False
        os.rmdir(tempfile.mkdtemp(prefix=".nexus-probe-", dir=str(p)))
        return True
    except OSError:
        return False

def resolve_install_root(primary=None, my_uid=None):
    """安全选定 llama-server 安装目录：先核验系统目录非软链、属主合法且真可建子目录，否则回退用户私有 0700 目录。"""
    uid = my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    prim = Path(primary) if primary is not None else Path("/opt/nexus-llama")
    if _is_safe_writable_dir(prim, my_uid=uid, create_mode=0o700):
        return prim
    try:
        home = Path.home()
    except RuntimeError:
        home = None
    if home is not None and home.is_absolute() and home not in (Path("/"), Path("/tmp")) and not _has_symlink_in_chain(home) and home.is_dir():
        try:
            owner_ok = uid is None or home.lstat().st_uid == uid
        except OSError:
            owner_ok = False
        fb = home / ".local" / "opt" / "nexus-llama"
        if owner_ok and _is_safe_writable_dir(fb, my_uid=uid, create_mode=0o700):
            if os.name == "posix":
                os.chmod(fb, 0o700)
            return fb
    if (run_dir := (os.environ.get("NEXUS_RUN_DIR") or "").strip()) and _is_safe_writable_dir(Path(run_dir) / "llama-bin", my_uid=uid, create_mode=0o700):
        return Path(run_dir) / "llama-bin"
    u = uid if uid is not None else 0
    fb_tmp = Path(f"/tmp/colab-nexus-llama-{u}") if os.name == "posix" else Path(tempfile.gettempdir()) / f"colab-nexus-llama-{u}"
    if _is_safe_writable_dir(fb_tmp, my_uid=uid, create_mode=0o700):
        return fb_tmp
    raise RuntimeError("未能找到当前用户安全可写的 llama-server 安装目录")

def open_install_lock(base_root):
    """在安装根目录加排他文件锁（O_NOFOLLOW + flock），防止多端口并发部署竞争删目录或撕裂包装脚本。"""
    try:
        import fcntl
    except ImportError:
        return None
    fd = os.open(str(Path(base_root) / INSTALL_LOCK_NAME), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0), 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
    except OSError:
        os.close(fd)
        raise
    return fd

def _write_safe_wrapper(wrapper_path, content, my_uid=None):
    """经同目录临时文件 + os.replace 原子替换 llama-server 包装脚本，杜绝 O_TRUNC 半截撕裂。"""
    parent = wrapper_path.parent
    if _has_symlink_in_chain(parent) or wrapper_path.is_symlink():
        raise PermissionError(f"包装脚本目录或目标存在符号链接: {wrapper_path}")
    if not parent.exists():
        parent.mkdir(parents=True, mode=0o755, exist_ok=True)
    if parent.is_symlink() or not parent.is_dir():
        raise PermissionError(f"包装脚本父目录非法: {parent}")
    if my_uid is not None:
        st_p = parent.lstat()
        if st_p.st_uid not in (0, my_uid) or (st_p.st_mode & 0o002) != 0:
            raise PermissionError(f"包装脚本父目录属主或权限异常: {parent}")
        if wrapper_path.exists() and wrapper_path.lstat().st_uid != my_uid:
            raise PermissionError(f"包装脚本属主不属于当前用户: {wrapper_path}")
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(parent), prefix=".llama-server.", suffix=".tmp", delete=False) as tf:
            tmp_path = tf.name
            tf.write(content.encode("utf-8"))
        os.chmod(tmp_path, 0o755)
        os.replace(tmp_path, wrapper_path)
        tmp_path = None
    finally:
        if tmp_path:
            with contextlib.suppress(OSError):
                os.unlink(tmp_path)

def build_wrapper_content(lib_dirs, bin_path):
    """生成无尾冒号的包装脚本（避免空 LD_LIBRARY_PATH 展开尾冒号引入当前工作目录 .）。"""
    return f'#!/usr/bin/env bash\nexport LD_LIBRARY_PATH={shlex.quote(":".join(lib_dirs))}${{LD_LIBRARY_PATH:+:"$LD_LIBRARY_PATH"}}\nexec {shlex.quote(str(bin_path))} "$@"\n'

def verify_and_install_wrapper(bin_path, lib_dirs, tag, my_uid=None, candidates=None):
    """先验证新版本 --version 通过，再原子替换包装脚本；包装复核失败时自动原子回滚旧脚本。"""
    try:
        pre_res = subprocess.run([str(bin_path), "--version"], capture_output=True, text=True, env=_env_with_libs(lib_dirs), timeout=10, check=False)
    except (OSError, subprocess.TimeoutExpired) as exc:
        return False, None, f"预校验失败: {type(exc).__name__}"
    if pre_res.returncode != 0:
        return False, None, f"退出码 {pre_res.returncode}"
    wrapper_content = build_wrapper_content(lib_dirs, bin_path)
    cands = list(candidates) if candidates is not None else [Path("/usr/local/bin/llama-server"), Path.home() / ".local" / "bin" / "llama-server"]
    wrapper_path, prev_content, last_err = None, None, None
    for cand in cands:
        try:
            old_raw = cand.read_text(encoding="utf-8") if (cand.exists() and not cand.is_symlink() and cand.is_file()) else None
            _write_safe_wrapper(cand, wrapper_content, my_uid=my_uid)
            wrapper_path, prev_content = cand, old_raw
            break
        except OSError as exc:
            last_err = exc
    if wrapper_path is None:
        raise last_err if last_err is not None else PermissionError("无法写入 llama-server 包装脚本")
    try:
        post_res = subprocess.run([str(wrapper_path), "--version"], capture_output=True, text=True, timeout=10, check=False)
    except (OSError, subprocess.TimeoutExpired) as exc:
        post_res = type("R", (), {"returncode": 1, "stdout": "", "stderr": str(exc)})()
    if post_res.returncode == 0:
        combined = ((post_res.stdout or "") + "\n" + (post_res.stderr or "")).strip()
        return True, wrapper_path, (combined.splitlines()[0][:140] if combined else tag)
    with contextlib.suppress(OSError):
        _write_safe_wrapper(wrapper_path, prev_content, my_uid=my_uid) if prev_content is not None else wrapper_path.unlink(missing_ok=True)
    return False, wrapper_path, f"包装复核退出码 {post_res.returncode}"

def main():
    base_root = resolve_install_root()
    lock_fd = open_install_lock(base_root)
    try:
        min_disk = DEFAULT_MIN_INSTALL_DISK_BYTES
        if (raw_min := (os.environ.get("NEXUS_LLAMA_MIN_DISK_BYTES") or "").strip()):
            with contextlib.suppress(ValueError):
                min_disk = max(0, int(raw_min))
        if min_disk > 0 and (free_b := shutil.disk_usage(str(base_root)).free) < min_disk:
            raise RuntimeError(f"磁盘剩余空间不足（当前 {free_b / (1024 ** 3):.2f} GB，安装 llama-server 至少需 {min_disk / (1024 ** 3):.2f} GB）")
        drv_cuda = detect_driver_cuda()
        print(f"[引擎安装] 检测到宿主机驱动最高 CUDA 版本: {drv_cuda or '无GPU/CPU模式'}", flush=True)
        releases = []
        try:
            with _safe_urlopen(urllib.request.Request("https://api.github.com/repos/ggml-org/llama.cpp/releases?per_page=8", headers={"User-Agent": USER_AGENT, "Accept": "application/vnd.github+json"}), timeout=15) as resp:
                if is_safe_url(resp.geturl()):
                    releases = json.loads(resp.read(MAX_META_BYTES).decode("utf-8"))
        except Exception as api_exc:
            print(f"[引擎安装] GitHub API 查询遇限流或波动（{type(api_exc).__name__}），自动切换官方发布页直连解析...", flush=True)
            releases = fetch_releases_via_html()
        if not releases:
            releases = fetch_releases_via_html()
        tag, mname, murl, rtname, rturl, cver = select_assets(releases, drv_cuda)
        if not murl:
            print("[安装警告] 未在 llama.cpp 官方发布页找到适配的 Ubuntu x64 预编译包，将回退 llama-cpp-python", flush=True)
            return
        if drv_cuda is not None and not cver:
            print(f"[安装警告] __NEXUS_CPU_FALLBACK__ 全部候选发行版均无兼容 CUDA {drv_cuda[0]}.{drv_cuda[1]} 构建，已回退纯 CPU 预编译包", flush=True)
        print(f"[引擎安装] 选定 llama.cpp {tag} 官方包: {mname} (CUDA={cver or 'CPU'})，正在下载...", flush=True)
        safe_tag = re.sub(r"[^A-Za-z0-9._-]", "_", str(tag or "unknown"))[:64]
        if safe_tag in ("", ".", ".."):
            raise ValueError("安装缓存版本目录无效")
        install_root = base_root / safe_tag
        my_uid = os.getuid() if hasattr(os, "getuid") else None
        base_res, inst_res = _safe_resolve(base_root), _safe_resolve(install_root)
        if safe_tag in (INSTALL_LOCK_NAME, LAUNCHER_LOCK_NAME) or install_root.is_symlink() or base_res is None or inst_res is None or inst_res.parent != base_res:
            raise ValueError("安装缓存版本目录存在路径逃逸或符号链接")
        if install_root.exists() and my_uid is not None and install_root.lstat().st_uid != my_uid:
            raise PermissionError("版本安装目录属主异常")
        # 始终先在同目录私有暂存目录解压并完成 --version 预检，通过后再原子切换替换旧目录，失败绝不销毁旧版本（A25-07）。
        staging_root = Path(tempfile.mkdtemp(prefix=f".staging-{safe_tag}-", dir=str(base_root)))
        if os.name == "posix":
            os.chmod(staging_root, 0o700)
        try:
            with tempfile.TemporaryDirectory(prefix="nexus-llama-dl-", dir=str(base_root)) as td:
                download_stream(murl, Path(td) / "main.tar.gz", asset_digest(releases, mname, tag=tag))
                safe_extract(Path(td) / "main.tar.gz", staging_root)
                bin_cands = [p for p in staging_root.rglob("llama-server") if p.is_file() and not p.is_symlink()]
                bin_path = _safe_resolve(sorted(bin_cands, key=lambda p: len(str(p)))[0]) if bin_cands else None
                if bin_path is None:
                    raise RuntimeError("解压包中未找到合法的 llama-server 可执行文件")
                os.chmod(bin_path, 0o755)
                lib_dirs = collect_lib_dirs(staging_root)
                if str(bin_path.parent) not in lib_dirs:
                    lib_dirs.insert(0, str(bin_path.parent))
                if rturl:
                    env_chk, need_rt = _env_with_libs(lib_dirs), False
                    for t_obj in [bin_path] + [p for p in staging_root.rglob("libggml-cuda*.so*") if p.is_file()]:
                        try:
                            ldd_res = subprocess.run(["ldd", str(t_obj)], capture_output=True, text=True, env=env_chk, timeout=10, check=False)
                        except (OSError, subprocess.TimeoutExpired) as ldd_exc:
                            print(f"[引擎安装] 提示：跳过 ldd 动态库预检（{type(ldd_exc).__name__}），将继续执行二进制版本验证", flush=True)
                            break
                        if any(("not found" in ln.lower()) and any(k in ln.lower() for k in ("libcudart", "libcublas", "libcusparse", "libcurand", "libnvrtc", "libcusolver", "libnccl")) for ln in ((ldd_res.stdout or "") + "\n" + (ldd_res.stderr or "")).splitlines()):
                            need_rt = True; break
                    if need_rt:
                        print(f"[引擎安装] 检测到需补齐 CUDA 运行时库（保障 libggml-cuda GPU 卸载生效），正在拉取同版本 {rtname}...", flush=True)
                        download_stream(rturl, Path(td) / "cudart.tar.gz", asset_digest(releases, rtname, tag=tag))
                        safe_extract(Path(td) / "cudart.tar.gz", staging_root)
                        lib_dirs = collect_lib_dirs(staging_root)
                        if str(bin_path.parent) not in lib_dirs:
                            lib_dirs.insert(0, str(bin_path.parent))
                # 先在暂存目录校验可执行文件（不写正式 wrapper），通过后再原子切换到 install_root 并安装 wrapper。
                ver_res = subprocess.run([str(bin_path), "--version"], capture_output=True, text=True, env=_env_with_libs(lib_dirs), timeout=15, check=False)
                if ver_res.returncode != 0:
                    detail = ((ver_res.stderr or ver_res.stdout or "").strip().splitlines() or [f"exit={ver_res.returncode}"])[0][:160]
                    print(f"[安装警告] llama-server --version 校验未通过（{detail}），已保留旧版本并自动容错回退", flush=True)
                    return
                backup_root = None
                if install_root.exists():
                    backup_root = base_root / f".backup-{safe_tag}-{os.getpid()}"
                    shutil.rmtree(backup_root, ignore_errors=True)
                    os.replace(install_root, backup_root)
                try:
                    os.replace(staging_root, install_root)
                    staging_root = None
                    final_bin = sorted([p for p in install_root.rglob("llama-server") if p.is_file() and not p.is_symlink()], key=lambda p: len(str(p)))[0]
                    final_libs = collect_lib_dirs(install_root)
                    if str(final_bin.parent) not in final_libs:
                        final_libs.insert(0, str(final_bin.parent))
                    ok, wrapper_path, detail = verify_and_install_wrapper(final_bin, final_libs, tag, my_uid=my_uid)
                    if not ok:
                        raise RuntimeError(f"wrapper 校验未通过（{detail}）")
                except Exception as sw_exc:
                    if install_root.exists():
                        shutil.rmtree(install_root, ignore_errors=True)
                    if backup_root is not None and backup_root.exists():
                        with contextlib.suppress(OSError):
                            os.replace(backup_root, install_root)
                    print(f"[安装警告] llama-server 切换校验未通过（{sw_exc}），已保留旧版本并自动容错回退", flush=True)
                    return
                if backup_root is not None:
                    shutil.rmtree(backup_root, ignore_errors=True)
                print(f"[安装完成] 原生 llama-server 已就绪 ({wrapper_path})：{detail}", flush=True)
                for old in base_root.iterdir():
                    if old != install_root and old.name not in (INSTALL_LOCK_NAME, LAUNCHER_LOCK_NAME, Path(td).name):
                        with contextlib.suppress(OSError):
                            shutil.rmtree(old, ignore_errors=True) if (old.is_dir() and not old.is_symlink()) else old.unlink(missing_ok=True)
        finally:
            if staging_root is not None and staging_root.exists():
                shutil.rmtree(staging_root, ignore_errors=True)
    finally:
        if lock_fd is not None:
            with contextlib.suppress(OSError):
                os.close(lock_fd)

if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(f"[安装警告] 原生 llama-server 自动安装遇异常，已容错继续：{type(exc).__name__}: {str(exc)[:180]}", flush=True)
        sys.exit(0)
