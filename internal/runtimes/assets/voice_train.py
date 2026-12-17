# ---- 以下由 voice_train_core.py 拼接在前（推送到节点时合并为一个文件） ----


def train_voxcpm(job, args, rows, free):
    model_dir = find_model_dir("openbmb_VoxCPM2")
    if not model_dir:
        fail("这张卡上没有 VoxCPM2 模型文件，请先在这张卡上部署 VoxCPM2")
    repo = ensure_repo("voxcpm2")
    batch, accum = (2, 8) if free >= 22 else (1, 16)
    steps = max(100, min(4000, int(args.get("steps") or 1000)))
    lr = parse_learning_rate(args, 1e-4)
    man = job / "train.jsonl"
    man.write_text("".join(json.dumps({"audio": str(resolve_job_audio(job, r["audio"])), "text": r["text"]}, ensure_ascii=False) + "\n" for r in rows), encoding="utf-8")
    ckpt = job / "ckpt"
    shutil.rmtree(ckpt, ignore_errors=True)
    cfg = f"""pretrained_path: {json.dumps(str(model_dir))}
train_manifest: {json.dumps(str(man))}
val_manifest: ""
sample_rate: 16000
out_sample_rate: 48000
batch_size: {batch}
grad_accum_steps: {accum}
num_workers: 2
preprocessing_num_workers: 4
num_iters: {steps}
log_interval: 10
valid_interval: 1000000
save_interval: {max(100, steps // 4)}
learning_rate: {lr!r}
weight_decay: 0.01
warmup_steps: {max(10, steps // 10)}
max_steps: {steps}
max_batch_tokens: 8192
max_grad_norm: 1.0
save_path: {json.dumps(str(ckpt))}
tensorboard: ""
lambdas:
  loss/diff: 1.0
  loss/stop: 1.0
lora:
  enable_lm: true
  enable_dit: true
  enable_proj: false
  r: 32
  alpha: 32
  dropout: 0.0
"""
    (job / "lora.yaml").write_text(cfg, encoding="utf-8")
    write_runner(job, [f"cd {shlex.quote(str(repo))}", f"{shlex.quote(sys.executable)} scripts/train_voxcpm_finetune.py --config_path {shlex.quote(str(job / 'lora.yaml'))}"])
    return {"steps": steps, "batch": batch}


def train_omnivoice(job, args, rows, free):
    import torch

    precision = "bf16" if torch.cuda.get_device_capability()[0] >= 8 else "fp16"
    model_dir = find_model_dir("k2-fsa_OmniVoice")
    if not model_dir:
        fail("这张卡上没有 OmniVoice 模型文件，请先在这张卡上部署 OmniVoice")
    try:
        pip_ensure("peft>=0.13", "peft")
    except Exception as e:
        fail(f"安装 peft 失败：{str(e)[:200]}")
    repo = ensure_repo("omnivoice")
    steps = max(200, min(8000, int(args.get("steps") or 2000)))
    lang = LANG_NAMES.get((args.get("language") or "").strip())
    man = job / "omni_train.jsonl"
    lines = []
    for i, r in enumerate(rows):
        item = {"id": f"s{i:05d}", "audio_path": str(resolve_job_audio(job, r["audio"])), "text": r["text"]}
        if lang:
            item["language_id"] = lang
        lines.append(json.dumps(item, ensure_ascii=False))
    man.write_text("\n".join(lines) + "\n", encoding="utf-8")
    tok = job / "omni_tokens"
    out = job / "omni_out"
    shutil.rmtree(tok, ignore_errors=True)
    shutil.rmtree(out, ignore_errors=True)
    cfg = json.loads((repo / "examples/config/train_config_finetune_lora.json").read_text())
    cfg.update({"init_from_checkpoint": str(model_dir), "steps": steps, "save_steps": steps, "logging_steps": 10,
                "eval_steps": 10_000_000, "keep_last_n_checkpoints": 1, "num_workers": 2,
                "batch_tokens": 8192 if free >= 20 else 4096})
    (job / "omni_train_cfg.json").write_text(json.dumps(cfg, indent=1))
    (job / "omni_data_cfg.json").write_text(json.dumps({"train": [{"manifest_path": [str(tok / "train/data.lst")]}]}))
    acc = Path(sys.executable).with_name("accelerate")
    write_runner(job, [
        f"export PYTHONPATH={shlex.quote(str(repo))}",
        'echo "[nexus] stage: tokenize"',
        f"{shlex.quote(sys.executable)} -m omnivoice.scripts.extract_audio_tokens --input_jsonl {shlex.quote(str(man))} --tar_output_pattern {shlex.quote(str(tok / 'train/audios/shard-%06d.tar'))}"
        f" --jsonl_output_pattern {shlex.quote(str(tok / 'train/txts/shard-%06d.jsonl'))} --tokenizer_path bosonai/higgs-audio-v2-tokenizer --nj_per_gpu 1 --shuffle True",
        'echo "[nexus] stage: train"',
        f"{shlex.quote(str(acc))} launch --num_processes 1 --mixed_precision {shlex.quote(precision)} -m omnivoice.cli.train --train_config {shlex.quote(str(job / 'omni_train_cfg.json'))}"
        f" --data_config {shlex.quote(str(job / 'omni_data_cfg.json'))} --output_dir {shlex.quote(str(out))}",
    ])
    return {"steps": steps, "batch": 0}


def train_qwen(job, args, rows, free):
    repo = ensure_repo("qwen3tts")
    epochs = max(1, min(10, int(args.get("steps") or 3)))
    ft = repo / "finetuning"
    src = (ft / "sft_12hz.py").read_text(encoding="utf-8")
    # 不依赖 flash-attn 与 tensorboard（Colab 环境没有预装）
    patched = src.replace('attn_implementation="flash_attention_2"', 'attn_implementation="sdpa"').replace(', log_with="tensorboard"', "")
    if patched.count('"sdpa"') < 1:
        fail("官方微调脚本结构已变化，无法安全修改注意力实现")
    (ft / "sft_nexus.py").write_text(patched, encoding="utf-8")
    # 参考音：选时长最接近 6 秒的一句（官方建议所有样本共用同一参考音）
    lr = parse_learning_rate(args, 2e-5)
    best = min(rows, key=lambda r: abs(float(r.get("dur") or 6) - 6))
    ref = str(resolve_job_audio(job, best["audio"]))
    raw = job / "qwen_raw.jsonl"
    raw.write_text("".join(json.dumps({"audio": str(resolve_job_audio(job, r["audio"])), "text": r["text"], "ref_audio": ref}, ensure_ascii=False) + "\n" for r in rows), encoding="utf-8")
    out = job / "qwen_out"
    shutil.rmtree(out, ignore_errors=True)
    base = CACHE / QWEN_BASE.replace("/", "_")
    tokz = CACHE / QWEN_TOKENIZER.replace("/", "_")
    py_q = shlex.quote(sys.executable)
    dl = (f"NEXUS_QWEN_BASE_REPO={shlex.quote(QWEN_BASE)} NEXUS_QWEN_BASE_DIR={shlex.quote(str(base))} "
          f"NEXUS_QWEN_TOK_REPO={shlex.quote(QWEN_TOKENIZER)} NEXUS_QWEN_TOK_DIR={shlex.quote(str(tokz))} "
          f"{py_q} -c 'import os; from huggingface_hub import snapshot_download as d; "
          'd(os.environ["NEXUS_QWEN_BASE_REPO"], local_dir=os.environ["NEXUS_QWEN_BASE_DIR"]); '
          'd(os.environ["NEXUS_QWEN_TOK_REPO"], local_dir=os.environ["NEXUS_QWEN_TOK_DIR"])\'')
    write_runner(job, [
        f"cd {shlex.quote(str(ft))}", 'echo "[nexus] stage: download"', dl,
        'echo "[nexus] stage: tokenize"',
        f"{py_q} prepare_data.py --device cuda:0 --tokenizer_model_path {shlex.quote(str(tokz))} --input_jsonl {shlex.quote(str(raw))} --output_jsonl {shlex.quote(str(job / 'qwen_codes.jsonl'))}",
        'echo "[nexus] stage: train"',
        f"{py_q} sft_nexus.py --init_model_path {shlex.quote(str(base))} --output_model_path {shlex.quote(str(out))} --train_jsonl {shlex.quote(str(job / 'qwen_codes.jsonl'))} --batch_size 2 --lr {lr!r} --num_epochs {epochs} --speaker_name {shlex.quote(QWEN_SPEAKER)}",
    ])
    return {"steps": epochs, "batch": 2, "steps_per_epoch": math.ceil(len(rows) / 2)}


def cmd_train(job, args):
    if train_cancelled(job):
        fail("该训练任务已取消")
    import torch
    model = args.get("model") or "voxcpm2"
    if model not in REPOS:
        fail("不支持的训练模型")
    if proc_alive(job):
        fail("训练已在进行中")
    rows = load_manifest(job)
    free = torch.cuda.mem_get_info()[0] / 1024**3
    need = MIN_FREE_GB[model]
    if free < need:
        fail(f"显卡剩余显存只有 {free:.0f} GB，这个模型训练至少需要约 {need} GB，请换更大显存的卡或先停掉这张卡上的其他模型")
    try:
        meta = {"voxcpm2": train_voxcpm, "omnivoice": train_omnivoice, "qwen3tts": train_qwen}[model](job, args, rows, free)
    except subprocess.CalledProcessError as e:
        fail(f"准备官方训练代码失败：{(e.stderr or str(e))[-300:]}")
    meta.update({"model": model, "started": time.time(), "clips": len(rows)})
    (job / "train_meta.json").write_text(json.dumps(meta))
    emit({"ok": True, "free_vram_gb": round(free, 1), **meta})


# ---------------- 进度 ----------------

VOX_STEP_RE = re.compile(r"\[train\] step (\d+): loss/diff: ([0-9.]+)")
OMNI_STEP_RE = re.compile(r"Training:\s*\d+%\|[^|]*\|\s*(\d+)/(\d+)[^\r\n]*?loss=([0-9.]+)")
QWEN_STEP_RE = re.compile(r"Epoch (\d+) \| Step (\d+) \| Loss: ([0-9.]+)")
STAGE_RE = re.compile(r"\[nexus\] stage: (\w+)")
STAGE_TEXT = {"download": "正在下载基础模型", "tokenize": "正在把录音转成训练数据", "train": "训练中"}


def checkpoints(root, prefix):
    found = []
    for item in root.glob(prefix + "*"):
        suffix = item.name[len(prefix):]
        if suffix.isascii() and suffix.isdigit() and not item.is_symlink() and item.is_dir():
            found.append((int(suffix), item))
    return [path for _, path in sorted(found)]


def result_dir(job, model, meta):
    if model == "voxcpm2":
        return job / "ckpt" / "latest"
    if model == "omnivoice":
        cands = checkpoints(job / "omni_out", "checkpoint-")
        return cands[-1] if cands else job / "omni_out" / "missing"
    cands = checkpoints(job / "qwen_out", "checkpoint-epoch-")
    return cands[-1] if cands else job / "qwen_out" / "missing"


def prune_qwen_epochs(job):
    cands = checkpoints(job / "qwen_out", "checkpoint-epoch-")
    # 每轮都会保存一份 4GB 完整模型，只保留最新完成的一轮
    for p in cands[:-1]:
        shutil.rmtree(p, ignore_errors=True)


def cmd_status(job, args):
    meta = read_json(job / "train_meta.json", {}) or {}
    model = meta.get("model", "voxcpm2")
    log = (job / "train.log").read_text(errors="ignore") if (job / "train.log").is_file() else ""
    stages = STAGE_RE.findall(log)
    stage = stages[-1] if stages else ("train" if model == "voxcpm2" else "")
    step, total, loss = 0, int(meta.get("steps") or 0), None
    if model == "voxcpm2":
        m = VOX_STEP_RE.findall(log)
        if m:
            step, loss = int(m[-1][0]), float(m[-1][1])
    elif model == "omnivoice":
        m = OMNI_STEP_RE.findall(log)
        if m:
            step, total, loss = int(m[-1][0]), int(m[-1][1]), float(m[-1][2])
    else:
        per = int(meta.get("steps_per_epoch") or 1)
        total = max(1, total * per)
        m = QWEN_STEP_RE.findall(log)
        if m:
            e, s, l = m[-1]
            step, loss = min(total, int(e) * per + int(s)), float(l)
        prune_qwen_epochs(job)
    alive = bool(proc_alive(job))
    marker = job / "stop_requested"
    if not alive and marker.is_file():
        try:
            alive = bool(stop_members(read_json(marker, {})))
        except (RuntimeError, OSError, KeyError, TypeError) as exc:
            emit({"ok": False, "error": f"停止状态未核实：{str(exc)[:200]}"})
            return
    code = (job / "exit_code").read_text().strip() if (job / "exit_code").is_file() else ""
    weights = result_dir(job, model, meta) / RESULT_FILES[model][0]
    if alive:
        state = "running"
    elif code == "0" and weights.is_file():
        state, step = "done", total
    elif marker.is_file():
        state = "cancelled"
    elif code or meta:
        state = "failed"
    else:
        state = "idle"
    tail = ""
    if state == "failed":
        lines = [l for l in log.replace("\r", "\n").splitlines() if l.strip() and "lora_" not in l and not l.endswith(" False") and "it/s" not in l]
        tail = "\n".join(lines[-12:])[-1500:]
        if code and code != "0" and not tail:
            tail = f"训练进程退出码 {code}"
    emit({"ok": True, "state": state, "stage": STAGE_TEXT.get(stage, ""), "step": step, "total": total, "loss": loss,
          "elapsed": round(time.time() - meta["started"]) if meta.get("started") else 0, "error_tail": tail})


# ---------------- 导出 ----------------


def place(src, dst):
    """大文件优先硬链接（同一磁盘不占额外空间），失败再复制；绝不写入符号链接目标。"""
    if dst.is_symlink():
        raise RuntimeError(f"拒绝写入符号链接文件: {dst}")
    dst.unlink(missing_ok=True)
    try:
        os.link(src, dst)
    except OSError:
        shutil.copy2(src, dst)
    if os.name == "posix":
        os.chmod(dst, 0o600)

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
    import tempfile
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
        if length is not None and size != int(length):
            raise ValueError("试听响应长度与声明不符")
        with pending.open("rb") as src:
            header = src.read(12)
        if len(header) < 12:
            raise ValueError("试听文件为空或未传输完整")
        container = header[:4]
        if container not in (b"RIFF", b"RIFX", b"RF64", b"BW64") or header[8:] != b"WAVE":
            raise ValueError("试听响应缺少 WAV 容器头")
        declared = int.from_bytes(header[4:8], "big" if container == b"RIFX" else "little")
        if declared != 0xffffffff and declared + 8 > size:
            raise ValueError("试听 WAV 未传输完整")
        pending.replace(out / "sample.wav")

def drive_folder_name(raw):
    name = re.sub(r"[\\/:*?\"<>|\x00-\x1f]", "_", str(raw))[:80].strip()
    if name in ("", ".", ".."):
        raise ValueError("谷歌云盘目录名无效")
    return name


def cmd_export(job, args):
    import hashlib
    import urllib.request

    meta = read_json(job / "train_meta.json", {}) or {}
    model = meta.get("model", "voxcpm2")
    rdir = result_dir(job, model, meta)
    files = list(RESULT_FILES[model])
    if not (rdir / files[0]).is_file():
        fail("训练结果不存在")
    out = job / "out"
    out.mkdir(exist_ok=True)
    for f in files:
        place(rdir / f, out / f)
    if model == "qwen3tts":
        prune_qwen_epochs(job)
    voice_id = re.sub(r"[^A-Za-z0-9_-]", "", args.get("voice_id") or "")
    result = {"ok": True, "model": model, "files": {}}
    if voice_id:
        try:
            base = ensure_lora_base()
            dst = base / voice_id
            if dst.is_symlink() or dst.resolve().parent != base.resolve():
                raise RuntimeError("音色目录存在非法符号链接或路径逃逸")
            if not dst.exists():
                dst.mkdir(mode=0o700, exist_ok=True)
            my_uid = os.getuid() if hasattr(os, "getuid") else None
            if dst.is_symlink() or not dst.is_dir() or (my_uid is not None and dst.lstat().st_uid != my_uid):
                raise RuntimeError("音色目录属主或类型异常")
            if os.name == "posix":
                os.chmod(dst, 0o700)
            for f in files:
                place(out / f, dst / f)
        except RuntimeError as exc:
            fail(str(exc))
        port = int(args.get("port") or 8090)
        text = (args.get("sample_text") or "你好，这是训练完成后的专属音色，听听看像不像。")[:200]
        try:
            req = urllib.request.Request(f"http://127.0.0.1:{port}/v1/audio/speech",
                                         data=json.dumps({"input": text, "response_format": "wav", "lora_id": voice_id}).encode(),
                                         headers={"Content-Type": "application/json"})
            with urllib.request.urlopen(req, timeout=600) as response:
                save_sample(response, out)
            files.append("sample.wav")
        except Exception as e:
            detail = ""
            if hasattr(e, "read"):
                try:
                    detail = e.read(200).decode(errors="ignore")
                except Exception:
                    pass
            result["sample_error"] = (str(e) + " " + detail)[:300]
    for name in sorted(files):
        f = out / name
        h = hashlib.sha256()
        with open(f, "rb") as fh:
            for chunk in iter(lambda: fh.read(8 << 20), b""):
                h.update(chunk)
        result["files"][f.name] = {"size": f.stat().st_size, "sha256": h.hexdigest()}
    drive = args.get("drive_dir")
    if drive:
        root = Path("/content/drive/MyDrive")
        if not root.is_dir():
            result["drive_error"] = "谷歌云盘未挂载"
        else:
            try:
                name = drive_folder_name(drive)
                dst = root / "星穹训练" / name
                if (root / "星穹训练").is_symlink() or dst.is_symlink():
                    raise ValueError("云盘目录不能是符号链接")
                dst.mkdir(parents=True, exist_ok=True)
                for f in files:
                    shutil.copy2(out / f, dst / f)
                (dst / "说明.txt").write_text(f"训练模型：{model}\n说话人名（仅 Qwen3-TTS）：{QWEN_SPEAKER}\n", encoding="utf-8")
                if args.get("drive_dataset"):
                    shutil.copytree(job / "clips", dst / "clips", dirs_exist_ok=True)
                    shutil.copy2(job / "train_manifest.jsonl", dst / "train_manifest.jsonl")
                result["drive_path"] = "我的云端硬盘/星穹训练/" + name
            except Exception as e:
                result["drive_error"] = str(e)[:200]
    emit(result)


# ---------------- 停止与清理 ----------------


def stop_training(job):
    marker = job / "stop_requested"
    pid = proc_alive(job)
    ticket = read_json(marker, {})
    if pid and not ticket:
        # 老版本的运行器也把任务目录写在命令行，并以自己的 PID 创建独立会话。
        members = live_group(pid)
        born = members.get(str(pid))
        if born is not None and proc_alive(job) == pid and group_member(pid, pid) == born:
            ticket = {"group": pid, "members": members, "boot": Path("/proc/sys/kernel/random/boot_id").read_text()}
            write_stop_ticket(job, ticket)
    if ticket:
        if not stop_ticket_group(ticket, lambda t: write_stop_ticket(job, t), term_delay=0.15, term_rounds=80):
            fail("显卡上的训练进程仍在运行，请稍后重试")
        write_stop_ticket(job, {})
    if proc_alive(job):
        fail("原训练仍在运行，无法核实停止结果")


def legacy_prep_idle(job, proc=Path("/proc")):
    """缺失令牌时只核对该任务，不触发停止，也不创建任务目录。"""
    if job.is_symlink() or not proc.is_dir():
        return False
    if job.exists():
        for marker in job.iterdir():
            if re.fullmatch(r"\.prep-[A-Za-z0-9-]+\.json", marker.name):
                if marker.is_symlink() or stop_members(json.loads(marker.read_text())):
                    return False
    for entry in proc.iterdir():
        if not entry.name.isdigit():
            continue
        try:
            argv = (entry / "cmdline").read_bytes().split(b"\0")
        except (FileNotFoundError, ProcessLookupError, PermissionError, OSError):
            continue
        if os.fsencode(job) in argv and (b"prep" in argv or b"stage" in argv):
            return False
    return True


def cmd_cancel(job, args):
    if args and args.get("stage"):
        stop_stage(job, args["stage"], args.get("token", ""))
        emit({"ok": True, "stopped": True}); return
    while True:
        stop_training(job)
        with train_lock(job):
            if proc_alive(job):
                continue
            marker, exit_file, meta_file = job / "stop_requested", job / "exit_code", job / "train_meta.json"
            code = exit_file.read_text().strip() if exit_file.is_file() else ""
            completed = code == "0"
            if not marker.is_file() and not code and not meta_file.is_file():
                (job / ".train.cancel").touch()
                write_stop_ticket(job, {})
                emit({"ok": True, "stopped": True, "already_idle": True, "idle": True, "state": "idle"}); return
            if marker.is_file() and not completed:
                if (job / ".train.cancel").exists() and not code and not meta_file.is_file():
                    emit({"ok": True, "stopped": True, "already_idle": True, "idle": True, "state": "idle"}); return
                emit({"ok": True, "stopped": True}); return
            emit({"ok": True, "stopped": False, "state": "done" if completed else "failed"}); return

def cmd_cleanup(job, args):
    stop_training(job); shutil.rmtree(job); emit({"ok": True})

def main():
    if len(sys.argv) < 3:
        fail("参数不足")
    cmd, job = sys.argv[1], Path(sys.argv[2])
    if not re.fullmatch(r"/content/nexus_train/train-[a-z0-9]{6,32}", str(job)):
        fail("任务目录不合法")
    try:
        args = json.loads(sys.argv[3]) if len(sys.argv) > 3 and sys.argv[3] else {}
        if cmd == "cancel" and args and args.get("verify_idle"):
            emit({"ok": True, "idle": legacy_prep_idle(job)}); return
        job.mkdir(parents=True, exist_ok=True)
        if cmd == "stage":
            run_stage(job, args["stage"], args["token"], sys.argv[4]); return
        fn = {"prep": cmd_prep, "train": cmd_train, "status": cmd_status, "export": cmd_export,
              "cancel": cmd_cancel, "cleanup": cmd_cleanup}.get(cmd)
        if fn is None:
            fail("未知子命令")
        fn(job, args)
    except SystemExit:
        raise
    except Exception as e:
        fail(f"{type(e).__name__}: {str(e)[:400]}")

if __name__ == "__main__":
    main()
