# 星穹算力台二代：无头 ComfyUI 本地桥接引擎（专供 Comfy-Org/Ming-Image 与 black-forest-labs/flux-3-image-klein-comfy 单文件 INT8-ConvRot + W4A8 路线）
import atexit as _cf_atexit, ctypes as _cf_ctypes, random as _cf_rand, signal as _cf_sig, socket as _cf_sock, subprocess as _cf_subp, sys as _cf_sys
import urllib.error as _cf_uerr, urllib.parse as _cf_uparse, urllib.request as _cf_ureq
import secrets as _cf_secrets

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
        try:
            _CF_PRCTL(1, int(_cf_sig.SIGTERM), 0, 0, 0)
        except Exception:
            pass


def _write_comfy_pid_file(pid_path: Path, pid: int) -> None:
    try:
        if pid_path.is_symlink():
            pid_path.unlink()
        fd = os.open(str(pid_path), os.O_WRONLY | os.O_CREAT | os.O_TRUNC | getattr(os, "O_NOFOLLOW", 0), 0o600)
        with os.fdopen(fd, "w", encoding="ascii") as fh:
            fh.write(f"{int(pid)}\n")
    except Exception:
        pass
_COMFY_FLUX3_PUP_SYS = (
    "You are a visual prompt upsampler for FLUX 3 Image Klein. Expand the user's request into one vivid, "
    "concrete scene caption describing subjects, composition, typography, materials, lighting, palette, and camera framing. "
    "Preserve quoted text verbatim. Return only the expanded caption without preamble."
)


def _detect_comfy_image_kind(pipe_kind: str, model_id: str) -> str:
    h = (pipe_kind or "").strip().lower()
    low = (model_id or "").strip().lower()
    if h in {"comfy_ming_image", "ming_image"} or "comfy-org/ming-image" in low:
        return "comfy_ming_image"
    if h == "comfy_flux3_klein" or "flux-3-image-klein-comfy" in low:
        return "comfy_flux3_klein"
    return ""


def _pick_comfy_loopback_port(base_port: int) -> int:
    for cand in [base_port + 100, base_port + 101, base_port + 102, 0]:
        if cand > 65000:
            cand = 0
        with _cf_sock.socket(_cf_sock.AF_INET, _cf_sock.SOCK_STREAM) as s:
            try:
                s.bind(("127.0.0.1", cand))
                return int(s.getsockname()[1])
            except OSError:
                continue
    raise RuntimeError("无法为本地 ComfyUI 引擎分配回环端口")


def _locate_comfy_repo_dir() -> Path:
    cands = []
    env_dir = (os.environ.get("NEXUS_COMFYUI_DIR") or "").strip()
    if env_dir:
        configured = Path(env_dir)
        if configured.is_symlink() or not configured.is_dir() or not (configured / "main.py").is_file():
            raise RuntimeError("固定修订版 ComfyUI 目录不可用，拒绝回退到其他版本")
        return configured
    cands.extend([
        Path("/opt/nexus-repos/ComfyUI"),
        Path.home() / ".local/opt/nexus-repos/ComfyUI",
        Path(os.environ.get("NEXUS_RUN_DIR") or "/tmp") / "repos/ComfyUI",
    ])
    for d in cands:
        if d.is_dir() and (d / "main.py").is_file():
            return d
    raise RuntimeError("未找到 ComfyUI 源码目录（缺少 main.py），请检查阶段 A.6 安装日志")


def _find_subdir_weight(model_dir: str, subdir: str, preferred_tokens: Tuple[str, ...], required: bool = True) -> str:
    base = Path(model_dir) / subdir
    files = sorted(p.relative_to(base).as_posix() for p in base.rglob("*.safetensors") if p.is_file()) if base.is_dir() else []
    for tok in preferred_tokens:
        for fn in files:
            if tok.lower() in fn.lower():
                return fn
    if required:
        raise RuntimeError(f"模型目录 {subdir}/ 未找到匹配权重：{', '.join(preferred_tokens)}")
    return ""


def _comfy_http_json(base_url: str, path: str, payload: Optional[Dict[str, Any]] = None, timeout: float = 30.0) -> Any:
    url = f"{base_url}{path}"
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Content-Type": "application/json"} if data is not None else {}
    req = _cf_ureq.Request(url, data=data, headers=headers, method="POST" if data is not None else "GET")
    with _cf_ureq.urlopen(req, timeout=timeout) as resp:
        raw = resp.read(4 * 1024 * 1024 + 1)
        if len(raw) > 4 * 1024 * 1024:
            raise RuntimeError("ComfyUI JSON 响应超过 4 MiB")
        return json.loads(raw.decode("utf-8", "replace")) if raw else {}


def _comfy_http_bytes(base_url: str, path: str, timeout: float = 30.0) -> bytes:
    with _cf_ureq.urlopen(f"{base_url}{path}", timeout=timeout) as resp:
        raw = resp.read(32 * 1024 * 1024 + 1)
        if len(raw) > 32 * 1024 * 1024:
            raise RuntimeError("ComfyUI 单张图片响应超过 32 MiB")
        return raw


def _clean_comfy_outputs(out_dir: Path, max_bytes: int = 256 * 1024 * 1024, ttl: float = 1800.0) -> None:
    # 仅处理本桥接器平铺生成的 PNG；不跟随链接，不触碰用户文件。
    if out_dir.is_symlink() or not out_dir.is_dir():
        raise RuntimeError("ComfyUI 输出目录异常")
    entries = []
    now = time.time()
    for path in out_dir.iterdir():
        if not path.name.startswith(("nexus_ming_", "nexus_flux3_")) or path.suffix != ".png" or path.is_symlink():
            continue
        try:
            st = path.stat()
            if path.is_file():
                entries.append((st.st_mtime, st.st_size, path))
        except OSError:
            continue
    total = sum(size for _, size, _ in entries)
    for mt, size, path in sorted(entries, key=lambda item: item[0]):
        if now - mt <= ttl and total <= max_bytes:
            continue
        try:
            path.unlink()
            total -= size
        except OSError:
            continue
    if total > max_bytes:
        raise RuntimeError("ComfyUI 输出缓存超出安全上限，无法清理")


def _build_comfy_ming_graph(w: int, h: int, steps: int, seed: int, prompt: str, weights: Dict[str, str]) -> Dict[str, Any]:
    return {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}},
        "2": {"class_type": "ModelSamplingFlux", "inputs": {"model": ["1", 0], "max_shift": 1.15, "base_shift": 0.5, "width": w, "height": h}},
        "3": {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "qwen_image", "device": "default"}},
        "4": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}},
        "5": {"class_type": "BasicGuider", "inputs": {"model": ["2", 0], "conditioning": ["4", 0]}},
        "6": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}},
        "7": {"class_type": "BasicScheduler", "inputs": {"model": ["2", 0], "scheduler": "simple", "steps": steps, "denoise": 1.0}},
        "8": {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}},
        "9": {"class_type": "EmptyLatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}},
        "10": {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["5", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["9", 0]}},
        "11": {"class_type": "VAELoader", "inputs": {"vae_name": weights["vae"]}},
        "12": {"class_type": "VAEDecode", "inputs": {"samples": ["10", 0], "vae": ["11", 0]}},
        "13": {"class_type": "SaveImage", "inputs": {"images": ["12", 0], "filename_prefix": "nexus_ming"}},
    }


def _build_comfy_flux3_graph(
    w: int, h: int, steps: int, seed: int, prompt: str, weights: Dict[str, str], use_upsampler: bool = True
) -> Dict[str, Any]:
    graph: Dict[str, Any] = {
        "1": {"class_type": "UNETLoader", "inputs": {"unet_name": weights["unet"], "weight_dtype": "default"}},
        "3": {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["clip"], "type": "flux3", "device": "default"}},
        "4": {"class_type": "CLIPTextEncode", "inputs": {"clip": ["3", 0], "text": prompt}},
        "5": {"class_type": "BasicGuider", "inputs": {"model": ["1", 0], "conditioning": ["4", 0]}},
        "6": {"class_type": "KSamplerSelect", "inputs": {"sampler_name": "euler"}},
        "7": {"class_type": "Flux2Scheduler", "inputs": {"steps": steps, "width": w, "height": h}},
        "8": {"class_type": "RandomNoise", "inputs": {"noise_seed": seed}},
        "9": {"class_type": "EmptyFlux2LatentImage", "inputs": {"width": w, "height": h, "batch_size": 1}},
        "10": {"class_type": "SamplerCustomAdvanced", "inputs": {"noise": ["8", 0], "guider": ["5", 0], "sampler": ["6", 0], "sigmas": ["7", 0], "latent_image": ["9", 0]}},
        "11": {"class_type": "VAELoader", "inputs": {"vae_name": weights["vae"]}},
        "12": {"class_type": "VAEDecode", "inputs": {"samples": ["10", 0], "vae": ["11", 0]}},
        "13": {"class_type": "SaveImage", "inputs": {"images": ["12", 0], "filename_prefix": "nexus_flux3"}},
    }
    if use_upsampler and weights.get("upsampler"):
        graph["20"] = {"class_type": "CLIPLoader", "inputs": {"clip_name": weights["upsampler"], "type": "stable_diffusion", "device": "default"}}
        graph["21"] = {
            "class_type": "TextGenerateV2",
            "inputs": {
                "clip": ["20", 0],
                "prompt": prompt,
                "max_length": 512,
                "sampling_mode": "on",
                "temperature": 0.7,
                "top_k": 64,
                "top_p": 0.95,
                "min_p": 0.05,
                "repetition_penalty": 1.05,
                "presence_penalty": 0.0,
                "seed": seed,
                "thinking": False,
                "use_default_template": True,
                "mtp": "auto",
                "system_prompt": _COMFY_FLUX3_PUP_SYS,
            },
        }
        graph["4"]["inputs"]["text"] = ["21", 0]
    return graph


class _ComfyImageOutput:
    def __init__(self, image: Any, revised_prompt: str = ""):
        self.images = [image]
        self.prompt = revised_prompt or None


class _ComfyTerminationUnconfirmed(RuntimeError):
    """Comfy work or process termination is not verified; do not resubmit."""


def _comfy_stop_unconfirmed(run_control: Any, proc: Any) -> _ComfyTerminationUnconfirmed:
    if run_control is not None:
        run_control.stop_unknown = True
        run_control.unknown_proc = proc
    return _ComfyTerminationUnconfirmed("Remote image termination unconfirmed; do not resubmit.")


class _ComfyBridgePipe:
    def __init__(self, kind: str, base_url: str, proc: Any, weights: Dict[str, str], log_path: Path, out_dir: Optional[Path] = None):
        self.kind = kind
        self.base_url = base_url
        self.proc = proc
        self.weights = weights
        self.log_path = log_path
        self.out_dir = out_dir
        self.stop_unknown = False
        self.client_id = f"nexus-{os.getpid()}"

    def _cancel_prompt(self, pid: str) -> bool:
        # 私有子进程：仅删除/中断本次 prompt；无法确认时销毁并等待该子进程。
        if self.proc.poll() is not None:
            return True
        try:
            _comfy_http_json(self.base_url, "/queue", {"delete": [pid]}, timeout=2.0)
            _comfy_http_json(self.base_url, "/interrupt", {"prompt_id": pid}, timeout=2.0)
            for _ in range(4):
                queue = _comfy_http_json(self.base_url, "/queue", timeout=2.0)
                running, pending = queue.get("queue_running"), queue.get("queue_pending")
                if not isinstance(running, list) or not isinstance(pending, list):
                    break
                items = running + pending
                if not all(isinstance(item, list) and len(item) > 1 for item in items):
                    break
                if not any(str(item[1]) == pid for item in items):
                    return True
                time.sleep(0.25)
        except Exception:
            pass
        return _stop_comfy_proc(self.proc)

    def _run_graph(self, graph: Dict[str, Any], timeout_s: float = 420.0, run_control: Any = None) -> Any:
        from PIL import Image
        if self.proc.poll() is not None:
            raise RuntimeError(f"本地 ComfyUI 子进程已意外退出（code={self.proc.returncode}）")
        if self.out_dir is not None:
            _clean_comfy_outputs(self.out_dir)
        prefix = ("nexus_ming_" if self.kind == "comfy_ming_image" else "nexus_flux3_") + _cf_secrets.token_hex(12)
        for node in graph.values():
            if node.get("class_type") == "SaveImage":
                node["inputs"]["filename_prefix"] = prefix
        deadline = time.monotonic() + timeout_s
        if run_control is not None:
            deadline = min(deadline, run_control.deadline)
        pid = ""
        submitted = False
        terminal = False
        def check():
            if run_control is not None:
                run_control.check()
            if time.monotonic() >= deadline:
                raise RuntimeError(f"ComfyUI 生图超时（>{int(timeout_s)}s，prompt_id={pid or 'unknown'}）")
        def left(cap):
            check()
            return max(0.01, min(cap, deadline - time.monotonic()))
        try:
            submit_timeout = left(5.0)
            submitted = True
            resp = _comfy_http_json(self.base_url, "/prompt", {"prompt": graph, "client_id": self.client_id}, timeout=submit_timeout)
            pid = str(resp.get("prompt_id") or "")
            if resp.get("node_errors"):
                raise RuntimeError(f"ComfyUI 节点参数校验失败：{json.dumps(resp['node_errors'], ensure_ascii=False)[:400]}")
            if not pid:
                raise RuntimeError("ComfyUI 未返回有效 prompt_id")
            while True:
                check()
                if self.proc.poll() is not None:
                    raise RuntimeError(f"ComfyUI 执行期间进程退出（code={self.proc.returncode}）")
                hist = _comfy_http_json(self.base_url, f"/history/{_cf_uparse.quote(pid)}", timeout=left(3.0))
                entry = hist.get(pid) if isinstance(hist, dict) else None
                if isinstance(entry, dict):
                    status = entry.get("status") or {}
                    if status.get("status_str") == "error":
                        terminal = True
                        raise RuntimeError(f"ComfyUI 执行失败：{json.dumps(status.get('messages') or status, ensure_ascii=False)[:400]}")
                    outputs = entry.get("outputs") or {}
                    for node_out in outputs.values():
                        imgs = node_out.get("images") if isinstance(node_out, dict) else None
                        if not imgs:
                            continue
                        item = imgs[0]
                        name = str(item.get("filename") or "")
                        subfolder = str(item.get("subfolder") or "")
                        if not name.startswith(prefix + "_") or Path(name).name != name or not name.endswith(".png") or subfolder or item.get("type", "output") != "output":
                            raise RuntimeError("ComfyUI 返回的输出文件不属于本次任务")
                        terminal = True
                        qs = _cf_uparse.urlencode({"filename": name, "subfolder": "", "type": "output"})
                        raw_png = _comfy_http_bytes(self.base_url, f"/view?{qs}", timeout=left(10.0))
                        im = Image.open(io.BytesIO(raw_png))
                        if im.width > 2048 or im.height > 2048:
                            raise RuntimeError("ComfyUI 图像尺寸超出安全上限")
                        im.load()
                        check()
                        return im
                time.sleep(0.25)
        except Exception:
            # 超时、断线或提交回执丢失都可能仍在运行，不能自动重投图。
            if submitted and not terminal:
                stopped = self._cancel_prompt(pid) if pid else _stop_comfy_proc(self.proc)
                terminal = stopped
                if not stopped:
                    self.stop_unknown = True
                    raise _comfy_stop_unconfirmed(run_control, self.proc) from None
            raise
        finally:
            # 终态或已确认停止后清理本任务输出及历史，不保留用户图片副本。
            if pid and (terminal or self.proc.poll() is not None):
                if self.proc.poll() is None:
                    try:
                        _comfy_http_json(self.base_url, "/history", {"delete": [pid]}, timeout=2.0)
                    except Exception:
                        pass
                if self.out_dir is not None:
                    for path in self.out_dir.glob(prefix + "_*.png"):
                        if not path.is_symlink() and path.is_file():
                            try:
                                path.unlink()
                            except OSError:
                                pass

    def __call__(self, prompt: str, width: int = 1024, height: int = 1024, num_inference_steps: Optional[int] = None,
                 seed: Optional[int] = None, enhance_prompt: Optional[bool] = None, run_control: Any = None, **kwargs: Any) -> _ComfyImageOutput:
        w = max(256, min(2048, (int(width) // 16) * 16))
        h = max(256, min(2048, (int(height) // 16) * 16))
        default_steps = 12 if self.kind == "comfy_ming_image" else 16
        steps = max(1, int(num_inference_steps if num_inference_steps is not None else (DEFAULT_STEPS or default_steps)))
        eff_seed = int(seed) if seed is not None else _cf_rand.randint(1, 2147483647)
        if self.kind == "comfy_ming_image":
            img = self._run_graph(_build_comfy_ming_graph(w, h, steps, eff_seed, prompt, self.weights), run_control=run_control)
            return _ComfyImageOutput(img, prompt)
        disable_pe = (os.environ.get("NEXUS_MM_DISABLE_BUILTIN_PE") or "").strip().lower() in {"1", "true", "yes"}
        want_pup = (enhance_prompt is not False) and (not disable_pe) and bool(self.weights.get("upsampler"))
        # 不对未知执行错误或超时进行第二次提交；调用方可显式关闭扩写并重试。
        img = self._run_graph(_build_comfy_flux3_graph(w, h, steps, eff_seed, prompt, self.weights, use_upsampler=want_pup), run_control=run_control)
        return _ComfyImageOutput(img, prompt)


def _comfy_pipe_alive(pipe: Any) -> bool:
    if getattr(pipe, "stop_unknown", False):
        return False
    try:
        return pipe.proc.poll() is None
    except Exception:
        return False


def _stop_comfy_proc(expected: Any = None) -> bool:
    global _COMFY_PROC
    proc = expected if expected is not None else _COMFY_PROC
    if proc is None:
        return True
    if proc.poll() is None:
        try:
            proc.terminate()
            proc.wait(timeout=8)
        except Exception:
            try:
                proc.kill()
                proc.wait(timeout=5)
            except Exception:
                pass
    stopped = proc.poll() is not None
    if stopped and proc is _COMFY_PROC:
        _COMFY_PROC = None
        pid_file = globals().get("_COMFY_PID_FILE")
        if pid_file is not None:
            try:
                if not pid_file.is_symlink():
                    pid_file.unlink(missing_ok=True)
            except Exception:
                pass
            globals()["_COMFY_PID_FILE"] = None
    return stopped


def _load_comfy_image_pipeline(comfy_kind: str, model_dir: str, run_control: Any = None) -> Tuple[Any, str]:
    global _COMFY_PROC, _COMFY_PID_FILE, _BUILTIN_PE_ENABLED
    if run_control is not None:
        run_control.check()
    _assert_non_blackwell_nvfp4_blocked(L4_QUANT_TAG, MODEL_ID)
    comfy_dir = _locate_comfy_repo_dir()
    if comfy_kind == "comfy_ming_image":
        weights = {
            "unet": _find_subdir_weight(model_dir, "diffusion_models", ("ming_image_0.2_design_int8_convrot", "0.2_design")),
            "clip": _find_subdir_weight(model_dir, "text_encoders", ("ming_image_0.2_ling_mini_2.0_w4a8", "w4a8", "ling_mini")),
            "vae": _find_subdir_weight(model_dir, "vae", ("ming_image_vae_bf16", "vae")),
        }
    else:
        weights = {
            "unet": _find_subdir_weight(model_dir, "diffusion_models", ("flux3-image-klein-int8-convrot", "int8-convrot")),
            "clip": _find_subdir_weight(model_dir, "text_encoders", ("qwen3vl_4b_int8_convrot", "qwen3vl")),
            "vae": _find_subdir_weight(model_dir, "vae", ("flux2-vae", "vae")),
        }
        weights["upsampler"] = _find_subdir_weight(model_dir, "text_encoders", ("prompt_upsampler_w4a8", "upsampler"), required=False)
    run_dir = Path((os.environ.get("NEXUS_RUN_DIR") or "/tmp").strip() or "/tmp")
    run_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    out_dir = run_dir / f"comfy_out_{SERVER_PORT}"
    tmp_dir = run_dir / f"comfy_tmp_{SERVER_PORT}"
    for d in (out_dir, tmp_dir):
        d.mkdir(mode=0o700, exist_ok=True)
        if d.is_symlink() or not d.is_dir() or (hasattr(os, "getuid") and (d.stat().st_uid != os.getuid() or d.stat().st_mode & 0o022)):
            raise RuntimeError("ComfyUI 私有输出/临时目录权限异常")
    _clean_comfy_outputs(out_dir)
    if _COMFY_PROC is not None and not _stop_comfy_proc():
        raise _comfy_stop_unconfirmed(run_control, _COMFY_PROC)
    inner_port = _pick_comfy_loopback_port(SERVER_PORT)
    yaml_path = run_dir / f"comfy_paths_{SERVER_PORT}.yaml"
    yaml_text = (
        "nexus_mm:\n"
        f"    base_path: {json.dumps(str(Path(model_dir).resolve()), ensure_ascii=False)}\n"
        "    diffusion_models: diffusion_models\n"
        "    text_encoders: text_encoders\n"
        "    vae: vae\n"
    )
    yaml_path.write_text(yaml_text, encoding="utf-8")
    log_path = run_dir / f"nexus_comfy_{SERVER_PORT}.log"
    cmd = [
        sys.executable, str(comfy_dir / "main.py"),
        "--listen", "127.0.0.1", "--port", str(inner_port),
        "--disable-auto-launch", "--disable-metadata",
        "--extra-model-paths-config", str(yaml_path),
        "--output-directory", str(out_dir),
        "--temp-directory", str(tmp_dir),
    ]
    if L4_FAST_FP8_MATMUL in {"on", "1", "true", "auto"}:
        cmd.extend(["--fast", "fp8_matrix_mult"])
    print(f"[星穹多模态] 正在拉起本地无头 ComfyUI 引擎（kind={comfy_kind}，内环端口={inner_port}，权重={weights}）...", flush=True)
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
    deadline = time.monotonic() + 180.0
    if run_control is not None:
        deadline = min(deadline, run_control.deadline)
    while time.monotonic() < deadline:
        if run_control is not None:
            try:
                run_control.check()
            except Exception:
                if not _stop_comfy_proc(proc):
                    raise _comfy_stop_unconfirmed(run_control, proc) from None
                raise
        if proc.poll() is not None:
            tail = log_path.read_text(encoding="utf-8", errors="replace")[-1200:] if log_path.is_file() else ""
            raise RuntimeError(f"ComfyUI 启动失败（exit={proc.returncode}）：{tail}")
        try:
            _comfy_http_json(base_url, "/system_stats", timeout=3.0)
            disable_pe = (os.environ.get("NEXUS_MM_DISABLE_BUILTIN_PE") or "").strip().lower() in {"1", "true", "yes"}
            _BUILTIN_PE_ENABLED = bool(weights.get("upsampler")) and not disable_pe if comfy_kind == "comfy_flux3_klein" else False
            print(f"[星穹多模态] 无头 ComfyUI 引擎就绪（{base_url}，upsampler={_BUILTIN_PE_ENABLED}）", flush=True)
            return _ComfyBridgePipe(comfy_kind, base_url, proc, weights, log_path, out_dir), comfy_kind
        except Exception:
            time.sleep(1.0)
    if not _stop_comfy_proc(proc):
        raise _comfy_stop_unconfirmed(run_control, proc)
    raise RuntimeError("等待无头 ComfyUI 引擎就绪超时")
