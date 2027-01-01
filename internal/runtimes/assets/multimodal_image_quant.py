# 星穹算力台二代：Diffusers 生图统一量化加载与有序 L4 加速生命周期模块
# 覆盖四条生图管线（标准 Diffusers、通用 GGUF 单文件、模块化旗舰、bnb-4bit），
# 严格按「硬件拦截 -> LoRA -> 在线 FP8 量化 -> SageAttention -> 步间缓存 -> 设备放置 -> VAE 分块 -> 编译预热」顺序收尾。

L4_DEFAULT_GUIDANCE_SCALE = (os.environ.get("NEXUS_MM_DEFAULT_GUIDANCE_SCALE") or "").strip()
L4_BASE_REPO = (os.environ.get("NEXUS_MM_BASE_REPO") or "").strip()


def _parse_default_guidance_scale(raw: Optional[str] = None) -> Optional[float]:
    import math
    if raw is None:
        base_raw = globals().get("L4_DEFAULT_GUIDANCE_SCALE") or ""
        val = (str(base_raw) if str(base_raw).strip() else (os.environ.get("NEXUS_MM_DEFAULT_GUIDANCE_SCALE") or "")).strip()
    else:
        val = str(raw).strip()
    if not val: return None
    try: num = float(val)
    except ValueError: return None
    return num if (math.isfinite(num) and 0.0 <= num <= 30.0) else None


def _detect_gpu_cc_and_free_gb(torch_mod: Any) -> Tuple[int, float]:
    cc_major, free_gb = 0, 0.0
    if torch_mod is None: return cc_major, free_gb
    try:
        if hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available():
            cc_major = int(torch_mod.cuda.get_device_capability(0)[0])
            free_gb = torch_mod.cuda.mem_get_info(0)[0] / (1024 ** 3)
    except Exception:
        pass
    return cc_major, free_gb


def _assert_image_hardware_compat(quant_tag: str, repo_id: str, cc_major: int) -> None:
    """硬件架构前置护栏：NVFP4 严禁低于 sm_100，FP8 量化严禁低于 sm_80（如 T4/V100）。"""
    sig = f"{quant_tag or ''} {repo_id or ''}".lower()
    if "nvfp4" in sig and 0 < cc_major < 10:
        raise RuntimeError(f"[星穹多模态] 硬件架构拦截：当前 GPU 算力 sm_{cc_major}x 非 Blackwell（sm_100+），禁止加载 NVFP4 量化生图模型（L4 请改选 INT8-ConvRot / FP8 / GGUF 档位）")
    if "fp8" in (quant_tag or "").lower() and 0 < cc_major < 8:
        raise RuntimeError(f"[星穹多模态] 硬件架构拦截：当前 GPU 算力 sm_{cc_major}x 低于 sm_80（T4/V100 不支持 FP8 硬件加速），请改选 BF16/FP16 或 GGUF 量化档位")


def _resolve_local_lora_source(model_dir: str, lora_repo: str, lora_weight: str) -> Tuple[str, Optional[str]]:
    """按仓库身份隔离目录优先读取预下载 LoRA 并核验元信息，严防换仓同名权重误用旧仓或显式缺件误落其他权重。"""
    import hashlib, re
    repo, weight = (lora_repo or "").strip(), (lora_weight or "").strip()
    if model_dir and repo:
        local_root = Path(model_dir) / "_aux_lora"
        if local_root.is_dir():
            slug = re.sub(r"[^A-Za-z0-9._-]+", "_", repo).strip("_")[:80] or "lora"
            scoped_dir = local_root / f"{slug}__{hashlib.sha256(repo.lower().encode('utf-8')).hexdigest()[:12]}"
            def _meta_repo(d: Path) -> str:
                mp = d / ".nexus_lora_meta.json"
                if mp.is_file() and not mp.is_symlink():
                    try: return str(json.loads(mp.read_text(encoding="utf-8")).get("repo_id") or "").strip()
                    except Exception: pass
                return ""
            if scoped_dir.is_dir():
                mrepo = _meta_repo(scoped_dir)
                if not mrepo or mrepo.lower() == repo.lower():
                    if weight:
                        if (scoped_dir / weight).is_file() and not (scoped_dir / weight).is_symlink(): return str(scoped_dir), weight
                        for p in sorted(scoped_dir.rglob("*.safetensors")):
                            if p.is_file() and not p.is_symlink():
                                rel = p.relative_to(scoped_dir).as_posix()
                                if rel == weight or rel.endswith("/" + weight): return str(scoped_dir), rel
                        return repo, weight
                    mp = scoped_dir / ".nexus_lora_meta.json"
                    sel_w = ""
                    if mp.is_file() and not mp.is_symlink():
                        try: sel_w = str(json.loads(mp.read_text(encoding="utf-8")).get("selected_weight") or "").strip()
                        except Exception: pass
                    if sel_w and (scoped_dir / sel_w).is_file() and not (scoped_dir / sel_w).is_symlink(): return str(scoped_dir), sel_w
                    st_files = sorted(p.relative_to(scoped_dir).as_posix() for p in scoped_dir.rglob("*.safetensors") if p.is_file() and not p.is_symlink())
                    if st_files: return str(scoped_dir), st_files[0]
                return repo, (weight or None)
            has_scoped = any(c.is_dir() and (c / ".nexus_lora_meta.json").is_file() for c in local_root.iterdir())
            root_mr = _meta_repo(local_root)
            if not has_scoped and (not root_mr or root_mr.lower() == repo.lower()):
                if weight:
                    return (str(local_root), weight) if ((local_root / weight).is_file() and not (local_root / weight).is_symlink()) else (repo, weight)
                flat_st = sorted(p.name for p in local_root.glob("*.safetensors") if p.is_file() and not p.is_symlink())
                if flat_st: return str(local_root), flat_st[0]
    return repo, (weight or None)


def _resolve_local_base_source(model_dir: str, base_repo: str) -> str:
    """优先复用启动期预下载落盘的 $MODEL_DIR/_aux_base 底座组件目录（须同时具备 model_index.json 与 transformer/config.json）。"""
    if model_dir:
        local_base = Path(model_dir) / "_aux_base"
        if local_base.is_dir() and (local_base / "model_index.json").is_file() and (local_base / "transformer" / "config.json").is_file():
            return str(local_base)
    return base_repo


def _warmup_compiled_image_pipe(pipe: Any, torch_mod: Any) -> str:
    """torch.compile 启用后执行一次 256x256 1 步轻量预热，消除首次用户生图编译超时。"""
    try:
        call_kw: Dict[str, Any] = {"prompt": "warmup", "width": 256, "height": 256, "num_inference_steps": 1}
        filt = globals().get("_filter_kwargs_for_callable")
        if callable(filt):
            call_kw = filt(pipe.__call__, call_kw)
        infer_ctx = getattr(torch_mod, "inference_mode", None)
        if callable(infer_ctx):
            with infer_ctx():
                pipe(**call_kw)
        else:
            pipe(**call_kw)
        return "ok"
    except Exception as exc:
        print(f"[星穹多模态] torch.compile 256x256 轻量预热跳过（不影响正式推理）：{type(exc).__name__}: {exc}", flush=True)
        return f"skipped:{type(exc).__name__}"


def _apply_diffusers_placement(
    pipe: Any,
    free_gb: float,
    torch_mod: Any,
    *,
    kind: str,
    model_dir: str,
    is_prequantized: bool,
    is_modular: bool,
    manager: Any,
    load_opts: Optional[Dict[str, Any]],
    torchao_quantized: bool = False,
) -> Tuple[str, bool, bool]:
    """按 encoder_offload 与显存余量放置管线，返回 (placement_tag, backbone_resident_gpu, sequential_offload)。"""
    has_cuda = bool(torch_mod is not None and hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available())
    if not has_cuda:
        return "cpu", False, False

    opts = load_opts or {}
    if is_modular:
        margin = "12GB" if kind == "modular_minimax_h3_image" else "8GB"
        if L4_ENCODER_OFFLOAD == "off" and free_gb >= 42.0 and hasattr(pipe, "to"):
            try:
                pipe.to("cuda")
                return "gpu_resident", True, False
            except Exception as exc:
                print(f"[星穹多模态] 模块化管线整卡驻留回退自动卸载：{type(exc).__name__}: {exc}", flush=True)
        if manager is not None and hasattr(manager, "enable_auto_cpu_offload"):
            manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin=margin)
            return f"modular_auto_offload:{margin}", False, False
        return "modular_default", False, False

    if kind == "bnb_diffusers":
        # bnb-4bit 已在加载阶段按 >=42GB device_map="cuda" 或 <42GB enable_model_cpu_offload 放置，严禁重复 .to("cuda")
        return ("bnb_gpu_resident", True, False) if free_gb >= 42.0 else ("bnb_model_cpu_offload", False, False)

    mod_bytes = globals().get("_module_param_bytes")
    total_gb = 0.0
    if callable(mod_bytes):
        for comp in ("transformer", "unet", "vae", "text_encoder", "text_encoder_2", "text_encoder_3", "pe", "prompt_enhancer"):
            total_gb += mod_bytes(getattr(pipe, comp, None)) / (1024 ** 3)
    eff_fn = globals().get("_effective_weight_size_gb")
    disk_gb = 0.0
    if model_dir and os.path.isdir(model_dir) and callable(eff_fn):
        try:
            disk_gb = float(eff_fn(model_dir, prefer_fp16=bool(opts.get("prefer_fp16_variant"))))
        except Exception:
            disk_gb = 0.0
    weight_gb = total_gb if (is_prequantized and total_gb > 0.5) else (disk_gb if disk_gb > 0.5 else total_gb)

    sdxl_fit = bool(opts.get("is_sdxl") and opts.get("prefer_fp16_variant") and weight_gb > 0 and free_gb >= weight_gb + 4.5)
    want_full_gpu = sdxl_fit or (
        L4_ENCODER_OFFLOAD == "off" and weight_gb > 0 and free_gb >= weight_gb * 1.25 + 3.0
    ) or (
        weight_gb > 0 and free_gb > max(weight_gb * 1.6 + 6.0, weight_gb + 12.0)
    )
    if want_full_gpu and hasattr(pipe, "to"):
        try:
            pipe.to("cuda")
            return "gpu_resident", True, False
        except RuntimeError as gpu_exc:
            if "out of memory" not in str(gpu_exc).lower():
                raise
            print(f"[星穹多模态] 整卡驻留遇显存吃紧，自动回退卸载策略：{gpu_exc}", flush=True)
            rel_fn = globals().get("_release_gpu_memory")
            if callable(rel_fn):
                rel_fn()

    fast_res = globals().get("_apply_l4_fast_partial_residency")
    if L4_ENCODER_OFFLOAD != "off" and callable(fast_res) and fast_res(pipe, free_gb, torch_mod):
        return "l4_partial_residency", True, False

    if torchao_quantized:
        # 纵深兜底：严禁将含 torchao AffineQuantizedTensor 的主干交给 accelerate model/sequential CPU offload（必崩于 aten._has_compatible_shallow_copy_type）
        if hasattr(pipe, "to"):
            pipe.to("cuda")
            return "torchao_gpu_resident_guarded", True, False
        raise RuntimeError("[星穹多模态] torchao FP8 主干无法常驻 GPU 且禁止进入 CPU offload")

    sys_ram = float(opts.get("sys_ram_gb") or 0.0)
    if 0.0 < sys_ram <= 20.0 and not opts.get("is_sdxl") and hasattr(pipe, "enable_sequential_cpu_offload"):
        print(f"[星穹多模态] 低系统内存（{sys_ram:.1f} GB <= 20 GB），启用逐层顺序卸载防 OOM-Killer 强杀", flush=True)
        pipe.enable_sequential_cpu_offload()
        return "sequential_cpu_offload", False, True
    if hasattr(pipe, "enable_model_cpu_offload"):
        pipe.enable_model_cpu_offload()
        return "model_cpu_offload", False, False
    if hasattr(pipe, "to"):
        pipe.to("cuda")
        return "gpu_resident", True, False
    return "unknown", False, False


def _finalize_image_pipeline(
    pipe: Any,
    repo_id: str,
    dtype: Any,
    free_gb: float,
    cc_major: int,
    *,
    kind: str = "diffusers",
    model_dir: str = "",
    is_prequantized: bool = False,
    is_modular: bool = False,
    manager: Any = None,
    load_opts: Optional[Dict[str, Any]] = None,
    default_steps: Optional[int] = None,
    torch_mod: Any = None,
) -> Dict[str, Any]:
    """统一收尾全部 4 条 Diffusers 生图管线，按正确生命周期应用量化、LoRA、加速与显存护栏。"""
    if torch_mod is None:
        try:
            import torch as _tmod
            torch_mod = _tmod
        except Exception:
            torch_mod = None
    if cc_major <= 0 or free_gb <= 0.0:
        det_cc, det_free = _detect_gpu_cc_and_free_gb(torch_mod)
        if cc_major <= 0:
            cc_major = det_cc
        if free_gb <= 0.0:
            free_gb = det_free
    if free_gb > 0.0:
        globals()["_L4_DETECTED_FREE_GB"] = float(free_gb)

    # 1. 硬件架构护栏：NVFP4 拦 < sm_100，FP8 拦 < sm_80
    _assert_image_hardware_compat(L4_QUANT_TAG, repo_id, cc_major)

    opts = load_opts or {}
    is_sdxl = bool(opts.get("is_sdxl")) or (getattr(pipe, "transformer", None) is None and getattr(pipe, "unet", None) is not None)
    eff_steps = int(default_steps if default_steps is not None else globals().get("DEFAULT_STEPS", 8))
    state: Dict[str, Any] = {
        "engine": kind,
        "quant_tag": L4_QUANT_TAG or "default",
        "fp8_quant": "off",
        "sage_attention": "off",
        "fast_fp8_matmul": "off",
        "teacache": "off",
        "vae_tiling": "off",
        "encoder_offload": L4_ENCODER_OFFLOAD or "on",
        "prompt_upsampler": L4_PROMPT_UPSAMPLER or "auto",
        "torch_compile": "off",
        "placement": "pending",
    }

    # 2. LoRA 加载（先于量化/上卡/卸载；优先本地 _aux_lora，仅非量化主干执行 fuse_lora 防设备错位）
    prequant = bool(
        is_prequantized
        or "gguf" in kind
        or "bnb" in kind
        or "bnb-4bit" in (repo_id or "").lower()
        or "fp8" in (repo_id or "").lower()
    )
    if L4_LORA_REPO and hasattr(pipe, "load_lora_weights"):
        src_path, w_name = _resolve_local_lora_source(model_dir or globals().get("MODEL_DIR", ""), L4_LORA_REPO, L4_LORA_WEIGHT)
        try:
            lora_kw: Dict[str, Any] = {"weight_name": w_name} if w_name else {}
            pipe.load_lora_weights(src_path, **lora_kw)
            state["lora_loaded"] = src_path
            if not prequant and hasattr(pipe, "fuse_lora"):
                try:
                    pipe.fuse_lora()
                    state["lora_fused"] = True
                except Exception:
                    state["lora_fused"] = False
            else:
                state["lora_fused"] = False
        except Exception as lora_exc:
            state["lora_loaded"] = f"failed:{type(lora_exc).__name__}"
            print(f"[星穹多模态] 警告：加载加速 LoRA {src_path} 失败：{type(lora_exc).__name__}: {lora_exc}", flush=True)

    # 3. 在线 FP8 权重量化（仅当量化后主干能常驻 GPU 时执行，彻底杜绝 AffineQuantizedTensor + model_cpu_offload 崩溃）
    torchao_applied = False
    if L4_QUANT_TAG in {"fp8", "fp8_torchao"}:
        if prequant:
            state["fp8_quant"] = "prequantized_native"
        elif getattr(pipe, "transformer", None) is not None:
            can_res_fn = globals().get("_can_torchao_fp8_stay_gpu_resident")
            can_stay, res_reason = can_res_fn(pipe, free_gb, torch_mod, opts) if callable(can_res_fn) else (True, "unchecked")
            if not can_stay:
                state["fp8_quant"] = "skipped_requires_gpu_residency"
                print(f"[星穹多模态] 护栏：主干 FP8 后仍无法满足 GPU 常驻条件（{res_reason}），前置跳过 torchao 量化并安全回退 BF16", flush=True)
            else:
                try:
                    from torchao.quantization import Float8WeightOnlyConfig, quantize_
                    quantize_(pipe.transformer, Float8WeightOnlyConfig())
                    state["fp8_quant"] = "torchao_fp8_weight_only"
                    prequant = True
                    torchao_applied = True
                except ImportError:
                    state["fp8_quant"] = "missing_torchao_fallback_bf16"
                    print("[星穹多模态] 提示：环境未安装 torchao，FP8 量化已诚实回退 BF16", flush=True)
                except Exception as q_exc:
                    state["fp8_quant"] = f"failed_fallback_bf16:{type(q_exc).__name__}"
                    print(f"[星穹多模态] 警告：torchao FP8 在线量化失败，回退 BF16：{type(q_exc).__name__}: {q_exc}", flush=True)
        else:
            state["fp8_quant"] = "unsupported_no_transformer"

    # 4. TF32 矩阵乘与 SageAttention2 真实接入（含 Qwen-Image 黑图守卫与 SM80 门槛）
    if L4_FAST_FP8_MATMUL in {"on", "1", "true", "auto"} and torch_mod is not None:
        try:
            if hasattr(torch_mod, "backends") and hasattr(torch_mod.backends, "cuda") and hasattr(torch_mod.backends.cuda, "matmul"):
                torch_mod.backends.cuda.matmul.allow_tf32 = True
            if hasattr(torch_mod, "backends") and hasattr(torch_mod.backends, "cudnn"):
                torch_mod.backends.cudnn.allow_tf32 = True
            if hasattr(torch_mod, "set_float32_matmul_precision"):
                torch_mod.set_float32_matmul_precision("high")
            state["fast_fp8_matmul"] = "tf32_high"
        except Exception as exc:
            print(f"[星穹多模态] 警告：启用 TF32 矩阵乘加速失败：{type(exc).__name__}: {exc}", flush=True)

    if L4_SAGE_ATTENTION in {"on", "force", "auto"}:
        if L4_SAGE_ATTENTION == "auto" and is_sdxl:
            state["sage_attention"] = "skipped_unet_sdxl"
        elif L4_SAGE_ATTENTION != "force" and 0 < cc_major < 8:
            state["sage_attention"] = "skipped_sm_below_80"
        elif _is_qwen_image_family(repo_id) and L4_SAGE_ATTENTION != "force":
            print("[星穹多模态] 安全护栏：Qwen-Image 系列默认阻断 SageAttention 防止黑图伪影", flush=True)
            state["sage_attention"] = "blocked_qwen_black_image_guard"
        else:
            try:
                import sageattention  # noqa: F401
                tf_mod = getattr(pipe, "transformer", None)
                if tf_mod is not None and hasattr(tf_mod, "set_attention_backend"):
                    try:
                        tf_mod.set_attention_backend("sage")
                        state["sage_attention"] = "on_forced" if L4_SAGE_ATTENTION == "force" else "on"
                    except Exception as sage_exc:
                        state["sage_attention"] = "fallback_sdpa"
                        print(f"[星穹多模态] 提示：Diffusers SageAttention 后端未激活（{type(sage_exc).__name__}: {sage_exc}），已优雅回退原生 SDPA", flush=True)
                else:
                    state["sage_attention"] = "available_passthrough"
            except Exception as imp_exc:
                state["sage_attention"] = "fallback_sdpa"
                print(f"[星穹多模态] 提示：未检测到可用 sageattention 扩展（{type(imp_exc).__name__}），已回退原生 SDPA", flush=True)

    # 5. TeaCache / First-Block Cache（低步数蒸馏 <=12 步硬拦截防糊图/黑图；彻底废除不存在的 pipe.enable_teacache）
    if L4_TEACACHE == "on":
        if eff_steps <= 12:
            state["teacache"] = "blocked_distilled_low_steps"
            print(f"[星穹多模态] 安全护栏：蒸馏低步数模型（steps={eff_steps}<=12）禁用步间缓存防糊图/黑图", flush=True)
        else:
            applied = False
            try:
                import diffusers as _df_cache
                hooks = getattr(_df_cache, "hooks", None)
                apply_fn = getattr(_df_cache, "apply_cache_on_pipe", None) or (getattr(hooks, "apply_cache_on_pipe", None) if hooks else None)
                cfg_cls = getattr(_df_cache, "FirstBlockCacheConfig", None) or (getattr(hooks, "FirstBlockCacheConfig", None) if hooks else None)
                if callable(apply_fn) and cfg_cls is not None:
                    apply_fn(pipe, cfg_cls(threshold=0.08))
                    state["teacache"] = "first_block_cache"
                    applied = True
            except Exception as tc_exc:
                state["teacache"] = f"failed_fallback_standard:{type(tc_exc).__name__}"
                applied = True
                print(f"[星穹多模态] 警告：FirstBlockCache 启用失败，回退标准采样：{type(tc_exc).__name__}: {tc_exc}", flush=True)
            if not applied:
                state["teacache"] = "unsupported_diffusers_cache"

    # 6. 设备放置（严格尊重 encoder_offload 与显存余量）
    placement, backbone_resident, seq_offload = _apply_diffusers_placement(
        pipe, free_gb, torch_mod,
        kind=kind, model_dir=model_dir, is_prequantized=prequant,
        is_modular=is_modular, manager=manager, load_opts=opts,
        torchao_quantized=torchao_applied,
    )
    state["placement"] = placement
    if is_sdxl or (0.0 < free_gb < 24.0) or (0.0 < float(opts.get("sys_ram_gb") or 0.0) <= 20.0):
        if hasattr(pipe, "enable_attention_slicing"):
            try:
                pipe.enable_attention_slicing()
            except Exception:
                pass

    # 7. VAE 分块（严格尊重显式 on/off，不让小卡强覆 off 或大卡强覆 on）
    vae = getattr(pipe, "vae", None)
    if vae is not None:
        want_tiling = (
            True if L4_VAE_TILING == "on"
            else False if L4_VAE_TILING == "off"
            else (is_sdxl or free_gb == 0.0 or free_gb < 32.0)
        )
        if want_tiling:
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
        else:
            if hasattr(vae, "disable_tiling"):
                try:
                    vae.disable_tiling()
                except Exception:
                    pass
            state["vae_tiling"] = "off"

    # 8. torch.compile（仅主干常驻 GPU 且非 sequential offload 时用 mode="default" 并执行 256x256 1 步预热）
    if L4_TORCH_COMPILE == "on":
        backbone = getattr(pipe, "transformer", None) or getattr(pipe, "unet", None)
        if backbone is not None and backbone_resident and not seq_offload and not is_modular and torch_mod is not None and callable(getattr(torch_mod, "compile", None)):
            try:
                compiled = torch_mod.compile(backbone, mode="default", fullgraph=False)
                if getattr(pipe, "transformer", None) is not None:
                    pipe.transformer = compiled
                else:
                    pipe.unet = compiled
                state["torch_compile"] = "on"
                state["torch_compile_warmup"] = _warmup_compiled_image_pipe(pipe, torch_mod)
            except Exception as cmp_exc:
                state["torch_compile"] = f"fallback_eager:{type(cmp_exc).__name__}"
                print(f"[星穹多模态] 警告：torch.compile 回退原生执行：{type(cmp_exc).__name__}: {cmp_exc}", flush=True)
        else:
            state["torch_compile"] = "skipped_offload_or_non_resident"

    rel_fn = globals().get("_release_gpu_memory")
    if callable(rel_fn):
        rel_fn()
    _L4_RUNTIME_FLAGS.clear()
    _L4_RUNTIME_FLAGS.update(state)
    print(f"[星穹多模态] 生图管线收尾就绪（kind={kind}）：{json.dumps(state, ensure_ascii=False)}", flush=True)
    return state
