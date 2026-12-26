"""离线核验公开发行目录。只有显式选择 --smoke 且校验清单受信时，才启动本机面板。"""

import argparse
from contextlib import closing, contextmanager
from dataclasses import dataclass
import hashlib
import http.client
import json
import os
from pathlib import Path
import platform
import re
import runpy
import shutil
import socket
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time
import zipfile


WIN = "colab-nexus-v2-windows-amd64.exe"
LEGACY_CLOUD = "colab-nexus-v2-windows-wsl2-amd64.exe"
LAST_SPLIT_WINDOWS = (2, 2, 11)
AMD64 = "colab-nexus-v2-linux-amd64"
ARM64 = "colab-nexus-v2-linux-arm64"
DESKTOP = "colab-nexus-v2-windows-amd64.zip"
SOURCE = "colab-fleet-source.zip"
THIRD = "colab-nexus-v2-third-party-sources.zip"
NOTICES = "THIRD-PARTY-NOTICES.txt"
SUMS = "SHA256SUMS.txt"
BINARIES = {WIN, AMD64, ARM64}
ASSETS = BINARIES | {DESKTOP, SOURCE, THIRD, NOTICES, "LICENSE", "install.sh"}
WINDOWS_MEMBERS = {WIN: WIN, NOTICES: NOTICES, "LICENSE": "LICENSE",
                   "使用说明.txt": "deploy/windows/使用说明.txt"}
LEGACY_WINDOWS_MEMBERS = {**WINDOWS_MEMBERS, "安装或打开 Colab 云卡.exe": LEGACY_CLOUD,
                          "启动星穹算力台.cmd": "deploy/windows/start.cmd"}
BUILDINFO_MAGIC = b"\xff Go buildinf:"
MODINFO_START = b"\x30\x77\xaf\x0c\x92\x74\x08\x02\x41\xe1\xc1\x07\xe6\xd6\x18\xe6"
MODINFO_END = b"\xf9\x32\x43\x31\x86\x18\x20\x72\x00\x82\x42\x10\x41\x16\xd8\xf2"
EXPECTED_MODULE = "github.com/yys9253462-gif/colab-nexus-v2"
EXPECTED_VERSION_SYMBOL = EXPECTED_MODULE + "/internal/core.Version"
REQUIRED_BUILD_TAGS = frozenset({"with_quic", "with_utls"})
ENTRY_SHELL_SCRIPTS = ("install.sh", "i", "scripts/start.sh", "deploy/windows/install-wsl2-guest.sh")
KEY_POWERSHELL_SCRIPTS = (
    "deploy/windows/install-wsl2.ps1",
    "deploy/windows/wsl2-window.ps1",
    "scripts/build-release.ps1",
    "scripts/start.ps1",
)
WINDOWS_RESERVED_NAMES = frozenset(
    {"con", "prn", "aux", "nul", *(f"com{i}" for i in range(1, 10)), *(f"lpt{i}" for i in range(1, 10))}
)
BINARY_TARGETS = {
    WIN: ("windows", "amd64"),
    LEGACY_CLOUD: ("windows", "amd64"),
    AMD64: ("linux", "amd64"),
    ARM64: ("linux", "arm64"),
}
# 仅复用受信的本地导出规则，绝不从待验目录或 ZIP 加载脚本。
_export_rules = runpy.run_path(str(Path(__file__).with_name("export-public-source.py")))
is_public = _export_rules["is_public"]
scan_sensitive_content = _export_rules["scan_sensitive_content"]


@dataclass(frozen=True)
class Release:
    folder: Path
    version: str
    sums: dict[str, str]
    schema: int


def require(valid, message):
    if not valid:
        raise ValueError(message)


def sha256(path):
    with path.open("rb") as handle:
        return hashlib.file_digest(handle, "sha256").hexdigest()


def read_manifest(folder, expected=None, *, assets=ASSETS):
    require({p.name for p in folder.iterdir()} == assets | {SUMS},
            f"发行目录必须恰好包含 {len(assets) + 1} 个附件")
    for name in assets | {SUMS}:
        info = (folder / name).lstat()
        require(stat.S_ISREG(info.st_mode) and info.st_size > 0 and
                not getattr(info, "st_file_attributes", 0) & stat.FILE_ATTRIBUTE_REPARSE_POINT,
                f"附件为空、链接或特殊文件 {name}")
    require((folder / SUMS).stat().st_size <= 8192, "清单过大")
    raw = (folder / SUMS).read_bytes()
    require(not raw.startswith(b"\xef\xbb\xbf"), "校验清单包含 UTF-8 BOM（Linux 安装器将校验失败）")
    require(b"\r" not in raw, "校验清单包含 CR/CRLF 换行符（须为纯 LF）")
    digest = hashlib.sha256(raw).hexdigest()
    if expected is not None:
        require(expected.lower() == digest, "清单与受信 SHA-256 不符")
    sums = {}
    for line in raw.decode("utf-8").splitlines():
        match = re.fullmatch(r"([a-fA-F0-9]{64}) [ *]([^/\\]+)", line)
        require(match and match[2] in assets and match[2] not in sums, "校验清单格式错误、未知项或重复项")
        sums[match[2]] = match[1].lower()
    require(set(sums) == assets, "校验清单缺项")
    for name, expected_hash in sums.items():
        require(sha256(folder / name) == expected_hash, f"附件 SHA-256 错误 {name}")
    return digest, sums


@contextmanager
def checked_zip(path):
    with zipfile.ZipFile(path) as archive:
        entries = archive.infolist()
        require(0 < len(entries) < 100000 and sum(e.file_size for e in entries) <= 2**30,
                f"ZIP 为空或超出验收大小 {path.name}")
        seen = set()
        for e in entries:
            name = e.filename.removesuffix("/")
            mode = stat.S_IFMT(e.external_attr >> 16)
            parts = name.split("/") if name else []
            require(e.orig_filename == e.filename and name and ":" not in name and "\\" not in name
                    and not name.startswith("/")
                    and all(
                        p not in {"", ".", ".."}
                        and not p.endswith((".", " "))
                        and not any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in p)
                        and p.split(".", 1)[0].rstrip(" ").lower() not in WINDOWS_RESERVED_NAMES
                        for p in parts
                    )
                    and mode in (0, stat.S_IFDIR if e.is_dir() else stat.S_IFREG)
                    and name.casefold() not in seen and not e.flag_bits & 1,
                    f"ZIP 路径重复、不安全、含 Windows 保留名/尾部点空格/控制字符或类型不支持 {path.name}")
            seen.add(name.casefold())
        require(archive.testzip() is None, f"ZIP 内容损坏 {path.name}")
        yield archive


def git_listing(repo, commit):
    # 只读取已有 Git 对象，不切换分支、不拉取缺失对象。
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(GIT_NO_LAZY_FETCH="1", GIT_NO_REPLACE_OBJECTS="1", GIT_ALLOW_PROTOCOL="")
    listing = subprocess.check_output(["git", "-C", str(repo), "ls-tree", "-rz", commit],
                                      env=env, timeout=30)
    result = {}
    for row in listing.split(b"\0"):
        if row:
            attrs, name = row.split(b"\t", 1)
            mode, kind, oid = attrs.split()
            require(kind == b"blob" and mode in {b"100644", b"100755"}, "Git 提交包含链接或特殊文件")
            result[name.decode()] = oid.decode()
    return result


def check_source(folder, version, sums, repo, commit, *, previous=False):
    prefix = f"colab-fleet-{version}/"
    with checked_zip(folder / SOURCE) as z:
        oid = z.comment.decode("ascii")
        require(re.fullmatch("[0-9a-f]{40}", oid) and (commit is None or commit == oid), "源码提交编号不符")
        require(all(n.startswith(prefix) for n in z.namelist()), "项目源码目录与版本不符")
        files = {n[len(prefix):] for n in z.namelist() if not n.endswith("/")}
        require(all(is_public(n) for n in files), "源码 ZIP 含公开范围以外的文件")
        require({"go.mod", "go.sum", "cmd/colab-nexus/main.go", "web/package.json", "README.md",
                 "LICENSE", "install.sh", "deploy/windows/start.cmd", "deploy/windows/使用说明.txt"}
                <= files, "项目源码 ZIP 缺少必要文件")
        if not previous:
            # 复用公开源码内容脱敏扫描器对归档内全部非二进制文件执行二次复检，封堵凭据外泄盲区。
            for rel_name in sorted(files):
                require(z.getinfo(prefix + rel_name).file_size <= 64 << 20, f"单个项目源码文件过大 {rel_name}")
                scan_sensitive_content(rel_name, z.read(prefix + rel_name))
            try:
                pkg_meta = json.loads(z.read(prefix + "web/package.json").decode("utf-8-sig"))
            except (UnicodeDecodeError, json.JSONDecodeError) as exc:
                raise ValueError(f"web/package.json 解析失败：{exc}") from exc
            pkg_ver = pkg_meta.get("version") if isinstance(pkg_meta, dict) else None
            require(pkg_ver == version,
                    f"web/package.json 版本号（{pkg_ver}）与发行版本 {version} 不一致")
        migrations = sorted(int(m[1]) for name in files if
                            (m := re.fullmatch(r"internal/infra/db/migrations/(\d+)_.*\.sql", name)))
        require(migrations and migrations == list(range(1, len(migrations) + 1)), "迁移编号缺失或重复")
        refs = dict(sums)
        for name in ("LICENSE", "install.sh", "deploy/windows/start.cmd", "deploy/windows/使用说明.txt"):
            with z.open(prefix + name) as stream:
                digest = hashlib.file_digest(stream, "sha256").hexdigest()
            require(name not in sums or digest == sums[name], f"源码与独立附件不一致 {name}")
            refs[name] = digest
        # 强制核验全部 Shell 脚本与短引导脚本均为纯 LF 且无 UTF-8 BOM。
        for script_name in sorted(n for n in files if n == "i" or n.endswith(".sh")):
            raw_script = z.read(prefix + script_name)
            require(not raw_script.startswith(b"\xef\xbb\xbf"), f"Linux 脚本包含 UTF-8 BOM：{script_name}")
            require(b"\r" not in raw_script, f"Linux 脚本包含 CR/CRLF 换行符：{script_name}")
        # 强制核验入口 Shell 脚本归档权限位含 POSIX 可执行位（0o111）。
        if not previous:
            for script_name in ENTRY_SHELL_SCRIPTS:
                if script_name in files:
                    unix_mode = z.getinfo(prefix + script_name).external_attr >> 16
                    require((unix_mode & 0o111) == 0o111, f"入口脚本缺少可执行权限位（0o111）：{script_name}")
            # 强制核验全部 PowerShell 脚本保留 UTF-8 BOM 且使用 CRLF，避免 Windows PowerShell 5.1 中文解析乱码。
            for ps_name in sorted(n for n in files if n.endswith(".ps1")):
                raw_ps = z.read(prefix + ps_name)
                require(raw_ps.startswith(b"\xef\xbb\xbf"), f"PowerShell 脚本缺少 UTF-8 BOM：{ps_name}")
                require(b"\n" not in raw_ps.replace(b"\r\n", b""), f"PowerShell 脚本包含非 CRLF 换行符：{ps_name}")
            if "deploy/windows/start.cmd" in files:
                raw_cmd = z.read(prefix + "deploy/windows/start.cmd")
                require(not raw_cmd.startswith(b"\xef\xbb\xbf"), "Windows 批处理脚本包含 UTF-8 BOM：deploy/windows/start.cmd")
                require(b"\n" not in raw_cmd.replace(b"\r\n", b""), "Windows 批处理脚本包含非 CRLF 换行符：deploy/windows/start.cmd")
        if repo is not None:
            listing = git_listing(repo, oid)
            require(files == listing.keys(), "项目源码与 Git 提交文件清单不符")
            for name, expected in listing.items():
                require(z.getinfo(prefix + name).file_size <= 64 << 20, "单个项目源码文件过大")
                data = z.read(prefix + name)
                if name.endswith(".ps1"):  # .gitattributes 指定归档时转为 CRLF
                    data = data.replace(b"\r\n", b"\n")
                blob = b"blob %d\0" % len(data) + data
                require(hashlib.sha1(blob, usedforsecurity=False).hexdigest() == expected,
                        f"项目源码与 Git 对象不符 {name}")
    print(f"源码 v{version}，提交 {oid}，{len(files)} 个文件，迁移 {migrations[-1]:04d}"
          + ("，已逐文件核对 Git" if repo else ""))
    return refs, migrations[-1]


def check_packages(folder, refs, windows_members):
    with checked_zip(folder / DESKTOP) as z:
        require(set(z.namelist()) == windows_members.keys(), "Windows ZIP 文件清单不符")
        for name, key in windows_members.items():
            with z.open(name) as stream:
                require(hashlib.file_digest(stream, "sha256").hexdigest() == refs[key],
                        f"Windows ZIP 内文件不符 {name}")
    with checked_zip(folder / THIRD) as z:
        roots = {n.split("/", 1)[0] for n in z.namelist()}
        require(roots == {"npm", "go-modules", "go-toolchain", NOTICES}, "第三方源码 ZIP 清单不符")
        with z.open(NOTICES) as stream:
            require(hashlib.file_digest(stream, "sha256").hexdigest() == refs[NOTICES], "第三方声明不一致")


def matches_platform(name, data):
    if name in (WIN, LEGACY_CLOUD):
        # PE 文件头的偏移量和 IMAGE_FILE_MACHINE_AMD64。
        offset = int.from_bytes(data[60:64], "little")
        return data.startswith(b"MZ") and data[offset:offset + 6] == b"PE\0\0\x64\x86"
    # 小端 64 位 ELF，e_machine 分别为 EM_X86_64 和 EM_AARCH64。
    machine = 62 if name == AMD64 else 183
    return data.startswith(b"\x7fELF\x02\x01") and int.from_bytes(data[18:20], "little") == machine


def windows_subsystem(data):
    # 仅接受 PE32+ 可选头；Subsystem 位于可选头内偏移 68。
    pe = int.from_bytes(data[60:64], "little")
    header = pe + 24
    size = int.from_bytes(data[pe + 20:pe + 22], "little")
    require(pe >= 64 and size >= 70 and header + size <= len(data)
            and data[header:header + 2] == b"\x0b\x02", "Windows 程序 PE 可选头无效")
    return int.from_bytes(data[header + 68:header + 70], "little")


def _decode_uvarint(data, pos):
    value = 0
    shift = 0
    for _ in range(10):
        if pos >= len(data):
            return None, pos
        byte = data[pos]
        pos += 1
        value |= (byte & 0x7F) << shift
        if byte < 0x80:
            return value, pos
        shift += 7
    return None, pos


def _unquote_build_value(raw):
    if len(raw) >= 2 and raw[0] == '"' and raw[-1] == '"':
        # 优先按标准 JSON 双引号串还原（覆盖 \t/\n/\r/\"/\\/\uXXXX），若含 Go 扩展转义（\xHH/\a/\v/\UHHHHHHHH）则按字面量状态机解码。
        try:
            decoded = json.loads(raw)
            if isinstance(decoded, str):
                return decoded
        except ValueError:
            pass
        inner = raw[1:-1]
        simple_map = {
            "a": "\a",
            "b": "\b",
            "f": "\f",
            "n": "\n",
            "r": "\r",
            "t": "\t",
            "v": "\v",
            "\\": "\\",
            '"': '"',
        }
        out = []
        i = 0
        n = len(inner)
        while i < n:
            ch = inner[i]
            if ch != "\\" or i + 1 >= n:
                out.append(ch)
                i += 1
                continue
            nxt = inner[i + 1]
            if nxt in simple_map:
                out.append(simple_map[nxt])
                i += 2
            elif nxt == "x" and i + 4 <= n:
                try:
                    out.append(chr(int(inner[i + 2:i + 4], 16)))
                    i += 4
                    continue
                except ValueError:
                    out.append(nxt)
                    i += 2
            elif nxt == "u" and i + 6 <= n:
                try:
                    out.append(chr(int(inner[i + 2:i + 6], 16)))
                    i += 6
                    continue
                except ValueError:
                    out.append(nxt)
                    i += 2
            elif nxt == "U" and i + 10 <= n:
                try:
                    out.append(chr(int(inner[i + 2:i + 10], 16)))
                    i += 10
                    continue
                except ValueError:
                    out.append(nxt)
                    i += 2
            else:
                out.append(nxt)
                i += 2
        return "".join(out)
    return raw


def parse_go_buildinfo(data):
    """纯 Python 解析 Go 1.18+ 内嵌构建信息段，无需依赖本机 Go 工具链。"""
    start = 0
    while (idx := data.find(BUILDINFO_MAGIC, start)) != -1:
        start = idx + 1
        if idx + 32 > len(data):
            break
        ptr_size = data[idx + 14]
        flags = data[idx + 15]
        if ptr_size not in (4, 8) or not (flags & 2):
            continue
        ver_len, pos = _decode_uvarint(data, idx + 32)
        if ver_len is None or ver_len == 0 or ver_len > 256 or pos + ver_len > len(data):
            continue
        go_ver_raw = data[pos:pos + ver_len]
        if not go_ver_raw.startswith(b"go1."):
            continue
        pos += ver_len
        mod_len, pos = _decode_uvarint(data, pos)
        if mod_len is None or mod_len < 32 or mod_len > (8 << 20) or pos + mod_len > len(data):
            continue
        mod_raw = data[pos:pos + mod_len]
        if not (mod_raw.startswith(MODINFO_START) and mod_raw.endswith(MODINFO_END)):
            continue
        try:
            go_ver = go_ver_raw.decode("ascii")
            mod_text = mod_raw[16:-16].decode("utf-8")
        except UnicodeDecodeError:
            continue
        info = {"go_version": go_ver, "path": "", "mod": "", "build": {}}
        for line in mod_text.splitlines():
            parts = line.split("\t")
            if len(parts) >= 2 and parts[0] == "path":
                info["path"] = parts[1]
            elif len(parts) >= 2 and parts[0] == "mod":
                info["mod"] = parts[1]
            elif len(parts) >= 2 and parts[0] == "build":
                kv = parts[1]
                if "=" in kv:
                    key, val = kv.split("=", 1)
                    info["build"][key] = _unquote_build_value(val)
                else:
                    info["build"][kv] = ""
        return info
    return None


def _has_executable_sections(name, data):
    if len(data) >= 4096:
        return True
    if name in (WIN, LEGACY_CLOUD):
        pe = int.from_bytes(data[60:64], "little")
        if pe + 8 <= len(data):
            return int.from_bytes(data[pe + 6:pe + 8], "little") > 0
        return False
    if len(data) >= 64:
        e_phnum = int.from_bytes(data[56:58], "little")
        e_shnum = int.from_bytes(data[60:62], "little")
        return e_phnum > 0 or e_shnum > 0
    return False


def check_go_buildinfo(name, data, version, *, previous=False):
    info = parse_go_buildinfo(data)
    if info is None:
        if BUILDINFO_MAGIC in data or _has_executable_sections(name, data):
            raise ValueError(f"程序缺少有效的 Go 构建信息段 {name}")
        return
    mod_path = info.get("mod", "")
    main_path = info.get("path", "")
    require(mod_path == EXPECTED_MODULE or main_path.startswith(EXPECTED_MODULE + "/"),
            f"程序主模块路径不符 {name}")
    build_settings = info["build"]
    expected_target = BINARY_TARGETS.get(name)
    if expected_target is not None:
        exp_os, exp_arch = expected_target
        got_os = build_settings.get("GOOS")
        got_arch = build_settings.get("GOARCH")
        if not previous:
            require((got_os, got_arch) == (exp_os, exp_arch),
                    f"程序构建信息中的目标平台 GOOS/GOARCH（{got_os}/{got_arch}）与文件名不符 {name}")
        elif got_os is not None or got_arch is not None:
            require((got_os, got_arch) == (exp_os, exp_arch),
                    f"程序构建信息中的目标平台 GOOS/GOARCH（{got_os}/{got_arch}）与文件名不符 {name}")
    if name in BINARIES:
        raw_tags = build_settings.get("-tags", "")
        tags = {t.strip() for t in re.split(r"[\s,]+", raw_tags) if t.strip()}
        require(REQUIRED_BUILD_TAGS <= tags,
                f"程序缺少必需的 Go 构建标签（with_quic,with_utls）{name}")
        require(build_settings.get("CGO_ENABLED") == "0",
                f"程序未启用纯静态编译（CGO_ENABLED=0）{name}")
        if not previous:
            require(build_settings.get("-trimpath") == "true",
                    f"程序未启用路径裁剪（-trimpath=true）{name}")
        elif "-trimpath" in build_settings:
            require(build_settings.get("-trimpath") == "true",
                    f"历史基线程序显式关闭了路径裁剪（-trimpath）{name}")
    ldflags = build_settings.get("-ldflags", "")
    ver_pat = rf"v?{re.escape(version)}" if previous else rf"v{re.escape(version)}"
    any_version_x_re = re.compile(
        rf"(?:^|\s)-X(?:=|\s+)['\"]?{re.escape(EXPECTED_VERSION_SYMBOL)}=([^\s'\"]+)['\"]?(?=\s|$)"
    )
    matched_versions = [m.group(1) for m in any_version_x_re.finditer(ldflags)]
    # Go 官方编译器（cmd/go/internal/load/pkg.go）开启 -trimpath=true 时必然剥离 build -ldflags=...（两者互斥）；
    # 因此仅当 buildinfo 实际存在 -ldflags（或未启用 -trimpath）时校验 -X 版本符号，真实 -trimpath 产物由 has_embedded_version 边界校验与 --smoke 把关（SE-OPS-07）。
    if name in BINARIES:
        if ldflags or build_settings.get("-trimpath") != "true":
            require(len(matched_versions) == 1 and bool(re.fullmatch(ver_pat, matched_versions[0])),
                    f"程序构建信息缺少、重复或未匹配完整内嵌版本符号（{EXPECTED_VERSION_SYMBOL}）{name}")
    elif ldflags and "Version=" in ldflags:
        require(len(matched_versions) == 1 and bool(re.fullmatch(ver_pat, matched_versions[0])),
                f"程序构建信息中的内嵌版本标记重复或不符 {name}")


def _valid_version_boundary(data, idx):
    if idx == 0:
        return True
    prev = data[idx - 1]
    if prev < 0x20 or prev >= 0x7F:
        return True
    # 拒绝前导小写字母、数字及标识符/路径/引号字符（防止 xyzv2.2.28\0、pkg/v2.2.28\0、1v2.2.28\0 假阳性）。
    if prev in b"abcdefghijklmnopqrstuvwxyz0123456789_/-.:=\"'":
        return False
    # 仅放行链接器只读段紧邻的 4 字节二进制浮点/整型常量（如 \0\0\x60? 或 \0\0\xa0D），
    # 要求其前 2 字节内至少含一个 NUL 或非打印字节，拦截 XYZv2.2.28\0、foo?v2.2.28\0 等可打印文本误匹配。
    window = data[max(0, idx - 3):idx - 1]
    return any(b < 0x20 or b >= 0x7F for b in window)


def has_embedded_version(data, version, *, previous=False):
    suffix = version.encode("ascii") + b"\0"
    needle = b"v" + suffix
    start = 0
    while (idx := data.find(needle, start)) != -1:
        if _valid_version_boundary(data, idx):
            return True
        start = idx + 1
    if previous and (b"\0" + suffix) in data:
        return True
    return False


def verify(folder, version, *, trusted=None, compare=None, repo=None, commit=None, previous=False):
    folder = folder.resolve(strict=True)
    version = version.removeprefix("v")
    require(re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version), "请使用正式发行版本号")
    # 格式由上一个版本号决定，不可根据目录内容自动退回宽松校验。
    legacy = previous and tuple(map(int, version.split("."))) <= LAST_SPLIT_WINDOWS
    assets = ASSETS | {LEGACY_CLOUD} if legacy else ASSETS
    digest, sums = read_manifest(folder, trusted, assets=assets)
    if compare is not None:
        require(not folder.samefile(compare), "比对目录与发行目录相同")
        read_manifest(compare, digest, assets=assets)
    refs, schema = check_source(folder, version, sums, repo, commit, previous=previous)
    check_packages(folder, refs, LEGACY_WINDOWS_MEMBERS if legacy else WINDOWS_MEMBERS)
    for name in (BINARIES | {LEGACY_CLOUD} if legacy else BINARIES):
        path = folder / name
        require(path.stat().st_size <= 256 << 20, f"程序大小超出验收范围 {name}")
        data = path.read_bytes()
        require(matches_platform(name, data), f"程序平台或架构不符 {name}")
        if name in (WIN, LEGACY_CLOUD):
            expected = 3 if legacy and name == WIN else 2
            require(windows_subsystem(data) == expected, f"Windows 程序图形或控制台子系统不符 {name}")
        check_go_buildinfo(name, data, version, previous=previous)
        # Go 的 -X 字符串以 NUL 结束，但前一个字节可以属于相邻二进制只读常量。
        # 校验左侧边界以拦截普通可打印文本子串（如 xyzv2.2.28\0）假阳性；兼容无 v 旧版仍要求左侧 NUL。
        require(has_embedded_version(data, version, previous=previous),
                f"程序内嵌版本标记不符 {name}")
    count = len(assets) + 1
    print(f"附件 {count}/{count}、ZIP 3/3 完整" + ("，两个目录一致" if compare else "")
          + f"，清单 SHA-256 {digest}", flush=True)
    return Release(folder, version, sums, schema)


def local_binary():
    arch = platform.machine().lower()
    if sys.platform == "win32" and arch in ("amd64", "x86_64"):
        return WIN
    if sys.platform == "linux" and arch in ("amd64", "x86_64", "arm64", "aarch64"):
        require(os.geteuid() != 0, "请使用普通 Linux 用户演练")
        return ARM64 if arch in ("arm64", "aarch64") else AMD64
    raise ValueError("启动演练只支持 Windows x64、Linux amd64 和 Linux arm64")


def isolated_env(root, data):
    env = {k: os.environ[k] for k in ("SystemRoot", "WINDIR") if k in os.environ}
    for key in ("HOME", "TMPDIR", "TMP", "TEMP", "APPDATA", "LOCALAPPDATA", "USERPROFILE"):
        env[key] = str(root)
    env.update(COLAB_NEXUS_MODE="simulation", COLAB_NEXUS_DATA_DIR=str(data),
               COLAB_NEXUS_DB_PATH=str(data / "nexus_v2.db"),
               HTTPS_PROXY="http://127.0.0.1:0", HTTP_PROXY="http://127.0.0.1:0")
    return env


def fetch(port, path):
    # HTTPConnection 直连本机，既不继承代理，也不跟随重定向。
    with closing(http.client.HTTPConnection("127.0.0.1", port, timeout=2)) as conn:
        conn.request("GET", path)
        with conn.getresponse() as response:
            require(response.status == 200, f"{path} 返回 HTTP {response.status}")
            return response.read(1 << 20)


def probe(process, port, version):
    deadline = time.monotonic() + 25
    while time.monotonic() < deadline:
        require(process.poll() is None, "隔离面板提前退出")
        try:
            health = json.loads(fetch(port, "/api/health"))
            break
        except (OSError, http.client.HTTPException):
            time.sleep(0.1)
    else:
        raise ValueError("等待隔离面板启动超时")
    require(health.get("status") == "ok" and health.get("role") == "control"
            and health.get("mode") == "simulation" and health.get("version") in (version, "v" + version),
            "面板健康状态、角色、模式或实际版本不符")
    require(json.loads(fetch(port, "/api/ready")).get("ready") is True, "面板未就绪")
    require(b'id="app"' in fetch(port, "/") and process.poll() is None, "面板首页加载失败")


def check_db(db, schema):
    require(db.execute("PRAGMA integrity_check").fetchall() == [("ok",)], "SQLite 完整性检查失败")
    versions = db.execute("SELECT version_id FROM goose_db_version WHERE is_applied=1 "
                          "AND version_id>0 ORDER BY version_id").fetchall()
    require(versions == [(i,) for i in range(1, schema + 1)], "SQLite 实际迁移与源码不符")


def start(release, root, data, stage):
    binary = local_binary()
    executable = root / (stage + (".exe" if binary == WIN else ""))
    shutil.copyfile(release.folder / binary, executable)
    executable.chmod(0o700)
    require(sha256(executable) == release.sums[binary], "临时程序的 SHA-256 不符")
    data.mkdir(exist_ok=True)
    # 使用本次演练的本地缓存，避免触发控制面的后台更新查询。
    tag = "v" + release.version
    cache = {"checked_at": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()),
             "releases": [{"tag": tag, "url": "https://github.com/yys9253462-gif/colab-fleet/releases/tag/" + tag}]}
    (data / "github-release-cache.json").write_text(json.dumps(cache), encoding="utf-8")
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    args = [str(executable), "serve", "--host", "127.0.0.1", "--port", str(port), "--role", "control"]
    proc = subprocess.Popen(args, cwd=root, env=isolated_env(root, data), stdin=subprocess.DEVNULL,
                            stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                            creationflags=subprocess.CREATE_NO_WINDOW if os.name == "nt" else 0)
    try:
        probe(proc, port, release.version)
    finally:
        if proc.poll() is None:
            proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
    dbfile = data / "nexus_v2.db"
    require(dbfile.is_file() and dbfile.resolve() == dbfile, "临时 SQLite 数据文件缺失或为链接")
    with closing(sqlite3.connect(dbfile.as_uri() + "?mode=rw", uri=True)) as db:
        check_db(db, release.schema)
    print(f"{stage} v{release.version} 健康、就绪、首页 HTTP 200，SQLite {release.schema:04d} 完整", flush=True)
    return dbfile


def verify_marker(path):
    with closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True)) as db:
        require(db.execute("SELECT stage FROM release_probe").fetchall() == [("baseline",)],
                "临时库的升级或还原标记不符")


def rehearse(candidate, previous):
    with tempfile.TemporaryDirectory(prefix="fleet-release-") as tmp:
        root = Path(tmp).resolve()
        data = root / "data"
        if previous is None:
            start(candidate, root, data, "candidate")
            return
        original = start(previous, root, data, "baseline")
        snapshot = root / "baseline.db"
        with closing(sqlite3.connect(original)) as db, closing(sqlite3.connect(snapshot)) as backup:
            db.execute("CREATE TABLE release_probe(stage TEXT)")
            db.execute("INSERT INTO release_probe VALUES ('baseline')")
            db.commit()
            db.backup(backup)
            check_db(backup, previous.schema)
        try:
            upgraded = start(candidate, root, data, "candidate")
            verify_marker(upgraded)
            with closing(sqlite3.connect(upgraded)) as db:
                db.execute("UPDATE release_probe SET stage='candidate'")
                db.commit()
        finally:
            # 使用新目录还原，避免复用候选库的 WAL 或覆盖失败现场。
            restored = root / "restored"
            restored.mkdir()
            shutil.copyfile(snapshot, restored / "nexus_v2.db")
            verify_marker(start(previous, root, restored, "rollback"))
            print("原版已从升级前的 SQLite 快照恢复，演练标记一致", flush=True)


def main(argv=None):
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("folder", type=Path, help="待验的公开发行目录")
    parser.add_argument("--version", required=True, help="预期正式版本，如 v2.1.31")
    parser.add_argument("--compare", type=Path, help="额外核对目录，如独立回下载的附件")
    parser.add_argument("--commit", help="预期的 40 位公开提交号")
    parser.add_argument("--repo", type=Path, help="本地受信的公开仓库，按归档提交逐文件比对")
    parser.add_argument("--smoke", action="store_true", help="启动本机程序，须提供可信清单摘要")
    parser.add_argument("--sha256", help="从独立可信渠道取得的 SHA256SUMS.txt 的 SHA-256")
    parser.add_argument("--previous", type=Path, help="原版本的完整发行目录，用于升级回滚演练")
    parser.add_argument("--previous-version", help="原版本号")
    parser.add_argument("--previous-sha256", help="原版的可信清单摘要")
    args = parser.parse_args(argv)
    old = (args.previous, args.previous_version, args.previous_sha256)
    if args.smoke and not args.sha256:
        parser.error("--smoke 必须提供独立的 --sha256 清单摘要")
    if any(v is not None for v in old) and not (all(old) and args.smoke):
        parser.error("升级演练需要 --smoke、--previous、--previous-version 和 --previous-sha256")
    candidate = verify(args.folder, args.version, trusted=args.sha256, compare=args.compare,
                       repo=args.repo, commit=args.commit)
    if not args.smoke:
        print("只读核验结束，未执行发行件")
        return
    previous = None
    if args.previous:
        previous = verify(args.previous, args.previous_version, trusted=args.previous_sha256, previous=True)
        require(tuple(map(int, previous.version.split("."))) < tuple(map(int, candidate.version.split(".")))
                and previous.schema <= candidate.schema, "原版应早于候选版，且迁移编号不得更高")
    rehearse(candidate, previous)
    print("隔离演练完成，已清理临时目录")


if __name__ == "__main__":
    try:
        main()
    except (OSError, ValueError, RuntimeError, KeyError, zipfile.BadZipFile, sqlite3.Error,
            subprocess.SubprocessError, http.client.HTTPException) as exc:
        sys.exit(f"发行验收失败，{exc}")
