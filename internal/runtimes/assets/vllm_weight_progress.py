"""旁路观察 vLLM 的权重下载。只统计目标修订中已完整提交的分片。"""
import os
from pathlib import Path
import re
import signal
import stat
import sys
import time

# __NEXUS_HF_RETRY__


def manifest(info):
    """只接受单一且连续的根目录权重集，避免把备选精度、子模型和镜像副本加在一起。"""
    files = {f.rfilename: f for f in info.siblings if "/" not in f.rfilename}
    names = []
    base = suffix = ""
    pattern = None
    for cand_base, cand_suffix in [("model", "safetensors"), ("pytorch_model", "bin")]:
        cand_pat = re.compile(rf"{cand_base}-(\d+)-of-(\d+)\.{cand_suffix}")
        single_name = f"{cand_base}.{cand_suffix}"
        matched = [n for n in files if n == single_name or cand_pat.fullmatch(n)]
        if matched:
            base, suffix, pattern, names = cand_base, cand_suffix, cand_pat, matched
            break
    if not names or len(names) > 4096 or pattern is None:
        return []
    # 同一仓库可含 edit.safetensors 等辅助文件；仅保留标准模型分片或唯一整模型。
    # 若同时提供同名整模型与分片，则不猜测引擎采用哪一个。
    shards = [name for name in names if pattern.fullmatch(name)]
    if shards:
        if base + "." + suffix in names:
            return []
        names = shards
    result = []
    seen = set()
    for name in names:
        if len(names) != 1 or name != base + "." + suffix:
            match = pattern.fullmatch(name)
            if not match or int(match[2]) != len(names) or not 1 <= int(match[1]) <= len(names):
                return []
            seen.add(int(match[1]))
        size = files[name].size
        if not isinstance(size, int) or size <= 0:
            return []
        lfs = getattr(files[name], "lfs", None)
        oid = lfs.get("sha256") if isinstance(lfs, dict) else getattr(lfs, "sha256", None)
        result.append((name, size, oid if re.fullmatch("[0-9a-f]{64}", oid or "") else None))
    return result if len(names) == 1 or len(seen) == len(names) else []


def sample(snapshot, blobs, weights, since=0):
    complete, active = 0, False
    for name, size, oid in weights:
        path = snapshot / name
        try:
            if path.is_symlink():
                resolved = path.resolve()
                if oid:
                    if resolved != blobs / oid:
                        continue
                    path = blobs / oid
                else:
                    # 无 oid 时仅接收当前仓库中的完整对象名，排除预分配的 .incomplete 等临时目标。
                    if resolved.parent != blobs or not re.fullmatch(r"[A-Za-z0-9_-]+", resolved.name):
                        continue
                    path = resolved
            item = path.lstat()
            if stat.S_ISREG(item.st_mode) and item.st_size == size:
                complete += 1
                continue
        except (OSError, RuntimeError):
            pass
        if oid and not active:
            try:
                # Xet 可能稀疏写入或预分配全部长度，半截文件仅作为下载活动的信号。
                part = (blobs / (oid + ".incomplete")).lstat()
                active = stat.S_ISREG(part.st_mode) and part.st_mtime >= since
            except OSError:
                pass
    return complete, active


_ADVANCED_STATIC = re.compile(
    rb"\bloading (?:safetensors |model |sharded )?(?:checkpoint|weight) shards|"
    rb"(?:loading weights|model loading) took|"
    rb"\bcompiling\s+(?:gpu|cuda|graphs?|a graph|kernel)|"
    rb"capturing cuda|graph capturing|application startup complete|uvicorn running on",
    re.I,
)
_COMPILING_WORD = re.compile(rb"\bcompiling", re.I)
_DIGIT_PCT = re.compile(rb"\d%")
_NATIVE_HEAD = re.compile(rb"(?:download|\.safetensors|\.bin)", re.I)
_PCT_RE = re.compile(rb"\d+(?:\.\d+)?%")
# 保留模块级无回溯别名，避免旧单测/外部引用报缺失。
ADVANCED = _ADVANCED_STATIC
NATIVE = _NATIVE_HEAD


def match_advanced(data):
    """线性按行扫描是否已进入权重加载/编译/启动阶段，消除重复 compiling 行的 798ms 扫描开销。"""
    if not data:
        return False
    if _ADVANCED_STATIC.search(data):
        return True
    if b"%" not in data or b"compil" not in data.lower():
        return False
    for line in data.splitlines():
        if b"%" not in line:
            continue
        m = _COMPILING_WORD.search(line)
        if m is not None and _DIGIT_PCT.search(line, m.end(), m.end() + 162) is not None:
            return True
    return False


def match_native(data):
    """两段式线性扫描原生单文件下载进度，彻底杜绝无换行无 % 长块的 O(N^2) 回溯 ReDoS。"""
    if not data or b"%" not in data:
        return False
    for line in data.splitlines():
        if b"%" not in line:
            continue
        m = _NATIVE_HEAD.search(line)
        if m is not None and _PCT_RE.search(line, m.end()) is not None:
            return True
    return False


def observe(snapshot, blobs, weights, log, live, pause, emit, since=0):
    total = len(weights)
    previous = last_report = None
    carry = b""
    while live():
        count, active = sample(snapshot, blobs, weights, since)
        # 已有完整缓存时，不能把引擎初始化阶段误报为刚下载完毕。
        if count == total and previous is None:
            return
        lines = log.read(262145)
        if len(lines) > 262144:
            return
        window = carry + lines
        if match_advanced(window) or (total == 1 and match_native(window)):
            return
        carry = window[-512:] if window else b""
        if count != last_report and (active or (previous is not None and count > previous)):
            if not live():
                return
            emit(f"[权重下载进度] files {count}/{total}")
            last_report = count
        if count == total:
            return
        previous = count
        pause()


def resolve_log_path(port, target=None):
    """优先读取启动器导出的用户私有 0700 日志路径，兼容旧版 /tmp 回退，且要求文件名严格匹配目标端口。"""
    expected = f"nexus_vllm_{port}.log"
    candidates = []
    env_log = (os.environ.get("NEXUS_VLLM_LOG_FILE") or "").strip()
    if env_log:
        p = Path(env_log)
        if p.name == expected:
            candidates.append(p)
    run_dir = (os.environ.get("NEXUS_RUN_DIR") or "").strip()
    if run_dir:
        candidates.append(Path(run_dir) / expected)
    candidates.append(Path("/tmp") / expected)
    for cand in candidates:
        try:
            st = cand.lstat()
            if stat.S_ISREG(st.st_mode) and (not hasattr(os, "geteuid") or st.st_uid == os.geteuid()):
                if target is None or os.path.samestat(st, target):
                    return cand
        except OSError:
            continue
    return None


def main():
    parent = int(sys.argv[1])
    model = os.environ["NEXUS_CHECK_MODEL_ID"]
    if parent != os.getppid() or not re.fullmatch(r"[\w.-]+/[\w.-]+", model) or ".." in model:
        return
    # 使用 runner 已经打开的私有目录日志（兼容旧 /tmp 回退），防止同端口重部署后仍报告上一轮下载。
    target = os.fstat(1)
    name = resolve_log_path(int(os.environ["NEXUS_VLLM_PORT"]), target)
    if name is None or not stat.S_ISREG(target.st_mode):
        return
    since = time.time() - 2

    def live():
        return os.getppid() == parent and os.path.samestat(name.lstat(), target)

    if not live():
        return
    with os.fdopen(os.open(name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK), "rb") as log:
        if not os.path.samestat(os.fstat(log.fileno()), target):
            return
        log.seek(target.st_size)
        signal.alarm(15)
        from huggingface_hub import HfApi, constants
        info = hf_fetch(lambda **auth: HfApi(**auth).model_info(model, files_metadata=True, timeout=6))
        if not re.fullmatch("[0-9a-f]{40}", info.sha or ""):
            return
        weights = manifest(info)
        if not weights:
            return
        root = Path(constants.HF_HUB_CACHE).resolve() / ("models--" + model.replace("/", "--"))
        snapshot, blobs = root / "snapshots" / info.sha, root / "blobs"
        if snapshot.resolve() != snapshot or blobs.resolve() != blobs:
            return
        signal.alarm(1800)
        observe(snapshot, blobs, weights, log, live, lambda: time.sleep(3), print, since)


if __name__ == "__main__":
    try:
        main()
    except Exception:
        # 网络受限、私有仓库或缓存格式变化时，不输出异常中的仓库地址，不干预引擎。
        pass
