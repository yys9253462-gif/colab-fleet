@app.get("/health")
async def health():  # 异步：不占用推理请求所在的线程池，队列积压时探针仍能及时响应
    payload = {
        "status": "ok" if (_PIPELINE is not None or not EAGER_LOAD) else ("error" if _LOAD_ERROR else "loading"),
        "model": MODEL_ID,
        "modality": MODALITY,
        "loaded": _PIPELINE is not None,
        "backend": _PIPELINE_KIND or MODALITY,
        "load_error": _LOAD_ERROR,
        "fallback": _FALLBACK_NOTE or None,
    }
    if EAGER_LOAD:
        if _LOAD_ERROR:
            return JSONResponse(status_code=500, content=payload)
        if _PIPELINE is None:
            return JSONResponse(status_code=503, content=payload)
    return payload


@app.get("/v1/models")
async def list_models() -> Dict[str, Any]:
    return {
        "object": "list",
        "data": [
            {
                "id": MODEL_ID,
                "object": "model",
                "created": int(time.time()),
                "owned_by": "colab-nexus",
            }
        ],
    }


def _build_image_call_kwargs(
    pipe: Any,
    prompt: str,
    w: int,
    h: int,
    req_steps: Optional[int] = None,
    req_guidance_scale: Optional[float] = None,
    req_seed: Optional[int] = None,
    req_negative_prompt: Optional[str] = None,
    req_true_cfg_scale: Optional[float] = None,
    req_enhance_prompt: Optional[bool] = None,
    pipe_kind: str = "",
) -> Dict[str, Any]:
    low_id = MODEL_ID.lower()
    cls_name = _PIPELINE_CLS_NAME or type(pipe).__name__
    kw: Dict[str, Any] = {"prompt": prompt, "width": w, "height": h}
    neg = (req_negative_prompt or "").strip() if req_negative_prompt is not None else ""

    flagship_kw = _build_flagship_image_kwargs(
        cls_name, low_id, w, h, req_steps, req_guidance_scale, req_true_cfg_scale, req_negative_prompt, req_enhance_prompt, pipe_kind
    )
    if flagship_kw is not None:
        kw.update(flagship_kw)
    elif cls_name == "ZImagePipeline" or "z-image" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        if "turbo" in low_id:
            # Z-Image-Turbo 蒸馏模型官方明确要求 guidance_scale=0.0
            kw["guidance_scale"] = 0.0
        else:
            # Z-Image 非蒸馏原版默认 CFG=4.0，支持热调与反向提示词覆盖
            kw["guidance_scale"] = float(req_guidance_scale) if req_guidance_scale is not None else 4.0
            kw["cfg_normalization"] = False
            if neg:
                kw["negative_prompt"] = neg
    elif "sdxl-turbo" in low_id or "sdxl_turbo" in low_id:
        # SDXL-Turbo 蒸馏模型官方要求 guidance_scale=0.0，默认 4 步并兼容用户显式指定 1~8 步小步数
        raw_steps = req_steps if req_steps is not None else (DEFAULT_STEPS if DEFAULT_STEPS <= 8 else 4)
        kw["num_inference_steps"] = max(1, min(8, int(raw_steps)))
        kw["guidance_scale"] = 0.0
    elif cls_name == "Flux2KleinPipeline" or "flux.2-klein" in low_id:
        # FLUX.2-klein 蒸馏模型官方要求 guidance_scale=1.0；非蒸馏 base 版默认 CFG=4.0
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        if _MODEL_INDEX_META.get("is_distilled") is not False and "base" not in low_id:
            kw["guidance_scale"] = 1.0
        else:
            kw["guidance_scale"] = float(req_guidance_scale) if req_guidance_scale is not None else 4.0
    elif cls_name == "GlmImagePipeline" or "glm-image" in low_id:
        kw["width"] = _align_multiple(w, 32, lo=512, hi=2048)
        kw["height"] = _align_multiple(h, 32, lo=512, hi=2048)
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        kw["guidance_scale"] = float(req_guidance_scale) if req_guidance_scale is not None else 1.5
        if neg:
            kw["negative_prompt"] = neg
    elif cls_name == "LongCatImagePipeline" or "longcat-image" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        kw["guidance_scale"] = float(req_guidance_scale) if req_guidance_scale is not None else 4.0
        kw["enable_cfg_renorm"] = True
        if neg:
            kw["negative_prompt"] = neg
    elif cls_name == "ChromaPipeline" or "chroma1" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        kw["guidance_scale"] = float(req_guidance_scale) if req_guidance_scale is not None else 3.0
        if neg:
            kw["negative_prompt"] = neg
    else:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        if "turbo" in low_id or "schnell" in low_id:
            kw["guidance_scale"] = 0.0
        elif req_guidance_scale is not None:
            kw["guidance_scale"] = float(req_guidance_scale)
        if neg and "turbo" not in low_id and "schnell" not in low_id:
            kw["negative_prompt"] = neg

    gen = _build_torch_generator(req_seed)
    if gen is not None:
        kw["generator"] = gen
    # ModularPipeline.__call__ 通过 **kwargs 透传各块输入，直接保留已验证字典；标准 Diffusers 管线按签名安全过滤
    if pipe_kind.startswith("modular_"):
        return kw
    return _filter_kwargs_for_callable(pipe.__call__, kw)


@app.post("/v1/images/generations")
def gen_images(req: _ImgReq) -> Any:
    if MODALITY != "image":
        raise HTTPException(status_code=400, detail=f"当前服务模态为 {MODALITY}，不支持图像生成")
    try:
        return _run_on_gpu_thread(_gen_images_impl, req)
    except HTTPException:
        raise
    except Exception as exc:
        err_text = f"{type(exc).__name__}: {str(exc)[:400]}"
        print(f"[星穹多模态] 图像推理异常：{err_text}", flush=True)
        return JSONResponse(status_code=500, content={"error": {"message": err_text}})


def _gen_images_impl(req: _ImgReq) -> Dict[str, Any]:
    w, h = _parse_wh(req.size)
    if req.width is not None:
        w = _align_multiple(req.width, 16, lo=256, hi=2048)
    if req.height is not None:
        h = _align_multiple(req.height, 16, lo=256, hi=2048)
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    with _LOCK:
        pipe, pipe_kind = _load_pipeline_locked()
        items = []
        call_kw = _build_image_call_kwargs(
            pipe,
            req.prompt,
            w,
            h,
            req_steps=req_steps,
            req_guidance_scale=req.guidance_scale,
            req_seed=req.seed,
            req_negative_prompt=req.negative_prompt,
            req_true_cfg_scale=req.true_cfg_scale,
            req_enhance_prompt=req.enhance_prompt,
            pipe_kind=pipe_kind,
        )
        try:
            import torch as _infer_torch
            infer_ctx_fn = getattr(_infer_torch, "inference_mode", None)
        except Exception:
            infer_ctx_fn = None
        for _i in range(req.n):
            with (infer_ctx_fn() if callable(infer_ctx_fn) else nullcontext()):
                out = pipe(**call_kw)
            img, revised_prompt = _extract_image_and_revised_prompt(out, req.prompt)
            buf = io.BytesIO()
            img.save(buf, format="PNG")
            b64 = base64.b64encode(buf.getvalue()).decode("ascii")
            entry: Dict[str, Any] = {"b64_json": b64, "revised_prompt": revised_prompt}
            if req.response_format == "url":
                entry["url"] = f"data:image/png;base64,{b64}"
            items.append(entry)
    return {"created": int(time.time()), "model": req.model or MODEL_ID, "data": items}


def _normalize_video_audio_tensor(audio: Any) -> Any:
    # 音画合轨音频张量标准化（BUG-89）：将 MiniMax-H3/LTX-2 产出的 3D bfloat16 张量 [1, C, T] 或 1D/时间前置张量统一规整为 2D float32 CPU [C, T]
    import torch

    aud_tensor = audio if hasattr(audio, "detach") else torch.as_tensor(audio)
    if hasattr(aud_tensor, "detach"):
        aud_tensor = aud_tensor.detach()
    if hasattr(aud_tensor, "float"):
        aud_tensor = aud_tensor.float()
    if hasattr(aud_tensor, "cpu"):
        aud_tensor = aud_tensor.cpu()
    while hasattr(aud_tensor, "ndim") and aud_tensor.ndim > 2:
        aud_tensor = aud_tensor[0]
    if hasattr(aud_tensor, "ndim") and aud_tensor.ndim == 1:
        aud_tensor = aud_tensor.unsqueeze(0)
    elif hasattr(aud_tensor, "ndim") and aud_tensor.ndim == 2 and hasattr(aud_tensor, "shape"):
        if int(aud_tensor.shape[1]) <= 8 and int(aud_tensor.shape[0]) > int(aud_tensor.shape[1]):
            aud_tensor = aud_tensor.T
    if hasattr(aud_tensor, "contiguous"):
        aud_tensor = aud_tensor.contiguous()
    return aud_tensor


def _export_video_bytes(frames: Any, fps: int, audio: Any = None, audio_sr: Optional[int] = None) -> bytes:
    from diffusers import utils as dutils

    with tempfile.NamedTemporaryFile(suffix=".mp4", delete=False) as tf:
        tmp_mp4 = tf.name
    try:
        encoded = False
        if audio is not None and hasattr(dutils, "encode_video"):
            try:
                aud_tensor = _normalize_video_audio_tensor(audio)
                dutils.encode_video(
                    frames,
                    fps=int(fps),
                    output_path=tmp_mp4,
                    audio=aud_tensor,
                    audio_sample_rate=int(audio_sr or 24000),
                )
                if Path(tmp_mp4).is_file() and Path(tmp_mp4).stat().st_size > 128:
                    encoded = True
            except Exception as enc_exc:
                print(f"[星穹多模态] 音画合并编码回退纯视频导出：{type(enc_exc).__name__}: {enc_exc}", flush=True)
        if not encoded:
            dutils.export_to_video(frames, tmp_mp4, fps=int(fps))
        return Path(tmp_mp4).read_bytes()
    finally:
        try:
            Path(tmp_mp4).unlink(missing_ok=True)
        except OSError:
            pass


@app.post("/v1/videos/generations")
def gen_videos(req: _VidReq) -> Any:
    if getattr(req, "image_url", None) and req.image_url.strip():
        raise HTTPException(status_code=400, detail="当前视频引擎仅支持文字生成，请移除参考图")
    if MODALITY != "video":
        raise HTTPException(status_code=400, detail=f"当前服务模态为 {MODALITY}，不支持视频生成")
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    if req_steps is not None and req_steps < 2 and (
        PIPELINE_KIND_HINT == "modular_minimax_h3" or MODEL_ID.lower() == "minimaxai/minimax-h3"
    ):
        raise HTTPException(status_code=422, detail="MiniMax-H3 视频生成至少需要 2 个推理步数")
    try:
        return _run_on_gpu_thread(_gen_videos_impl, req)
    except HTTPException:
        raise
    except Exception as exc:
        err_text = f"{type(exc).__name__}: {str(exc)[:400]}"
        print(f"[星穹多模态] 视频推理异常：{err_text}", flush=True)
        return JSONResponse(status_code=500, content={"error": {"message": err_text}})


def _parse_optional_wh(res_str: Optional[str]) -> Tuple[Optional[int], Optional[int]]:
    raw = (res_str or "").strip().lower().replace("×", "x")
    if "x" not in raw:
        return None, None
    try:
        w_s, h_s = raw.split("x", 1)
        w, h = int(w_s.strip()), int(h_s.strip())
        if 256 <= w <= 2048 and 256 <= h <= 2048:
            return w, h
    except Exception:
        pass
    return None, None


def _resolve_video_wh(
    req_w: Optional[int],
    req_h: Optional[int],
    fallback_w: int,
    fallback_h: int,
    multiple: int,
    lo: int = 256,
    hi: int = 2048,
) -> Tuple[int, int]:
    # 优先级：请求显式宽高/resolution > 启动环境变量 DEFAULT_RESOLUTION（非空或显式非默认占位） > 模型默认最佳画幅
    env_res = _RAW_ENV_RESOLUTION or (DEFAULT_RESOLUTION if DEFAULT_RESOLUTION != "1024x1024" else "")
    env_w, env_h = _parse_optional_wh(env_res)
    raw_w = req_w if req_w is not None else (env_w if env_w is not None else fallback_w)
    raw_h = req_h if req_h is not None else (env_h if env_h is not None else fallback_h)
    return _align_multiple(raw_w, multiple, lo=lo, hi=hi), _align_multiple(raw_h, multiple, lo=lo, hi=hi)


def _gen_videos_impl(req: _VidReq) -> Dict[str, Any]:
    fields_set = getattr(req, "model_fields_set", set()) or set()
    req_frames = (
        int(req.num_frames)
        if (req.num_frames is not None and "frames" not in fields_set)
        else int(req.frames)
    )
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    eff_steps = max(1, int(req_steps)) if req_steps is not None else max(1, int(DEFAULT_STEPS))
    eff_req_w = req.width
    eff_req_h = req.height
    if (eff_req_w is None or eff_req_h is None) and req.resolution:
        res_w, res_h = _parse_optional_wh(req.resolution)
        if eff_req_w is None and res_w is not None:
            eff_req_w = res_w
        if eff_req_h is None and res_h is not None:
            eff_req_h = res_h
    vid_gen = _build_torch_generator(req.seed)
    actual_frames = req_frames
    with _LOCK:
        pipe, kind = _load_pipeline_locked()
        cls_name = _PIPELINE_CLS_NAME or type(pipe).__name__
        low_id = MODEL_ID.lower()
        audio_track = None
        audio_sr = 24000

        with _torch_inference_ctx():
            if kind == "modular_minimax_h3":
                if req_steps is not None and req_steps < 2:
                    raise HTTPException(status_code=422, detail="MiniMax-H3 视频生成至少需要 2 个推理步数")
                eff_steps = max(2, eff_steps)
                # MiniMax-H3 为 CFG 蒸馏模型：严禁传 guidance_scale / negative_prompt，帧数须对齐 17*n + 5 且 >= 124，宽高 32 倍数
                actual_frames = _align_minimax_frames(req_frames)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 960, 544, 32, lo=256, hi=1920)
                h3_kw: Dict[str, Any] = {
                    "prompt": req.prompt,
                    "num_frames": actual_frames,
                    "width": w,
                    "height": h,
                    "num_inference_steps": eff_steps,
                    "output": ["videos", "audio", "sampling_rate"],
                }
                if vid_gen is not None:
                    h3_kw["generator"] = vid_gen
                out = pipe(**h3_kw)
                vids = out["videos"] if isinstance(out, dict) else getattr(out, "videos", None)
                frames = vids[0] if vids is not None else (out.frames[0] if hasattr(out, "frames") else out[0])
                aud_raw = out.get("audio") if isinstance(out, dict) else getattr(out, "audio", None)
                if aud_raw is not None:
                    audio_track = aud_raw[0] if isinstance(aud_raw, (list, tuple)) and aud_raw else aud_raw
                sr_raw = out.get("sampling_rate") if isinstance(out, dict) else getattr(out, "sampling_rate", None)
                if sr_raw:
                    audio_sr = int(sr_raw)
            elif cls_name == "LTX2Pipeline" or "ltx-2" in low_id:
                # LTX-2.5 音画视频：vae_scale_factors=[8,32,32]，帧数严格 8*n+1，宽高 32 倍数
                actual_frames = _align_mod_plus_one(req_frames, 8, 9, 257)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                raw_kw: Dict[str, Any] = {
                    "prompt": req.prompt,
                    "num_frames": actual_frames,
                    "width": w,
                    "height": h,
                    "frame_rate": float(req.fps),
                }
                if any(tok in low_id for tok in ("ltx-2.5", "distilled", "fp8")):
                    raw_kw.update(
                        {
                            "guidance_scale": 1.0,
                            "audio_guidance_scale": 1.0,
                            "stg_scale": 0.0,
                            "audio_stg_scale": 0.0,
                            "modality_scale": 1.0,
                            "audio_modality_scale": 1.0,
                        }
                    )
                    if req_steps is not None or eff_steps != 8:
                        raw_kw["num_inference_steps"] = eff_steps
                    else:
                        try:
                            from diffusers.pipelines.ltx2.utils import DISTILLED_SIGMA_VALUES
                            raw_kw["sigmas"] = list(DISTILLED_SIGMA_VALUES)
                        except Exception:
                            raw_kw["num_inference_steps"] = eff_steps
                else:
                    raw_kw["num_inference_steps"] = eff_steps
                    if req.guidance_scale is not None:
                        raw_kw["guidance_scale"] = float(req.guidance_scale)
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = out.frames[0] if hasattr(out, "frames") else out[0]
                aud_raw = getattr(out, "audio", None)
                if aud_raw is not None:
                    audio_track = aud_raw[0] if isinstance(aud_raw, (list, tuple)) and aud_raw else aud_raw
                voc = getattr(pipe, "vocoder", None)
                voc_cfg = getattr(voc, "config", None)
                if voc_cfg is not None and getattr(voc_cfg, "output_sampling_rate", None):
                    audio_sr = int(voc_cfg.output_sampling_rate)
            elif cls_name == "LTXPipeline" or ("ltx-video" in low_id and "ltx-2" not in low_id):
                # 经典 Lightricks/LTX-Video：帧数 8*n+1，宽高 32 倍数（尊重 DEFAULT_STEPS / DEFAULT_RESOLUTION）
                actual_frames = _align_mod_plus_one(req_frames, 8, 9, 257)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                raw_kw = {
                    "prompt": req.prompt,
                    "num_frames": actual_frames,
                    "width": w,
                    "height": h,
                    "num_inference_steps": eff_steps,
                }
                if req.guidance_scale is not None:
                    raw_kw["guidance_scale"] = float(req.guidance_scale)
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = out.frames[0] if hasattr(out, "frames") else out[0]
            elif cls_name == "Kandinsky5T2VPipeline" or "kandinsky-5" in low_id:
                # Kandinsky-5.0-T2V-Lite：帧数 4*n+1（支持至 121 帧），宽高 32 倍数，CFG=5.0
                actual_frames = _align_mod_plus_one(req_frames, 4, 9, 121)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                raw_kw = {
                    "prompt": req.prompt,
                    "num_frames": actual_frames,
                    "width": w,
                    "height": h,
                    "num_inference_steps": eff_steps,
                    "guidance_scale": float(req.guidance_scale) if req.guidance_scale is not None else 5.0,
                }
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = out.frames[0] if hasattr(out, "frames") else out[0]
            elif cls_name == "HeliosPyramidPipeline" or "helios" in low_id:
                # Helios-Distilled 14B 实时长视频：帧数 4*n+1，宽高 16 倍数
                actual_frames = _align_mod_plus_one(req_frames, 4, 9, 241)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 640, 384, 16, lo=256, hi=1280)
                raw_kw = {
                    "prompt": req.prompt,
                    "num_frames": actual_frames,
                    "width": w,
                    "height": h,
                    "num_inference_steps": eff_steps,
                }
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = out.frames[0] if hasattr(out, "frames") else out[0]
            elif cls_name == "WanPipeline" or "wan2." in low_id:
                # Wan2.1 / Wan2.2：帧数严格 4*n+1，宽高 16 倍数，尊重 DEFAULT_STEPS / DEFAULT_RESOLUTION
                actual_frames = _align_mod_plus_one(req_frames, 4, 9, 161)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 832, 480, 16, lo=256, hi=1280)
                raw_kw = {
                    "prompt": req.prompt,
                    "num_frames": actual_frames,
                    "width": w,
                    "height": h,
                    "num_inference_steps": eff_steps,
                }
                if req.guidance_scale is not None:
                    raw_kw["guidance_scale"] = float(req.guidance_scale)
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = out.frames[0] if hasattr(out, "frames") else out[0]
            else:
                actual_frames = req_frames
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 16, lo=256, hi=2048)
                raw_kw = {
                    "prompt": req.prompt,
                    "num_frames": actual_frames,
                    "width": w,
                    "height": h,
                    "num_inference_steps": eff_steps,
                }
                if req.guidance_scale is not None:
                    raw_kw["guidance_scale"] = float(req.guidance_scale)
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = out.frames[0] if hasattr(out, "frames") else out[0]

        raw_mp4 = _export_video_bytes(frames, req.fps, audio=audio_track, audio_sr=audio_sr)
    b64 = base64.b64encode(raw_mp4).decode("ascii")
    return {
        "id": f"vid-{uuid.uuid4().hex[:12]}",
        "object": "video.generation",
        "created": int(time.time()),
        "model": req.model or MODEL_ID,
        "status": "completed",
        "data": [
            {
                "b64_json": b64,
                "frames": actual_frames,
                "fps": req.fps,
                "mime_type": "video/mp4",
            }
        ],
    }

