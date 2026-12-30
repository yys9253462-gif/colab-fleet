def _normalize_pcm_numpy(audio_arr: Any, np_mod: Any) -> Tuple[Any, int]:
    # 将任意维度音频张量安全规整为 (N,) 单声道或 (N, C) C 连续交错多声道数组，严防 (1, 2, N) 拍扁拼接成双倍时长单声道
    a = np_mod.asarray(audio_arr, dtype=np_mod.float32)
    if not hasattr(a, "ndim") or not hasattr(a, "shape"):
        return a, 1
    # 剥离高维批处理外层（如 MiniMax-Music3 返回的 (1, 2, N) -> (2, N)）
    while a.ndim > 2:
        if a.shape[0] == 1:
            a = a[0]
        elif a.shape[-1] == 1:
            a = a[..., 0]
        else:
            a = a[0]
    if a.ndim == 0:
        return a.reshape(1), 1
    if a.ndim == 1:
        return a, 1
    as_contig = getattr(np_mod, "ascontiguousarray", lambda x: x)
    rows, cols = int(a.shape[0]), int(a.shape[1])
    if rows == 1 and cols >= 1:
        return as_contig(a[0]), 1
    if cols == 1 and rows >= 1:
        return as_contig(a[:, 0]), 1
    if 2 <= rows <= 8 and cols > rows:
        # 通道前置 (C, N) -> 交错布局 (N, C)，确保 WAV 采样严格按 L0, R0, L1, R1 交错排列
        return as_contig(a.T), rows
    if 2 <= cols <= 8 and rows >= cols:
        return as_contig(a), cols
    if 1 <= cols <= 8:
        return as_contig(a), cols
    return as_contig(a).reshape(-1), 1


def _pcm_to_wav_bytes(audio_arr: Any, sample_rate: int = 24000) -> bytes:
    if hasattr(audio_arr, "detach"):
        audio_arr = audio_arr.detach().float().cpu().numpy() if hasattr(audio_arr, "float") else audio_arr.detach().cpu().numpy()
    try:
        import soundfile as sf
        import numpy as _np_sf
        arr_sf, _nch_sf = _normalize_pcm_numpy(audio_arr, _np_sf)
        if not hasattr(arr_sf, "ndim"):
            raise TypeError("minimal fake numpy array without ndim")
        buf = io.BytesIO()
        sf.write(buf, arr_sf, int(sample_rate), format="WAV", subtype="PCM_16")
        return buf.getvalue()
    except Exception:
        nchannels = 1
        try:
            import numpy as np
            arr, nchannels = _normalize_pcm_numpy(audio_arr, np)
            arr_clipped = np.clip(arr, -1.0, 1.0)
            # C 连续的 (N, C) 数组直接转 int16 字节流即天然交错 L0,R0,L1,R1，绝不对未转置数组做 .reshape(-1) 拍平
            pcm = (arr_clipped * 32767.0).astype(np.int16).tobytes()
        except Exception:
            import array as _arr_mod
            raw_list = audio_arr.tolist() if hasattr(audio_arr, "tolist") else audio_arr
            # 剥离三维及以上单元素批量外层（如 [[[l0, l1...], [r0, r1...]]]）
            while (
                isinstance(raw_list, (list, tuple))
                and len(raw_list) == 1
                and isinstance(raw_list[0], (list, tuple))
            ):
                raw_list = raw_list[0]
            flat: list = []
            if isinstance(raw_list, (list, tuple)) and raw_list and isinstance(raw_list[0], (list, tuple)):
                if len(raw_list) == 2 and len(raw_list[0]) > 2:
                    nchannels = 2
                    for lv, rv in zip(raw_list[0], raw_list[1]):
                        flat.append(float(lv))
                        flat.append(float(rv))
                elif len(raw_list[0]) == 2:
                    nchannels = 2
                    for pair in raw_list:
                        flat.append(float(pair[0]))
                        flat.append(float(pair[1]))
            if not flat:
                def _flatten(obj: Any) -> None:
                    if isinstance(obj, (list, tuple)):
                        for item in obj:
                            _flatten(item)
                    else:
                        flat.append(float(obj))
                _flatten(raw_list)
            pcm = _arr_mod.array(
                "h",
                (int(max(-1.0, min(1.0, v)) * 32767.0) for v in flat),
            ).tobytes()
        buf = io.BytesIO()
        with wave.open(buf, "wb") as wf:
            wf.setnchannels(nchannels)
            wf.setsampwidth(2)
            wf.setframerate(int(sample_rate))
            wf.writeframes(pcm)
        return buf.getvalue()


def _resolve_qwen_tts_speaker(pipe: Any, requested: str) -> str:
    req_v = (requested or "").strip()
    alias_map = {
        "": "Vivian",
        "default": "Vivian",
        "alloy": "Vivian",
        "nova": "Serena",
        "shimmer": "Vivian",
        "echo": "Ryan",
        "onyx": "Uncle_Fu",
        "fable": "Dylan",
    }
    cand = alias_map.get(req_v.lower(), req_v)
    supported = []
    if hasattr(pipe, "get_supported_speakers"):
        try:
            supported = list(pipe.get_supported_speakers() or [])
        except Exception:
            supported = []
    if supported:
        low_map = {str(s).lower(): str(s) for s in supported}
        if cand.lower() in low_map:
            return low_map[cand.lower()]
        if req_v.lower() in _DEFAULT_VOICE_ALIASES:
            return str(supported[0])
        raise HTTPException(status_code=422, detail="所选音色不在该模型的说话人列表中")
    return cand or "Vivian"


@app.post("/v1/audio/speech")
def gen_audio(req: _AudReq) -> Any:
    if MODALITY != "audio":
        raise HTTPException(status_code=400, detail=f"当前服务模态为 {MODALITY}，不支持语音合成")
    raw_fmt = req.response_format
    norm_fmt = "wav" if raw_fmt is None or raw_fmt == "" else raw_fmt.strip().lower()
    want_stream = bool(getattr(req, "stream", False))
    if want_stream:
        if norm_fmt not in {"wav", "pcm"}:
            raise HTTPException(status_code=422, detail="流式音频仅支持 response_format=wav 或 pcm")
        stream_fn = globals().get("_create_audio_streaming_response")
        if callable(stream_fn):
            try:
                return stream_fn(req, norm_fmt)
            except HTTPException:
                raise
            except Exception as exc:
                err_text = f"{type(exc).__name__}: {str(exc)[:400]}"
                print(f"[星穹多模态] 音频流式推理异常：{err_text}", flush=True)
                return JSONResponse(status_code=500, content={"error": {"message": err_text}})
    if norm_fmt != "wav":
        raise HTTPException(status_code=422, detail="该内置音频运行时仅支持 response_format=wav")
    try:
        return _run_on_gpu_thread(_gen_audio_impl, req)
    except HTTPException:
        raise
    except Exception as exc:
        err_text = f"{type(exc).__name__}: {str(exc)[:400]}"
        print(f"[星穹多模态] 音频推理异常：{err_text}", flush=True)
        return JSONResponse(status_code=500, content={"error": {"message": err_text}})


def _gen_audio_impl(req: _AudReq) -> Response:
    global _KOKORO_ZH_PIPELINE
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    with _LOCK:
        pipe, kind = _load_pipeline_locked()
        with _torch_inference_ctx():
            raw_wav = _run_audio_forward_locked(pipe, kind, req, req_steps)
    return Response(content=raw_wav, media_type="audio/wav")


def _run_audio_forward_locked(pipe: Any, kind: str, req: _AudReq, req_steps: Optional[int]) -> bytes:
    global _KOKORO_ZH_PIPELINE
    lora_id = (getattr(req, "lora_id", None) or "").strip() or None
    if lora_id and kind not in {"voxcpm", "omnivoice", "qwen_tts"}:
        raise HTTPException(status_code=422, detail="训练音色只能用于 VoxCPM2、OmniVoice 或 Qwen3-TTS")
    has_ref = bool((getattr(req, "reference_audio_b64", None) or "").strip())
    raw_voice = (getattr(req, "voice", "") or "").strip()
    has_custom_voice = raw_voice.lower() not in _DEFAULT_VOICE_ALIASES
    # 全部廉价参数校验前置到任何模型/适配器显存加载与热切换之前，阻断非法请求引发显存抖动与缓存逐出。
    if kind == "qwen_tts" and lora_id:
        if has_ref:
            raise HTTPException(status_code=422, detail="训练音色不支持参考录音克隆，请省略 reference_audio_b64")
        if has_custom_voice:
            raise HTTPException(status_code=422, detail="训练音色使用固定训练说话人，请省略 voice")
        if req.speed != 1 or req_steps is not None or req.seed is not None:
            raise HTTPException(status_code=422, detail="训练音色不支持调整语速、步数或种子")
        tp = _qwen_trained_pipe(lora_id)
        speakers = list(tp.get_supported_speakers() or []) if hasattr(tp, "get_supported_speakers") else []
        if not speakers:
            raise HTTPException(status_code=422, detail="训练模型里没有说话人信息")
        try:
            wavs, sr = tp.generate_custom_voice(text=req.input, language="Auto", speaker=speakers[0])
        except TypeError:
            wavs, sr = tp.generate_custom_voice(text=req.input, speaker=speakers[0])
        return _pcm_to_wav_bytes(wavs[0] if isinstance(wavs, list) else wavs, int(sr))
    _validate_audio_request(kind, req, req_steps, has_ref, has_custom_voice)
    ref_path = _reference_wav_path(req) if has_ref else None
    if kind == "voxcpm":
        _apply_voxcpm_lora(pipe, lora_id)
    if kind == "omnivoice":
        with _omnivoice_adapter(pipe, lora_id):
            return _run_audio_forward_inner(pipe, kind, req, req_steps, ref_path=ref_path)
    return _run_audio_forward_inner(pipe, kind, req, req_steps, ref_path=ref_path)


def _validate_audio_request(kind: str, req: _AudReq, req_steps: Optional[int], has_ref: bool, has_custom_voice: bool) -> None:
    clone_kinds = globals().get("_AUDIO_CLONE_KINDS") or {"voxcpm", "omnivoice", "chatterbox", "qwen_tts_base", "cosyvoice3", "indextts25", "moss_tts"}
    speed_kinds = globals().get("_AUDIO_SPEED_KINDS") or {"kokoro", "f5_tts", "omnivoice", "indextts25"}
    default_voice_kinds = globals().get("_AUDIO_DEFAULT_VOICE_KINDS") or {"voxcpm", "f5_tts", "chatterbox", "transformers_tts", "qwen_tts_base", "indextts25"}
    steps_kinds = globals().get("_AUDIO_STEPS_KINDS") or {"voxcpm", "modular_minimax_music3", "acestep15"}
    seed_kinds = globals().get("_AUDIO_SEED_KINDS") or {"modular_minimax_music3", "acestep15", "yue2"}
    if has_ref and kind not in clone_kinds:
        raise HTTPException(status_code=422, detail="该模型不支持克隆音色，请使用 VoxCPM2、Qwen3-TTS Base、CosyVoice3、IndexTTS-2.5、MOSS-TTS、OmniVoice 或 Chatterbox")
    if kind not in speed_kinds and req.speed != 1:
        raise HTTPException(status_code=422, detail="该模型不支持调整语速，请省略 speed 或设为 1")
    if kind in default_voice_kinds and has_custom_voice:
        raise HTTPException(status_code=422, detail="该模型使用默认音色，请省略 voice")
    if req_steps is not None and kind not in steps_kinds:
        raise HTTPException(status_code=422, detail="该模型不支持设置推理步数")
    if req.seed is not None and kind not in seed_kinds:
        raise HTTPException(status_code=422, detail="该模型不支持设置随机种子")


def _run_audio_forward_inner(pipe: Any, kind: str, req: _AudReq, req_steps: Optional[int], ref_path: Optional[str] = None) -> bytes:
    global _KOKORO_ZH_PIPELINE, _KOKORO_ZH_FAIL_AT
    ref_text = (req.reference_text or "").strip()
    has_ref = bool(ref_path) or bool((getattr(req, "reference_audio_b64", None) or "").strip())
    has_custom_voice = req.voice.strip().lower() not in _DEFAULT_VOICE_ALIASES
    _validate_audio_request(kind, req, req_steps, has_ref, has_custom_voice)
    if ref_path is None and has_ref:
        ref_path = _reference_wav_path(req)
    if kind == "acestep15_xl_turbo_diffusers" and callable(globals().get("_run_acestep_diffusers_infer")):
        return _run_acestep_diffusers_infer(pipe, req, req_steps)
    l4_audio_fn = globals().get("_run_l4_audio_flagship_inner")
    if callable(l4_audio_fn):
        l4_out = l4_audio_fn(pipe, kind, req, req_steps, ref_path, ref_text)
        if l4_out is not None:
            return l4_out
    flagship_fn = globals().get("_run_audio_flagship_inner")
    if callable(flagship_fn):
        flagship_out = flagship_fn(pipe, kind, req, req_steps, ref_path, ref_text)
        if flagship_out is not None:
            return flagship_out
    if kind == "voxcpm":
        if ref_path:
            vkw: Dict[str, Any] = {
                "text": req.input,
                "reference_wav_path": ref_path,
                "cfg_value": 2.0,
                "inference_timesteps": max(1, int(req_steps)) if req_steps is not None else 10,
            }
            if ref_text:
                # 官方「极致克隆」：参考录音 + 对应文字，并把同一段录音同时作为 reference 获得最高相似度
                vkw["prompt_wav_path"] = ref_path
                vkw["prompt_text"] = ref_text
            wav_arr = pipe.generate(**_require_clone_kwargs(pipe.generate, vkw, ["reference_wav_path", "prompt_wav_path"], "VoxCPM"))
            sr = getattr(getattr(pipe, "tts_model", None), "sample_rate", 48000)
            return _pcm_to_wav_bytes(wav_arr, int(sr))
        try:
            wav_arr = pipe.generate(
                text=req.input,
                cfg_value=2.0,
                inference_timesteps=max(1, int(req_steps)) if req_steps is not None else 10,
            )
        except TypeError as exc:
            err_l = str(exc).lower()
            if any(k in err_l for k in ("cfg_value", "inference_timesteps", "unexpected keyword")):
                wav_arr = pipe.generate(text=req.input)
            else:
                raise
        sr = getattr(getattr(pipe, "tts_model", None), "sample_rate", 48000)
        return _pcm_to_wav_bytes(wav_arr, int(sr))
    if kind == "qwen_tts":
        repo_short = (globals().get("MODEL_ID") or "").lower().rsplit("/", 1)[-1]
        if "voicedesign" in repo_short:
            raw_voice = (req.voice or "").strip()
            voice_desc = (
                "自然温暖清晰的标准播音人声"
                if raw_voice.lower() in _DEFAULT_VOICE_ALIASES
                else raw_voice
            )
            try:
                wavs, sr = pipe.generate_voice_design(
                    text=req.input,
                    instruct=voice_desc,
                    language="Auto",
                )
            except TypeError as exc:
                if "language" in str(exc) or "unexpected keyword" in str(exc).lower():
                    wavs, sr = pipe.generate_voice_design(text=req.input, instruct=voice_desc)
                else:
                    raise
            return _pcm_to_wav_bytes(wavs[0] if isinstance(wavs, list) else wavs, int(sr))
        spk = _resolve_qwen_tts_speaker(pipe, req.voice)
        try:
            wavs, sr = pipe.generate_custom_voice(text=req.input, language="Auto", speaker=spk)
        except TypeError as exc:
            if "language" in str(exc) or "unexpected keyword" in str(exc).lower():
                wavs, sr = pipe.generate_custom_voice(text=req.input, speaker=spk)
            else:
                raise
        return _pcm_to_wav_bytes(wavs[0] if isinstance(wavs, list) else wavs, int(sr))
    if kind == "omnivoice":
        gen_kw: Dict[str, Any] = {"text": req.input, "speed": req.speed}
        raw_voice = (req.voice or "").strip()
        if raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES:
            gen_kw["instruct"] = raw_voice
        if ref_path:
            gen_kw["ref_audio"] = ref_path
            if ref_text:
                gen_kw["ref_text"] = ref_text  # 不填时 OmniVoice 会自动转写参考录音
            call_kw = _require_clone_kwargs(pipe.generate, gen_kw, ["ref_audio"], "OmniVoice")
        else:
            call_kw = _filter_kwargs_for_callable(pipe.generate, gen_kw)
        wavs = pipe.generate(**call_kw)
        first_wav = wavs[0] if isinstance(wavs, (list, tuple)) and wavs else wavs
        sr = int(getattr(pipe, "sample_rate", None) or getattr(pipe, "sampling_rate", None) or 24000)
        return _pcm_to_wav_bytes(first_wav, sr)
    if kind == "chatterbox":
        lang = "zh" if _CJK_RE.search(req.input) else "en"
        if ref_path:
            ckw = _require_clone_kwargs(pipe.generate, {"language_id": lang, "audio_prompt_path": ref_path}, ["audio_prompt_path"], "Chatterbox")
            wav_arr = pipe.generate(req.input, **ckw)
        else:
            try:
                wav_arr = pipe.generate(req.input, language_id=lang)
            except TypeError:
                wav_arr = pipe.generate(req.input)
        if hasattr(wav_arr, "squeeze"):
            wav_arr = wav_arr.squeeze(0)
        sr = int(getattr(pipe, "sr", None) or getattr(pipe, "sample_rate", None) or 24000)
        return _pcm_to_wav_bytes(wav_arr, sr)
    if kind == "f5_tts":
        import importlib.resources as ilr

        ref_rel = (
            "infer/examples/basic/basic_ref_zh.wav"
            if _CJK_RE.search(req.input)
            else "infer/examples/basic/basic_ref_en.wav"
        )
        ref_wav = str(ilr.files("f5_tts").joinpath(ref_rel))
        infer_kw = _filter_kwargs_for_callable(
            pipe.infer,
            {
                "ref_file": ref_wav,
                "ref_text": "",
                "gen_text": req.input,
                "speed": req.speed,
            },
        )
        infer_out = pipe.infer(**infer_kw)
        wav_arr = infer_out[0] if isinstance(infer_out, (list, tuple)) else infer_out
        sr = int(infer_out[1]) if isinstance(infer_out, (list, tuple)) and len(infer_out) >= 2 else 24000
        return _pcm_to_wav_bytes(wav_arr, sr)
    if kind == "modular_minimax_music3":
        raw_voice = (req.voice or "").strip()
        music_prompt = (
            raw_voice
            if raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES
            else "流行现代编曲，温暖清澈人声，节奏明快，高保真立体声母带"
        )
        raw_text = (req.input or "").strip()
        if _LYRICS_TAG_RE.search(raw_text):
            lyrics_text = raw_text
        else:
            lyrics_text = f"[verse]\n{raw_text}"
        raw_dur = getattr(req, "audio_duration", None) or getattr(req, "duration", None)
        eff_dur = max(5.0, min(240.0, float(raw_dur))) if raw_dur is not None else 30.0
        music_kw: Dict[str, Any] = {
            "prompt": music_prompt,
            "lyrics": lyrics_text,
            "audio_duration": eff_dur,
            "output": "audios",
        }
        if req_steps is not None:
            music_kw["num_inference_steps"] = max(1, int(req_steps))
        aud_gen = _build_torch_generator(req.seed)
        if aud_gen is not None:
            music_kw["generator"] = aud_gen
        out = pipe(**music_kw)
        aud_list = out["audios"] if isinstance(out, dict) else (getattr(out, "audios", None) or out)
        if isinstance(aud_list, (list, tuple)):
            if not aud_list:
                raise HTTPException(status_code=502, detail="MiniMax-Music3 未生成任何有效音频采样")
            aud_item = aud_list[0]
        else:
            aud_item = aud_list
        if aud_item is None or (hasattr(aud_item, "size") and getattr(aud_item, "size") == 0):
            raise HTTPException(status_code=502, detail="MiniMax-Music3 未生成任何有效音频采样")
        if hasattr(aud_item, "detach"):
            aud_item = aud_item.detach().float().cpu().numpy()
        # MiniMaxMusic3ModularPipeline 返回 (1, 2, N) 三维批量张量，先剥离 batch 维再交由 _pcm_to_wav_bytes 保持真立体声
        while hasattr(aud_item, "ndim") and aud_item.ndim > 2:
            aud_item = aud_item[0]
        if hasattr(aud_item, "ndim") and aud_item.ndim == 2 and aud_item.shape[0] <= 4 and aud_item.shape[1] > aud_item.shape[0]:
            aud_item = aud_item.T
        sr = int(getattr(pipe, "sampling_rate", None) or getattr(pipe, "sample_rate", None) or 44100)
        return _pcm_to_wav_bytes(aud_item, sr)
    if kind == "kokoro":
        import numpy as np

        active_pipe = pipe
        requested_voice = req.voice.strip().lower()
        default_voice = requested_voice in _DEFAULT_VOICE_ALIASES
        voice_name = "af_heart" if default_voice else requested_voice
        if not default_voice:
            speakers = voice_name.split(",")
            voices_dir = Path(MODEL_DIR) / "voices"
            if any(not re.fullmatch(r"[a-z]{2}_[a-z0-9]+", speaker) for speaker in speakers):
                raise HTTPException(status_code=422, detail="Kokoro 需要音色标识，例如 zf_xiaobei 或 af_heart")
            if voices_dir.is_dir() and any(not (voices_dir / (speaker + ".pt")).is_file() for speaker in speakers):
                raise HTTPException(status_code=422, detail="该 Kokoro 模型没有所选音色")
        if _CJK_RE.search(req.input):
            now_mono = time.monotonic() if "time" in globals() else 0.0
            fail_at = float(globals().get("_KOKORO_ZH_FAIL_AT") or 0.0)
            if _KOKORO_ZH_PIPELINE is None and (fail_at <= 0.0 or (now_mono - fail_at) >= 60.0):
                try:
                    from kokoro import KPipeline
                    try:
                        # 复用英文管线已加载的 KModel，避免中文管线再从 HF Hub 下载一份权重。
                        shared_model = getattr(_PIPELINE, "model", None)
                        if shared_model is not None:
                            _KOKORO_ZH_PIPELINE = KPipeline(lang_code="z", repo_id=MODEL_ID, model=shared_model)
                        else:
                            _KOKORO_ZH_PIPELINE = KPipeline(lang_code="z", repo_id=MODEL_ID)
                    except TypeError:
                        _KOKORO_ZH_PIPELINE = KPipeline(lang_code="z")
                    _KOKORO_ZH_FAIL_AT = 0.0
                except BaseException as _zh_exc:
                    if isinstance(_zh_exc, KeyboardInterrupt):
                        raise
                    print(f"[星穹多模态] Kokoro 中文管线初始化异常（60秒后允许重试），暂回退默认管线：{type(_zh_exc).__name__}: {_zh_exc}", flush=True)
                    _KOKORO_ZH_PIPELINE = None
                    _KOKORO_ZH_FAIL_AT = now_mono or 1.0
            if _KOKORO_ZH_PIPELINE:
                active_pipe = _KOKORO_ZH_PIPELINE
                if default_voice:
                    voice_name = "zf_xiaobei"
        chunks = []
        for _gs, _ps, audio_seg in active_pipe(req.input, voice=voice_name, speed=req.speed):
            if audio_seg is None:
                continue
            if hasattr(audio_seg, "detach"):
                audio_seg = audio_seg.detach().cpu().numpy()
            arr_seg = np.asarray(audio_seg, dtype=np.float32).reshape(-1)
            if arr_seg.size > 0:
                chunks.append(arr_seg)
        if not chunks:
            raise HTTPException(status_code=502, detail="Kokoro 未生成任何音频采样，请检查朗读文本和音色后重试")
        return _pcm_to_wav_bytes(np.concatenate(chunks), 24000)
    out = pipe(req.input)
    if not isinstance(out, dict) or out.get("audio") is None:
        raise HTTPException(status_code=502, detail="语音合成模型返回了无效音频结构")
    return _pcm_to_wav_bytes(out["audio"], int(out.get("sampling_rate") or 24000))


def _eager_preload_worker() -> None:
    global _GPU_THREAD_ID, _LOAD_ERROR
    _GPU_THREAD_ID = threading.get_ident()
    try:
        with _LOCK:
            _load_pipeline_locked()
    except BaseException as exc:
        if isinstance(exc, KeyboardInterrupt):
            raise
        if not _LOAD_ERROR:
            _LOAD_ERROR = f"{type(exc).__name__}: {exc}"
        print(f"[星穹多模态] 预加载线程捕获致命异常（含 SystemExit 防永久 503 僵死）：{_LOAD_ERROR}", flush=True)
        traceback.print_exc()
        try:
            sys.stdout.flush()
            sys.stderr.flush()
        except Exception:
            pass
        # 延迟 2 秒确保错误日志刷盘并让探针看到具体失败，再非零退出触发后台巡检翻为 failed
        time.sleep(2.0)
        os._exit(1)


def _start_eager_preload() -> Any:
    # 通过全局单常驻线程执行器异步提交预加载：既不阻塞 uvicorn 监听 /health，又保证加载线程常驻不销毁 cuBLAS 上下文
    return _GPU_EXECUTOR.submit(_eager_preload_worker)


if __name__ == "__main__":
    print(f"[星穹多模态] 正在 127.0.0.1:{SERVER_PORT} 启动 {MODALITY} 推理服务（模型 {MODEL_ID}，eager={EAGER_LOAD}）...", flush=True)
    if EAGER_LOAD:
        _start_eager_preload()
    uvicorn.run(app, host="127.0.0.1", port=SERVER_PORT, log_level="info")
