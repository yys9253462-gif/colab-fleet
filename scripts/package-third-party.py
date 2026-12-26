"""随发行包提供三个目标平台链接的 Go 模块和前端生产依赖的源码及许可。"""

import argparse
import base64
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import stat
import subprocess
import tempfile
import zipfile


ROOT = Path(__file__).resolve().parents[1]
WEB = ROOT / "web"
SOURCE_NAME = "colab-nexus-v2-third-party-sources.zip"
NOTICE_NAME = "THIRD-PARTY-NOTICES.txt"
LEGAL_FILE = re.compile(r"^(?:licen[sc]e|copying|notice|copyright|patents|attributions?)(?:$|[._-])", re.I)

# npm 发布的 6.6.4 包只有 MIT 元数据，保留该发布的 gitHead 对应的上游原文。
# https://github.com/vuejs/vue-devtools/blob/df6ab6bb7791a7a525a97990de73b3ea5e9a1941/LICENSE
VUE_DEVTOOLS_LICENSE_SHA = "050bbca6960784db52ff387271bf2ecc5cbed7cf8581b415d528a6ecb6585015"


def is_legal_file(relative):
    path = Path(relative)
    if "testdata" in path.parts or not LEGAL_FILE.match(path.name):
        return False
    return path.suffix.lower() not in {
        ".go", ".py", ".rs", ".c", ".h", ".cpp", ".ts", ".js", ".jsx", ".tsx", ".vue", ".mjs", ".cjs", ".map", ".json", ".svg",
    }


def go(*args, **env):
    # GONOSUMDB="none" 与 GONOPROXY="none" 显式阻断回落 GOPRIVATE，确保走官方代理与校验和库。
    build_env = dict(os.environ, GOPROXY="https://proxy.golang.org", GONOSUMDB="none",
                     GONOPROXY="none", GOSUMDB="sum.golang.org", GOWORK="off")
    return subprocess.check_output(["go", *args], cwd=ROOT, env={**build_env, **env},
                                   encoding="utf-8")


def _is_reparse_or_link(path: Path) -> bool:
    if path.is_symlink():
        return True
    if hasattr(os.path, "isjunction") and os.path.isjunction(path):
        return True
    try:
        info = path.lstat()
    except OSError:
        return False
    return bool(getattr(info, "st_file_attributes", 0) & getattr(stat, "FILE_ATTRIBUTE_REPARSE_POINT", 0))


def inspect_go_module_zip(zip_path: Path, version: str | None = None) -> tuple[str, list[tuple[str, bytes]]]:
    """单趟读取 Go 模块 ZIP：按 dirhash.Hash1 规范重算目录哈希（跳过 '/' 目录条目），并按需同步提取法律声明文本。"""
    hashes = hashlib.sha256()
    legal_files: list[tuple[str, bytes]] = []
    ver_marker = f"@{version}/" if version is not None else None
    with zipfile.ZipFile(zip_path) as module:
        for member in sorted(module.namelist()):
            if member.endswith("/"):
                continue
            parts = member.split(ver_marker, 1) if ver_marker is not None else ()
            capture_legal = len(parts) == 2 and is_legal_file(parts[1])
            with module.open(member) as stream:
                if capture_legal:
                    data = stream.read()
                    digest = hashlib.sha256(data).hexdigest()
                    legal_files.append((parts[1], data))
                else:
                    digest = hashlib.file_digest(stream, "sha256").hexdigest()
            hashes.update(f"{digest}  {member}\n".encode())
    return "h1:" + base64.b64encode(hashes.digest()).decode(), legal_files


def compute_go_zip_dirhash(zip_path: Path) -> str:
    """按 Go 官方 dirhash.Hash1 规范重算模块 ZIP 目录哈希，跳过 '/' 结尾的目录条目。"""
    dirhash, _ = inspect_go_module_zip(zip_path)
    return dirhash


def add(archive, name, data, compressed=True):
    entry = zipfile.ZipInfo(name)
    entry.create_system = 3
    entry.external_attr = 0o100644 << 16
    entry.compress_type = zipfile.ZIP_DEFLATED if compressed else zipfile.ZIP_STORED
    with archive.open(entry, "w", force_zip64=True) as handle:
        if isinstance(data, Path):
            with data.open("rb") as source:
                shutil.copyfileobj(source, handle)
        else:
            handle.write(data)


def notice(buf, filename, data):
    buf.extend([f"\n--- {filename} ---\n", data.decode("utf-8-sig", errors="replace").rstrip(), "\n"])


def linked_modules(build_dir, compiler):
    modules = {}
    for osname, arch in (("linux", "amd64"), ("linux", "arm64"), ("windows", "amd64")):
        name = f"colab-nexus-v2-{osname}-{arch}" + (".exe" if osname == "windows" else "")
        binary = build_dir / name
        if not binary.is_file():
            raise RuntimeError(f"请先构建发行程序 {name}")
        info = json.loads(go("version", "-m", "-json", str(binary)))
        settings = {row["Key"]: row["Value"] for row in info["Settings"]}
        if (settings.get("GOOS"), settings.get("GOARCH")) != (osname, arch) or info["GoVersion"] != compiler:
            raise RuntimeError(f"{name} 的平台或编译器与发行环境不同")
        if not {"with_quic", "with_utls"} <= set(settings.get("-tags", "").split(",")):
            raise RuntimeError(f"{name} 缺少发行构建标签")
        for dep in info["Deps"]:
            key = (dep["Path"], dep["Version"])
            if dep.get("Replace") or not dep.get("Sum") or modules.get(key, dep["Sum"]) != dep["Sum"]:
                raise RuntimeError(f"{name} 中存在不能验证的依赖 {key[0]}")
            modules[key] = dep["Sum"]
    return modules


def collect_go(archive, buf, build_dir):
    tool = json.loads(go("env", "-json", "GOVERSION", "GOROOT"))
    buf.append(f"\nGo 工具链和标准库 {tool['GOVERSION']}\nhttps://go.dev/dl/\n")
    goroot = Path(tool["GOROOT"])
    for file in ("LICENSE", "PATENTS"):
        data = (goroot / file).read_bytes()
        add(archive, f"go-toolchain/{file}", data)
        notice(buf, file, data)
    for source in sorted((goroot / "src").rglob("*")):
        if source.is_file() and is_legal_file(source.relative_to(goroot)):
            rel = source.relative_to(goroot).as_posix()
            data = source.read_bytes()
            add(archive, f"go-toolchain/{rel}", data)
            notice(buf, rel, data)
    modules = linked_modules(build_dir, tool["GOVERSION"])
    sums = {tuple(row.split()) for row in (ROOT / "go.sum").read_text(encoding="utf-8").splitlines()}
    records = go("mod", "download", "-json", *(f"{n}@{v}" for n, v in sorted(modules))).strip()
    decoder = json.JSONDecoder()
    while records:
        item, stop = decoder.raw_decode(records)
        records = records[stop:].lstrip()
        name, version = item["Path"], item["Version"]
        expected = item["Sum"]
        if (name, version, expected) not in sums or expected != modules[(name, version)]:
            raise RuntimeError(f"源码、go.sum 与发行程序的版本不一致 {name}@{version}")
        src = Path(item["Zip"])
        buf.append(f"\nGo 模块 {name} {version}\nhttps://pkg.go.dev/{name}@{version}\n{expected}\n")
        # 单趟打开模块 ZIP，同时重算 Go 官方 h1 目录哈希并提取法律声明，避免重复解压读取。
        actual_hash, legal_files = inspect_go_module_zip(src, version)
        if actual_hash != expected:
            raise RuntimeError(f"模块缓存校验失败 {name}@{version}")
        for legal_name, legal_data in legal_files:
            notice(buf, legal_name, legal_data)
        add(archive, f"go-modules/{name}@{version}.zip", src, compressed=False)
    return len(modules)


def installed_package(parent, name):
    # 与 Node 的包解析相同，从依赖自己的目录向上查找；兼容 pnpm 的隔离布局。
    for context in (parent, *parent.parents):
        if not context.is_relative_to(WEB):
            break
        root = context / "node_modules" / name
        if (root / "package.json").is_file():
            real = root.resolve()
            if not real.is_relative_to(WEB / "node_modules"):
                raise RuntimeError(f"依赖位于发行工作区之外：{name}")
            return real
    return None


def production_packages():
    found = {}
    seen = set()
    pending = [WEB]
    while pending:
        parent = pending.pop()
        if parent in seen:
            continue
        seen.add(parent)
        manifest = json.loads((parent / "package.json").read_text(encoding="utf-8"))
        deps = set(manifest.get("dependencies", {}))
        optional = set(manifest.get("optionalDependencies", {}))
        optional.update(name for name, options in manifest.get("peerDependenciesMeta", {}).items()
                        if options.get("optional"))
        deps.update(optional)
        deps.update(manifest.get("peerDependencies", {}))
        if parent != WEB:
            key = (manifest["name"], manifest["version"])
            prev = found.get(key)
            if prev is not None and prev[0] != parent:
                raise RuntimeError(f"检测到同名同版依赖的多份物理路径冲突：{key[0]}@{key[1]}")
            found[key] = (parent, manifest)
        for name in sorted(deps):
            resolved = installed_package(parent, name)
            if resolved:
                pending.append(resolved)
            elif name not in optional:
                raise RuntimeError(f"缺少 {name}，请先在 web 完成冻结锁文件安装")
    # 构建工具可能注入加载辅助函数或基础样式，随包保留其上游发布内容与许可。
    for name in ("vite", "tailwindcss", "@vitejs/plugin-vue"):
        directory = installed_package(WEB, name)
        if directory is None:
            raise RuntimeError(f"缺少实际使用的构建工具 {name}")
        manifest = json.loads((directory / "package.json").read_text(encoding="utf-8"))
        found[(name, manifest["version"])] = (directory, manifest)
    return found


def collect_web(archive, buf):
    found = production_packages()
    lock = (WEB / "pnpm-lock.yaml").read_text(encoding="utf-8")
    for (name, version), (directory, manifest) in sorted(found.items()):
        entry = re.escape(f"{name}@{version}")
        if not re.search(rf"^  (?:'{entry}'|{entry}):\s*$", lock, re.M):
            raise RuntimeError(f"锁文件未记录已安装版本 {name}@{version}")
        url = f"https://www.npmjs.com/package/{name}/v/{version}"
        prefix = f"npm/{name}@{version}"
        buf.append(f"\n前端组件 {name} {version}\n{url}\n{manifest.get('license', '')}\n")
        notices = []
        root_real = directory.resolve()
        for path, subdirs, files in os.walk(directory, followlinks=False):
            kept_subdirs = []
            for d in sorted(subdirs):
                if d in {"node_modules", ".git", ".bin"}:
                    continue
                sub = Path(path) / d
                sub_rel = sub.relative_to(directory).as_posix()
                if _is_reparse_or_link(sub) or not sub.resolve().is_relative_to(root_real):
                    raise RuntimeError(f"依赖中发现目录符号链接、联接点或越界路径 {name}/{sub_rel}")
                kept_subdirs.append(d)
            subdirs[:] = kept_subdirs
            for file in sorted(files):
                source = Path(path) / file
                relative = source.relative_to(directory).as_posix()
                if _is_reparse_or_link(source) or not source.resolve().is_relative_to(root_real):
                    raise RuntimeError(f"依赖中发现意外文件链接或越界路径 {name}/{relative}")
                add(archive, f"{prefix}/{relative}", source)
                if is_legal_file(relative):
                    notices.append((relative, source.read_bytes()))
        if not notices and (name, version) == ("@vue/devtools-api", "6.6.4"):
            data = (ROOT / "scripts/release-notices/vue-devtools-api-6.6.4-MIT.txt").read_bytes()
            if hashlib.sha256(data).hexdigest() != VUE_DEVTOOLS_LICENSE_SHA:
                raise RuntimeError(f"官方附加许可校验失败 {name}")
            add(archive, f"{prefix}/LICENSE", data)
            notices.append(("LICENSE", data))
        if not notices:
            raise RuntimeError(f"找不到上游许可文件 {name}@{version}")
        for file, data in notices:
            notice(buf, file, data)
    return len(found)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("output", type=Path, help="发行产物所在目录")
    args = parser.parse_args()
    output = args.output.resolve()
    output.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=output, prefix=".notices-") as tmp:
        temp = Path(tmp)
        body = ["星穹算力台第三方组件声明\n",
                "以下版本对应本次发行的 Linux amd64、Linux arm64 及 Windows amd64 构建。\n",
                "同标签的源码与构建脚本可从发行页下载。Go 模块的完整源码位于 go-modules，",
                "前端生产依赖的发布内容位于 npm。各项版权与许可归原权利人所有。\n"]
        with zipfile.ZipFile(temp / SOURCE_NAME, "w") as archive:
            go_count = collect_go(archive, body, output)
            npm_count = collect_web(archive, body)
            encoded = "".join(body).encode()
            add(archive, NOTICE_NAME, encoded)
            (temp / NOTICE_NAME).write_bytes(encoded)
        for name in (SOURCE_NAME, NOTICE_NAME):
            (temp / name).replace(output / name)
    print(f"已打包 {go_count} 个 Go 模块、{npm_count} 个前端依赖及 Go 工具链许可。")


if __name__ == "__main__":
    main()
