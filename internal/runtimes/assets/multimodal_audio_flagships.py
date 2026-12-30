# 2026 前沿语音克隆、方言指令合成、长篇韵律与开源 AI 音乐模型运行时适配层。
# 本文件在构建期拼装于 multimodal_server.py 之前，复用核心工具与锁语义；绝不硬编码开启远端代码执行标志。

_AUDIO_CLONE_KINDS = frozenset({"voxcpm", "omnivoice", "chatterbox", "qwen_tts_base", "cosyvoice3", "indextts25", "moss_tts"})
_AUDIO_SPEED_KINDS = frozenset({"kokoro", "f5_tts", "omnivoice", "indextts25"})
_AUDIO_DEFAULT_VOICE_KINDS = frozenset({"voxcpm", "f5_tts", "chatterbox", "transformers_tts", "qwen_tts_base", "indextts25"})
_AUDIO_STEPS_KINDS = frozenset({"voxcpm", "modular_minimax_music3", "acestep15", "acestep15_xl_turbo_diffusers"})
_AUDIO_SEED_KINDS = frozenset({"modular_minimax_music3", "acestep15", "acestep15_xl_turbo_diffusers", "yue2"})
_AUDIO_MUSIC_KINDS = frozenset({"modular_minimax_music3", "acestep15", "acestep15_xl_turbo_diffusers", "yue2"})
_AUDIO_REQUIRED_REF_KINDS = frozenset({"qwen_tts_base", "cosyvoice3", "indextts25"})
_MOSS_LANG_CODES = frozenset({
    "auto", "zh", "zh-cn", "zh-tw", "zh-hk", "en", "en-us", "en-gb", "ja", "ko", "fr", "de", "es", "it",
    "pt", "ru", "ar", "yue", "vi", "th", "id", "chinese", "english", "japanese", "korean", "cantonese", "french", "german", "spanish",
})

def _is_qwen_tts_base_repo(model_id: str) -> bool:
    repo = (model_id or "").lower().rsplit("/", 1)[-1]
    return bool(("qwen3-tts" in repo or "qwen_tts" in repo or "qwen-tts" in repo) and re.search(r"(?:^|[-_.])base(?:$|[-_.])", repo))

def _detect_audio_flagship_kind(pipeline_hint: str, model_id: str) -> str:
    hint, low = (pipeline_hint or "").strip().lower(), (model_id or "").strip().lower()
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
    env_val = (os.environ.get(env_key) or "").strip()
    candidates = ([Path(env_val)] if env_val else []) + [
        Path("/opt/nexus-repos") / default_name,
        Path.home() / ".local" / "opt" / "nexus-repos" / default_name,
    ]
    for cand in candidates:
        if cand.is_dir():
            return cand
    return None

def _ensure_sys_path(paths: List[Path]) -> None:
    for p in paths:
        s = str(p)
        if p.is_dir() and s not in sys.path:
            sys.path.insert(0, s)

def _load_moss_tts_processor(model_dir: str, trust_remote_code: bool) -> Any:
    """兼容 transformers>=5.x 的 AutoProcessor 向 MossTTSDelayProcessor.from_pretrained 透传 revision=None 导致 ProcessorMixin.__init__ 报 Unexpected keyword argument 的上游缺陷。"""
    from transformers import AutoConfig, AutoModel, AutoProcessor, AutoTokenizer

    try:
        return AutoProcessor.from_pretrained(model_dir, trust_remote_code=trust_remote_code)
    except TypeError as exc:
        if "unexpected keyword" not in str(exc).lower() or not trust_remote_code:
            raise
        cfg_file = Path(model_dir) / "processor_config.json"
        if not cfg_file.is_file():
            raise
        proc_doc = json.loads(cfg_file.read_text(encoding="utf-8"))
        auto_map = proc_doc.get("auto_map") if isinstance(proc_doc, dict) else None
        class_ref = auto_map.get("AutoProcessor") if isinstance(auto_map, dict) else None
        if not isinstance(class_ref, str) or not class_ref.strip():
            raise
        from transformers.dynamic_module_utils import get_class_from_dynamic_module

        proc_cls = get_class_from_dynamic_module(class_ref.strip(), model_dir)
        try:
            return proc_cls.from_pretrained(model_dir, trust_remote_code=trust_remote_code)
        except TypeError as exc2:
            if "unexpected keyword" not in str(exc2).lower():
                raise
            codec_path = proc_doc.get("audio_tokenizer_name_or_path")
            if not codec_path and isinstance(proc_doc.get("audio_tokenizer"), dict):
                codec_path = proc_doc["audio_tokenizer"].get("audio_tokenizer_name_or_path")
            codec_path = codec_path or "OpenMOSS-Team/MOSS-Audio-Tokenizer"
            model_cfg = AutoConfig.from_pretrained(model_dir, trust_remote_code=trust_remote_code)
            tok = AutoTokenizer.from_pretrained(model_dir, trust_remote_code=trust_remote_code)
            codec = AutoModel.from_pretrained(codec_path, trust_remote_code=trust_remote_code)
            return proc_cls(tokenizer=tok, audio_tokenizer=codec, model_config=model_cfg)


def _load_audio_flagship_locked(flagship_kind: str) -> Tuple[Any, str]:
    import torch

    cuda = bool(torch.cuda.is_available())
    device, dtype = ("cuda" if cuda else "cpu"), _pick_torch_dtype()

    if flagship_kind == "drama3_sglang_omni":
        raise RuntimeError("Fish Audio Drama 3 须由启动器经 SGLang Omni（sgl-omni serve）直接拉起，不支持回退至内置 Python 服务端")

    if flagship_kind == "cosyvoice3":
        repo_root = _resolve_repo_root("NEXUS_COSYVOICE_DIR", "CosyVoice")
        if repo_root is not None:
            _ensure_sys_path([repo_root / "third_party" / "Matcha-TTS", repo_root])
        from cosyvoice.cli.cosyvoice import AutoModel as CosyAutoModel
        if cuda:
            try:
                return CosyAutoModel(model_dir=MODEL_DIR, fp16=True), "cosyvoice3"
            except TypeError:
                pass
        return CosyAutoModel(model_dir=MODEL_DIR), "cosyvoice3"

    if flagship_kind == "indextts25":
        repo_root = _resolve_repo_root("NEXUS_INDEXTTS_DIR", "index-tts")
        if repo_root is not None:
            _ensure_sys_path([repo_root])
        from indextts.infer_v2_5 import IndexTTS2
        cfg_path = Path(MODEL_DIR) / "config.yaml"
        if not cfg_path.is_file():
            raise RuntimeError(f"未在 {MODEL_DIR} 找到 IndexTTS-2.5 配置文件 config.yaml")
        use_bf16 = bool(cuda and dtype == torch.bfloat16)
        use_fp16 = bool(cuda and dtype == torch.float16)
        idx_kw: Dict[str, Any] = {"cfg_path": str(cfg_path), "model_dir": MODEL_DIR}
        if use_fp16:
            # T4 等算力 < sm_80 显卡不支持 BF16，优先启用 use_fp16=True 避免退化 FP32 造成显存暴涨。
            idx_kw["use_fp16"] = True
        else:
            idx_kw["use_bf16"] = use_bf16
        try:
            pipe = IndexTTS2(**idx_kw)
        except TypeError as exc:
            if any(k in str(exc).lower() for k in ("use_fp16", "use_bf16", "unexpected keyword")):
                try:
                    pipe = IndexTTS2(cfg_path=str(cfg_path), model_dir=MODEL_DIR, use_bf16=use_bf16) if use_fp16 else IndexTTS2(cfg_path=str(cfg_path), model_dir=MODEL_DIR)
                except TypeError as exc2:
                    if any(k in str(exc2).lower() for k in ("use_bf16", "unexpected keyword")):
                        pipe = IndexTTS2(cfg_path=str(cfg_path), model_dir=MODEL_DIR)
                    else:
                        raise
            else:
                raise
        return pipe, "indextts25"

    if flagship_kind == "moss_tts":
        # 按 OpenMOSS 官方 README 关闭异常的 cuDNN SDPA 后端，保留 Flash/MemEfficient/Math 回退。
        if cuda and hasattr(torch.backends, "cuda"):
            for fn_name, flag in (("enable_cudnn_sdp", False), ("enable_flash_sdp", True), ("enable_mem_efficient_sdp", True), ("enable_math_sdp", True)):
                fn = getattr(torch.backends.cuda, fn_name, None)
                if callable(fn):
                    try:
                        fn(flag)
                    except Exception:
                        pass
        from transformers import AutoModel
        attn_impl = "sdpa" if cuda else "eager"
        if cuda:
            try:
                import importlib.util
                major, _minor = torch.cuda.get_device_capability(0)
                if major >= 8 and importlib.util.find_spec("flash_attn") is not None and dtype in (torch.float16, torch.bfloat16):
                    attn_impl = "flash_attention_2"
            except Exception:
                attn_impl = "sdpa"
        # 严格透传控制面授权开关 TRUST_REMOTE_CODE，绝不硬编码开启；隔离 transformers 5.x 注入 revision 参数冲突。
        processor = _load_moss_tts_processor(MODEL_DIR, TRUST_REMOTE_CODE)
        if hasattr(processor, "audio_tokenizer") and processor.audio_tokenizer is not None:
            processor.audio_tokenizer = processor.audio_tokenizer.to(device)
            if callable(getattr(processor.audio_tokenizer, "eval", None)):
                processor.audio_tokenizer.eval()
        try:
            model = AutoModel.from_pretrained(MODEL_DIR, trust_remote_code=TRUST_REMOTE_CODE, attn_implementation=attn_impl, dtype=dtype)
        except TypeError as exc:
            err_l = str(exc).lower()
            if "dtype" in err_l or "attn_implementation" in err_l or "unexpected keyword" in err_l:
                model = AutoModel.from_pretrained(MODEL_DIR, trust_remote_code=TRUST_REMOTE_CODE, torch_dtype=dtype)
            else:
                raise
        model = model.to(device)
        model.eval()
        return {"model": model, "processor": processor, "device": device}, "moss_tts"

    if flagship_kind == "acestep15":
        repo_root = _resolve_repo_root("NEXUS_ACESTEP_DIR", "ACE-Step-1.5")
        if repo_root is not None:
            _ensure_sys_path([repo_root])
        from acestep.handler import AceStepHandler
        from acestep.llm_inference import LLMHandler
        dit_cfg = "acestep-v15-turbo"
        dit_handler = AceStepHandler()
        dit_handler.initialize_service(project_root=MODEL_DIR, config_path=dit_cfg, device=device)
        llm_handler = None
        if (Path(MODEL_DIR) / "acestep-5Hz-lm-1.7B").is_dir():
            try:
                cand_lm = LLMHandler()
                cand_lm.initialize(checkpoint_dir=MODEL_DIR, lm_model_path="acestep-5Hz-lm-1.7B", backend="pt", device=device)
                llm_handler = cand_lm
            except Exception as lm_exc:
                print(f"[星穹多模态] 警告：ACE-Step 1.5 5Hz 规划语言模型初始化失败，降级为纯 DiT 生成：{type(lm_exc).__name__}: {lm_exc}", flush=True)
        return {"dit": dit_handler, "llm": llm_handler}, "acestep15"

    if flagship_kind == "yue2":
        repo_root = _resolve_repo_root("NEXUS_YUE2_DIR", "YuE")
        if repo_root is not None:
            _ensure_sys_path([repo_root / "src", repo_root])
        from yue2 import YuE2Pipeline
        # 优先读取预下载落盘在 _aux_repos 下的本地 YuE2-Vae，彻底避免清除令牌后隐式联网拉取
        local_vae = None
        aux_root = Path(MODEL_DIR) / "_aux_repos"
        if aux_root.is_dir():
            for cand in sorted(aux_root.iterdir()):
                if cand.is_dir() and "yue2" in cand.name.lower() and "vae" in cand.name.lower():
                    local_vae = str(cand)
                    break
        yue_kw: Dict[str, Any] = {"device": device}
        if local_vae:
            try:
                params = inspect.signature(YuE2Pipeline.from_pretrained).parameters
                for vk in ("vae_path", "vae_model_path", "vae_dir", "vae_repo_id"):
                    if vk in params:
                        yue_kw[vk] = local_vae
                        break
                else:
                    if any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values()):
                        yue_kw["vae_path"] = local_vae
            except (TypeError, ValueError):
                yue_kw["vae_path"] = local_vae
            os.environ.setdefault("YUE2_VAE_PATH", local_vae)
        try:
            return YuE2Pipeline.from_pretrained(MODEL_DIR, **yue_kw), "yue2"
        except TypeError:
            return YuE2Pipeline.from_pretrained(MODEL_DIR, device=device), "yue2"

    raise RuntimeError(f"未知的前沿音频模型类型：{flagship_kind}")

def _extract_music_prompt_and_lyrics(req: Any, default_prompt: str) -> Tuple[str, str]:
    raw_voice = (getattr(req, "voice", "") or "").strip()
    music_prompt = raw_voice if raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES else default_prompt
    raw_text = (getattr(req, "input", "") or "").strip()
    return music_prompt, (raw_text if _LYRICS_TAG_RE.search(raw_text) else f"[verse]\n{raw_text}")

def _concat_wav_chunks(chunks: List[Any], np_mod: Any) -> Any:
    """安全拼接多段音频分片：先压平 (1,T)/(T,1) 单声道避免逻辑遮蔽，再整组对齐声道布局消除跨块维度冲突与方阵轴混淆。"""
    raw_arrs = []
    for seg in chunks:
        if seg is None:
            continue
        if hasattr(seg, "detach"):
            seg = seg.detach().float().cpu().numpy()
        arr = np_mod.asarray(seg, dtype=np_mod.float32)
        if getattr(arr, "size", 0) <= 0:
            continue
        while hasattr(arr, "ndim") and hasattr(arr, "shape") and arr.ndim > 2:
            arr = arr[0]
        if hasattr(arr, "ndim") and hasattr(arr, "shape") and arr.ndim == 2:
            if arr.shape[0] == 1:
                arr = arr[0]
            elif arr.shape[1] == 1:
                try:
                    arr = arr[:, 0]
                except Exception:
                    arr = arr.reshape(-1)
        if getattr(arr, "size", 0) > 0:
            raw_arrs.append(arr)
    if not raw_arrs:
        return None
    # 整组推断通道前置 (C, T) 的声道数，确保立体声尾块方阵 (2, 2) 随前序 (2, 100) 一同转置为 (T, C)。
    ch_first_c = 0
    for arr in raw_arrs:
        if hasattr(arr, "ndim") and hasattr(arr, "shape") and arr.ndim == 2:
            r, c = arr.shape[0], arr.shape[1]
            if 2 <= r <= 4 and c > r:
                ch_first_c = r
                break
    flat_chunks, max_ch = [], 1
    for arr in raw_arrs:
        if hasattr(arr, "ndim") and hasattr(arr, "shape") and arr.ndim == 2:
            r, c = arr.shape[0], arr.shape[1]
            if 2 <= r <= 4 and (c > r or (ch_first_c == r and c == r)):
                arr = arr.T
            if hasattr(arr, "shape") and arr.ndim == 2:
                max_ch = max(max_ch, int(arr.shape[1]))
        flat_chunks.append(arr)
    if len(flat_chunks) == 1:
        return flat_chunks[0]
    # 若混拼 1D 单声道与 2D 多声道，统一对齐声道数防止 concatenate 抛 ValueError。
    if any(getattr(a, "ndim", 1) == 2 for a in flat_chunks) and max_ch > 1:
        aligned = []
        for arr in flat_chunks:
            ndim = getattr(arr, "ndim", 1)
            if ndim == 1 and hasattr(np_mod, "stack"):
                aligned.append(np_mod.stack([arr] * max_ch, axis=1))
            elif ndim == 1 and hasattr(arr, "reshape") and hasattr(np_mod, "repeat"):
                aligned.append(np_mod.repeat(arr.reshape(-1, 1), max_ch, axis=1))
            elif ndim == 2 and hasattr(arr, "shape") and arr.shape[1] == max_ch:
                aligned.append(arr)
            elif hasattr(arr, "reshape"):
                aligned.append(arr.reshape(-1))
            else:
                aligned.append(arr)
        if len({getattr(a, "ndim", 1) for a in aligned}) > 1:
            aligned = [a.reshape(-1) if hasattr(a, "reshape") else a for a in aligned]
        flat_chunks = aligned
    return np_mod.concatenate(flat_chunks, axis=0)

def _run_qwen_tts_base_clone(pipe: Any, req: Any, ref_path: Optional[str], ref_text: str) -> bytes:
    if not ref_path:
        raise HTTPException(status_code=422, detail="Qwen3-TTS Base 克隆模型需要参考录音，请先在「我的音色」上传 3～15 秒 WAV 录音")
    clone_kw: Dict[str, Any] = {"text": req.input, "language": "Auto", "ref_audio": ref_path}
    clone_kw["ref_text" if ref_text else "x_vector_only_mode"] = ref_text if ref_text else True
    filtered = _require_clone_kwargs(pipe.generate_voice_clone, clone_kw, ["ref_audio"], "Qwen3-TTS Base")
    wavs, sr = pipe.generate_voice_clone(**filtered)
    return _pcm_to_wav_bytes(wavs[0] if isinstance(wavs, (list, tuple)) else wavs, int(sr))

def _run_audio_flagship_inner(
    pipe: Any, kind: str, req: Any, req_steps: Optional[int], ref_path: Optional[str], ref_text: str,
) -> Optional[bytes]:
    if kind == "qwen_tts_base":
        return _run_qwen_tts_base_clone(pipe, req, ref_path, ref_text)

    if kind == "cosyvoice3":
        if not ref_path:
            raise HTTPException(status_code=422, detail="CosyVoice3 需要参考录音，请先在「我的音色」上传 3～15 秒 WAV 录音")
        import numpy as np
        raw_ins = (getattr(req, "instructions", None) or "").strip()
        raw_voice = (getattr(req, "voice", "") or "").strip()
        fallback_ins = raw_voice if (raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES) else ""
        # 优先消费独立 instructions 字段（与参考录音解耦），剥离控制标记防提示词注入。
        instruct_text = (raw_ins or fallback_ins).replace("<|endofprompt|>", "").strip()
        if instruct_text and hasattr(pipe, "inference_instruct2"):
            gen = pipe.inference_instruct2(req.input, f"You are a helpful assistant. {instruct_text}<|endofprompt|>", ref_path, stream=False)
        elif ref_text:
            gen = pipe.inference_zero_shot(req.input, f"You are a helpful assistant.<|endofprompt|>{ref_text}", ref_path, stream=False)
        else:
            gen = pipe.inference_cross_lingual(f"You are a helpful assistant.<|endofprompt|>{req.input}", ref_path, stream=False)
        gen_iter = [] if gen is None else ([gen] if (isinstance(gen, dict) or hasattr(gen, "detach") or hasattr(gen, "ndim")) else gen)
        segments = [speech for item in gen_iter for speech in (item.get("tts_speech") if isinstance(item, dict) else item,) if speech is not None]
        merged = _concat_wav_chunks(segments, np)
        if merged is None:
            raise HTTPException(status_code=502, detail="CosyVoice3 未生成任何有效音频采样，请检查参考录音和输入文本")
        return _pcm_to_wav_bytes(merged, int(getattr(pipe, "sample_rate", None) or 24000))

    if kind == "indextts25":
        if not ref_path:
            raise HTTPException(status_code=422, detail="IndexTTS-2.5 需要参考录音，请先在「我的音色」上传 3～15 秒 WAV 录音")
        lang = "ZH" if _CJK_RE.search(req.input) else "EN"
        run_d = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
        tmp_dir = run_d if (run_d and Path(run_d).is_dir() and not Path(run_d).is_symlink()) else None
        with tempfile.NamedTemporaryFile(dir=tmp_dir, prefix="idx25_", suffix=".wav", delete=False) as tf:
            out_wav = tf.name
        if os.name == "posix":
            try:
                os.chmod(out_wav, 0o600)
            except OSError:
                pass
        try:
            infer_kw: Dict[str, Any] = {"spk_audio_prompt": ref_path, "text": req.input, "lang": lang, "output_path": out_wav}
            if req.speed != 1.0:
                infer_kw["duration_factor"] = round(max(0.25, min(4.0, 1.0 / float(req.speed))), 3)
            pipe.infer(**_filter_kwargs_for_callable(pipe.infer, infer_kw))
            data = Path(out_wav).read_bytes()
            if len(data) < 44 or data[:4] not in (b"RIFF", b"RIFX", b"RF64", b"BW64"):
                raise HTTPException(status_code=502, detail="IndexTTS-2.5 未写出有效 WAV 文件")
            return data
        finally:
            Path(out_wav).unlink(missing_ok=True)

    if kind == "moss_tts":
        import torch
        model, processor, device = pipe["model"], pipe["processor"], pipe["device"]
        lang_codes = globals().get("_MOSS_LANG_CODES") or {
            "auto", "zh", "zh-cn", "zh-tw", "zh-hk", "en", "en-us", "en-gb", "ja", "ko",
            "fr", "de", "es", "it", "pt", "ru", "ar", "yue", "chinese", "english", "japanese", "korean", "cantonese",
        }
        msg_kw: Dict[str, Any] = {"text": req.input}
        if ref_path:
            msg_kw["reference"] = [ref_path]
        req_lang = (getattr(req, "language", None) or "").strip()
        raw_ins, raw_voice = (getattr(req, "instructions", None) or "").strip(), (getattr(req, "voice", "") or "").strip()
        voice_is_custom = bool(raw_voice and raw_voice.lower() not in _DEFAULT_VOICE_ALIASES)
        if req_lang and req_lang.lower() in lang_codes:
            msg_kw["language"] = req_lang
        elif voice_is_custom and raw_voice.lower() in lang_codes:
            msg_kw["language"] = raw_voice
        # 音色描述与 language 解耦：优先读 instructions，兼容非 ISO 语言码的长 voice（不静默丢弃）。
        voice_desc = raw_ins or (raw_voice if (voice_is_custom and raw_voice.lower() not in lang_codes) else "")
        if voice_desc:
            desc_key = "instruction"
            try:
                params = inspect.signature(processor.build_user_message).parameters
                has_var_kw = any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values())
                for cand in ("instruction", "instructions", "voice_description", "style", "prompt", "description"):
                    if cand in params:
                        desc_key = cand
                        break
                else:
                    if not has_var_kw:
                        desc_key = ""
            except (TypeError, ValueError):
                pass
            if desc_key:
                msg_kw[desc_key] = voice_desc
        conv = [[processor.build_user_message(**_filter_kwargs_for_callable(processor.build_user_message, msg_kw))]]
        batch = processor(conv, mode="generation")
        if batch is None or not hasattr(batch, "items"):
            raise HTTPException(status_code=502, detail="MOSS-TTS 处理器返回了无效批次张量")
        gen_kw: Dict[str, Any] = {k: (v.to(device) if hasattr(v, "to") else v) for k, v in batch.items() if v is not None}
        if "input_ids" not in gen_kw:
            raise HTTPException(status_code=502, detail="MOSS-TTS 处理器未返回有效 input_ids")
        if "attention_mask" not in gen_kw and callable(getattr(torch, "ones_like", None)):
            try:
                gen_kw["attention_mask"] = torch.ones_like(gen_kw["input_ids"])
            except Exception:
                pass
        gen_kw["max_new_tokens"] = 4096
        call_kw = _filter_kwargs_for_callable(model.generate, gen_kw)
        with torch.no_grad():
            outputs = model.generate(**call_kw)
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
        music_prompt, lyrics_text = _extract_music_prompt_and_lyrics(req, "warm modern pop arrangement, clear vocals, clean stereo master")
        raw_dur = getattr(req, "audio_duration", None) or getattr(req, "duration", None)
        eff_dur = max(5.0, min(240.0, float(raw_dur))) if raw_dur is not None else 30.0
        p_kw: Dict[str, Any] = {
            "caption": music_prompt, "lyrics": lyrics_text, "duration": eff_dur,
            "inference_steps": max(1, int(req_steps)) if req_steps is not None else 8,
            "seed": int(req.seed) if req.seed is not None else -1,
        }
        cfg_kw: Dict[str, Any] = {"batch_size": 1, "audio_format": "wav", "use_random_seed": req.seed is None}
        if req.seed is not None:
            cfg_kw["seeds"] = [int(req.seed)]
        params = GenerationParams(**_filter_kwargs_for_callable(GenerationParams, p_kw))
        cfg = GenerationConfig(**_filter_kwargs_for_callable(GenerationConfig, cfg_kw))
        with tempfile.TemporaryDirectory(prefix="nexus_ace_") as tmpdir:
            res = generate_music(pipe["dit"], pipe.get("llm"), params, cfg, save_dir=tmpdir)
            if not getattr(res, "success", False) or not getattr(res, "audios", None):
                raise HTTPException(status_code=502, detail=str(getattr(res, "error", None) or "ACE-Step 1.5 生成失败")[:300])
            first_path = res.audios[0].get("path") if isinstance(res.audios[0], dict) else None
            if not first_path:
                raise HTTPException(status_code=502, detail="ACE-Step 1.5 未输出音频文件")
            fp, tmp_root = Path(first_path), Path(tmpdir).resolve()
            try:
                fp_res = fp.resolve()
                inside = os.path.commonpath([str(tmp_root), str(fp_res)]) == str(tmp_root)
            except (OSError, RuntimeError, ValueError):
                inside, fp_res = False, fp
            if fp.is_symlink() or not inside or not fp_res.is_file():
                raise HTTPException(status_code=502, detail="ACE-Step 1.5 音频输出路径异常")
            data = fp_res.read_bytes()
            if len(data) < 44 or data[:4] not in (b"RIFF", b"RIFX", b"RF64", b"BW64"):
                raise HTTPException(status_code=502, detail="ACE-Step 1.5 未输出有效 WAV 文件")
            return data

    if kind == "yue2":
        music_prompt, lyrics_text = _extract_music_prompt_and_lyrics(req, "Mandarin or English warm pop ballad, expressive vocals, piano and strings, 92 BPM")
        yue_kw: Dict[str, Any] = {"style": music_prompt, "lyrics": lyrics_text, "cot": "full"}
        if req.seed is not None:
            yue_kw["seed"] = int(req.seed)
        song = pipe(**_filter_kwargs_for_callable(pipe, yue_kw))
        audio, sr = getattr(song, "audio", None), int(getattr(song, "sample_rate", None) or 48000)
        if audio is None:
            raise HTTPException(status_code=502, detail="YuE2 未生成任何音频采样")
        return _pcm_to_wav_bytes(audio, sr)

    return None
