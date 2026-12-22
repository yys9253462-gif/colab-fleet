# Qwen3-ASR 原生 transformers（>=5.13.0，auto_map=False）转写辅助模块。
# 与 transcription_server.py 拼接加载，绝不硬编码开启远端代码执行标志。
from contextlib import nullcontext
import gc
import inspect
import os
import sys

QWEN3_ASR_DEFAULT_CHUNK_SECONDS = 45
QWEN3_ASR_MIN_CHUNK_SECONDS = 30
QWEN3_ASR_MAX_CHUNK_SECONDS = 60


def _asr_inference_ctx():
    """返回无梯度推理上下文（优先 torch.inference_mode，回退 torch.no_grad / nullcontext）。"""
    try:
        import torch
        for name in ("inference_mode", "no_grad"):
            fn = getattr(torch, name, None)
            if callable(fn):
                return fn()
    except Exception:
        pass
    return nullcontext()


def _is_cuda_oom_error(exc):
    msg = f"{type(exc).__name__} {exc}".lower()
    return (
        "out of memory" in msg
        or "cudaerrormemoryallocation" in msg
        or "outofmemoryerror" in msg
    )


def _release_asr_gpu_memory():
    """推理异常或 OOM 后回收 Python 引用并清空 CUDA 显存缓存，避免后续请求连环 OOM。"""
    gc.collect()
    try:
        import torch
        if hasattr(torch, "cuda") and callable(getattr(torch.cuda, "is_available", None)) and torch.cuda.is_available():
            if callable(getattr(torch.cuda, "empty_cache", None)):
                torch.cuda.empty_cache()
    except Exception:
        pass


def resolve_asr_mode(whisper_or_mode=None, env=None):
    """兼容旧布尔值（True=whisper/False=sensevoice）与四路字符串模式（whisper|faster_whisper|sensevoice|qwen3_asr）。"""
    if isinstance(whisper_or_mode, bool):
        return "whisper" if whisper_or_mode else "sensevoice"
    if isinstance(whisper_or_mode, str) and whisper_or_mode.strip():
        val = whisper_or_mode.strip().lower()
        if val in ("whisper", "faster_whisper", "sensevoice", "qwen3_asr"):
            return val
    src = os.environ if env is None else env
    raw = (src.get("NEXUS_ASR") or "whisper").strip().lower()
    if raw in ("faster_whisper", "faster-whisper", "ct2_whisper"):
        return "faster_whisper"
    if raw in ("qwen3_asr", "qwen3-asr", "qwen_asr"):
        return "qwen3_asr"
    if raw == "sensevoice":
        return "sensevoice"
    return "whisper"


def load_qwen3_asr_engine(mid, cuda):
    """使用原生 transformers AutoProcessor + AutoModelForMultimodalLM 加载 Qwen3-ASR-hf（无需开启远端代码）。"""
    try:
        import torch
        from transformers import AutoModelForMultimodalLM, AutoProcessor
    except (ModuleNotFoundError, ImportError) as exc:
        msg = (
            f"[语音转写][启动失败] Qwen3-ASR 需要 transformers>=5.13.0（缺少：{exc}），"
            "请执行：python3 -m pip install 'transformers>=5.13.0' accelerate"
        )
        print(msg, file=sys.stderr, flush=True)
        raise RuntimeError(msg) from exc

    device = "cuda:0" if cuda else "cpu"
    dtype = (torch.bfloat16 if torch.cuda.get_device_capability(0)[0] >= 8 else torch.float16) if cuda else torch.float32
    print(f"[语音转写] 正在加载 Qwen3-ASR 模型 {mid}（设备={device}，精度={dtype}）...", flush=True)
    processor = AutoProcessor.from_pretrained(mid)
    try:
        model = AutoModelForMultimodalLM.from_pretrained(mid, device_map=device, dtype=dtype)
    except TypeError as exc:
        err_l = str(exc).lower()
        if "dtype" in err_l or "unexpected keyword" in err_l:
            model = AutoModelForMultimodalLM.from_pretrained(mid, device_map=device, torch_dtype=dtype)
        else:
            raise
    model.eval()
    return (processor, model), "qwen3_asr"


def run_qwen3_asr_infer(engine, data, sr, language=None):
    """调用官方 apply_transcription_request -> generate -> decode(transcription_only)，支持无梯度、OOM 清理与长音频分片拼接。"""
    from contextlib import nullcontext as _nullctx
    import gc as _gc
    import inspect as _inspect
    import tempfile
    import soundfile as sf

    def _infer_ctx():
        fn = globals().get("_asr_inference_ctx")
        if callable(fn):
            return fn()
        try:
            import torch
            for attr in ("inference_mode", "no_grad"):
                c = getattr(torch, attr, None)
                if callable(c):
                    return c()
        except Exception:
            pass
        return _nullctx()

    def _clear_gpu():
        fn = globals().get("_release_asr_gpu_memory")
        if callable(fn):
            fn()
            return
        _gc.collect()
        try:
            import torch
            if hasattr(torch, "cuda") and torch.cuda.is_available():
                torch.cuda.empty_cache()
        except Exception:
            pass

    def _move_inputs(raw_inputs, target_model):
        dev = getattr(target_model, "device", None)
        dt = getattr(target_model, "dtype", None)
        if hasattr(raw_inputs, "to"):
            try:
                return raw_inputs.to(dev, dt) if dt is not None else raw_inputs.to(dev)
            except TypeError:
                return raw_inputs.to(dev)
        if isinstance(raw_inputs, dict):
            moved = {}
            for k, v in raw_inputs.items():
                if hasattr(v, "to"):
                    is_fp = False
                    fp_fn = getattr(v, "is_floating_point", None)
                    if callable(fp_fn):
                        try:
                            is_fp = bool(fp_fn())
                        except Exception:
                            is_fp = False
                    try:
                        moved[k] = v.to(dev, dt) if (is_fp and dt is not None) else v.to(dev)
                    except TypeError:
                        moved[k] = v.to(dev)
                else:
                    moved[k] = v
            return moved
        return raw_inputs

    def _chunk_seconds():
        raw = (os.environ.get("NEXUS_QWEN3_ASR_CHUNK_SECONDS") or "").strip()
        try:
            sec = int(raw) if raw else 45
        except ValueError:
            sec = 45
        return max(30, min(60, sec))

    def _choose_cut(samples, start_idx, target_end, sr_val):
        """在目标切点附近 +-2 秒内寻找低能量静音位置，尽量避免从词句中间切断。"""
        n = len(samples)
        if target_end >= n:
            return n
        radius = min(2 * sr_val, (target_end - start_idx) // 4)
        win = max(1, sr_val // 10)  # 100ms 能量窗
        lo = max(start_idx + win, target_end - radius)
        hi = min(n - win, target_end + radius)
        if hi <= lo:
            return target_end
        try:
            import numpy as np
            seg = np.abs(np.asarray(samples[lo:hi], dtype=np.float32))
            if seg.size >= win:
                best_off, best_e = target_end - lo, float("inf")
                step = max(1, win // 2)
                for off in range(0, seg.size - win + 1, step):
                    e = float(seg[off : off + win].mean())
                    if e < best_e:
                        best_e = e
                        best_off = off + win // 2
                return lo + best_off
        except Exception:
            pass
        return target_end

    def _infer_one(seg_data):
        tmp_wav = None
        inputs = None
        output_ids = None
        try:
            tdir = resolve_private_temp_dir()
            with tempfile.NamedTemporaryFile(dir=str(tdir), prefix="qwen_asr_", suffix=".wav", delete=False) as tf:
                tmp_wav = tf.name
                if os.name == "posix":
                    os.chmod(tmp_wav, 0o600)
            sf.write(tmp_wav, seg_data, sr_i, format="WAV", subtype="PCM_16")
            req_kw = {"audio": tmp_wav}
            if clean_lang:
                try:
                    sig = _inspect.signature(processor.apply_transcription_request)
                    params = sig.parameters
                    if "language" in params or any(p.kind == _inspect.Parameter.VAR_KEYWORD for p in params.values()):
                        req_kw["language"] = clean_lang
                except (TypeError, ValueError):
                    pass
            with _infer_ctx():
                inputs = _move_inputs(processor.apply_transcription_request(**req_kw), model)
                output_ids = model.generate(**inputs, max_new_tokens=512)
                prompt_len = inputs["input_ids"].shape[1]
                generated_ids = output_ids[:, prompt_len:]
                decoded = processor.decode(generated_ids, return_format="transcription_only")
            if isinstance(decoded, (list, tuple)):
                return str(decoded[0] if decoded else "").strip()
            return str(decoded or "").strip()
        except Exception as exc:
            inputs = None
            output_ids = None
            msg = f"{type(exc).__name__} {exc}".lower()
            if "out of memory" in msg or "cudaerrormemoryallocation" in msg or "outofmemoryerror" in msg:
                _clear_gpu()
            raise
        finally:
            if tmp_wav:
                try:
                    os.unlink(tmp_wav)
                except OSError:
                    pass

    processor, model = engine
    sr_i = max(1, int(sr))
    clean_lang = (language or "").strip() if isinstance(language, str) else ""
    total_len = len(data)
    chunk_samples = _chunk_seconds() * sr_i
    if total_len <= chunk_samples:
        return _infer_one(data), None

    parts, chunks = [], []
    pos = 0
    while pos < total_len:
        end = _choose_cut(data, pos, min(total_len, pos + chunk_samples), sr_i)
        if end <= pos:
            end = min(total_len, pos + chunk_samples)
        seg_text = _infer_one(data[pos:end])
        if seg_text:
            parts.append(seg_text)
            chunks.append({"timestamp": [round(pos / sr_i, 3), round(end / sr_i, 3)], "text": seg_text})
        pos = end

    joined = ""
    for piece in parts:
        if not joined:
            joined = piece
        else:
            sep = "" if (ord(joined[-1]) > 127 and ord(piece[0]) > 127) else " "
            joined += sep + piece
    return joined, chunks
