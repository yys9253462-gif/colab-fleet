# ---- 以下由 voice_train_core.py 拼接在前（推送到节点时合并为一个文件） ----

def train_voxcpm(job, args, rows, free):
    model_dir = find_model_dir("openbmb_VoxCPM2")
    if not model_dir:
        fail("这张卡上没有 VoxCPM2 模型文件，请先在这张卡上部署 VoxCPM2")
    repo = ensure_repo("voxcpm2")
    batch, accum = (2, 8) if free >= 22 else (1, 16)
    steps, lr = max(100, min(4000, int(args.get("steps") or 1000))), parse_learning_rate(args, 1e-4)
    man, ckpt = job / "train.jsonl", job / "ckpt"
    man.write_text("".join(json.dumps({"audio": str(resolve_job_audio(job, r["audio"])), "text": r["text"]}, ensure_ascii=False) + "\n" for r in rows), encoding="utf-8")
    shutil.rmtree(ckpt, ignore_errors=True)
    cfg = "\n".join([
        f"pretrained_path: {json.dumps(str(model_dir))}", f"train_manifest: {json.dumps(str(man))}", 'val_manifest: ""',
        "sample_rate: 16000", "out_sample_rate: 48000", f"batch_size: {batch}", f"grad_accum_steps: {accum}",
        "num_workers: 2", "preprocessing_num_workers: 4", f"num_iters: {steps}", "log_interval: 10",
        "valid_interval: 1000000", f"save_interval: {max(100, steps // 4)}", f"learning_rate: {lr!r}",
        "weight_decay: 0.01", f"warmup_steps: {max(10, steps // 10)}", f"max_steps: {steps}",
        "max_batch_tokens: 8192", "max_grad_norm: 1.0", f"save_path: {json.dumps(str(ckpt))}", 'tensorboard: ""',
        "lambdas:", "  loss/diff: 1.0", "  loss/stop: 1.0",
        "lora:", "  enable_lm: true", "  enable_dit: true", "  enable_proj: false", "  r: 32", "  alpha: 32", "  dropout: 0.0",
    ]) + "\n"
    (job / "lora.yaml").write_text(cfg, encoding="utf-8")
    write_runner(job, [f"cd {shlex.quote(str(repo))}", f"{shlex.quote(sys.executable)} scripts/train_voxcpm_finetune.py --config_path {shlex.quote(str(job / 'lora.yaml'))}"])
    return {"steps": steps, "batch": batch}

def train_omnivoice(job, args, rows, free):
    import torch
    precision, model_dir = ("bf16" if torch.cuda.get_device_capability()[0] >= 8 else "fp16"), find_model_dir("k2-fsa_OmniVoice")
    if not model_dir:
        fail("这张卡上没有 OmniVoice 模型文件，请先在这张卡上部署 OmniVoice")
    try:
        pip_ensure("peft>=0.13", "peft")
    except Exception as e:
        fail(f"安装 peft 失败：{str(e)[:200]}")
    repo, steps, lang = ensure_repo("omnivoice"), max(200, min(8000, int(args.get("steps") or 2000))), LANG_NAMES.get((args.get("language") or "").strip())
    man, tok, out = job / "omni_train.jsonl", job / "omni_tokens", job / "omni_out"
    man.write_text("\n".join(json.dumps({**{"id": f"s{i:05d}", "audio_path": str(resolve_job_audio(job, r["audio"])), "text": r["text"]}, **({"language_id": lang} if lang else {})}, ensure_ascii=False) for i, r in enumerate(rows)) + "\n", encoding="utf-8")
    shutil.rmtree(tok, ignore_errors=True); shutil.rmtree(out, ignore_errors=True)
    cfg = json.loads((repo / "examples/config/train_config_finetune_lora.json").read_text())
    lr = parse_learning_rate(args, cfg.get("learning_rate") or cfg.get("lr") or 1e-4)
    cfg.update({"init_from_checkpoint": str(model_dir), "steps": steps, "save_steps": steps, "logging_steps": 10, "eval_steps": 10_000_000, "keep_last_n_checkpoints": 1, "num_workers": 2, "batch_tokens": 8192 if free >= 20 else 4096})
    cfg["lr" if ("lr" in cfg and "learning_rate" not in cfg) else "learning_rate"] = lr
    (job / "omni_train_cfg.json").write_text(json.dumps(cfg, indent=1))
    (job / "omni_data_cfg.json").write_text(json.dumps({"train": [{"manifest_path": [str(tok / "train/data.lst")]}]}))
    py_q, stage_sh = shlex.quote(sys.executable), lambda s: f'echo "[nexus] stage: {s}"; printf "%s\\n" {shlex.quote(s)} > {shlex.quote(str(job / "train.stage"))}'
    write_runner(job, [
        f"export PYTHONPATH={shlex.quote(str(repo))}${{PYTHONPATH:+:$PYTHONPATH}}", stage_sh("tokenize"),
        f"{py_q} -m omnivoice.scripts.extract_audio_tokens --input_jsonl {shlex.quote(str(man))} --tar_output_pattern {shlex.quote(str(tok / 'train/audios/shard-%06d.tar'))}"
        f" --jsonl_output_pattern {shlex.quote(str(tok / 'train/txts/shard-%06d.jsonl'))} --tokenizer_path bosonai/higgs-audio-v2-tokenizer --nj_per_gpu 1 --shuffle True",
        stage_sh("train"),
        f"{py_q} -m accelerate.commands.launch --num_processes 1 --mixed_precision {shlex.quote(precision)} -m omnivoice.cli.train --train_config {shlex.quote(str(job / 'omni_train_cfg.json'))}"
        f" --data_config {shlex.quote(str(job / 'omni_data_cfg.json'))} --output_dir {shlex.quote(str(out))}",
    ])
    return {"steps": steps, "batch": 0}

def _check_qwen_disk_space(job, cache_root, base_dir, tokz_dir, epochs=2):
    """校验 Qwen3-TTS 训练所需磁盘剩余空间（基础模型 + 分词器 + 全部训练轮次检查点）。"""
    cached_ok = isinstance(cache_root, Path) and base_dir.is_dir() and any(base_dir.glob("*.safetensors")) and tokz_dir.is_dir()
    need_gb = (max(2, int(epochs)) * 4.0 + 4.0) + (0.0 if cached_ok else 4.0)
    if (env_min := (os.environ.get("NEXUS_TRAIN_MIN_DISK_GB") or "").strip()):
        with contextlib.suppress(ValueError):
            need_gb = max(0.0, float(env_min))
    check_paths = [job]
    if isinstance(cache_root, Path):
        probe = cache_root
        while not probe.exists() and probe.parent != probe:
            probe = probe.parent
        if probe.exists():
            check_paths.append(probe)
    seen_devs = set()
    for p in check_paths:
        with contextlib.suppress(OSError):
            if (dev := p.stat().st_dev) not in seen_devs:
                seen_devs.add(dev)
                if (free_gb := shutil.disk_usage(str(p)).free / (1024 ** 3)) < need_gb:
                    fail(f"磁盘剩余空间不足（当前 {free_gb:.1f} GB，Qwen3-TTS 训练与缓存至少需 {need_gb:.0f} GB），请清理旧模型缓存后重试")

def train_qwen(job, args, rows, free):
    try:
        cache_root = ensure_safe_mm_cache(CACHE, create=False)
    except ValueError as exc:
        fail(f"多模态缓存目录安全校验失败：{exc}")
    repo = ensure_repo("qwen3tts")
    try:
        epochs = max(1, min(10, int(args.get("steps") or 3)))
    except (TypeError, ValueError):
        fail("训练轮数 steps 必须为正整数")
    ft = repo / "finetuning"
    # 不依赖 flash-attn 与 tensorboard；写入任务专属目录防并发覆写。
    patched = (ft / "sft_12hz.py").read_text(encoding="utf-8").replace('attn_implementation="flash_attention_2"', 'attn_implementation="sdpa"').replace(', log_with="tensorboard"', "")
    if patched.count('"sdpa"') < 1:
        fail("官方微调脚本结构已变化，无法安全修改注意力实现")
    job_sft, lr = job / "sft_nexus.py", parse_learning_rate(args, 2e-5)
    job_sft.write_text(patched, encoding="utf-8")
    def _safe_dur(row):
        try:
            v = float(row.get("dur") or 6)
            return v if math.isfinite(v) else 6.0
        except (TypeError, ValueError):
            return 6.0
    ref = str(resolve_job_audio(job, min(rows, key=lambda r: abs(_safe_dur(r) - 6.0))["audio"]))
    raw, out = job / "qwen_raw.jsonl", job / "qwen_out"
    raw.write_text("".join(json.dumps({"audio": str(resolve_job_audio(job, r["audio"])), "text": r["text"], "ref_audio": ref}, ensure_ascii=False) + "\n" for r in rows), encoding="utf-8")
    shutil.rmtree(out, ignore_errors=True)
    base, tokz, py_q = cache_root / QWEN_BASE.replace("/", "_"), cache_root / QWEN_TOKENIZER.replace("/", "_"), shlex.quote(sys.executable)
    _check_qwen_disk_space(job, cache_root, base, tokz, epochs)
    # 经环境变量传参并对每个目标目录持 .nexus_download.lock 排他锁落盘，与 mm_downloader 回收互斥。
    dl_py = (
        "import fcntl, os\nfrom pathlib import Path\nfrom huggingface_hub import snapshot_download as d\n"
        "def _dl(repo, loc):\n    p = Path(loc)\n    p.mkdir(parents=True, mode=0o700, exist_ok=True)\n"
        '    fd = os.open(str(p / ".nexus_download.lock"), os.O_RDWR | os.O_CREAT | getattr(os, "O_NOFOLLOW", 0), 0o600)\n'
        "    try:\n        fcntl.flock(fd, fcntl.LOCK_EX)\n        d(repo, local_dir=str(p))\n    finally:\n        os.close(fd)\n"
        '_dl(os.environ["NEXUS_QWEN_BASE_REPO"], os.environ["NEXUS_QWEN_BASE_DIR"])\n'
        '_dl(os.environ["NEXUS_QWEN_TOK_REPO"], os.environ["NEXUS_QWEN_TOK_DIR"])\n'
    )
    dl = f"NEXUS_QWEN_BASE_REPO={shlex.quote(QWEN_BASE)} NEXUS_QWEN_BASE_DIR={shlex.quote(str(base))} NEXUS_QWEN_TOK_REPO={shlex.quote(QWEN_TOKENIZER)} NEXUS_QWEN_TOK_DIR={shlex.quote(str(tokz))} {py_q} -c {shlex.quote(dl_py)}"
    stage_sh = lambda s: f'echo "[nexus] stage: {s}"; printf "%s\\n" {shlex.quote(s)} > {shlex.quote(str(job / "train.stage"))}'
    write_runner(job, [
        f"cd {shlex.quote(str(ft))}", f"export PYTHONPATH={shlex.quote(str(ft))}:{shlex.quote(str(repo))}${{PYTHONPATH:+:$PYTHONPATH}}",
        stage_sh("download"), dl, stage_sh("tokenize"),
        f"{py_q} prepare_data.py --device cuda:0 --tokenizer_model_path {shlex.quote(str(tokz))} --input_jsonl {shlex.quote(str(raw))} --output_jsonl {shlex.quote(str(job / 'qwen_codes.jsonl'))}",
        stage_sh("train"),
        f"{py_q} {shlex.quote(str(job_sft))} --init_model_path {shlex.quote(str(base))} --output_model_path {shlex.quote(str(out))} --train_jsonl {shlex.quote(str(job / 'qwen_codes.jsonl'))} --batch_size 2 --lr {lr!r} --num_epochs {epochs} --speaker_name {shlex.quote(QWEN_SPEAKER)}",
    ])
    return {"steps": epochs, "batch": 2, "steps_per_epoch": math.ceil(len(rows) / 2)}

def cmd_train(job, args):
    if train_cancelled(job):
        fail("该训练任务已取消")
    import torch
    if not torch.cuda.is_available():
        fail("当前节点未检测到可用 CUDA 显卡，无法启动音色训练")
    model = args.get("model") or "voxcpm2"
    if model not in REPOS:
        fail("不支持的训练模型")
    if proc_alive(job):
        fail("训练已在进行中")
    rows, free, need = load_manifest(job), torch.cuda.mem_get_info()[0] / 1024**3, MIN_FREE_GB[model]
    if free < need:
        fail(f"显卡剩余显存只有 {free:.0f} GB，这个模型训练至少需要约 {need} GB，请换更大显存的卡或先停掉这张卡上的其他模型")
    try:
        meta = {"voxcpm2": train_voxcpm, "omnivoice": train_omnivoice, "qwen3tts": train_qwen}[model](job, args, rows, free)
    except subprocess.CalledProcessError as e:
        fail(f"准备官方训练代码失败：{(e.stderr or str(e))[-300:]}")
    meta.update({"model": model, "started": time.time(), "clips": len(rows)})
    write_json_atomic(job / "train_meta.json", meta)
    emit({"ok": True, "free_vram_gb": round(free, 1), **meta})

VOX_STEP_RE = re.compile(r"\[train\] step (\d+): loss/diff: ([0-9.]+)")
_OMNI_HEAD_RE = re.compile(r"Training:\s*\d+%\|[^|\r\n]*\|\s*(\d+)/(\d+)")
_OMNI_LOSS_RE = re.compile(r"loss=([0-9.]+)")
OMNI_STEP_RE = _OMNI_HEAD_RE
QWEN_STEP_RE = re.compile(r"Epoch (\d+) \| Step (\d+) \| Loss: ([0-9.]+)")
STAGE_TEXT = {"download": "正在下载基础模型", "tokenize": "正在把录音转成训练数据", "train": "训练中"}

def parse_omni_progress(log_text):
    """两段式线性解析 OmniVoice 进度与损失值，彻底杜绝超长无 loss= 行的 O(N^2) 回溯 ReDoS。"""
    if not log_text or "Training:" not in log_text or "loss=" not in log_text:
        return None
    for line in reversed(re.split(r"[\r\n]+", log_text)):
        if "Training:" not in line or "loss=" not in line:
            continue
        pos, last_hit = 0, None
        while (mh := _OMNI_HEAD_RE.search(line, pos)) is not None:
            if (ml := _OMNI_LOSS_RE.search(line, mh.end())) is None:
                break
            last_hit, pos = (int(mh.group(1)), int(mh.group(2)), float(ml.group(1))), ml.end()
        if last_hit is not None:
            return last_hit
    return None

def checkpoints(root, prefix):
    if not root.is_dir():
        return []
    return [p for _, p in sorted((int(i.name[len(prefix):]), i) for i in root.glob(prefix + "*") if i.name[len(prefix):].isascii() and i.name[len(prefix):].isdigit() and not i.is_symlink() and i.is_dir())]

def _qwen_ckpt_complete(ckpt_dir):
    """确认 Qwen3-TTS 检查点已完整落盘（非空主权重与配置文件均为非软链普通文件）。"""
    w, cfg = ckpt_dir / "model.safetensors", ckpt_dir / "config.json"
    try:
        return not w.is_symlink() and w.is_file() and w.stat().st_size > 0 and not cfg.is_symlink() and cfg.is_file() and cfg.stat().st_size > 0
    except OSError:
        return False

def result_dir(job, model, meta):
    if model == "voxcpm2":
        return job / "ckpt" / "latest"
    if model == "omnivoice":
        cands = checkpoints(job / "omni_out", "checkpoint-")
        return cands[-1] if cands else job / "omni_out" / "missing"
    cands = checkpoints(job / "qwen_out", "checkpoint-epoch-")
    complete = [c for c in cands if _qwen_ckpt_complete(c)]
    return complete[-1] if complete else (cands[-1] if cands else job / "qwen_out" / "missing")

def prune_qwen_epochs(job):
    """仅清理早于最新完整检查点的旧轮次目录，绝不因新轮刚创建未写完而误删唯一完整权重。"""
    cands = checkpoints(job / "qwen_out", "checkpoint-epoch-")
    complete = [c for c in cands if _qwen_ckpt_complete(c)]
    if complete:
        for p in cands[:cands.index(complete[-1])]:
            shutil.rmtree(p, ignore_errors=True)

def cmd_status(job, args):
    """纯只读状态查询：严禁任何磁盘删除或写副作用。"""
    meta = read_json(job / "train_meta.json", {}) or {}
    model, (log, log_stage) = meta.get("model", "voxcpm2"), _read_log_tail(job / "train.log")
    stage_f = job / "train.stage"
    if not log_stage and stage_f.is_file() and not stage_f.is_symlink():
        with contextlib.suppress(OSError):
            cand = stage_f.read_text(encoding="utf-8", errors="ignore").strip()
            if cand in STAGE_TEXT: log_stage = cand
    stage, step, total, loss = (log_stage or ("train" if model == "voxcpm2" else "")), 0, int(meta.get("steps") or 0), None
    if model == "voxcpm2" and (m := VOX_STEP_RE.findall(log)):
        step, loss, stage = int(m[-1][0]), float(m[-1][1]), "train"
    elif model == "omnivoice" and (hit := parse_omni_progress(log)) is not None:
        step, total, loss = hit; stage = "train"
    elif model not in ("voxcpm2", "omnivoice"):
        per = int(meta.get("steps_per_epoch") or 1); total = max(1, total * per)
        if (m := QWEN_STEP_RE.findall(log)):
            e, s, l = m[-1]; step, loss, stage = min(total, int(e) * per + int(s)), float(l), "train"
    alive, marker = bool(proc_alive(job)), job / "stop_requested"
    if not alive and marker.is_file():
        try:
            alive = bool(stop_members(read_json(marker, {})))
        except (RuntimeError, OSError, KeyError, TypeError) as exc:
            emit({"ok": False, "error": f"停止状态未核实：{str(exc)[:200]}"}); return
    code = (job / "exit_code").read_text().strip() if (job / "exit_code").is_file() else ""
    weights, weights_ok = result_dir(job, model, meta) / RESULT_FILES[model][0], False
    with contextlib.suppress(OSError):
        weights_ok = not weights.is_symlink() and weights.is_file() and weights.stat().st_size > 0
    if alive:
        state = "running"
    elif code == "0" and weights_ok:
        state, step = "done", total
    else:
        state = "cancelled" if marker.is_file() else ("failed" if (code or meta) else "idle")
    tail = ""
    if state == "failed":
        lines = [l for l in log.replace("\r", "\n").splitlines() if l.strip() and not l.endswith(" False") and "it/s" not in l]
        tail = "\n".join(lines[-12:])[-1500:] or (f"训练进程退出码 {code}" if code and code != "0" else "")
    emit({"ok": True, "state": state, "stage": STAGE_TEXT.get(stage, ""), "step": step, "total": total, "loss": loss, "elapsed": round(time.time() - meta["started"]) if meta.get("started") else 0, "error_tail": tail})

def ensure_lora_base():
    """确保音色缓存根目录存在且逐级非符号链接、属主合法与 0700 权限（兼容单测覆写 LORA_CACHE）。"""
    if LORA_CACHE == _DEFAULT_LORA_CACHE:
        return resolve_lora_cache(create=True)
    base, my_uid = Path(LORA_CACHE), (os.getuid() if hasattr(os, "getuid") else None)
    if base.is_symlink():
        raise RuntimeError(f"音色缓存目录存在非法符号链接: {base}")
    base.mkdir(parents=True, mode=0o700, exist_ok=True)
    if base.is_symlink() or not base.is_dir() or (my_uid is not None and base.lstat().st_uid != my_uid):
        raise RuntimeError(f"音色缓存目录属主或类型异常: {base}")
    if os.name == "posix":
        os.chmod(base, 0o700)
    return base

def save_sample(response, out):
    with tempfile.TemporaryDirectory(dir=out) as scratch:
        pending = Path(scratch) / "sample.wav"
        with pending.open("wb") as dst:
            remaining = 8 << 20
            while chunk := response.read(min(remaining + 1, 64 << 10)):
                remaining -= len(chunk)
                if remaining < 0:
                    raise ValueError("试听超过 8 MiB")
                dst.write(chunk)
        length, size = response.headers.get("Content-Length"), pending.stat().st_size
        if length is not None:
            try:
                declared_len = int(length)
            except (TypeError, ValueError) as exc:
                raise ValueError("试听响应 Content-Length 格式无效") from exc
            if size != declared_len:
                raise ValueError("试听响应长度与声明不符")
        with pending.open("rb") as src:
            header = src.read(12)
        if len(header) < 12 or header[:4] not in (b"RIFF", b"RIFX", b"RF64", b"BW64") or header[8:] != b"WAVE":
            raise ValueError("试听响应缺少 WAV 容器头或未传输完整")
        declared = int.from_bytes(header[4:8], "big" if header[:4] == b"RIFX" else "little")
        if declared != 0xffffffff and declared + 8 > size:
            raise ValueError("试听 WAV 未传输完整")
        pending.replace(out / "sample.wav")

def drive_folder_name(raw):
    name = re.sub(r"[\\/:*?\"<>|\x00-\x1f]", "_", str(raw))[:80].strip()
    if name in ("", ".", ".."):
        raise ValueError("谷歌云盘目录名无效")
    return name

def cmd_export(job, args):
    import hashlib, urllib.request
    meta = read_json(job / "train_meta.json", {}) or {}
    model = meta.get("model", "voxcpm2")
    rdir, files = result_dir(job, model, meta), list(RESULT_FILES[model])
    if not (rdir / files[0]).is_file():
        fail("训练结果不存在")
    out = job / "out"; out.mkdir(exist_ok=True)
    for f in files:
        place(rdir / f, out / f)
    if model == "qwen3tts":
        prune_qwen_epochs(job)
    raw_vid, voice_id = args.get("voice_id"), ""
    if raw_vid is not None and str(raw_vid) != "":
        if not re.fullmatch(r"[A-Za-z0-9_-]{1,64}", str(raw_vid)):
            fail("音色标识格式不合法")
        voice_id = str(raw_vid)
    result = {"ok": True, "model": model, "files": {}}
    if voice_id:
        try:
            base, my_uid = ensure_lora_base(), (os.getuid() if hasattr(os, "getuid") else None)
            dst = base / voice_id
            if dst.is_symlink() or dst.resolve().parent != base.resolve():
                raise RuntimeError("音色目录存在非法符号链接或路径逃逸")
            dst.mkdir(mode=0o700, exist_ok=True)
            if dst.is_symlink() or not dst.is_dir() or (my_uid is not None and dst.lstat().st_uid != my_uid):
                raise RuntimeError("音色目录属主或类型异常")
            if os.name == "posix":
                os.chmod(dst, 0o700)
            for f in files:
                place(out / f, dst / f)
        except RuntimeError as exc:
            fail(str(exc))
        try:
            port = int(args.get("port") or 8090)
        except (TypeError, ValueError):
            fail("试听端口无效")
        if not (1 <= port <= 65535):
            fail("试听端口越界")
        text = (args.get("sample_text") or "你好，这是训练完成后的专属音色，听听看像不像。")[:200]
        saved_proxies = {k: os.environ.pop(k) for k in ("HTTP_PROXY", "http_proxy", "HTTPS_PROXY", "https_proxy", "ALL_PROXY", "all_proxy") if k in os.environ}
        try:
            req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/audio/speech", data=json.dumps({"input": text, "response_format": "wav", "lora_id": voice_id}).encode(), headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=600) as response:
                save_sample(response, out)
            files.append("sample.wav")
        except Exception as e:
            detail = ""
            if hasattr(e, "read"):
                with contextlib.suppress(Exception):
                    detail = e.read(200).decode(errors="ignore")
                with contextlib.suppress(Exception):
                    e.close()
            result["sample_error"] = (str(e) + " " + detail)[:300]
        finally:
            os.environ.update(saved_proxies)
    for name in sorted(files):
        f, h = out / name, hashlib.sha256()
        with open(f, "rb") as fh:
            while chunk := fh.read(8 << 20):
                h.update(chunk)
        result["files"][f.name] = {"size": f.stat().st_size, "sha256": h.hexdigest()}
    if (drive := args.get("drive_dir")):
        root = Path("/content/drive/MyDrive")
        if not root.is_dir():
            result["drive_error"] = "谷歌云盘未挂载"
        else:
            try:
                name = drive_folder_name(drive)
                dst = root / "星穹训练" / name
                if root.is_symlink() or (root / "星穹训练").is_symlink() or dst.is_symlink():
                    raise ValueError("云盘目录不能是符号链接")
                dst.mkdir(parents=True, exist_ok=True)
                for f in files:
                    if (dst / f).is_symlink():
                        raise ValueError(f"云盘目标文件不能是符号链接：{f}")
                    shutil.copy2(out / f, dst / f)
                readme_dst = dst / "说明.txt"
                if readme_dst.is_symlink():
                    raise ValueError("云盘说明文件不能是符号链接")
                readme_dst.write_text(f"训练模型：{model}\n说话人名（仅 Qwen3-TTS）：{QWEN_SPEAKER}\n", encoding="utf-8")
                if args.get("drive_dataset"):
                    clips_dst, man_dst = dst / "clips", dst / "train_manifest.jsonl"
                    if clips_dst.is_symlink() or man_dst.is_symlink():
                        raise ValueError("云盘数据集目标不能是符号链接")
                    shutil.copytree(job / "clips", clips_dst, dirs_exist_ok=True); shutil.copy2(job / "train_manifest.jsonl", man_dst)
                result["drive_path"] = "我的云端硬盘/星穹训练/" + name
            except Exception as e:
                result["drive_error"] = str(e)[:200]
    emit(result)

def stop_training(job):
    marker, pid = job / "stop_requested", proc_alive(job)
    ticket = read_json(marker, {})
    if pid and not ticket:
        members = live_group(pid)
        if (born := members.get(str(pid))) is not None and proc_alive(job) == pid and group_member(pid, pid) == born:
            ticket = {"group": pid, "members": members, "boot": Path("/proc/sys/kernel/random/boot_id").read_text()}; write_stop_ticket(job, ticket)
    if ticket:
        if not stop_ticket_group(ticket, lambda t: write_stop_ticket(job, t), term_delay=0.15, term_rounds=80):
            fail("显卡上的训练进程仍在运行，请稍后重试")
        write_stop_ticket(job, {})
    if proc_alive(job):
        fail("原训练仍在运行，无法核实停止结果")

def legacy_prep_idle(job, proc=Path("/proc")):
    """缺失令牌时只核对该任务，不触发停止，也不创建任务目录。"""
    if (callable(getattr(job, "is_symlink", None)) and job.is_symlink()) or not proc.is_dir():
        return False
    if job.exists():
        for marker in job.iterdir():
            if re.fullmatch(r"\.(?:prep|export)-[A-Za-z0-9-]+\.json", marker.name):
                try:
                    if marker.is_symlink() or stop_members(json.loads(marker.read_text())):
                        return False
                except (OSError, json.JSONDecodeError, ValueError, TypeError, RuntimeError):
                    return False
    for entry in proc.iterdir():
        if entry.name.isdigit():
            try:
                argv = (entry / "cmdline").read_bytes().split(b"\0")
            except (FileNotFoundError, ProcessLookupError, PermissionError, OSError):
                continue
            if os.fsencode(job) in argv and (b"prep" in argv or b"export" in argv or b"stage" in argv):
                return False
    return True

def cmd_cancel(job, args):
    if args and args.get("stage"):
        stop_stage(job, args["stage"], args.get("token", "")); emit({"ok": True, "stopped": True}); return
    for _ in range(5):
        stop_training(job)
        with train_lock(job):
            if proc_alive(job):
                continue
            marker, exit_file, meta_file = job / "stop_requested", job / "exit_code", job / "train_meta.json"
            code = exit_file.read_text().strip() if exit_file.is_file() else ""
            completed = code == "0"
            if not marker.is_file() and not code and not meta_file.is_file():
                (job / ".train.cancel").touch(); write_stop_ticket(job, {})
                emit({"ok": True, "stopped": True, "already_idle": True, "idle": True, "state": "idle"}); return
            if marker.is_file() and not completed:
                if (job / ".train.cancel").exists() and not code and not meta_file.is_file():
                    emit({"ok": True, "stopped": True, "already_idle": True, "idle": True, "state": "idle"}); return
                emit({"ok": True, "stopped": True}); return
            emit({"ok": True, "stopped": False, "state": "done" if completed else "failed"}); return
    fail("训练取消重试超出上限，进程仍在变动，请稍后重试")

def cmd_cleanup(job, args):
    if not job.exists():
        emit({"ok": True}); return
    with train_lock(job):
        stop_training(job)
        if Path("/proc").is_dir() and not legacy_prep_idle(job):
            fail("准备或导出阶段仍在运行，拒绝清理任务目录")
    shutil.rmtree(job, ignore_errors=True); emit({"ok": True})

def _allowed_train_roots():
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    roots = {Path("/content/nexus_train"), SRC_ROOT, _resolve_train_root()}
    h_norm = (os.environ.get("HOME") or "").strip().rstrip("/")
    if _is_safe_home_dir(h_norm, my_uid):
        roots.add(Path(h_norm) / ".cache" / "colab-nexus" / "train")
    roots.add(Path(f"/tmp/colab-nexus-train-{my_uid if my_uid is not None else 0}"))
    return {str(r).rstrip("/") for r in roots}

def main():
    global SRC_ROOT
    if len(sys.argv) < 3:
        fail("参数不足")
    raw_job = sys.argv[2].rstrip("/")
    cmd, job = sys.argv[1], Path(raw_job)
    if not raw_job.startswith("/") or ".." in job.parts or not re.fullmatch(r"train-[a-z0-9]{6,32}", job.name) or str(job.parent).rstrip("/") not in _allowed_train_roots():
        fail("任务目录不合法")
    if any(os.path.islink(str(a)) for a in (job.parent, *job.parent.parents)):
        fail("任务目录父链存在非法符号链接")
    SRC_ROOT = job.parent
    try:
        args = json.loads(sys.argv[3]) if len(sys.argv) > 3 and sys.argv[3] else {}
        if cmd == "cancel" and args and args.get("verify_idle"):
            emit({"ok": True, "idle": legacy_prep_idle(job)}); return
        if (callable(getattr(SRC_ROOT, "is_symlink", None)) and SRC_ROOT.is_symlink()) or (callable(getattr(job, "is_symlink", None)) and job.is_symlink()):
            fail("任务目录存在非法符号链接")
        if cmd not in ("status", "cleanup"):
            job.mkdir(parents=True, exist_ok=True)
        if cmd == "stage":
            run_stage(job, args["stage"], args["token"], sys.argv[4]); return
        fn = {"prep": cmd_prep, "train": cmd_train, "status": cmd_status, "export": cmd_export, "cancel": cmd_cancel, "cleanup": cmd_cleanup}.get(cmd)
        fn(job, args) if fn is not None else fail("未知子命令")
    except SystemExit:
        raise
    except Exception as e:
        fail(f"{type(e).__name__}: {str(e)[:400]}")

if __name__ == "__main__":
    main()
