# faster-whisper（CTranslate2）极速低显存语音转写分支（适用于 L4 / T4 高并发与 ASR+TTS 共卡）。
# 与 transcription_server.py 拼接加载，输出与 OpenAI /v1/audio/transcriptions 全格式 100% 兼容。
import ctypes
import glob as _fw_glob
import os
import sys


def _preload_cuda12_runtime_libs():
    """在 CUDA 13 宿主机上为 CTranslate2 预加载隔离环境内的 nvidia-cublas-cu12 / cudnn-cu12 动态库。"""
    if os.name != "posix":
        return []
    lib_dirs, seen = [], set()
    for base in list(sys.path):
        if not base or not os.path.isdir(base):
            continue
        for sub in ("nvidia/cublas/lib", "nvidia/cudnn/lib"):
            cand = os.path.join(base, sub)
            if os.path.isdir(cand) and cand not in seen:
                seen.add(cand)
                lib_dirs.append(cand)
    if lib_dirs:
        old = os.environ.get("LD_LIBRARY_PATH") or ""
        parts = [d for d in lib_dirs if d not in old.split(":")]
        if parts:
            os.environ["LD_LIBRARY_PATH"] = ":".join(parts) + (":" + old if old else "")
    loaded = []
    # 按依赖顺序先载 libcublasLt 再载 libcublas，随后按需载 cudnn 9 动态库，全局符号可见供 ctranslate2 直接解析。
    patterns = ("libcublasLt.so.12*", "libcublas.so.12*", "libcudnn_ops.so.9*", "libcudnn_cnn.so.9*", "libcudnn.so.9*")
    rtld_global = getattr(ctypes, "RTLD_GLOBAL", 0)
    for pat in patterns:
        for d in lib_dirs:
            hits = sorted(_fw_glob.glob(os.path.join(d, pat)))
            for so in hits:
                if os.path.isfile(so):
                    try:
                        ctypes.CDLL(so, mode=rtld_global)
                        loaded.append(so)
                        break
                    except OSError:
                        pass
    if loaded:
        print(f"[语音转写] 已为 CTranslate2 预加载 CUDA 12 兼容共享库（{len(loaded)} 个）：{', '.join(os.path.basename(x) for x in loaded)}", flush=True)
    return loaded


def resolve_faster_whisper_compute_type(cuda, env=None):
    """解析 CTranslate2 推理精度：CUDA 显卡默认 float16（L4/A100/G4 极速），CPU 回退 int8。"""
    src = os.environ if env is None else env
    raw = (src.get("NEXUS_FW_COMPUTE_TYPE") or "").strip().lower()
    if raw in ("float16", "int8_float16", "int8", "bfloat16", "float32"):
        return raw
    return "float16" if cuda else "int8"


def load_faster_whisper_engine(mid, cuda, env=None):
    """加载 faster-whisper（CTranslate2）模型，启用 num_workers=2 与 BatchedInferencePipeline 批处理加速。"""
    if cuda:
        _preload_cuda12_runtime_libs()
    try:
        from faster_whisper import WhisperModel
    except ModuleNotFoundError as exc:
        missing = exc.name or "faster_whisper"
        msg = (
            f"[语音转写][启动失败] faster-whisper 缺少运行依赖 {missing}，"
            "请安装：python3 -m pip install faster-whisper ctranslate2 huggingface_hub nvidia-cublas-cu12 nvidia-cudnn-cu12"
        )
        print(msg, file=sys.stderr, flush=True)
        raise RuntimeError(msg) from exc

    device = "cuda" if cuda else "cpu"
    compute_type = resolve_faster_whisper_compute_type(cuda, env)
    nw_fn = globals().get("resolve_fw_num_workers")
    num_workers = nw_fn(env) if callable(nw_fn) else 2
    vad_fn = globals().get("resolve_fw_vad_filter")
    vad_enabled, vad_status = vad_fn(env) if callable(vad_fn) else (True, "enabled")
    beam_fn = globals().get("resolve_fw_beam_size")
    beam_size = beam_fn(env) if callable(beam_fn) else 1
    print(f"[语音转写] 正在加载 faster-whisper 模型 {mid}（设备={device}，精度={compute_type}，线程={num_workers}）...", flush=True)
    try:
        base_model = WhisperModel(mid, device=device, compute_type=compute_type, num_workers=num_workers)
    except TypeError:
        base_model = WhisperModel(mid, device=device, compute_type=compute_type)
    pipe_fn = globals().get("build_faster_whisper_pipeline")
    engine, eff_batch = pipe_fn(base_model, env) if callable(pipe_fn) else (base_model, 1)
    rt_info = globals().get("_ASR_RUNTIME_INFO")
    if isinstance(rt_info, dict):
        rt_info.update({
            "engine": "faster_whisper",
            "compute_type": compute_type,
            "vad_enabled": bool(vad_enabled),
            "vad_status": str(vad_status),
            "beam_size": int(beam_size),
            "batch_size": int(eff_batch),
            "num_workers": int(num_workers),
        })
    return engine, None


def run_faster_whisper_infer(engine, data, sample_rate, language=None, env=None):
    """使用 faster-whisper 执行环境变量可控的批处理、VAD 过滤与解码，返回 (完整文本, 时间戳分段列表)。"""
    vad_fn = globals().get("resolve_fw_vad_filter")
    beam_fn = globals().get("resolve_fw_beam_size")
    batch_fn = globals().get("resolve_fw_batch_size")
    vad_enabled, _vad_status = vad_fn(env) if callable(vad_fn) else (True, "enabled")
    beam_size = beam_fn(env) if callable(beam_fn) else 1
    batch_size = batch_fn(env) if callable(batch_fn) else 16
    kw = {"beam_size": beam_size, "vad_filter": vad_enabled}
    if batch_size > 1 and type(engine).__name__ == "BatchedInferencePipeline":
        kw["batch_size"] = batch_size
    if language:
        kw["language"] = language
    try:
        segments_iter, _info = engine.transcribe(data, **kw)
    except TypeError:
        kw.pop("batch_size", None)
        try:
            segments_iter, _info = engine.transcribe(data, **kw)
        except TypeError:
            kw.pop("vad_filter", None)
            segments_iter, _info = engine.transcribe(data, **kw)
    except Exception as exc:
        # 运行期 onnxruntime 异常时优雅降级关闭 VAD 重试一次，避免整次转写报错
        if kw.get("vad_filter") and ("onnx" in f"{type(exc).__name__} {exc}".lower() or "vad" in str(exc).lower()):
            kw["vad_filter"] = False
            segments_iter, _info = engine.transcribe(data, **kw)
        else:
            raise
    parts = []
    chunks = []
    for seg in segments_iter:
        seg_text = (getattr(seg, "text", "") or "").strip()
        if not seg_text:
            continue
        parts.append(seg_text)
        start = float(getattr(seg, "start", 0.0) or 0.0)
        end = float(getattr(seg, "end", start) or start)
        chunks.append({"timestamp": (start, end), "text": seg_text})
    return " ".join(parts).strip(), chunks
