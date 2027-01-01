# 星穹算力台二代：内置音频真流式 StreamingResponse、AceStepPipeline Diffusers 音乐推理与音频 /health 遥测模块
# 1）WAV 流式输出严格先写 44 字节 0xFFFFFFFF 无限长头再连续吐 PCM16 字节块，PCM 模式直接吐裸字节流；
# 2）Kokoro 原生生成器逐块 yield，其余 TTS 按中英句界切句逐段流式输出，均通过队列桥接绑定常驻 GPU 线程防 cuBLAS 异常；
# 3）acestep15_xl_turbo_diffusers 直用现行锁版 Diffusers 内置 AceStepPipeline，L4 BF16 直驻 + VAE 分块 + 8 步 shift=3.0。
import queue as _as_queue
import struct as _as_struct

try:
    from fastapi.responses import StreamingResponse as _FastAPIStreamingResponse
except Exception:
    _FastAPIStreamingResponse = None

_STREAM_SENTENCE_SPLIT_RE = re.compile(r"(?<=[。！？；.!?\n])")
_STREAM_CLAUSE_SPLIT_RE = re.compile(r"(?<=[，,、；;：:])")


def _build_streaming_wav_header(sample_rate: int = 24000, channels: int = 1, bits_per_sample: int = 16) -> bytes:
    """构造标准 44 字节流式 WAV 头：RIFF 总长与 data 段长均写 0xFFFFFFFF，兼容边收边播音频解码器。"""
    sr = max(8000, int(sample_rate or 24000))
    ch = max(1, min(8, int(channels or 1)))
    bps = 16 if int(bits_per_sample or 16) != 16 else 16
    block_align = ch * (bps // 8)
    byte_rate = sr * block_align
    return _as_struct.pack(
        "<4sI4s4sIHHIIHH4sI",
        b"RIFF", 0xFFFFFFFF, b"WAVE",
        b"fmt ", 16, 1, ch, sr, byte_rate, block_align, bps,
        b"data", 0xFFFFFFFF,
    )


def _audio_array_to_pcm16_bytes(audio_arr: Any) -> Tuple[bytes, int]:
    """将任意维度音频张量转为小端 16-bit 交错 PCM 字节流并返回 (pcm_bytes, channels)。"""
    if hasattr(audio_arr, "detach"):
        audio_arr = audio_arr.detach().float().cpu().numpy() if hasattr(audio_arr, "float") else audio_arr.detach().cpu().numpy()
    try:
        import numpy as np
        norm_fn = globals().get("_normalize_pcm_numpy")
        if callable(norm_fn):
            arr, nch = norm_fn(audio_arr, np)
        else:
            arr, nch = np.asarray(audio_arr, dtype=np.float32).reshape(-1), 1
        pcm = (np.clip(arr, -1.0, 1.0) * 32767.0).astype("<i2").tobytes()
        return pcm, int(nch)
    except Exception:
        import array as _arr
        vals = audio_arr.tolist() if hasattr(audio_arr, "tolist") else list(audio_arr)
        buf = _arr.array("h", (int(max(-1.0, min(1.0, float(v))) * 32767.0) for v in vals))
        if sys.byteorder != "little":
            buf.byteswap()
        return buf.tobytes(), 1


def _strip_wav_header_to_pcm(wav_bytes: bytes) -> Tuple[bytes, int, int]:
    """解析 WAV 字节块，提取纯 PCM16 负载、采样率与声道数（兼容带 LIST/fact 扩展块的 WAV）。"""
    if len(wav_bytes) < 44 or wav_bytes[:4] != b"RIFF" or wav_bytes[8:12] != b"WAVE":
        return wav_bytes, 24000, 1
    sr, ch, pos, total = 24000, 1, 12, len(wav_bytes)
    while pos + 8 <= total:
        cid = wav_bytes[pos : pos + 4]
        csz = _as_struct.unpack_from("<I", wav_bytes, pos + 4)[0]
        data_start = pos + 8
        if cid == b"fmt " and data_start + 16 <= total:
            _fmt, ch, sr = _as_struct.unpack_from("<HHI", wav_bytes, data_start)
        elif cid == b"data":
            if csz == 0xFFFFFFFF or data_start + csz > total:
                return wav_bytes[data_start:], int(sr), int(ch)
            return wav_bytes[data_start : data_start + csz], int(sr), int(ch)
        if csz == 0xFFFFFFFF:
            break
        pos = data_start + csz + (csz & 1)
    return wav_bytes[44:], int(sr), int(ch)


def _split_text_for_stream(text: str, first_cap: int = 64, max_chars: int = 120) -> List[str]:
    """按中英句界切分长文本：首块限制在 64 字内加速首包吐出，后续每块不超 120 字保持韵律自然。"""
    src = (text or "").strip()
    if not src:
        return []
    raw_sents = [s.strip() for s in _STREAM_SENTENCE_SPLIT_RE.split(src) if s and s.strip()]
    units: List[str] = []
    for sent in raw_sents:
        cap = first_cap if not units else max_chars
        if len(sent) <= cap:
            units.append(sent)
            continue
        for cl in [c.strip() for c in _STREAM_CLAUSE_SPLIT_RE.split(sent) if c and c.strip()]:
            while len(cl) > max_chars:
                units.append(cl[:max_chars])
                cl = cl[max_chars:]
            if cl:
                units.append(cl)
    merged: List[str] = []
    for u in units:
        lim = first_cap if not merged else max_chars
        if merged and len(merged[-1]) + len(u) <= lim and len(merged) > 1:
            merged[-1] = merged[-1] + u
        else:
            merged.append(u)
    return merged or [src]


def _detect_acestep_diffusers_kind(hint: str, repo_id: str, idx_cls: str = "") -> str:
    h = (hint or "").strip().lower()
    low = (repo_id or "").strip().lower()
    if h == "acestep15_xl_turbo_diffusers" or idx_cls == "AceStepPipeline" or "acestep-v15-xl-turbo-diffusers" in low:
        return "acestep15_xl_turbo_diffusers"
    return ""


def _load_acestep_diffusers_locked(model_dir: str) -> Tuple[Any, str]:
    """使用现行锁版 diffusers 原生 AceStepPipeline 加载 ACE-Step 1.5 XL Turbo（10.34 GiB BF16 L4 直驻 + VAE 分块）。"""
    import torch
    from diffusers import AceStepPipeline

    cuda = bool(torch.cuda.is_available())
    if cuda:
        major = int(torch.cuda.get_device_capability(0)[0])
        dtype = torch.bfloat16 if major >= 8 else torch.float16
    else:
        dtype = torch.float32
    try:
        pipe = AceStepPipeline.from_pretrained(model_dir, torch_dtype=dtype)
    except TypeError as exc:
        if "torch_dtype" in str(exc).lower() or "unexpected keyword" in str(exc).lower():
            pipe = AceStepPipeline.from_pretrained(model_dir, dtype=dtype)
        else:
            raise
    placement = "cpu"
    if cuda:
        try:
            pipe.to("cuda")
            placement = "gpu_resident"
        except RuntimeError as gpu_exc:
            if "out of memory" in str(gpu_exc).lower() and hasattr(pipe, "enable_model_cpu_offload"):
                if callable(globals().get("_release_gpu_memory")):
                    _release_gpu_memory()
                pipe.enable_model_cpu_offload()
                placement = "model_cpu_offload"
            else:
                raise
    vae_tiling = "off"
    vae = getattr(pipe, "vae", None)
    if vae is not None and hasattr(vae, "enable_tiling"):
        try:
            vae.enable_tiling()
            vae_tiling = "on"
        except Exception:
            pass
    _update_audio_l4_runtime_flags("acestep15_xl_turbo_diffusers", {"placement": placement, "vae_tiling": vae_tiling, "dtype": str(dtype)})
    print(f"[星穹多模态] AceStepPipeline 原生 Diffusers 音乐管线已就绪（placement={placement}, vae_tiling={vae_tiling}, dtype={dtype}）", flush=True)
    return pipe, "acestep15_xl_turbo_diffusers"


def _load_minimax_music_locked(model_dir: str) -> Tuple[Any, str]:
    """加载 MiniMax-Music3 模块化音乐管线：高显存卡整卡驻留，24GB 级卡自动 CPU 卸载。"""
    import torch
    from diffusers import ComponentsManager, ModularPipeline

    dtype = _pick_torch_dtype()
    _localize_modular_model_index(model_dir)
    manager = ComponentsManager()
    pipe = ModularPipeline.from_pretrained(model_dir, components_manager=manager, trust_remote_code=TRUST_REMOTE_CODE)
    pipe.load_components(dtype=dtype)
    placement = "cpu"
    if torch.cuda.is_available():
        free_gb = 0.0
        try:
            free_gb = torch.cuda.mem_get_info(0)[0] / (1024 ** 3)
        except Exception:
            free_gb = 0.0
        if free_gb >= 38.0 and hasattr(pipe, "to"):
            try:
                pipe.to("cuda")
                placement = "gpu_resident"
            except Exception as music_gpu_exc:
                print(f"[星穹多模态] MiniMax-Music3 整卡驻留回退 CPU 自动卸载：{type(music_gpu_exc).__name__}: {music_gpu_exc}", flush=True)
                if hasattr(manager, "enable_auto_cpu_offload"):
                    manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin="6GB")
                    placement = "modular_auto_offload:6GB"
        elif hasattr(manager, "enable_auto_cpu_offload"):
            manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin="6GB")
            placement = "modular_auto_offload:6GB"
    _assert_pipeline_components_ready(pipe, "modular_minimax_music3", model_dir)
    _update_audio_l4_runtime_flags("modular_minimax_music3", {"placement": placement})
    return pipe, "modular_minimax_music3"


def _run_acestep_diffusers_infer(pipe: Any, req: Any, req_steps: Optional[int]) -> bytes:
    """执行 AceStepPipeline 8 步 Turbo 推理：中文歌词自动传 vocal_language='zh'，固定 shift=3.0，输出 48kHz 立体声 WAV。"""
    ext_fn = globals().get("_extract_music_prompt_and_lyrics")
    default_p = "warm modern pop arrangement, clear vocals, clean stereo master"
    if callable(ext_fn):
        music_prompt, lyrics_text = ext_fn(req, default_p)
    else:
        music_prompt, lyrics_text = default_p, (getattr(req, "input", "") or "").strip()
    req_lang = (getattr(req, "language", None) or "").strip().lower()
    vocal_lang = req_lang if req_lang else ("zh" if _CJK_RE.search(lyrics_text) else "en")
    raw_dur = getattr(req, "audio_duration", None) or getattr(req, "duration", None)
    duration = max(5.0, min(240.0, float(raw_dur))) if raw_dur is not None else 30.0
    steps = max(1, int(req_steps)) if req_steps is not None else 8
    call_kw: Dict[str, Any] = {
        "prompt": music_prompt,
        "lyrics": lyrics_text,
        "audio_duration": duration,
        "vocal_language": vocal_lang,
        "num_inference_steps": steps,
        "shift": 3.0,
    }
    gen_fn = globals().get("_build_torch_generator")
    aud_gen = gen_fn(getattr(req, "seed", None)) if callable(gen_fn) else None
    if aud_gen is not None:
        call_kw["generator"] = aud_gen
    filt = globals().get("_filter_kwargs_for_callable")
    eff_kw = filt(pipe.__call__, call_kw) if callable(filt) else call_kw
    out = pipe(**eff_kw)
    audios = getattr(out, "audios", None) if not isinstance(out, dict) else out.get("audios")
    aud = audios[0] if isinstance(audios, (list, tuple)) and audios else audios
    if aud is None:
        raise HTTPException(status_code=502, detail="AceStepPipeline 未生成任何有效音频采样")
    sr = int(getattr(pipe, "sample_rate", None) or getattr(pipe, "sampling_rate", None) or 48000)
    return _pcm_to_wav_bytes(aud, sr)


def _update_audio_l4_runtime_flags(kind: str, extra: Optional[Dict[str, Any]] = None) -> Dict[str, Any]:
    """汇总并写入音频引擎真实生效的 L4 遥测标志，供 /health 的 l4_runtime_flags 透明上报。"""
    music_kinds = globals().get("_AUDIO_MUSIC_KINDS") or {"modular_minimax_music3", "acestep15", "acestep15_xl_turbo_diffusers", "yue2"}
    streaming_mode = "off" if kind in music_kinds else ("native_generator" if kind == "kokoro" else "sentence_chunked")
    dtype_name = "unknown"
    try:
        import torch as _at
        if hasattr(_at, "cuda") and _at.cuda.is_available():
            dtype_name = "bfloat16" if _at.cuda.get_device_capability(0)[0] >= 8 else "float16"
        else:
            dtype_name = "float32"
    except Exception:
        pass
    flags: Dict[str, Any] = {
        "modality": "audio",
        "engine": kind or "audio",
        "audio_backend": (globals().get("L4_AUDIO_BACKEND") or "native"),
        "streaming_mode": streaming_mode,
        "stream_chunked": "on" if streaming_mode != "off" else "off",
        "max_num_seqs": int(globals().get("L4_MAX_NUM_SEQS") or 1),
        "dtype": dtype_name,
    }
    if isinstance(extra, dict):
        flags.update(extra)
    rt_flags = globals().get("_L4_RUNTIME_FLAGS")
    if isinstance(rt_flags, dict):
        rt_flags.clear()
        rt_flags.update(flags)
    return flags


def _iter_kokoro_stream_chunks(pipe: Any, req: Any, norm_fmt: str, cancel_event: Any = None):
    """原生 Kokoro 生成器真流式输出：首块即发 44 字节 0xFFFFFFFF 流式 WAV 头（或裸 PCM），逐块产出音频字节并响应取消事件。"""
    global _KOKORO_ZH_PIPELINE, _KOKORO_ZH_FAIL_AT
    active_pipe = pipe
    requested_voice = (getattr(req, "voice", "") or "").strip().lower()
    default_voice = requested_voice in _DEFAULT_VOICE_ALIASES
    voice_name = "af_heart" if default_voice else requested_voice
    if not default_voice:
        speakers = voice_name.split(",")
        voices_dir = Path(MODEL_DIR) / "voices"
        if any(not re.fullmatch(r"[a-z]{2}_[a-z0-9]+", sp) for sp in speakers):
            raise HTTPException(status_code=422, detail="Kokoro 需要音色标识，例如 zf_xiaobei 或 af_heart")
        if voices_dir.is_dir() and any(not (voices_dir / (sp + ".pt")).is_file() for sp in speakers):
            raise HTTPException(status_code=422, detail="该 Kokoro 模型没有所选音色")
    if _CJK_RE.search(req.input):
        now_mono = time.monotonic()
        fail_at = float(globals().get("_KOKORO_ZH_FAIL_AT") or 0.0)
        if _KOKORO_ZH_PIPELINE is None and (fail_at <= 0.0 or (now_mono - fail_at) >= 60.0):
            try:
                from kokoro import KPipeline
                shared_model = getattr(_PIPELINE, "model", None)
                _KOKORO_ZH_PIPELINE = KPipeline(lang_code="z", repo_id=MODEL_ID, model=shared_model) if shared_model is not None else KPipeline(lang_code="z", repo_id=MODEL_ID)
                _KOKORO_ZH_FAIL_AT = 0.0
            except BaseException as zh_exc:
                if isinstance(zh_exc, KeyboardInterrupt):
                    raise
                _KOKORO_ZH_PIPELINE = None
                _KOKORO_ZH_FAIL_AT = now_mono or 1.0
        if _KOKORO_ZH_PIPELINE is not None:
            active_pipe = _KOKORO_ZH_PIPELINE
            if default_voice:
                voice_name = "zf_xiaobei"
    header_sent = False
    yielded_any = False
    src_iter = active_pipe(req.input, voice=voice_name, speed=req.speed)
    try:
        for _gs, _ps, audio_seg in src_iter:
            if cancel_event is not None and cancel_event.is_set():
                return
            if audio_seg is None:
                continue
            pcm_bytes, nch = _audio_array_to_pcm16_bytes(audio_seg)
            if not pcm_bytes:
                continue
            if norm_fmt == "wav" and not header_sent:
                yield _build_streaming_wav_header(24000, nch, 16)
                header_sent = True
            yielded_any = True
            yield pcm_bytes
    finally:
        close_fn = getattr(src_iter, "close", None)
        if callable(close_fn):
            try:
                close_fn()
            except Exception:
                pass
    if not yielded_any and (cancel_event is None or not cancel_event.is_set()):
        raise HTTPException(status_code=502, detail="Kokoro 流式合成未生成任何音频采样")


def _iter_sentence_stream_chunks(pipe: Any, kind: str, req: Any, req_steps: Optional[int], norm_fmt: str, cancel_event: Any = None):
    """通用分句流式生成器：将长文本按句切分并逐句调用前向合成，客户端取消时立即停止后续句合成。"""
    sentences = _split_text_for_stream(getattr(req, "input", ""))
    header_sent = False
    for seg_text in sentences:
        if cancel_event is not None and cancel_event.is_set():
            return
        if hasattr(req, "model_copy"):
            sub_req = req.model_copy(update={"input": seg_text})
        elif hasattr(req, "copy"):
            sub_req = req.copy(update={"input": seg_text})
        else:
            sub_req = type(req)(**dict(vars(req), input=seg_text))
        wav_bytes = _run_audio_forward_locked(pipe, kind, sub_req, req_steps)
        if cancel_event is not None and cancel_event.is_set():
            return
        pcm_bytes, sr, ch = _strip_wav_header_to_pcm(wav_bytes)
        if not pcm_bytes:
            continue
        if norm_fmt == "wav" and not header_sent:
            yield _build_streaming_wav_header(sr, ch, 16)
            header_sent = True
        yield pcm_bytes


def _create_audio_streaming_response(req: Any, norm_fmt: str) -> Any:
    """为内置音频服务创建真流式 StreamingResponse：在常驻显卡线程生成音频块并经有界队列实时刷出，客户端断连/取消时安全停止并释放锁。"""
    if norm_fmt not in {"wav", "pcm"}:
        raise HTTPException(status_code=422, detail="流式音频仅支持 response_format=wav 或 pcm")
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    chunk_q: Any = _as_queue.Queue(maxsize=16)
    cancel_evt = threading.Event()
    sentinel = object()

    def _drain_queue() -> None:
        while True:
            try:
                chunk_q.get_nowait()
            except _as_queue.Empty:
                break

    def _q_put(item: Any) -> bool:
        while not cancel_evt.is_set():
            try:
                chunk_q.put(item, timeout=0.05)
                return True
            except _as_queue.Full:
                continue
        return False

    def _produce_on_gpu() -> None:
        if cancel_evt.is_set():
            return
        gen = None
        try:
            with _LOCK:
                if cancel_evt.is_set():
                    return
                pipe, kind = _load_pipeline_locked()
                if cancel_evt.is_set():
                    return
                with _torch_inference_ctx():
                    gen = _iter_kokoro_stream_chunks(pipe, req, norm_fmt, cancel_event=cancel_evt) if kind == "kokoro" else _iter_sentence_stream_chunks(pipe, kind, req, req_steps, norm_fmt, cancel_event=cancel_evt)
                    for piece in gen:
                        if cancel_evt.is_set() or not _q_put(("data", piece)):
                            break
        except BaseException as exc:
            if not cancel_evt.is_set():
                _q_put(("error", exc))
        finally:
            if gen is not None:
                close_fn = getattr(gen, "close", None)
                if callable(close_fn):
                    try:
                        close_fn()
                    except Exception:
                        pass
            if not cancel_evt.is_set():
                _q_put(("end", sentinel))

    def _run_producer() -> None:
        try:
            _run_on_gpu_thread(_produce_on_gpu)
        except BaseException as exc:
            if not cancel_evt.is_set():
                _q_put(("error", exc))
                _q_put(("end", sentinel))

    worker = threading.Thread(target=_run_producer, name="nexus-audio-stream", daemon=True)
    worker.start()

    # 阻塞等待首个数据块或错误，使参数 422 / 队列 429 在响应头发送前正确返回 HTTP 状态码
    try:
        first_kind, first_val = chunk_q.get()
    except BaseException:
        cancel_evt.set()
        _drain_queue()
        raise
    if first_kind == "error":
        cancel_evt.set()
        _drain_queue()
        if isinstance(first_val, HTTPException):
            raise first_val
        raise HTTPException(status_code=500, detail=f"{type(first_val).__name__}: {str(first_val)[:300]}")

    def _stream_iter():
        try:
            if first_kind == "data":
                yield first_val
            elif first_kind == "end":
                return
            while True:
                ev, payload = chunk_q.get()
                if ev == "data":
                    yield payload
                elif ev == "error":
                    print(f"[星穹多模态] 音频流式输出中断：{type(payload).__name__}: {payload}", flush=True)
                    break
                else:
                    break
        finally:
            cancel_evt.set()
            _drain_queue()

    media_type = "audio/wav" if norm_fmt == "wav" else "audio/pcm"
    resp_cls = _FastAPIStreamingResponse
    if resp_cls is None:
        from fastapi.responses import StreamingResponse as resp_cls
    return resp_cls(_stream_iter(), media_type=media_type, headers={"X-Nexus-Audio-Stream": "true", "Cache-Control": "no-cache"})
