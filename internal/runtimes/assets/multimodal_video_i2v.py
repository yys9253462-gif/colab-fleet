# 星穹算力台二代：视频图生视频（I2V/FL2V）严格入参校验、ComfyUI 隔离传图、
# Diffusers 零拷贝图生视图，以及 MiniMax-H3 同卡 Qwen3-VL 中文自动改写模块。
import secrets as _i2v_secrets

_VIDEO_IMG_MAX_BYTES = 10 * 1024 * 1024
_VIDEO_IMG_MAX_B64_CHARS = 14_500_000
_VIDEO_IMG_MAX_DIM = 4096
_VIDEO_IMG_MAX_PIXELS = 16_777_216
_VIDEO_IMG_URI_RE = re.compile(r"^data:image/(png|jpeg|jpg|webp);base64,(.+)$", re.IGNORECASE | re.DOTALL)
_VIDEO_IMG_EXEC_MARKERS = (b"<script", b"<svg", b"<!doctype", b"<html", b"<?php", b"javascript:", b"onerror=", b"onload=", b"\x7felf", b"#!/")
_COMFY_I2V_FIRST_ONLY_KINDS = frozenset({"comfy_wan22_5b", "comfy_ltx_video_2b", "comfy_ltx_video_13b"})
_H3_ZH_DIALOGUE_RE = re.compile(r"<d>\s*\[Chinese\][^<]*</d>", re.IGNORECASE)
_H3_SHOT_NUM_RE = re.compile(r"\[?Shot\s+(\d+)\]?", re.IGNORECASE)
_H3_REWRITE_SYS_PROMPT = (
    "You are an expert prompt writer for MiniMax-H3 audio-video generation. "
    "Rewrite the user's request into concise, vivid English H3-Context-IR using EXACTLY three sections:\n"
    "integrated_multimodal_description: <detailed visual subjects, camera movement, lighting, and synchronized audio>\n"
    "overall_soundscape: <ambient acoustics and environmental sounds>\n"
    "non_diegetic_music: <background score description, or None.>\n"
    "Rules:\n"
    "1. Preserve spoken Chinese dialogue verbatim inside <d>[Chinese] ...</d> tags without translating it.\n"
    "2. Preserve visible Chinese signage verbatim inside double quotes.\n"
    "3. Output ONLY the structured H3-Context-IR text without markdown fences or commentary."
)


def _i2v_http_error(status_code: int, detail: str) -> Exception:
    exc_cls = globals().get("HTTPException")
    return exc_cls(status_code=status_code, detail=detail) if exc_cls is not None else ValueError(f"HTTP {status_code}: {detail}")


def _pick_video_image_field(req: Any, primary_val: Any, primary_name: str, alias_name: str) -> Optional[str]:
    alias_val = getattr(req, alias_name, None)
    if (primary_val is not None and not isinstance(primary_val, str)) or (alias_val is not None and not isinstance(alias_val, str)):
        raise _i2v_http_error(422, f"字段 {primary_name}/{alias_name} 必须为字符串型内联图片数据")
    p_s, a_s = (primary_val or "").strip(), (alias_val or "").strip()
    if p_s and a_s and p_s != a_s:
        raise _i2v_http_error(400, f"{primary_name} 与 {alias_name} 同时提供但内容不一致")
    return p_s or a_s or None


def _detect_video_image_magic(raw: bytes) -> str:
    if raw.startswith(b"\x89PNG\r\n\x1a\n"): return "png"
    if raw.startswith(b"\xff\xd8\xff"): return "jpeg"
    if len(raw) >= 12 and raw[:4] == b"RIFF" and raw[8:12] == b"WEBP": return "webp"
    return ""


def _has_forbidden_image_markup(raw: bytes) -> bool:
    head, tail = raw[:4096].lower(), (raw[-1024:].lower() if len(raw) > 4096 else b"")
    return any((mk in head or (tail and mk in tail)) for mk in _VIDEO_IMG_EXEC_MARKERS)


def _validate_and_decode_video_image_data_uri(raw_val: Any, field_name: str = "image_url") -> Any:
    """严格校验内联图片 Data URI（白名单格式、<=10 MiB、魔数校验、防脚本伪造与防解压炸弹），返回 RGB PIL.Image。"""
    if not isinstance(raw_val, str):
        raise _i2v_http_error(422, f"参考图 {field_name} 必须为字符串型 Data URI")
    s = raw_val.strip()
    if not s: return None
    low = s.lower()
    if low.startswith(("http://", "https://", "file://", "/", "\\")) or "image/svg" in low[:64]:
        raise _i2v_http_error(422, f"参考图 {field_name} 仅允许 data:image/(png|jpeg|jpg|webp);base64 内联图片，禁止外链、本地路径或 SVG")
    m = _VIDEO_IMG_URI_RE.match(s)
    if not m:
        raise _i2v_http_error(422, f"参考图 {field_name} 格式无效，仅支持 data:image/(png|jpeg|jpg|webp);base64, 编码")
    declared = "jpeg" if m.group(1).lower() == "jpg" else m.group(1).lower()
    b64_payload = re.sub(r"\s+", "", m.group(2))
    if not b64_payload or len(b64_payload) > _VIDEO_IMG_MAX_B64_CHARS:
        raise _i2v_http_error(422, f"参考图 {field_name} Base64 长度超限或为空")
    try:
        raw = base64.b64decode(b64_payload, validate=True)
    except Exception:
        raise _i2v_http_error(422, f"参考图 {field_name} Base64 解码失败")
    if not raw or len(raw) > _VIDEO_IMG_MAX_BYTES:
        raise _i2v_http_error(422, f"参考图 {field_name} 解码后体积超出 10 MiB 上限或为空")
    actual = _detect_video_image_magic(raw)
    if not actual:
        raise _i2v_http_error(422, f"参考图 {field_name} 文件头魔数校验失败，仅支持真实 PNG / JPEG / WebP 图片")
    if actual != declared:
        raise _i2v_http_error(422, f"参考图 {field_name} 声明格式（{declared}）与真实文件内容（{actual}）不符")
    if _has_forbidden_image_markup(raw):
        raise _i2v_http_error(422, f"参考图 {field_name} 检测到可执行脚本或可疑标记，已安全拦截")
    try:
        from PIL import Image
        with Image.open(io.BytesIO(raw)) as im:
            fmt = (im.format or "").upper()
            if fmt and fmt != ("JPEG" if actual == "jpeg" else actual.upper()):
                raise _i2v_http_error(422, f"参考图 {field_name} 图像封装格式与声明不符")
            w, h = int(im.width), int(im.height)
            if w <= 0 or h <= 0 or w > _VIDEO_IMG_MAX_DIM or h > _VIDEO_IMG_MAX_DIM or (w * h) > _VIDEO_IMG_MAX_PIXELS:
                raise _i2v_http_error(422, f"参考图 {field_name} 分辨率超出安全上限（最大 4096x4096）")
            im.load()
            return im.convert("RGB")
    except Exception as exc:
        if exc.__class__.__name__ == "HTTPException" or (isinstance(exc, ValueError) and str(exc).startswith("HTTP ")):
            raise
        raise _i2v_http_error(422, f"参考图 {field_name} 无法解析为有效图片：{type(exc).__name__}")


def _decode_video_request_images(req: Any, first_override: Any = None) -> Tuple[Any, Any]:
    raw_first = first_override if first_override is not None else getattr(req, "image_url", None)
    first_uri = _pick_video_image_field(req, raw_first, "image_url", "image")
    last_uri = _pick_video_image_field(req, getattr(req, "last_image_url", None), "last_image_url", "last_image")
    return (
        _validate_and_decode_video_image_data_uri(first_uri, "image_url") if first_uri else None,
        _validate_and_decode_video_image_data_uri(last_uri, "last_image_url") if last_uri else None,
    )


def _assert_comfy_video_i2v_supported(comfy_kind: str, has_first: bool, has_last: bool) -> None:
    if not has_first and not has_last: return
    if has_last:
        raise _i2v_http_error(422, f"当前 ComfyUI 视频引擎（{comfy_kind}）不支持尾帧参考图输入")
    if comfy_kind not in _COMFY_I2V_FIRST_ONLY_KINDS:
        raise _i2v_http_error(422, f"当前 ComfyUI 视频引擎（{comfy_kind}）仅支持文生视频，不支持参考图输入")


def _prevalidate_video_image_request(req: Any, first_ref: Any = None) -> None:
    """入口前置校验参考图数据合法性与已知纯文生管线拦截，避免非法载荷进入 GPU 排队。"""
    first_img, last_img = _decode_video_request_images(req, first_override=first_ref)
    if first_img is None and last_img is None: return
    hint = (globals().get("PIPELINE_KIND_HINT") or "").strip().lower()
    if hint.startswith("comfy_"):
        _assert_comfy_video_i2v_supported(hint, first_img is not None, last_img is not None)


def _clean_comfy_inputs(in_dir: Path, max_bytes: int = 128 * 1024 * 1024, ttl: float = 1800.0) -> None:
    if in_dir.is_symlink() or not in_dir.is_dir():
        raise RuntimeError("ComfyUI 私有输入目录异常或为符号链接")
    entries, now = [], time.time()
    for path in in_dir.iterdir():
        if not path.name.startswith("nexus_in_") or path.suffix != ".png" or path.is_symlink(): continue
        try:
            st = path.stat()
            if path.is_file(): entries.append((st.st_mtime, st.st_size, path))
        except OSError: continue
    total = sum(sz for _, sz, _ in entries)
    for mt, sz, path in sorted(entries, key=lambda x: x[0]):
        if now - mt <= ttl and total <= max_bytes: continue
        try: path.unlink(); total -= sz
        except OSError: continue


def _comfy_prepare_video_input(in_dir: Optional[Path], first_image: Any, last_image: Any, comfy_kind: str) -> Tuple[str, Optional[Path]]:
    """将 RGB 首帧以 0600 常规 PNG 文件落盘至 ComfyUI 私有输入目录，返回 (文件名, 完整路径)。"""
    _assert_comfy_video_i2v_supported(comfy_kind, first_image is not None, last_image is not None)
    if first_image is None: return "", None
    if in_dir is None: raise RuntimeError("ComfyUI 未初始化私有输入目录（--input-directory）")
    in_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    if in_dir.is_symlink() or not in_dir.is_dir() or (hasattr(os, "getuid") and (in_dir.stat().st_uid != os.getuid() or (in_dir.stat().st_mode & 0o022))):
        raise RuntimeError("ComfyUI 私有输入目录存在符号链接或权限不符合 0700 隔离基线")
    _clean_comfy_inputs(in_dir)
    rgb = first_image.convert("RGB") if hasattr(first_image, "convert") else first_image
    buf = io.BytesIO()
    rgb.save(buf, format="PNG")
    fname = f"nexus_in_{_i2v_secrets.token_hex(12)}.png"
    fpath = in_dir / fname
    fd = os.open(str(fpath), os.O_WRONLY | os.O_CREAT | os.O_EXCL | getattr(os, "O_NOFOLLOW", 0), 0o600)
    try:
        with os.fdopen(fd, "wb") as fh: fh.write(buf.getvalue())
    except Exception:
        _comfy_cleanup_video_input(fpath)
        raise
    return fname, fpath


def _comfy_cleanup_video_input(fpath: Optional[Path]) -> None:
    if fpath is not None:
        try:
            if not fpath.is_symlink() and fpath.is_file(): fpath.unlink()
        except OSError: pass


def _as_i2v_pipeline_view(pipe: Any, target_cls: Any) -> Any:
    """零拷贝构造 Diffusers 图生视频共享视图：复用组件引用与配置并保留卸载钩子，严禁调用 .to() 或 from_pipe()。"""
    if isinstance(pipe, target_cls): return pipe
    sig = inspect.signature(target_cls.__init__)
    comps, cfg = getattr(pipe, "components", None), getattr(pipe, "config", None)
    opt_names = set(getattr(target_cls, "_optional_components", None) or ())
    init_kw: Dict[str, Any] = {}
    for pname, param in sig.parameters.items():
        if pname == "self" or param.kind in (inspect.Parameter.VAR_POSITIONAL, inspect.Parameter.VAR_KEYWORD): continue
        if isinstance(comps, dict) and pname in comps:
            init_kw[pname] = comps[pname]; continue
        try: in_cfg = (cfg is not None) and (pname in cfg)
        except Exception: in_cfg = False
        if in_cfg: init_kw[pname] = cfg[pname]
        elif hasattr(pipe, pname) and not inspect.ismethod(getattr(pipe, pname)): init_kw[pname] = getattr(pipe, pname)
        elif pname in opt_names and param.default is inspect.Parameter.empty: init_kw[pname] = None
    i2v_pipe = target_cls(**init_kw)
    for attr in ("_all_hooks", "_offload_device"):
        if hasattr(pipe, attr):
            try: setattr(i2v_pipe, attr, getattr(pipe, attr))
            except Exception: pass
    pipe_dict = getattr(pipe, "__dict__", None)
    if isinstance(pipe_dict, dict) and "_execution_device" in pipe_dict:
        try: setattr(i2v_pipe, "_execution_device", pipe_dict["_execution_device"])
        except Exception: pass
    return i2v_pipe


def _prepare_diffusers_video_pipe(pipe: Any, cls_name: str, low_id: str, first_img: Any, last_img: Any) -> Any:
    """校验 Diffusers 视频管线图生能力，并在需要时零拷贝切换至对应 I2V 管线视图。"""
    has_first, has_last = first_img is not None, last_img is not None
    if not has_first and not has_last: return pipe
    target_name = ""
    if cls_name in {"LTX2Pipeline", "LTX2ImageToVideoPipeline"} or "ltx-2" in low_id:
        if has_last: raise _i2v_http_error(422, "LTX-2.5 仅支持首帧图生视频，不支持尾帧参考图")
        target_name = "LTX2ImageToVideoPipeline"
    elif cls_name in {"LTXPipeline", "LTXImageToVideoPipeline"} or ("ltx-video" in low_id and "ltx-2" not in low_id):
        if has_last: raise _i2v_http_error(422, "LTX-Video 仅支持首帧图生视频，不支持尾帧参考图")
        target_name = "LTXImageToVideoPipeline"
    elif cls_name in {"WanPipeline", "WanImageToVideoPipeline"} or "wan2." in low_id:
        cfg, meta = getattr(pipe, "config", None), globals().get("_MODEL_INDEX_META") or {}
        expand_ts = bool((cfg.get("expand_timesteps") if hasattr(cfg, "get") else getattr(cfg, "expand_timesteps", False)) or meta.get("expand_timesteps"))
        if not (cls_name == "WanImageToVideoPipeline" or expand_ts or "ti2v" in low_id or "i2v" in low_id):
            raise _i2v_http_error(422, "当前 Wan 纯文生视频管线不支持参考图输入")
        if has_last: raise _i2v_http_error(422, "Wan 2.2 TI2V 5B 仅支持首帧图生视频，不支持尾帧参考图")
        target_name = "WanImageToVideoPipeline"
    elif cls_name == "Kandinsky5T2VPipeline" or "kandinsky-5" in low_id:
        raise _i2v_http_error(422, "Kandinsky 5.0 T2V Lite 仅支持文生视频，不支持参考图输入")
    elif cls_name == "HeliosPyramidPipeline" or "helios" in low_id:
        raise _i2v_http_error(422, "Helios-Distilled 仅支持文生视频，不支持参考图输入")
    if target_name:
        import diffusers as _df_i2v
        target_cls = getattr(_df_i2v, target_name, None)
        if target_cls is None: raise _i2v_http_error(500, f"当前 Diffusers 版本缺少 {target_name} 组件")
        return _as_i2v_pipeline_view(pipe, target_cls)
    try:
        params = inspect.signature(pipe.__call__).parameters
        if not any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values()):
            if has_first and "image" not in params: raise _i2v_http_error(422, "当前视频管线不支持首帧参考图输入")
            if has_last and "last_image" not in params: raise _i2v_http_error(422, "当前视频管线不支持尾帧参考图输入")
    except (TypeError, ValueError): pass
    return pipe


def _infer_video_frame_wh(frames: Any, fallback_w: int, fallback_h: int) -> Tuple[int, int]:
    try:
        if hasattr(frames, "ndim") and frames.ndim == 4 and len(frames.shape) >= 3:
            return int(frames.shape[2]), int(frames.shape[1])
        if isinstance(frames, (list, tuple)) and frames:
            first = frames[0]
            if hasattr(first, "size") and isinstance(first.size, tuple) and len(first.size) == 2: return int(first.size[0]), int(first.size[1])
            if hasattr(first, "shape") and len(first.shape) >= 2: return int(first.shape[1]), int(first.shape[0])
    except Exception: pass
    return int(fallback_w), int(fallback_h)


def _resize_pil_max_side(img: Any, max_side: int = 768) -> Any:
    rgb = img.convert("RGB") if hasattr(img, "convert") else img
    w, h = int(getattr(rgb, "width", 0)), int(getattr(rgb, "height", 0))
    if w <= 0 or h <= 0 or max(w, h) <= max_side: return rgb
    scale = float(max_side) / float(max(w, h))
    nw, nh = max(1, int(round(w * scale))), max(1, int(round(h * scale)))
    try:
        from PIL import Image
        return rgb.resize((nw, nh), getattr(getattr(Image, "Resampling", Image), "LANCZOS", 1))
    except Exception:
        return rgb.resize((nw, nh))


def _is_sequential_offloaded_pipe(pipe: Any, text_encoder: Any) -> bool:
    if "sequential" in str((globals().get("_L4_RUNTIME_FLAGS") or {}).get("placement") or "").lower(): return True
    if getattr(pipe, "_sequential_offload", False) or getattr(pipe, "is_sequential_offload", False): return True
    if any("sequential" in type(hk).__name__.lower() for hk in (getattr(pipe, "_all_hooks", None) or ())): return True
    named_mods = getattr(text_encoder, "named_modules", None)
    if callable(named_mods):
        try:
            for idx, (mname, mod) in enumerate(named_mods()):
                if idx > 64: break
                hk = getattr(mod, "_hf_hook", None) if mname else None
                if hk is not None and (getattr(hk, "offload", False) or "aligndevices" in type(hk).__name__.lower()): return True
        except Exception: pass
    return False


def _offload_other_h3_components(pipe: Any, text_encoder: Any, torch_mod: Any) -> bool:
    """通过 ComponentsManager.model_hooks（或 _hf_hook.other_hooks）将除 text_encoder 外的其他组件安全卸载回 CPU。"""
    mgr = getattr(pipe, "_components_manager", None) or getattr(pipe, "components_manager", None)
    hooks_obj = getattr(mgr, "model_hooks", None) if mgr is not None else None
    if not hooks_obj:
        te_hook = getattr(text_encoder, "_hf_hook", None)
        hooks_obj = getattr(te_hook, "other_hooks", None) if te_hook is not None else None
    if hooks_obj:
        pairs = list(hooks_obj.items()) if isinstance(hooks_obj, dict) else [(getattr(h, "model_id", str(i)), h) for i, h in enumerate(hooks_obj)]
        for k, hk in pairs:
            if "text_encoder" in str(k).lower() or getattr(hk, "model", None) is text_encoder or getattr(hk, "module", None) is text_encoder or getattr(hk, "component", None) is text_encoder:
                continue
            off_fn = getattr(hk, "offload", None)
            if not callable(off_fn):
                print(f"[星穹多模态] MiniMax-H3 改写卸载钩子缺少 offload()（key={k}），安全回退原词", flush=True)
                return False
            off_fn()
        if torch_mod is not None and hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available():
            try: torch_mod.cuda.empty_cache()
            except Exception: pass
        return True
    te_dev = str(getattr(text_encoder, "device", "") or "").lower()
    for comp_name in ("transformer", "vae", "audio_vae"):
        c_dev = str(getattr(getattr(pipe, comp_name, None), "device", "") or "").lower()
        if c_dev.startswith("cuda") and not te_dev.startswith("cuda"):
            print(f"[星穹多模态] MiniMax-H3 未找到卸载钩子且 {comp_name} 驻留 {c_dev}，安全回退原词", flush=True)
            return False
    return True


def _build_h3_alignment_line(task_kind: str, aligned_frames: int, last_shot: int = 1) -> str:
    sec_str, n = f"{float(aligned_frames) / 24.0:.2f}", max(1, int(last_shot))
    if task_kind == "I2VA":
        return "For the target video, at 0.00 seconds into the target video, <Picture 1> (from [Shot 1]) is fully referenced."
    if task_kind == "L2VA":
        return f"How the reference pictures align with the target video — <Picture 1> (from [Shot {n}]) aligns with the {sec_str}-second mark of the target video."
    if task_kind == "FL2VA":
        return f"How the reference pictures align with the target video — Picture 1 (from Shot 1) aligns with the 0.00-second mark of the target video; Picture 2 (from Shot {n}) aligns with the {sec_str}-second mark of the target video."
    return ""


def _normalize_h3_context_ir(raw_text: str, orig_prompt: str, task_kind: str, aligned_frames: int) -> str:
    text = (raw_text or "").strip()
    if text.startswith("```"):
        text = re.sub(r"\s*```$", "", re.sub(r"^```[A-Za-z0-9_-]*\s*", "", text)).strip()
    if len(text) < 6: return ""
    m_imd = re.search(r"(?im)^integrated_multimodal_description\s*:", text)
    body = text[m_imd.start():].strip() if m_imd else f"integrated_multimodal_description: {text}"
    missing_dlgs = [tag for tag in _H3_ZH_DIALOGUE_RE.findall(orig_prompt or "") if tag not in body]
    if missing_dlgs:
        dlg_tail = " " + " ".join(missing_dlgs)
        m_snd = re.search(r"(?im)^overall_soundscape\s*:", body)
        body = (body[:m_snd.start()].rstrip() + dlg_tail + "\n" + body[m_snd.start():]) if m_snd else (body.rstrip() + dlg_tail)
    if not re.search(r"(?im)^overall_soundscape\s*:", body):
        body = body.rstrip() + "\noverall_soundscape: Natural ambient audio synchronized with the visual scene."
    if not re.search(r"(?im)^non_diegetic_music\s*:", body):
        body = body.rstrip() + "\nnon_diegetic_music: None."
    if task_kind in {"I2VA", "L2VA", "FL2VA"}:
        shots = [int(x) for x in _H3_SHOT_NUM_RE.findall(body)]
        return f"{_build_h3_alignment_line(task_kind, aligned_frames, max(shots) if shots else 1)}\n\n{body}"
    return body


def maybe_rewrite_minimax_h3_prompt(
    pipe: Any,
    prompt: str,
    *,
    enhance_prompt: Optional[bool] = None,
    first_image: Any = None,
    last_image: Any = None,
    aligned_frames: int = 124,
    torch_mod: Any = None,
) -> Tuple[str, str]:
    """复用 MiniMax-H3 同卡 Qwen3-VL 编码器原地将中文提示词改写为官方三段式英文 H3-Context-IR。"""
    raw_prompt = (prompt or "").strip()
    if enhance_prompt is False: return prompt, "off"
    if enhance_prompt is not True and not re.search(r"[\u4e00-\u9fff]", raw_prompt): return prompt, "skipped_english"
    text_encoder, processor = getattr(pipe, "text_encoder", None), getattr(pipe, "processor", None)
    tokenizer = getattr(pipe, "tokenizer", None) or getattr(processor, "tokenizer", None)
    if text_encoder is None or not callable(getattr(text_encoder, "generate", None)) or (processor is None and tokenizer is None):
        return prompt, "fallback"
    if _is_sequential_offloaded_pipe(pipe, text_encoder): return prompt, "fallback"
    if torch_mod is None:
        try: import torch as _rw_torch; torch_mod = _rw_torch
        except Exception: torch_mod = None
    model_inputs, outputs = None, None
    try:
        if not _offload_other_h3_components(pipe, text_encoder, torch_mod): return prompt, "fallback"
        cuda_ok = bool(torch_mod is not None and hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available())
        exec_dev = torch_mod.device("cuda:0") if cuda_ok else getattr(text_encoder, "device", "cpu")
        if hasattr(text_encoder, "to") and (cuda_ok or str(getattr(text_encoder, "device", "")) != str(exec_dev)):
            text_encoder.to(exec_dev)
        has_f, has_l = first_image is not None, last_image is not None
        task_kind = "FL2VA" if (has_f and has_l) else ("I2VA" if has_f else ("L2VA" if has_l else "T2VA"))
        user_text = f"Task: {task_kind} ({aligned_frames} frames, {float(aligned_frames) / 24.0:.2f}s at 24fps).\nUser prompt:\n{raw_prompt}"
        fallback_chat = f"<|im_start|>system\n{_H3_REWRITE_SYS_PROMPT}<|im_end|>\n<|im_start|>user\n{user_text}<|im_end|>\n<|im_start|>assistant\n"
        ref_imgs = [_resize_pil_max_side(im, 768) for im in (first_image, last_image) if im is not None]
        if ref_imgs and processor is not None:
            msgs = [{"role": "system", "content": [{"type": "text", "text": _H3_REWRITE_SYS_PROMPT}]}, {"role": "user", "content": [{"type": "image"} for _ in ref_imgs] + [{"type": "text", "text": user_text}]}]
            chat_txt = processor.apply_chat_template(msgs, tokenize=False, add_generation_prompt=True) if hasattr(processor, "apply_chat_template") else fallback_chat
            try: model_inputs = processor(text=[chat_txt], images=ref_imgs, return_tensors="pt")
            except TypeError: model_inputs = processor(text=chat_txt, images=ref_imgs, return_tensors="pt")
        else:
            if tokenizer is None: return prompt, "fallback"
            msgs_txt = [{"role": "system", "content": _H3_REWRITE_SYS_PROMPT}, {"role": "user", "content": user_text}]
            chat_txt = tokenizer.apply_chat_template(msgs_txt, tokenize=False, add_generation_prompt=True) if hasattr(tokenizer, "apply_chat_template") else fallback_chat
            model_inputs = tokenizer(chat_txt, return_tensors="pt")
        if hasattr(model_inputs, "to"): model_inputs = model_inputs.to(exec_dev)
        elif isinstance(model_inputs, dict): model_inputs = {k: (v.to(exec_dev) if hasattr(v, "to") else v) for k, v in model_inputs.items()}
        in_ids = model_inputs.get("input_ids") if isinstance(model_inputs, dict) else getattr(model_inputs, "input_ids", None)
        in_len = int(in_ids.shape[-1]) if (in_ids is not None and hasattr(in_ids, "shape") and len(in_ids.shape) >= 2) else 0
        dec_tok = tokenizer or processor
        pad_id, eos_id = getattr(dec_tok, "pad_token_id", None), getattr(dec_tok, "eos_token_id", None)
        gen_kw = {
            "do_sample": False, "use_cache": True, "max_new_tokens": 640,
            "pad_token_id": int(151643 if pad_id is None else pad_id),
            "eos_token_id": int(151645 if eos_id is None else eos_id),
            "return_dict_in_generate": False,
        }
        infer_fn = getattr(torch_mod, "inference_mode", None) if torch_mod is not None else None
        with (infer_fn() if callable(infer_fn) else nullcontext()):
            outputs = text_encoder.generate(**model_inputs, **gen_kw)
        gen_slice = outputs[:, in_len:] if (in_len > 0 and hasattr(outputs, "shape") and len(outputs.shape) >= 2 and int(outputs.shape[-1]) > in_len) else outputs
        if hasattr(dec_tok, "batch_decode"):
            decoded_list = dec_tok.batch_decode(gen_slice, skip_special_tokens=True)
            decoded = str(decoded_list[0] if decoded_list else "")
        else:
            row = gen_slice[0] if (isinstance(gen_slice, (list, tuple)) or (hasattr(gen_slice, "ndim") and gen_slice.ndim >= 2)) else gen_slice
            decoded = str(dec_tok.decode(row, skip_special_tokens=True))
        normalized = _normalize_h3_context_ir(decoded, raw_prompt, task_kind, aligned_frames)
        return (normalized, "builtin_h3_qwen3vl") if normalized else (prompt, "fallback")
    except Exception as exc:
        print(f"[星穹多模态] MiniMax-H3 同卡改写安全回退原词：{type(exc).__name__}: {str(exc)[:200]}", flush=True)
        return prompt, "fallback"
    finally:
        # 仅释放临时张量；保留 text_encoder 驻留显存供紧随其后的视频编码步零搬运复用
        outputs = None
        model_inputs = None
        if torch_mod is not None and hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available():
            try: torch_mod.cuda.empty_cache()
            except Exception: pass
