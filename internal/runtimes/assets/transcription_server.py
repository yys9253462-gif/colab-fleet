"""内置语音转写服务端。有界并发闸门、分块流式写入受限私有临时文件、单缓冲零拷贝解码并仅绑定本机回环。"""
import asyncio, io, os, selectors, subprocess, sys, tempfile, threading, time
from pathlib import Path

# 默认单次上传音频体积上限（单位：MiB），与统一网关 32 MiB 限制对齐。
DEFAULT_MAX_UPLOAD_MB = 32
DEFAULT_MAX_CONCURRENT = 2
MAX_DURATION_SECONDS = 7200
SAMPLE_RATE = 16000
MAX_PCM_BYTES = MAX_DURATION_SECONDS * SAMPLE_RATE * 4
UPLOAD_CHUNK_BYTES = 1024 * 1024
ALLOWED_RESPONSE_FORMATS = ("json", "verbose_json", "text", "srt", "vtt")


def _default_http_exc():
    from fastapi import HTTPException
    return HTTPException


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


def resolve_max_concurrent(env=None):
    """解析并发转写上限：读取 NEXUS_ASR_MAX_CONCURRENT，默认 2，钳位至 1..8 防并发解码内存耗尽。"""
    src = os.environ if env is None else env
    raw = (src.get("NEXUS_ASR_MAX_CONCURRENT") or "").strip()
    try:
        limit = int(raw) if raw else DEFAULT_MAX_CONCURRENT
    except ValueError:
        limit = DEFAULT_MAX_CONCURRENT
    if limit <= 0:
        return DEFAULT_MAX_CONCURRENT
    return min(limit, 8)


def validate_response_format(response_format, exc_cls=None):
    """校验并归一化转写响应格式，放行 json / verbose_json / text / srt / vtt。"""
    fmt = (response_format or "json").strip().lower()
    if fmt not in ALLOWED_RESPONSE_FORMATS:
        err_type = exc_cls or _default_http_exc()
        raise err_type(422, f"不支持的 response_format（仅支持 {', '.join(ALLOWED_RESPONSE_FORMATS)}）")
    return fmt


def _format_limit_desc(max_bytes):
    if max_bytes >= 1024 * 1024 and max_bytes % (1024 * 1024) == 0:
        return f"{max_bytes // (1024 * 1024)} MiB"
    return f"{max_bytes} 字节"


def resolve_private_temp_dir(env=None):
    """返回当前用户私有 0700 临时目录，避免在公用 /tmp 中暴露上传音频或遭遇符号链接竞态。"""
    src = os.environ if env is None else env
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    run_dir = (src.get("NEXUS_RUN_DIR") or "").strip()
    if run_dir:
        rn = run_dir.rstrip("/")
        if not Path(rn).is_absolute() or ".." in Path(rn).parts or rn.startswith("//") or Path(rn) in (Path("/"), Path("/tmp")) or any(p.is_symlink() for p in Path(rn).parents):
            raise RuntimeError("语音转写私有临时目录路径非法")
        chain = [Path(run_dir), Path(run_dir) / "asr_tmp"]
    else:
        home = src.get("HOME") or ""
        h_norm = home.rstrip("/")
        if Path(h_norm).is_absolute() and ".." not in Path(h_norm).parts and not h_norm.startswith("//") and Path(h_norm) not in (Path("/"), Path("/tmp")) and not any(os.path.islink(str(p)) for p in (Path(h_norm), *Path(h_norm).parents)) and os.path.isdir(h_norm):
            hp = Path(h_norm)
            chain = [hp / ".cache", hp / ".cache" / "colab-nexus", hp / ".cache" / "colab-nexus" / "run", hp / ".cache" / "colab-nexus" / "run" / "asr_tmp"]
        else:
            uid = my_uid if my_uid is not None else "user"
            rbase = Path(tempfile.gettempdir()) / f"colab-nexus-run-{uid}" if os.name != "posix" else Path(f"/tmp/colab-nexus-run-{uid}")
            chain = [rbase, rbase / "asr_tmp"]
    for d in chain:
        if d.is_symlink():
            raise RuntimeError("语音转写私有临时目录存在非法符号链接")
        if not d.exists():
            d.mkdir(mode=0o700, exist_ok=True)
        if d.is_symlink() or not d.is_dir() or (my_uid is not None and d.lstat().st_uid != my_uid):
            raise RuntimeError("语音转写私有临时目录属主异常")
    base = chain[-1]
    if os.name == "posix":
        os.chmod(base, 0o700)
    return base


def read_upload_limited(stream, max_bytes=None, chunk_size=UPLOAD_CHUNK_BYTES, exc_cls=None):
    """在全局推理锁外分块读取上传流并强制校验体积上限，超限立即返回 HTTP 413 防内存耗尽。"""
    if max_bytes is None:
        max_bytes = resolve_max_upload_bytes()
    err_type = exc_cls or _default_http_exc()
    buf = bytearray()
    step = max(1, int(chunk_size or UPLOAD_CHUNK_BYTES))
    while True:
        remaining = max_bytes - len(buf)
        chunk = stream.read(min(step, remaining + 1))
        if not chunk:
            break
        buf.extend(chunk)
        if len(buf) > max_bytes:
            raise err_type(413, f"上传音频体积超过上限（最大 {_format_limit_desc(max_bytes)}），请压缩或分段后重试")
    return bytes(buf)


def spool_upload_limited(stream, max_bytes=None, chunk_size=UPLOAD_CHUNK_BYTES, exc_cls=None, temp_dir=None):
    """分块流式写入受限私有临时文件并强控上限，超限立刻删盘并返 HTTP 413（避免内存驻留且支持 m4a/mp4 寻址）。"""
    if max_bytes is None:
        max_bytes = resolve_max_upload_bytes()
    err_type = exc_cls or _default_http_exc()
    tdir = Path(temp_dir) if temp_dir is not None else resolve_private_temp_dir()
    step = max(1, int(chunk_size or UPLOAD_CHUNK_BYTES))
    written = 0
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(tdir), prefix="asr_", suffix=".bin", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix":
                os.chmod(tmp_path, 0o600)
            while True:
                remaining = max_bytes - written
                chunk = stream.read(min(step, remaining + 1))
                if not chunk:
                    break
                written += len(chunk)
                if written > max_bytes:
                    raise err_type(413, f"上传音频体积超过上限（最大 {_format_limit_desc(max_bytes)}），请压缩或分段后重试")
                tf.write(chunk)
        return tmp_path
    except BaseException:
        if tmp_path:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass
        raise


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
    """按引擎类型加载语音转写模型；支持 whisper / sensevoice / qwen3_asr 三路分发。"""
    mode = resolve_asr_mode(whisper, env)
    if mode == "qwen3_asr":
        return load_qwen3_asr_engine(mid, cuda)
    device = "cuda:0" if cuda else "cpu"
    if mode == "whisper":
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


def _extract_cues(text, duration, chunks):
    cues, dur = [], max(0.0, float(duration or 0.0))
    for item in chunks or []:
        times, part = item.get("timestamp"), (item.get("text") or "").strip()
        if not times or not part:
            continue
        start = max(0.0, float(times[0] or 0.0))
        end = min(dur, float(times[1]) if times[1] is not None else dur)
        if end > start:
            cues.append((start, end, part))
    # 不提供分段时间戳的模型返回整段时间轴，不虚构字词时间。
    if not cues and text:
        cues = [(0.0, dur, text)]
    return cues

def subtitle(text, duration, chunks, vtt):
    lines = ["WEBVTT", ""] if vtt else []
    for i, (start, end, part) in enumerate(_extract_cues(text, duration, chunks), 1):
        if not vtt:
            lines.append(str(i))
        lines.extend([stamp(start, vtt) + " --> " + stamp(end, vtt), " ".join(part.splitlines()), ""])
    return "\n".join(lines) + "\n"

def verbose_payload(text, duration, chunks, mid):
    dur = round(max(0.0, float(duration or 0.0)), 3)
    segs = [{"id": i, "start": round(s, 3), "end": round(e, 3), "text": p}
            for i, (s, e, p) in enumerate(_extract_cues(text, dur, chunks))]
    return {"task": "transcribe", "language": "", "duration": dur, "text": text, "segments": segs, "model": mid}


def decode_file(audio_path, exc_cls=None, max_pcm_bytes=MAX_PCM_BYTES, timeout_s=180):
    """通过本地私有临时文件调用 ffmpeg 解码（兼容尾置 moov 的 m4a/mp4），流式写入单缓冲 bytearray 零拷贝防内存翻倍。"""
    import numpy as np
    err_type = exc_cls or _default_http_exc()
    cmd = [
        "ffmpeg", "-nostdin", "-v", "error", "-protocol_whitelist", "file",
        "-i", str(audio_path), "-t", str(MAX_DURATION_SECONDS + 1),
        "-ac", "1", "-ar", str(SAMPLE_RATE), "-f", "f32le", "pipe:1",
    ]
    try:
        proc = subprocess.Popen(cmd, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL)
    except FileNotFoundError:
        raise err_type(503, "转写节点缺少 FFmpeg，请安装后重试")
    except (subprocess.SubprocessError, OSError):
        raise err_type(422, "无法解码录音，请检查格式或时长")

    pcm = bytearray()
    timeout_val = max(0.05, float(timeout_s))
    deadline = time.monotonic() + timeout_val
    timed_out = threading.Event()
    sel = None

    def _stop_proc():
        try:
            proc.kill()
        except Exception:
            pass
        try:
            proc.wait(timeout=5)
        except Exception:
            pass

    raw_fd = None
    if os.name == "posix" and proc.stdout is not None:
        try:
            raw_fd = proc.stdout.fileno()
        except (AttributeError, OSError, ValueError, io.UnsupportedOperation):
            raw_fd = None

    def _on_timeout():
        timed_out.set()
        try:
            proc.kill()
        except Exception:
            pass
        # POSIX 分支由 proc.kill() 关写端与 selector 超时唤醒主线程，严禁跨线程关 proc.stdout 防 fd 复用盗读。
        if raw_fd is None and proc.stdout is not None:
            try:
                proc.stdout.close()
            except Exception:
                pass

    watchdog = threading.Timer(timeout_val, _on_timeout)
    watchdog.daemon = True
    watchdog.start()
    try:
        assert proc.stdout is not None
        step_bytes = min(UPLOAD_CHUNK_BYTES, 65536)
        if raw_fd is not None:
            sel = selectors.DefaultSelector()
            sel.register(raw_fd, selectors.EVENT_READ)
            while True:
                remaining = deadline - time.monotonic()
                if timed_out.is_set() or remaining <= 0:
                    _stop_proc()
                    raise err_type(422, "录音解码超时，请检查格式或缩短时长")
                events = sel.select(timeout=remaining)
                if timed_out.is_set() or not events:
                    _stop_proc()
                    raise err_type(422, "录音解码超时，请检查格式或缩短时长")
                chunk = os.read(raw_fd, step_bytes)
                if timed_out.is_set():
                    _stop_proc()
                    raise err_type(422, "录音解码超时，请检查格式或缩短时长")
                if not chunk:
                    break
                pcm.extend(chunk)
                if len(pcm) > max_pcm_bytes:
                    _stop_proc()
                    raise err_type(422, "需要有效录音，单次最长 2 小时")
        else:
            read_fn = getattr(proc.stdout, "read1", proc.stdout.read)
            while True:
                if timed_out.is_set() or time.monotonic() > deadline:
                    _stop_proc()
                    raise err_type(422, "录音解码超时，请检查格式或缩短时长")
                chunk = read_fn(step_bytes)
                if timed_out.is_set():
                    _stop_proc()
                    raise err_type(422, "录音解码超时，请检查格式或缩短时长")
                if not chunk:
                    break
                pcm.extend(chunk)
                if len(pcm) > max_pcm_bytes:
                    _stop_proc()
                    raise err_type(422, "需要有效录音，单次最长 2 小时")
        if timed_out.is_set():
            _stop_proc()
            raise err_type(422, "录音解码超时，请检查格式或缩短时长")
        rem_wait = deadline - time.monotonic()
        if rem_wait <= 0:
            _stop_proc()
            raise err_type(422, "录音解码超时，请检查格式或缩短时长")
        rc = proc.wait(timeout=rem_wait)
    except err_type:
        raise
    except subprocess.TimeoutExpired:
        _stop_proc()
        raise err_type(422, "录音解码超时，请检查格式或缩短时长")
    except (subprocess.SubprocessError, OSError, ValueError):
        _stop_proc()
        if timed_out.is_set():
            raise err_type(422, "录音解码超时，请检查格式或缩短时长")
        raise err_type(422, "无法解码录音，请检查格式或时长")
    finally:
        watchdog.cancel()
        if sel is not None:
            try:
                sel.close()
            except Exception:
                pass
        if proc.stdout is not None:
            try:
                proc.stdout.close()
            except OSError:
                pass
        poll_fn = getattr(proc, "poll", None)
        if callable(poll_fn) and poll_fn() is None:
            _stop_proc()

    if rc != 0:
        raise err_type(422, "无法解码录音，请检查格式或时长")
    rem = len(pcm) % 4
    if rem:
        del pcm[-rem:]
    if not pcm or len(pcm) > max_pcm_bytes:
        raise err_type(422, "需要有效录音，单次最长 2 小时")
    # bytearray 本身为可写缓冲区，np.frombuffer 零拷贝直出可写 float32 数组，彻底消除原 arr.copy() 的双倍峰值内存。
    return np.frombuffer(pcm, dtype="<f4")


def decode(src, exc_cls=None):
    """解码音频文件路径或字节流：字节流先落私有临时文件再交 ffmpeg 寻址解码并立即清理。"""
    if isinstance(src, (str, os.PathLike)):
        return decode_file(src, exc_cls=exc_cls)
    tdir = resolve_private_temp_dir()
    tmp_path = None
    try:
        with tempfile.NamedTemporaryFile(dir=str(tdir), prefix="asr_raw_", suffix=".bin", delete=False) as tf:
            tmp_path = tf.name
            if os.name == "posix":
                os.chmod(tmp_path, 0o600)
            tf.write(src)
        return decode_file(tmp_path, exc_cls=exc_cls)
    finally:
        if tmp_path:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass


def transcribe_upload(stream, response_format, mid, whisper, engine, postprocess, guard, max_upload_bytes,
                      decode_fn=decode, exc_cls=None, concurrency_gate=None, temp_dir=None):
    """先经有界并发闸门并在锁外流式落盘解码录音，再持锁执行模型转写。"""
    err_type = exc_cls or _default_http_exc()
    fmt = validate_response_format(response_format, exc_cls=err_type)
    gate_acquired = False
    if concurrency_gate is not None:
        gate_acquired = bool(concurrency_gate.acquire(blocking=False))
        if not gate_acquired:
            raise err_type(429, "语音转写服务繁忙（并发队列已满），请稍后重试")
    try:
        if decode_fn is decode:
            tmp_path = spool_upload_limited(stream, max_bytes=max_upload_bytes, exc_cls=err_type, temp_dir=temp_dir)
            try:
                data = decode_file(tmp_path, exc_cls=err_type)
            finally:
                try:
                    os.unlink(tmp_path)
                except OSError:
                    pass
        else:
            raw = read_upload_limited(stream, max_bytes=max_upload_bytes, exc_cls=err_type)
            data = decode_fn(raw)
        timed = fmt in ("srt", "vtt", "verbose_json")
        mode = resolve_asr_mode(whisper)
        with guard:
            if mode == "qwen3_asr":
                text, chunks = run_qwen3_asr_infer(engine, data, SAMPLE_RATE)
            elif mode == "whisper":
                result = engine({"array": data, "sampling_rate": SAMPLE_RATE}, return_timestamps=timed or len(data) > 480000)
                text = (result.get("text") or "").strip()
                chunks = result.get("chunks")
            else:
                output = engine.generate(input=data, cache={}, language="auto", use_itn=True)
                text = postprocess(output[0].get("text", "")) if output else ""
                chunks = None
        return text, len(data) / SAMPLE_RATE, chunks
    finally:
        if gate_acquired:
            concurrency_gate.release()


def serve():
    import torch
    import uvicorn
    from fastapi import FastAPI, File, Form, HTTPException, UploadFile
    from fastapi.responses import PlainTextResponse
    from threading import Lock
    mid = os.environ["MODEL_ID"]
    whisper = resolve_asr_mode()
    max_upload_bytes = resolve_max_upload_bytes()
    max_concurrent = resolve_max_concurrent()
    cuda = torch.cuda.is_available()
    engine, postprocess = load_asr_engine(mid, whisper, cuda)
    app = FastAPI()
    guard = Lock()
    sem = asyncio.Semaphore(max_concurrent)

    if hasattr(app, "middleware"):
        from fastapi.responses import JSONResponse

        @app.middleware("http")
        async def limit_body_size(request, call_next):
            raw_len = request.headers.get("content-length")
            if raw_len:
                try:
                    if int(raw_len) > max_upload_bytes + 2 * 1024 * 1024:
                        return JSONResponse(status_code=413, content={"detail": f"上传音频体积超过上限（最大 {_format_limit_desc(max_upload_bytes)}），请压缩或分段后重试"})
                except ValueError:
                    pass
            return await call_next(request)

    app.get("/health")(lambda: {"status": "ok", "model": mid})

    @app.post("/v1/audio/transcriptions")
    async def asr(file: UploadFile = File(...), model: str = Form(mid), response_format: str = Form("json")):
        fmt = validate_response_format(response_format, exc_cls=HTTPException)
        if sem.locked():
            raise HTTPException(429, f"语音转写服务繁忙（最多同时处理 {max_concurrent} 路请求），请稍后重试")
        await sem.acquire()
        try:
            text, duration, chunks = await asyncio.to_thread(
                transcribe_upload,
                file.file, fmt, mid, whisper, engine, postprocess, guard, max_upload_bytes,
            )
        finally:
            sem.release()
        if fmt in ("srt", "vtt"):
            vtt = fmt == "vtt"
            return PlainTextResponse(subtitle(text, duration, chunks, vtt),
                                     media_type="text/vtt" if vtt else "application/x-subrip")
        if fmt == "text":
            return PlainTextResponse(text)
        if fmt == "verbose_json":
            return verbose_payload(text, duration, chunks, mid)
        return {"text": text, "model": mid}

    # 对齐全仓推理引擎隧道隔离基线，严格绑定本机回环地址 127.0.0.1。
    uvicorn.run(app, host="127.0.0.1", port=int(os.environ["PORT"]))


if __name__ == "__main__":
    serve()
