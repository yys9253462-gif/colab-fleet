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
    repo_toks = _repo_name_tokens(low_id) if "_repo_name_tokens" in globals() else set(low_id.rsplit("/", 1)[-1].replace("_", "-").replace(".", "-").split("-"))
    cls_name = _PIPELINE_CLS_NAME or type(pipe).__name__
    kw: Dict[str, Any] = {"prompt": prompt, "width": w, "height": h}
    neg = (req_negative_prompt or "").strip() if req_negative_prompt is not None else ""
    def_cfg_fn = globals().get("_parse_default_guidance_scale")
    eff_g = req_guidance_scale if req_guidance_scale is not None else (def_cfg_fn() if callable(def_cfg_fn) else None)

    flagship_kw = _build_flagship_image_kwargs(
        cls_name, low_id, w, h, req_steps, req_guidance_scale, req_true_cfg_scale, req_negative_prompt, req_enhance_prompt, pipe_kind
    )
    if flagship_kw is not None:
        kw.update(flagship_kw)
    elif cls_name == "ZImagePipeline" or "z-image" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        if "turbo" in repo_toks:
            kw["guidance_scale"] = float(eff_g) if eff_g is not None else 0.0
        else:
            kw["guidance_scale"] = float(eff_g) if eff_g is not None else 4.0
            kw["cfg_normalization"] = False
            if neg:
                kw["negative_prompt"] = neg
    elif "sdxl-turbo" in low_id or "sdxl_turbo" in low_id:
        raw_steps = req_steps if req_steps is not None else (DEFAULT_STEPS if DEFAULT_STEPS <= 8 else 4)
        kw["num_inference_steps"] = max(1, min(8, int(raw_steps)))
        kw["guidance_scale"] = float(eff_g) if eff_g is not None else 0.0
    elif cls_name == "Flux2KleinPipeline" or "flux.2-klein" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        if _MODEL_INDEX_META.get("is_distilled") is not False and "base" not in repo_toks:
            kw["guidance_scale"] = float(eff_g) if eff_g is not None else 1.0
        else:
            kw["guidance_scale"] = float(eff_g) if eff_g is not None else 4.0
    elif cls_name == "GlmImagePipeline" or "glm-image" in low_id:
        kw["width"] = _align_multiple(w, 32, lo=512, hi=2048)
        kw["height"] = _align_multiple(h, 32, lo=512, hi=2048)
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        kw["guidance_scale"] = float(eff_g) if eff_g is not None else 1.5
        if neg:
            kw["negative_prompt"] = neg
    elif cls_name == "LongCatImagePipeline" or "longcat-image" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        kw["guidance_scale"] = float(eff_g) if eff_g is not None else 4.0
        kw["enable_cfg_renorm"] = True
        if neg:
            kw["negative_prompt"] = neg
    elif cls_name == "ChromaPipeline" or "chroma1" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        kw["guidance_scale"] = float(eff_g) if eff_g is not None else 3.0
        if neg:
            kw["negative_prompt"] = neg
    else:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        is_fast = "turbo" in repo_toks or "schnell" in repo_toks
        if is_fast and eff_g is None:
            kw["guidance_scale"] = 0.0
        elif eff_g is not None:
            kw["guidance_scale"] = float(eff_g)
        if neg and not is_fast:
            kw["negative_prompt"] = neg

    if pipe_kind.startswith("comfy_"):
        eff_cf_cfg = req_true_cfg_scale if req_true_cfg_scale is not None else eff_g
        cf_kw: Dict[str, Any] = {"prompt": prompt, "width": w, "height": h, "num_inference_steps": max(1, int(req_steps if req_steps is not None else DEFAULT_STEPS)), "seed": req_seed, "enhance_prompt": req_enhance_prompt}
        if eff_cf_cfg is not None: cf_kw["guidance_scale"] = float(eff_cf_cfg)
        if neg: cf_kw["negative_prompt"] = neg
        return cf_kw
    if callable(globals().get("_apply_l4_image_call_kwargs")):
        _apply_l4_image_call_kwargs(kw, MODEL_ID, pipe_kind)
    gen = _build_torch_generator(req_seed)
    if gen is not None: kw["generator"] = gen
    return kw if pipe_kind.startswith("modular_") else _filter_kwargs_for_callable(pipe.__call__, kw)


def _image_termination_unconfirmed_response() -> Any:
    return JSONResponse(status_code=500, content={"error": {
        "code": "image_termination_unconfirmed",
        "message": "Remote image termination unconfirmed; do not resubmit.",
    }})


@app.post("/v1/images/generations")
def gen_images(req: _ImgReq) -> Any:
    if MODALITY != "image":
        raise HTTPException(status_code=400, detail=f"当前服务模态为 {MODALITY}，不支持图像生成")
    norm_fmt = (req.response_format or "b64_json").strip().lower()
    if norm_fmt not in {"b64_json", "url"}:
        raise HTTPException(status_code=422, detail="不支持的 response_format（仅支持 b64_json 或 url）")
    job = _register_image_job(req)
    try:
        if job is None:
            return _run_on_gpu_thread(_gen_images_impl, req)
        return _run_on_gpu_thread(_run_registered_image, req, job)
    except HTTPException:
        if job is not None and job.stop_unknown:
            return _image_termination_unconfirmed_response()
        raise
    except _ComfyTerminationUnconfirmed:
        return _image_termination_unconfirmed_response()
    except Exception as exc:
        if job is not None and job.stop_unknown:
            return _image_termination_unconfirmed_response()
        err_text = f"{type(exc).__name__}: {str(exc)[:400]}"
        print(f"[星穹多模态] 图像推理异常：{err_text}", flush=True)
        return JSONResponse(status_code=500, content={"error": {"message": err_text}})
    finally:
        if job is not None:
            with _IMAGE_JOB_LOCK:
                if job.status == "queued":
                    job.status = "stopped"
                    job.touched = time.monotonic()


def _gen_images_impl(req: _ImgReq, run_control: Any = None) -> Dict[str, Any]:
    w, h = _parse_wh(req.size)
    if req.width is not None:
        w = _align_multiple(req.width, 16, lo=256, hi=2048)
    if req.height is not None:
        h = _align_multiple(req.height, 16, lo=256, hi=2048)
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    norm_fmt = (req.response_format or "b64_json").strip().lower()
    raw_imgs: List[Tuple[Any, str]] = []
    pe_skipped = False
    with _LOCK:
        if run_control is not None:
            run_control.check()
        pipe, pipe_kind = _load_pipeline_locked() if run_control is None else _load_pipeline_locked(run_control)
        call_kw = _build_image_call_kwargs(
            pipe, req.prompt, w, h,
            req_steps=req_steps, req_guidance_scale=req.guidance_scale, req_seed=req.seed,
            req_negative_prompt=req.negative_prompt, req_true_cfg_scale=req.true_cfg_scale,
            req_enhance_prompt=req.enhance_prompt, pipe_kind=pipe_kind,
        )
        if run_control is not None and pipe_kind.startswith("comfy_"):
            call_kw["run_control"] = run_control
        is_flux3 = pipe_kind in {"modular_flux3_distilled", "modular_flux3", "comfy_flux3_klein"}
        # 对齐 FLUX.3/ERNIE 扩写开关：禁扩写时不触发二次改写；显式请求扩写但组件未加载时安全降级并打标回报。
        saved_order = None
        sub_blocks = _flux3_sub_blocks(pipe) if (is_flux3 and callable(globals().get("_flux3_sub_blocks"))) else None
        if is_flux3 and req.enhance_prompt is False and sub_blocks is not None and "prompt_upsampler" in sub_blocks:
            saved_order = list(sub_blocks.items())
            sub_blocks.pop("prompt_upsampler", None)
        if (_PIPELINE_CLS_NAME == "ErnieImagePipeline" or "ernie-image" in MODEL_ID.lower()) and getattr(pipe, "pe", None) is None and getattr(pipe, "prompt_enhancer", None) is None:
            call_kw["use_pe"] = False
            pe_skipped = pe_skipped or (req.enhance_prompt is True)
        if is_flux3 and req.enhance_prompt is True and globals().get("_BUILTIN_PE_ENABLED") is False:
            pe_skipped = True
        try:
            import torch as _infer_torch
            infer_ctx_fn = getattr(_infer_torch, "inference_mode", None)
        except Exception:
            infer_ctx_fn = None
        try:
            for _i in range(req.n):
                if run_control is not None:
                    run_control.check()
                with (infer_ctx_fn() if callable(infer_ctx_fn) else nullcontext()):
                    out = pipe(**call_kw)
                if run_control is not None:
                    run_control.check()
                img, revised_prompt = _extract_image_and_revised_prompt(out, req.prompt)
                if img is None or not hasattr(img, "save"):
                    raise HTTPException(status_code=502, detail="生图模型未返回有效图像对象")
                raw_imgs.append((img, revised_prompt))
        finally:
            if saved_order is not None and sub_blocks is not None:
                sub_blocks.clear()
                sub_blocks.update(saved_order)

    items = []
    for img, revised_prompt in raw_imgs:
        buf = io.BytesIO()
        img.save(buf, format="PNG")
        b64 = base64.b64encode(buf.getvalue()).decode("ascii")
        entry: Dict[str, Any] = {"b64_json": b64, "revised_prompt": revised_prompt}
        if norm_fmt == "url":
            entry["url"] = f"data:image/png;base64,{b64}"
        items.append(entry)
    resp: Dict[str, Any] = {"created": int(time.time()), "model": req.model or MODEL_ID, "data": items}
    if pe_skipped:
        resp["builtin_pe_enabled"] = False
        resp["x_nexus_pe_skipped"] = True
    return resp


@app.post("/v1/videos/generations")
def gen_videos(req: _VidReq) -> Any:
    if MODALITY != "video":
        raise HTTPException(status_code=400, detail=f"当前服务模态为 {MODALITY}，不支持视频生成")
    # 保留 req.image_url 显式读取供安全审计守卫核验，并委托前置校验内联图 Data URI / 魔数 / 上限
    first_ref = req.image_url if hasattr(req, "image_url") else None
    precheck = globals().get("_prevalidate_video_image_request")
    if callable(precheck):
        precheck(req, first_ref)
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    if req_steps is not None and req_steps < 2 and (
        PIPELINE_KIND_HINT == "modular_minimax_h3" or MODEL_ID.rsplit("/", 1)[-1].strip().lower() == "minimax-h3"
    ):
        raise HTTPException(status_code=422, detail="MiniMax-H3 视频生成至少需要 2 个推理步数")
    handler = globals().get("_handle_gen_videos")
    return handler(req) if callable(handler) else _run_on_gpu_thread(_gen_videos_impl, req)
