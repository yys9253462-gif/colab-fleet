"""从指定提交导出公开发行源码。目标必须为新目录，私有运维记录始终留在原仓库。"""

import argparse
import os
from pathlib import Path, PurePosixPath
import re
import stat
import subprocess
import tempfile
from urllib.parse import urlsplit
from urllib.request import HTTPRedirectHandler, build_opener
from zipfile import ZipFile


ROOT = Path(__file__).resolve().parents[1]
GIT_TIMEOUT = 60
# 公开源码根目录白名单；私有开发仓当前包含 4 个不在公开白名单的跟踪文件
# （.env.example、AGENTS.md、docs/CODEX_PROGRESS.md、docs/DEVELOPER_HANDOFF.md），
# 须先通过本脚本 export() 导出至公开仓提交，再在公开仓上执行 archive_release()，
# 绝不放宽白名单将私有交接记录带入公开源码归档。
ROOT_FILES = {
    ".dockerignore", ".gitattributes", ".gitignore", "LICENSE", "Makefile", "README.md",
    "go.mod", "go.sum", "i", "install.sh", "THIRD-PARTY-NOTICES.md",
}
PUBLIC_DOCS = {"docs/ADD_MODEL_GUIDE.md", "docs/ARCHITECTURE_V2.md", "docs/MIGRATION_FROM_V1.md"}
PUBLIC_DOC_IMAGE_DIR = "docs/screenshots"
PUBLIC_DOC_IMAGE_EXTENSIONS = {".png", ".webp"}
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
SENSITIVE_FILENAME_PATTERNS = (
    re.compile(r"\.env(?:\.|$)", re.I),
    re.compile(r"(?:^|\.)bak(?:\.|$)", re.I),
    re.compile(r"(?:^|[._-])(?:id_rsa|id_ed25519|id_ecdsa|id_dsa)(?:[._-]|$)", re.I),
    re.compile(r"(?:^|[._-])service[-_]?account", re.I),
    re.compile(r"\.(?:pem|key|p12|pfx|jks|keystore)$", re.I),
)
SENSITIVE_DOC_CONFIG_EXTS = {".md", ".txt", ".json", ".yaml", ".yml"}
SENSITIVE_DOC_CONFIG_WORDS = re.compile(
    r"(?:^|[._-])(?:env|secret|secrets|credential|credentials|private|passwd|password|apikey|api[-_]?key)(?:[._-]|$)",
    re.I,
)
_PRIVKEY_BEGIN = b"-----BEGIN " + b"(?:RSA |EC |DSA |OPENSSH |PGP |ENCRYPTED )?" + b"PRIVATE KEY-----"
_PRIVKEY_RE = re.compile(_PRIVKEY_BEGIN)
_CONTENT_SECRET_PATTERNS = (
    ("Google接口密钥", re.compile(rb"AIza(?P<body>[0-9A-Za-z_-]{30,})")),
    ("Google OAuth客户端密钥", re.compile(rb"\bGOCSPX-(?P<body>[A-Za-z0-9_-]{20,})\b")),
    ("Google访问令牌", re.compile(rb"\bya29\.(?P<body>[A-Za-z0-9_-][A-Za-z0-9._-]{19,})")),
    ("Google刷新令牌", re.compile(rb"(?<![A-Za-z0-9_/-])1//(?P<body>[A-Za-z0-9_-]{20,})")),
    ("星穹会话令牌", re.compile(rb"\bnxs_(?P<body>[A-Za-z0-9_-]{20,})\b")),
    ("星穹流票据", re.compile(rb"\bnxt_(?P<body>[A-Za-z0-9_-]{20,})\b")),
    ("GitHub令牌", re.compile(rb"\bgh[pousr]_(?P<body>[A-Za-z0-9]{20,})\b")),
    ("GitHub细粒度令牌", re.compile(rb"\bgithub_pat_(?P<body>[A-Za-z0-9_]{22,})\b")),
    ("AWS访问密钥", re.compile(rb"\bAKIA(?P<body>[0-9A-Z]{16})\b")),
    ("AWS临时访问密钥", re.compile(rb"\bASIA(?P<body>[0-9A-Z]{16})\b")),
    ("HuggingFace令牌", re.compile(rb"\bhf_(?P<body>[A-Za-z0-9]{20,})\b")),
    ("星穹网关密钥", re.compile(rb"\bsk-nexus-(?P<body>[A-Za-z0-9_-]{20,})\b")),
    ("分类接口密钥", re.compile(rb"\bsk-(?:proj|live|test)-(?P<body>[A-Za-z0-9_-]{20,})\b")),
    ("接口密钥", re.compile(rb"\bsk-(?!(?:proj|live|test|nexus)-)(?P<body>[A-Za-z0-9_-]{24,})\b")),
    (
        "带口令连接串",
        re.compile(
            rb"\b(?:postgres(?:ql)?|rediss?)://[^/\s:@'\"`]*:(?P<body>[^/\s@'\"`${}<>]{4,})@[^\s'\"`]+"
        ),
    ),
)
_PLACEHOLDER_HINTS = re.compile(
    rb"(?:fake|dummy|example|sample|placeholder|invalid|test[-_]?only|test\d|0000|xxxx|abcdefgh)",
    re.I,
)
# 仅在单元测试路径下额外放行明确小写顺序十六进制测试夹具（如 abcdef1234），绝不向生产源码放宽。
_TEST_ONLY_PLACEHOLDER_HINTS = re.compile(rb"(?:_abcdef[0-9]{4}\b|abcdef0123)")
_WINDOWS_RESERVED_NAMES = frozenset(
    {"con", "prn", "aux", "nul", *(f"com{i}" for i in range(1, 10)), *(f"lpt{i}" for i in range(1, 10))}
)


def git_env():
    env = {k: v for k, v in os.environ.items() if not k.startswith("GIT_")}
    env.update(GIT_NO_LAZY_FETCH="1", GIT_NO_REPLACE_OBJECTS="1", GIT_ALLOW_PROTOCOL="")
    return env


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


def _is_test_path(name: str) -> bool:
    low = name.lower()
    base = PurePosixPath(low).name
    return (
        "/tests/" in f"/{low}"
        or base.endswith(("_test.go", ".test.js", ".test.ts"))
        or base.startswith("test-")
    )


def scan_sensitive_content(name: str, data: bytes) -> None:
    """扫描公开源码文本内容，拦截真实私钥块与真实凭据，放行明确假值占位符。"""
    if b"\x00" in data[:4096]:
        return
    is_test = _is_test_path(name)
    for m in _PRIVKEY_RE.finditer(data):
        window = data[m.end():m.end() + 256]
        if is_test and (
            _PLACEHOLDER_HINTS.search(window)
            or b"ENCRYPTED" in window[:64]
            or not re.search(rb"[A-Za-z0-9+/=]{64,}", window)
        ):
            continue
        raise ValueError(f"公开源码内容命中敏感私钥块：{name}")
    for label, pattern in _CONTENT_SECRET_PATTERNS:
        for m in pattern.finditer(data):
            token = m.group(0)
            body = m.group("body")
            if _PLACEHOLDER_HINTS.search(token):
                continue
            if is_test and _TEST_ONLY_PLACEHOLDER_HINTS.search(body):
                continue
            # 仅当「前缀之后的完整随机主体」长度 >= 8 且去重字符数 <= 3 时按全同/极低熵占位符放行，
            # 彻底封堵对任意位置的 _/- 做 split 切片导致的真实密钥绕过漏洞。
            if len(body) >= 8 and len(set(body.lower())) <= 3:
                continue
            raise ValueError(f"公开源码内容命中敏感凭据（{label}）：{name}")


def is_public(name):
    path = PurePosixPath(name)
    if path.is_absolute() or ".." in path.parts or "\\" in name or ":" in name:
        raise ValueError("提交中存在不安全的路径")
    if name in ROOT_FILES or name in PUBLIC_DOCS or name in SPECIAL_FILES:
        return True
    if len(path.parts) == 3 and path.parts[0] == "docs" and path.parts[1] == "screenshots":
        if any(part.startswith(".") for part in path.parts):
            raise ValueError(f"请先审查文档截图目录中的隐藏文件：{name}")
        base = path.name
        for pat in SENSITIVE_FILENAME_PATTERNS:
            if pat.search(base):
                raise ValueError(f"命中敏感文件名黑名单，禁止进入公开源码：{name}")
        if path.suffix.lower() in PUBLIC_DOC_IMAGE_EXTENSIONS:
            return True
        raise ValueError(f"请先审查文档截图目录中的新增文件类型：{name}")
    if path.parts[0] not in SOURCE_DIRS:
        return False
    if any(part.startswith(".") or part in {"node_modules", "dist", "__pycache__"} for part in path.parts):
        raise ValueError(f"请先审查源码目录中的隐藏文件或生成文件：{name}")
    base = path.name
    for pat in SENSITIVE_FILENAME_PATTERNS:
        if pat.search(base):
            raise ValueError(f"命中敏感文件名黑名单，禁止进入公开源码：{name}")
    ext = path.suffix.lower()
    if ext in SENSITIVE_DOC_CONFIG_EXTS and SENSITIVE_DOC_CONFIG_WORDS.search(path.stem):
        raise ValueError(f"命中敏感配置/文档文件名黑名单，禁止进入公开源码：{name}")
    if ext not in SOURCE_EXTENSIONS:
        raise ValueError(f"请先审查新增文件类型：{name}")
    return True


def resolve_commit(ref):
    return subprocess.check_output(
        ["git", "rev-parse", "--verify", "--end-of-options", ref + "^{commit}"],
        cwd=ROOT, env=git_env(), text=True, timeout=GIT_TIMEOUT,
    ).strip()


def public_entries(commit, *, require_all=False):
    listing = subprocess.check_output(
        ["git", "ls-tree", "-rz", commit], cwd=ROOT, env=git_env(), timeout=GIT_TIMEOUT,
    )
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
    with subprocess.Popen(["git", "cat-file", "--batch"], cwd=ROOT, env=git_env(),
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
            scan_sensitive_content(name, content)
            target = destination / name
            target.parent.mkdir(parents=True, exist_ok=True)
            target.write_bytes(content)
            os.chmod(target, 0o755 if mode == b"100755" else 0o644)
        blobs.stdin.close()
        if blobs.wait(timeout=GIT_TIMEOUT):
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
    seen_entries = set()
    for entry in source.infolist():
        raw_name = entry.filename.removesuffix("/")
        mode = stat.S_IFMT(entry.external_attr >> 16)
        if entry.flag_bits & 1:
            raise ValueError(f"官方标签归档包含加密条目：{entry.filename}")
        if (
            entry.orig_filename != entry.filename
            or not raw_name
            or ":" in raw_name
            or "\\" in raw_name
            or raw_name.startswith("/")
            or any(
                part in {"", ".", ".."}
                or part.endswith((".", " "))
                or any(ord(ch) < 0x20 or ord(ch) == 0x7F for ch in part)
                or part.split(".", 1)[0].rstrip(" ").lower() in _WINDOWS_RESERVED_NAMES
                for part in raw_name.split("/")
            )
        ):
            raise ValueError(f"官方标签归档包含不安全路径：{entry.filename}")
        expected_mode = stat.S_IFDIR if entry.is_dir() else stat.S_IFREG
        if mode not in (0, expected_mode):
            raise ValueError(f"官方标签归档包含链接或不支持的条目类型：{entry.filename}")
        folded = raw_name.casefold()
        if folded in seen_entries:
            raise ValueError(f"官方标签归档包含重复或大小写碰撞路径：{entry.filename}")
        seen_entries.add(folded)
        if entry.is_dir():
            continue
        rel = entry.filename.removeprefix(prefix)
        if rel == entry.filename or not is_public(rel):
            raise ValueError("官方标签归档内包含意外路径")
        expected_files.add(rel)
        local = root_resolved / rel
        archive_bytes = source.read(entry)
        scan_sensitive_content(rel, archive_bytes)
        if (
            _is_reparse_or_link(local)
            or not local.is_file()
            or not local.resolve().is_relative_to(root_resolved)
            or local.read_bytes() != archive_bytes
        ):
            raise ValueError(f"当前源码与官方 {tag} 不一致：{rel}")

    for dirpath, dirnames, filenames in os.walk(root_resolved, topdown=True, followlinks=False):
        rel_dir = Path(dirpath).relative_to(root_resolved)
        rel_prefix = "" if rel_dir == Path(".") else rel_dir.as_posix()
        kept_dirs = []
        for dirname in sorted(dirnames):
            rel = dirname if not rel_prefix else f"{rel_prefix}/{dirname}"
            full = Path(dirpath) / dirname
            if rel in skip_dirs:
                if _is_reparse_or_link(full):
                    raise ValueError(f"本地源码目录包含符号链接或联接点：{rel}")
                continue
            if _is_reparse_or_link(full):
                raise ValueError(f"本地源码目录包含符号链接或联接点：{rel}")
            kept_dirs.append(dirname)
        dirnames[:] = kept_dirs
        for filename in sorted(filenames):
            rel = filename if not rel_prefix else f"{rel_prefix}/{filename}"
            if rel in skip_files:
                continue
            full = Path(dirpath) / filename
            if _is_reparse_or_link(full) or not full.is_file():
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
                              cwd=ROOT, env=git_env(), stdout=subprocess.DEVNULL, timeout=GIT_TIMEOUT).returncode:
                raise ValueError("请从有官方 colab-fleet 远端的公开工作树构建项目源码包")
            commit = resolve_commit(ref)
            if resolve_commit("HEAD") != commit:
                raise ValueError("公开工作树构建期间提交发生变动")
            status_out = subprocess.check_output(
                ["git", "status", "--porcelain", "--untracked-files=normal"],
                cwd=ROOT, env=git_env(), timeout=GIT_TIMEOUT,
            )
            if status_out.strip():
                raise ValueError("公开工作树存在未提交改动、行尾变化或未跟踪文件，请在干净工作树构建")
            tag_ref = f"refs/tags/{tag}"
            if subprocess.run(["git", "show-ref", "--verify", "--quiet", tag_ref],
                              cwd=ROOT, env=git_env(), timeout=GIT_TIMEOUT).returncode == 0:
                if resolve_commit(tag_ref) != commit:
                    raise ValueError(f"已有发行标签 {tag} 与本次构建提交不一致")
            public_entries(commit, require_all=True)
            subprocess.run(["git", "archive", "--format=zip", "--prefix=" + prefix, "-o", str(archive), commit],
                           cwd=ROOT, env=git_env(), check=True, timeout=GIT_TIMEOUT)
            # 归档后再执行内容级敏感凭据复核，避免真实密钥随公开源码包外泄。
            with ZipFile(archive) as built:
                for entry in built.infolist():
                    if entry.is_dir():
                        continue
                    rel = entry.filename.removeprefix(prefix)
                    scan_sensitive_content(rel, built.read(entry))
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
