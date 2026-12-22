# 星穹算力台二代：无头 ComfyUI 本地桥接引擎（专供 Comfy-Org/Ming-Image 与 black-forest-labs/flux-3-image-klein-comfy 单文件 INT8-ConvRot + W4A8 路线）
import atexit as _cf_atexit, random as _cf_rand, socket as _cf_sock, subprocess as _cf_subp
import urllib.error as _cf_uerr, urllib.parse as _cf_uparse, urllib.request as _cf_ureq

_COMFY_PROC = None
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
        cands.append(Path(env_dir))
    cands.extend([
        Path("/opt/nexus-repos/ComfyUI"),
        Path.home() / ".local/opt/nexus-repos/ComfyUI",
        Path(os.environ.get("NEXUS_RUN_DIR") or "/tmp") / "repos/ComfyUI",
    ])
    for d in cands:
        if d.is_dir() and (d / "main.py").is_file():
            return d
    raise RuntimeError("未找到 ComfyUI 源码目录（缺少 main.py），请检查阶段 A.6 安装日志")


def _find_subdir_weight(model_dir: str, subdir: str, preferred_tokens: Tuple[str, ...]) -> str:
    base = Path(model_dir) / subdir
    if not base.is_dir():
        raise RuntimeError(f"模型目录缺少 {subdir}/ 子目录：{model_dir}")
    files = sorted(p.relative_to(base).as_posix() for p in base.rglob("*.safetensors") if p.is_file())
    if not files:
        raise RuntimeError(f"模型目录 {subdir}/ 下未找到任何 .safetensors 权重文件")
    for tok in preferred_tokens:
        for fn in files:
            if tok.lower() in fn.lower():
                return fn
    return files[0]


def _comfy_http_json(base_url: str, path: str, payload: Optional[Dict[str, Any]] = None, timeout: float = 30.0) -> Any:
    url = f"{base_url}{path}"
    data = json.dumps(payload).encode("utf-8") if payload is not None else None
    headers = {"Content-Type": "application/json"} if data is not None else {}
    req = _cf_ureq.Request(url, data=data, headers=headers, method="POST" if data is not None else "GET")
    with _cf_ureq.urlopen(req, timeout=timeout) as resp:
        return json.loads(resp.read().decode("utf-8", "replace"))


def _comfy_http_bytes(base_url: str, path: str, timeout: float = 30.0) -> bytes:
    with _cf_ureq.urlopen(f"{base_url}{path}", timeout=timeout) as resp:
        return resp.read()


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


class _ComfyBridgePipe:
    def __init__(self, kind: str, base_url: str, proc: Any, weights: Dict[str, str], log_path: Path):
        self.kind = kind
        self.base_url = base_url
        self.proc = proc
        self.weights = weights
        self.log_path = log_path
        self.client_id = f"nexus-{os.getpid()}"

    def _run_graph(self, graph: Dict[str, Any], timeout_s: float = 420.0) -> Any:
        from PIL import Image
        if self.proc.poll() is not None:
            raise RuntimeError(f"本地 ComfyUI 子进程已意外退出（code={self.proc.returncode}）")
        resp = _comfy_http_json(self.base_url, "/prompt", {"prompt": graph, "client_id": self.client_id}, timeout=30.0)
        if resp.get("node_errors"):
            raise RuntimeError(f"ComfyUI 节点参数校验失败：{json.dumps(resp['node_errors'], ensure_ascii=False)[:400]}")
        pid = str(resp.get("prompt_id") or "")
        if not pid:
            raise RuntimeError(f"ComfyUI 未返回有效 prompt_id：{resp}")
        deadline = time.monotonic() + timeout_s
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError(f"ComfyUI 执行期间进程退出（code={self.proc.returncode}）")
            hist = _comfy_http_json(self.base_url, f"/history/{_cf_uparse.quote(pid)}", timeout=20.0)
            entry = hist.get(pid) if isinstance(hist, dict) else None
            if isinstance(entry, dict):
                status = entry.get("status") or {}
                if status.get("status_str") == "error":
                    raise RuntimeError(f"ComfyUI 执行失败：{json.dumps(status.get('messages') or status, ensure_ascii=False)[:400]}")
                outputs = entry.get("outputs") or {}
                for node_out in outputs.values():
                    imgs = node_out.get("images") if isinstance(node_out, dict) else None
                    if imgs:
                        item = imgs[0]
                        qs = _cf_uparse.urlencode({
                            "filename": item["filename"],
                            "subfolder": item.get("subfolder") or "",
                            "type": item.get("type") or "output",
                        })
                        raw_png = _comfy_http_bytes(self.base_url, f"/view?{qs}", timeout=60.0)
                        im = Image.open(io.BytesIO(raw_png))
                        im.load()
                        return im
            time.sleep(0.5)
        raise RuntimeError(f"ComfyUI 生图超时（>{int(timeout_s)}s，prompt_id={pid}）")

    def __call__(self, prompt: str, width: int = 1024, height: int = 1024, num_inference_steps: Optional[int] = None,
                 seed: Optional[int] = None, enhance_prompt: Optional[bool] = None, **kwargs: Any) -> _ComfyImageOutput:
        w = max(256, min(2048, (int(width) // 16) * 16))
        h = max(256, min(2048, (int(height) // 16) * 16))
        default_steps = 12 if self.kind == "comfy_ming_image" else 16
        steps = max(1, int(num_inference_steps if num_inference_steps is not None else (DEFAULT_STEPS or default_steps)))
        eff_seed = int(seed) if seed is not None else _cf_rand.randint(1, 2147483647)
        if self.kind == "comfy_ming_image":
            img = self._run_graph(_build_comfy_ming_graph(w, h, steps, eff_seed, prompt, self.weights))
            return _ComfyImageOutput(img, prompt)
        disable_pe = (os.environ.get("NEXUS_MM_DISABLE_BUILTIN_PE") or "").strip().lower() in {"1", "true", "yes"}
        want_pup = (enhance_prompt is not False) and (not disable_pe) and bool(self.weights.get("upsampler"))
        if want_pup:
            try:
                img = self._run_graph(_build_comfy_flux3_graph(w, h, steps, eff_seed, prompt, self.weights, use_upsampler=True))
                return _ComfyImageOutput(img, prompt)
            except Exception as pup_exc:
                print(f"[星穹多模态] 警告：FLUX 3 W4A8 扩写节点执行异常，回退直连提示词重试：{type(pup_exc).__name__}: {str(pup_exc)[:240]}", flush=True)
        img = self._run_graph(_build_comfy_flux3_graph(w, h, steps, eff_seed, prompt, self.weights, use_upsampler=False))
        return _ComfyImageOutput(img, prompt)


def _stop_comfy_proc() -> None:
    global _COMFY_PROC
    proc = _COMFY_PROC
    _COMFY_PROC = None
    if proc is not None and proc.poll() is None:
        try:
            proc.terminate()
            proc.wait(timeout=8)
        except Exception:
            try:
                proc.kill()
            except Exception:
                pass


def _load_comfy_image_pipeline(comfy_kind: str, model_dir: str) -> Tuple[Any, str]:
    global _COMFY_PROC, _BUILTIN_PE_ENABLED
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
        try:
            weights["upsampler"] = _find_subdir_weight(model_dir, "text_encoders", ("prompt_upsampler_w4a8", "upsampler"))
        except Exception:
            weights["upsampler"] = ""
    run_dir = Path((os.environ.get("NEXUS_RUN_DIR") or "/tmp").strip() or "/tmp")
    run_dir.mkdir(mode=0o700, parents=True, exist_ok=True)
    out_dir = run_dir / f"comfy_out_{SERVER_PORT}"
    tmp_dir = run_dir / f"comfy_tmp_{SERVER_PORT}"
    for d in (out_dir, tmp_dir):
        d.mkdir(mode=0o700, exist_ok=True)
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
    log_fh = open(log_path, "ab")
    proc = _cf_subp.Popen(cmd, cwd=str(comfy_dir), stdout=log_fh, stderr=_cf_subp.STDOUT)
    _COMFY_PROC = proc
    _cf_atexit.register(_stop_comfy_proc)
    base_url = f"http://127.0.0.1:{inner_port}"
    deadline = time.monotonic() + 180.0
    while time.monotonic() < deadline:
        if proc.poll() is not None:
            tail = log_path.read_text(encoding="utf-8", errors="replace")[-1200:] if log_path.is_file() else ""
            raise RuntimeError(f"ComfyUI 启动失败（exit={proc.returncode}）：{tail}")
        try:
            _comfy_http_json(base_url, "/system_stats", timeout=3.0)
            _BUILTIN_PE_ENABLED = bool(weights.get("upsampler")) if comfy_kind == "comfy_flux3_klein" else False
            print(f"[星穹多模态] 无头 ComfyUI 引擎就绪（{base_url}，upsampler={_BUILTIN_PE_ENABLED}）", flush=True)
            return _ComfyBridgePipe(comfy_kind, base_url, proc, weights, log_path), comfy_kind
        except Exception:
            time.sleep(1.0)
    _stop_comfy_proc()
    raise RuntimeError("等待无头 ComfyUI 引擎就绪超时（180s）")
