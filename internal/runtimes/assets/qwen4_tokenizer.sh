# 纯文本配方使用作者发布的标准分词数据，不导入模型仓库的 Python 代码。
echo "[分词器预检] 正在检查 Qwen4 兼容词表和对话模板..."
NEXUS_QWEN4_DIR=$(HF_HUB_DISABLE_PROGRESS_BARS=1 HF_HUB_ETAG_TIMEOUT="${HF_HUB_ETAG_TIMEOUT:-15}" python3 - <<'__NEXUS_QWEN4_COMPAT__'
import hashlib
import contextlib
import os
from pathlib import Path
import shutil
import sys
import tempfile

# __NEXUS_HF_RETRY__

REPO = "OpenUncensored/Qwen4-35B-A3B-Uncensored"
REVISION = "0b86787a3396095bc19ab2746ac58040ee53cc01"
FILES = {
    "tokenizer-compat/tokenizer.json": "acfb8b5f1aefe5b6705cb33f4bd82e0525efcd6c26658f26a15397696983262e",
    "tokenizer-compat/tokenizer_config.json": "316eca8075beddb07a7b31357de252d0a208b9e550d44ec723459e46c8dafda9",
    "tokenizer-compat/chat_template.jinja": "33d8fe1cbc49b3320af4afe54b00b9cb14dbf26745e2284fa601bbf46eb958e0",
    "tokenizer-compat/vocab.json": "af00aa80af1c7596b813f6f4123ffc70791aeafcf903f66dc5506cf8d93b7b42",
    "tokenizer-compat/merges.txt": "c816d8f77053cf52c4e3f7eca130460b3f6cc72c1eac31bb0251db38a86a75dd",
}


class InvalidSnapshot(Exception):
    pass


def verified_files(folder, private=False):
    """共享快照只读白名单，允许 HF 的对象软链。交给引擎的专用副本须恰好为五个普通文件。"""
    try:
        if folder.is_symlink() or not folder.is_dir():
            return None
        if private and {p.name for p in folder.iterdir()} != {Path(f).name for f in FILES}:
            return None
        files = {}
        for name, expected in FILES.items():
            path = folder / Path(name).name
            if (private and path.is_symlink()) or not path.is_file():
                return None
            with path.open("rb") as source:
                data = source.read((16 << 20) + 1)
            if len(data) > 16 << 20 or hashlib.sha256(data).hexdigest() != expected:
                return None
            files[path.name] = data
        return files
    except OSError:
        return None


def _acquire_lock(root):
    try:
        import fcntl
    except ImportError:
        return None
    lock_path = root / ".qwen4_tokenizer.lock"
    if lock_path.is_symlink():
        raise InvalidSnapshot
    fd = os.open(str(lock_path), os.O_CREAT | os.O_RDWR | getattr(os, "O_NOFOLLOW", 0), 0o600)
    try:
        fcntl.flock(fd, fcntl.LOCK_EX)
        return fd
    except Exception:
        os.close(fd)
        raise


def _release_lock(fd):
    if fd is None:
        return
    try:
        import fcntl
        fcntl.flock(fd, fcntl.LOCK_UN)
    except Exception:
        pass
    try:
        os.close(fd)
    except OSError:
        pass


def prepare():
    # 启动器已验证目录属主和权限。按修订号串行复用完整副本，自动清理同修订残缺副本，共享缓存绝不改写。
    root = Path(os.environ["NEXUS_RUN_DIR"])
    if root.is_symlink() or not root.is_dir():
        raise InvalidSnapshot
    lock_fd = _acquire_lock(root)
    try:
        prefix = "qwen4-tokenizer-" + REVISION + "-"
        good = None
        for folder in root.glob(prefix + "*"):
            if verified_files(folder, private=True):
                if good is None:
                    good = folder
            elif not folder.is_symlink() and folder.is_dir():
                shutil.rmtree(folder, ignore_errors=True)
        if good is not None:
            return good

        from huggingface_hub import snapshot_download
        opts = dict(repo_id=REPO, revision=REVISION, allow_patterns=list(FILES))
        try:
            cached = Path(snapshot_download(**opts, token=False, local_files_only=True))
            files = verified_files(cached / "tokenizer-compat")
        except Exception:
            files = None
        with tempfile.TemporaryDirectory(dir=root, prefix='.qwen4-stage-') as tmp:
            stage = Path(tmp)
            if files is None:
                # 单独下载，防止强制刷新影响正在使用共享快照的其他模型。
                snapshot = hf_fetch(lambda **auth: snapshot_download(**opts, cache_dir=str(stage / "hub"), **auth))
                files = verified_files(Path(snapshot) / "tokenizer-compat")
                if files is None:
                    raise InvalidSnapshot
            copy = stage / "files"
            copy.mkdir(mode=0o700)
            for name, data in files.items():
                (copy / name).write_bytes(data)
            # 仅发布校验过的字节，其他并发启动不会看到半成品。
            target = root / (prefix + stage.name)
            copy.rename(target)
            return target
    finally:
        _release_lock(lock_fd)


def preflight(folder):
    from transformers import AutoTokenizer
    tok = AutoTokenizer.from_pretrained(str(folder), local_files_only=True, trust_remote_code=False)
    if not tok.is_fast or not tok.chat_template:
        raise ValueError("missing tokenizer or template")
    sample = "中文分词检查 Hello"
    ids = tok.encode(sample, add_special_tokens=False)
    if not ids or tok.decode(ids) != sample:
        raise ValueError("round trip")
    rendered = tok.apply_chat_template(
        [{"role": "user", "content": sample}], add_generation_prompt=True, tokenize=False
    )
    if sample not in rendered or not tok.encode(rendered, add_special_tokens=False):
        raise ValueError("chat template")


def main():
    out = sys.stdout
    saved_fd1 = None
    try:
        out_fd, err_fd = out.fileno(), sys.stderr.fileno()
        if out_fd == 1 and err_fd >= 0:
            out.flush()
            sys.stderr.flush()
            saved_fd1 = os.dup(1)
            os.dup2(err_fd, 1)
    except Exception:
        saved_fd1 = None
    try:
        try:
            with contextlib.redirect_stdout(sys.stderr):
                folder = prepare()
        except InvalidSnapshot:
            sys.exit("[分词器预检失败] 兼容分词器文件校验失败，请检查模型镜像或缓存。")
        except Exception as exc:
            resp = getattr(exc, "response", None)
            code = getattr(resp, "status_code", None)
            eno = getattr(exc, "errno", None)
            detail = f"HTTP {code}" if code else (f"errno={eno}" if eno else type(exc).__name__)
            sys.exit(f"[分词器预检失败] 无法下载兼容分词器（{detail}），请检查模型仓库连接或磁盘空间。")
        try:
            with contextlib.redirect_stdout(sys.stderr):
                preflight(folder)
        except Exception:
            sys.exit("[分词器预检失败] 兼容分词器加载失败，请检查 Transformers 和 tokenizers 版本。")
    finally:
        if saved_fd1 is not None:
            try:
                sys.stdout.flush()
                sys.stderr.flush()
            except Exception:
                pass
            try:
                os.dup2(saved_fd1, 1)
            finally:
                os.close(saved_fd1)
    print(folder, file=out)


if __name__ == "__main__":
    main()
__NEXUS_QWEN4_COMPAT__
) || exit 1
if [[ ! -d "$NEXUS_QWEN4_DIR" || "$NEXUS_QWEN4_DIR" == *$'\n'* ]]; then
  echo "[分词器预检失败] 兼容分词器文件校验失败，缓存目录无效。" >&2
  exit 1
fi
# vLLM 的 auto 会按模型架构切回原生 Qwen4 编码器，需要同时指定 hf 模式和本地模板。
NEXUS_VLLM_TOKENIZER_ARGS=(--tokenizer "$NEXUS_QWEN4_DIR" --tokenizer-mode hf
  --chat-template "$NEXUS_QWEN4_DIR/chat_template.jinja" --language-model-only)
echo "[分词器预检] Qwen4 兼容分词器、中文编解码和对话模板检查通过（文本模式）。"
