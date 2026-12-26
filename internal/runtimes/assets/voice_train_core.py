"""星穹算力台：专属音色训练节点脚本（整理录音、训练、导出、谷歌云盘保存）。

支持三种官方训练方式：voxcpm2（OpenBMB LoRA）、omnivoice（k2-fsa LoRA）、qwen3tts（Qwen3-TTS 1.7B-Base 微调）。
用法: python voice_train.py <prep|train|status|export|cancel|cleanup> <任务目录> [JSON 参数]
每个子命令最后输出一行 __NEXUS_TRAIN__{json}，供控制面解析。训练代码固定到已验证的官方提交。
"""
import contextlib, errno, json, math, os, re, shlex, shutil, signal, stat, subprocess, sys, tempfile, time
from pathlib import Path, PurePath

MARK, DL_LOCK_NAME = "__NEXUS_TRAIN__", ".nexus_download.lock"

def _is_safe_home_dir(h_norm, my_uid, check_owner=True):
    if not h_norm:
        return False
    hp = Path(h_norm)
    if not hp.is_absolute() or ".." in hp.parts or h_norm.startswith("//") or hp in (Path("/"), Path("/tmp")) or any(os.path.islink(str(p)) for p in (hp, *hp.parents)) or not os.path.isdir(h_norm):
        return False
    if check_owner and my_uid is not None:
        try:
            return os.lstat(h_norm).st_uid == my_uid
        except OSError:
            return False
    return True

def _default_mm_cache(env=None, uid=None):
    """返回当前用户隔离的多模态模型缓存目录，与 mm_downloader.py 保持一致。"""
    src, my_uid = (os.environ if env is None else env), (uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None))
    h = (src.get("HOME") or "").strip()
    h_norm = h.rstrip("/\\") if len(h) > 1 else h
    if _is_safe_home_dir(h_norm, my_uid, check_owner=(uid is None)):
        return Path(h_norm) / ".cache" / "colab-nexus" / "mm_models"
    u = my_uid if my_uid is not None else 0
    return Path(f"/tmp/colab-nexus-mm-models-{u}") if (uid is not None or os.name == "posix") else Path(tempfile.gettempdir()) / f"colab-nexus-mm-models-{u}"

def ensure_safe_mm_cache(raw_path=None, my_uid=None, create=False):
    """全链校验多模态模型缓存目录（NEXUS_MM_CACHE_DIR）非软链、属主一致且无组/他人写权限。"""
    target = CACHE if raw_path is None else raw_path
    is_pure_only = isinstance(target, PurePath) and not isinstance(target, Path)
    raw = str(target or "").strip()
    if not raw:
        raise ValueError("模型缓存根目录为空")
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw
    root_pure = target if is_pure_only else Path(norm)
    if not root_pure.is_absolute() or ".." in root_pure.parts or norm.startswith("//") or str(root_pure) in ("/", "/tmp"):
        raise ValueError("模型缓存根目录路径非法")
    if is_pure_only:
        return target
    root, uid = Path(norm), (my_uid if my_uid is not None else (os.getuid() if hasattr(os, "getuid") else None))
    chain = list(reversed((root, *root.parents)))
    for anc in chain:
        if anc.is_symlink():
            raise ValueError(f"模型缓存目录链路存在非法符号链接: {anc}")
        if anc != root and anc.exists() and uid is not None and (anc.lstat().st_mode & 0o1000) == 0 and (anc.lstat().st_mode & 0o002) != 0:
            raise ValueError(f"模型缓存父目录允许他人写入: {anc}")
    if create:
        for d in (p for p in chain if not p.exists()):
            if d.is_symlink():
                raise ValueError(f"模型缓存目录存在非法符号链接: {d}")
            d.mkdir(mode=0o700, exist_ok=True)
            if os.name == "posix":
                os.chmod(d, 0o700)
    if root.exists():
        if root.is_symlink() or not root.is_dir():
            raise ValueError("模型缓存根目录非合法目录")
        if uid is not None and (root.lstat().st_uid != uid or (root.lstat().st_mode & 0o022) != 0):
            raise ValueError("模型缓存根目录属主或写权限异常，已安全拦截")
    return root

CACHE = Path(os.environ.get("NEXUS_MM_CACHE_DIR") or str(_default_mm_cache()))

def _default_lora_cache(env=None, uid=None):
    """返回当前用户私有音色目录（与控制面 node_access.go 保持完全一致；函数内自洽以支持单函数隔离测试）。"""
    src, my_uid = (os.environ if env is None else env), (uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None))
    h_norm = (src.get("HOME") or "").rstrip("/")
    hp = Path(h_norm) if h_norm else None
    if hp is not None and hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not any(os.path.islink(str(p)) for p in (hp, *hp.parents)) and os.path.isdir(h_norm):
        if uid is not None or my_uid is None or os.lstat(h_norm).st_uid == my_uid:
            return hp / ".cache" / "colab-nexus" / "voice_loras"
    return Path(f"/tmp/colab-nexus-voice-loras-{my_uid if my_uid is not None else 0}")

def resolve_lora_cache(env=None, create=False, uid=None):
    """解析并逐级校验私有音色目录的非符号链接与属主权限（与控制面 node_access.go 一致）。"""
    src, my_uid = (os.environ if env is None else env), (os.getuid() if (uid is None and hasattr(os, "getuid")) else uid)
    h_norm = (src.get("HOME") or "").rstrip("/")
    chain = [Path(h_norm) / ".cache", Path(h_norm) / ".cache" / "colab-nexus", Path(h_norm) / ".cache" / "colab-nexus" / "voice_loras"] if _is_safe_home_dir(h_norm, my_uid, check_owner=(uid is None)) else [Path(f"/tmp/colab-nexus-voice-loras-{my_uid if my_uid is not None else 0}")]
    for d in chain:
        if d.is_symlink():
            raise RuntimeError(f"音色缓存目录存在非法符号链接: {d}")
        if create and not d.exists():
            d.mkdir(mode=0o700, exist_ok=True)
        if d.exists() and (d.is_symlink() or not d.is_dir() or (my_uid is not None and d.lstat().st_uid != my_uid)):
            raise RuntimeError(f"音色缓存目录属主或类型异常: {d}")
    if create and chain[-1].exists() and os.name == "posix":
        os.chmod(chain[-1], 0o700)
    return chain[-1]

def _open_lock_nofollow(lock_path):
    """以 O_NOFOLLOW + 0600 原子打开排他锁文件并校验普通文件与属主，阻断共享主机软链截断。"""
    uid = os.getuid() if hasattr(os, "getuid") else None
    fd = os.open(str(lock_path), os.O_CREAT | os.O_RDWR | getattr(os, "O_NOFOLLOW", 0), 0o600)
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or (uid is not None and (st.st_uid != uid or (st.st_mode & 0o022) != 0)):
            raise RuntimeError(f"锁文件类型、属主或权限异常: {lock_path}")
        return os.fdopen(fd, "a+")
    except BaseException:
        os.close(fd); raise

def _is_safe_train_root_candidate(cand, my_uid):
    raw = str(cand or "").strip()
    norm = raw.rstrip("/\\") if len(raw) > 1 else raw
    p = PurePath(norm) if norm else None
    if p is None or not p.is_absolute() or ".." in p.parts or norm.startswith("//") or norm in ("/", "/tmp") or any(os.path.islink(str(a)) for a in (p, *p.parents)):
        return False
    if os.path.exists(norm):
        if not os.path.isdir(norm): return False
        if my_uid is not None:
            st = os.lstat(norm)
            if st.st_uid != my_uid or (st.st_mode & 0o022) != 0: return False
        return os.access(norm, os.W_OK)
    par = str(p.parent)
    return os.path.isdir(par) and not os.path.islink(par) and os.access(par, os.W_OK)

def _resolve_train_root(env=None, uid=None):
    """优先使用合法 NEXUS_TRAIN_ROOT 或可写的 /content/nexus_train，非 root 自有主机无权写 /content 时自动回退 $HOME/.cache/colab-nexus/train。"""
    src, my_uid = (os.environ if env is None else env), (uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None))
    custom = (src.get("NEXUS_TRAIN_ROOT") or "").strip().rstrip("/")
    if custom and _is_safe_train_root_candidate(custom, my_uid): return Path(custom)
    if _is_safe_train_root_candidate("/content/nexus_train", my_uid): return Path("/content/nexus_train")
    h_norm = (src.get("HOME") or "").strip().rstrip("/")
    if _is_safe_home_dir(h_norm, my_uid, check_owner=(uid is None)): return Path(h_norm) / ".cache" / "colab-nexus" / "train"
    return Path(f"/tmp/colab-nexus-train-{my_uid if my_uid is not None else 0}")

_DEFAULT_LORA_CACHE = _default_lora_cache()
LORA_CACHE, SRC_ROOT, SR = _DEFAULT_LORA_CACHE, _resolve_train_root(), 24000
EMOJI_RE = re.compile("[\U0001F000-\U0001FAFF☀-➿️]")
REPOS = {
    "voxcpm2": ("https://github.com/OpenBMB/VoxCPM.git", "300e4260b509066151d623dc9c0aa922cf82232b", "_voxcpm_src"),
    "omnivoice": ("https://github.com/k2-fsa/OmniVoice.git", "4d5ed0f0621507e8aebd4560bde316549e85c553", "_omnivoice_src"),
    "qwen3tts": ("https://github.com/QwenLM/Qwen3-TTS.git", "022e286b98fbec7e1e916cb940cdf532cd9f488e", "_qwen3tts_src"),
}
RESULT_FILES = {
    "voxcpm2": ["lora_weights.safetensors", "lora_config.json"],
    "omnivoice": ["adapter_model.safetensors", "adapter_config.json"],
    "qwen3tts": ["model.safetensors", "config.json"],
}
MIN_FREE_GB = {"voxcpm2": 13, "omnivoice": 10, "qwen3tts": 24}
QWEN_SPEAKER, QWEN_BASE, QWEN_TOKENIZER = "nexus_voice", "Qwen/Qwen3-TTS-12Hz-1.7B-Base", "Qwen/Qwen3-TTS-Tokenizer-12Hz"
LANG_NAMES = {"zh": "zh", "yue": "yue", "en": "en", "ja": "ja", "ko": "ko"}

def emit(obj):
    print(MARK + json.dumps(obj, ensure_ascii=False), flush=True)

def fail(msg):
    emit({"ok": False, "error": msg}); sys.exit(0)

def read_json(p, default=None):
    try:
        return json.loads(Path(p).read_text(encoding="utf-8"))
    except Exception:
        return default

def split_segments(y, min_sec=3.0, max_sec=10.0):
    import librosa
    pieces, segs, cur = [], [], None
    for s, e in librosa.effects.split(y, top_db=35, frame_length=2048, hop_length=512):
        while (e - s) / SR > max_sec + 2:
            pieces.append([s, s + int(max_sec * SR)]); s += int(max_sec * SR)
        pieces.append([s, e])
    for s, e in pieces:
        if cur is None:
            cur = [s, e]
        elif (e - cur[0]) / SR <= max_sec and (((s - cur[1]) / SR <= 1.0 and (cur[1] - cur[0]) / SR < min_sec) or (s - cur[1]) / SR <= 0.5):
            cur[1] = e
        else:
            segs.append(cur); cur = [s, e]
    if cur is not None:
        segs.append(cur)
    pad = int(0.15 * SR)
    return [(max(0, s - pad), min(len(y), e + pad)) for s, e in segs if (e - s) / SR >= 1.5]

def cmd_prep(job, args):
    import librosa, numpy as np, soundfile as sf, torch
    src = job / "source.wav"
    if src.is_symlink() or not src.is_file():
        fail("找不到上传的录音或录音路径为非法符号链接")
    y = np.asarray(librosa.load(str(src), sr=SR, mono=True)[0], dtype="float32")
    total = len(y) / SR
    if total < 60:
        fail(f"录音只有 {total:.0f} 秒，训练至少需要 1 分钟，建议 5～10 分钟")
    if total > 3600:
        fail(f"录音长达 {total / 60:.0f} 分钟，超出单次整理上限（60 分钟），请裁剪至 5～15 分钟")
    if len(y) and (peak := float(np.max(np.abs(y)))) > 0:
        y = y * min(1.0, 0.95 / peak)
    segs = split_segments(y)
    if len(segs) < 10:
        fail("切出的有效句子太少，请确认录音里有清晰的人声且没有长时间背景音乐")
    clips = job / "clips"
    shutil.rmtree(clips, ignore_errors=True); clips.mkdir(parents=True)
    paths = []
    for i, (s, e) in enumerate(segs):
        p = clips / f"{i:04d}.wav"
        sf.write(str(p), y[s:e], SR, subtype="PCM_16"); paths.append(p)
    from funasr import AutoModel
    from funasr.utils.postprocess_utils import rich_transcription_postprocess
    asr = AutoModel(model="FunAudioLLM/SenseVoiceSmall", hub="hf", device="cuda:0" if torch.cuda.is_available() else "cpu", disable_update=True, disable_pbar=True, log_level="ERROR")
    lang, texts = (args.get("language") or "auto").strip() or "auto", []
    for i in range(0, len(paths), 16):
        batch = [str(p) for p in paths[i : i + 16]]
        for r in asr.generate(input=batch, language=lang, use_itn=True, batch_size=len(batch)):
            texts.append(EMOJI_RE.sub("", rich_transcription_postprocess(r.get("text", ""))).strip())
    if len(texts) != len(segs):
        fail(f"语音识别返回条数（{len(texts)}）与切片数（{len(segs)}）不一致，请重试")
    items = [{"idx": i, "start": round(s / SR, 2), "end": round(e / SR, 2), "text": t} for i, ((s, e), t) in enumerate(zip(segs, texts))]
    (job / "segments.json").write_text(json.dumps(items, ensure_ascii=False), encoding="utf-8")
    emit({"ok": True, "total_sec": round(total, 1), "segments": items})

def ensure_repo(model):
    url, commit, name = REPOS[model]
    SRC_ROOT.mkdir(mode=0o700, parents=True, exist_ok=True)
    repo, marker = SRC_ROOT / name, SRC_ROOT / name / ".nexus_commit"
    try: import fcntl
    except ImportError: fcntl = None
    lock_fh = _open_lock_nofollow(SRC_ROOT / f".{name}.lock") if fcntl is not None else None
    try:
        if lock_fh is not None: fcntl.flock(lock_fh, fcntl.LOCK_EX)
        if marker.is_file() and marker.read_text().strip() == commit: return repo
        tmp, git_env = Path(tempfile.mkdtemp(prefix=f"{name}.tmp-", dir=str(SRC_ROOT))), {**os.environ, "GIT_TERMINAL_PROMPT": "0"}
        try:
            run = lambda *a: subprocess.run(list(a), cwd=tmp, env=git_env, check=True, capture_output=True, text=True, timeout=600)
            run("git", "init", "-q"); run("git", "remote", "add", "origin", url)
            run("git", "fetch", "-q", "--depth", "1", "origin", commit); run("git", "checkout", "-q", "FETCH_HEAD")
            (tmp / ".nexus_commit").write_text(commit)
            bak = None
            if repo.exists() or repo.is_symlink():
                bak = SRC_ROOT / f".{name}.bak-{os.getpid()}"; shutil.rmtree(bak, ignore_errors=True); repo.rename(bak)
            try: tmp.rename(repo)
            except BaseException:
                if bak is not None and bak.exists() and not repo.exists(): bak.rename(repo)
                raise
            if bak is not None: shutil.rmtree(bak, ignore_errors=True)
        except BaseException:
            shutil.rmtree(tmp, ignore_errors=True); raise
        return repo
    finally:
        if lock_fh is not None:
            try: fcntl.flock(lock_fh, fcntl.LOCK_UN)
            finally: lock_fh.close()

def find_model_dir(*names):
    my_uid, roots = (os.getuid() if hasattr(os, "getuid") else None), [CACHE]
    if not (os.environ.get("NEXUS_MM_CACHE_DIR") or "").strip():
        legacy = Path("/tmp/nexus_mm_models")
        if legacy != CACHE and legacy.is_dir() and not legacy.is_symlink() and (my_uid is None or (legacy.lstat().st_uid == my_uid and (legacy.lstat().st_mode & 0o022) == 0)):
            roots.append(legacy)
    for root in roots:
        for n in names:
            p = root / n
            if not p.is_symlink() and p.is_dir() and any(p.glob("*.safetensors")) and (my_uid is None or (p.lstat().st_uid == my_uid and (p.lstat().st_mode & 0o022) == 0)):
                return p
    return None

def resolve_job_audio(job, raw_audio):
    """严格校验清单音频相对路径：禁止绝对路径、路径穿越、软链逃逸，确保解析后严格落于任务目录内。"""
    if not isinstance(raw_audio, str): fail("训练清单包含非法音频路径类型")
    rel = raw_audio.strip(); rel_p = Path(rel)
    if not rel or "\x00" in rel or rel.startswith(("/", "\\")) or rel_p.is_absolute() or ".." in rel_p.parts:
        fail("训练清单包含越界或非法的音频路径")
    job_real, cur = Path(job).resolve(), Path(job)
    for part in rel_p.parts:
        cur = cur / part
        if cur.is_symlink(): fail("训练清单音频路径包含非法符号链接")
    cand_real = cur.resolve()
    try: inside = os.path.commonpath([str(job_real), str(cand_real)]) == str(job_real)
    except ValueError: inside = False
    if not inside or cand_real == job_real: fail("训练清单包含越界或非法的音频路径")
    return cand_real

def parse_learning_rate(args, default, lo=1e-7, hi=1.0):
    """严格校验学习率为合理区间内的有限正数，阻断 NaN/Inf/非正/布尔值写入配置与命令。"""
    raw = args.get("learning_rate") if isinstance(args, dict) else None
    if raw is None or (isinstance(raw, str) and not raw.strip()): return float(default)
    if isinstance(raw, bool): fail("学习率必须是合理区间内的有限正数")
    try: val = float(raw)
    except (TypeError, ValueError): fail("学习率必须是合理区间内的有限正数")
    if not math.isfinite(val) or val < lo or val > hi: fail("学习率必须是合理区间内的有限正数")
    return val

def proc_alive(job):
    try:
        pid = int((job / "train.pid").read_text().strip())
        argv = Path(f"/proc/{pid}/cmdline").read_bytes().decode(errors="replace").split("\0")
        runner, quoted_runner = str(job / "runner.sh"), shlex.quote(str(job / "runner.sh"))
        owns = "nexus_train_job" in argv and (runner in argv or any(f"bash {quoted_runner} nexus_train_job" in arg or f'bash "{runner}" nexus_train_job' in arg for arg in argv))
        return pid if owns and group_member(pid, pid) is not None else 0
    except Exception: return 0

def group_member(pid, group):
    """返回独立训练会话中活进程的启动时刻，排除僵尸/已死及截断 stat 行。"""
    with contextlib.suppress(FileNotFoundError, ProcessLookupError, PermissionError, IndexError, ValueError, OSError):
        fields = Path(f"/proc/{pid}/stat").read_bytes().rsplit(b")", 1)[1].split()
        if len(fields) > 19 and fields[0] not in (b"Z", b"X", b"x") and int(fields[2]) == group and int(fields[3]) == group:
            return int(fields[19])
    return None

def live_group(group):
    return {e.name: born for e in Path("/proc").iterdir() if e.name.isdigit() and (born := group_member(e.name, group)) is not None}

def stop_members(ticket, allow_relay=False):
    if not ticket or ticket["boot"] != Path("/proc/sys/kernel/random/boot_id").read_text(): return {}
    members = live_group(ticket["group"])
    if not members: return {}
    known = ticket.get("members") or {}
    if any(known.get(pid) == born for pid, born in members.items()): return members
    if allow_relay and (borns := [b for b in known.values() if isinstance(b, int)]) and all(born >= min(borns) for born in members.values()): return members
    raise RuntimeError("无法核实当前进程组是否仍属于原训练任务")

def write_json_atomic(path, obj):
    p = Path(path); tmp = p.with_name(f".{p.name}.{os.getpid()}.tmp")
    try: tmp.write_text(json.dumps(obj)); tmp.replace(p)
    except BaseException: tmp.unlink(missing_ok=True); raise

def write_stop_ticket(job, ticket):
    write_json_atomic(job / "stop_requested", ticket)

def stop_ticket_group(ticket, persist_fn, term_delay=0.1, term_rounds=20):
    """核实归属后向同独立会话进程组依次发 TERM/KILL，轮询中累积合并接力子进程并原子落盘。"""
    if not stop_members(ticket, allow_relay=False):
        return True
    for sig, delay, rounds in ((signal.SIGTERM, term_delay, term_rounds), (signal.SIGKILL, 0.1, 20)):
        if not (members := stop_members(ticket, allow_relay=True)):
            return True
        if (merged := {**(ticket.get("members") or {}), **members}) != ticket.get("members"):
            ticket["members"] = merged; persist_fn(ticket)
        signal_members(ticket["group"], members, sig); sent = dict(members)
        for _ in range(rounds):
            if not (members := stop_members(ticket, allow_relay=True)):
                return True
            if (merged := {**ticket["members"], **members}) != ticket["members"]:
                ticket["members"] = merged; persist_fn(ticket)
            if (fresh := {p: b for p, b in members.items() if sent.get(p) != b}):
                signal_members(ticket["group"], fresh, sig); sent.update(fresh)
            time.sleep(delay)
    return not stop_members(ticket, allow_relay=True)

def signal_members(group, members, sig):
    """按进程组向全部已核验训练子进程发信号：单 PID 异常绝不中断循环，并补发进程组信号防并发漏杀。"""
    verified_any = False
    for pid, born in members.items():
        with contextlib.suppress(ProcessLookupError, PermissionError, OSError, ValueError):
            pid_i = int(pid)
            if hasattr(os, "pidfd_open") and hasattr(signal, "pidfd_send_signal"):
                try:
                    fd = os.pidfd_open(pid_i)
                    try:
                        if group_member(pid, group) == born:
                            verified_any = True; signal.pidfd_send_signal(fd, sig)
                    finally:
                        os.close(fd)
                    continue
                except OSError as e:
                    if e.errno not in (errno.ENOSYS, errno.ENODEV, errno.ENOTSUP, errno.EMFILE, errno.ENFILE):
                        continue
            if group_member(pid, group) == born:
                verified_any = True; os.kill(pid_i, sig)
    if verified_any and hasattr(os, "killpg") and isinstance(group, int) and group > 1:
        with contextlib.suppress(ProcessLookupError, PermissionError, OSError):
            os.killpg(group, sig)

def stop_stage(job, stage, token):
    import fcntl
    if stage not in ("prep", "export") or not re.fullmatch("[a-zA-Z0-9-]{1,64}", token):
        fail("无法核对原任务的阶段标识")
    prefix = job / f".{stage}-{token}"
    with _open_lock_nofollow(str(prefix) + ".lock") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX); Path(str(prefix) + ".cancel").touch()
        marker = Path(str(prefix) + ".json")
        if not marker.exists():
            return
        if not stop_ticket_group(json.loads(marker.read_text()), lambda t: write_json_atomic(marker, t), term_delay=0.1, term_rounds=20):
            fail("仍有准备或导出进程未停止，请稍后重试")
        marker.unlink(missing_ok=True)

def run_stage(job, stage, token, script):
    """准备依赖和执行脚本共用一个独立会话，登记前不允许子进程启动。"""
    import fcntl
    if stage not in ("prep", "export") or not re.fullmatch("[a-zA-Z0-9-]{1,64}", token):
        fail("阶段参数无效")
    prefix = job / f".{stage}-{token}"
    with _open_lock_nofollow(str(prefix) + ".lock") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        if Path(str(prefix) + ".cancel").exists():
            fail("该任务已取消")
        marker = Path(str(prefix) + ".json")
        if marker.exists() and stop_members(json.loads(marker.read_text())):
            fail("该阶段仍在运行")
        child = subprocess.Popen(["bash", "-c", "read -r ready || exit 1\n" + script], start_new_session=True, stdin=subprocess.PIPE)
        started, members = False, {}
        try:
            for _ in range(5):
                if (members := live_group(child.pid)):
                    break
                time.sleep(0.02)
            ticket = {"group": child.pid, "members": members, "boot": Path("/proc/sys/kernel/random/boot_id").read_text()}
            if not ticket["members"]:
                fail("无法核实准备或导出进程")
            write_json_atomic(marker, ticket); child.stdin.write(b"go\n"); started = True
        finally:
            with contextlib.suppress(OSError):
                child.stdin.close()
            if not started:
                for fn in (child.kill, lambda: child.wait(timeout=5)):
                    with contextlib.suppress(Exception):
                        fn()
    sys.exit(child.wait())

def pip_ensure(pkg, module):
    with contextlib.suppress(Exception):
        __import__(module); return
    uv, in_venv = shutil.which("uv"), sys.prefix != getattr(sys, "base_prefix", sys.prefix)
    cmd = ([uv, "pip", "install", "-q", "--python", sys.executable] + ([] if in_venv else ["--system"]) + [pkg]) if uv else [sys.executable, "-m", "pip", "install", "-q", "--upgrade-strategy", "only-if-needed", pkg]
    subprocess.run(cmd, check=True, capture_output=True, text=True, timeout=900)

def load_manifest(job):
    rows = [json.loads(l) for l in (job / "train_manifest.jsonl").read_text(encoding="utf-8").splitlines() if l.strip()]
    if len(rows) < 10 or not all(isinstance(r, dict) for r in rows):
        fail("可用句子少于 10 条或清单格式异常，无法训练")
    return rows

@contextlib.contextmanager
def train_lock(job):
    """对训练启动与取消路径加排他文件锁，阻断依赖安装窗口的取消屏障竞态。"""
    try: import fcntl
    except ImportError: yield; return
    with _open_lock_nofollow(job / ".train.lock") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        try: yield
        finally: fcntl.flock(lock, fcntl.LOCK_UN)

def train_cancelled(job):
    return (job / ".train.cancel").exists() or (job / "stop_requested").exists()

def write_runner(job, script_lines):
    # 第一行注释带上任务标记，供 proc_alive 识别训练进程；持锁校验取消屏障，绝不抹除 stop_requested。
    with train_lock(job):
        if train_cancelled(job):
            fail("该训练任务已取消")
        (job / "runner.sh").write_text("# nexus_train_job\nset -e -o pipefail\n" + "\n".join(script_lines) + "\n", encoding="utf-8")
        for f in ("train.log", "exit_code"):
            (job / f).unlink(missing_ok=True)
        runner = f"bash {shlex.quote(str(job / 'runner.sh'))} nexus_train_job > {shlex.quote(str(job / 'train.log'))} 2>&1; echo $? > {shlex.quote(str(job / 'exit_code'))}"
        p = subprocess.Popen(["bash", "-c", runner, "nexus_train_job"], start_new_session=True, stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
        (job / "train.pid").write_text(str(p.pid))

STAGE_RE = re.compile(r"\[nexus\] stage: (\w+)")

def _read_log_tail(log_path, max_bytes=262144):
    """有界读取训练日志末尾并倒序回溯最新阶段标记，避免超长 tqdm 刷屏致阶段文案倒退。"""
    if not log_path.is_file():
        return "", ""
    try:
        size = log_path.stat().st_size
        with log_path.open("rb") as fh:
            if size <= max_bytes:
                txt = fh.read().decode("utf-8", errors="ignore")
                hits = STAGE_RE.findall(txt)
                return txt, (hits[-1] if hits else "")
            pos = max(0, size - max_bytes)
            fh.seek(pos); tail = fh.read(max_bytes).decode("utf-8", errors="ignore")
            if (hits := STAGE_RE.findall(tail)): return tail, hits[-1]
            floor = max(0, size - 16 * 1024 * 1024)
            while pos > floor:
                nxt = max(floor, pos - max_bytes)
                fh.seek(nxt); chunk = fh.read(min(size - nxt, pos - nxt + 128)).decode("utf-8", errors="ignore")
                if (hits := STAGE_RE.findall(chunk)): return tail, hits[-1]
                pos = nxt
            return tail, ""
    except OSError:
        return "", ""

def place(src, dst):
    """大文件优先硬链接（同盘零额外空间），失败再复制；同目录临时文件原子切换防毁损旧权重。"""
    src_p, dst_p = Path(src), Path(dst)
    if dst_p.is_symlink(): raise RuntimeError(f"拒绝写入符号链接文件: {dst_p}")
    with contextlib.suppress(OSError, RuntimeError):
        if dst_p.exists() and src_p.resolve() == dst_p.resolve(): return
    tmp = dst_p.with_name(f".{dst_p.name}.{os.getpid()}.tmp")
    tmp.unlink(missing_ok=True)
    try:
        try: os.link(src_p, tmp)
        except OSError: shutil.copy2(src_p, tmp)
        if os.name == "posix": os.chmod(tmp, 0o600)
        elif dst_p.exists(): dst_p.unlink(missing_ok=True)
        os.rename(tmp, dst_p)
    except BaseException:
        tmp.unlink(missing_ok=True); raise
