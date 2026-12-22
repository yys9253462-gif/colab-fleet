# faster-whisper（CTranslate2）极速低显存语音转写分支（适用于 L4 / T4 高并发与 ASR+TTS 共卡）。
# 与 transcription_server.py 拼接加载，输出与 OpenAI /v1/audio/transcriptions 全格式 100% 兼容。
import os
import sys


def resolve_faster_whisper_compute_type(cuda, env=None):
    """解析 CTranslate2 推理精度：CUDA 显卡默认 float16（L4/A100/G4 极速），CPU 回退 int8。"""
    src = os.environ if env is None else env
    raw = (src.get("NEXUS_FW_COMPUTE_TYPE") or "").strip().lower()
    if raw in ("float16", "int8_float16", "int8", "bfloat16", "float32"):
        return raw
    return "float16" if cuda else "int8"


def load_faster_whisper_engine(mid, cuda, env=None):
    """加载 faster-whisper（CTranslate2）模型，支持 mobiuslabsgmbh / deepdml 官方 CT2 仓库。"""
    try:
        from faster_whisper import WhisperModel
    except ModuleNotFoundError as exc:
        missing = exc.name or "faster_whisper"
        msg = (
            f"[语音转写][启动失败] faster-whisper 缺少运行依赖 {missing}，"
            "请安装：python3 -m pip install faster-whisper ctranslate2 huggingface_hub"
        )
        print(msg, file=sys.stderr, flush=True)
        raise RuntimeError(msg) from exc

    device = "cuda" if cuda else "cpu"
    compute_type = resolve_faster_whisper_compute_type(cuda, env)
    print(f"[语音转写] 正在加载 faster-whisper 模型 {mid}（设备={device}，精度={compute_type}）...", flush=True)
    engine = WhisperModel(mid, device=device, compute_type=compute_type)
    return engine, None


def run_faster_whisper_infer(engine, data, sample_rate, language=None):
    """使用 faster-whisper 执行 VAD 过滤与贪心快速解码，返回 (完整文本, 时间戳分段列表)。"""
    kw = {"beam_size": 1, "vad_filter": True}
    if language:
        kw["language"] = language
    try:
        segments_iter, _info = engine.transcribe(data, **kw)
    except TypeError:
        kw.pop("vad_filter", None)
        segments_iter, _info = engine.transcribe(data, **kw)
    parts = []
    chunks = []
    for seg in segments_iter:
        seg_text = (getattr(seg, "text", "") or "").strip()
        if not seg_text:
            continue
        parts.append(seg_text)
        start = float(getattr(seg, "start", 0.0) or 0.0)
        end = float(getattr(seg, "end", start) or start)
        chunks.append({"timestamp": (start, end), "text": seg_text})
    return " ".join(parts).strip(), chunks
