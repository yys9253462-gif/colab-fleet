"""内置语音转写。解码后用真实采样数计算音频时长。"""
import os
import subprocess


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


def serve():
    import torch
    import uvicorn
    from fastapi import FastAPI, File, Form, UploadFile
    from fastapi.responses import PlainTextResponse
    from threading import Lock
    mid = os.environ["MODEL_ID"]
    whisper = os.environ["NEXUS_ASR"] == "whisper"
    cuda = torch.cuda.is_available()
    if whisper:
        from transformers import pipeline
        engine = pipeline("automatic-speech-recognition", model=mid, device=0 if cuda else -1,
                          torch_dtype=torch.float16 if cuda else torch.float32)
    else:
        from funasr import AutoModel
        from funasr.utils.postprocess_utils import rich_transcription_postprocess
        engine = AutoModel(model=mid, trust_remote_code=False, device="cuda:0" if cuda else "cpu")
    app = FastAPI()
    guard = Lock()
    app.get("/health")(lambda: {"status": "ok", "model": mid})

    @app.post("/v1/audio/transcriptions")
    def asr(file: UploadFile = File(...), model: str = Form(mid), response_format: str = Form("json")):
        with guard:
            data = decode(file.file.read())
            timed = response_format in ("srt", "vtt")
            if whisper:
                result = engine({"array": data, "sampling_rate": 16000}, return_timestamps=timed or len(data) > 480000)
                text = (result.get("text") or "").strip()
                chunks = result.get("chunks")
            else:
                output = engine.generate(input=data, cache={}, language="auto", use_itn=True)
                text = rich_transcription_postprocess(output[0].get("text", "")) if output else ""
                chunks = None
            if timed:
                vtt = response_format == "vtt"
                return PlainTextResponse(subtitle(text, len(data) / 16000, chunks, vtt),
                                         media_type="text/vtt" if vtt else "application/x-subrip")
            if response_format == "text":
                return PlainTextResponse(text)
            return {"text": text, "model": mid}

    uvicorn.run(app, host="0.0.0.0", port=int(os.environ["PORT"]))


if __name__ == "__main__":
    serve()
