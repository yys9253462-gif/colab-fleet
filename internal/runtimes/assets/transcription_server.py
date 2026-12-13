"""内置语音转写服务端。分块限额读取上传录音，解码后用真实采样数计算音频时长，并仅绑定本机回环。"""
import os
import subprocess
import sys

# 默认单次上传音频体积上限（单位：MiB），与统一网关 32 MiB 限制对齐。
DEFAULT_MAX_UPLOAD_MB = 32
UPLOAD_CHUNK_BYTES = 1024 * 1024


def resolve_max_upload_bytes(env=None):
    """解析上传体积上限（字节）：读取环境变量 MAX_UPLOAD_MB，无效或非正数时回退 32 MiB。"""
    src = os.environ if env is None else env
    raw = (src.get("MAX_UPLOAD_MB") or "").strip()
    try:
        mb = int(raw) if raw else DEFAULT_MAX_UPLOAD_MB
    except ValueError:
        mb = DEFAULT_MAX_UPLOAD_MB
    if mb <= 0:
        mb = DEFAULT_MAX_UPLOAD_MB
    return mb * 1024 * 1024


def read_upload_limited(stream, max_bytes=None, chunk_size=UPLOAD_CHUNK_BYTES, exc_cls=None):
    """在全局推理锁外分块读取上传流并强制校验体积上限，超限立即返回 HTTP 413 防内存耗尽。"""
    if max_bytes is None:
        max_bytes = resolve_max_upload_bytes()
    if exc_cls is None:
        from fastapi import HTTPException as exc_cls
    buf = bytearray()
    step = max(1, int(chunk_size or UPLOAD_CHUNK_BYTES))
    while True:
        remaining = max_bytes - len(buf)
        chunk = stream.read(min(step, remaining + 1))
        if not chunk:
            break
        buf.extend(chunk)
        if len(buf) > max_bytes:
            if max_bytes >= 1024 * 1024 and max_bytes % (1024 * 1024) == 0:
                limit_desc = f"{max_bytes // (1024 * 1024)} MiB"
            else:
                limit_desc = f"{max_bytes} 字节"
            raise exc_cls(413, f"上传音频体积超过上限（最大 {limit_desc}），请压缩或分段后重试")
    return bytes(buf)


def resolve_sensevoice_hub(env=None):
    """解析 SenseVoice 模型下载源：默认使用 hf（兼容 HF_ENDPOINT 镜像），可经环境变量切换为 ms。"""
    src = os.environ if env is None else env
    raw = (src.get("NEXUS_FUNASR_HUB") or src.get("FUNASR_HUB") or "").strip().lower()
    if raw in ("ms", "modelscope"):
        return "ms"
    if raw in ("hf", "huggingface"):
        return "hf"
    return "hf"


def load_asr_engine(mid, whisper, cuda, env=None):
    """按引擎类型加载语音转写模型；SenseVoice 显式传入 hub，缺包时输出清晰中文启动日志。"""
    device = "cuda:0" if cuda else "cpu"
    if whisper:
        try:
            import torch
            from transformers import pipeline
        except ModuleNotFoundError as exc:
            missing = exc.name or "transformers"
            msg = f"[语音转写][启动失败] Whisper 缺少运行依赖 {missing}，请安装：python3 -m pip install {missing} transformers accelerate"
            print(msg, file=sys.stderr, flush=True)
            raise RuntimeError(msg) from exc
        print(f"[语音转写] 正在加载 Whisper 模型 {mid}（设备={device}）...", flush=True)
        engine = pipeline("automatic-speech-recognition", model=mid, device=0 if cuda else -1,
                          torch_dtype=torch.float16 if cuda else torch.float32)
        return engine, None

    hub = resolve_sensevoice_hub(env)
    try:
        from funasr import AutoModel
        from funasr.utils.postprocess_utils import rich_transcription_postprocess
    except ModuleNotFoundError as exc:
        missing = exc.name or "funasr"
        msg = f"[语音转写][启动失败] SenseVoice 缺少运行依赖 {missing}，请安装：python3 -m pip install funasr huggingface_hub modelscope"
        print(msg, file=sys.stderr, flush=True)
        raise RuntimeError(msg) from exc
    print(f"[语音转写] 正在加载 SenseVoice 模型 {mid}（下载源 hub={hub}，设备={device}）...", flush=True)
    try:
        engine = AutoModel(model=mid, hub=hub, trust_remote_code=False, device=device)
    except ModuleNotFoundError as exc:
        missing = exc.name or "huggingface_hub"
        msg = f"[语音转写][启动失败] SenseVoice 从 hub={hub} 加载模型 {mid} 缺少运行依赖 {missing}，请安装：python3 -m pip install {missing} huggingface_hub modelscope"
        print(msg, file=sys.stderr, flush=True)
        raise RuntimeError(msg) from exc
    return engine, rich_transcription_postprocess


def stamp(seconds, vtt):
    total = max(0, round(seconds * 1000))
    minutes, ms = divmod(total, 60000)
    hours, minutes = divmod(minutes, 60)
    seconds, ms = divmod(ms, 1000)
    sep = "." if vtt else ","
    return f"{hours:02d}:{minutes:02d}:{seconds:02d}{sep}{ms:03d}"


def subtitle(text, duration, chunks, vtt):
    cues = []
    for item in chunks or []:
        times = item.get("timestamp")
        part = (item.get("text") or "").strip()
        if not times or not part:
            continue
        start, end = times
        start = max(0, start or 0)
        end = min(duration, end if end is not None else duration)
        if end > start:
            cues.append((start, end, part))
    # 不提供分段时间戳的模型返回整段时间轴，不虚构字词时间。
    if not cues and text:
        cues = [(0, duration, text)]
    lines = ["WEBVTT", ""] if vtt else []
    for i, (start, end, part) in enumerate(cues, 1):
        if not vtt:
            lines.append(str(i))
        lines.extend([stamp(start, vtt) + " --> " + stamp(end, vtt), " ".join(part.splitlines()), ""])
    return "\n".join(lines) + "\n"


def decode(raw):
    import numpy as np
    from fastapi import HTTPException
    try:
        audio = subprocess.run(
            ["ffmpeg", "-nostdin", "-v", "error", "-protocol_whitelist", "pipe",
             "-i", "pipe:0", "-t", "7201", "-ac", "1", "-ar", "16000", "-f", "f32le", "pipe:1"],
            input=raw, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, timeout=180, check=True)
    except FileNotFoundError:
        raise HTTPException(503, "转写节点缺少 FFmpeg，请安装后重试")
    except (subprocess.SubprocessError, ValueError):
        raise HTTPException(422, "无法解码录音，请检查格式或时长")
    arr = np.frombuffer(audio.stdout, dtype="<f4")
    if not arr.size or arr.size > 7200 * 16000:
        raise HTTPException(422, "需要有效录音，单次最长 2 小时")
    return arr.copy()


def transcribe_upload(stream, response_format, mid, whisper, engine, postprocess, guard, max_upload_bytes,
                      decode_fn=decode, exc_cls=None):
    """先在全局推理锁外分块限额读取并解码录音，再持锁执行模型转写。"""
    raw = read_upload_limited(stream, max_bytes=max_upload_bytes, exc_cls=exc_cls)
    data = decode_fn(raw)
    timed = response_format in ("srt", "vtt")
    with guard:
        if whisper:
            result = engine({"array": data, "sampling_rate": 16000}, return_timestamps=timed or len(data) > 480000)
            text = (result.get("text") or "").strip()
            chunks = result.get("chunks")
        else:
            output = engine.generate(input=data, cache={}, language="auto", use_itn=True)
            text = postprocess(output[0].get("text", "")) if output else ""
            chunks = None
    return text, len(data) / 16000, chunks


def serve():
    import torch
    import uvicorn
    from fastapi import FastAPI, File, Form, UploadFile
    from fastapi.responses import PlainTextResponse
    from threading import Lock
    mid = os.environ["MODEL_ID"]
    whisper = os.environ["NEXUS_ASR"] == "whisper"
    max_upload_bytes = resolve_max_upload_bytes()
    cuda = torch.cuda.is_available()
    engine, postprocess = load_asr_engine(mid, whisper, cuda)
    app = FastAPI()
    guard = Lock()
    app.get("/health")(lambda: {"status": "ok", "model": mid})

    @app.post("/v1/audio/transcriptions")
    def asr(file: UploadFile = File(...), model: str = Form(mid), response_format: str = Form("json")):
        text, duration, chunks = transcribe_upload(
            file.file, response_format, mid, whisper, engine, postprocess, guard, max_upload_bytes)
        if response_format in ("srt", "vtt"):
            vtt = response_format == "vtt"
            return PlainTextResponse(subtitle(text, duration, chunks, vtt),
                                     media_type="text/vtt" if vtt else "application/x-subrip")
        if response_format == "text":
            return PlainTextResponse(text)
        return {"text": text, "model": mid}

    # 对齐全仓推理引擎隧道隔离基线，严格绑定本机回环地址 127.0.0.1。
    uvicorn.run(app, host="127.0.0.1", port=int(os.environ["PORT"]))


if __name__ == "__main__":
    serve()
