# Qwen3-ASR 原生 transformers（>=5.13.0，auto_map=False）转写辅助模块。
# 与 transcription_server.py 拼接加载，绝不硬编码开启远端代码执行标志。
import os
import sys


def resolve_asr_mode(whisper_or_mode=None, env=None):
    """兼容旧布尔值（True=whisper/False=sensevoice）与三路字符串模式（whisper|sensevoice|qwen3_asr）。"""
    if isinstance(whisper_or_mode, bool):
        return "whisper" if whisper_or_mode else "sensevoice"
    if isinstance(whisper_or_mode, str) and whisper_or_mode.strip():
        val = whisper_or_mode.strip().lower()
        if val in ("whisper", "sensevoice", "qwen3_asr"):
            return val
    src = os.environ if env is None else env
    raw = (src.get("NEXUS_ASR") or "whisper").strip().lower()
    if raw in ("qwen3_asr", "qwen3-asr", "qwen_asr"):
        return "qwen3_asr"
    if raw == "sensevoice":
        return "sensevoice"
    return "whisper"


def load_qwen3_asr_engine(mid, cuda):
    """使用原生 transformers AutoProcessor + AutoModelForMultimodalLM 加载 Qwen3-ASR-hf（无需 trust_remote_code）。"""
    try:
        import torch
        from transformers import AutoModelForMultimodalLM, AutoProcessor
    except (ModuleNotFoundError, ImportError) as exc:
        msg = (
            f"[语音转写][启动失败] Qwen3-ASR 需要 transformers>=5.13.0（缺少：{exc}），"
            "请执行：python3 -m pip install 'transformers>=5.13.0' accelerate"
        )
        print(msg, file=sys.stderr, flush=True)
        raise RuntimeError(msg) from exc

    device = "cuda:0" if cuda else "cpu"
    dtype = (torch.bfloat16 if torch.cuda.get_device_capability(0)[0] >= 8 else torch.float16) if cuda else torch.float32
    print(f"[语音转写] 正在加载 Qwen3-ASR 模型 {mid}（设备={device}，精度={dtype}）...", flush=True)
    processor = AutoProcessor.from_pretrained(mid)
    try:
        model = AutoModelForMultimodalLM.from_pretrained(mid, device_map=device, dtype=dtype)
    except TypeError:
        model = AutoModelForMultimodalLM.from_pretrained(mid, device_map=device, torch_dtype=dtype)
    model.eval()
    return (processor, model), "qwen3_asr"


def run_qwen3_asr_infer(engine, data, sr):
    """调用官方 apply_transcription_request -> generate -> decode(transcription_only)。"""
    import tempfile
    import soundfile as sf

    processor, model = engine
    tmp_wav = None
    try:
        tdir = resolve_private_temp_dir()
        with tempfile.NamedTemporaryFile(dir=str(tdir), prefix="qwen_asr_", suffix=".wav", delete=False) as tf:
            tmp_wav = tf.name
            if os.name == "posix":
                os.chmod(tmp_wav, 0o600)
        sf.write(tmp_wav, data, int(sr), format="WAV", subtype="PCM_16")
        inputs = processor.apply_transcription_request(audio=tmp_wav)
        if hasattr(inputs, "to"):
            inputs = inputs.to(model.device, model.dtype)
        output_ids = model.generate(**inputs, max_new_tokens=512)
        prompt_len = inputs["input_ids"].shape[1]
        generated_ids = output_ids[:, prompt_len:]
        decoded = processor.decode(generated_ids, return_format="transcription_only")
        if isinstance(decoded, (list, tuple)):
            text = str(decoded[0] if decoded else "").strip()
        else:
            text = str(decoded or "").strip()
        return text, None
    finally:
        if tmp_wav:
            try:
                os.unlink(tmp_wav)
            except OSError:
                pass
