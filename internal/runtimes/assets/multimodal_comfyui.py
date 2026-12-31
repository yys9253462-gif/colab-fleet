# 星穹算力台二代：无头 ComfyUI 本地桥接与生命周期守护引擎（支持全部 13 套 9e2af42e 原生节点图路由）
import atexit as _cf_atexit, ctypes as _cf_ctypes, random as _cf_rand, signal as _cf_sig, socket as _cf_sock, subprocess as _cf_subp, sys as _cf_sys
import urllib.error as _cf_uerr, urllib.parse as _cf_uparse, urllib.request as _cf_ureq, secrets as _cf_secrets

_COMFY_PROC = None
_COMFY_PID_FILE: Optional[Path] = None
_CF_PRCTL = None
if _cf_sys.platform.startswith("linux"):
    try:
        _cf_prctl_fn = _cf_ctypes.CDLL("libc.so.6").prctl
        _cf_prctl_fn.argtypes = [_cf_ctypes.c_int, _cf_ctypes.c_ulong, _cf_ctypes.c_ulong, _cf_ctypes.c_ulong, _cf_ctypes.c_ulong]
        _CF_PRCTL = _cf_prctl_fn
    except Exception:
        _CF_PRCTL = None


def _comfy_pdeathsig_preexec() -> None:
    """在 Linux 上为无头 ComfyUI 子进程绑定 PR_SET_PDEATHSIG(SIGTERM)，防止外层被 SIGKILL 后显存孤儿泄漏。"""
    if _CF_PRCTL is not None:
        try: _CF_PRCTL(1, int(_cf_sig.SIGTERM), 0, 0, 0)
        except Exception: pass


def _write_comfy_pid_file(pid_path: Path, pid: int) -> None:
    try:
        if pid_path.is_symlink(): pid_path.unlink()
        fd = os.open(str(pid_path), os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0), 0o600)
        with os.fdopen(fd, "w", encoding="ascii") as fh: fh.write(f"{int(pid)}\n")
    except Exception: pass


def _pick_comfy_loopback_port(base_port: int) -> int:
    for cand in [base_port + 100, base_port + 101, base_port + 102, 0]:
        with _cf_sock.socket(_cf_sock.AF_INET, _cf_sock.SOCK_STREAM) as s:
            try:
                s.bind(("127.0.0.1", 0 if cand > 65000 else cand))
                return int(s.getsockname()[1])
            except OSError: continue
    raise RuntimeError("无法为本地 ComfyUI 引擎分配回环端口")


def _locate_comfy_repo_dir() -> Path:
    env_dir = (os.environ.get("NEXUS_COMFYUI_DIR") or "").strip()
    if env_dir:
        cfg = Path(env_dir)
        if cfg.is_symlink() or not cfg.is_dir() or not (cfg / "main.py").is_file():
            raise RuntimeError("固定修订版 ComfyUI 目录不可用，拒绝回退到其他版本")
        return cfg
    for d in (Path("/opt/nexus-repos/ComfyUI"), Path.home() / ".local/opt/nexus-repos/ComfyUI", Path(os.environ.get("NEXUS_RUN_DIR") or "/tmp") / "repos/ComfyUI"):
        if d.is_dir() and (d / "main.py").is_file(): return d
    raise RuntimeError("未找到 ComfyUI 源码目录（缺少 main.py），请检查阶段 A.6 安装日志")


def _find_subdir_weight(model_dir: str, subdir: str, preferred_tokens: Tuple[str, ...], required: bool = True) -> str:
    base = Path(model_dir) / subdir
    files = sorted(p.relative_to(base).as_posix() for p in base.rglob("*.safetensors") if p.is_file()) if base.is_dir() else []
    for tok in preferred_tokens:
        for fn in files:
            if tok.lower() in fn.lower(): return fn
    if required: raise RuntimeError(f"模型目录 {subdir}/ 未找到匹配权重：{', '.join(preferred_tokens)}")
    return ""


def _comfy_http_json(base_url: str, path: str, payload: Optional[Dict[str, Any]] = None, timeout: float = 30.0) -> Any:
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    req = _cf_ureq.Request(f"{base_url}{path}", data=data, headers={"Content-Type": "application/json"} if data is not None else {}, method="POST" if data is not None else "GET")
    with _cf_ureq.urlopen(req, timeout=timeout) as resp:
        raw = resp.read(4 * 1024 * 1024 + 1)
        if len(raw) > 4 * 1024 * 1024: raise RuntimeError("ComfyUI JSON 响应超过 4 MiB")
        return json.loads(raw.decode("utf-8", "replace")) if raw else {}


def _comfy_http_bytes(base_url: str, path: str, timeout: float = 30.0, max_bytes: int = 32 * 1024 * 1024) -> bytes:
    with _cf_ureq.urlopen(f"{base_url}{path}", timeout=timeout) as resp:
        raw = resp.read(max_bytes + 1)
        if len(raw) > max_bytes:
            raise RuntimeError(f"ComfyUI 产物响应超过 {max_bytes // (1024 * 1024)} MiB 上限")
        return raw


def _clean_comfy_outputs(out_dir: Path, max_bytes: int = 512 * 1024 * 1024, ttl: float = 1800.0) -> None:
    if out_dir.is_symlink() or not out_dir.is_dir():
        raise RuntimeError("ComfyUI 输出目录异常")
    entries, now = [], time.time()
    for path in out_dir.iterdir():
        if not path.name.startswith("nexus_") or path.suffix not in {".png", ".mp4"} or path.is_symlink(): continue
        try:
            st = path.stat()
            if path.is_file(): entries.append((st.st_mtime, st.st_size, path))
        except OSError: continue
    total = sum(size for _, size, _ in entries)
    for mt, size, path in sorted(entries, key=lambda item: item[0]):
        if now - mt <= ttl and total <= max_bytes: continue
        try:
            path.unlink(); total -= size
        except OSError: continue
    if total > max_bytes: raise RuntimeError("ComfyUI 输出缓存超出安全上限，无法清理")


class _ComfyImageOutput:
    def __init__(self, image: Any, revised_prompt: str = ""):
        self.images, self.prompt = [image], revised_prompt or None


class _ComfyTerminationUnconfirmed(RuntimeError):
    """ComfyUI 推理或子进程终止尚未核实，禁止自动重复提交。"""


def _comfy_stop_unconfirmed(run_control: Any, proc: Any) -> _ComfyTerminationUnconfirmed:
    if run_control is not None:
        run_control.stop_unknown, run_control.unknown_proc = True, proc
    return _ComfyTerminationUnconfirmed("Remote image termination unconfirmed; do not resubmit.")


class _ComfyBridgePipe:
    def __init__(self, kind: str, base_url: str, proc: Any, weights: Dict[str, str], log_path: Path, out_dir: Optional[Path] = None, in_dir: Optional[Path] = None):
        self.kind, self.base_url, self.proc, self.weights, self.log_path, self.out_dir, self.in_dir = kind, base_url, proc, weights, log_path, out_dir, in_dir
        self.stop_unknown, self.client_id = False, f"nexus-{os.getpid()}"

    def _cancel_prompt(self, pid: str) -> bool:
        if self.proc.poll() is not None: return True
        try:
            _comfy_http_json(self.base_url, "/queue", {"delete": [pid]}, timeout=2.0)
            _comfy_http_json(self.base_url, "/interrupt", {"prompt_id": pid}, timeout=2.0)
            for _ in range(4):
                q = _comfy_http_json(self.base_url, "/queue", timeout=2.0)
                running, pending = q.get("queue_running"), q.get("queue_pending")
                if not isinstance(running, list) or not isinstance(pending, list): break
                items = running + pending
                if not all(isinstance(it, list) and len(it) > 1 for it in items): break
                if not any(str(it[1]) == pid for it in items): return True
                time.sleep(0.25)
        except Exception: pass
        return _stop_comfy_proc(self.proc)

    def _run_graph(self, graph: Dict[str, Any], timeout_s: float = 420.0, run_control: Any = None, expect_video: bool = False) -> Any:
        if self.proc.poll() is not None:
            raise RuntimeError(f"本地 ComfyUI 子进程已意外退出（code={self.proc.returncode}）")
        if self.out_dir is not None: _clean_comfy_outputs(self.out_dir)
        tag = "nexus_ming_" if self.kind == "comfy_ming_image" else ("nexus_flux3_" if self.kind == "comfy_flux3_klein" else f"nexus_{self.kind.replace('comfy_', '')[:12]}_")
        prefix = tag + _cf_secrets.token_hex(12)
        for node in graph.values():
            if node.get("class_type") in {"SaveImage", "SaveVideo"}:
                node["inputs"]["filename_prefix"] = prefix
        eff_timeout = max(timeout_s, 900.0) if expect_video else timeout_s
        deadline = min(time.monotonic() + eff_timeout, run_control.deadline) if run_control is not None else (time.monotonic() + eff_timeout)
        pid, submitted, terminal = "", False, False

        def check() -> None:
            if run_control is not None: run_control.check()
            if time.monotonic() >= deadline:
                raise RuntimeError(f"ComfyUI {'视频' if expect_video else '生图'}超时（>{int(eff_timeout)}s，prompt_id={pid or 'unknown'}）")

        def left(cap: float) -> float:
            check()
            return max(0.01, min(cap, deadline - time.monotonic()))

        try:
            # 先完成提交前最后一次取消/截止时间检查并计算合法超时，再标记已进入远端提交边界，
            # 防止尚未向 ComfyUI 发起 /prompt 时误触发停止共享无头引擎。
            submit_timeout = left(5.0)
            prompt_payload = {"prompt": graph, "client_id": self.client_id}
            submitted = True
            resp = _comfy_http_json(self.base_url, "/prompt", prompt_payload, timeout=submit_timeout)
            pid = str(resp.get("prompt_id") or "")
            if resp.get("node_errors"): raise RuntimeError(f"ComfyUI 节点参数校验失败：{json.dumps(resp['node_errors'], ensure_ascii=False)[:400]}")
            if not pid: raise RuntimeError("ComfyUI 未返回有效 prompt_id")
            want_ext = ".mp4" if expect_video else ".png"
            while True:
                check()
                if self.proc.poll() is not None: raise RuntimeError(f"ComfyUI 执行期间进程退出（code={self.proc.returncode}）")
                hist = _comfy_http_json(self.base_url, f"/history/{_cf_uparse.quote(pid)}", timeout=left(3.0))
                entry = hist.get(pid) if isinstance(hist, dict) else None
                if isinstance(entry, dict):
                    status = entry.get("status") or {}
                    if status.get("status_str") == "error":
                        terminal = True
                        raise RuntimeError(f"ComfyUI 执行失败：{json.dumps(status.get('messages') or status, ensure_ascii=False)[:400]}")
                    for node_out in (entry.get("outputs") or {}).values():
                        # ComfyUI @ 9e2af42e 的 SaveVideo 返回 ui.PreviewVideo，其 history 输出键仍为 "images"
                        imgs = node_out.get("images") if isinstance(node_out, dict) else None
                        if not imgs: continue
                        item = imgs[0]
                        name, sub = str(item.get("filename") or ""), str(item.get("subfolder") or "")
                        if not name.startswith(prefix + "_") or Path(name).name != name or not name.endswith(want_ext) or sub or item.get("type", "output") != "output":
                            raise RuntimeError("ComfyUI 返回的输出文件不属于本次任务")
                        terminal = True
                        qs = _cf_uparse.urlencode({"filename": name, "subfolder": "", "type": "output"})
                        if expect_video:
                            raw_vid = _comfy_http_bytes(self.base_url, f"/view?{qs}", timeout=left(30.0), max_bytes=128 * 1024 * 1024)
                            check()
                            return raw_vid
                        from PIL import Image
                        im = Image.open(io.BytesIO(_comfy_http_bytes(self.base_url, f"/view?{qs}", timeout=left(10.0))))
                        if im.width > 2048 or im.height > 2048: raise RuntimeError("ComfyUI 图像尺寸超出安全上限")
                        im.load(); check()
                        return im
                time.sleep(0.25)
        except Exception:
            if submitted and not terminal:
                stopped = self._cancel_prompt(pid) if pid else _stop_comfy_proc(self.proc)
                terminal = stopped
                if not stopped:
                    self.stop_unknown = True
                    raise _comfy_stop_unconfirmed(run_control, self.proc) from None
            raise
        finally:
            if pid and (terminal or self.proc.poll() is not None):
                if self.proc.poll() is None:
                    try: _comfy_http_json(self.base_url, "/history", {"delete": [pid]}, timeout=2.0)
                    except Exception: pass
                if self.out_dir is not None:
                    for pat in (prefix + "_*.png", prefix + "_*.mp4"):
                        for path in self.out_dir.glob(pat):
                            if not path.is_symlink() and path.is_file():
                                try: path.unlink()
                                except OSError: pass

    def __call__(
        self, prompt: str, width: int = 1024, height: int = 1024, num_inference_steps: Optional[int] = None,
        seed: Optional[int] = None, enhance_prompt: Optional[bool] = None, guidance_scale: Optional[float] = None,
        true_cfg_scale: Optional[float] = None, negative_prompt: Optional[str] = None, run_control: Any = None, **kwargs: Any,
    ) -> Any:
        eff_seed = int(seed) if seed is not None else _cf_rand.randint(1, 2147483647)
        eff_cfg = true_cfg_scale if true_cfg_scale is not None else guidance_scale
        if eff_cfg is None and callable(globals().get("_parse_default_guidance_scale")):
            eff_cfg = _parse_default_guidance_scale()
        neg = (negative_prompt or "").strip() if negative_prompt is not None else ""
        if self.kind in (globals().get("_COMFY_VIDEO_KINDS") or ()):
            def_vs = (globals().get("_COMFY_VIDEO_DEFAULT_STEPS") or {}).get(self.kind, 4)
            steps = max(1, int(num_inference_steps if num_inference_steps is not None else (DEFAULT_STEPS or def_vs)))
            v_frames, v_fps = int(kwargs.get("num_frames") or DEFAULT_FRAMES), float(kwargs.get("fps") or DEFAULT_FPS)
            in_fn, rm_fn = globals().get("_comfy_prepare_video_input"), globals().get("_comfy_cleanup_video_input")
            start_name, start_path = in_fn(getattr(self, "in_dir", None), kwargs.get("first_image"), kwargs.get("last_image"), self.kind) if callable(in_fn) else ("", None)
            try:
                graph = _build_comfy_video_graph(self.kind, int(width), int(height), v_frames, v_fps, steps, eff_seed, prompt, self.weights, cfg=eff_cfg, neg_prompt=neg, start_image_name=start_name)
                return _ComfyVideoOutput(self._run_graph(graph, timeout_s=900.0, run_control=run_control, expect_video=True), prompt)
            finally:
                if start_path is not None and callable(rm_fn): rm_fn(start_path)
        w, h = max(256, min(2048, (int(width) // 16) * 16)), max(256, min(2048, (int(height) // 16) * 16))
        def_steps = (globals().get("_COMFY_DEFAULT_STEPS") or {}).get(self.kind, 16 if self.kind == "comfy_flux3_klein" else 12)
        steps = max(1, int(num_inference_steps if num_inference_steps is not None else (DEFAULT_STEPS or def_steps)))
        if self.kind == "comfy_ming_image":
            graph = _build_comfy_ming_graph(w, h, steps, eff_seed, prompt, self.weights)
        elif self.kind == "comfy_flux3_klein":
            pup_fn = globals().get("_comfy_should_use_upsampler")
            want_pup = pup_fn(self.weights, enhance_prompt, "upsampler") if callable(pup_fn) else ((enhance_prompt is not False) and bool(self.weights.get("upsampler")))
            graph = _build_comfy_flux3_graph(w, h, steps, eff_seed, prompt, self.weights, use_upsampler=want_pup, cfg=eff_cfg, neg_prompt=neg)
        else:
            graph = _build_comfy_graph(self.kind, w, h, steps, eff_seed, prompt, self.weights, cfg=eff_cfg, neg_prompt=neg, enhance_prompt=enhance_prompt)
        return _ComfyImageOutput(self._run_graph(graph, run_control=run_control), prompt)


def _comfy_pipe_alive(pipe: Any) -> bool:
    if getattr(pipe, "stop_unknown", False): return False
    try: return pipe.proc.poll() is None
    except Exception: return False


def _stop_comfy_proc(expected: Any = None) -> bool:
    global _COMFY_PROC
    proc = expected if expected is not None else _COMFY_PROC
    if proc is None: return True
    if proc.poll() is None:
        try: proc.terminate(); proc.wait(timeout=8)
        except Exception:
            try: proc.kill(); proc.wait(timeout=5)
            except Exception: pass
    stopped = proc.poll() is not None
    if stopped and proc is _COMFY_PROC:
        _COMFY_PROC = None
        pid_file = globals().get("_COMFY_PID_FILE")
        if pid_file is not None:
            try:
                if not pid_file.is_symlink(): pid_file.unlink(missing_ok=True)
            except Exception: pass
            globals()["_COMFY_PID_FILE"] = None
    return stopped


def _load_comfy_image_pipeline(comfy_kind: str, model_dir: str, run_control: Any = None) -> Tuple[Any, str]:
    global _COMFY_PROC, _COMFY_PID_FILE, _BUILTIN_PE_ENABLED
    if run_control is not None: run_control.check()
    _assert_non_blackwell_nvfp4_blocked(L4_QUANT_TAG, MODEL_ID)
    comfy_dir = _locate_comfy_repo_dir()
    run_dir = Path((os.environ.get("NEXUS_RUN_DIR") or "/tmp").strip() or "/tmp")
    run_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    out_dir, tmp_dir, link_root, in_dir = run_dir / f"comfy_out_{SERVER_PORT}", run_dir / f"comfy_tmp_{SERVER_PORT}", run_dir / f"comfy_models_{SERVER_PORT}", run_dir / f"comfy_in_{SERVER_PORT}"
    for d in (out_dir, tmp_dir, link_root, in_dir):
        d.mkdir(mode=0o700, exist_ok=True)
        if d.is_symlink() or not d.is_dir() or (hasattr(os, "getuid") and (d.stat().st_uid != os.getuid() or d.stat().st_mode & 0o022)):
            raise RuntimeError("ComfyUI 私有输出/输入/临时/模型链接目录权限异常")
    _clean_comfy_outputs(out_dir)
    if callable(globals().get("_clean_comfy_inputs")): globals()["_clean_comfy_inputs"](in_dir)
    mapped_dir = _prepare_comfy_model_links(model_dir, link_root)
    if callable(globals().get("_prepare_comfy_video_checkpoint_links")):
        _prepare_comfy_video_checkpoint_links(model_dir, mapped_dir)
    if comfy_kind in (globals().get("_COMFY_VIDEO_KINDS") or ()):
        weights = _resolve_comfy_video_weights(comfy_kind, str(mapped_dir))
    else:
        weights = _resolve_comfy_weights(comfy_kind, str(mapped_dir))
    if _COMFY_PROC is not None and not _stop_comfy_proc():
        raise _comfy_stop_unconfirmed(run_control, _COMFY_PROC)
    inner_port = _pick_comfy_loopback_port(SERVER_PORT)
    yaml_path = run_dir / f"comfy_paths_{SERVER_PORT}.yaml"
    yaml_path.write_text(
        f"nexus_mm:\n    base_path: {json.dumps(str(mapped_dir.resolve()), ensure_ascii=False)}\n"
        "    checkpoints: checkpoints\n    diffusion_models: diffusion_models\n    text_encoders: text_encoders\n    vae: vae\n    loras: loras\n",
        encoding="utf-8",
    )
    log_path = run_dir / f"nexus_comfy_{SERVER_PORT}.log"
    cmd, launch_flags = _build_comfy_launch_args(comfy_kind, MODEL_ID, comfy_dir, inner_port, yaml_path, out_dir, tmp_dir, in_dir=in_dir)
    print(f"[星穹多模态] 正在拉起本地无头 ComfyUI 引擎（kind={comfy_kind}，内环端口={inner_port}，加速={json.dumps(launch_flags, ensure_ascii=False)}）...", flush=True)
    popen_kw: Dict[str, Any] = {"cwd": str(comfy_dir), "stderr": _cf_subp.STDOUT}
    if os.name == "posix" and sys.platform.startswith("linux"):
        popen_kw["preexec_fn"] = _comfy_pdeathsig_preexec
    with open(log_path, "ab") as log_fh:
        proc = _cf_subp.Popen(cmd, stdout=log_fh, **popen_kw)
    _COMFY_PROC = proc
    pid_path = run_dir / f"nexus_comfy_{SERVER_PORT}.pid"
    _write_comfy_pid_file(pid_path, proc.pid)
    _COMFY_PID_FILE = pid_path
    _cf_atexit.register(_stop_comfy_proc)
    base_url = f"http://127.0.0.1:{inner_port}"
    deadline = min(time.monotonic() + 180.0, run_control.deadline) if run_control is not None else (time.monotonic() + 180.0)
    while time.monotonic() < deadline:
        if run_control is not None:
            try: run_control.check()
            except Exception:
                if not _stop_comfy_proc(proc): raise _comfy_stop_unconfirmed(run_control, proc) from None
                raise
        if proc.poll() is not None:
            tail = log_path.read_text(encoding="utf-8", errors="replace")[-1200:] if log_path.is_file() else ""
            raise RuntimeError(f"ComfyUI 启动失败（exit={proc.returncode}）：{tail}")
        try:
            _comfy_http_json(base_url, "/system_stats", timeout=3.0)
            _BUILTIN_PE_ENABLED = _comfy_should_use_upsampler(weights, None, "upsampler") if comfy_kind == "comfy_flux3_klein" else (_comfy_should_use_upsampler(weights, None, "lora") if comfy_kind == "comfy_ideogram_46" else False)
            _L4_RUNTIME_FLAGS.clear()
            _L4_RUNTIME_FLAGS.update(launch_flags)
            print(f"[星穹多模态] 无头 ComfyUI 引擎就绪（{base_url}，upsampler={_BUILTIN_PE_ENABLED}）", flush=True)
            return _ComfyBridgePipe(comfy_kind, base_url, proc, weights, log_path, out_dir, in_dir), comfy_kind
        except Exception: time.sleep(1.0)
    if not _stop_comfy_proc(proc): raise _comfy_stop_unconfirmed(run_control, proc)
    raise RuntimeError("等待无头 ComfyUI 引擎就绪超时")
