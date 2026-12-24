_DIFFUSERS_WEIGHT_EXTS = (".safetensors", ".bin", ".pt", ".pth", ".ckpt", ".onnx", ".msgpack", ".gguf")
_DIFFUSERS_CONFIG_ONLY_COMPONENTS = frozenset({
    "scheduler", "tokenizer", "tokenizer_2", "tokenizer_3",
    "guider", "processor", "feature_extractor", "image_processor",
})
def _subdir_has_model_weights(sub_dir: Path) -> bool:
    try:
        for _dp, _dn, fns in os.walk(str(sub_dir)):
            for fn in fns:
                low = fn.lower()
                if any(low.endswith(ext) for ext in _DIFFUSERS_WEIGHT_EXTS):
                    return True
    except OSError:
        return False
    return False
def _collect_empty_optional_component_overrides(
    model_dir: str, diffusers_mod: Any, existing_kw: Optional[Dict[str, Any]] = None
) -> Dict[str, Any]:
    """扫描 model_index.json 中声明为可选组件但本地子目录仅含 config.json 缺权重的目录（如 LTX-2.5-FP8 的 duration_head/），自动传 None 跳过。"""
    overrides: Dict[str, Any] = {}
    if not model_dir or not os.path.isdir(model_dir):
        return overrides
    idx_path = Path(model_dir) / "model_index.json"
    if not idx_path.is_file():
        return overrides
    try:
        doc = json.loads(idx_path.read_text(encoding="utf-8"))
    except Exception:
        return overrides
    if not isinstance(doc, dict):
        return overrides
    cls_name = str(doc.get("_class_name") or "").strip()
    pipe_cls = getattr(diffusers_mod, cls_name, None) if cls_name else None
    optional_names = set(getattr(pipe_cls, "_optional_components", None) or ())
    if pipe_cls is not None:
        try:
            for pname, param in inspect.signature(pipe_cls.__init__).parameters.items():
                if param.default is None:
                    optional_names.add(pname)
        except (TypeError, ValueError):
            pass
    if not optional_names:
        return overrides
    existing = existing_kw or {}
    root = Path(model_dir)
    for comp, spec in doc.items():
        if not isinstance(comp, str) or comp.startswith("_") or comp in existing:
            continue
        if comp not in optional_names:
            continue
        if not (isinstance(spec, list) and len(spec) >= 2 and all(isinstance(x, str) and x for x in spec[:2])):
            continue
        sub_dir = root / comp
        if not sub_dir.is_dir():
            overrides[comp] = None
            print(f"[星穹多模态] 检测到可选子组件 {comp}/ 在本地仓库中不存在，自动在临时索引视图置空并传入 {comp}=None 跳过加载", flush=True)
            continue
        if comp.lower() in _DIFFUSERS_CONFIG_ONLY_COMPONENTS:
            continue
        if (sub_dir / "config.json").is_file() and not _subdir_has_model_weights(sub_dir):
            overrides[comp] = None
            print(f"[星穹多模态] 检测到可选子组件 {comp}/ 仅含配置文件而缺少本地权重文件，自动在临时索引视图置空并传入 {comp}=None 跳过加载", flush=True)
    return overrides


def _apply_diffusers_cpu_offload(pipe: Any, load_opts: Dict[str, Any]) -> None:
    sys_ram = float(load_opts.get("sys_ram_gb") or 0.0)
    if 0.0 < sys_ram <= 20.0 and not load_opts.get("is_sdxl") and hasattr(pipe, "enable_sequential_cpu_offload"):
        print(f"[星穹多模态] 低系统内存（{sys_ram:.1f} GB <= 20 GB），切换逐层顺序卸载防 OOM-Killer 强杀", flush=True)
        pipe.enable_sequential_cpu_offload()
    elif hasattr(pipe, "enable_model_cpu_offload"):
        pipe.enable_model_cpu_offload()
    else:
        pipe.to("cuda")

def _load_pipeline_locked(run_control=None):
    global _PIPELINE, _PIPELINE_KIND, _PIPELINE_CLS_NAME, _MODEL_INDEX_META, _LOAD_ERROR, _FALLBACK_NOTE, _VOXCPM_LORA_READY, _BUILTIN_PE_ENABLED
    if _PIPELINE is not None:
        if not (_PIPELINE_KIND.startswith("comfy_") and not _comfy_pipe_alive(_PIPELINE)):
            return _PIPELINE, _PIPELINE_KIND
        if not _stop_comfy_proc(_PIPELINE.proc):
            raise RuntimeError("旧 ComfyUI 进程仍未确认退出")
        _PIPELINE = None
        _LOAD_ERROR = None
    print(f"[星穹多模态] 开始 loading model 权重进入显存：{MODEL_ID} ({MODALITY})...", flush=True)
    try:
        if MODALITY in {"image", "video"}:
            import torch

            dtype = _pick_torch_dtype()
            _MODEL_INDEX_META = _read_model_index_meta(MODEL_DIR)
            idx_cls = str(_MODEL_INDEX_META.get("_class_name") or "").strip()
            _PIPELINE_CLS_NAME = idx_cls
            is_minimax_modular = (
                PIPELINE_KIND_HINT == "modular_minimax_h3"
                or idx_cls == "MiniMaxH3ModularPipeline"
                or MODEL_ID.lower() == "minimaxai/minimax-h3"
            )
            comfy_img_kind = _detect_comfy_image_kind(PIPELINE_KIND_HINT, MODEL_ID) if (MODALITY == "image" and callable(globals().get("_detect_comfy_image_kind"))) else ""
            is_gguf_2512 = MODALITY == "image" and (PIPELINE_KIND_HINT == "qwen_image_2512_gguf" or MODEL_ID.lower() == "unsloth/qwen-image-2512-gguf")
            modular_img_kind = "" if (comfy_img_kind or is_gguf_2512) else (_detect_modular_image_kind(PIPELINE_KIND_HINT, idx_cls, MODEL_ID) if MODALITY == "image" else "")
            if comfy_img_kind:
                if run_control is None:
                    _PIPELINE, _PIPELINE_KIND = _load_comfy_image_pipeline(comfy_img_kind, MODEL_DIR)
                else:
                    _PIPELINE, _PIPELINE_KIND = _load_comfy_image_pipeline(comfy_img_kind, MODEL_DIR, run_control=run_control)
            elif is_gguf_2512:
                _PIPELINE, _PIPELINE_KIND = _load_l4_gguf_image_pipeline(MODEL_DIR, dtype, torch)
            elif is_minimax_modular:
                from diffusers import ComponentsManager, ModularPipeline
                _localize_modular_model_index(MODEL_DIR)
                manager = ComponentsManager()
                pipe = ModularPipeline.from_pretrained(MODEL_DIR, components_manager=manager, trust_remote_code=TRUST_REMOTE_CODE)
                pipe.load_components(workflow="t2va", dtype=dtype)
                _assert_pipeline_components_ready(pipe, "modular_minimax_h3", MODEL_DIR)
                if torch.cuda.is_available() and hasattr(manager, "enable_auto_cpu_offload"):
                    manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin="12GB")
                _PIPELINE, _PIPELINE_KIND = pipe, "modular_minimax_h3"
            elif modular_img_kind:
                pipe, mod_kind = _load_modular_image_pipeline(modular_img_kind, MODEL_DIR, dtype, torch)
                _PIPELINE = pipe
                _PIPELINE_KIND = mod_kind
            elif MODALITY == "image" and _is_bnb_quantized_diffusers(MODEL_DIR, MODEL_ID):
                from diffusers import DiffusionPipeline

                pipe = _load_bnb_diffusers_pipeline(DiffusionPipeline, MODEL_DIR, dtype, torch)
                _assert_pipeline_components_ready(pipe, "diffusers", MODEL_DIR)
                if torch.cuda.is_available():
                    free_gb = 0.0
                    try:
                        free_gb = torch.cuda.mem_get_info(0)[0] / (1024 ** 3)
                    except Exception:
                        free_gb = 0.0
                    vae = getattr(pipe, "vae", None)
                    if vae is not None and (free_gb == 0.0 or free_gb < 32.0):
                        for fn_name in ("enable_slicing", "enable_tiling"):
                            fn = getattr(vae, fn_name, None)
                            if callable(fn):
                                try: fn()
                                except Exception: pass
                    _release_gpu_memory()
                _PIPELINE = pipe
                _PIPELINE_KIND = "diffusers"
            else:
                import diffusers as _diffusers_mod
                from diffusers import DiffusionPipeline

                extra_load_kw: Dict[str, Any] = {}
                if idx_cls == "HeliosPyramidPipeline" or "helios" in MODEL_ID.lower():
                    # Helios-Distilled 官方要求 VAE（AutoencoderKLWan）以 float32 加载防半精度画质伪影
                    try:
                        vae_cls = getattr(_diffusers_mod, "AutoencoderKLWan", None) or getattr(_diffusers_mod, "AutoModel", None)
                        if vae_cls is not None:
                            extra_load_kw["vae"] = vae_cls.from_pretrained(MODEL_DIR, subfolder="vae", torch_dtype=torch.float32)
                    except Exception as vae_exc:
                        print(f"[星穹多模态] Helios float32 VAE 预加载回退默认加载：{type(vae_exc).__name__}: {vae_exc}", flush=True)

                empty_opt_kw = _collect_empty_optional_component_overrides(MODEL_DIR, _diffusers_mod, extra_load_kw)
                extra_load_kw.update(empty_opt_kw)
                load_opts = _resolve_diffusers_load_options(MODEL_ID, idx_cls, dtype, torch, MODEL_DIR)
                if 0.0 < float(load_opts.get("sys_ram_gb") or 0.0) <= 20.0:
                    load_opts["low_cpu_mem_usage"] = True
                loader_cls = _resolve_diffusers_loader_cls(_diffusers_mod, DiffusionPipeline, idx_cls)
                with _sanitized_model_dir_for_null_components(MODEL_DIR, list(empty_opt_kw.keys())) as eff_model_dir:
                    pipe = _load_diffusers_with_spiece_recovery(loader_cls, eff_model_dir, load_opts, extra_load_kw)
                if torch.cuda.is_available():
                    free_gb = 0.0
                    try:
                        free_gb = torch.cuda.mem_get_info(0)[0] / (1024 ** 3)
                    except Exception:
                        free_gb = 0.0
                    disk_gb = _effective_weight_size_gb(MODEL_DIR, prefer_fp16=bool(load_opts["prefer_fp16_variant"])) if os.path.isdir(MODEL_DIR) else 0.0
                    # SDXL 半精度变体（约 6.5 GB）在免费 T4（15 GB 显存 / 12.7 GB 内存）优先直接驻留 GPU 释放 CPU 内存防 OOM；
                    # 其余大模型按充裕阈值（> 1.6 倍权重且富余 12GB）决定整卡驻留或自动 CPU 卸载
                    sdxl_fit_gpu = bool(
                        load_opts["is_sdxl"]
                        and load_opts["prefer_fp16_variant"]
                        and disk_gb > 0
                        and free_gb >= disk_gb + 4.5
                    )
                    if sdxl_fit_gpu or (disk_gb > 0 and free_gb > max(disk_gb * 1.6 + 6.0, disk_gb + 12.0)):
                        try:
                            pipe.to("cuda")
                        except RuntimeError as gpu_exc:
                            if "out of memory" in str(gpu_exc).lower() and (hasattr(pipe, "enable_sequential_cpu_offload") or hasattr(pipe, "enable_model_cpu_offload")):
                                print(f"[星穹多模态] GPU 直接驻留遇显存吃紧，自动回退 CPU 卸载：{gpu_exc}", flush=True)
                                _release_gpu_memory()
                                _apply_diffusers_cpu_offload(pipe, load_opts)
                            else:
                                raise
                    else:
                        fast_res = globals().get("_apply_l4_fast_partial_residency")
                        if not (MODALITY == "image" and callable(fast_res) and fast_res(pipe, free_gb, torch)):
                            _apply_diffusers_cpu_offload(pipe, load_opts)
                    if load_opts["is_sdxl"] or free_gb < 24.0 or (0.0 < load_opts["sys_ram_gb"] <= 20.0):
                        if hasattr(pipe, "enable_attention_slicing"):
                            pipe.enable_attention_slicing()
                    # 大显存旗舰卡（>=32GB）生图关闭强制分块解码，保留单次整帧无接缝高保真画质；视频与中小显存卡继续启用防 OOM
                    vae = getattr(pipe, "vae", None)
                    if vae is not None and (MODALITY == "video" or load_opts["is_sdxl"] or free_gb < 32.0):
                        if hasattr(vae, "enable_slicing"):
                            vae.enable_slicing()
                        if hasattr(vae, "enable_tiling"):
                            vae.enable_tiling()
                    gc.collect()
                    _release_gpu_memory()
                _assert_pipeline_components_ready(pipe, "diffusers", MODEL_DIR)
                if callable(globals().get("_apply_l4_image_optimizations")):
                    _apply_l4_image_optimizations(pipe, MODEL_ID, "diffusers")
                if idx_cls == "ErnieImagePipeline" or "ernie-image" in MODEL_ID.lower():
                    _BUILTIN_PE_ENABLED = True
                _PIPELINE = pipe
                _PIPELINE_KIND = "diffusers"
        else:
            low_id = MODEL_ID.lower()
            _MODEL_INDEX_META = _read_model_index_meta(MODEL_DIR)
            idx_cls = str(_MODEL_INDEX_META.get("_class_name") or "").strip()
            _PIPELINE_CLS_NAME = idx_cls
            is_minimax_music = (
                PIPELINE_KIND_HINT == "modular_minimax_music3"
                or idx_cls == "MiniMaxMusic3ModularPipeline"
                or "minimax-music" in low_id
            )
            detect_flagship = globals().get("_detect_audio_flagship_kind")
            detect_l4_audio = globals().get("_detect_l4_audio_kind")
            l4_audio_kind = "" if is_minimax_music else (detect_l4_audio(PIPELINE_KIND_HINT, MODEL_ID) if callable(detect_l4_audio) else "")
            flagship_audio_kind = "" if (is_minimax_music or l4_audio_kind) else (detect_flagship(PIPELINE_KIND_HINT, MODEL_ID) if callable(detect_flagship) else "")
            if is_minimax_music:
                import torch
                from diffusers import ComponentsManager, ModularPipeline

                dtype = _pick_torch_dtype()
                _localize_modular_model_index(MODEL_DIR)
                manager = ComponentsManager()
                pipe = ModularPipeline.from_pretrained(
                    MODEL_DIR,
                    components_manager=manager,
                    trust_remote_code=TRUST_REMOTE_CODE,
                )
                pipe.load_components(dtype=dtype)
                if torch.cuda.is_available():
                    free_gb = 0.0
                    try:
                        free_gb = torch.cuda.mem_get_info(0)[0] / (1024 ** 3)
                    except Exception:
                        free_gb = 0.0
                    # MiniMax-Music3 全量显存约 23 GB：显存充裕（>= 38 GB 如 96GB/80GB 旗舰卡）直接整卡驻留提速防超时，否则自动 CPU 卸载
                    if free_gb >= 38.0 and hasattr(pipe, "to"):
                        try:
                            pipe.to("cuda")
                        except Exception as music_gpu_exc:
                            print(f"[星穹多模态] MiniMax-Music3 整卡驻留回退 CPU 自动卸载：{type(music_gpu_exc).__name__}: {music_gpu_exc}", flush=True)
                            if hasattr(manager, "enable_auto_cpu_offload"):
                                manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin="6GB")
                    elif hasattr(manager, "enable_auto_cpu_offload"):
                        manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin="6GB")
                _assert_pipeline_components_ready(pipe, "modular_minimax_music3", MODEL_DIR)
                _PIPELINE = pipe
                _PIPELINE_KIND = "modular_minimax_music3"
            elif l4_audio_kind:
                _PIPELINE, _PIPELINE_KIND = _load_l4_audio_flagship_locked(l4_audio_kind)
            elif flagship_audio_kind:
                _PIPELINE, _PIPELINE_KIND = _load_audio_flagship_locked(flagship_audio_kind)
            elif "voxcpm" in low_id:
                from voxcpm import VoxCPM

                lora_cfg = None
                try:
                    from voxcpm.model.voxcpm import LoRAConfig

                    lora_cfg = LoRAConfig(enable_lm=True, enable_dit=True, enable_proj=False, r=32, alpha=32, dropout=0.0)
                except Exception:
                    lora_cfg = None
                try:
                    if lora_cfg is not None:
                        _PIPELINE = VoxCPM.from_pretrained(MODEL_DIR, load_denoiser=False, lora_config=lora_cfg)
                        _VOXCPM_LORA_READY = callable(getattr(_PIPELINE, "load_lora", None))
                        if _VOXCPM_LORA_READY:
                            _PIPELINE.set_lora_enabled(False)  # 未选训练音色时走原始模型
                    else:
                        _PIPELINE = VoxCPM.from_pretrained(MODEL_DIR, load_denoiser=False)
                except TypeError as exc:
                    err_l = str(exc).lower()
                    if any(k in err_l for k in ("load_denoiser", "lora_config", "unexpected keyword")):
                        _PIPELINE = VoxCPM.from_pretrained(MODEL_DIR)
                    else:
                        raise
                _PIPELINE_KIND = "voxcpm"
            elif "qwen3-tts" in low_id or "qwen_tts" in low_id or "qwen-tts" in low_id:
                import torch
                from qwen_tts import Qwen3TTSModel

                dev_map = "cuda:0" if torch.cuda.is_available() else "cpu"
                q_dtype = _pick_torch_dtype()
                try:
                    _PIPELINE = Qwen3TTSModel.from_pretrained(
                        MODEL_DIR,
                        device_map=dev_map,
                        dtype=q_dtype,
                        attn_implementation="sdpa",
                    )
                except TypeError as exc:
                    err_l = str(exc).lower()
                    if any(k in err_l for k in ("attn_implementation", "dtype", "unexpected keyword")):
                        try:
                            if "dtype" in err_l:
                                _PIPELINE = Qwen3TTSModel.from_pretrained(MODEL_DIR, device_map=dev_map, torch_dtype=q_dtype)
                            else:
                                _PIPELINE = Qwen3TTSModel.from_pretrained(MODEL_DIR, device_map=dev_map, dtype=q_dtype)
                        except TypeError as exc2:
                            if any(k in str(exc2).lower() for k in ("dtype", "torch_dtype", "device_map", "unexpected keyword")):
                                _PIPELINE = Qwen3TTSModel.from_pretrained(MODEL_DIR, device_map=dev_map, torch_dtype=q_dtype) if "torch_dtype" not in str(exc2).lower() else Qwen3TTSModel.from_pretrained(MODEL_DIR)
                            else:
                                raise
                    else:
                        raise
                is_qwen_base = globals().get("_is_qwen_tts_base_repo")
                _PIPELINE_KIND = "qwen_tts_base" if (callable(is_qwen_base) and is_qwen_base(MODEL_ID)) else "qwen_tts"
            elif "omnivoice" in low_id:
                import torch
                from omnivoice import OmniVoice

                dev_map = "cuda:0" if torch.cuda.is_available() else "cpu"
                ov_dtype = torch.float16 if torch.cuda.is_available() else torch.float32
                try:
                    _PIPELINE = OmniVoice.from_pretrained(MODEL_DIR, device_map=dev_map, dtype=ov_dtype)
                except TypeError as exc:
                    err_l = str(exc).lower()
                    if "dtype" in err_l or "unexpected keyword" in err_l:
                        try:
                            _PIPELINE = OmniVoice.from_pretrained(MODEL_DIR, device_map=dev_map, torch_dtype=ov_dtype)
                        except TypeError as exc2:
                            if any(k in str(exc2).lower() for k in ("device_map", "torch_dtype", "unexpected keyword")):
                                _PIPELINE = OmniVoice.from_pretrained(MODEL_DIR)
                            else:
                                raise
                    else:
                        raise
                _PIPELINE_KIND = "omnivoice"
            elif "chatterbox" in low_id:
                import torch

                dev = "cuda" if torch.cuda.is_available() else "cpu"
                try:
                    from chatterbox.mtl_tts import ChatterboxMultilingualTTS

                    try:
                        _PIPELINE = ChatterboxMultilingualTTS.from_local(MODEL_DIR, device=dev, t3_model="v3")
                    except TypeError as exc:
                        if "t3_model" in str(exc) or "unexpected keyword" in str(exc).lower():
                            _PIPELINE = ChatterboxMultilingualTTS.from_local(MODEL_DIR, device=dev)
                        else:
                            raise
                    _PIPELINE_KIND = "chatterbox"
                except Exception as mtl_exc:
                    from chatterbox.tts import ChatterboxTTS

                    # 多语言版加载失败时回退英文版：必须如实写进 backend，避免健康检查看起来一切正常但只能合成英文。
                    print(f"[星穹多模态] 警告：Chatterbox 多语言版加载失败（{type(mtl_exc).__name__}: {str(mtl_exc)[:160]}），已回退英文版 ChatterboxTTS", flush=True)
                    _PIPELINE = ChatterboxTTS.from_local(MODEL_DIR, device=dev)
                    _PIPELINE_KIND = "chatterbox"
                    _FALLBACK_NOTE = "chatterbox 多语言版加载失败，已回退英文版（仅支持英文合成）"
            elif "f5-tts" in low_id or "f5_tts" in low_id:
                from f5_tts.api import F5TTS

                ckpt_candidate = Path(MODEL_DIR) / "F5TTS_v1_Base" / "model_1250000.safetensors"
                if not ckpt_candidate.is_file():
                    # 只接受主模型权重（model_*.safetensors），不能误取声码器等其他权重文件。
                    found_st = sorted(p for p in Path(MODEL_DIR).rglob("model_*.safetensors") if "vocos" not in str(p).lower())
                    if found_st:
                        ckpt_candidate = found_st[-1]
                if not ckpt_candidate.is_file():
                    # 不再静默改从网上拉默认模型：那样实际服务的模型与部署目标不一致。
                    raise RuntimeError(f"未在 {MODEL_DIR} 找到 F5-TTS 主模型权重（model_*.safetensors），请检查仓库或忽略规则")
                _PIPELINE = F5TTS(model="F5TTS_v1_Base", ckpt_file=str(ckpt_candidate))
                _PIPELINE_KIND = "f5_tts"
            elif "kokoro" in low_id:
                from kokoro import KPipeline

                # 复用下载器已拉到 MODEL_DIR 的权重：传本地 config/model，避免再从 HF Hub 下载一份到 ~/.cache。
                try:
                    local_cfg = next(iter(sorted(Path(MODEL_DIR).glob("config.json"))), None)
                    local_pth = next(iter(sorted(Path(MODEL_DIR).glob("*.pth"))), None)
                except Exception:
                    local_cfg = local_pth = None
                _PIPELINE = None
                if local_cfg is not None and local_pth is not None:
                    try:
                        from kokoro import KModel

                        _PIPELINE = KPipeline(lang_code="a", repo_id=MODEL_ID, model=KModel(repo_id=MODEL_ID, config=str(local_cfg), model=str(local_pth)))
                    except Exception as local_exc:
                        print(f"[星穹多模态] Kokoro 本地权重直载失败（{type(local_exc).__name__}），改由官方方式加载", flush=True)
                        _PIPELINE = None
                if _PIPELINE is None:
                    try:
                        _PIPELINE = KPipeline(lang_code="a", repo_id=MODEL_ID)
                    except TypeError:
                        _PIPELINE = KPipeline(lang_code="a")
                _PIPELINE_KIND = "kokoro"
            else:
                import torch
                from transformers import pipeline as hf_pipeline

                dev = 0 if torch.cuda.is_available() else -1
                _PIPELINE = hf_pipeline(
                    "text-to-speech",
                    model=MODEL_DIR,
                    device=dev,
                    trust_remote_code=TRUST_REMOTE_CODE,
                )
                _PIPELINE_KIND = "transformers_tts"
        _LOAD_ERROR = None
        print(f"[星穹多模态] 模型加载完成并就绪：backend={_PIPELINE_KIND} class={_PIPELINE_CLS_NAME or '-'}", flush=True)
        return _PIPELINE, _PIPELINE_KIND
    except BaseException as exc:
        if isinstance(exc, KeyboardInterrupt):
            raise
        _LOAD_ERROR = f"{type(exc).__name__}: {exc}"
        print(f"[星穹多模态] 模型加载致命异常（已捕获防静默）：{_LOAD_ERROR}", flush=True)
        traceback.print_exc()
        raise


def _parse_wh(size_str: str):
    try:
        w_s, h_s = str(size_str or "1024x1024").lower().replace("×", "x").split("x", 1)
        w = max(256, min(2048, (int(w_s) // 16) * 16))
        h = max(256, min(2048, (int(h_s) // 16) * 16))
        return w, h
    except Exception:
        return 1024, 1024


def _build_torch_generator(seed: Optional[int]) -> Any:
    if seed is None:
        return None
    try:
        import torch
        gen = torch.Generator(device="cuda" if torch.cuda.is_available() else "cpu")
        gen.manual_seed(int(seed))
        return gen
    except Exception:
        return None


class _ImgReq(BaseModel):
    # 仅由受信任网关转发的内部作业关联字段；外部网关先删除客户端同名字段。
    nexus_job_id: Optional[str] = Field(default=None, pattern=r"^[a-f0-9]{24}$")
    nexus_timeout_seconds: Optional[int] = Field(default=None, ge=1, le=1800)
    model: str = MODEL_ID
    prompt: str = Field(..., min_length=1, max_length=8000)
    size: str = DEFAULT_RESOLUTION
    n: int = Field(default=1, ge=1, le=4)
    response_format: str = "b64_json"
    width: Optional[int] = Field(default=None, ge=256, le=2048)
    height: Optional[int] = Field(default=None, ge=256, le=2048)
    num_inference_steps: Optional[int] = Field(default=None, ge=1, le=200)
    steps: Optional[int] = Field(default=None, ge=1, le=200)
    guidance_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    true_cfg_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    negative_prompt: Optional[str] = Field(default=None, max_length=4000)
    enhance_prompt: Optional[bool] = Field(default=None)
    seed: Optional[int] = Field(default=None, ge=0, le=2147483647)


class _VidReq(BaseModel):
    model: str = MODEL_ID
    prompt: str = Field(..., min_length=1, max_length=8000)
    frames: int = Field(default=DEFAULT_FRAMES, ge=8, le=362)
    num_frames: Optional[int] = Field(default=None, ge=8, le=362)
    fps: int = Field(default=DEFAULT_FPS, ge=4, le=60)
    width: Optional[int] = Field(default=None, ge=256, le=2048)
    height: Optional[int] = Field(default=None, ge=256, le=2048)
    resolution: Optional[str] = None
    num_inference_steps: Optional[int] = Field(default=None, ge=1, le=200)
    steps: Optional[int] = Field(default=None, ge=1, le=200)
    guidance_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    true_cfg_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    negative_prompt: Optional[str] = Field(default=None, max_length=4000)
    enhance_prompt: Optional[bool] = Field(default=None)
    seed: Optional[int] = Field(default=None, ge=0, le=2147483647)
    image_url: Optional[str] = Field(default=None, max_length=2048)


class _AudReq(BaseModel):
    model: str = MODEL_ID
    input: str = Field(..., min_length=1, max_length=8000)
    voice: str = Field(default="default", max_length=2000)
    instructions: Optional[str] = Field(default=None, max_length=2000)
    language: Optional[str] = Field(default=None, max_length=32)
    response_format: Optional[str] = "wav"
    speed: float = Field(default=1.0, ge=0.25, le=4.0)
    steps: Optional[int] = Field(default=None, ge=1, le=200)
    num_inference_steps: Optional[int] = Field(default=None, ge=1, le=200)
    seed: Optional[int] = Field(default=None, ge=0, le=2147483647)
    # 「我的音色」克隆：控制面随请求下发参考录音（WAV base64）与录音文字。
    reference_audio_b64: Optional[str] = Field(default=None, max_length=4_300_000)
    reference_text: Optional[str] = Field(default=None, max_length=1000)
    # 「我的音色」训练音色：节点当前用户私有音色目录（$HOME/.cache/colab-nexus/voice_loras/<lora_id>/ 或回退目录）下的 LoRA 权重，缺失时返回 409 由控制面推送
    lora_id: Optional[str] = Field(default=None, pattern=r"^voice-[a-f0-9]{12}$")


_ImgReq.model_rebuild(_types_namespace=globals())
_VidReq.model_rebuild(_types_namespace=globals())
_AudReq.model_rebuild(_types_namespace=globals())

