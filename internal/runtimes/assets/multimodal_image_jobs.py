class _ImgReq(BaseModel):
    # 仅由受信任网关转发的内部作业关联字段；外部网关先删除客户端同名字段。
    nexus_job_id: Optional[str] = Field(default=None, pattern=r"^[a-f0-9]{24}$")
    nexus_timeout_seconds: Optional[int] = Field(default=None, ge=1, le=1800)
    model: str = MODEL_ID
    prompt: str = Field(..., min_length=1, max_length=8000)
    size: str = DEFAULT_RESOLUTION
    n: int = Field(default=1, ge=1, le=4)
    response_format: str = "b64_json"
    width: Optional[int] = Field(default=None, ge=256, le=2048)
    height: Optional[int] = Field(default=None, ge=256, le=2048)
    num_inference_steps: Optional[int] = Field(default=None, ge=1, le=200)
    steps: Optional[int] = Field(default=None, ge=1, le=200)
    guidance_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    true_cfg_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    negative_prompt: Optional[str] = Field(default=None, max_length=4000)
    enhance_prompt: Optional[bool] = Field(default=None)
    seed: Optional[int] = Field(default=None, ge=0, le=2147483647)


_ImgReq.model_rebuild(_types_namespace=globals())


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
        "l4_runtime_flags": dict(globals().get("_L4_RUNTIME_FLAGS") or {}),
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
