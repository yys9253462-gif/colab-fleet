"""从指定提交导出公开发行源码。目标必须为新目录，私有运维记录始终留在原仓库。"""

import argparse
import os
from pathlib import Path, PurePosixPath
import re
import subprocess
import tempfile
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, build_opener
from zipfile import ZipFile


ROOT = Path(__file__).resolve().parents[1]
# 公开源码根目录白名单；当前公开仓库未提供根目录 .env.example（仅在 .gitignore 保留排除规则），
# 故暂不纳入，以免破坏无该文件提交与 scripts/verify-release.py 的一致性核对。
# 若日后正式引入公开环境模板，须确认不含敏感默认值后再显式加入此处。
ROOT_FILES = {
    ".dockerignore", ".gitattributes", ".gitignore", "LICENSE", "Makefile", "README.md",
    "go.mod", "go.sum", "i", "install.sh", "THIRD-PARTY-NOTICES.md",
}
PUBLIC_DOCS = {"docs/ADD_MODEL_GUIDE.md", "docs/ARCHITECTURE_V2.md", "docs/MIGRATION_FROM_V1.md"}
SOURCE_DIRS = {"cmd", "internal", "web", "deploy", "scripts"}
SOURCE_EXTENSIONS = {
    ".go", ".vue", ".ts", ".js", ".css", ".html", ".json", ".yaml", ".yml",
    ".py", ".sh", ".ps1", ".sql", ".md", ".txt", ".template", ".example", ".caddyfile",
}
SPECIAL_FILES = {
    "deploy/Dockerfile", "web/public/.keep", "web/dist/.keep",
    "deploy/windows/start.cmd",
    "internal/domain/gateway/samples/simulation.mp4",
    "internal/domain/gateway/samples/simulation.png",
    "internal/domain/gateway/samples/simulation.wav",
}


def is_public(name):
    path = PurePosixPath(name)
    if path.is_absolute() or ".." in path.parts or "\\" in name or ":" in name:
        raise ValueError("提交中存在不安全的路径")
    if name in ROOT_FILES or name in PUBLIC_DOCS or name in SPECIAL_FILES:
        return True
    if path.parts[0] not in SOURCE_DIRS:
        return False
    if any(part.startswith(".") or part in {"node_modules", "dist", "__pycache__"} for part in path.parts):
        raise ValueError(f"请先审查源码目录中的隐藏文件或生成文件：{name}")
    if path.suffix.lower() not in SOURCE_EXTENSIONS:
        raise ValueError(f"请先审查新增文件类型：{name}")
    return True


def resolve_commit(ref):
    return subprocess.check_output(
        ["git", "rev-parse", "--verify", "--end-of-options", ref + "^{commit}"], cwd=ROOT, text=True,
    ).strip()


def public_entries(commit, *, require_all=False):
    listing = subprocess.check_output(["git", "ls-tree", "-rz", commit], cwd=ROOT)
    entries = []
    for record in listing.split(b"\0"):
        if not record:
            continue
        meta, name = record.split(b"\t", 1)
        name = name.decode("utf-8")
        if is_public(name):
            mode, kind, sha = meta.split()
            if kind != b"blob" or mode not in {b"100644", b"100755"}:
                raise ValueError(f"请先审查链接或特殊文件：{name}")
            entries.append((name, mode, sha))
        elif require_all:
            raise ValueError(f"公开发行提交含未列入公开范围的路径：{name}")
    return entries


def export(ref, destination):
    commit = resolve_commit(ref)
    entries = public_entries(commit)

    destination.mkdir(parents=True, exist_ok=False)
    with subprocess.Popen(["git", "cat-file", "--batch"], cwd=ROOT,
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE) as blobs:
        for name, mode, sha in entries:
            blobs.stdin.write(sha + b"\n")
            blobs.stdin.flush()
            found, kind, size = blobs.stdout.readline().split()
            if found != sha or kind != b"blob":
                raise ValueError(f"无法导出文件：{name}")
            content = blobs.stdout.read(int(size))
            if len(content) != int(size) or blobs.stdout.read(1) != b"\n":
                raise ValueError(f"文件不完整：{name}")
            target = destination / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(content)
            os.chmod(target, 0o755 if mode == b"100755" else 0o644)
        blobs.stdin.close()
        if blobs.wait():
            raise RuntimeError("读取提交失败")
    print(f"已从 {commit[:12]} 导出 {len(entries)} 个文件到 {destination}")


MAX_SOURCE_BYTES = 128 * 1024 * 1024


class SourceRedirect(HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        dest = urlsplit(newurl)
        if dest.scheme != "https" or dest.netloc not in {"github.com", "codeload.github.com"}:
            raise ValueError("发行源码地址跳转到非官方来源")
        return super().redirect_request(req, fp, code, msg, headers, newurl)


def copy_source(response, output):
    total = 0
    while block := response.read(1024 * 1024):
        total += len(block)
        if total > MAX_SOURCE_BYTES:
            raise ValueError("发行源码包超过大小上限")
        output.write(block)


def verify_no_git_tree(root, source, prefix, tag, *, excluded_dirs=(), excluded_files=()):
    """正向核对官方归档每个文件字节一致，并反向遍历本地目录拦截任何多余或未审计文件。"""
    root_resolved = Path(root).resolve()
    skip_dirs = {"web/node_modules", "web/dist"}
    skip_files = set()
    for item in excluded_dirs:
        p = Path(item).resolve()
        if p == root_resolved or not p.is_relative_to(root_resolved):
            continue
        rel = p.relative_to(root_resolved).as_posix()
        top = PurePosixPath(rel).parts[0]
        # 绝不允许把输出目录放进源码目录树来绕过审计。
        if top not in SOURCE_DIRS and top != "docs":
            skip_dirs.add(rel)
    for item in excluded_files:
        p = Path(item).resolve()
        if p != root_resolved and p.is_relative_to(root_resolved):
            skip_files.add(p.relative_to(root_resolved).as_posix())

    expected_files = set()
    for entry in source.infolist():
        if entry.is_dir():
            continue
        rel = entry.filename.removeprefix(prefix)
        if rel == entry.filename or not is_public(rel):
            raise ValueError("官方标签归档内包含意外路径")
        expected_files.add(rel)
        local = root_resolved / rel
        if local.is_symlink() or not local.is_file() or local.resolve() != local or local.read_bytes() != source.read(entry):
            raise ValueError(f"当前源码与官方 {tag} 不一致：{rel}")

    for dirpath, dirnames, filenames in os.walk(root_resolved, topdown=True, followlinks=False):
        rel_dir = Path(dirpath).relative_to(root_resolved)
        rel_prefix = "" if rel_dir == Path(".") else rel_dir.as_posix()
        kept_dirs = []
        for dirname in sorted(dirnames):
            rel = dirname if not rel_prefix else f"{rel_prefix}/{dirname}"
            full = Path(dirpath) / dirname
            if rel in skip_dirs:
                if full.is_symlink():
                    raise ValueError(f"本地源码目录包含符号链接：{rel}")
                continue
            if full.is_symlink():
                raise ValueError(f"本地源码目录包含符号链接：{rel}")
            kept_dirs.append(dirname)
        dirnames[:] = kept_dirs
        for filename in sorted(filenames):
            rel = filename if not rel_prefix else f"{rel_prefix}/{filename}"
            if rel in skip_files:
                continue
            full = Path(dirpath) / filename
            if full.is_symlink() or not full.is_file():
                raise ValueError(f"本地源码目录包含链接或特殊文件：{rel}")
            if rel not in expected_files:
                raise ValueError(f"本地目录存在官方 {tag} 归档之外的多余文件：{rel}")


def archive_release(ref, version, destination):
    if not re.fullmatch(r"v?[0-9][A-Za-z0-9._+-]{0,79}", version):
        raise ValueError("请指定有效的公开发行版本号")
    tag = version if version.startswith("v") else "v" + version
    prefix = f"colab-fleet-{tag[1:]}/"
    destination.parent.mkdir(parents=True, exist_ok=True)
    with tempfile.TemporaryDirectory(dir=destination.parent) as tmp:
        archive = Path(tmp) / "source.zip"
        if (ROOT / ".git").exists():
            # 匹配官方远端，只查询配置项名称，避免输出地址中的认证信息。
            origin = r"^(https://github[.]com/|git@github[.]com:|ssh://git@github[.]com/)yys9253462-gif/colab-fleet([.]git)?/?$"
            if subprocess.run(["git", "config", "--local", "--name-only", "--get-regexp", r"^remote\..*\.url$", origin],
                              cwd=ROOT, stdout=subprocess.DEVNULL).returncode:
                raise ValueError("请从有官方 colab-fleet 远端的公开工作树构建项目源码包")
            commit = resolve_commit(ref)
            if resolve_commit("HEAD") != commit:
                raise ValueError("公开工作树构建期间提交发生变动")
            status_out = subprocess.check_output(
                ["git", "status", "--porcelain", "--untracked-files=normal"],
                cwd=ROOT,
            )
            if status_out.strip():
                raise ValueError("公开工作树存在未提交改动、行尾变化或未跟踪文件，请在干净工作树构建")
            tag_ref = f"refs/tags/{tag}"
            if subprocess.run(["git", "show-ref", "--verify", "--quiet", tag_ref], cwd=ROOT).returncode == 0:
                if resolve_commit(tag_ref) != commit:
                    raise ValueError(f"已有发行标签 {tag} 与本次构建提交不一致")
            public_entries(commit, require_all=True)
            subprocess.run(["git", "archive", "--format=zip", "--prefix=" + prefix, "-o", str(archive), commit],
                           cwd=ROOT, check=True)
        else:
            # 从标签源码 ZIP 构建时没有 Git 对象。使用同版本官方归档，双向核对本地目录与归档完全一致。
            url = f"https://github.com/yys9253462-gif/colab-fleet/archive/refs/tags/{tag}.zip"
            with build_opener(SourceRedirect()).open(url, timeout=60) as response, archive.open("wb") as output:
                copy_source(response, output)
            with ZipFile(archive) as source:
                if sum(info.file_size for info in source.infolist()) > 4 * MAX_SOURCE_BYTES:
                    raise ValueError("发行源码解压体积超过上限")
                commit = source.comment.decode("ascii")
                if not re.fullmatch(r"[0-9a-f]{40}", commit):
                    raise ValueError("官方标签源码缺少提交标识")
                excluded_dirs = [destination.parent, Path(tmp)]
                verify_no_git_tree(ROOT, source, prefix, tag,
                                   excluded_dirs=excluded_dirs, excluded_files=[destination])
        archive.replace(destination)
    print(f"项目源码 ZIP 已生成：{tag}，公开提交 {commit[:12]}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("destination", type=Path, help="尚不存在的导出目录，或项目源码 ZIP 的输出路径")
    parser.add_argument("--ref", default="HEAD", help="需要导出的已提交版本")
    parser.add_argument("--release-zip", metavar="VERSION", help="生成指定公开版本的项目源码 ZIP")
    args = parser.parse_args()
    if args.release_zip:
        archive_release(args.ref, args.release_zip, args.destination.resolve())
    else:
        export(args.ref, args.destination.resolve())
