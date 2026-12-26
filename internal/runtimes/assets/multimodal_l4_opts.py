# L4 24GB 媒体优化扩展模块（由 embed.go 拼接进远端多模态服务端）：
# 覆盖生图通用加速开关（SageAttention 含 Qwen-Image 黑图守卫、FP8 fast matmul、VAE 分块、
# 编码器分时卸载、torch.compile/TeaCache 可选、固定 sigma 表、加速 LoRA、NVFP4 非 Blackwell 硬拦截）
# 以及 L4 新增语音/音乐旗舰（ZONOS3-Mini、Ming-3.0-tts、ACE-Step 1.5 XL Turbo L4 卸载档、Fish S2 Pro、vLLM-Omni 并发参数）。

L4_SAGE_ATTENTION = (os.environ.get("NEXUS_MM_SAGE_ATTENTION") or "").strip().lower()
L4_FAST_FP8_MATMUL = (os.environ.get("NEXUS_MM_FAST_FP8_MATMUL") or "").strip().lower()
L4_TORCH_COMPILE = (os.environ.get("NEXUS_MM_TORCH_COMPILE") or "off").strip().lower()
L4_TEACACHE = (os.environ.get("NEXUS_MM_TEACACHE") or "off").strip().lower()
L4_VAE_TILING = (os.environ.get("NEXUS_MM_VAE_TILING") or "on").strip().lower()
L4_ENCODER_OFFLOAD = (os.environ.get("NEXUS_MM_ENCODER_OFFLOAD") or "on").strip().lower()
L4_PROMPT_UPSAMPLER = (os.environ.get("NEXUS_MM_PROMPT_UPSAMPLER") or "").strip().lower()
L4_QUANT_TAG = (os.environ.get("NEXUS_MM_QUANT_TAG") or "").strip().lower()
L4_FIXED_SIGMAS_RAW = (os.environ.get("NEXUS_MM_FIXED_SIGMAS") or "").strip()
L4_LORA_REPO = (os.environ.get("NEXUS_MM_LORA_REPO") or "").strip()
L4_LORA_WEIGHT = (os.environ.get("NEXUS_MM_LORA_WEIGHT") or "").strip()
L4_AUDIO_BACKEND = (os.environ.get("NEXUS_MM_AUDIO_BACKEND") or "").strip().lower()
L4_MAX_NUM_SEQS = max(0, min(64, int(os.environ.get("NEXUS_MM_MAX_NUM_SEQS") or "0")))
L4_STREAM_CHUNKED = (os.environ.get("NEXUS_MM_STREAM_CHUNKED") or "off").strip().lower()

_L4_RUNTIME_FLAGS: Dict[str, Any] = {}


def _parse_fixed_sigmas(raw: str) -> Optional[List[float]]:
    if not raw:
        return None
    out: List[float] = []
    for part in raw.split(","):
        tok = part.strip()
        if not tok:
            continue
        try:
            val = float(tok)
        except ValueError:
            return None
        if not (0.0 <= val <= 10.0):
            return None
        out.append(val)
    return out or None


def _is_qwen_image_family(repo_id: str) -> bool:
    low = (repo_id or "").strip().lower()
    return "qwen-image" in low or "qwen_image" in low


def _assert_non_blackwell_nvfp4_blocked(quant_tag: str, repo_id: str) -> None:
    sig = f"{quant_tag} {repo_id}".lower()
    if "nvfp4" not in sig:
        return
    try:
        import torch
        if torch.cuda.is_available():
            maj, _minor = torch.cuda.get_device_capability(0)
            if maj < 10:
                raise RuntimeError(
                    f"[星穹多模态] 硬件架构拦截：当前 GPU 算力 {maj}.x 非 Blackwell（sm_100+），禁止加载 NVFP4 量化模型（L4 请改选 INT8-convrot / FP8 / GGUF Q4 档位）"
                )
    except RuntimeError:
        raise
    except Exception:
        pass


def _apply_l4_image_optimizations(pipe: Any, repo_id: str, kind: str) -> Dict[str, Any]:
    """在生图管线完成设备放置后统一应用 L4 提速开关、黑图护栏与显存保护。"""
    _assert_non_blackwell_nvfp4_blocked(L4_QUANT_TAG, repo_id)
    state: Dict[str, Any] = {
        "sage_attention": "off",
        "fast_fp8_matmul": "off",
        "torch_compile": "off",
        "teacache": "off",
        "vae_tiling": "off",
        "encoder_offload": L4_ENCODER_OFFLOAD or "on",
        "prompt_upsampler": L4_PROMPT_UPSAMPLER or "auto",
    }
    try:
        import torch
    except Exception:
        torch = None

    # 1. --fast FP8 / TF32 矩阵乘加速
    if L4_FAST_FP8_MATMUL in {"on", "1", "true", "auto"} and torch is not None:
        try:
            if hasattr(torch.backends, "cuda") and hasattr(torch.backends.cuda, "matmul"):
                torch.backends.cuda.matmul.allow_tf32 = True
            if hasattr(torch.backends, "cudnn"):
                torch.backends.cudnn.allow_tf32 = True
            if hasattr(torch, "set_float32_matmul_precision"):
                torch.set_float32_matmul_precision("high")
            state["fast_fp8_matmul"] = "on"
        except Exception as exc:
            print(f"[星穹多模态] 警告：启用 fast FP8/TF32 matmul 失败：{type(exc).__name__}: {exc}", flush=True)

    # 2. VAE 分块解码（默认全开，防 1MP/2K 峰值爆显存）
    vae = getattr(pipe, "vae", None)
    if vae is not None and L4_VAE_TILING != "off":
        if hasattr(vae, "enable_tiling"):
            try:
                vae.enable_tiling()
                state["vae_tiling"] = "on"
            except Exception:
                pass
        if hasattr(vae, "enable_slicing"):
            try:
                vae.enable_slicing()
            except Exception:
                pass

    # 3. SageAttention 加速（Qwen-Image 系列默认强制守卫防黑图，仅显式 force 才放行）
    if L4_SAGE_ATTENTION in {"on", "force"}:
        if _is_qwen_image_family(repo_id) and L4_SAGE_ATTENTION != "force":
            print("[星穹多模态] 安全护栏：检测到 Qwen-Image 系列模型，已自动关闭 SageAttention 防止黑图伪影（经单卡实测验证后方可手动开启）", flush=True)
            state["sage_attention"] = "blocked_qwen_black_image_guard"
        else:
            try:
                import sageattention  # noqa: F401
                if hasattr(pipe, "transformer") and hasattr(pipe.transformer, "set_attention_backend"):
                    pipe.transformer.set_attention_backend("sage")
                    state["sage_attention"] = "on"
                else:
                    state["sage_attention"] = "available_passthrough"
            except Exception:
                state["sage_attention"] = "fallback_sdpa"

    # 4. 可选加速 LoRA（如 Qwen-Image-2512 + Lightning 8 步 LoRA）
    if L4_LORA_REPO and hasattr(pipe, "load_lora_weights"):
        try:
            lora_kw: Dict[str, Any] = {}
            if L4_LORA_WEIGHT:
                lora_kw["weight_name"] = L4_LORA_WEIGHT
            pipe.load_lora_weights(L4_LORA_REPO, **lora_kw)
            if hasattr(pipe, "fuse_lora"):
                try:
                    pipe.fuse_lora()
                except Exception:
                    pass
            state["lora_loaded"] = L4_LORA_REPO
        except Exception as lora_exc:
            print(f"[星穹多模态] 警告：加载加速 LoRA {L4_LORA_REPO} 失败：{type(lora_exc).__name__}: {lora_exc}", flush=True)

    # 5. 可选 TeaCache（默认关）
    if L4_TEACACHE == "on":
        if hasattr(pipe, "enable_teacache"):
            try:
                pipe.enable_teacache()
                state["teacache"] = "on"
            except Exception as tc_exc:
                print(f"[星穹多模态] 警告：TeaCache 启用失败，保持标准采样：{type(tc_exc).__name__}: {tc_exc}", flush=True)
        else:
            state["teacache"] = "unsupported_ignored"

    # 6. 可选 torch.compile（默认关，避免首次冷启动数分钟编译卡顿）
    if L4_TORCH_COMPILE == "on" and torch is not None and callable(getattr(torch, "compile", None)):
        backbone = getattr(pipe, "transformer", None) or getattr(pipe, "unet", None)
        if backbone is not None:
            try:
                compiled = torch.compile(backbone, mode="reduce-overhead", fullgraph=False)
                if getattr(pipe, "transformer", None) is not None:
                    pipe.transformer = compiled
                else:
                    pipe.unet = compiled
                state["torch_compile"] = "on"
            except Exception as cmp_exc:
                print(f"[星穹多模态] 警告：torch.compile 编译回退原生执行：{type(cmp_exc).__name__}: {cmp_exc}", flush=True)

    _L4_RUNTIME_FLAGS.clear()
    _L4_RUNTIME_FLAGS.update(state)
    print(f"[星穹多模态] L4 优化参数就绪（kind={kind}）：{json.dumps(state, ensure_ascii=False)}", flush=True)
    return state


def _apply_l4_image_call_kwargs(kw: Dict[str, Any], repo_id: str, pipe_kind: str) -> None:
    """在单次生图推理前补齐固化 sigma 时间步表与引擎默认步数约束。"""
    sigmas = _parse_fixed_sigmas(L4_FIXED_SIGMAS_RAW)
    if sigmas:
        req_steps = kw.get("num_inference_steps")
        if req_steps is None or int(req_steps) == len(sigmas):
            kw["sigmas"] = sigmas
            kw["num_inference_steps"] = len(sigmas)
    low = (repo_id or "").strip().lower()
    if "ming-image" in low or pipe_kind in {"ming_image", "comfy_ming_image"}:
        if kw.get("num_inference_steps") is None:
            kw["num_inference_steps"] = 12


def _module_param_bytes(mod: Any) -> int:
    if mod is None or not hasattr(mod, "parameters"):
        return 0
    total = 0
    try:
        for p in mod.parameters():
            total += int(p.numel()) * int(p.element_size())
    except Exception:
        return 0
    return total


def _apply_l4_fast_partial_residency(pipe: Any, free_gb: float, torch_mod: Any) -> bool:
    """L4 24GB 专属提速：主干 DiT 与 VAE 常驻显存，仅将文本编码器分时卸载，消除每图 12GB+ PCIe 往返开销。"""
    if L4_ENCODER_OFFLOAD == "off" or not torch_mod.cuda.is_available() or free_gb < 17.5:
        return False
    backbone = getattr(pipe, "transformer", None)
    vae = getattr(pipe, "vae", None)
    te_names = [n for n in ("text_encoder", "text_encoder_2", "text_encoder_3") if getattr(pipe, n, None) is not None]
    if backbone is None or not te_names:
        return False
    dit_gb = (_module_param_bytes(backbone) + _module_param_bytes(vae)) / (1024 ** 3)
    max_te_gb = max((_module_param_bytes(getattr(pipe, n, None)) for n in te_names), default=0) / (1024 ** 3)
    # 必须同时满足常驻主干上限（<=14.5 GiB）与为最大单块待卸载文本编码器预留足够执行空间（>= max(6.0, max_te_gb + 2.5) GiB），
    # 防止在 L4 首张推理将整块文本编码器搬入显存时触发 CUDA OOM。
    safe_dit_cap = min(14.5, free_gb - max(6.0, max_te_gb + 2.5))
    if dit_gb <= 0.5 or dit_gb > safe_dit_cap:
        return False
    try:
        from accelerate import cpu_offload
        backbone.to("cuda")
        if vae is not None:
            vae.to("cuda")
        for tn in te_names:
            cpu_offload(getattr(pipe, tn), execution_device=torch_mod.device("cuda:0"))
        print(
            f"[星穹多模态] 已启用 L4 极速部分常驻：DiT+VAE（{dit_gb:.2f} GiB）直驻 GPU，仅卸载 {', '.join(te_names)}（最大文本编码器 {max_te_gb:.2f} GiB，剩余显存余量约 {free_gb - dit_gb:.1f} GiB）",
            flush=True,
        )
        return True
    except Exception as exc:
        print(f"[星穹多模态] L4 部分常驻初始化回退标准 CPU 卸载：{type(exc).__name__}: {exc}", flush=True)
        try:
            backbone.to("cpu")
            if vae is not None:
                vae.to("cpu")
        except Exception:
            pass
        if callable(globals().get("_release_gpu_memory")):
            _release_gpu_memory()
        return False


def _load_l4_gguf_image_pipeline(model_dir: str, dtype: Any, torch_mod: Any) -> Tuple[Any, str]:
    """原生 Diffusers 加载社区 GGUF 生图权重（如 Qwen-Image-2512 Q4_K_M）并自动挂载配套基座与加速 LoRA。"""
    _assert_non_blackwell_nvfp4_blocked(L4_QUANT_TAG, MODEL_ID)
    from diffusers import GGUFQuantizationConfig, QwenImagePipeline, QwenImageTransformer2DModel
    ggufs = sorted(Path(model_dir).rglob("*.gguf"))
    if not ggufs:
        raise RuntimeError(f"未在 {model_dir} 找到 GGUF 权重文件，请检查 allow_patterns 或网络下载日志")
    gguf_file = ggufs[0]
    base_repo = (os.environ.get("NEXUS_MM_BASE_REPO") or "Qwen/Qwen-Image-2512").strip()
    print(f"[星穹多模态] 正在通过原生 Diffusers GGUF 加载主干 {gguf_file.name} 并装配配套组件 {base_repo}...", flush=True)
    transformer = QwenImageTransformer2DModel.from_single_file(
        str(gguf_file),
        config=base_repo,
        subfolder="transformer",
        quantization_config=GGUFQuantizationConfig(compute_dtype=dtype),
        torch_dtype=dtype,
    )
    pipe = QwenImagePipeline.from_pretrained(
        base_repo,
        transformer=transformer,
        torch_dtype=dtype,
        ignore_patterns=["transformer/*"],
    )
    # 必须先完成 LoRA 挂载与优化参数注入，再挂载 CPU 卸载钩子或部分常驻，
    # 否则 GGUF 量化层无法 fuse_lora 时新增的 LoRA 权重将滞留 CPU 引发 cuda:0/cpu 设备不一致崩溃。
    _apply_l4_image_optimizations(pipe, MODEL_ID, "qwen_image_2512_gguf")
    if torch_mod.cuda.is_available():
        free_gb = 0.0
        try:
            free_gb = torch_mod.cuda.mem_get_info(0)[0] / (1024 ** 3)
        except Exception:
            free_gb = 0.0
        if not _apply_l4_fast_partial_residency(pipe, free_gb, torch_mod):
            if hasattr(pipe, "enable_model_cpu_offload"):
                pipe.enable_model_cpu_offload()
            else:
                pipe.to("cuda")
    return pipe, "qwen_image_2512_gguf"


def _detect_l4_audio_kind(hint: str, repo_id: str) -> str:
    h = (hint or "").strip().lower()
    if h in {"zonos3_mini", "ming3_tts", "acestep15_xl_turbo", "fish_s2_pro"}:
        return h
    low = (repo_id or "").strip().lower()
    if "zonos3" in low:
        return "zonos3_mini"
    if "ming-3.0-tts" in low or "ming_3.0_tts" in low:
        return "ming3_tts"
    if "acestep-v15-xl-turbo" in low or "ace-step-v15-xl-turbo" in low:
        return "acestep15_xl_turbo"
    if "fishaudio/s2-pro" in low or low.endswith("/s2-pro"):
        return "fish_s2_pro"
    return ""


def _load_l4_audio_flagship_locked(kind: str) -> Tuple[Any, str]:
    import torch
    device = "cuda:0" if torch.cuda.is_available() else "cpu"
    dtype = _pick_torch_dtype() if callable(globals().get("_pick_torch_dtype")) else (torch.bfloat16 if torch.cuda.is_available() else torch.float32)

    if kind == "acestep15_xl_turbo":
        from acestep.handler import AceStepHandler
        free_gb = 0.0
        if torch.cuda.is_available():
            try:
                free_gb = torch.cuda.mem_get_info(0)[0] / (1024 ** 3)
            except Exception:
                free_gb = 0.0
        # 官方口径：ACE-Step 1.5 XL Turbo 加 planner 需 >=24GB；L4（可用 22.49 GiB）自动开启 CPU 分时卸载并禁用常驻大模型 planner
        use_offload = free_gb < 24.0
        dit = AceStepHandler()
        dit.initialize_service(
            project_root=MODEL_DIR,
            config_path=MODEL_DIR,
            device=device,
            offload_to_cpu=use_offload,
            quantization="int8_weight_only" if (use_offload and L4_QUANT_TAG in {"int8", "int8_offload", ""}) else None,
        )
        print(f"[星穹多模态] ACE-Step 1.5 XL Turbo 已加载（free_gb={free_gb:.1f}, offload={use_offload}, planner=off_on_l4）", flush=True)
        return {"dit": dit, "llm": None, "offload": use_offload}, "acestep15"

    if kind == "zonos3_mini":
        from transformers import AutoModel, AutoProcessor
        proc = AutoProcessor.from_pretrained(MODEL_DIR, trust_remote_code=TRUST_REMOTE_CODE)
        model = AutoModel.from_pretrained(MODEL_DIR, torch_dtype=dtype, trust_remote_code=TRUST_REMOTE_CODE).to(device)
        model.eval()
        return {"model": model, "processor": proc, "device": device, "sr": 44100}, "zonos3_mini"

    if kind == "ming3_tts":
        from transformers import AutoModel, AutoTokenizer
        tok = AutoTokenizer.from_pretrained(MODEL_DIR, trust_remote_code=TRUST_REMOTE_CODE)
        model = AutoModel.from_pretrained(MODEL_DIR, torch_dtype=dtype, trust_remote_code=TRUST_REMOTE_CODE).to(device)
        model.eval()
        return {"model": model, "tokenizer": tok, "device": device, "sr": 24000}, "ming3_tts"

    if kind == "fish_s2_pro":
        from transformers import AutoModel, AutoProcessor
        proc = AutoProcessor.from_pretrained(MODEL_DIR, trust_remote_code=TRUST_REMOTE_CODE)
        model = AutoModel.from_pretrained(MODEL_DIR, torch_dtype=dtype, trust_remote_code=TRUST_REMOTE_CODE).to(device)
        model.eval()
        return {"model": model, "processor": proc, "device": device, "sr": 44100}, "fish_s2_pro"

    raise RuntimeError(f"未知的 L4 音频旗舰类型：{kind}")


def _run_l4_audio_flagship_inner(pipe: Any, kind: str, req: Any, req_steps: Optional[int], ref_path: Optional[str], ref_text: str) -> Optional[bytes]:
    if kind not in {"zonos3_mini", "ming3_tts", "fish_s2_pro"}:
        return None
    import torch
    model, device, sr = pipe["model"], pipe["device"], int(pipe.get("sr") or 24000)
    gen_fn = getattr(model, "generate_speech", None) or getattr(model, "generate", None)
    if not callable(gen_fn):
        raise HTTPException(status_code=502, detail=f"{kind} 模型未暴露标准语音合成方法")
    call_kw: Dict[str, Any] = {"text": req.input}
    if ref_path:
        call_kw["reference_audio"] = ref_path
        if ref_text:
            call_kw["reference_text"] = ref_text
    if getattr(req, "instructions", None):
        call_kw["instructions"] = req.instructions
    if getattr(req, "seed", None) is not None:
        call_kw["seed"] = int(req.seed)
    filtered = _filter_kwargs_for_callable(gen_fn, call_kw) if callable(globals().get("_filter_kwargs_for_callable")) else call_kw
    with torch.no_grad():
        out = gen_fn(**filtered)
    wav_arr = out[0] if isinstance(out, (list, tuple)) else out
    if hasattr(wav_arr, "detach"):
        wav_arr = wav_arr.detach().cpu().float().numpy()
    return _pcm_to_wav_bytes(wav_arr, sr)
