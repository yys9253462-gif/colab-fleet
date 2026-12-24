# 网关关联的图像作业状态只在本节点私有服务内存中维护。
_IMAGE_JOB_LOCK = threading.Lock()
_IMAGE_JOBS: Dict[str, Any] = {}
_COMFY_RECOVERY_LOCK = threading.Lock()
_COMFY_RECOVERY_LAST = 0.0
_COMFY_RECOVERY_ACTIVE = False
_COMFY_RECOVERY_NEEDED = False


class _ImageRunControl:
    def __init__(self, timeout: int, status: str = "queued"):
        self.deadline = time.monotonic() + timeout
        self.cancel_event = threading.Event()
        self.status = status
        self.stop_unknown = False
        self.unknown_proc = None
        self.touched = time.monotonic()

    def check(self) -> None:
        if self.cancel_event.is_set():
            raise HTTPException(status_code=409, detail="图像任务已取消")
        if time.monotonic() >= self.deadline:
            raise HTTPException(status_code=408, detail="图像任务执行超时")


def _prune_image_jobs_locked() -> None:
    now = time.monotonic()
    for key, job in list(_IMAGE_JOBS.items()):
        if job.status == "unknown" and job.unknown_proc is not None:
            try:
                if job.unknown_proc.poll() is not None:
                    job.status = "stopped"
                    job.stop_unknown = False
                    job.touched = now
            except Exception:
                pass
        if job.status in {"stopped", "cancelled", "not_found"} and now - job.touched > 1800:
            _IMAGE_JOBS.pop(key, None)


def _register_image_job(req: Any) -> Any:
    job_id = getattr(req, "nexus_job_id", None)
    if not job_id:
        return None
    with _IMAGE_JOB_LOCK:
        _prune_image_jobs_locked()
        if job_id in _IMAGE_JOBS:
            job = _IMAGE_JOBS[job_id]
            if job.status == "not_found":
                # 取消请求先于生图请求到达：阻止迟到的远程提交。
                job.status = "cancelled"
                job.touched = time.monotonic()
            raise HTTPException(status_code=409, detail="图像任务已登记或已取消")
        if len(_IMAGE_JOBS) >= 256:
            raise HTTPException(status_code=429, detail="图像任务状态表已满，请稍后重试")
        job = _ImageRunControl(getattr(req, "nexus_timeout_seconds", None) or 1800)
        _IMAGE_JOBS[job_id] = job
        return job


@app.post("/v1/images/jobs/{job_id}/cancel")
async def cancel_image_job(job_id: str):
    import re
    if not re.fullmatch(r"[a-f0-9]{24}", job_id):
        raise HTTPException(status_code=422, detail="无效图像任务标识")
    with _IMAGE_JOB_LOCK:
        _prune_image_jobs_locked()
        job = _IMAGE_JOBS.get(job_id)
        if job is None:
            # 未知不等于已停止；记录取消屏障以拒绝可能迟到的提交。
            if len(_IMAGE_JOBS) < 256:
                _IMAGE_JOBS[job_id] = _ImageRunControl(1800, "not_found")
            else:
                raise HTTPException(status_code=429, detail="图像任务状态表已满")
            return {"job_id": job_id, "status": "not_found", "stopped": False}
        if job.status == "not_found":
            return {"job_id": job_id, "status": "not_found", "stopped": False}
        job.cancel_event.set()
        if job.status == "unknown" and job.unknown_proc is not None:
            try:
                if job.unknown_proc.poll() is not None:
                    job.stop_unknown = False
                    job.status = "stopped"
            except Exception:
                pass
        job.touched = time.monotonic()
        if job.status == "queued":
            job.status = "cancelled"
        stopped = job.status in {"cancelled", "stopped"} and not job.stop_unknown
        return {"job_id": job_id, "status": "cancelled" if stopped else "cancelling", "stopped": stopped}


def _run_registered_image(req: Any, job: Any) -> Any:
    if job is None:
        return _gen_images_impl(req)
    with _IMAGE_JOB_LOCK:
        job.check()
        job.status = "running"
    try:
        result = _gen_images_impl(req, job)
        job.check()
        return result
    finally:
        with _IMAGE_JOB_LOCK:
            job.status = "unknown" if job.stop_unknown else "stopped"
            job.touched = time.monotonic()


def _schedule_comfy_recovery() -> None:
    global _COMFY_RECOVERY_LAST, _COMFY_RECOVERY_ACTIVE, _COMFY_RECOVERY_NEEDED
    with _COMFY_RECOVERY_LOCK:
        _COMFY_RECOVERY_NEEDED = True
        if _COMFY_RECOVERY_ACTIVE or time.monotonic() - _COMFY_RECOVERY_LAST < 30.0:
            return
        _COMFY_RECOVERY_LAST = time.monotonic()
        _COMFY_RECOVERY_ACTIVE = True
    def recover():
        global _COMFY_RECOVERY_ACTIVE, _COMFY_RECOVERY_NEEDED
        try:
            with _LOCK:
                _load_pipeline_locked()
            with _COMFY_RECOVERY_LOCK:
                _COMFY_RECOVERY_NEEDED = False
        except Exception as exc:
            print(f"[星穹多模态] ComfyUI 恢复未成功：{type(exc).__name__}", flush=True)
        finally:
            with _COMFY_RECOVERY_LOCK:
                _COMFY_RECOVERY_ACTIVE = False
    try:
        _GPU_EXECUTOR.submit(recover)
    except Exception:
        with _COMFY_RECOVERY_LOCK:
            _COMFY_RECOVERY_ACTIVE = False


@app.get("/health")
async def health():  # 异步：不占用推理请求所在的线程池，队列积压时探针仍能及时响应
    started = globals().get("_CURRENT_TASK_STARTED_AT")
    alive = globals().get("_comfy_pipe_alive")
    comfy_dead = bool(_PIPELINE is not None and _PIPELINE_KIND.startswith("comfy_") and callable(alive) and not alive(_PIPELINE))
    recovering = comfy_dead or globals().get("_COMFY_RECOVERY_NEEDED", False)
    if recovering:
        schedule = globals().get("_schedule_comfy_recovery")
        if callable(schedule):
            schedule()
    in_flight_s = round(max(0.0, time.monotonic() - started), 1) if isinstance(started, (int, float)) else 0.0
    payload = {
        "status": "loading" if recovering else ("ok" if (_PIPELINE is not None or not EAGER_LOAD) else ("error" if _LOAD_ERROR else "loading")),
        "model": MODEL_ID,
        "modality": MODALITY,
        "loaded": _PIPELINE is not None and not recovering,
        "backend": _PIPELINE_KIND or MODALITY,
        "load_error": _LOAD_ERROR,
        "fallback": _FALLBACK_NOTE or None,
        "builtin_pe_enabled": globals().get("_BUILTIN_PE_ENABLED"),
        "in_flight_seconds": in_flight_s,
    }
    if recovering:
        return JSONResponse(status_code=503, content=payload)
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
        "data": [{"id": MODEL_ID, "object": "model", "created": int(time.time()), "owned_by": "colab-nexus"}],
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
    repo_toks = _repo_name_tokens(low_id) if "_repo_name_tokens" in globals() else set(low_id.rsplit("/", 1)[-1].replace("_", "-").replace(".", "-").split("-"))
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
        if "turbo" in repo_toks:
            kw["guidance_scale"] = 0.0
        else:
            kw["guidance_scale"] = float(req_guidance_scale) if req_guidance_scale is not None else 4.0
            kw["cfg_normalization"] = False
            if neg:
                kw["negative_prompt"] = neg
    elif "sdxl-turbo" in low_id or "sdxl_turbo" in low_id:
        raw_steps = req_steps if req_steps is not None else (DEFAULT_STEPS if DEFAULT_STEPS <= 8 else 4)
        kw["num_inference_steps"] = max(1, min(8, int(raw_steps)))
        kw["guidance_scale"] = 0.0
    elif cls_name == "Flux2KleinPipeline" or "flux.2-klein" in low_id:
        kw["num_inference_steps"] = max(1, req_steps if req_steps is not None else DEFAULT_STEPS)
        if _MODEL_INDEX_META.get("is_distilled") is not False and "base" not in repo_toks:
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
        is_fast = "turbo" in repo_toks or "schnell" in repo_toks
        if is_fast:
            kw["guidance_scale"] = 0.0
        elif req_guidance_scale is not None:
            kw["guidance_scale"] = float(req_guidance_scale)
        if neg and not is_fast:
            kw["negative_prompt"] = neg

    if pipe_kind.startswith("comfy_"):
        return {"prompt": prompt, "width": w, "height": h, "num_inference_steps": max(1, int(req_steps if req_steps is not None else DEFAULT_STEPS)), "seed": req_seed, "enhance_prompt": req_enhance_prompt}
    if callable(globals().get("_apply_l4_image_call_kwargs")):
        _apply_l4_image_call_kwargs(kw, MODEL_ID, pipe_kind)
    gen = _build_torch_generator(req_seed)
    if gen is not None: kw["generator"] = gen
    return kw if pipe_kind.startswith("modular_") else _filter_kwargs_for_callable(pipe.__call__, kw)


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
        raise
    except Exception as exc:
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
        # 对齐 FLUX.3 扩写：显式 enhance_prompt=False 时临时摘除 prompt_upsampler 防二次改写；
        # 显式 enhance_prompt=True 但内置扩写器已关闭时打标回报，不再静默双向跳过。
        saved_order = None
        sub_blocks = _flux3_sub_blocks(pipe) if (is_flux3 and callable(globals().get("_flux3_sub_blocks"))) else None
        if is_flux3 and req.enhance_prompt is False and sub_blocks is not None and "prompt_upsampler" in sub_blocks:
            saved_order = list(sub_blocks.items())
            sub_blocks.pop("prompt_upsampler", None)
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


def _normalize_video_audio_tensor(audio: Any) -> Any:
    # 音画合轨音频张量标准化（BUG-89）：将 MiniMax-H3/LTX-2 产出的 3D bfloat16 张量 [1, C, T] 或 1D/时间前置张量统一规整为 2D float32 CPU [C, T]
    import torch

    aud_tensor = audio if hasattr(audio, "detach") else torch.as_tensor(audio)
    for attr in ("detach", "float", "cpu"):
        fn = getattr(aud_tensor, attr, None)
        if callable(fn):
            aud_tensor = fn()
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


def _export_video_bytes(frames: Any, fps: int, audio: Any = None, audio_sr: Optional[int] = None, drop_flag: Optional[List[bool]] = None) -> bytes:
    from diffusers import utils as dutils

    run_d = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
    tmp_dir = run_d if (run_d and Path(run_d).is_dir() and not Path(run_d).is_symlink()) else None
    with tempfile.NamedTemporaryFile(dir=tmp_dir, prefix="vid_", suffix=".mp4", delete=False) as tf:
        tmp_mp4 = tf.name
    if os.name == "posix":
        try:
            os.chmod(tmp_mp4, 0o600)
        except OSError:
            pass
    try:
        encoded = False
        if audio is not None and hasattr(dutils, "encode_video"):
            try:
                aud_tensor = _normalize_video_audio_tensor(audio)
                dutils.encode_video(frames, fps=int(fps), output_path=tmp_mp4, audio=aud_tensor, audio_sample_rate=int(audio_sr or 24000))
                if Path(tmp_mp4).is_file() and Path(tmp_mp4).stat().st_size > 128:
                    encoded = True
            except Exception as enc_exc:
                print(f"[星穹多模态] 音画合并编码回退纯视频导出：{type(enc_exc).__name__}: {enc_exc}", flush=True)
                if drop_flag is not None:
                    drop_flag.append(True)
        if not encoded:
            if audio is not None and drop_flag is not None and not drop_flag:
                drop_flag.append(True)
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
        PIPELINE_KIND_HINT == "modular_minimax_h3" or MODEL_ID.rsplit("/", 1)[-1].strip().lower() == "minimax-h3"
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


def _norm_video_float01(arr: Any, np_mod: Any) -> Any:
    a = np_mod.asarray(arr)
    if a.dtype == np_mod.uint8 or (a.size > 0 and float(a.max()) > 1.5):
        return np_mod.clip(a.astype(np_mod.float32) / 255.0, 0.0, 1.0)
    f = a.astype(np_mod.float32)
    return np_mod.clip((f + 1.0) * 0.5 if (f.size > 0 and float(f.min()) < -0.05 and float(f.max()) <= 1.5) else f, 0.0, 1.0)


def _extract_video_frames(out: Any, vids: Any = None) -> Any:
    cand = vids if vids is not None else (getattr(out, "frames", None) if hasattr(out, "frames") else out)
    # 剥离最外层 batch 维（兼容 LTX [[PIL,...]] 与 WanPipeline 5D ndarray (B,F,H,W,C) 防 imageio 通道数异常）
    while isinstance(cand, (list, tuple)) and cand and (isinstance(cand[0], (list, tuple)) or getattr(cand[0], "ndim", 0) >= 4):
        cand = cand[0]
    if hasattr(cand, "detach") and callable(getattr(cand, "cpu", None)):
        cand = cand.detach().float().cpu().numpy()
    while getattr(cand, "ndim", 0) >= 5 and len(cand) > 0:
        cand = cand[0]
    if cand is None or (hasattr(cand, "__len__") and len(cand) == 0):
        raise HTTPException(status_code=502, detail="视频模型未返回有效帧序列")
    if getattr(cand, "ndim", 0) == 4:
        import numpy as np
        arr = np.asarray(cand)
        if arr.shape[-1] not in (1, 2, 3, 4):
            arr = arr.transpose(1, 2, 3, 0) if arr.shape[0] in (1, 3, 4) else (arr.transpose(0, 2, 3, 1) if arr.shape[1] in (1, 3, 4) else arr)
        return _norm_video_float01(arr, np)
    if isinstance(cand, (list, tuple)) and getattr(cand[0], "ndim", 0) == 3:
        import numpy as np
        return [_norm_video_float01(a.transpose(1, 2, 0) if (a.shape[-1] not in (1, 2, 3, 4) and a.shape[0] in (1, 3, 4)) else a, np) for a in (np.asarray(fr) for fr in cand)]
    return cand


def _parse_audio_sr(sr_raw: Any, default: int = 24000) -> int:
    if isinstance(sr_raw, (list, tuple)):
        sr_raw = sr_raw[0] if sr_raw else None
    if sr_raw is None or isinstance(sr_raw, bool):
        return default
    try:
        val = int(sr_raw)
        return val if 8000 <= val <= 192000 else default
    except (TypeError, ValueError):
        return default


def _norm_audio_track(aud_raw: Any) -> Any:
    if aud_raw is None:
        return None
    if isinstance(aud_raw, (list, tuple)):
        return aud_raw[0] if aud_raw else None
    return aud_raw


def _gen_videos_impl(req: _VidReq) -> Dict[str, Any]:
    fields_set = getattr(req, "model_fields_set", None)
    if fields_set is None:
        fields_set = getattr(req, "__fields_set__", set()) or set()
    req_frames = int(req.num_frames) if (req.num_frames is not None and "frames" not in fields_set) else int(req.frames)
    req_steps = req.num_inference_steps if req.num_inference_steps is not None else req.steps
    eff_steps = max(1, int(req_steps)) if req_steps is not None else max(1, int(DEFAULT_STEPS))
    eff_req_w, eff_req_h = req.width, req.height
    if (eff_req_w is None or eff_req_h is None) and req.resolution:
        res_w, res_h = _parse_optional_wh(req.resolution)
        if eff_req_w is None and res_w is not None:
            eff_req_w = res_w
        if eff_req_h is None and res_h is not None:
            eff_req_h = res_h
    neg = (req.negative_prompt or "").strip() if getattr(req, "negative_prompt", None) else ""
    vid_gen = _build_torch_generator(req.seed)
    actual_frames = req_frames
    w, h = 768, 512
    audio_track, audio_sr = None, 24000
    with _LOCK:
        pipe, kind = _load_pipeline_locked()
        cls_name = _PIPELINE_CLS_NAME or type(pipe).__name__
        low_id = MODEL_ID.lower()
        with _torch_inference_ctx():
            if kind == "modular_minimax_h3":
                if req_steps is not None and req_steps < 2:
                    raise HTTPException(status_code=422, detail="MiniMax-H3 视频生成至少需要 2 个推理步数")
                eff_steps = max(2, eff_steps)
                actual_frames = _align_minimax_frames(req_frames)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 960, 544, 32, lo=256, hi=1920)
                h3_kw: Dict[str, Any] = {
                    "prompt": req.prompt, "num_frames": actual_frames, "width": w, "height": h,
                    "num_inference_steps": eff_steps, "output": ["videos", "audio", "sampling_rate"],
                }
                if vid_gen is not None:
                    h3_kw["generator"] = vid_gen
                out = pipe(**h3_kw)
                vids = out["videos"] if isinstance(out, dict) else getattr(out, "videos", None)
                frames = _extract_video_frames(out, vids)
                audio_track = _norm_audio_track(out.get("audio") if isinstance(out, dict) else getattr(out, "audio", None))
                audio_sr = _parse_audio_sr(out.get("sampling_rate") if isinstance(out, dict) else getattr(out, "sampling_rate", None), 24000)
            elif cls_name == "LTX2Pipeline" or "ltx-2" in low_id:
                actual_frames = _align_mod_plus_one(req_frames, 8, 9, 257)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                raw_kw: Dict[str, Any] = {"prompt": req.prompt, "num_frames": actual_frames, "width": w, "height": h, "frame_rate": float(req.fps)}
                if any(tok in low_id for tok in ("ltx-2.5", "distilled")):
                    raw_kw.update({"guidance_scale": 1.0, "audio_guidance_scale": 1.0, "stg_scale": 0.0, "audio_stg_scale": 0.0, "modality_scale": 1.0, "audio_modality_scale": 1.0})
                    if eff_steps == 8:
                        try:
                            from diffusers.pipelines.ltx2.utils import DISTILLED_SIGMA_VALUES
                            if "sigmas" in _filter_kwargs_for_callable(pipe.__call__, {"sigmas": []}):
                                raw_kw["sigmas"] = list(DISTILLED_SIGMA_VALUES)
                            else:
                                raw_kw["num_inference_steps"] = eff_steps
                        except Exception:
                            raw_kw["num_inference_steps"] = eff_steps
                    else:
                        raw_kw["num_inference_steps"] = eff_steps
                else:
                    raw_kw["num_inference_steps"] = eff_steps
                    if req.guidance_scale is not None:
                        raw_kw["guidance_scale"] = float(req.guidance_scale)
                    if neg:
                        raw_kw["negative_prompt"] = neg
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = _extract_video_frames(out)
                audio_track = _norm_audio_track(getattr(out, "audio", None))
                voc_cfg = getattr(getattr(pipe, "vocoder", None), "config", None)
                audio_sr = _parse_audio_sr(getattr(voc_cfg, "output_sampling_rate", None), 24000)
            elif cls_name == "LTXPipeline" or ("ltx-video" in low_id and "ltx-2" not in low_id):
                actual_frames = _align_mod_plus_one(req_frames, 8, 9, 257)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                raw_kw = {"prompt": req.prompt, "num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps}
                if req.guidance_scale is not None:
                    raw_kw["guidance_scale"] = float(req.guidance_scale)
                if neg:
                    raw_kw["negative_prompt"] = neg
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = _extract_video_frames(out)
            elif cls_name == "Kandinsky5T2VPipeline" or "kandinsky-5" in low_id:
                actual_frames = _align_mod_plus_one(req_frames, 4, 9, 121)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 32, lo=256, hi=1920)
                raw_kw = {"prompt": req.prompt, "num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps,
                          "guidance_scale": float(req.guidance_scale) if req.guidance_scale is not None else 5.0}
                if neg:
                    raw_kw["negative_prompt"] = neg
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = _extract_video_frames(out)
            elif cls_name == "HeliosPyramidPipeline" or "helios" in low_id:
                actual_frames = _align_mod_plus_one(req_frames, 4, 9, 241)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 640, 384, 16, lo=256, hi=1280)
                raw_kw = {"prompt": req.prompt, "num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps}
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = _extract_video_frames(out)
            elif cls_name == "WanPipeline" or "wan2." in low_id:
                actual_frames = _align_mod_plus_one(req_frames, 4, 9, 161)
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 832, 480, 16, lo=256, hi=1280)
                raw_kw = {"prompt": req.prompt, "num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps}
                if req.guidance_scale is not None:
                    raw_kw["guidance_scale"] = float(req.guidance_scale)
                if neg:
                    raw_kw["negative_prompt"] = neg
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = _extract_video_frames(out)
            else:
                actual_frames = req_frames
                w, h = _resolve_video_wh(eff_req_w, eff_req_h, 768, 512, 16, lo=256, hi=2048)
                raw_kw = {"prompt": req.prompt, "num_frames": actual_frames, "width": w, "height": h, "num_inference_steps": eff_steps}
                if req.guidance_scale is not None:
                    raw_kw["guidance_scale"] = float(req.guidance_scale)
                if neg:
                    raw_kw["negative_prompt"] = neg
                if vid_gen is not None:
                    raw_kw["generator"] = vid_gen
                out = pipe(**_filter_kwargs_for_callable(pipe.__call__, raw_kw))
                frames = _extract_video_frames(out)

    drop_flag: List[bool] = []
    raw_mp4 = _export_video_bytes(frames, req.fps, audio=audio_track, audio_sr=audio_sr, drop_flag=drop_flag)
    b64 = base64.b64encode(raw_mp4).decode("ascii")
    entry: Dict[str, Any] = {"b64_json": b64, "frames": actual_frames, "fps": req.fps, "width": w, "height": h, "mime_type": "video/mp4"}
    if drop_flag:
        entry["audio_dropped"] = True
    return {
        "id": f"vid-{uuid.uuid4().hex[:12]}",
        "object": "video.generation",
        "created": int(time.time()),
        "model": req.model or MODEL_ID,
        "status": "completed",
        "data": [entry],
    }
