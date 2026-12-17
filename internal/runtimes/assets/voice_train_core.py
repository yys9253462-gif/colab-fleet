"""星穹算力台：专属音色训练节点脚本（整理录音、训练、导出、谷歌云盘保存）。

支持三种官方训练方式：
- voxcpm2  ：OpenBMB VoxCPM2 官方 LoRA（Apache-2.0）
- omnivoice：k2-fsa OmniVoice 官方 LoRA（代码 Apache-2.0，权重 CC-BY-NC）
- qwen3tts ：Qwen3-TTS 官方单说话人微调（基于 1.7B-Base，Apache-2.0）

用法: python voice_train.py <prep|train|status|export|cancel|cleanup> <任务目录> [JSON 参数]
每个子命令最后输出一行 __NEXUS_TRAIN__{json}，供控制面解析。训练代码固定到已验证的官方提交。
"""
import contextlib, errno, json, math, os, re, shlex, shutil, signal, subprocess, sys, tempfile, time
from pathlib import Path

MARK = "__NEXUS_TRAIN__"

def _default_mm_cache(env=None, uid=None):
    """返回当前用户隔离的多模态模型缓存目录，与 mm_downloader.py 保持一致。"""
    src = os.environ if env is None else env
    h = (src.get("HOME") or "").strip()
    h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if h_norm:
        hp = Path(h_norm)
        if hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not any(os.path.islink(str(p)) for p in (hp, *hp.parents)) and os.path.isdir(h_norm):
            return hp / ".cache" / "colab-nexus" / "mm_models"
    u = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else 0)
    if uid is not None or os.name == "posix":
        return Path(f"/tmp/colab-nexus-mm-models-{u}")
    return Path(tempfile.gettempdir()) / f"colab-nexus-mm-models-{u}"


CACHE = Path(os.environ.get("NEXUS_MM_CACHE_DIR") or str(_default_mm_cache()))
def _default_lora_cache(env=None, uid=None):
    """返回当前用户私有音色目录（与控制面 node_access.go 保持完全一致）。"""
    src = os.environ if env is None else env
    h = src.get("HOME") or ""
    h_norm = h.rstrip("/")
    if Path(h_norm).is_absolute() and ".." not in Path(h_norm).parts and not h_norm.startswith("//") and Path(h_norm) not in (Path("/"), Path("/tmp")) and not any(os.path.islink(str(p)) for p in (Path(h_norm), *Path(h_norm).parents)) and os.path.isdir(h_norm):
        return Path(h_norm) / ".cache" / "colab-nexus" / "voice_loras"
    u = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else 0)
    return Path(f"/tmp/colab-nexus-voice-loras-{u}")


def resolve_lora_cache(env=None, create=False, uid=None):
    """解析并逐级校验私有音色目录的非符号链接与属主权限（与控制面 node_access.go 一致）。"""
    src = os.environ if env is None else env
    h = src.get("HOME") or ""
    h_norm = h.rstrip("/")
    my_uid = os.getuid() if (uid is None and hasattr(os, "getuid")) else uid
    use_home = Path(h_norm).is_absolute() and ".." not in Path(h_norm).parts and not h_norm.startswith("//") and Path(h_norm) not in (Path("/"), Path("/tmp")) and not any(os.path.islink(str(p)) for p in (Path(h_norm), *Path(h_norm).parents)) and os.path.isdir(h_norm)
    if use_home:
        hp = Path(h_norm)
        chain = [hp / ".cache", hp / ".cache" / "colab-nexus", hp / ".cache" / "colab-nexus" / "voice_loras"]
        base = chain[-1]
    else:
        u = my_uid if my_uid is not None else 0
        base = Path(f"/tmp/colab-nexus-voice-loras-{u}")
        chain = [base]
    for d in chain:
        if d.is_symlink():
            raise RuntimeError(f"音色缓存目录存在非法符号链接: {d}")
        if create and not d.exists():
            d.mkdir(mode=0o700, exist_ok=True)
        if d.exists():
            if d.is_symlink() or not d.is_dir() or (my_uid is not None and d.lstat().st_uid != my_uid):
                raise RuntimeError(f"音色缓存目录属主或类型异常: {d}")
    if create and base.exists() and os.name == "posix":
        os.chmod(base, 0o700)
    return base


_DEFAULT_LORA_CACHE = _default_lora_cache()
LORA_CACHE = _DEFAULT_LORA_CACHE
SRC_ROOT = Path("/content/nexus_train")
SR = 24000
EMOJI_RE = re.compile("[\U0001F000-\U0001FAFF☀-➿️]")

REPOS = {
    "voxcpm2": ("https://github.com/OpenBMB/VoxCPM.git", "300e4260b509066151d623dc9c0aa922cf82232b", "_voxcpm_src"),
    "omnivoice": ("https://github.com/k2-fsa/OmniVoice.git", "4d5ed0f0621507e8aebd4560bde316549e85c553", "_omnivoice_src"),
    "qwen3tts": ("https://github.com/QwenLM/Qwen3-TTS.git", "022e286b98fbec7e1e916cb940cdf532cd9f488e", "_qwen3tts_src"),
}
# 训练结果中真正需要保存的文件（第一个为主权重文件）
RESULT_FILES = {
    "voxcpm2": ["lora_weights.safetensors", "lora_config.json"],
    "omnivoice": ["adapter_model.safetensors", "adapter_config.json"],
    "qwen3tts": ["model.safetensors", "config.json"],
}
MIN_FREE_GB = {"voxcpm2": 13, "omnivoice": 10, "qwen3tts": 24}
QWEN_SPEAKER = "nexus_voice"
QWEN_BASE = "Qwen/Qwen3-TTS-12Hz-1.7B-Base"
QWEN_TOKENIZER = "Qwen/Qwen3-TTS-Tokenizer-12Hz"
LANG_NAMES = {"zh": "zh", "yue": "yue", "en": "en", "ja": "ja", "ko": "ko"}


def emit(obj):
    print(MARK + json.dumps(obj, ensure_ascii=False), flush=True)


def fail(msg):
    emit({"ok": False, "error": msg})
    sys.exit(0)


def read_json(p, default=None):
    try:
        return json.loads(Path(p).read_text(encoding="utf-8"))
    except Exception:
        return default


# ---------------- 整理录音 ----------------


def split_segments(y, min_sec=3.0, max_sec=10.0):
    import librosa

    intervals = librosa.effects.split(y, top_db=35, frame_length=2048, hop_length=512)
    pieces = []
    for s, e in intervals:
        while (e - s) / SR > max_sec + 2:
            pieces.append([s, s + int(max_sec * SR)])
            s += int(max_sec * SR)
        pieces.append([s, e])
    segs, cur = [], None
    for s, e in pieces:
        if cur is None:
            cur = [s, e]
            continue
        gap = (s - cur[1]) / SR
        if (e - cur[0]) / SR <= max_sec and gap <= 1.0 and (cur[1] - cur[0]) / SR < min_sec:
            cur[1] = e
        elif (e - cur[0]) / SR <= max_sec and gap <= 0.5:
            cur[1] = e
        else:
            segs.append(cur)
            cur = [s, e]
    if cur is not None:
        segs.append(cur)
    pad = int(0.15 * SR)
    return [(max(0, s - pad), min(len(y), e + pad)) for s, e in segs if (e - s) / SR >= 1.5]


def cmd_prep(job, args):
    import librosa
    import numpy as np
    import soundfile as sf

    src = job / "source.wav"
    if not src.is_file():
        fail("找不到上传的录音")
    y, _ = librosa.load(str(src), sr=SR, mono=True)
    y = np.asarray(y, dtype="float32")
    total = len(y) / SR
    if total < 60:
        fail(f"录音只有 {total:.0f} 秒，训练至少需要 1 分钟，建议 5～10 分钟")
    peak = float(np.max(np.abs(y))) if len(y) else 0.0
    if peak > 0:
        y = y * min(1.0, 0.95 / peak)
    segs = split_segments(y)
    if len(segs) < 10:
        fail("切出的有效句子太少，请确认录音里有清晰的人声且没有长时间背景音乐")
    clips = job / "clips"
    shutil.rmtree(clips, ignore_errors=True)
    clips.mkdir(parents=True)
    paths = []
    for i, (s, e) in enumerate(segs):
        p = clips / f"{i:04d}.wav"
        sf.write(str(p), y[s:e], SR, subtype="PCM_16")
        paths.append(p)
    from funasr import AutoModel
    from funasr.utils.postprocess_utils import rich_transcription_postprocess

    # 走 HuggingFace（Colab 在海外，ModelScope 下载极慢）
    asr = AutoModel(model="FunAudioLLM/SenseVoiceSmall", hub="hf", device="cuda:0", disable_update=True, disable_pbar=True, log_level="ERROR")
    lang = (args.get("language") or "auto").strip() or "auto"
    texts = []
    for i in range(0, len(paths), 16):
        batch = [str(p) for p in paths[i : i + 16]]
        for r in asr.generate(input=batch, language=lang, use_itn=True, batch_size=len(batch)):
            texts.append(EMOJI_RE.sub("", rich_transcription_postprocess(r.get("text", ""))).strip())
    items = [{"idx": i, "start": round(s / SR, 2), "end": round(e / SR, 2), "text": t} for i, ((s, e), t) in enumerate(zip(segs, texts))]
    (job / "segments.json").write_text(json.dumps(items, ensure_ascii=False), encoding="utf-8")
    emit({"ok": True, "total_sec": round(total, 1), "segments": items})


# ---------------- 训练 ----------------


def ensure_repo(model):
    url, commit, name = REPOS[model]
    repo = SRC_ROOT / name
    marker = repo / ".nexus_commit"
    if marker.is_file() and marker.read_text().strip() == commit:
        return repo
    tmp = repo.with_name(repo.name + ".tmp")
    shutil.rmtree(tmp, ignore_errors=True)
    tmp.mkdir(parents=True)
    run = lambda *a: subprocess.run(list(a), cwd=tmp, check=True, capture_output=True, text=True, timeout=600)
    run("git", "init", "-q")
    run("git", "remote", "add", "origin", url)
    run("git", "fetch", "-q", "--depth", "1", "origin", commit)
    run("git", "checkout", "-q", "FETCH_HEAD")
    (tmp / ".nexus_commit").write_text(commit)
    shutil.rmtree(repo, ignore_errors=True)
    tmp.rename(repo)
    return repo


def find_model_dir(*names):
    my_uid = os.getuid() if hasattr(os, "getuid") else None
    roots = [CACHE]
    if not (os.environ.get("NEXUS_MM_CACHE_DIR") or "").strip():
        legacy = Path("/tmp/nexus_mm_models")
        if legacy != CACHE and legacy.is_dir() and not legacy.is_symlink():
            if my_uid is None or (legacy.lstat().st_uid == my_uid and (legacy.lstat().st_mode & 0o022) == 0):
                roots.append(legacy)
    for root in roots:
        for n in names:
            p = root / n
            if not p.is_symlink() and p.is_dir() and any(p.glob("*.safetensors")):
                if my_uid is None or p.lstat().st_uid == my_uid:
                    return p
    return None


def resolve_job_audio(job, raw_audio):
    """严格校验清单音频相对路径：禁止绝对路径、路径穿越、软链逃逸，确保解析后严格落于任务目录内。"""
    if not isinstance(raw_audio, str):
        fail("训练清单包含非法音频路径类型")
    rel = raw_audio.strip()
    if not rel or "\x00" in rel or rel.startswith(("/", "\\")):
        fail("训练清单包含越界或非法的音频路径")
    rel_p = Path(rel)
    if rel_p.is_absolute() or ".." in rel_p.parts:
        fail("训练清单包含越界或非法的音频路径")
    job_real = Path(job).resolve()
    cur = Path(job)
    for part in rel_p.parts:
        cur = cur / part
        if cur.is_symlink():
            fail("训练清单音频路径包含非法符号链接")
    cand_real = cur.resolve()
    try:
        inside = os.path.commonpath([str(job_real), str(cand_real)]) == str(job_real)
    except ValueError:
        inside = False
    if not inside or cand_real == job_real:
        fail("训练清单包含越界或非法的音频路径")
    return cand_real


def parse_learning_rate(args, default, lo=1e-7, hi=1.0):
    """严格校验学习率为合理区间内的有限正数，阻断 NaN/Inf/非正/布尔值写入配置与命令。"""
    raw = args.get("learning_rate") if isinstance(args, dict) else None
    if raw is None or (isinstance(raw, str) and not raw.strip()):
        return float(default)
    if isinstance(raw, bool):
        fail("学习率必须是合理区间内的有限正数")
    try:
        val = float(raw)
    except (TypeError, ValueError):
        fail("学习率必须是合理区间内的有限正数")
    if not math.isfinite(val) or val < lo or val > hi:
        fail("学习率必须是合理区间内的有限正数")
    return val


def proc_alive(job):
    try:
        pid = int((job / "train.pid").read_text().strip())
        argv = Path(f"/proc/{pid}/cmdline").read_bytes().decode(errors="replace").split("\0")
        runner = str(job / "runner.sh")
        quoted_runner = shlex.quote(runner)
        owns = "nexus_train_job" in argv and (
            runner in argv
            or any(
                f"bash {quoted_runner} nexus_train_job" in arg
                or f'bash "{runner}" nexus_train_job' in arg
                for arg in argv
            )
        )
        return pid if owns and group_member(pid, pid) is not None else 0
    except Exception:
        return 0


def group_member(pid, group):
    """返回独立训练会话中活进程的启动时刻，排除僵尸及已复用的进程号。"""
    try:
        fields = Path(f"/proc/{pid}/stat").read_bytes().rsplit(b")", 1)[1].split()
        if fields[0] != b"Z" and int(fields[2]) == group and int(fields[3]) == group:
            return int(fields[19])
    except (FileNotFoundError, ProcessLookupError, PermissionError):
        pass
    return None


def live_group(group):
    members = {}
    for entry in Path("/proc").iterdir():
        if entry.name.isdigit():
            born = group_member(entry.name, group)
            if born is not None:
                members[entry.name] = born
    return members


def stop_members(ticket, allow_relay=False):
    if not ticket or ticket["boot"] != Path("/proc/sys/kernel/random/boot_id").read_text():
        return {}
    members = live_group(ticket["group"])
    if not members:
        return {}
    known = ticket.get("members") or {}
    if any(known.get(pid) == born for pid, born in members.items()):
        return members
    if allow_relay:
        borns = [b for b in known.values() if isinstance(b, int)]
        if borns and all(born >= min(borns) for born in members.values()):
            return members
    raise RuntimeError("无法核实当前进程组是否仍属于原训练任务")


def write_json_atomic(path, obj):
    p = Path(path)
    tmp = p.with_name(f".{p.name}.{os.getpid()}.tmp")
    tmp.write_text(json.dumps(obj))
    tmp.replace(p)


def write_stop_ticket(job, ticket):
    write_json_atomic(job / "stop_requested", ticket)


def stop_ticket_group(ticket, persist_fn, term_delay=0.1, term_rounds=20):
    """核实归属后向同独立会话进程组依次发 TERM/KILL，轮询中累积合并接力子进程并原子落盘。"""
    if not stop_members(ticket, allow_relay=False):
        return True
    for sig, delay, rounds in ((signal.SIGTERM, term_delay, term_rounds), (signal.SIGKILL, 0.1, 20)):
        members = stop_members(ticket, allow_relay=True)
        if not members:
            return True
        merged = {**(ticket.get("members") or {}), **members}
        if merged != ticket.get("members"):
            ticket["members"] = merged
            persist_fn(ticket)
        signal_members(ticket["group"], members, sig)
        sent = dict(members)
        for _ in range(rounds):
            members = stop_members(ticket, allow_relay=True)
            if not members:
                return True
            merged = {**ticket["members"], **members}
            if merged != ticket["members"]:
                ticket["members"] = merged
                persist_fn(ticket)
            fresh = {p: b for p, b in members.items() if sent.get(p) != b}
            if fresh:
                signal_members(ticket["group"], fresh, sig)
                sent.update(fresh)
            time.sleep(delay)
    return not stop_members(ticket, allow_relay=True)


def signal_members(group, members, sig):
    for pid, born in members.items():
        try:
            if hasattr(os, "pidfd_open") and hasattr(signal, "pidfd_send_signal"):
                try:
                    fd = os.pidfd_open(int(pid))
                    try:
                        if group_member(pid, group) == born:
                            signal.pidfd_send_signal(fd, sig)
                    finally:
                        os.close(fd)
                    continue
                except OSError as e:
                    if e.errno not in (errno.ENOSYS, errno.ENODEV, errno.ENOTSUP):
                        raise
            # 旧内核/解释器逐个向已核对会话、进程组和启动时刻的成员发信号。
            if group_member(pid, group) == born:
                os.kill(int(pid), sig)
        except ProcessLookupError:
            pass


def stop_stage(job, stage, token):
    import fcntl
    if stage not in ("prep", "export") or not re.fullmatch("[a-zA-Z0-9-]{1,64}", token):
        fail("无法核对原任务的阶段标识")
    prefix = job / f".{stage}-{token}"
    with open(str(prefix) + ".lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        Path(str(prefix) + ".cancel").touch()
        marker = Path(str(prefix) + ".json")
        if not marker.exists():
            return
        ticket = json.loads(marker.read_text())
        if not stop_ticket_group(ticket, lambda t: write_json_atomic(marker, t), term_delay=0.1, term_rounds=20):
            fail("仍有准备或导出进程未停止，请稍后重试")
        marker.unlink(missing_ok=True)


def run_stage(job, stage, token, script):
    "准备依赖和执行脚本共用一个独立会话，登记前不允许子进程启动。"
    import fcntl
    if stage not in ("prep", "export") or not re.fullmatch("[a-zA-Z0-9-]{1,64}", token):
        fail("阶段参数无效")
    prefix = job / f".{stage}-{token}"
    with open(str(prefix) + ".lock", "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if Path(str(prefix) + ".cancel").exists():
            fail("该任务已取消")
        marker = Path(str(prefix) + ".json")
        if marker.exists() and stop_members(json.loads(marker.read_text())):
            fail("该阶段仍在运行")
        child = subprocess.Popen(["bash", "-c", "read -r ready || exit 1\n" + script],
                                 start_new_session=True, stdin=subprocess.PIPE)
        try:
            ticket = {"group": child.pid, "members": live_group(child.pid),
                      "boot": Path("/proc/sys/kernel/random/boot_id").read_text()}
            if not ticket["members"]:
                fail("无法核实准备或导出进程")
            write_json_atomic(marker, ticket)
            child.stdin.write(b"go\n")
        finally:
            child.stdin.close()
    sys.exit(child.wait())


def pip_ensure(pkg, module):
    try:
        __import__(module)
        return
    except Exception:
        pass
    uv = shutil.which("uv")
    cmd = [uv, "pip", "install", "-q", "--python", sys.executable, pkg] if uv else [sys.executable, "-m", "pip", "install", "-q", pkg]
    subprocess.run(cmd, check=True, capture_output=True, text=True, timeout=900)


def load_manifest(job):
    rows = [json.loads(l) for l in (job / "train_manifest.jsonl").read_text(encoding="utf-8").splitlines() if l.strip()]
    if len(rows) < 10:
        fail("可用句子少于 10 条，无法训练")
    return rows


@contextlib.contextmanager
def train_lock(job):
    """对训练启动与取消路径加排他文件锁，阻断依赖安装窗口的取消屏障竞态。"""
    try:
        import fcntl
    except ImportError:
        yield
        return
    with open(str(job / ".train.lock"), "a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        try:
            yield
        finally:
            fcntl.flock(lock, fcntl.LOCK_UN)


def train_cancelled(job):
    return (job / ".train.cancel").exists() or (job / "stop_requested").exists()


def write_runner(job, script_lines):
    # 第一行注释带上任务标记，供 proc_alive 识别训练进程；持锁校验取消屏障，绝不抹除 stop_requested。
    with train_lock(job):
        if train_cancelled(job):
            fail("该训练任务已取消")
        body = "# nexus_train_job\nset -e -o pipefail\n" + "\n".join(script_lines) + "\n"
        (job / "runner.sh").write_text(body, encoding="utf-8")
        for f in ("train.log", "exit_code"):
            (job / f).unlink(missing_ok=True)
        runner_sh = shlex.quote(str(job / "runner.sh"))
        train_log = shlex.quote(str(job / "train.log"))
        exit_code = shlex.quote(str(job / "exit_code"))
        runner = f"bash {runner_sh} nexus_train_job > {train_log} 2>&1; echo $? > {exit_code}"
        p = subprocess.Popen(["bash", "-c", runner, "nexus_train_job"], start_new_session=True,
                             stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        (job / "train.pid").write_text(str(p.pid))
