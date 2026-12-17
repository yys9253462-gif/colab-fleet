import hashlib
import json
import os
import shlex
import re
import shutil
import subprocess
import sys
import tarfile
import tempfile
import urllib.request
from pathlib import Path
from urllib.parse import urlsplit

ALLOWED_HOSTS = {"github.com", "objects.githubusercontent.com", "release-assets.githubusercontent.com"}
CUDA_ASSET_RE = re.compile(r"^llama-b\d+-bin-ubuntu-cuda-(\d+)\.(\d+)-x64\.tar\.gz$", re.IGNORECASE)
CPU_ASSET_RE = re.compile(r"^llama-b\d+-bin-ubuntu-x64\.tar\.gz$", re.IGNORECASE)
CUDART_ASSET_RE = re.compile(r"^cudart-llama-b\d+-bin-ubuntu-cuda-(\d+)\.(\d+)-x64\.tar\.gz$", re.IGNORECASE)
SMI_CUDA_RE = re.compile(r"CUDA\s+Version\s*:\s*(\d+)\.(\d+)", re.IGNORECASE)
MAX_DOWNLOAD_BYTES = 1024 * 1024 * 1024
MAX_EXTRACT_BYTES = 2 * 1024 * 1024 * 1024

def is_safe_url(url):
    p = urlsplit((url or "").strip())
    return p.scheme == "https" and (p.hostname or "").lower() in ALLOWED_HOSTS

def detect_driver_cuda():
    try:
        res = subprocess.run(["nvidia-smi"], capture_output=True, text=True, timeout=8, check=False)
        m = SMI_CUDA_RE.search((res.stdout or "") + "\n" + (res.stderr or ""))
        if m:
            return int(m.group(1)), int(m.group(2))
    except Exception:
        pass
    return None

def _parse_release_assets(rel):
    cuda_mains, cudart_map, cpu_main = [], {}, None
    for a in (rel.get("assets") or []):
        if not isinstance(a, dict):
            continue
        name = str(a.get("name") or "").strip()
        url = str(a.get("browser_download_url") or "").strip()
        if not name or not is_safe_url(url):
            continue
        mc = CUDA_ASSET_RE.fullmatch(name)
        if mc:
            cuda_mains.append(((int(mc.group(1)), int(mc.group(2))), name, url))
            continue
        mr = CUDART_ASSET_RE.fullmatch(name)
        if mr:
            cudart_map[(int(mr.group(1)), int(mr.group(2)))] = (name, url)
            continue
        if CPU_ASSET_RE.fullmatch(name):
            cpu_main = (name, url)
    return str(rel.get("tag_name") or "").strip(), cuda_mains, cudart_map, cpu_main

def select_assets(releases, drv_cuda):
    ordered = [r for r in releases if isinstance(r, dict) and not r.get("draft")]
    ordered = [r for r in ordered if not r.get("prerelease")] + [r for r in ordered if r.get("prerelease")]
    parsed = [_parse_release_assets(rel) for rel in ordered]
    # 第一轮：有 GPU 驱动时先扫完全部候选发行版，择优返回首个兼容 CUDA 构建，避免新版暂缺/升 CUDA 时误退纯 CPU。
    if drv_cuda is not None:
        for tag, cuda_mains, cudart_map, _cpu_main in parsed:
            compat = [x for x in cuda_mains if x[0] <= drv_cuda]
            if compat:
                compat.sort(key=lambda x: x[0], reverse=True)
                ver, mname, murl = compat[0]
                rt = cudart_map.get(ver)
                return tag, mname, murl, (rt[0] if rt else None), (rt[1] if rt else None), f"{ver[0]}.{ver[1]}"
    # 第二轮：无 GPU 节点或全部发行版均无兼容 CUDA 构建时，再回退纯 CPU 预编译包。
    for tag, _cuda_mains, _cudart_map, cpu_main in parsed:
        if cpu_main:
            return tag, cpu_main[0], cpu_main[1], None, None, None
    return None, None, None, None, None, None

def safe_extract(archive_path, target_dir):
    dest_real = Path(target_dir).resolve()
    dest_real.mkdir(parents=True, exist_ok=True)
    dest_str = str(dest_real)
    def inside(p):
        try:
            return os.path.commonpath([dest_str, str(p)]) == dest_str
        except ValueError:
            return False
    with tarfile.open(str(archive_path), "r:gz") as tf:
        members = tf.getmembers()
        validated = []
        total_size = 0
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
            tp = (dest_real / Path(*parts)).resolve()
            if not inside(tp):
                raise ValueError(f"越界成员拦截: {raw_name}")
            if m.issym():
                lr = (m.linkname or "").strip()
                # 禁止 .. 段：多个链接串联（如 b -> .、c -> b/..）可绕过逐个的词法越界检查。
                if not lr or lr.startswith(("/", "\\")) or "\\" in lr or ":" in lr or ".." in lr.split("/"):
                    raise ValueError(f"非法符号链接: {raw_name}")
                if not inside((tp.parent / lr).resolve()):
                    raise ValueError(f"符号链接越界拦截: {raw_name}")
            elif m.islnk():
                lr = (m.linkname or "").strip()
                lp = [s for s in lr.split("/") if s and s != "."]
                if not lr or lr.startswith(("/", "\\")) or "\\" in lr or ":" in lr or any(s == ".." for s in lp):
                    raise ValueError(f"非法硬链接: {raw_name}")
                if not inside((dest_real / Path(*lp)).resolve()):
                    raise ValueError(f"硬链接越界拦截: {raw_name}")
            elif m.isfile():
                total_size += max(0, int(m.size or 0))
                if total_size > MAX_EXTRACT_BYTES:
                    raise ValueError("解压体积超限")
            validated.append((m, tp))
        for m, tp in validated:
            if m.isdir():
                tp.mkdir(parents=True, exist_ok=True)
            elif m.isfile():
                tp.parent.mkdir(parents=True, exist_ok=True)
                if tp.is_symlink() or tp.exists():
                    tp.unlink()
                sf = tf.extractfile(m)
                if sf is not None:
                    with sf, open(tp, "wb") as df:
                        shutil.copyfileobj(sf, df, length=65536)
                    mb = int(m.mode or 0o644) & 0o755
                    if mb:
                        try:
                            os.chmod(tp, mb)
                        except OSError:
                            pass
            elif m.issym():
                tp.parent.mkdir(parents=True, exist_ok=True)
                if tp.is_symlink() or tp.exists():
                    tp.unlink()
                os.symlink(m.linkname, tp)
            elif m.islnk():
                lp = [s for s in m.linkname.split("/") if s and s != "."]
                lt = (dest_real / Path(*lp)).resolve()
                if lt.exists():
                    tp.parent.mkdir(parents=True, exist_ok=True)
                    if tp.is_symlink() or tp.exists():
                        tp.unlink()
                    os.link(lt, tp)

def asset_digest(releases, name):
    # GitHub API 的资产对象带 "digest": "sha256:<hex>"；HTML 兜底解析拿不到时返回空串。
    for rel in releases or []:
        for a in rel.get("assets") or []:
            if a.get("name") == name:
                d = str(a.get("digest") or "")
                if d.lower().startswith("sha256:") and re.fullmatch(r"[0-9a-fA-F]{64}", d[7:]):
                    return d[7:].lower()
    return ""

def download_stream(url, dst_path, want_sha256=""):
    if not is_safe_url(url):
        raise ValueError(f"下载地址不在官方白名单: {url}")
    req = urllib.request.Request(url, headers={"User-Agent": "colab-nexus/1.14.0"})
    total = 0
    hasher = hashlib.sha256()
    with urllib.request.urlopen(req, timeout=120) as resp, open(dst_path, "wb") as fp:
        # urlopen 会自动跟随重定向，最终落点也必须在官方白名单内。
        if not is_safe_url(resp.geturl()):
            raise ValueError(f"下载被重定向到白名单外地址: {resp.geturl()}")
        while True:
            chunk = resp.read(131072)
            if not chunk:
                break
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
        d = str(p.parent.resolve())
        if d not in dirs:
            dirs.append(d)
    # 兼容 2026 新版 Colab（CUDA 13 宿主机驱动 libcuda.so.1 在 /usr/lib64-nvidia，CUDA 12 运行时在 dist-packages/nvidia/*/lib，#723）
    for fixed_d in ("/usr/lib64-nvidia", "/usr/local/cuda/lib64"):
        if Path(fixed_d).is_dir() and fixed_d not in dirs:
            dirs.append(fixed_d)
    for pattern in (
        "/usr/local/lib/python*/dist-packages/nvidia/*/lib",
        "/usr/lib/python*/dist-packages/nvidia/*/lib",
        "/usr/local/cuda-*/lib64",
    ):
        for matched in sorted(_glob.glob(pattern)):
            if Path(matched).is_dir() and matched not in dirs:
                dirs.append(matched)
    return dirs

def fetch_releases_via_html():
    # 官方免 API 限流兜底：解析 /releases 列表提取最新 b<num> 正式版标签（避开 /releases/latest 可能指向无资产的 v1.x 标签）
    candidate_tags = []
    try:
        list_req = urllib.request.Request(
            "https://github.com/ggml-org/llama.cpp/releases",
            headers={"User-Agent": "colab-nexus/1.14.0"},
        )
        with urllib.request.urlopen(list_req, timeout=15) as resp:
            list_html = resp.read().decode("utf-8", errors="ignore")
        for t in re.findall(r"/ggml-org/llama\.cpp/releases/tag/(b\d+)", list_html):
            if t not in candidate_tags:
                candidate_tags.append(t)
            if len(candidate_tags) >= 6:
                break
    except Exception:
        pass
    if not candidate_tags:
        lat_req = urllib.request.Request(
            "https://github.com/ggml-org/llama.cpp/releases/latest",
            headers={"User-Agent": "colab-nexus/1.14.0"},
        )
        with urllib.request.urlopen(lat_req, timeout=15) as resp:
            final_url = str(resp.geturl() or "")
        m_tag = re.search(r"/releases/tag/([^/?#]+)", final_url)
        if m_tag:
            tag_fb = m_tag.group(1).strip()
            if re.fullmatch(r"[A-Za-z0-9._-]{1,64}", tag_fb):
                candidate_tags.append(tag_fb)
    out_rels = []
    for tag in candidate_tags:
        try:
            exp_url = f"https://github.com/ggml-org/llama.cpp/releases/expanded_assets/{tag}"
            exp_req = urllib.request.Request(exp_url, headers={"User-Agent": "colab-nexus/1.14.0"})
            with urllib.request.urlopen(exp_req, timeout=15) as resp:
                html = resp.read().decode("utf-8", errors="ignore")
            assets = []
            seen = set()
            for href in re.findall(r'href="(/ggml-org/llama\.cpp/releases/download/[^"]+)"', html):
                dl_url = "https://github.com" + href
                name = href.rsplit("/", 1)[-1].split("?", 1)[0]
                if name and name not in seen and is_safe_url(dl_url):
                    seen.add(name)
                    assets.append({"name": name, "browser_download_url": dl_url})
            if assets:
                out_rels.append({"tag_name": tag, "draft": False, "prerelease": False, "assets": assets})
        except Exception:
            continue
    return out_rels

def _has_symlink_in_chain(path):
    p = Path(path)
    for cur in (p, *p.parents):
        if cur.is_symlink():
            return True
    return False

def _is_safe_writable_dir(path, my_uid=None, create_mode=0o700):
    p = Path(path)
    raw = str(p)
    if not p.is_absolute() or ".." in p.parts or raw.startswith("//") or p in (Path("/"), Path("/tmp")):
        return False
    chain = list(reversed((p, *p.parents)))
    for anc in chain:
        try:
            if anc.is_symlink():
                return False
            if anc != p and anc.exists():
                st_a = anc.lstat()
                if my_uid is not None and (st_a.st_mode & 0o1000) == 0 and (st_a.st_mode & 0o002) != 0:
                    return False
        except OSError:
            return False
    try:
        missing = [d for d in chain if not d.exists()]
        for d in missing:
            if d.is_symlink():
                return False
            d.mkdir(mode=create_mode, exist_ok=True)
            if os.name == "posix":
                os.chmod(d, create_mode)
        if p.is_symlink() or not p.is_dir():
            return False
        if my_uid is not None:
            st = p.lstat()
            if st.st_uid != my_uid or (st.st_mode & 0o022) != 0:
                return False
        probe = tempfile.mkdtemp(prefix=".nexus-probe-", dir=str(p))
        os.rmdir(probe)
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
        fb = home / ".local" / "opt" / "nexus-llama"
        if _is_safe_writable_dir(fb, my_uid=uid, create_mode=0o700):
            if os.name == "posix":
                os.chmod(fb, 0o700)
            return fb
    run_dir = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
    if run_dir:
        fb_run = Path(run_dir) / "llama-bin"
        if _is_safe_writable_dir(fb_run, my_uid=uid, create_mode=0o700):
            return fb_run
    u = uid if uid is not None else 0
    fb_tmp = (Path(f"/tmp/colab-nexus-llama-{u}") if os.name == "posix" else Path(tempfile.gettempdir()) / f"colab-nexus-llama-{u}")
    if _is_safe_writable_dir(fb_tmp, my_uid=uid, create_mode=0o700):
        return fb_tmp
    raise RuntimeError("未能找到当前用户安全可写的 llama-server 安装目录")

def _write_safe_wrapper(wrapper_path, content, my_uid=None):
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
    flags = os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_BINARY", 0)
    fd = os.open(str(wrapper_path), flags, 0o755)
    with os.fdopen(fd, "wb") as fh:
        fh.write(content.encode("utf-8"))
    os.chmod(wrapper_path, 0o755)

def main():
    install_root = resolve_install_root()

    drv_cuda = detect_driver_cuda()
    print(f"[引擎安装] 检测到宿主机驱动最高 CUDA 版本: {drv_cuda or '无GPU/CPU模式'}", flush=True)
    releases = []
    try:
        api_req = urllib.request.Request(
            "https://api.github.com/repos/ggml-org/llama.cpp/releases?per_page=8",
            headers={"User-Agent": "colab-nexus/1.14.0", "Accept": "application/vnd.github+json"},
        )
        with urllib.request.urlopen(api_req, timeout=15) as resp:
            releases = json.loads(resp.read().decode("utf-8"))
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
    # 每个版本解压到独立子目录并清理旧版本：跨版本共用一个目录时，选二进制与拼 LD_LIBRARY_PATH 可能混入旧版 libggml。
    base_root = install_root
    safe_tag = re.sub(r"[^A-Za-z0-9._-]", "_", str(tag or "unknown"))[:64]
    if safe_tag in ("", ".", "..") or (base_root / safe_tag).is_symlink():
        raise ValueError("安装缓存版本目录无效")
    install_root = base_root / safe_tag
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    if install_root.is_symlink() or install_root.resolve().parent != base_root.resolve():
        raise ValueError("安装缓存版本目录存在路径逃逸或符号链接")
    if install_root.exists():
        if my_uid is not None and install_root.lstat().st_uid != my_uid:
            raise PermissionError("版本安装目录属主异常")
        shutil.rmtree(install_root, ignore_errors=True)
    install_root.mkdir(mode=0o700, exist_ok=True)
    with tempfile.TemporaryDirectory(prefix="nexus-llama-dl-", dir=str(base_root)) as td:
        main_tgz = Path(td) / "main.tar.gz"
        download_stream(murl, main_tgz, asset_digest(releases, mname))
        safe_extract(main_tgz, install_root)

        bin_cands = [p for p in install_root.rglob("llama-server") if p.is_file() and not p.is_symlink()]
        if not bin_cands:
            raise RuntimeError("解压包中未找到 llama-server 可执行文件")
        bin_path = sorted(bin_cands, key=lambda p: len(str(p)))[0].resolve()
        os.chmod(bin_path, 0o755)
        lib_dirs = collect_lib_dirs(install_root)
        if str(bin_path.parent) not in lib_dirs:
            lib_dirs.insert(0, str(bin_path.parent))

        if rturl:
            env_chk = dict(os.environ)
            env_chk["LD_LIBRARY_PATH"] = ":".join(lib_dirs) + (":" + env_chk["LD_LIBRARY_PATH"] if env_chk.get("LD_LIBRARY_PATH") else "")
            # 检查主程序及全部动态加载的 libggml-cuda*.so* 插件库（新版 llama.cpp 通过 dlopen 加载 CUDA 插件，单查主程序会漏检 libcudart 缺失导致静默回退 CPU）
            ldd_targets = [bin_path] + [p for p in install_root.rglob("libggml-cuda*.so*") if p.is_file()]
            need_rt = False
            for t_obj in ldd_targets:
                ldd_res = subprocess.run(["ldd", str(t_obj)], capture_output=True, text=True, env=env_chk, timeout=10, check=False)
                ldd_out = (ldd_res.stdout or "") + "\n" + (ldd_res.stderr or "")
                if any(("not found" in ln.lower()) and any(k in ln.lower() for k in ("libcudart", "libcublas", "libcusparse", "libcurand")) for ln in ldd_out.splitlines()):
                    need_rt = True
                    break
            if need_rt:
                print(f"[引擎安装] 检测到需补齐 CUDA 运行时库（保障 libggml-cuda GPU 卸载生效），正在拉取同版本 {rtname}...", flush=True)
                rt_tgz = Path(td) / "cudart.tar.gz"
                download_stream(rturl, rt_tgz, asset_digest(releases, rtname))
                safe_extract(rt_tgz, install_root)
                lib_dirs = collect_lib_dirs(install_root)
                if str(bin_path.parent) not in lib_dirs:
                    lib_dirs.insert(0, str(bin_path.parent))

        wrapper_content = (
            "#!/usr/bin/env bash\n"
            + f'export LD_LIBRARY_PATH={shlex.quote(":".join(lib_dirs))}:"${{LD_LIBRARY_PATH:-}}"\n'
            + f'exec {shlex.quote(str(bin_path))} "$@"\n'
        )
        wrapper_path = Path("/usr/local/bin/llama-server")
        try:
            _write_safe_wrapper(wrapper_path, wrapper_content, my_uid=my_uid)
        except OSError:
            wrapper_path = Path.home() / ".local" / "bin" / "llama-server"
            _write_safe_wrapper(wrapper_path, wrapper_content, my_uid=my_uid)

        ver_res = subprocess.run([str(wrapper_path), "--version"], capture_output=True, text=True, timeout=10, check=False)
        if ver_res.returncode == 0:
            first_ln = ((ver_res.stdout or "") + "\n" + (ver_res.stderr or "")).strip().splitlines()[0] if ((ver_res.stdout or "") + (ver_res.stderr or "")).strip() else tag
            print(f"[安装完成] 原生 llama-server 已就绪 ({wrapper_path})：{first_ln[:140]}", flush=True)
            # 新版本可用后再清理旧版本目录，失败时保留旧版本可用。
            for old in base_root.iterdir():
                if old != install_root:
                    if old.is_dir() and not old.is_symlink():
                        shutil.rmtree(old, ignore_errors=True)
                    else:
                        old.unlink(missing_ok=True)
        else:
            print(f"[安装警告] llama-server --version 校验未通过（退出码 {ver_res.returncode}），将自动容错回退", flush=True)

if __name__ == "__main__":
    try:
        main()
    except Exception as exc:
        print(f"[安装警告] 原生 llama-server 自动安装遇异常，已容错继续：{type(exc).__name__}: {str(exc)[:180]}", flush=True)
        sys.exit(0)
