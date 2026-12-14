# 纯文本配方使用作者发布的标准分词数据，不导入模型仓库的 Python 代码。
echo "[分词器预检] 正在检查 Qwen4 兼容词表和对话模板..."
NEXUS_QWEN4_DIR=$(HF_HUB_DISABLE_PROGRESS_BARS=1 python3 - <<'__NEXUS_QWEN4_COMPAT__'
import hashlib
import os
from pathlib import Path
import shutil
import sys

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


def valid(snapshot):
    folder = snapshot / "tokenizer-compat"
    if not folder.is_dir() or folder.is_symlink():
        return False
    if {p.name for p in folder.iterdir()} != {Path(f).name for f in FILES}:
        return False
    for name, expected in FILES.items():
        path = snapshot / name
        if not path.is_file() or path.stat().st_size > 16 << 20:
            return False
        if hashlib.sha256(path.read_bytes()).hexdigest() != expected:
            return False
    return True


def prune_stray_entries(snapshot):
    """重拉校验前清理 tokenizer-compat 内多余杂文件，避免 force_download 不删旧杂项导致永久校验死锁。"""
    folder = snapshot / "tokenizer-compat"
    if not folder.is_dir() or folder.is_symlink():
        return
    allowed = {Path(f).name for f in FILES}
    for entry in list(folder.iterdir()):
        if entry.name in allowed:
            continue
        try:
            if entry.is_dir() and not entry.is_symlink():
                shutil.rmtree(entry)
            else:
                entry.unlink()
        except OSError:
            pass


def prepare():
    from huggingface_hub import snapshot_download
    opts = dict(repo_id=REPO, revision=REVISION, allow_patterns=list(FILES), token=False)
    # 模型权重与分词器共用 HF 缓存，存在快照目录不表示分词文件已经下载齐全。
    try:
        cached = Path(snapshot_download(**opts, local_files_only=True))
    except Exception:
        cached = None
    if cached is not None and valid(cached):
        return cached / "tokenizer-compat"
    if cached is not None:
        prune_stray_entries(cached)
    try:
        snapshot = Path(snapshot_download(**opts, force_download=cached is not None))
    except Exception:
        # 匿名下载遇云卡共享出口限流（如 429）且已配置 HF_TOKEN 时才回退使用令牌重试。
        tok = (os.environ.get("HF_TOKEN") or os.environ.get("HUGGING_FACE_HUB_TOKEN") or "").strip()
        if not tok:
            raise
        snapshot = Path(snapshot_download(**{**opts, "token": tok}, force_download=cached is not None))
    prune_stray_entries(snapshot)
    if not valid(snapshot):
        raise InvalidSnapshot
    return snapshot / "tokenizer-compat"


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
    try:
        folder = prepare()
    except InvalidSnapshot:
        sys.exit("[分词器预检失败] 兼容分词器文件校验失败，请检查模型镜像或缓存。")
    except Exception:
        sys.exit("[分词器预检失败] 无法下载兼容分词器，请检查模型仓库连接。")
    try:
        preflight(folder)
    except Exception:
        sys.exit("[分词器预检失败] 兼容分词器加载失败，请检查 Transformers 和 tokenizers 版本。")
    print(folder)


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
