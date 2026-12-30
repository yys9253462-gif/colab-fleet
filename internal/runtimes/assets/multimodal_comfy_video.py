# 星穹算力台二代：无头 ComfyUI @ 9e2af42e 全部 7 套零插件原生视频节点图生成器与权重解析器
# 严格逐字节对齐第一阶段实证契约（Wan2.2 A14B / Wan2.2 5B / Wan2.1 1.3B / HunyuanVideo-1.5 / Kandinsky-5 Lite / LTX-Video 2B & 13B），
# 统一经 VAEDecodeTiled(512,64,64,8) -> CreateVideo -> SaveVideo（V3 点号展平键）输出 H.264 MP4。

_LTXV_098_DISTILLED_SIGMAS = "1.0, 0.9937, 0.9875, 0.9812, 0.975, 0.9094, 0.725, 0.4219, 0.0"

_COMFY_VIDEO_KINDS = frozenset({
    "comfy_wan22_a14b_4step",
    "comfy_wan22_5b",
    "comfy_wan21_13b",
    "comfy_hunyuan15_4step",
    "comfy_kandinsky5_lite",
    "comfy_ltx_video_2b",
    "comfy_ltx_video_13b",
})

_COMFY_VIDEO_DEFAULT_STEPS = {
    "comfy_wan22_a14b_4step": 4,
    "comfy_wan22_5b": 4,
    "comfy_wan21_13b": 4,
    "comfy_hunyuan15_4step": 4,
    "comfy_kandinsky5_lite": 16,
    "comfy_ltx_video_2b": 8,
    "comfy_ltx_video_13b": 8,
}

# 每项格式：(目录分类, 首选关键词元组, 排除关键词元组, 是否必需)
_COMFY_VIDEO_WEIGHT_RULES = {
    "comfy_wan22_a14b_4step": {
        "unet_high": ("diffusion_models", ("wan2.2_t2v_high_noise", "high_noise", ".safetensors"), ("low_noise", "5b"), True),
        "unet_low": ("diffusion_models", ("wan2.2_t2v_low_noise", "low_noise", ".safetensors"), ("high_noise", "5b"), True),
        "lora_high": ("loras", ("high_noise", "lightx2v", "lora"), ("low_noise",), False),
        "lora_low": ("loras", ("low_noise", "lightx2v", "lora"), ("high_noise",), False),
        "clip": ("text_encoders", ("umt5_xxl_int8_convrot", "umt5_xxl_fp8", "umt5", ".safetensors"), (), True),
        "vae": ("vae", ("wan_2.1_vae", "wan2.1_vae", "vae", ".safetensors"), ("wan2.2_vae",), True),
    },
    "comfy_wan22_5b": {
        "unet": ("diffusion_models", ("wan2.2_ti2v_5b", "5b", "wan2.2", ".safetensors"), ("14b", "high_noise", "low_noise"), True),
        "lora": ("loras", ("fastwan", "wan2_2_5b", "wan22_ti2v_5b", "turbo", "lora"), ("14b", "high_noise", "low_noise"), False),
        "clip": ("text_encoders", ("umt5_xxl_int8_convrot", "umt5_xxl_fp8", "umt5", ".safetensors"), (), True),
        # 严防误挂 16 通道 wan_2.1_vae 导致 48 通道隐空间维度崩溃
        "vae": ("vae", ("wan2.2_vae", "vae", ".safetensors"), ("wan_2.1_vae", "wan2.1_vae"), True),
    },
    "comfy_wan21_13b": {
        "unet": ("diffusion_models", ("wan2.1_t2v_1.3b", "1.3b", "wan2.1", ".safetensors"), (), True),
        "lora": ("loras", ("self_forcing", "causvid", "rcm", "wan2_1", "lora"), (), False),
        "clip": ("text_encoders", ("umt5_xxl_int8_convrot", "umt5_xxl_fp8", "umt5", ".safetensors"), (), True),
        "vae": ("vae", ("wan_2.1_vae", "wan2.1_vae", "vae", ".safetensors"), ("wan2.2_vae",), True),
    },
    "comfy_hunyuan15_4step": {
        "unet": ("diffusion_models", ("hunyuanvideo1.5_480p_t2v_fp16", "hunyuanvideo1.5_480p", "hunyuanvideo1.5", ".safetensors"), (), True),
        "lora": ("loras", ("hunyuanvideo1.5_t2v_480p_lightx2v", "lightx2v", "lora"), (), False),
        "clip1": ("text_encoders", ("qwen_2.5_vl_7b", "qwen2.5_vl", "qwen", ".safetensors"), ("byt5",), True),
        "clip2": ("text_encoders", ("byt5_small_glyphxl", "byt5", ".safetensors"), ("qwen",), True),
        "vae": ("vae", ("hunyuanvideo15_vae", "hunyuan", "vae", ".safetensors"), (), True),
    },
    "comfy_kandinsky5_lite": {
        "unet": ("diffusion_models", ("kandinsky5lite", "kandinsky5", ".safetensors"), (), True),
        "clip1": ("text_encoders", ("qwen_2.5_vl_7b", "qwen2.5_vl", "qwen", ".safetensors"), ("clip_l",), True),
        "clip2": ("text_encoders", ("clip_l", "clip-l", ".safetensors"), ("qwen",), True),
        "vae": ("vae", ("hunyuan_video_vae", "vae", ".safetensors"), (), True),
    },
    "comfy_ltx_video_2b": {
        "ckpt": ("checkpoints", ("ltxv-2b-0.9.8-distilled", "ltxv-2b", "ltxv", ".safetensors"), ("13b",), True),
        "clip": ("text_encoders", ("t5xxl_fp8_e4m3fn_scaled", "t5xxl_fp8", "t5xxl", ".safetensors"), (), True),
    },
    "comfy_ltx_video_13b": {
        "ckpt": ("checkpoints", ("ltxv-13b-0.9.8-distilled-fp8", "ltxv-13b", "ltxv", ".safetensors"), ("2b",), True),
        "clip": ("text_encoders", ("t5xxl_fp8_e4m3fn_scaled", "t5xxl_fp8", "t5xxl", ".safetensors"), (), True),
    },
}


class _ComfyVideoOutput:
    """无头 ComfyUI 视频执行结果包装器，直接携带原始 MP4 字节流避免重复编解码。"""

    def __init__(self, mp4_bytes: bytes, revised_prompt: str = "", filename: str = ""):
        self.mp4_bytes = mp4_bytes
        self.prompt = revised_prompt or None
        self.filename = filename


def _detect_comfy_video_kind(pipe_kind: str, model_id: str) -> str:
    h = (pipe_kind or "").strip().lower()
    if h in _COMFY_VIDEO_KINDS:
        return h
    if h:
        return ""
    low = (model_id or "").strip().lower()
    if "comfy-org/hunyuan-video-1.5" in low:
        return "comfy_hunyuan15_4step"
    if "comfy-org/wan-2.1" in low:
        return "comfy_wan21_13b"
    if "kandinsky-5.0-t2v-lite-distilled16steps" in low:
        return "comfy_kandinsky5_lite"
    return ""


def _prepare_comfy_video_checkpoint_links(model_dir: str, link_root: Path) -> Path:
    """为 CheckpointLoaderSimple 建立 checkpoints/ 软链目录，把 ltxv-*.safetensors 映射入 checkpoints/ 并移出 diffusion_models/。"""
    ckpt_dir = link_root / "checkpoints"
    ckpt_dir.mkdir(parents=True, exist_ok=True)
    for old in list(ckpt_dir.iterdir()):
        try:
            if old.is_symlink() or old.is_file():
                old.unlink()
            elif old.is_dir():
                _cg_shutil.rmtree(old)
        except OSError:
            pass
    root = Path(model_dir)
    if not root.is_dir():
        return link_root
    diff_dir = link_root / "diffusion_models"
    for path in sorted(root.rglob("*.safetensors")):
        if not path.is_file():
            continue
        parts = path.relative_to(root).parts
        if any(p.startswith(".") for p in parts) or (parts and parts[0] == "_aux_base"):
            continue
        fname_low = path.name.lower()
        in_ckpt_sub = any(p.lower() == "checkpoints" for p in parts[:-1])
        if not (fname_low.startswith("ltxv-") or in_ckpt_sub):
            continue
        dst = ckpt_dir / path.name
        if not (dst.exists() or dst.is_symlink()):
            try:
                os.symlink(str(path.resolve()), str(dst))
            except OSError:
                try:
                    os.link(str(path.resolve()), str(dst))
                except OSError:
                    _cg_shutil.copy2(str(path), str(dst))
        # 移除 _prepare_comfy_model_links 放入 diffusion_models/ 的同名链接或副本，避免误扫描
        stale_diff = diff_dir / path.name
        if stale_diff.is_symlink() or stale_diff.is_file():
            try:
                stale_diff.unlink()
            except OSError:
                pass
    return link_root


def _resolve_comfy_video_weights(comfy_kind: str, mapped_dir: str) -> Dict[str, str]:
    rules = _COMFY_VIDEO_WEIGHT_RULES.get(comfy_kind)
    if not rules:
        raise RuntimeError(f"未知的 ComfyUI 视频工作流类型：{comfy_kind}")
    qtag = (globals().get("L4_QUANT_TAG") or os.environ.get("NEXUS_MM_QUANT_TAG") or "").strip().lower()
    is_hy15_cfg_dist = comfy_kind == "comfy_hunyuan15_4step" and "cfg_distilled" in qtag
    weights: Dict[str, str] = {}
    for key, (sub_dir, tokens, excludes, required) in rules.items():
        if is_hy15_cfg_dist and key == "lora":
            # fp8_cfg_distilled 档位强制清空 LoRA，严防同目录残留 LightX2V 权重触发双重蒸馏
            weights[key] = ""
            continue
        eff_tokens, eff_excludes = tokens, excludes
        if comfy_kind == "comfy_hunyuan15_4step" and key == "unet":
            if is_hy15_cfg_dist:
                eff_tokens = ("hunyuanvideo1.5_480p_t2v_cfg_distilled", "cfg_distilled", "hunyuanvideo1.5", ".safetensors")
                eff_excludes = ("t2v_fp16",)
            elif qtag == "fp16_4step":
                eff_excludes = ("cfg_distilled",)
        base = Path(mapped_dir) / sub_dir
        files = sorted(p.relative_to(base).as_posix() for p in base.rglob("*.safetensors") if p.is_file() or p.is_symlink()) if base.is_dir() else []
        filtered = [fn for fn in files if not any(ex.lower() in fn.lower() for ex in eff_excludes)]
        if not filtered and not eff_excludes:
            filtered = files
        found = next((fn for tok in eff_tokens for fn in filtered if tok.lower() in fn.lower()), "")
        if not found and required:
            raise RuntimeError(f"ComfyUI 视频权重目录 {sub_dir}/ 未找到匹配文件：{', '.join(eff_tokens)}")
        weights[key] = found
    return weights


def _comfy_add_video_decode_save(
    graph: Dict[str, Any],
    samples_ref: List[Any],
    vae_name: str,
    fps: float,
    prefix: str,
    vae_ref: Optional[List[Any]] = None,
) -> None:
    """统一接入 3D-VAE 分块解码（512, 64, 64, 8）-> CreateVideo -> SaveVideo（V3 点号展平键输出 H.264 MP4）。"""
    if vae_ref is None:
        graph["30"] = {"class_type": "VAELoader", "inputs": {"vae_name": vae_name}}
        vae_ref = ["30", 0]
    graph["31"] = {
        "class_type": "VAEDecodeTiled",
        "inputs": {
            "samples": samples_ref,
            "vae": vae_ref,
            "tile_size": 512,
            "overlap": 64,
            "temporal_size": 64,
            "temporal_overlap": 8,
        },
    }
    graph["32"] = {
        "class_type": "CreateVideo",
        "inputs": {
            "images": ["31", 0],
            "fps": float(fps),
            "bit_depth": "auto",
            "color_space": "sRGB",
            "codec": "none",
        },
    }
    # ComfyUI @ 9e2af42e V3 io.DynamicCombo 必须使用点号展平键名
    graph["33"] = {
        "class_type": "SaveVideo",
        "inputs": {
            "video": ["32", 0],
            "filename_prefix": prefix,
            "format": "mp4",
            "format.codec": "h264",
            "format.codec.encoding": "auto",
            "codec": "auto",
        },
    }


def _build_comfy_video_graph(
    kind: str,
    w: int,
    h: int,
    length: int,
    fps: float,
    steps: int,
    seed: int,
    prompt: str,
    weights: Dict[str, str],
    cfg: Optional[float] = None,
    neg_prompt: str = "",
    start_image_name: str = "",
) -> Dict[str, Any]:
    """生成全部 7 套 ComfyUI @ 9e2af42e 零插件原生视频节点图（支持 Wan2.2 5B 与 LTXV 首帧图生）。"""
    if start_image_name and kind not in {"comfy_wan22_5b", "comfy_ltx_video_2b", "comfy_ltx_video_13b"}:
        exc_cls = globals().get("HTTPException")
        raise (exc_cls(status_code=422, detail=f"当前 ComfyUI 视频引擎（{kind}）仅支持文生视频，不支持参考图输入") if exc_cls else ValueError(f"引擎 {kind} 不支持参考图"))
    raw_sig = globals().get("L4_FIXED_SIGMAS_RAW") or ""
    eff_cfg = float(cfg) if cfg is not None else 1.0
    neg = (neg_prompt or "").strip()
    comp_fn = globals().get("_comfy_apply_torch_compile")
    fmt_sig = globals().get("_comfy_format_manual_sigmas")

    if kind == "comfy_wan22_a14b_4step":
        ew, eh = _align_multiple(w, 16, lo=256, hi=1920), _align_multiple(h, 16, lo=256, hi=1920)
        elen = _align_mod_plus_one(length, 4, 9, 161)
        split_step = max(1, int(steps) // 2)
        g: Dict[str, Any] = {
            "1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet_high"], "weight_dtype": "default"}},
            "2": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet_low"], "weight_dtype": "default"}},
        }
        hi_ref: List[Any] = ["1", 0]
        lo_ref: List[Any] = ["2", 0]
        if weights.get("lora_high") and int(steps) <= 12:
            g["3"] = {"class_type": "LoraLoaderModelOnly", "inputs": {"model": hi_ref, "lora_name": weights["lora_high"], "strength_model": 1.0}}
            hi_ref = ["3", 0]
        if weights.get("lora_low") and int(steps) <= 12:
            g["4"] = {"class_type": "LoraLoaderModelOnly", "inputs": {"model": lo_ref, "lora_name": weights["lora_low"], "strength_model": 1.0}}
            lo_ref = ["4", 0]
        g["5"] = {"class_type": "ModelSamplingSD3", "inputs": {"model": hi_ref, "shift": 5.0}}
        g["6"] = {"class_type": "ModelSamplingSD3", "inputs": {"model": lo_ref, "shift": 5.0}}
        g["7"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "wan", "device": "default"}}
        g["8"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["7", 0], "text": prompt}}
        g["9"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["7", 0], "text": neg}}
        g["10"] = {"class_type": "EmptyHunyuanLatentVideo", "inputs": {"width": ew, "height": eh, "length": elen, "batch_size": 1}}
        g["11"] = {
            "class_type": "KSamplerAdvanced",
            "inputs": {
                "model": ["5", 0], "add_noise": "enable", "noise_seed": int(seed), "steps": int(steps), "cfg": eff_cfg,
                "sampler_name": "euler", "scheduler": "simple", "positive": ["8", 0], "negative": ["9", 0],
                "latent_image": ["10", 0], "start_at_step": 0, "end_at_step": split_step, "return_with_leftover_noise": "enable",
            },
        }
        g["12"] = {
            "class_type": "KSamplerAdvanced",
            "inputs": {
                "model": ["6", 0], "add_noise": "disable", "noise_seed": int(seed), "steps": int(steps), "cfg": eff_cfg,
                "sampler_name": "euler", "scheduler": "simple", "positive": ["8", 0], "negative": ["9", 0],
                "latent_image": ["11", 0], "start_at_step": split_step, "end_at_step": int(steps), "return_with_leftover_noise": "disable",
            },
        }
        _comfy_add_video_decode_save(g, ["12", 0], weights["vae"], fps or 16.0, "nexus_wan22a14b")
        return g

    if kind == "comfy_wan22_5b":
        ew, eh = _align_multiple(w, 32, lo=256, hi=1920), _align_multiple(h, 32, lo=256, hi=1920)
        elen = _align_mod_plus_one(length, 4, 9, 161)
        g = {"1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}}}
        mref: List[Any] = ["1", 0]
        if weights.get("lora") and int(steps) <= 12:
            g["2"] = {"class_type": "LoraLoaderModelOnly", "inputs": {"model": mref, "lora_name": weights["lora"], "strength_model": 1.0}}
            mref = ["2", 0]
        g["3"] = {"class_type": "ModelSamplingSD3", "inputs": {"model": mref, "shift": 8.0}}
        mref = comp_fn(g, ["3", 0]) if callable(comp_fn) else ["3", 0]
        g["4"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "wan", "device": "default"}}
        g["5"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["4", 0], "text": prompt}}
        g["6"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["4", 0], "text": neg}}
        g["30"] = {"class_type": "VAELoader", "inputs": {"vae_name": weights["vae"]}}
        # 48 通道隐空间严格使用 Wan22ImageToVideoLatent（首帧原始 IMAGE 直连，严禁经过 VAEEncode）
        g["7"] = {"class_type": "Wan22ImageToVideoLatent", "inputs": {"vae": ["30", 0], "width": ew, "height": eh, "length": elen, "batch_size": 1}}
        if start_image_name:
            g["15"] = {"class_type": "LoadImage", "inputs": {"image": start_image_name}}
            g["7"]["inputs"]["start_image"] = ["15", 0]
        g["10"] = {
            "class_type": "KSampler",
            "inputs": {
                "model": mref, "positive": ["5", 0], "negative": ["6", 0], "latent_image": ["7", 0],
                "seed": int(seed), "steps": int(steps), "cfg": eff_cfg, "sampler_name": "euler", "scheduler": "simple", "denoise": 1.0,
            },
        }
        _comfy_add_video_decode_save(g, ["10", 0], weights["vae"], fps or 24.0, "nexus_wan22_5b", vae_ref=["30", 0])
        return g

    if kind == "comfy_wan21_13b":
        ew, eh = _align_multiple(w, 16, lo=256, hi=1920), _align_multiple(h, 16, lo=256, hi=1920)
        elen = _align_mod_plus_one(length, 4, 9, 161)
        g = {"1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}}}
        mref = ["1", 0]
        if weights.get("lora") and int(steps) <= 12:
            g["2"] = {"class_type": "LoraLoaderModelOnly", "inputs": {"model": mref, "lora_name": weights["lora"], "strength_model": 1.0}}
            mref = ["2", 0]
        g["3"] = {"class_type": "ModelSamplingSD3", "inputs": {"model": mref, "shift": 8.0}}
        mref = comp_fn(g, ["3", 0]) if callable(comp_fn) else ["3", 0]
        g["4"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "wan", "device": "default"}}
        g["5"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["4", 0], "text": prompt}}
        g["6"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["4", 0], "text": neg}}
        g["7"] = {"class_type": "EmptyHunyuanLatentVideo", "inputs": {"width": ew, "height": eh, "length": elen, "batch_size": 1}}
        g["10"] = {
            "class_type": "KSampler",
            "inputs": {
                "model": mref, "positive": ["5", 0], "negative": ["6", 0], "latent_image": ["7", 0],
                "seed": int(seed), "steps": int(steps), "cfg": eff_cfg, "sampler_name": "euler", "scheduler": "simple", "denoise": 1.0,
            },
        }
        _comfy_add_video_decode_save(g, ["10", 0], weights["vae"], fps or 16.0, "nexus_wan21_13b")
        return g

    if kind == "comfy_hunyuan15_4step":
        ew, eh = _align_multiple(w, 16, lo=256, hi=1920), _align_multiple(h, 16, lo=256, hi=1920)
        elen = _align_mod_plus_one(length, 4, 9, 161)
        g = {"1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}}}
        mref = ["1", 0]
        # 严禁将 4 步 lightx2v LoRA 叠在 cfg_distilled 权重上导致双重蒸馏废片
        is_cfg_dist = "cfg_distilled" in (weights["unet"] or "").lower()
        if weights.get("lora") and int(steps) <= 12 and not is_cfg_dist:
            g["2"] = {"class_type": "LoraLoaderModelOnly", "inputs": {"model": mref, "lora_name": weights["lora"], "strength_model": 1.0}}
            mref = ["2", 0]
        g["3"] = {"class_type": "ModelSamplingSD3", "inputs": {"model": mref, "shift": 7.0}}
        mref = comp_fn(g, ["3", 0]) if callable(comp_fn) else ["3", 0]
        g["4"] = {
            "class_type": "DualCLIPLoader",
            "inputs": {"clip_name1": weights["clip1"], "clip_name2": weights["clip2"], "type": "hunyuan_video_15", "device": "default"},
        }
        g["5"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["4", 0], "text": prompt}}
        g["6"] = {"class_type": "CLIPTextEncode", "inputs": {"clip": ["4", 0], "text": neg}}
        # 必须使用 32 通道 16x 空间压缩的 EmptyHunyuanVideo15Latent，禁止误用旧版 EmptyHunyuanLatentVideo
        g["7"] = {"class_type": "EmptyHunyuanVideo15Latent", "inputs": {"width": ew, "height": eh, "length": elen, "batch_size": 1}}
        g["10"] = {
            "class_type": "KSampler",
            "inputs": {
                "model": mref, "positive": ["5", 0], "negative": ["6", 0], "latent_image": ["7", 0],
                "seed": int(seed), "steps": int(steps), "cfg": eff_cfg, "sampler_name": "euler", "scheduler": "beta", "denoise": 1.0,
            },
        }
        _comfy_add_video_decode_save(g, ["10", 0], weights["vae"], fps or 24.0, "nexus_hy15")
        return g

    if kind == "comfy_kandinsky5_lite":
        ew, eh = _align_multiple(w, 16, lo=256, hi=1920), _align_multiple(h, 16, lo=256, hi=1920)
        elen = _align_mod_plus_one(length, 4, 9, 121)
        g = {
            "1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}},
            "2": {"class_type": "ModelSamplingSD3", "inputs": {"model": ["1", 0], "shift": 5.0}},
            "3": {"class_type": "DualCLIPLoader", "inputs": {"clip_name1": weights["clip1"], "clip_name2": weights["clip2"], "type": "kandinsky5", "device": "default"}},
            "4": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}},
            "5": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": neg}},
            "30": {"class_type": "VAELoader", "inputs": {"vae_name": weights["vae"]}},
            # Kandinsky5ImageToVideo 输出 4 槽：[0]=positive, [1]=negative, [2]=latent, [3]=cond_latent
            "6": {
                "class_type": "Kandinsky5ImageToVideo",
                "inputs": {"positive": ["4", 0], "negative": ["5", 0], "vae": ["30", 0], "width": ew, "height": eh, "length": elen, "batch_size": 1},
            },
        }
        mref = comp_fn(g, ["2", 0]) if callable(comp_fn) else ["2", 0]
        g["10"] = {
            "class_type": "KSampler",
            "inputs": {
                "model": mref, "positive": ["6", 0], "negative": ["6", 1], "latent_image": ["6", 2],
                "seed": int(seed), "steps": int(steps), "cfg": eff_cfg, "sampler_name": "euler", "scheduler": "simple", "denoise": 1.0,
            },
        }
        _comfy_add_video_decode_save(g, ["10", 0], weights["vae"], fps or 24.0, "nexus_kand5", vae_ref=["30", 0])
        return g

    if kind in {"comfy_ltx_video_2b", "comfy_ltx_video_13b"}:
        ew, eh = _align_multiple(w, 32, lo=256, hi=1920), _align_multiple(h, 32, lo=256, hi=1920)
        elen = _align_mod_plus_one(length, 8, 9, 257)
        # CheckpointLoaderSimple 扫描 checkpoints/，输出 [0]=MODEL, [1]=空CLIP(不用), [2]=VAE
        g = {
            "1": {"class_type": "CheckpointLoaderSimple", "inputs": {"ckpt_name": weights["ckpt"]}},
            "2": {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "ltxv", "device": "default"}},
            "3": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["2", 0], "text": prompt}},
            "4": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["2", 0], "text": neg}},
            "5": {"class_type": "LTXVConditioning", "inputs": {"positive": ["3", 0], "negative": ["4", 0], "frame_rate": float(fps or 24.0)}},
            "7": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}},
            "8": {"class_type": "RandomNoise", "inputs": {"noise_seed": int(seed)}},
            "9": {"class_type": "EmptyLTXVLatentVideo", "inputs": {"width": ew, "height": eh, "length": elen, "batch_size": 1}},
        }
        mref = comp_fn(g, ["1", 0]) if callable(comp_fn) else ["1", 0]
        if eff_cfg > 1.01:
            g["6"] = {"class_type": "CFGGuider", "inputs": {"model": mref, "positive": ["5", 0], "negative": ["5", 1], "cfg": eff_cfg}}
        else:
            g["6"] = {"class_type": "BasicGuider", "inputs": {"model": mref, "conditioning": ["5", 0]}}
        if int(steps) == 8:
            sigmas_text = fmt_sig(raw_sig, _LTXV_098_DISTILLED_SIGMAS) if callable(fmt_sig) else (raw_sig or _LTXV_098_DISTILLED_SIGMAS)
            g["10"] = {"class_type": "ManualSigmas", "inputs": {"sigmas": sigmas_text}}
        else:
            g["10"] = {"class_type": "LTXVScheduler", "inputs": {"steps": int(steps), "max_shift": 2.05, "base_shift": 0.95, "stretch": True, "terminal": 0.1}}
        g["11"] = {
            "class_type": "SamplerCustomAdvanced",
            "inputs": {"noise": ["8", 0], "guider": ["6", 0], "sampler": ["7", 0], "sigmas": ["10", 0], "latent_image": ["9", 0]},
        }
        if start_image_name:
            g["15"] = {"class_type": "LoadImage", "inputs": {"image": start_image_name}}
            g["16"] = {"class_type": "LTXVPreprocess", "inputs": {"image": ["15", 0], "img_compression": 35}}
            g["17"] = {"class_type": "LTXVImgToVideoInplace", "inputs": {"vae": ["1", 2], "image": ["16", 0], "latent": ["9", 0], "strength": 1.0, "bypass": False}}
            g["11"]["inputs"]["latent_image"] = ["17", 0]
        prefix = "nexus_ltx2b" if kind == "comfy_ltx_video_2b" else "nexus_ltx13b"
        _comfy_add_video_decode_save(g, ["11", 0], "", fps or 24.0, prefix, vae_ref=["1", 2])
        return g

    raise RuntimeError(f"不支持的 ComfyUI 视频工作流类型：{kind}")
