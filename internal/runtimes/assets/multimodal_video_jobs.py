# 星穹算力台二代：视频异步作业控制表、步级进度回调、远端取消接口与本地 MP4 产物管理
# 严格镜像 multimodal_image_jobs.py 的安全边界与状态机，防止视频长任务取消后显卡空跑。


class _VidReq(BaseModel):
    # 仅由受信任网关转发的内部视频作业关联字段；外部网关先剥离客户端同名字段。
    nexus_job_id: Optional[str] = Field(default=None, pattern=r"^[a-f0-9]{24}$")
    nexus_timeout_seconds: Optional[int] = Field(default=None, ge=1, le=3600)
    response_format: Optional[str] = Field(default="b64_json")
    save_file: bool = Field(default=False)
    model: str = MODEL_ID
    prompt: str = Field(..., min_length=1, max_length=8000)
    frames: int = Field(default=DEFAULT_FRAMES, ge=8, le=362)
    num_frames: Optional[int] = Field(default=None, ge=8, le=362)
    fps: int = Field(default=DEFAULT_FPS, ge=4, le=60)
    width: Optional[int] = Field(default=None, ge=256, le=2048)
    height: Optional[int] = Field(default=None, ge=256, le=2048)
    resolution: Optional[str] = None
    num_inference_steps: Optional[int] = Field(default=None, ge=1, le=200)
    steps: Optional[int] = Field(default=None, ge=1, le=200)
    guidance_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    true_cfg_scale: Optional[float] = Field(default=None, ge=0.0, le=30.0)
    negative_prompt: Optional[str] = Field(default=None, max_length=4000)
    enhance_prompt: Optional[bool] = Field(default=None)
    seed: Optional[int] = Field(default=None, ge=0, le=2147483647)
    size: Optional[str] = Field(default=None, max_length=64)
    image_url: Optional[str] = Field(default=None, max_length=14_500_000)
    image: Optional[str] = Field(default=None, max_length=14_500_000)
    last_image_url: Optional[str] = Field(default=None, max_length=14_500_000)
    last_image: Optional[str] = Field(default=None, max_length=14_500_000)


_VidReq.model_rebuild(_types_namespace=globals())

_VIDEO_JOB_LOCK = threading.Lock()
_VIDEO_JOBS: Dict[str, Any] = {}


class _VideoRunControl:
    """视频单次推理生命周期控制器：管理超时截止时间、取消事件、去噪步级进度与子进程终止核验。"""

    def __init__(self, timeout: int, status: str = "queued"):
        self.deadline = time.monotonic() + max(1, int(timeout))
        self.cancel_event = threading.Event()
        self.status = status
        self.stop_unknown = False
        self.unknown_proc = None
        self.step = 0
        self.total_steps = 0
        self.progress = 0.0
        self.stage = status
        self.original_prompt = ""
        self.enhanced_prompt = ""
        self.prompt_rewrite_mode = ""
        self.touched = time.monotonic()

    def check(self) -> None:
        if self.cancel_event.is_set():
            raise HTTPException(status_code=409, detail="视频任务已取消")
        if time.monotonic() >= self.deadline:
            raise HTTPException(status_code=408, detail="视频任务执行超时")

    def update_step(self, step_num: int, total_steps: int) -> None:
        self.step = max(0, int(step_num))
        self.total_steps = max(0, int(total_steps))
        self.progress = round(min(1.0, self.step / float(self.total_steps)), 4) if self.total_steps > 0 else 0.0
        self.stage = "denoising"
        self.touched = time.monotonic()
        self.check()


def _prune_video_jobs_locked() -> None:
    now = time.monotonic()
    for key, job in list(_VIDEO_JOBS.items()):
        if job.status == "unknown" and job.unknown_proc is not None:
            try:
                if job.unknown_proc.poll() is not None:
                    job.status = "stopped"
                    job.stop_unknown = False
                    job.touched = now
            except Exception:
                pass
        if job.status in {"stopped", "cancelled", "not_found"} and now - job.touched > 3600:
            _VIDEO_JOBS.pop(key, None)


def _register_video_job(req: Any) -> Any:
    job_id = getattr(req, "nexus_job_id", None)
    if not job_id:
        return None
    with _VIDEO_JOB_LOCK:
        _prune_video_jobs_locked()
        if job_id in _VIDEO_JOBS:
            job = _VIDEO_JOBS[job_id]
            if job.status == "not_found":
                # 取消请求早于提交到达：阻断迟到的远端推理，防止幽灵渲染。
                job.status = "cancelled"
                job.touched = time.monotonic()
            raise HTTPException(status_code=409, detail="视频任务已登记或已取消")
        if len(_VIDEO_JOBS) >= 256:
            raise HTTPException(status_code=429, detail="视频任务状态表已满，请稍后重试")
        job = _VideoRunControl(getattr(req, "nexus_timeout_seconds", None) or 1800)
        _VIDEO_JOBS[job_id] = job
        return job


def _build_video_step_callback(run_control: Any, total_steps: int) -> Any:
    """构造 Diffusers 标准 callback_on_step_end 回调：每步更新进度并在被取消或超时瞬间中止推理循环。"""
    if run_control is None:
        return None
    tot = max(1, int(total_steps or 1))

    def _on_step_end(pipe: Any, step_index: int, timestep: Any, callback_kwargs: Dict[str, Any]) -> Dict[str, Any]:
        run_control.update_step(int(step_index) + 1, tot)
        return callback_kwargs

    _on_step_end._nexus_video_step_cb = True
    return _on_step_end


def _video_termination_unconfirmed_response() -> Any:
    return JSONResponse(status_code=500, content={"error": {
        "code": "video_termination_unconfirmed",
        "message": "远端视频任务终止状态尚未核实，请勿重复提交。",
    }})


def _save_video_file_artifact(raw_mp4: bytes, job_id: Optional[str] = None) -> str:
    """将生成的 MP4 原始字节落盘至当前用户私有 0700 目录并自动清理过期缓存，返回绝对文件路径。"""
    run_d = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
    base_root = Path(run_d) if (run_d and Path(run_d).is_dir() and not Path(run_d).is_symlink()) else Path(tempfile.gettempdir())
    out_dir = base_root / f"video_out_{SERVER_PORT}"
    out_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    if out_dir.is_symlink() or not out_dir.is_dir():
        raise RuntimeError("视频输出目录存在符号链接或状态异常")
    if os.name == "posix":
        try:
            os.chmod(out_dir, 0o700)
        except OSError:
            pass
    # 清理超过 30 分钟或总占用超过 512 MiB 的历史产物，防止节点磁盘被大视频撑爆
    entries, now = [], time.time()
    for path in out_dir.iterdir():
        if not path.name.startswith("nexus_vid_") or path.suffix != ".mp4" or path.is_symlink():
            continue
        try:
            st = path.stat()
            if path.is_file():
                entries.append((st.st_mtime, st.st_size, path))
        except OSError:
            continue
    total = sum(sz for _, sz, _ in entries)
    for mt, sz, path in sorted(entries, key=lambda x: x[0]):
        if now - mt <= 1800.0 and total <= 512 * 1024 * 1024:
            continue
        try:
            path.unlink()
            total -= sz
        except OSError:
            continue
    tag = job_id if (job_id and re.fullmatch(r"[a-f0-9]{24}", job_id)) else uuid.uuid4().hex[:16]
    dest = out_dir / f"nexus_vid_{tag}.mp4"
    fd, tmp_path = tempfile.mkstemp(dir=str(out_dir), prefix=".vid_art_", suffix=".mp4")
    try:
        with os.fdopen(fd, "wb") as fh:
            fh.write(raw_mp4)
        if os.name == "posix":
            os.chmod(tmp_path, 0o600)
        os.replace(tmp_path, dest)
    finally:
        if os.path.exists(tmp_path):
            try:
                os.unlink(tmp_path)
            except OSError:
                pass
    return str(dest)


@app.post("/v1/videos/jobs/{job_id}/cancel")
async def cancel_video_job(job_id: str) -> Dict[str, Any]:
    if not re.fullmatch(r"[a-f0-9]{24}", job_id):
        raise HTTPException(status_code=422, detail="无效视频任务标识")
    with _VIDEO_JOB_LOCK:
        _prune_video_jobs_locked()
        job = _VIDEO_JOBS.get(job_id)
        if job is None:
            if len(_VIDEO_JOBS) < 256:
                _VIDEO_JOBS[job_id] = _VideoRunControl(1800, "not_found")
            else:
                raise HTTPException(status_code=429, detail="视频任务状态表已满")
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
        return {
            "job_id": job_id,
            "status": "cancelled" if stopped else "cancelling",
            "stopped": stopped,
            "step": job.step,
            "total_steps": job.total_steps,
        }


@app.get("/v1/videos/jobs/{job_id}")
async def get_video_job_status(job_id: str) -> Dict[str, Any]:
    if not re.fullmatch(r"[a-f0-9]{24}", job_id):
        raise HTTPException(status_code=422, detail="无效视频任务标识")
    with _VIDEO_JOB_LOCK:
        _prune_video_jobs_locked()
        job = _VIDEO_JOBS.get(job_id)
        if job is None or job.status == "not_found":
            raise HTTPException(status_code=404, detail="视频任务不存在或已过期")
        payload: Dict[str, Any] = {
            "job_id": job_id,
            "status": job.status,
            "stage": job.stage,
            "step": job.step,
            "total_steps": job.total_steps,
            "progress": job.progress,
        }
        if job.original_prompt:
            payload["original_prompt"] = job.original_prompt
        if job.enhanced_prompt:
            payload["enhanced_prompt"] = job.enhanced_prompt
        if job.prompt_rewrite_mode:
            payload["prompt_rewrite_mode"] = job.prompt_rewrite_mode
        return payload


def _run_registered_video(req: Any, job: Any) -> Any:
    if job is None:
        return _gen_videos_impl(req)
    with _VIDEO_JOB_LOCK:
        job.check()
        job.status = "running"
        job.stage = "loading"
    try:
        result = _gen_videos_impl(req, job)
        job.check()
        return result
    finally:
        with _VIDEO_JOB_LOCK:
            job.status = "unknown" if job.stop_unknown else "stopped"
            job.stage = "done" if not job.stop_unknown else "unknown"
            job.touched = time.monotonic()
