"""从指定提交导出公开发行源码。目标必须为新目录，私有运维记录始终留在原仓库。"""

import argparse
import os
from pathlib import Path, PurePosixPath
import subprocess


ROOT = Path(__file__).resolve().parents[1]
ROOT_FILES = {
    ".dockerignore", ".gitattributes", ".gitignore", "LICENSE", "Makefile", "README.md",
    "go.mod", "go.sum", "install.sh",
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


def export(ref, destination):
    commit = subprocess.check_output(
        ["git", "rev-parse", "--verify", "--end-of-options", ref + "^{commit}"], cwd=ROOT, text=True,
    ).strip()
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


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("directory", type=Path, help="尚不存在的目标目录")
    parser.add_argument("--ref", default="HEAD", help="需要导出的已提交版本")
    args = parser.parse_args()
    export(args.ref, args.directory.resolve())
