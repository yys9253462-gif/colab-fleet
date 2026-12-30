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
_L4_DETECTED_FREE_GB: float = 0.0
_L4_OFFLOAD_ENC_ATTRS = ("pe", "prompt_enhancer", "text_encoder", "text_encoder_2", "text_encoder_3")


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


def _assert_non_blackwell_nvfp4_blocked(quant_tag: str, repo_id: str, cc_major: Optional[int] = None) -> None:
    sig = f"{quant_tag} {repo_id}".lower()
    if "nvfp4" not in sig:
        return
    if cc_major is not None:
        if 0 < int(cc_major) < 10:
            raise RuntimeError(
                f"[星穹多模态] 硬件架构拦截：当前 GPU 算力 {int(cc_major)}.x 非 Blackwell（sm_100+），禁止加载 NVFP4 量化模型（L4 请改选 INT8-convrot / FP8 / GGUF Q4 档位）"
            )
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
    """兼容旧调用入口：转发至统一生命周期收尾函数 _finalize_image_pipeline（保留 Qwen 黑图守卫 blocked_qwen_black_image_guard）。"""
    fin = globals().get("_finalize_image_pipeline")
    if callable(fin):
        return fin(pipe, repo_id, None, 0.0, 0, kind=kind)
    _assert_non_blackwell_nvfp4_blocked(L4_QUANT_TAG, repo_id)
    state: Dict[str, Any] = {
        "sage_attention": "blocked_qwen_black_image_guard" if (_is_qwen_image_family(repo_id) and L4_SAGE_ATTENTION == "on") else "off",
        "fast_fp8_matmul": "off",
        "torch_compile": "off",
        "teacache": "off",
        "vae_tiling": L4_VAE_TILING or "on",
        "encoder_offload": L4_ENCODER_OFFLOAD or "on",
        "prompt_upsampler": L4_PROMPT_UPSAMPLER or "auto",
    }
    _L4_RUNTIME_FLAGS.clear()
    _L4_RUNTIME_FLAGS.update(state)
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
    """精确汇总模块真实物理参数字节数，兼容 torchao AffineQuantizedTensor 等张量子类（绝不按逻辑 BF16 虚报 2 倍体积）。"""
    if mod is None or not hasattr(mod, "parameters"):
        return 0

    def _tensor_bytes(t: Any, seen: set, depth: int = 0) -> int:
        if t is None or depth > 5:
            return 0
        tid = id(t)
        if tid in seen:
            return 0
        seen.add(tid)
        cls = type(t)
        cls_mod = getattr(cls, "__module__", "")
        cls_name = getattr(cls, "__name__", "")
        if cls_mod == "torch" and cls_name == "Tensor":
            return int(t.numel()) * int(t.element_size())
        # 优先按 PyTorch/torchao 张量子类标准协议 __tensor_flatten__ 拆解底层张量，绝不误触 AffineQuantizedTensor.data
        flatten_fn = getattr(t, "__tensor_flatten__", None)
        if callable(flatten_fn):
            try:
                flat = flatten_fn()
                if isinstance(flat, (tuple, list)) and flat and isinstance(flat[0], (list, tuple)):
                    sub = 0
                    for attr_name in flat[0]:
                        child = getattr(t, attr_name, None)
                        if child is not None and child is not t:
                            sub += _tensor_bytes(child, seen, depth + 1)
                    if sub > 0:
                        return sub
            except Exception:
                pass
        # 拆解 AffineQuantizedTensor.tensor_impl 底层布局实现
        impl = getattr(t, "tensor_impl", None)
        if impl is not None and impl is not t:
            sub = _tensor_bytes(impl, seen, depth + 1)
            if sub > 0:
                return sub
        # 拆解量化底层存储字段；对 torch.Tensor 子类仅允许读取实例 __dict__ 中的 data，避免触发基类 .data 浅拷贝检查
        is_torch_tensor = cls_mod == "torch" or any(
            getattr(b, "__module__", "") == "torch" and getattr(b, "__name__", "") == "Tensor" for b in cls.__mro__
        )
        inst_dict = getattr(t, "__dict__", None)
        q_attrs = ("float8_data", "int_data", "qdata", "packed_weight", "scale", "scales", "zero_point", "zero_points")
        if not is_torch_tensor or (isinstance(inst_dict, dict) and "data" in inst_dict):
            q_attrs = ("float8_data", "int_data", "qdata", "packed_weight", "data", "scale", "scales", "zero_point", "zero_points")
        sub = 0
        found = False
        for fname in q_attrs:
            child = getattr(t, fname, None)
            if child is None or child is t:
                continue
            if (hasattr(child, "numel") and hasattr(child, "element_size")) or hasattr(child, "tensor_impl") or callable(getattr(child, "__tensor_flatten__", None)):
                found = True
                sub += _tensor_bytes(child, seen, depth + 1)
        if found and sub > 0:
            return sub
        if hasattr(t, "numel") and hasattr(t, "element_size"):
            return int(t.numel()) * int(t.element_size())
        return 0

    total = 0
    try:
        params = mod.parameters()
    except Exception:
        return 0
    for p in params:
        try:
            total += _tensor_bytes(p, set(), 0)
        except Exception:
            try:
                total += int(p.numel()) * int(p.element_size())
            except Exception:
                pass
    return total


def _can_torchao_fp8_stay_gpu_resident(pipe: Any, free_gb: float, torch_mod: Any, load_opts: Optional[Dict[str, Any]] = None) -> Tuple[bool, str]:
    """量化前置预判：torchao AffineQuantizedTensor 与 accelerate CPU offload 不兼容，仅当量化后主干能常驻 GPU（整卡或 L4 部分常驻）时才允许量化。"""
    if torch_mod is None or not hasattr(torch_mod, "cuda") or not torch_mod.cuda.is_available():
        return False, "no_cuda"
    backbone = getattr(pipe, "transformer", None)
    if backbone is None:
        return False, "no_transformer"
    if free_gb <= 0.0:
        return False, "unknown_vram"
    tf_bf16_gb = _module_param_bytes(backbone) / (1024 ** 3)
    if tf_bf16_gb <= 0.0:
        return False, "unknown_weight_size"
    vae_gb = _module_param_bytes(getattr(pipe, "vae", None)) / (1024 ** 3)
    enc_attrs = globals().get("_L4_OFFLOAD_ENC_ATTRS") or ("pe", "prompt_enhancer", "text_encoder", "text_encoder_2", "text_encoder_3")
    enc_names = [n for n in enc_attrs if getattr(pipe, n, None) is not None]
    enc_gbs = [_module_param_bytes(getattr(pipe, n, None)) / (1024 ** 3) for n in enc_names]
    est_dit_vae_gb = tf_bf16_gb * 0.55 + vae_gb
    est_total_gb = est_dit_vae_gb + sum(enc_gbs)
    if (L4_ENCODER_OFFLOAD == "off" and free_gb >= est_total_gb * 1.25 + 3.0) or (free_gb > max(est_total_gb * 1.6 + 6.0, est_total_gb + 12.0)):
        return True, "gpu_resident"
    if not enc_names and free_gb >= est_dit_vae_gb + 4.0:
        return True, "gpu_resident_no_enc"
    if L4_ENCODER_OFFLOAD != "off" and free_gb >= 17.5 and enc_names:
        max_te_gb = max(enc_gbs, default=0.0)
        safe_dit_cap = min(14.5, free_gb - max(6.0, max_te_gb + 2.5))
        if 0.5 < est_dit_vae_gb <= safe_dit_cap:
            return True, "l4_partial_residency"
    return False, f"est_fp8_dit={est_dit_vae_gb:.2f}GiB,free={free_gb:.1f}GiB"


def _apply_l4_fast_partial_residency(pipe: Any, free_gb: float, torch_mod: Any) -> bool:
    """L4 24GB 专属提速：主干 DiT 与 VAE 永久直驻显存，仅将文本编码器与内置扩写器（pe/prompt_enhancer）分时卸载，消除每图 12GB+ PCIe 往返开销。"""
    if L4_ENCODER_OFFLOAD == "off" or not torch_mod.cuda.is_available() or free_gb < 17.5:
        return False
    backbone = getattr(pipe, "transformer", None)
    vae = getattr(pipe, "vae", None)
    enc_attrs = globals().get("_L4_OFFLOAD_ENC_ATTRS") or ("pe", "prompt_enhancer", "text_encoder", "text_encoder_2", "text_encoder_3")
    te_names = [n for n in enc_attrs if getattr(pipe, n, None) is not None]
    if backbone is None or not te_names:
        return False
    dit_gb = (_module_param_bytes(backbone) + _module_param_bytes(vae)) / (1024 ** 3)
    max_te_gb = max((_module_param_bytes(getattr(pipe, n, None)) for n in te_names), default=0) / (1024 ** 3)
    # 必须同时满足常驻主干上限（<=14.5 GiB）与为最大单块待卸载编码器/扩写器预留足够执行空间（>= max(6.0, max_te_gb + 2.5) GiB），
    # 防止在 L4 首张推理将整块文本编码器搬入显存时触发 CUDA OOM。
    safe_dit_cap = min(14.5, free_gb - max(6.0, max_te_gb + 2.5))
    if dit_gb <= 0.5 or dit_gb > safe_dit_cap:
        return False
    try:
        import accelerate as _acc_mod
        cpu_offload = _acc_mod.cpu_offload
        cpu_offload_with_hook = getattr(_acc_mod, "cpu_offload_with_hook", None)
        exec_dev = torch_mod.device("cuda:0")
        backbone.to("cuda")
        if vae is not None:
            vae.to("cuda")
        for tn in te_names:
            comp = getattr(pipe, tn)
            # 自回归提示词扩写器（pe/prompt_enhancer）单次扩写需多次 forward，使用 cpu_offload_with_hook 整轮上卡并在 generate 结束立即卸载
            if tn in {"pe", "prompt_enhancer"} and callable(cpu_offload_with_hook) and callable(getattr(comp, "generate", None)):
                comp, pe_hook = cpu_offload_with_hook(comp, execution_device=exec_dev)
                if not getattr(comp.generate, "_nexus_pe_offload_wrapped", False):
                    orig_gen = comp.generate
                    def _wrapped_pe_gen(*args, _orig=orig_gen, _hk=pe_hook, _tm=torch_mod, **kwargs):
                        try:
                            return _orig(*args, **kwargs)
                        finally:
                            try:
                                _hk.offload()
                            except Exception:
                                pass
                            try:
                                if hasattr(_tm, "cuda") and _tm.cuda.is_available():
                                    _tm.cuda.empty_cache()
                            except Exception:
                                pass
                    _wrapped_pe_gen._nexus_pe_offload_wrapped = True
                    comp.generate = _wrapped_pe_gen
            else:
                cpu_offload(comp, execution_device=exec_dev)
        print(
            f"[星穹多模态] 已启用 L4 极速部分常驻：DiT+VAE（{dit_gb:.2f} GiB）直驻 GPU，仅分时卸载 {', '.join(te_names)}（最大辅助块 {max_te_gb:.2f} GiB，剩余显存余量约 {free_gb - dit_gb:.1f} GiB）",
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
    """原生 Diffusers GGUF 单文件生图加载器：优先使用本地 _aux_base 并按 model_index.json 反射主干与管线类，统一走 _finalize_image_pipeline。"""
    det_fn = globals().get("_detect_gpu_cc_and_free_gb")
    cc_major, free_gb = det_fn(torch_mod) if callable(det_fn) else (0, 0.0)
    chk_fn = globals().get("_assert_image_hardware_compat")
    if callable(chk_fn):
        chk_fn(L4_QUANT_TAG, MODEL_ID, cc_major)
    else:
        _assert_non_blackwell_nvfp4_blocked(L4_QUANT_TAG, MODEL_ID, cc_major=cc_major)
    import diffusers as _df_mod
    from diffusers import GGUFQuantizationConfig
    ggufs = sorted(Path(model_dir).rglob("*.gguf"))
    if not ggufs:
        raise RuntimeError(f"未在 {model_dir} 找到 GGUF 权重文件，请检查 allow_patterns 或网络下载日志")
    gguf_file = ggufs[0]
    raw_base = (os.environ.get("NEXUS_MM_BASE_REPO") or "Qwen/Qwen-Image-2512").strip()
    res_base = globals().get("_resolve_local_base_source")
    base_repo = res_base(model_dir, raw_base) if callable(res_base) else raw_base
    tf_cls_name, pipe_cls_name = "QwenImageTransformer2DModel", "QwenImagePipeline"
    idx_file = Path(base_repo) / "model_index.json"
    if idx_file.is_file():
        try:
            idx_doc = json.loads(idx_file.read_text(encoding="utf-8"))
            if isinstance(idx_doc, dict):
                if isinstance(idx_doc.get("_class_name"), str) and idx_doc["_class_name"]:
                    pipe_cls_name = idx_doc["_class_name"]
                tf_spec = idx_doc.get("transformer")
                if isinstance(tf_spec, list) and len(tf_spec) >= 2 and isinstance(tf_spec[1], str):
                    tf_cls_name = tf_spec[1]
        except Exception:
            pass
    tf_cls = getattr(_df_mod, tf_cls_name, None) or getattr(_df_mod, "QwenImageTransformer2DModel")
    pipe_cls = getattr(_df_mod, pipe_cls_name, None) or getattr(_df_mod, "DiffusionPipeline")
    print(f"[星穹多模态] 正在通过原生 Diffusers GGUF 加载主干 {gguf_file.name}（类={tf_cls.__name__}，底座={base_repo}）...", flush=True)
    transformer = tf_cls.from_single_file(
        str(gguf_file),
        config=base_repo,
        subfolder="transformer",
        quantization_config=GGUFQuantizationConfig(compute_dtype=dtype),
        torch_dtype=dtype,
    )
    pipe = pipe_cls.from_pretrained(
        base_repo,
        transformer=transformer,
        torch_dtype=dtype,
        ignore_patterns=["transformer/*"],
    )
    out_kind = "qwen_image_2512_gguf" if ("2512" in MODEL_ID.lower() or globals().get("PIPELINE_KIND_HINT") == "qwen_image_2512_gguf") else "diffusers_gguf"
    fin_fn = globals().get("_finalize_image_pipeline")
    if callable(fin_fn):
        fin_fn(pipe, MODEL_ID, dtype, free_gb, cc_major, kind=out_kind, model_dir=model_dir, is_prequantized=True, torch_mod=torch_mod)
    else:
        _apply_l4_image_optimizations(pipe, MODEL_ID, out_kind)
        if torch_mod.cuda.is_available() and not _apply_l4_fast_partial_residency(pipe, free_gb, torch_mod):
            if hasattr(pipe, "enable_model_cpu_offload"):
                pipe.enable_model_cpu_offload()
            else:
                pipe.to("cuda")
    return pipe, out_kind


def _detect_l4_audio_kind(hint: str, repo_id: str) -> str:
    h = (hint or "").strip().lower()
    if h == "acestep15_xl_turbo_diffusers":
        return ""
    if h in {"zonos3_mini", "ming3_tts", "acestep15_xl_turbo", "fish_s2_pro"}:
        return h
    low = (repo_id or "").strip().lower()
    if "acestep-v15-xl-turbo-diffusers" in low:
        return ""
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
        res_repo = globals().get("_resolve_repo_root")
        ens_path = globals().get("_ensure_sys_path")
        if callable(res_repo) and callable(ens_path):
            repo_root = res_repo("NEXUS_ACESTEP_DIR", "ACE-Step-1.5")
            if repo_root is not None:
                ens_path([repo_root])
        from acestep.handler import AceStepHandler
        free_gb = 0.0
        if torch.cuda.is_available():
            try:
                free_gb = torch.cuda.mem_get_info(0)[0] / (1024 ** 3)
            except Exception:
                free_gb = 0.0
        # 官方口径：ACE-Step 1.5 XL Turbo 加 planner 需 >=24GB；L4（可用 22.49 GiB）自动开启 CPU 分时卸载并禁用常驻大模型 planner
        use_offload = free_gb < 24.0
        cfg_name = "acestep-v15-xl-turbo" if (Path(MODEL_DIR) / "acestep-v15-xl-turbo").is_dir() else (
            "acestep-v15-turbo" if (Path(MODEL_DIR) / "acestep-v15-turbo").is_dir() else MODEL_DIR
        )
        dit = AceStepHandler()
        init_kw: Dict[str, Any] = {
            "project_root": MODEL_DIR,
            "config_path": cfg_name,
            "device": device,
            "offload_to_cpu": use_offload,
            "quantization": "int8_weight_only" if (use_offload and L4_QUANT_TAG in {"int8", "int8_offload", ""}) else None,
        }
        try:
            dit.initialize_service(**init_kw)
        except TypeError:
            dit.initialize_service(project_root=MODEL_DIR, config_path=cfg_name, device=device)
        print(f"[星穹多模态] ACE-Step 1.5 XL Turbo 已加载（cfg={cfg_name}, free_gb={free_gb:.1f}, offload={use_offload}, planner=off_on_l4）", flush=True)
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
