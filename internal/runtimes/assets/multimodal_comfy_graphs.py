# 星穹算力台二代：无头 ComfyUI 13 套原生节点图生成器、跨仓文件映射器与安全启动参数构造器
# 全部节点类与 CLIPLoader.type 均已针对锁版 ComfyUI @ 9e2af42e 逐行核验，零第三方自定义节点依赖。
import importlib.util as _cg_ilu
import shutil as _cg_shutil

_COMFY_FLUX3_PUP_SYS = (
    "You are a visual prompt upsampler for FLUX 3 Image Klein. Expand the user's request into one vivid, "
    "concrete scene caption describing subjects, composition, typography, materials, lighting, palette, and camera framing. "
    "Preserve quoted text verbatim. Return only the expanded caption without preamble."
)
_QWEN21_TURBO_SIGMAS = "1.0, 0.978453, 0.95418, 0.926626, 0.89508, 0.845148, 0.704534, 0.414568, 0"
_P_IMAGE_OSS_SIGMAS = "1.0, 0.984753, 0.967905, 0.951688, 0.925372, 0.881923, 0.810083, 0.528718, 0.0"

_COMFY_IMAGE_KINDS = frozenset({
    "comfy_flux3_klein", "comfy_ming_image", "comfy_qwen_image_21_turbo", "comfy_qwen_image_21",
    "comfy_z_image_turbo", "comfy_z_image", "comfy_krea2_turbo", "comfy_krea2_raw",
    "comfy_ideogram_46", "comfy_flux2_klein_9b", "comfy_p_image_oss", "comfy_moss_image", "comfy_chroma1_hd",
})
_COMFY_DEFAULT_STEPS = {
    "comfy_flux3_klein": 16, "comfy_ming_image": 12, "comfy_qwen_image_21_turbo": 8, "comfy_qwen_image_21": 25,
    "comfy_z_image_turbo": 8, "comfy_z_image": 25, "comfy_krea2_turbo": 8, "comfy_krea2_raw": 28,
    "comfy_ideogram_46": 12, "comfy_flux2_klein_9b": 4, "comfy_p_image_oss": 8, "comfy_moss_image": 8, "comfy_chroma1_hd": 26,
}
_COMFY_WEIGHT_RULES = {
    "comfy_flux3_klein": {"unet": (("flux3-image-klein", "flux3", "int8-convrot", ".safetensors"), ()), "clip": (("qwen3vl_4b", "qwen3vl", ".safetensors"), ("upsampler",)), "vae": (("flux2-vae", "vae", ".safetensors"), ()), "upsampler": (("prompt_upsampler", "upsampler"), (), False)},
    "comfy_ming_image": {"unet": (("ming_image_0.2_design_int8_convrot", "0.2_design", "ming_image", ".safetensors"), ()), "clip": (("ming_image_0.2_ling_mini_2.0_w4a8", "w4a8", "ling_mini", ".safetensors"), ()), "vae": (("ming_image_vae_bf16", "vae", ".safetensors"), ())},
    "comfy_qwen_image_21_turbo": {"unet": (("qwen_image_2.1_turbo", "turbo", "qwen_image_2.1", ".safetensors"), ()), "clip": (("qwen3vl_8b_w4a8", "qwen3vl_8b", "qwen3vl", ".safetensors"), ("upsampler", "pe_t2i")), "vae": (("qwen_image_2.1_vae", "vae", ".safetensors"), ())},
    "comfy_qwen_image_21": {"unet": (("qwen_image_2.1_int8", "qwen_image_2.1", ".safetensors"), ("turbo",)), "clip": (("qwen3vl_8b_w4a8", "qwen3vl_8b", "qwen3vl", ".safetensors"), ("upsampler", "pe_t2i")), "vae": (("qwen_image_2.1_vae", "vae", ".safetensors"), ())},
    "comfy_z_image_turbo": {"unet": (("z_image_turbo", "turbo", "z_image", ".safetensors"), ()), "clip": (("qwen_3_4b_fp8_mixed", "qwen_3_4b", "qwen", ".safetensors"), ()), "vae": (("ae.safetensors", "vae", ".safetensors"), ())},
    "comfy_z_image": {"unet": (("z_image_int8", "z_image", ".safetensors"), ("turbo",)), "clip": (("qwen_3_4b_fp8_mixed", "qwen_3_4b", "qwen", ".safetensors"), ()), "vae": (("ae.safetensors", "vae", ".safetensors"), ())},
    "comfy_krea2_turbo": {"unet": (("krea2_turbo", "turbo", "krea2", ".safetensors"), ()), "clip": (("qwen3vl_4b", "qwen3vl", ".safetensors"), ("upsampler",)), "vae": (("qwen_image_vae", "vae", ".safetensors"), ())},
    "comfy_krea2_raw": {"unet": (("krea2_raw", "krea2", ".safetensors"), ("turbo",)), "clip": (("qwen3vl_4b", "qwen3vl", ".safetensors"), ("upsampler",)), "vae": (("qwen_image_vae", "vae", ".safetensors"), ())},
    "comfy_ideogram_46": {"unet": (("ideogram_4.6", "ideogram", ".safetensors"), ()), "clip": (("qwen3vl_8b", "qwen3vl", ".safetensors"), ("magic_prompt",)), "vae": (("flux2-vae", "vae", ".safetensors"), ()), "lora": (("magic_prompt_lora", "magic_prompt", "lora"), (), False)},
    "comfy_flux2_klein_9b": {"unet": (("flux-2-klein-9b-kv-fp8", "flux-2-klein-9b", "klein-9b", ".safetensors"), ()), "clip": (("qwen_3_8b_fp8mixed", "qwen_3_8b", "qwen", ".safetensors"), ()), "vae": (("flux2-vae", "small_decoder", "vae", ".safetensors"), ())},
    "comfy_p_image_oss": {"unet": (("p-image-oss_w4a8", "p-h3-image", "p-image-oss", ".safetensors"), ()), "clip": (("p-image-oss_text_encoder", "p-h3-image_text_encoder", "text_encoder", ".safetensors"), ("upsampler",)), "vae": (("p-image-oss_vae", "p-h3-image_vae", "vae", ".safetensors"), ())},
    "comfy_moss_image": {"unet": (("moss_image_sft", "kromoss", "moss_image", ".safetensors"), ()), "clip": (("qwen3.5_9b", "qwen3", "moss", ".safetensors"), ()), "vae": (("flux2-vae_small", "vae", ".safetensors"), ()), "lora": (("8-steps-dmd-lora", "lora.safetensors", "dmd", "lora"), (), False)},
    "comfy_chroma1_hd": {"unet": (("chroma1-hd", "chroma", ".safetensors"), ()), "clip": (("t5xxl_fp8", "t5xxl", "t5", ".safetensors"), ()), "vae": (("ae.safetensors", "vae", ".safetensors"), ())},
}


def _detect_comfy_image_kind(pipe_kind: str, model_id: str) -> str:
    h = (pipe_kind or "").strip().lower()
    if h in _COMFY_IMAGE_KINDS:
        return h
    if h == "ming_image":
        return "comfy_ming_image"
    if h in {"comfy_qwen21_turbo", "comfy_qwen_21_turbo"}:
        return "comfy_qwen_image_21_turbo"
    low = (model_id or "").strip().lower()
    if "comfy-org/ming-image" in low:
        return "comfy_ming_image"
    if "flux-3-image-klein-comfy" in low:
        return "comfy_flux3_klein"
    if h:
        return ""
    steps = int(globals().get("DEFAULT_STEPS") or 8)
    for pat, kind in (
        ("comfy-org/qwen-image-2.1", "comfy_qwen_image_21" if steps >= 16 else "comfy_qwen_image_21_turbo"),
        ("comfy-org/z-image-turbo", "comfy_z_image_turbo"),
        ("comfy-org/z-image", "comfy_z_image"),
        ("comfy-org/krea-2", "comfy_krea2_raw" if steps >= 16 else "comfy_krea2_turbo"),
        ("ideogram-4.6-dev-comfy", "comfy_ideogram_46"),
        ("flux.2-klein-9b-kv-fp8", "comfy_flux2_klein_9b"),
        ("flux.2-klein-9b-fp8", "comfy_flux2_klein_9b"),
        ("p-image-oss-comfy", "comfy_p_image_oss"),
        ("comfy-org/moss-image", "comfy_moss_image"),
        ("lodestones/kromoss", "comfy_moss_image"),
        ("comfy-org/chroma1-hd", "comfy_chroma1_hd"),
    ):
        if pat in low:
            return kind
    return ""


def _classify_comfy_weight_category(rel_parts: Tuple[str, ...], from_aux_lora: bool = False) -> str:
    """将权重相对路径分类到 ComfyUI 四大标准子目录（自动剥离 split_files/ 并归类根目录单文件）。"""
    if from_aux_lora:
        return "loras"
    parts = [p for p in rel_parts if p and p.lower() != "split_files"]
    low_dirs = {p.lower() for p in parts[:-1]}
    if low_dirs & {"diffusion_models", "unet", "checkpoints"}:
        return "diffusion_models"
    if low_dirs & {"text_encoders", "clip"}:
        return "text_encoders"
    if "vae" in low_dirs:
        return "vae"
    if low_dirs & {"loras", "lora"}:
        return "loras"
    fname = (parts[-1] if parts else "").lower()
    if "lora" in fname or "dmd" in fname:
        return "loras"
    if fname == "ae.safetensors" or "vae" in fname or "small_decoder" in fname:
        return "vae"
    if any(k in fname for k in ("t5xxl", "qwen_3", "qwen3", "text_encoder", "ling_mini", "upsampler", "umt5", "clip_")):
        return "text_encoders"
    return "diffusion_models"


def _prepare_comfy_model_links(model_dir: str, link_root: Path) -> Path:
    """扫描主仓、_aux_repos 与 _aux_lora，先清空旧链接再剥离 split_files/ 并分类软链入 ComfyUI 四大标准目录。"""
    for sub in ("diffusion_models", "text_encoders", "vae", "loras"):
        sub_dir = link_root / sub
        sub_dir.mkdir(parents=True, exist_ok=True)
        for old in list(sub_dir.iterdir()):
            try:
                if old.is_symlink() or old.is_file(): old.unlink()
                elif old.is_dir(): _cg_shutil.rmtree(old)
            except OSError:
                pass
    root = Path(model_dir)
    if not root.is_dir():
        return link_root
    active_lora_sub = ""
    cfg_lora_repo = (globals().get("L4_LORA_REPO") or os.environ.get("NEXUS_MM_LORA_REPO") or "").strip()
    if cfg_lora_repo:
        import hashlib, re
        _ls = re.sub(r"[^A-Za-z0-9._-]+", "_", cfg_lora_repo).strip("_")[:80] or "lora"
        _lh = hashlib.sha256(cfg_lora_repo.lower().encode("utf-8")).hexdigest()[:12]
        if (root / "_aux_lora" / f"{_ls}__{_lh}").is_dir():
            active_lora_sub = f"{_ls}__{_lh}"
    for path in sorted(root.rglob("*.safetensors")):
        if not path.is_file():
            continue
        parts = path.relative_to(root).parts
        if any(p.startswith(".") for p in parts) or (parts and parts[0] == "_aux_base"):
            continue
        from_aux_lora = bool(parts and parts[0] == "_aux_lora")
        if from_aux_lora and active_lora_sub and (len(parts) < 3 or parts[1] != active_lora_sub):
            continue
        eff = parts[2:] if (len(parts) >= 3 and parts[0] == "_aux_repos") else (parts[2:] if (from_aux_lora and active_lora_sub) else (parts[1:] if from_aux_lora else parts))
        dst = link_root / _classify_comfy_weight_category(eff, from_aux_lora=from_aux_lora) / path.name
        if dst.exists() or dst.is_symlink():
            continue
        try:
            os.symlink(str(path.resolve()), str(dst))
        except OSError:
            try:
                os.link(str(path.resolve()), str(dst))
            except OSError:
                _cg_shutil.copy2(str(path), str(dst))
    return link_root


def _resolve_comfy_weights(comfy_kind: str, mapped_dir: str) -> Dict[str, str]:
    rules = _COMFY_WEIGHT_RULES.get(comfy_kind)
    if not rules:
        raise RuntimeError(f"未知的 ComfyUI 生图工作流类型：{comfy_kind}")
    sub_map = {"unet": "diffusion_models", "clip": "text_encoders", "vae": "vae", "upsampler": "text_encoders", "lora": "loras"}
    weights: Dict[str, str] = {}
    for key, rule in rules.items():
        tokens, excludes = rule[0], rule[1]
        req = rule[2] if len(rule) > 2 else True
        base = Path(mapped_dir) / sub_map[key]
        files = sorted(p.relative_to(base).as_posix() for p in base.rglob("*.safetensors") if p.is_file() or p.is_symlink()) if base.is_dir() else []
        filtered = [fn for fn in files if not any(ex.lower() in fn.lower() for ex in excludes)] or files
        found = next((fn for tok in tokens for fn in filtered if tok.lower() in fn.lower()), "")
        if not found and req:
            raise RuntimeError(f"ComfyUI 权重目录 {sub_map[key]}/ 未找到匹配文件：{', '.join(tokens)}")
        weights[key] = found
    return weights


def _comfy_format_manual_sigmas(raw_sigmas: str, fallback: str) -> str:
    """规范化 ManualSigmas 序列；若末尾非 0（如 8 点 Turbo sigma），自动末尾追加 ', 0'。"""
    src = (raw_sigmas or "").strip() or fallback
    parts = [p.strip() for p in src.split(",") if p.strip()]
    try:
        parsed = [float(p) for p in parts]
    except ValueError:
        parts = [q.strip() for q in fallback.split(",") if q.strip()]
        parsed = [float(q) for q in parts]
    if not parsed:
        return fallback
    if parsed[-1] > 0.0:
        parts.append("0")
    return ", ".join(parts)


def _comfy_should_use_upsampler(weights: Dict[str, str], enhance_prompt: Optional[bool], key: str = "upsampler") -> bool:
    if not weights.get(key):
        return False
    pup = (globals().get("L4_PROMPT_UPSAMPLER") or "").strip().lower()
    if pup == "off":
        return False
    if pup in {"required", "w4a8_required"}:
        return enhance_prompt is not False
    disable_pe = (os.environ.get("NEXUS_MM_DISABLE_BUILTIN_PE") or "").strip().lower() in {"1", "true", "yes"}
    return (enhance_prompt is not False) and (not disable_pe)


def _comfy_apply_torch_compile(graph: Dict[str, Any], model_ref: List[Any], node_id: str = "25") -> List[Any]:
    if (globals().get("L4_TORCH_COMPILE") or "off").strip().lower() == "on":
        graph[node_id] = {"class_type": "TorchCompileModel", "inputs": {"model": model_ref, "backend": "inductor", "fullgraph": False, "mode": "default"}}
        return [node_id, 0]
    return model_ref


def _comfy_add_decode_save(graph: Dict[str, Any], samples_ref: List[Any], vae_name: str, prefix: str, vae_ref: Optional[List[Any]] = None) -> None:
    if vae_ref is None:
        graph["11"] = {"class_type": "VAELoader", "inputs": {"vae_name": vae_name}}
        vae_ref = ["11", 0]
    if (globals().get("L4_VAE_TILING") or "on").strip().lower() != "off":
        graph["12"] = {"class_type": "VAEDecodeTiled", "inputs": {"samples": samples_ref, "vae": vae_ref, "tile_size": 512, "overlap": 64, "temporal_size": 64, "temporal_overlap": 8}}
    else:
        graph["12"] = {"class_type": "VAEDecode", "inputs": {"samples": samples_ref, "vae": vae_ref}}
    graph["13"] = {"class_type": "SaveImage", "inputs": {"images": ["12", 0], "filename_prefix": prefix}}


def _build_comfy_ming_graph(w: int, h: int, steps: int, seed: int, prompt: str, weights: Dict[str, str], **kwargs: Any) -> Dict[str, Any]:
    g: Dict[str, Any] = {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}},
        "2": {"class_type": "ModelSamplingFlux", "inputs": {"model": ["1", 0], "max_shift": 1.15, "base_shift": 0.5, "width": w, "height": h}},
        "3": {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "qwen_image", "device": "default"}},
        "4": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}},
        "6": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}},
        "8": {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}},
        "9": {"class_type": "EmptyLatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}},
    }
    mref = _comfy_apply_torch_compile(g, ["2", 0])
    g["5"] = {"class_type": "BasicGuider", "inputs": {"model": mref, "conditioning": ["4", 0]}}
    g["7"] = {"class_type": "BasicScheduler", "inputs": {"model": mref, "scheduler": "simple", "steps": steps, "denoise": 1.0}}
    g["10"] = {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["5", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["9", 0]}}
    _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_ming")
    return g


def _build_comfy_flux3_graph(
    w: int, h: int, steps: int, seed: int, prompt: str, weights: Dict[str, str],
    use_upsampler: Optional[bool] = None, cfg: Optional[float] = None, neg_prompt: str = "", **kwargs: Any,
) -> Dict[str, Any]:
    want_pup = _comfy_should_use_upsampler(weights, None, "upsampler") if use_upsampler is None else (bool(use_upsampler) and bool(weights.get("upsampler")))
    g: Dict[str, Any] = {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}},
        "3": {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "flux3", "device": "default"}},
        "4": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}},
        "5": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": neg_prompt or ""}},
        "9": {"class_type": "EmptyFlux2LatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}},
    }
    if want_pup:
        g["20"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["upsampler"], "type": "flux3", "device": "default"}}
        g["21"] = {"class_type": "TextGenerateV2", "inputs": {"clip": ["20", 0], "prompt": prompt, "max_length": 3584, "sampling_mode": "on", "temperature": 1.0, "top_k": 1, "top_p": 0.95, "min_p": 0.0, "repetition_penalty": 1.05, "presence_penalty": 1.5, "seed": seed, "thinking": False, "use_default_template": True, "mtp": "off", "system_prompt": _COMFY_FLUX3_PUP_SYS}}
        g["4"]["inputs"]["text"] = ["21", 0]
    mref = _comfy_apply_torch_compile(g, ["1", 0])
    g["10"] = {"class_type": "KSampler", "inputs": {"model": mref, "positive": ["4", 0], "negative": ["5", 0], "latent_image": ["9", 0], "seed": seed, "steps": steps, "cfg": float(cfg) if cfg is not None else 1.0, "sampler_name": "euler", "scheduler": "simple", "denoise": 1.0}}
    _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_flux3")
    return g


def _build_comfy_graph(
    kind: str, w: int, h: int, steps: int, seed: int, prompt: str, weights: Dict[str, str],
    cfg: Optional[float] = None, neg_prompt: str = "", enhance_prompt: Optional[bool] = None,
) -> Dict[str, Any]:
    """统一生成全部 13 套无头 ComfyUI 9e2af42e 原生节点图。"""
    if kind == "comfy_ming_image":
        return _build_comfy_ming_graph(w, h, steps, seed, prompt, weights)
    if kind == "comfy_flux3_klein":
        return _build_comfy_flux3_graph(w, h, steps, seed, prompt, weights, use_upsampler=_comfy_should_use_upsampler(weights, enhance_prompt, "upsampler"), cfg=cfg, neg_prompt=neg_prompt)
    g: Dict[str, Any] = {"1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}}}
    raw_sig = globals().get("L4_FIXED_SIGMAS_RAW") or ""

    if kind in {"comfy_qwen_image_21_turbo", "comfy_qwen_image_21"}:
        g["2"] = {"class_type": "QwenImage21Cache", "inputs": {"model": ["1", 0], "device": "auto", "dtype": "default"}}
        mref = _comfy_apply_torch_compile(g, ["2", 0])
        g["3"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "qwen_image", "device": "default"}}
        g["4"] = {"class_type": "TextEncodeQwenImage21", "inputs": {"clip": ["3", 0], "prompt": prompt, "negative_prompt": neg_prompt or "", "resolution": max(w, h)}}
        g["9"] = {"class_type": "EmptyLatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}}
        if kind == "comfy_qwen_image_21_turbo":
            g["5"] = {"class_type": "CFGGuider", "inputs": {"model": mref, "positive": ["4", 0], "negative": ["4", 1], "cfg": float(cfg) if cfg is not None else 1.0}}
            g["6"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}}
            g["7"] = {"class_type": "ManualSigmas", "inputs": {"sigmas": _comfy_format_manual_sigmas(raw_sig, _QWEN21_TURBO_SIGMAS)}}
            g["8"] = {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}}
            g["10"] = {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["5", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["9", 0]}}
            _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_qwen21t")
        else:
            g["10"] = {"class_type": "KSampler", "inputs": {"model": mref, "positive": ["4", 0], "negative": ["4", 1], "latent_image": ["9", 0], "seed": seed, "steps": steps, "cfg": float(cfg) if cfg is not None else 1.0, "sampler_name": "euler", "scheduler": "simple", "denoise": 1.0}}
            _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_qwen21")
        return g

    if kind in {"comfy_z_image_turbo", "comfy_z_image", "comfy_krea2_turbo", "comfy_krea2_raw"}:
        is_z = kind.startswith("comfy_z_image")
        is_t = kind.endswith("_turbo")
        base_m = ["1", 0]
        if is_z:
            g["2"] = {"class_type": "ModelSamplingAuraFlow", "inputs": {"model": ["1", 0], "shift": 3.0}}
            base_m = ["2", 0]
        mref = _comfy_apply_torch_compile(g, base_m)
        g["3"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "lumina2" if is_z else "krea2", "device": "default"}}
        g["4"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}}
        g["5"] = {"class_type": "ConditioningZeroOut", "inputs": {"conditioning": ["4", 0]}} if is_t else {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": neg_prompt or ""}}
        g["9"] = {"class_type": "EmptySD3LatentImage" if is_z else "EmptyLatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}}
        g["10"] = {"class_type": "KSampler", "inputs": {"model": mref, "positive": ["4", 0], "negative": ["5", 0], "latent_image": ["9", 0], "seed": seed, "steps": steps, "cfg": float(cfg) if cfg is not None else (1.0 if is_t else 4.0), "sampler_name": "res_multistep" if is_z else "euler", "scheduler": "simple", "denoise": 1.0}}
        _comfy_add_decode_save(g, ["10", 0], weights["vae"], ("nexus_zimgt" if is_t else "nexus_zimg") if is_z else ("nexus_krea2t" if is_t else "nexus_krea2"))
        return g

    if kind == "comfy_ideogram_46":
        g["2"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "ideogram4", "device": "default"}}
        g["3"] = {"class_type": "VAELoader", "inputs": {"vae_name": weights["vae"]}}
        text_in: Any = prompt
        if _comfy_should_use_upsampler(weights, enhance_prompt, "lora"):
            g["20"] = {"class_type": "LoraLoader", "inputs": {"model": ["1", 0], "clip": ["2", 0], "lora_name": weights["lora"], "strength_model": 0.0, "strength_clip": 1.0}}
            g["21"] = {"class_type": "Ideogram46MagicPrompt", "inputs": {"clip": ["20", 1], "prompt": prompt, "width": w, "height": h, "seed": seed, "max_length": 2048, "temperature": 0.7, "top_k": 20, "top_p": 0.8}}
            text_in = ["21", 0]
        # 严格接原始无 LoRA 的 clip ["2", 0]，绝不可接 ["20", 1]
        g["4"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["2", 0], "text": text_in}}
        mref = _comfy_apply_torch_compile(g, ["1", 0])
        g["5"] = {"class_type": "BasicGuider", "inputs": {"model": mref, "conditioning": ["4", 0]}}
        g["6"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}}
        g["7"] = {"class_type": "Ideogram4Scheduler", "inputs": {"steps": steps, "width": w, "height": h, "mu": 1.25, "std": 2.25, "alpha": 0.25}}
        g["8"] = {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}}
        g["9"] = {"class_type": "EmptyFlux2LatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}}
        g["10"] = {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["5", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["9", 0]}}
        _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_ideo46", vae_ref=["3", 0])
        return g

    if kind == "comfy_flux2_klein_9b":
        mref = _comfy_apply_torch_compile(g, ["1", 0])
        g["3"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "flux2", "device": "default"}}
        g["4"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}}
        g["5"] = {"class_type": "ConditioningZeroOut", "inputs": {"conditioning": ["4", 0]}}
        g["14"] = {"class_type": "CFGGuider", "inputs": {"model": mref, "positive": ["4", 0], "negative": ["5", 0], "cfg": float(cfg) if cfg is not None else 1.0}}
        g["6"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}}
        g["7"] = {"class_type": "Flux2Scheduler", "inputs": {"steps": steps, "width": w, "height": h}}
        g["8"] = {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}}
        g["9"] = {"class_type": "EmptyFlux2LatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}}
        g["10"] = {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["14", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["9", 0]}}
        _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_flux2k9")
        return g

    if kind == "comfy_p_image_oss":
        pw, ph = max(256, min(2048, (int(w) // 32) * 32)), max(256, min(2048, (int(h) // 32) * 32))
        g["2"] = {"class_type": "MiniMaxH3SigmaShift", "inputs": {"model": ["1", 0], "shift_video": 1.0, "shift_audio": 1.0}}
        mref = _comfy_apply_torch_compile(g, ["2", 0])
        g["3"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "minimax", "device": "default"}}
        # 端口 0 为 conditioning，端口 1 为 5D 24ch 隐空间，严禁改用 EmptyLatentImage
        g["4"] = {"class_type": "PH3ImageConditioning", "inputs": {"clip": ["3", 0], "prompt": prompt, "width": pw, "height": ph}}
        g["5"] = {"class_type": "BasicGuider", "inputs": {"model": mref, "conditioning": ["4", 0]}}
        g["6"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}}
        g["7"] = {"class_type": "ManualSigmas", "inputs": {"sigmas": _comfy_format_manual_sigmas(raw_sig, _P_IMAGE_OSS_SIGMAS)}}
        g["8"] = {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}}
        g["10"] = {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["5", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["4", 1]}}
        _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_pimg")
        return g

    if kind == "comfy_moss_image":
        use_dmd = bool(weights.get("lora")) and int(steps) <= 12
        base_m = ["1", 0]
        if use_dmd:
            g["2"] = {"class_type": "LoraLoaderModelOnly", "inputs": {"model": ["1", 0], "lora_name": weights["lora"], "strength_model": 1.0}}
            base_m = ["2", 0]
        mref = _comfy_apply_torch_compile(g, base_m)
        g["3"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "moss_image", "device": "default"}}
        g["4"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}}
        g["5"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": neg_prompt or ""}}
        g["9"] = {"class_type": "EmptyFlux2LatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}}
        g["10"] = {"class_type": "KSampler", "inputs": {"model": mref, "positive": ["4", 0], "negative": ["5", 0], "latent_image": ["9", 0], "seed": seed, "steps": steps, "cfg": float(cfg) if cfg is not None else (1.0 if use_dmd else 2.5), "sampler_name": "euler" if use_dmd else "er_sde", "scheduler": "simple", "denoise": 1.0}}
        _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_moss")
        return g

    if kind == "comfy_chroma1_hd":
        g["2"] = {"class_type": "ModelSamplingAuraFlow", "inputs": {"model": ["1", 0], "shift": 1.0}}
        mref = _comfy_apply_torch_compile(g, ["2", 0])
        g["3"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "chroma", "device": "default"}}
        g["14"] = {"class_type": "T5TokenizerOptions", "inputs": {"clip": ["3", 0], "min_padding": 0, "min_length": 0}}
        g["4"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["14", 0], "text": prompt}}
        g["5"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["14", 0], "text": neg_prompt or ""}}
        g["15"] = {"class_type": "CFGGuider", "inputs": {"model": mref, "positive": ["4", 0], "negative": ["5", 0], "cfg": float(cfg) if cfg is not None else 3.5}}
        g["6"] = {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}}
        g["7"] = {"class_type": "BasicScheduler", "inputs": {"model": mref, "scheduler": "beta", "steps": steps, "denoise": 1.0}}
        g["8"] = {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}}
        g["9"] = {"class_type": "EmptySD3LatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}}
        g["10"] = {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["15", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["9", 0]}}
        _comfy_add_decode_save(g, ["10", 0], weights["vae"], "nexus_chroma1")
        return g

    raise RuntimeError(f"不支持的 ComfyUI 生图工作流类型：{kind}")


def _build_comfy_launch_args(
    comfy_kind: str, repo_id: str, comfy_dir: Path, inner_port: int, yaml_path: Path, out_dir: Path, tmp_dir: Path,
    *, in_dir: Optional[Path] = None, py_exe: str = "", cc_major: Optional[int] = None, has_sage: Optional[bool] = None,
) -> Tuple[List[str], Dict[str, Any]]:
    """构造无头 ComfyUI 安全启动参数并记录真实生效的 L4 加速标志（严禁 fp16_accumulation，Qwen 阻断黑图参数）。"""
    import sys as _sys
    cmd = [
        py_exe or _sys.executable, str(comfy_dir / "main.py"),
        "--listen", "127.0.0.1", "--port", str(inner_port), "--disable-auto-launch", "--disable-metadata",
        "--extra-model-paths-config", str(yaml_path), "--output-directory", str(out_dir), "--temp-directory", str(tmp_dir),
    ]
    if in_dir is not None:
        cmd.extend(["--input-directory", str(in_dir)])
    if cc_major is None:
        try:
            import torch as _ct
            cc_major = int(_ct.cuda.get_device_capability(0)[0]) if _ct.cuda.is_available() else 0
        except Exception:
            cc_major = 0
    if has_sage is None:
        try:
            has_sage = _cg_ilu.find_spec("sageattention") is not None
        except Exception:
            has_sage = False

    is_qwen = _is_qwen_image_family(repo_id) or comfy_kind in {"comfy_qwen_image_21_turbo", "comfy_qwen_image_21"}
    is_z_base = comfy_kind == "comfy_z_image"
    sage_mode = (globals().get("L4_SAGE_ATTENTION") or "").strip().lower()
    fp8_mode = (globals().get("L4_FAST_FP8_MATMUL") or "").strip().lower()
    flags: Dict[str, Any] = {
        "engine": "comfyui", "comfy_kind": comfy_kind, "sage_attention": "off", "fast_fp8_matmul": "off",
        "vae_tiling": "on" if (globals().get("L4_VAE_TILING") or "on").strip().lower() != "off" else "off",
        "torch_compile": "on" if (globals().get("L4_TORCH_COMPILE") or "off").strip().lower() == "on" else "off",
        "teacache": "unsupported_comfy_no_custom_node" if (globals().get("L4_TEACACHE") or "off").strip().lower() == "on" else "off",
        "encoder_offload": (globals().get("L4_ENCODER_OFFLOAD") or "on").strip().lower(),
        "prompt_upsampler": (globals().get("L4_PROMPT_UPSAMPLER") or "auto").strip().lower(),
    }
    if sage_mode in {"on", "force"} or (sage_mode == "auto" and cc_major >= 8):
        if is_qwen and sage_mode != "force":
            flags["sage_attention"] = "blocked_qwen_black_image_guard"
        elif is_z_base and sage_mode != "force":
            flags["sage_attention"] = "blocked_z_image_base_black_image"
        elif 0 < cc_major < 8 and sage_mode != "force":
            flags["sage_attention"] = "skipped_sm_below_80"
        elif has_sage:
            cmd.append("--use-sage-attention")
            flags["sage_attention"] = "on_forced" if sage_mode == "force" else "on"
        else:
            flags["sage_attention"] = "missing_sageattention_fallback_sdpa"
    elif sage_mode == "auto" and 0 < cc_major < 8:
        flags["sage_attention"] = "skipped_sm_below_80"
    if fp8_mode in {"on", "1", "true"}:
        if is_qwen:
            flags["fast_fp8_matmul"] = "blocked_qwen_guard"
        else:
            cmd.extend(["--fast", "fp8_matrix_mult"])
            flags["fast_fp8_matmul"] = "on"
    return cmd, flags
