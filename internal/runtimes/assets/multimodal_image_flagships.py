def _is_bnb_quantized_diffusers(model_dir: str, model_id: str) -> bool:
    """识别 bitsandbytes 预量化扩散模型仓（如 diffusers/FLUX.2-dev-bnb-4bit），避免调用 .to('cuda') 崩盘。"""
    low_id = (model_id or "").lower()
    if "bnb-4bit" in low_id or "bnb_4bit" in low_id or "bnb-8bit" in low_id or "bnb_8bit" in low_id:
        return True
    if not model_dir or not os.path.isdir(model_dir):
        return False
    for sub in ("transformer", "text_encoder", "text_encoder_2", "text_encoder_3", "unet"):
        cfg_path = Path(model_dir) / sub / "config.json"
        if not cfg_path.is_file():
            continue
        try:
            doc = json.loads(cfg_path.read_text(encoding="utf-8"))
            if isinstance(doc, dict) and isinstance(doc.get("quantization_config"), dict):
                qm = str(doc["quantization_config"].get("quant_method") or "").lower()
                if qm in {"bitsandbytes", "bnb"} or doc["quantization_config"].get("load_in_4bit") or doc["quantization_config"].get("load_in_8bit"):
                    return True
        except Exception:
            pass
    return False


def _detect_modular_image_kind(pipe_kind: str, idx_cls: str, model_id: str) -> str:
    """识别需走 Diffusers ModularPipeline 加载的前沿模块化图像旗舰。"""
    hint = (pipe_kind or "").strip().lower()
    cls = (idx_cls or "").strip()
    low = (model_id or "").strip().lower()
    if hint == "modular_minimax_h3_image" or cls == "MiniMaxH3ImageModularPipeline" or low == "minimaxai/minimax-h3-image":
        return "modular_minimax_h3_image"
    if hint == "modular_flux3_distilled" or cls == "Flux3DistilledModularPipeline" or low == "black-forest-labs/flux-3-image-klein":
        return "modular_flux3_distilled"
    if hint == "modular_flux3" or cls == "Flux3ModularPipeline" or low == "black-forest-labs/flux-3-image-klein-base":
        return "modular_flux3"
    return ""


def _flux3_sub_blocks(pipe: Any) -> Any:
    blocks = getattr(pipe, "blocks", None)
    return getattr(blocks, "sub_blocks", None) if blocks is not None else None


def _has_flux3_prompt_upsampler(pipe: Any) -> bool:
    sub = _flux3_sub_blocks(pipe)
    try:
        return sub is not None and "prompt_upsampler" in sub
    except Exception:
        return False


def _pop_flux3_prompt_upsampler(pipe: Any) -> bool:
    """从 FLUX.3 模块化管线块中移除内置 9B 提示词扩写步骤（低显存卡或离线降级场景）。"""
    sub = _flux3_sub_blocks(pipe)
    if isinstance(sub, dict) and "prompt_upsampler" in sub:
        sub.pop("prompt_upsampler", None)
        return True
    if hasattr(sub, "pop") and "prompt_upsampler" in sub:
        sub.pop("prompt_upsampler")
        return True
    return False


def _release_gpu_for_retry(torch_mod: Any) -> None:
    """OOM 或回退重试前彻底回收 Python 对象引用并清空 CUDA 显存缓存。"""
    rel_fn = globals().get("_release_gpu_memory")
    if callable(rel_fn):
        rel_fn()
        return
    import gc as _gc
    _gc.collect()
    try:
        if hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available():
            torch_mod.cuda.empty_cache()
    except Exception:
        pass


def _load_modular_image_pipeline(modular_kind: str, model_dir: str, dtype: Any, torch_mod: Any) -> Tuple[Any, str]:
    global _FALLBACK_NOTE, _BUILTIN_PE_ENABLED
    from diffusers import ComponentsManager, ModularPipeline

    _localize_modular_model_index(model_dir)
    free_gb = 0.0
    if torch_mod.cuda.is_available():
        try:
            free_b, _tot_b = torch_mod.cuda.mem_get_info(0)
            free_gb = free_b / (1024 ** 3)
        except Exception:
            free_gb = 0.0

    manager = ComponentsManager()
    pipe = ModularPipeline.from_pretrained(
        model_dir,
        components_manager=manager,
        trust_remote_code=TRUST_REMOTE_CODE,
    )
    is_flux3 = modular_kind in {"modular_flux3_distilled", "modular_flux3"}
    disable_pe = (os.environ.get("NEXUS_MM_DISABLE_BUILTIN_PE") or "").strip().lower() in {"1", "true", "yes"}
    if is_flux3 and (disable_pe or (free_gb > 0.0 and free_gb < 34.0)):
        if _pop_flux3_prompt_upsampler(pipe):
            _FALLBACK_NOTE = "当前显存档位或配置已关闭 FLUX.3 内置 9B 提示词扩写器，已直连核心生图主干"
            print(f"[星穹多模态] {_FALLBACK_NOTE}", flush=True)

    try:
        pipe.load_components(workflow="text2image", dtype=dtype)
    except Exception as load_exc:
        if is_flux3 and _pop_flux3_prompt_upsampler(pipe):
            _FALLBACK_NOTE = f"FLUX.3 内置提示词扩写器加载降级（已直连核心生图主干）：{type(load_exc).__name__}"
            print(f"[星穹多模态] {_FALLBACK_NOTE}: {load_exc}", flush=True)
            del load_exc
            _release_gpu_for_retry(torch_mod)
            pipe.load_components(workflow="text2image", dtype=dtype)
        else:
            del load_exc
            _release_gpu_for_retry(torch_mod)
            raise

    _assert_pipeline_components_ready(pipe, modular_kind, model_dir)
    if is_flux3:
        _BUILTIN_PE_ENABLED = _has_flux3_prompt_upsampler(pipe)
    if torch_mod.cuda.is_available() and hasattr(manager, "enable_auto_cpu_offload"):
        margin = "12GB" if modular_kind == "modular_minimax_h3_image" else "8GB"
        manager.enable_auto_cpu_offload(device="cuda", memory_reserve_margin=margin)
    return pipe, modular_kind


def _load_bnb_diffusers_pipeline(diff_cls: Any, model_dir: str, dtype: Any, torch_mod: Any) -> Any:
    """安全加载 bitsandbytes 预量化 4-bit 扩散模型（回退重试前先清理显存，严禁事后调用 pipe.to('cuda') 触发量化张量异常）。"""
    free_gb = 0.0
    if torch_mod.cuda.is_available():
        try:
            free_b, _tot_b = torch_mod.cuda.mem_get_info(0)
            free_gb = free_b / (1024 ** 3)
        except Exception:
            free_gb = 0.0
    # 42GB+ 显存（A100-80GB / G4-96GB）直驻显卡高速推理；L4/A100-40GB 走 balanced 自动分摊或模型 CPU 卸载
    if torch_mod.cuda.is_available() and free_gb >= 42.0:
        try:
            return _invoke_diffusers_from_pretrained(diff_cls, model_dir, dtype, {"device_map": "cuda"})
        except Exception as exc:
            print(f"[星穹多模态] bnb-4bit 整卡加载回退均衡映射：{type(exc).__name__}: {exc}", flush=True)
            del exc
            _release_gpu_for_retry(torch_mod)
    if torch_mod.cuda.is_available():
        try:
            return _invoke_diffusers_from_pretrained(diff_cls, model_dir, dtype, {"device_map": "balanced"})
        except Exception as bal_exc:
            print(f"[星穹多模态] bnb-4bit 均衡映射回退 CPU 卸载：{type(bal_exc).__name__}: {bal_exc}", flush=True)
            del bal_exc
            _release_gpu_for_retry(torch_mod)
    pipe = _invoke_diffusers_from_pretrained(diff_cls, model_dir, dtype, {})
    if torch_mod.cuda.is_available() and hasattr(pipe, "enable_model_cpu_offload"):
        pipe.enable_model_cpu_offload()
    return pipe


def _repo_name_tokens(low_id: str) -> set:
    repo = (low_id or "").rsplit("/", 1)[-1]
    return {t for t in repo.replace("_", "-").replace(".", "-").split("-") if t}


def _build_flagship_image_kwargs(
    cls_name: str,
    low_id: str,
    w: int,
    h: int,
    req_steps: Optional[int],
    req_guidance_scale: Optional[float],
    req_true_cfg_scale: Optional[float],
    req_negative_prompt: Optional[str],
    req_enhance_prompt: Optional[bool],
    pipe_kind: str = "",
) -> Optional[Dict[str, Any]]:
    """为 2026 开源旗舰与模块化生图模型构造精确对齐源码签名的推理参数字典。"""
    neg = (req_negative_prompt or "").strip() if req_negative_prompt is not None else ""
    eff_cfg = req_true_cfg_scale if req_true_cfg_scale is not None else req_guidance_scale
    repo_tokens = _repo_name_tokens(low_id)

    if pipe_kind == "modular_minimax_h3_image" or cls_name == "MiniMaxH3ImageModularPipeline" or low_id == "minimaxai/minimax-h3-image":
        kw: Dict[str, Any] = {
            "width": _align_multiple(w, 32, lo=512, hi=2048),
            "height": _align_multiple(h, 32, lo=512, hi=2048),
            "output": "images",
        }
        if req_steps is not None:
            kw["num_inference_steps"] = max(1, int(req_steps))
        return kw

    if pipe_kind in {"modular_flux3_distilled", "modular_flux3"} or cls_name in {"Flux3DistilledModularPipeline", "Flux3ModularPipeline"} or "flux-3-image" in low_id:
        # 显式蒸馏提示优先于字符串启发式，且仅匹配仓库短名词边界，避免组织名含 base 误判。
        explicit_distilled = pipe_kind == "modular_flux3_distilled" or cls_name == "Flux3DistilledModularPipeline"
        is_base = (pipe_kind == "modular_flux3" or cls_name == "Flux3ModularPipeline") or (not explicit_distilled and "base" in repo_tokens)
        kw = {
            "width": _align_multiple(w, 16, lo=256, hi=2048),
            "height": _align_multiple(h, 16, lo=256, hi=2048),
            "num_inference_steps": max(1, req_steps if req_steps is not None else DEFAULT_STEPS),
            "output": ["images", "prompt"],
        }
        if is_base:
            kw["guidance_scale"] = float(eff_cfg) if eff_cfg is not None else 3.5
            if neg:
                kw["negative_prompt"] = neg
        return kw

    if cls_name == "QwenImage21Pipeline" or "qwen-image-2.1" in low_id:
        if "turbo" in repo_tokens:
            kw = {"true_cfg_scale": 1.0, "use_kv_cache": True}
            sigmas = _MODEL_INDEX_META.get("sample_sigmas")
            if req_steps is not None:
                kw["num_inference_steps"] = max(1, int(req_steps))
            elif not (isinstance(sigmas, list) and len(sigmas) == DEFAULT_STEPS):
                kw["num_inference_steps"] = max(1, DEFAULT_STEPS)
            return kw
        # 非蒸馏 Qwen-Image-2.1 源码使用 true_cfg_scale（非 guidance_scale）；开启 CFG 时必须提供 negative_prompt 才会生效
        kw = {"num_inference_steps": max(1, req_steps if req_steps is not None else DEFAULT_STEPS)}
        if eff_cfg is not None:
            kw["true_cfg_scale"] = float(eff_cfg)
        elif neg:
            kw["true_cfg_scale"] = 4.0
        if neg:
            kw["negative_prompt"] = neg
        elif kw.get("true_cfg_scale", 1.0) > 1.0:
            kw["negative_prompt"] = " "
        return kw

    if cls_name == "QwenImagePipeline" or "qwen-image-2512" in low_id:
        tcfg = float(eff_cfg) if eff_cfg is not None else 4.0
        kw = {
            "num_inference_steps": max(1, req_steps if req_steps is not None else DEFAULT_STEPS),
            "true_cfg_scale": tcfg,
        }
        if neg:
            kw["negative_prompt"] = neg
        elif tcfg > 1.0:
            kw["negative_prompt"] = " "
        return kw

    if cls_name == "Flux2Pipeline" or ("flux.2-dev" in low_id or "flux2-dev" in low_id):
        kw = {
            "width": _align_multiple(w, 16, lo=256, hi=2048),
            "height": _align_multiple(h, 16, lo=256, hi=2048),
            "num_inference_steps": max(1, req_steps if req_steps is not None else DEFAULT_STEPS),
            "guidance_scale": float(eff_cfg) if eff_cfg is not None else 4.0,
        }
        if req_enhance_prompt is True:
            kw["caption_upsample_temperature"] = 0.15
        return kw

    if cls_name == "Krea2Pipeline" or "krea-2" in low_id:
        kw = {
            "width": _align_multiple(w, 16, lo=256, hi=2048),
            "height": _align_multiple(h, 16, lo=256, hi=2048),
            "num_inference_steps": max(1, req_steps if req_steps is not None else DEFAULT_STEPS),
            "guidance_scale": float(eff_cfg) if eff_cfg is not None else 4.5,
        }
        if neg:
            kw["negative_prompt"] = neg
        return kw

    if cls_name == "Ideogram46Pipeline" or "ideogram-4.6" in low_id:
        kw = {
            "width": _align_multiple(w, 16, lo=256, hi=2048),
            "height": _align_multiple(h, 16, lo=256, hi=2048),
            "num_inference_steps": max(1, req_steps if req_steps is not None else DEFAULT_STEPS),
            "guidance_scale": float(eff_cfg) if eff_cfg is not None else 1.0,
        }
        if neg:
            kw["negative_prompt"] = neg
        return kw

    if cls_name == "ErnieImagePipeline" or "ernie-image" in low_id:
        kw = {
            "width": _align_multiple(w, 16, lo=256, hi=2048),
            "height": _align_multiple(h, 16, lo=256, hi=2048),
            "num_inference_steps": max(1, req_steps if req_steps is not None else DEFAULT_STEPS),
            "guidance_scale": float(eff_cfg) if eff_cfg is not None else 4.0,
            "use_pe": req_enhance_prompt is not False,
        }
        if neg:
            kw["negative_prompt"] = neg
        return kw

    return None


def _extract_image_and_revised_prompt(out: Any, orig_prompt: str) -> Tuple[Any, str]:
    """统一提取标准 Diffusers 与 ModularPipeline 输出的 PIL 图像及改写后提示词，空结果明确报 502。"""
    def _empty_err() -> Exception:
        http_exc = globals().get("HTTPException")
        if isinstance(http_exc, type) and issubclass(http_exc, BaseException):
            return http_exc(status_code=502, detail="生图模型未返回有效图像")
        return RuntimeError("生图模型未返回有效图像")

    revised = orig_prompt
    if isinstance(out, dict):
        imgs = out.get("images")
        if isinstance(imgs, (list, tuple)):
            if not imgs:
                raise _empty_err()
            img = imgs[0]
        else:
            img = imgs
        if img is None:
            raise _empty_err()
        rp = out.get("revised_prompts") or out.get("revised_prompt") or out.get("prompt")
        if isinstance(rp, (list, tuple)) and rp and isinstance(rp[0], str) and rp[0].strip():
            revised = rp[0].strip()
        elif isinstance(rp, str) and rp.strip():
            revised = rp.strip()
        return img, revised
    if isinstance(out, (list, tuple)):
        if not out or out[0] is None:
            raise _empty_err()
        return out[0], revised
    imgs = getattr(out, "images", None)
    if isinstance(imgs, (list, tuple)):
        if not imgs:
            raise _empty_err()
        img = imgs[0]
    else:
        img = out if imgs is None else imgs
    if img is None:
        raise _empty_err()
    rp = getattr(out, "revised_prompts", None) or getattr(out, "revised_prompt", None)
    if isinstance(rp, (list, tuple)) and rp and isinstance(rp[0], str) and rp[0].strip():
        revised = rp[0].strip()
    elif isinstance(rp, str) and rp.strip():
        revised = rp.strip()
    return img, revised
