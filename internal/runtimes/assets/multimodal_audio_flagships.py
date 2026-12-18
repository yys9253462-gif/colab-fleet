# 2026 前沿语音克隆、方言指令合成、长篇韵律与开源 AI 音乐模型运行时适配层。
# 本文件在构建期拼装于 multimodal_server.py 之前，复用核心工具与锁语义；绝不硬编码开启远端代码执行标志。

_AUDIO_CLONE_KINDS = frozenset({"voxcpm", "omnivoice", "chatterbox", "qwen_tts_base", "cosyvoice3", "indextts25", "moss_tts"})
_AUDIO_SPEED_KINDS = frozenset({"kokoro", "f5_tts", "omnivoice", "indextts25"})
_AUDIO_DEFAULT_VOICE_KINDS = frozenset({"voxcpm", "f5_tts", "chatterbox", "transformers_tts", "qwen_tts_base", "indextts25"})
_AUDIO_STEPS_KINDS = frozenset({"voxcpm", "modular_minimax_music3", "acestep15"})
_AUDIO_SEED_KINDS = frozenset({"modular_minimax_music3", "acestep15", "yue2"})
_AUDIO_MUSIC_KINDS = frozenset({"modular_minimax_music3", "acestep15", "yue2"})
_AUDIO_REQUIRED_REF_KINDS = frozenset({"qwen_tts_base", "cosyvoice3", "indextts25"})

_ACESTEP_LLM_HANDLER: Any = None
_ACESTEP_META: Dict[str, Any] = {}


def _is_qwen_tts_base_repo(model_id: str) -> bool:
    low = (model_id or "").lower()
    return ("qwen3-tts" in low or "qwen_tts" in low or "qwen-tts" in low) and "base" in low


def _detect_audio_flagship_kind(pipeline_hint: str, model_id: str) -> str:
    hint = (pipeline_hint or "").strip().lower()
    low = (model_id or "").strip().lower()
    if hint in {"cosyvoice3", "indextts25", "moss_tts", "acestep15", "yue2", "drama3_sglang_omni"}:
        return hint
    if "cosyvoice3" in low or "fun-cosyvoice" in low:
        return "cosyvoice3"
    if "indextts-2.5" in low or "indextts2.5" in low or "indextts-2_5" in low:
        return "indextts25"
    if "moss-tts" in low:
        return "moss_tts"
    if "ace-step" in low or "acestep" in low:
        return "acestep15"
    if "yue2" in low:
        return "yue2"
    if "drama-3" in low:
        return "drama3_sglang_omni"
    return ""


def _resolve_repo_root(env_key: str, default_name: str) -> Optional[Path]:
    candidates = []
    env_val = (os.environ.get(env_key) or "").strip()
    if env_val:
        candidates.append(Path(env_val))
    candidates.extend([
        Path("/opt/nexus-repos") / default_name,
        Path.home() / ".local" / "opt" / "nexus-repos" / default_name,
    ])
    for cand in candidates:
        if cand.is_dir():
            return cand
    return None


def _ensure_sys_path(paths: List[Path]) -> None:
    for p in paths:
        s = str(p)
        if p.is_dir() and s not in sys.path:
            sys.path.insert(0, s)


def _load_audio_flagship_locked(flagship_kind: str) -> Tuple[Any, str]:
    global _ACESTEP_LLM_HANDLER, _ACESTEP_META
    import torch

    cuda = bool(torch.cuda.is_available())
    device = "cuda" if cuda else "cpu"
    dtype = _pick_torch_dtype()

    if flagship_kind == "drama3_sglang_omni":
        raise RuntimeError("Fish Audio Drama 3 须由启动器经 SGLang Omni（sgl-omni serve）直接拉起，不支持回退至内置 Python 服务端")

    if flagship_kind == "cosyvoice3":
        repo_root = _resolve_repo_root("NEXUS_COSYVOICE_DIR", "CosyVoice")
        if repo_root is not None:
            _ensure_sys_path([repo_root / "third_party" / "Matcha-TTS", repo_root])
        from cosyvoice.cli.cosyvoice import AutoModel as CosyAutoModel

        pipe = CosyAutoModel(model_dir=MODEL_DIR)
        return pipe, "cosyvoice3"

    if flagship_kind == "indextts25":
        repo_root = _resolve_repo_root("NEXUS_INDEXTTS_DIR", "index-tts")
        if repo_root is not None:
            _ensure_sys_path([repo_root])
        from indextts.infer_v2_5 import IndexTTS2

        cfg_path = Path(MODEL_DIR) / "config.yaml"
        if not cfg_path.is_file():
            raise RuntimeError(f"未在 {MODEL_DIR} 找到 IndexTTS-2.5 配置文件 config.yaml")
        use_bf16 = bool(cuda and dtype == torch.bfloat16)
        try:
            pipe = IndexTTS2(cfg_path=str(cfg_path), model_dir=MODEL_DIR, use_bf16=use_bf16)
        except TypeError:
            pipe = IndexTTS2(cfg_path=str(cfg_path), model_dir=MODEL_DIR)
        return pipe, "indextts25"

    if flagship_kind == "moss_tts":
        # 按 OpenMOSS 官方 README 关闭异常的 cuDNN SDPA 后端，保留 Flash/MemEfficient/Math 回退。
        if cuda and hasattr(torch.backends, "cuda"):
            for fn_name, flag in (
                ("enable_cudnn_sdp", False),
                ("enable_flash_sdp", True),
                ("enable_mem_efficient_sdp", True),
                ("enable_math_sdp", True),
            ):
                fn = getattr(torch.backends.cuda, fn_name, None)
                if callable(fn):
                    try:
                        fn(flag)
                    except Exception:
                        pass
        from transformers import AutoModel, AutoProcessor

        attn_impl = "sdpa" if cuda else "eager"
        if cuda:
            try:
                import importlib.util
                major, _minor = torch.cuda.get_device_capability(0)
                if major >= 8 and importlib.util.find_spec("flash_attn") is not None and dtype in (torch.float16, torch.bfloat16):
                    attn_impl = "flash_attention_2"
            except Exception:
                attn_impl = "sdpa"
        # 严格透传控制面授权开关 TRUST_REMOTE_CODE，绝不硬编码开启。
        processor = AutoProcessor.from_pretrained(MODEL_DIR, trust_remote_code=TRUST_REMOTE_CODE)
        if hasattr(processor, "audio_tokenizer") and processor.audio_tokenizer is not None:
            processor.audio_tokenizer = processor.audio_tokenizer.to(device)
        try:
            model = AutoModel.from_pretrained(
                MODEL_DIR,
                trust_remote_code=TRUST_REMOTE_CODE,
                attn_implementation=attn_impl,
                dtype=dtype,
            )
        except TypeError:
            model = AutoModel.from_pretrained(
                MODEL_DIR,
                trust_remote_code=TRUST_REMOTE_CODE,
                torch_dtype=dtype,
            )
        model = model.to(device)
        model.eval()
        return {"model": model, "processor": processor, "device": device}, "moss_tts"

    if flagship_kind == "acestep15":
        repo_root = _resolve_repo_root("NEXUS_ACESTEP_DIR", "ACE-Step-1.5")
        if repo_root is not None:
            _ensure_sys_path([repo_root])
        from acestep.handler import AceStepHandler
        from acestep.llm_inference import LLMHandler

        dit_dir_name = "acestep-v15-turbo"
        if not (Path(MODEL_DIR) / dit_dir_name).is_dir():
            dit_dir_name = ""
        dit_handler = AceStepHandler()
        dit_handler.initialize_service(
            project_root=MODEL_DIR,
            config_path=dit_dir_name or MODEL_DIR,
            device=device,
        )
        llm_handler = None
        lm_path = Path(MODEL_DIR) / "acestep-5Hz-lm-1.7B"
        if lm_path.is_dir():
            try:
                cand_lm = LLMHandler()
                cand_lm.initialize(
                    checkpoint_dir=MODEL_DIR,
                    lm_model_path="acestep-5Hz-lm-1.7B",
                    backend="pt",
                    device=device,
                )
                llm_handler = cand_lm
            except Exception as lm_exc:
                print(f"[星穹多模态] 警告：ACE-Step 1.5 5Hz 规划语言模型初始化失败，降级为纯 DiT 生成：{type(lm_exc).__name__}: {lm_exc}", flush=True)
                llm_handler = None
        _ACESTEP_LLM_HANDLER = llm_handler
        _ACESTEP_META = {"device": device, "model_dir": MODEL_DIR}
        return {"dit": dit_handler, "llm": llm_handler}, "acestep15"

    if flagship_kind == "yue2":
        repo_root = _resolve_repo_root("NEXUS_YUE2_DIR", "YuE")
        if repo_root is not None:
            _ensure_sys_path([repo_root / "src", repo_root])
        from yue2 import YuE2Pipeline

        pipe = YuE2Pipeline.from_pretrained(MODEL_DIR, device=device)
        return pipe, "yue2"

    raise RuntimeError(f"未知的前沿音频模型类型：{flagship_kind}")


def _extract_music_prompt_and_lyrics(req: Any, default_prompt: str) -> Tuple[str, str]:
    raw_voice = (getattr(req, "voice", "") or "").strip()
    music_prompt = (
        raw_voice
        if raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES
        else default_prompt
    )
    raw_text = (getattr(req, "input", "") or "").strip()
    if _LYRICS_TAG_RE.search(raw_text):
        lyrics_text = raw_text
    else:
        lyrics_text = f"[verse]\n{raw_text}"
    return music_prompt, lyrics_text


def _concat_wav_chunks(chunks: List[Any], np_mod: Any) -> Any:
    flat_chunks = []
    for seg in chunks:
        if seg is None:
            continue
        if hasattr(seg, "detach"):
            seg = seg.detach().float().cpu().numpy()
        arr = np_mod.asarray(seg, dtype=np_mod.float32)
        if hasattr(arr, "ndim") and arr.ndim == 2 and arr.shape[0] <= 4 and arr.shape[1] > arr.shape[0]:
            arr = arr.T
        elif hasattr(arr, "ndim") and arr.ndim == 2 and arr.shape[0] == 1:
            arr = arr[0]
        if getattr(arr, "size", 0) > 0:
            flat_chunks.append(arr)
    if not flat_chunks:
        return None
    if len(flat_chunks) == 1:
        return flat_chunks[0]
    return np_mod.concatenate(flat_chunks, axis=0)


def _run_qwen_tts_base_clone(pipe: Any, req: Any, ref_path: Optional[str], ref_text: str) -> bytes:
    if not ref_path:
        raise HTTPException(status_code=422, detail="Qwen3-TTS Base 克隆模型需要参考录音，请先在「我的音色」上传 3～15 秒 WAV 录音")
    clone_kw: Dict[str, Any] = {
        "text": req.input,
        "language": "Auto",
        "ref_audio": ref_path,
    }
    if ref_text:
        clone_kw["ref_text"] = ref_text
    else:
        clone_kw["x_vector_only_mode"] = True
    filtered = _require_clone_kwargs(pipe.generate_voice_clone, clone_kw, ["ref_audio"], "Qwen3-TTS Base")
    wavs, sr = pipe.generate_voice_clone(**filtered)
    return _pcm_to_wav_bytes(wavs[0] if isinstance(wavs, (list, tuple)) else wavs, int(sr))


def _run_audio_flagship_inner(
    pipe: Any,
    kind: str,
    req: Any,
    req_steps: Optional[int],
    ref_path: Optional[str],
    ref_text: str,
) -> Optional[bytes]:
    if kind == "qwen_tts_base":
        return _run_qwen_tts_base_clone(pipe, req, ref_path, ref_text)

    if kind == "cosyvoice3":
        if not ref_path:
            raise HTTPException(status_code=422, detail="CosyVoice3 需要参考录音，请先在「我的音色」上传 3～15 秒 WAV 录音")
        import numpy as np

        raw_voice = (getattr(req, "voice", "") or "").strip()
        has_instruct = bool(raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES)
        if has_instruct and hasattr(pipe, "inference_instruct2"):
            prompt_ins = f"You are a helpful assistant. {raw_voice}<|endofprompt|>"
            gen = pipe.inference_instruct2(req.input, prompt_ins, ref_path, stream=False)
        elif ref_text:
            prompt_txt = f"You are a helpful assistant.<|endofprompt|>{ref_text}"
            gen = pipe.inference_zero_shot(req.input, prompt_txt, ref_path, stream=False)
        else:
            cross_txt = f"You are a helpful assistant.<|endofprompt|>{req.input}"
            gen = pipe.inference_cross_lingual(cross_txt, ref_path, stream=False)
        segments = []
        for item in gen:
            speech = item.get("tts_speech") if isinstance(item, dict) else item
            if speech is not None:
                segments.append(speech)
        merged = _concat_wav_chunks(segments, np)
        if merged is None:
            raise HTTPException(status_code=502, detail="CosyVoice3 未生成任何有效音频采样，请检查参考录音和输入文本")
        sr = int(getattr(pipe, "sample_rate", None) or 24000)
        return _pcm_to_wav_bytes(merged, sr)

    if kind == "indextts25":
        if not ref_path:
            raise HTTPException(status_code=422, detail="IndexTTS-2.5 需要参考录音，请先在「我的音色」上传 3～15 秒 WAV 录音")
        lang = "ZH" if _CJK_RE.search(req.input) else "EN"
        with tempfile.NamedTemporaryFile(suffix=".wav", delete=False) as tf:
            out_wav = tf.name
        try:
            infer_kw: Dict[str, Any] = {
                "spk_audio_prompt": ref_path,
                "text": req.input,
                "lang": lang,
                "output_path": out_wav,
            }
            if req.speed != 1.0:
                infer_kw["duration_factor"] = round(max(0.25, min(4.0, 1.0 / float(req.speed))), 3)
            pipe.infer(**_filter_kwargs_for_callable(pipe.infer, infer_kw))
            data = Path(out_wav).read_bytes()
            if len(data) < 44:
                raise HTTPException(status_code=502, detail="IndexTTS-2.5 未写出有效 WAV 文件")
            return data
        finally:
            Path(out_wav).unlink(missing_ok=True)

    if kind == "moss_tts":
        import torch

        model = pipe["model"]
        processor = pipe["processor"]
        device = pipe["device"]
        msg_kw: Dict[str, Any] = {"text": req.input}
        if ref_path:
            msg_kw["reference"] = [ref_path]
        raw_voice = (getattr(req, "voice", "") or "").strip()
        if raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES and len(raw_voice) <= 32:
            msg_kw["language"] = raw_voice
        conv = [[processor.build_user_message(**_filter_kwargs_for_callable(processor.build_user_message, msg_kw))]]
        batch = processor(conv, mode="generation")
        gen_kw = {
            "input_ids": batch["input_ids"].to(device),
            "attention_mask": batch["attention_mask"].to(device),
            "max_new_tokens": 4096,
        }
        with torch.no_grad():
            outputs = model.generate(**gen_kw)
        decoded = list(processor.decode(outputs))
        if not decoded or not getattr(decoded[0], "audio_codes_list", None):
            raise HTTPException(status_code=502, detail="MOSS-TTS 未返回有效音频采样")
        audio_tensor = decoded[0].audio_codes_list[0]
        if hasattr(audio_tensor, "detach"):
            audio_tensor = audio_tensor.detach().cpu().float().numpy()
        sr = int(getattr(getattr(processor, "model_config", None), "sampling_rate", None) or 24000)
        return _pcm_to_wav_bytes(audio_tensor, sr)

    if kind == "acestep15":
        from acestep.inference import GenerationConfig, GenerationParams, generate_music

        music_prompt, lyrics_text = _extract_music_prompt_and_lyrics(
            req, "warm modern pop arrangement, clear vocals, clean stereo master"
        )
        p_kw: Dict[str, Any] = {
            "caption": music_prompt,
            "lyrics": lyrics_text,
            "duration": 30.0,
            "inference_steps": max(1, int(req_steps)) if req_steps is not None else 8,
            "seed": int(req.seed) if req.seed is not None else -1,
        }
        cfg_kw: Dict[str, Any] = {
            "batch_size": 1,
            "audio_format": "wav",
            "use_random_seed": req.seed is None,
        }
        if req.seed is not None:
            cfg_kw["seeds"] = [int(req.seed)]
        params = GenerationParams(**_filter_kwargs_for_callable(GenerationParams, p_kw))
        cfg = GenerationConfig(**_filter_kwargs_for_callable(GenerationConfig, cfg_kw))
        dit_h = pipe["dit"]
        llm_h = pipe.get("llm")
        with tempfile.TemporaryDirectory(prefix="nexus_ace_") as tmpdir:
            res = generate_music(dit_h, llm_h, params, cfg, save_dir=tmpdir)
            if not getattr(res, "success", False) or not getattr(res, "audios", None):
                err_detail = getattr(res, "error", None) or "ACE-Step 1.5 生成失败"
                raise HTTPException(status_code=502, detail=str(err_detail)[:300])
            first_path = res.audios[0].get("path") if isinstance(res.audios[0], dict) else None
            if not first_path or not Path(first_path).is_file():
                raise HTTPException(status_code=502, detail="ACE-Step 1.5 未输出音频文件")
            return Path(first_path).read_bytes()

    if kind == "yue2":
        music_prompt, lyrics_text = _extract_music_prompt_and_lyrics(
            req, "Mandarin or English warm pop ballad, expressive vocals, piano and strings, 92 BPM"
        )
        yue_kw: Dict[str, Any] = {
            "style": music_prompt,
            "lyrics": lyrics_text,
            "cot": "full",
        }
        if req.seed is not None:
            yue_kw["seed"] = int(req.seed)
        song = pipe(**yue_kw)
        audio = getattr(song, "audio", None)
        sr = int(getattr(song, "sample_rate", None) or 48000)
        if audio is None:
            raise HTTPException(status_code=502, detail="YuE2 未生成任何音频采样")
        return _pcm_to_wav_bytes(audio, sr)

    return None
