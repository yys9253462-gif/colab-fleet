# 星穹算力台二代：Diffusers 视频统一量化、加速微调、分组卸载与有序 L4 生命周期模块
# 严格按「硬件架构拦截 -> 视频加速 LoRA 挂载与条件融合 -> 护栏 FP8 量化 -> TF32/SageAttention -> 高步数步间缓存 -> 分组/部分卸载放置 -> 严格 VAE 开关 -> 实时标志上报」收尾。


def _assert_video_hardware_compat(quant_tag: str, repo_id: str, cc_major: int) -> None:
    """视频管线硬件架构前置拦截：NVFP4 严禁低于 sm_100，FP8 量化严禁低于 sm_80（如 T4/V100）。"""
    sig = f"{quant_tag or ''} {repo_id or ''}".lower()
    if "nvfp4" in sig and 0 < cc_major < 10:
        raise RuntimeError(
            f"[星穹多模态] 视频硬件架构拦截：当前显卡算力 sm_{cc_major}x 非 Blackwell（sm_100+），"
            "严禁加载 NVFP4 视频量化权重（L4 请改选 FP8 / INT8 / BF16 档位）"
        )
    if "fp8" in (quant_tag or "").lower() and 0 < cc_major < 8:
        raise RuntimeError(
            f"[星穹多模态] 视频硬件架构拦截：当前显卡算力 sm_{cc_major}x 低于 sm_80（T4/V100 不支持 FP8 硬件加速），"
            "请改选 BF16/FP16 档位"
        )


def _apply_video_group_offload(pipe: Any, free_gb: float, torch_mod: Any, load_opts: Optional[Dict[str, Any]] = None) -> Tuple[bool, str]:
    """按需启用 Diffusers 原生 apply_group_offloading（主干按块流式卸载，编码器按叶级卸载），兼顾 L4 显存红线与推理吞吐。"""
    if L4_ENCODER_OFFLOAD == "off" or torch_mod is None or not hasattr(torch_mod, "cuda") or not torch_mod.cuda.is_available():
        return False, "disabled"
    opts = load_opts or {}
    sys_ram = float(opts.get("sys_ram_gb") or 0.0)
    # 宿主内存 <= 20 GiB 时逐层顺序卸载更稳妥，避免流式双缓冲推高宿主机内存
    if 0.0 < sys_ram <= 20.0:
        return False, "low_sys_ram_skip"
    group_env = (os.environ.get("NEXUS_MM_GROUP_OFFLOAD") or "auto").strip().lower()
    if group_env == "off":
        return False, "off_by_env"
    apply_go = None
    try:
        import diffusers as _df_go
        apply_go = getattr(_df_go, "apply_group_offloading", None)
        if not callable(apply_go):
            hooks_mod = getattr(_df_go, "hooks", None)
            apply_go = getattr(hooks_mod, "apply_group_offloading", None) if hooks_mod is not None else None
    except Exception:
        apply_go = None
    if not callable(apply_go):
        return False, "unavailable"

    backbones = [getattr(pipe, n, None) for n in ("transformer", "transformer_2", "unet") if getattr(pipe, n, None) is not None]
    if not backbones:
        return False, "no_backbone"
    try:
        onload_dev = torch_mod.device("cuda")
        offload_dev = torch_mod.device("cpu")
        for bb in backbones:
            apply_go(
                bb,
                onload_device=onload_dev,
                offload_device=offload_dev,
                offload_type="block_level",
                num_blocks_per_group=1,
                use_stream=True,
            )
        for enc_name in ("text_encoder", "text_encoder_2", "text_encoder_3"):
            enc_mod = getattr(pipe, enc_name, None)
            if enc_mod is not None:
                apply_go(
                    enc_mod,
                    onload_device=onload_dev,
                    offload_device=offload_dev,
                    offload_type="leaf_level",
                    use_stream=False,
                )
        vae_mod = getattr(pipe, "vae", None)
        if vae_mod is not None:
            try:
                vae_mod.to("cuda")
            except Exception:
                apply_go(vae_mod, onload_device=onload_dev, offload_device=offload_dev, offload_type="leaf_level", use_stream=False)
        print(f"[星穹多模态] 已为视频管线启用 Diffusers 分组卸载（block_level + stream，剩余显存 {free_gb:.1f} GiB）", flush=True)
        return True, "block_level"
    except Exception as go_exc:
        print(f"[星穹多模态] 视频分组卸载回退标准卸载策略：{type(go_exc).__name__}: {go_exc}", flush=True)
        return False, f"fallback:{type(go_exc).__name__}"


def _place_video_pipeline(
    pipe: Any,
    free_gb: float,
    torch_mod: Any,
    *,
    model_dir: str,
    load_opts: Optional[Dict[str, Any]],
    torchao_quantized: bool = False,
) -> Tuple[str, str, bool, bool]:
    """放置视频管线，返回 (placement, group_offload_state, backbone_resident, sequential_offload)。"""
    has_cuda = bool(torch_mod is not None and hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available())
    if not has_cuda:
        return "cpu", "off", False, False
    opts = load_opts or {}
    eff_fn = globals().get("_effective_weight_size_gb")
    mod_bytes = globals().get("_module_param_bytes")
    disk_gb = float(eff_fn(model_dir, prefer_fp16=bool(opts.get("prefer_fp16_variant")))) if (model_dir and os.path.isdir(model_dir) and callable(eff_fn)) else 0.0
    total_gb = 0.0
    if callable(mod_bytes):
        for comp in ("transformer", "transformer_2", "unet", "vae", "text_encoder", "text_encoder_2", "text_encoder_3"):
            total_gb += mod_bytes(getattr(pipe, comp, None)) / (1024 ** 3)
    weight_gb = disk_gb if disk_gb > 0.5 else total_gb
    want_full_gpu = (
        L4_ENCODER_OFFLOAD == "off" and (weight_gb <= 0.0 or free_gb >= weight_gb * 1.25 + 3.0)
    ) or (
        weight_gb > 0.0 and free_gb > max(weight_gb * 1.6 + 6.0, weight_gb + 12.0)
    )
    if want_full_gpu and hasattr(pipe, "to"):
        try:
            pipe.to("cuda")
            return "gpu_resident", "off", True, False
        except RuntimeError as gpu_exc:
            if "out of memory" not in str(gpu_exc).lower():
                raise
            print(f"[星穹多模态] 视频管线整卡驻留显存吃紧，自动切换卸载策略：{gpu_exc}", flush=True)
            rel_fn = globals().get("_release_gpu_memory")
            if callable(rel_fn):
                rel_fn()

    fast_res = globals().get("_apply_l4_fast_partial_residency")
    if torchao_quantized:
        if L4_ENCODER_OFFLOAD != "off" and callable(fast_res) and fast_res(pipe, free_gb, torch_mod):
            return "l4_partial_residency", "off", True, False
        if hasattr(pipe, "to"):
            pipe.to("cuda")
            return "torchao_gpu_resident_guarded", "off", True, False
        raise RuntimeError("[星穹多模态] torchao FP8 视频主干无法常驻显存且禁止混用 CPU 卸载")

    if L4_ENCODER_OFFLOAD != "off":
        go_ok, go_state = _apply_video_group_offload(pipe, free_gb, torch_mod, opts)
        if go_ok:
            return "diffusers_group_offload", go_state, False, False
        if callable(fast_res) and fast_res(pipe, free_gb, torch_mod):
            return "l4_partial_residency", "off", True, False
    else:
        go_state = "disabled"

    sys_ram = float(opts.get("sys_ram_gb") or 0.0)
    if 0.0 < sys_ram <= 20.0 and hasattr(pipe, "enable_sequential_cpu_offload"):
        print(f"[星穹多模态] 视频低宿主内存（{sys_ram:.1f} GB <= 20 GB），切换逐层顺序卸载防强杀", flush=True)
        pipe.enable_sequential_cpu_offload()
        return "sequential_cpu_offload", go_state, False, True
    if hasattr(pipe, "enable_model_cpu_offload"):
        pipe.enable_model_cpu_offload()
        return "model_cpu_offload", go_state, False, False
    if hasattr(pipe, "to"):
        pipe.to("cuda")
        return "gpu_resident", go_state, True, False
    return "unknown", go_state, False, False


def _finalize_video_pipeline(
    pipe: Any,
    repo_id: str,
    dtype: Any,
    free_gb: float,
    cc_major: int,
    *,
    kind: str = "diffusers_video",
    model_dir: str = "",
    is_prequantized: bool = False,
    load_opts: Optional[Dict[str, Any]] = None,
    default_steps: Optional[int] = None,
    torch_mod: Any = None,
) -> Dict[str, Any]:
    """统一收尾全部 Diffusers 视频管线：硬件拦截、加速 LoRA 挂载与条件融合、量化/注意力/步间缓存、卸载与 VAE 开关。"""
    if torch_mod is None:
        try:
            import torch as _vtmod
            torch_mod = _vtmod
        except Exception:
            torch_mod = None
    det_fn = globals().get("_detect_gpu_cc_and_free_gb")
    if (cc_major <= 0 or free_gb <= 0.0) and callable(det_fn):
        det_cc, det_free = det_fn(torch_mod)
        if cc_major <= 0:
            cc_major = det_cc
        if free_gb <= 0.0:
            free_gb = det_free
    if free_gb > 0.0:
        globals()["_L4_DETECTED_FREE_GB"] = float(free_gb)

    # 1. 硬件架构护栏：NVFP4 严禁 < sm_100，FP8 严禁 < sm_80
    _assert_video_hardware_compat(L4_QUANT_TAG, repo_id, cc_major)

    opts = load_opts or {}
    eff_steps = int(default_steps if default_steps is not None else globals().get("DEFAULT_STEPS", 8))
    state: Dict[str, Any] = {
        "modality": "video",
        "engine": kind,
        "quant_tag": L4_QUANT_TAG or "default",
        "fp8_quant": "off",
        "lora_loaded": "",
        "lora_fused": False,
        "sage_attention": "off",
        "fast_fp8_matmul": "off",
        "teacache": "off",
        "vae_tiling": "off",
        "vae_slicing": "off",
        "encoder_offload": L4_ENCODER_OFFLOAD or "on",
        "group_offload": "off",
        "torch_compile": "off",
        "placement": "pending",
    }

    # 2. _aux_lora 视频加速微调挂载与条件融合（先于量化与设备卸载；已量化主干禁止 fuse_lora 防张量错位）
    prequant = bool(
        is_prequantized
        or "gguf" in kind
        or "bnb" in kind
        or "fp8" in (repo_id or "").lower()
    )
    if L4_LORA_REPO and hasattr(pipe, "load_lora_weights"):
        res_lora = globals().get("_resolve_local_lora_source")
        eff_mdir = model_dir or globals().get("MODEL_DIR", "")
        src_path, w_name = res_lora(eff_mdir, L4_LORA_REPO, L4_LORA_WEIGHT) if callable(res_lora) else (L4_LORA_REPO, L4_LORA_WEIGHT or None)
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
            print(f"[星穹多模态] 警告：视频加速 LoRA {src_path} 加载失败：{type(lora_exc).__name__}: {lora_exc}", flush=True)

    # 3. 护栏式在线 FP8 量化（仅主干可常驻 GPU 时启用，严禁 torchao 量化主干落入 CPU offload）
    torchao_applied = False
    if L4_QUANT_TAG in {"fp8", "fp8_torchao"}:
        if prequant:
            state["fp8_quant"] = "prequantized_native"
        elif getattr(pipe, "transformer", None) is not None:
            can_res_fn = globals().get("_can_torchao_fp8_stay_gpu_resident")
            can_stay, res_reason = can_res_fn(pipe, free_gb, torch_mod, opts) if callable(can_res_fn) else (False, "unchecked")
            if not can_stay:
                state["fp8_quant"] = "skipped_requires_gpu_residency"
                print(f"[星穹多模态] 视频量化护栏：主干无法满足常驻条件（{res_reason}），跳过在线 FP8 量化并保持 BF16", flush=True)
            else:
                try:
                    from torchao.quantization import Float8WeightOnlyConfig, quantize_
                    quantize_(pipe.transformer, Float8WeightOnlyConfig())
                    state["fp8_quant"] = "torchao_fp8_weight_only"
                    prequant = True
                    torchao_applied = True
                except ImportError:
                    state["fp8_quant"] = "missing_torchao_fallback_bf16"
                except Exception as q_exc:
                    state["fp8_quant"] = f"failed_fallback_bf16:{type(q_exc).__name__}"
        else:
            state["fp8_quant"] = "unsupported_no_transformer"

    # 4. TF32 与 SageAttention（支持双主干 MoE 如 Wan2.2 transformer + transformer_2，支持显式 off 回退 SDPA）
    if L4_FAST_FP8_MATMUL in {"on", "1", "true", "auto"} and torch_mod is not None:
        try:
            if hasattr(torch_mod, "backends") and hasattr(torch_mod.backends, "cuda") and hasattr(torch_mod.backends.cuda, "matmul"):
                torch_mod.backends.cuda.matmul.allow_tf32 = True
            if hasattr(torch_mod, "backends") and hasattr(torch_mod.backends, "cudnn"):
                torch_mod.backends.cudnn.allow_tf32 = True
            if hasattr(torch_mod, "set_float32_matmul_precision"):
                torch_mod.set_float32_matmul_precision("high")
            state["fast_fp8_matmul"] = "tf32_high"
        except Exception:
            pass

    if L4_SAGE_ATTENTION in {"on", "force", "auto"}:
        if L4_SAGE_ATTENTION != "force" and 0 < cc_major < 8:
            state["sage_attention"] = "skipped_sm_below_80"
        else:
            try:
                import sageattention  # noqa: F401
                applied_cnt = 0
                for attr in ("transformer", "transformer_2"):
                    tf_mod = getattr(pipe, attr, None)
                    if tf_mod is not None and hasattr(tf_mod, "set_attention_backend"):
                        tf_mod.set_attention_backend("sage")
                        applied_cnt += 1
                if applied_cnt > 0:
                    state["sage_attention"] = "on_forced" if L4_SAGE_ATTENTION == "force" else "on"
                else:
                    state["sage_attention"] = "available_passthrough"
            except Exception as sage_exc:
                state["sage_attention"] = "fallback_sdpa"
                print(f"[星穹多模态] 提示：视频 SageAttention 未激活（{type(sage_exc).__name__}），已回退原生 SDPA", flush=True)

    # 5. 视频步间缓存守卫：低步数 <=12 步硬禁止防静止/黑帧，仅 >=16 步允许启用
    if L4_TEACACHE == "on":
        if eff_steps <= 12:
            state["teacache"] = "blocked_distilled_low_steps"
            print(f"[星穹多模态] 视频安全护栏：低步数蒸馏模型（steps={eff_steps}<=12）严禁启用步间缓存防静止/掉帧", flush=True)
        elif eff_steps < 16:
            state["teacache"] = "skipped_steps_below_16"
        else:
            applied = False
            try:
                import diffusers as _df_vc
                hooks = getattr(_df_vc, "hooks", None)
                apply_fn = getattr(_df_vc, "apply_cache_on_pipe", None) or (getattr(hooks, "apply_cache_on_pipe", None) if hooks else None)
                fbc_cls = getattr(_df_vc, "FirstBlockCacheConfig", None) or (getattr(hooks, "FirstBlockCacheConfig", None) if hooks else None)
                pab_cls = getattr(_df_vc, "PyramidAttentionBroadcastConfig", None) or (getattr(hooks, "PyramidAttentionBroadcastConfig", None) if hooks else None)
                if callable(apply_fn) and fbc_cls is not None:
                    apply_fn(pipe, fbc_cls(threshold=0.12))
                    state["teacache"] = "first_block_cache"
                    applied = True
                elif callable(apply_fn) and pab_cls is not None:
                    apply_fn(pipe, pab_cls())
                    state["teacache"] = "pyramid_attention_broadcast"
                    applied = True
            except Exception as tc_exc:
                state["teacache"] = f"failed_fallback_standard:{type(tc_exc).__name__}"
                applied = True
            if not applied:
                state["teacache"] = "unsupported_diffusers_cache"

    # 6. 设备放置与分组卸载
    placement, go_state, backbone_resident, seq_offload = _place_video_pipeline(
        pipe, free_gb, torch_mod, model_dir=model_dir, load_opts=opts, torchao_quantized=torchao_applied,
    )
    state["placement"] = placement
    state["group_offload"] = go_state

    # 7. 严格尊重 vae_tiling / vae_slicing 开关（off 时绝不强开）
    vae = getattr(pipe, "vae", None)
    if vae is not None:
        want_tiling = (
            True if L4_VAE_TILING == "on"
            else False if L4_VAE_TILING == "off"
            else (free_gb == 0.0 or free_gb < 40.0)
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
                    state["vae_slicing"] = "on"
                except Exception:
                    pass
        else:
            if hasattr(vae, "disable_tiling"):
                try:
                    vae.disable_tiling()
                except Exception:
                    pass
            if hasattr(vae, "disable_slicing"):
                try:
                    vae.disable_slicing()
                except Exception:
                    pass
            state["vae_tiling"] = "off"
            state["vae_slicing"] = "off"

    # 8. torch.compile（仅主干常驻且未走卸载时启用 default 模式）
    if L4_TORCH_COMPILE == "on":
        backbone = getattr(pipe, "transformer", None) or getattr(pipe, "unet", None)
        if backbone is not None and backbone_resident and not seq_offload and torch_mod is not None and callable(getattr(torch_mod, "compile", None)):
            try:
                compiled = torch_mod.compile(backbone, mode="default", fullgraph=False)
                if getattr(pipe, "transformer", None) is not None:
                    pipe.transformer = compiled
                else:
                    pipe.unet = compiled
                state["torch_compile"] = "on"
            except Exception as cmp_exc:
                state["torch_compile"] = f"fallback_eager:{type(cmp_exc).__name__}"
        else:
            state["torch_compile"] = "skipped_offload_or_non_resident"

    gc.collect()
    rel_fn = globals().get("_release_gpu_memory")
    if callable(rel_fn):
        rel_fn()
    _L4_RUNTIME_FLAGS.clear()
    _L4_RUNTIME_FLAGS.update(state)
    print(f"[星穹多模态] 视频管线收尾就绪（kind={kind}）：{json.dumps(state, ensure_ascii=False)}", flush=True)
    return state


def _load_modular_minimax_h3_locked(model_dir: str, dtype: Any, torch_mod: Any) -> Tuple[Any, str]:
    """加载 MiniMax-H3 模块化音画管线并按显存安全余量配置自动卸载，同时上报实时标志。"""
    from diffusers import ComponentsManager, ModularPipeline

    _localize_modular_model_index(model_dir)
    manager = ComponentsManager()
    pipe = ModularPipeline.from_pretrained(model_dir, components_manager=manager, trust_remote_code=TRUST_REMOTE_CODE)
    # 共享根 transformer/ 零额外下载，加载 fl2va 工作流以同时支持 t2va / i2va / l2va / fl2va
    pipe.load_components(workflow="fl2va", dtype=dtype)
    _assert_pipeline_components_ready(pipe, "modular_minimax_h3", model_dir)
    placement = "cpu"
    if torch_mod.cuda.is_available() and hasattr(manager, "enable_auto_cpu_offload"):
        manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin="12GB")
        placement = "modular_auto_offload:12GB"
    _L4_RUNTIME_FLAGS.clear()
    _L4_RUNTIME_FLAGS.update({"modality": "video", "engine": "modular_minimax_h3", "placement": placement})
    return pipe, "modular_minimax_h3"
