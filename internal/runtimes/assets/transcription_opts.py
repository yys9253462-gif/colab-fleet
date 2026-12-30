# 星穹算力台二代：语音转写参数解析、faster-whisper 批处理/VAD 降级、SenseVoice 长音频 VAD、Fun-ASR-Nano 原生引擎与健康遥测模块
# 由 embed.go 拼入 TranscriptionServer()，严禁硬编码开启远端代码执行标志。
import importlib.util as _to_ilu
import inspect as _to_inspect
import os as _to_os
import sys as _to_sys
from contextlib import nullcontext as _to_nullctx

_ASR_RUNTIME_INFO = {
    "engine": "whisper",
    "compute_type": "auto",
    "vad_enabled": False,
    "vad_status": "unset",
    "beam_size": 1,
    "batch_size": 1,
    "num_workers": 1,
}


def resolve_fw_vad_filter(env=None):
    """解析 faster-whisper VAD 过滤开关：默认开启，运行前预检 onnxruntime，缺失时优雅降级为关闭防运行时崩溃。"""
    src = _to_os.environ if env is None else env
    raw = (src.get("NEXUS_FW_VAD_FILTER") or "on").strip().lower()
    if raw in ("off", "0", "false", "no"):
        return False, "disabled_by_env"
    has_ort = False
    try:
        has_ort = _to_ilu.find_spec("onnxruntime") is not None
    except Exception:
        has_ort = False
    if not has_ort:
        print("[语音转写] 提示：未检测到 onnxruntime，faster-whisper 已自动降级关闭 VAD 过滤防崩溃", flush=True)
        return False, "missing_onnxruntime_fallback"
    return True, "enabled"


def resolve_fw_beam_size(env=None):
    """解析 faster-whisper 解码束宽 NEXUS_FW_BEAM_SIZE（默认 1，钳位 1..10）。"""
    src = _to_os.environ if env is None else env
    raw = (src.get("NEXUS_FW_BEAM_SIZE") or "").strip()
    try:
        val = int(raw) if raw else 1
    except ValueError:
        val = 1
    return max(1, min(10, val))


def resolve_fw_batch_size(env=None):
    """解析 faster-whisper 批处理大小 NEXUS_FW_BATCH_SIZE（默认 16，钳位 1..64）。"""
    src = _to_os.environ if env is None else env
    raw = (src.get("NEXUS_FW_BATCH_SIZE") or "").strip()
    try:
        val = int(raw) if raw else 16
    except ValueError:
        val = 16
    return max(1, min(64, val))


def resolve_fw_num_workers(env=None):
    """解析 faster-whisper CTranslate2 后台工作线程数 NEXUS_FW_NUM_WORKERS（默认 2，钳位 1..8）。"""
    src = _to_os.environ if env is None else env
    raw = (src.get("NEXUS_FW_NUM_WORKERS") or "").strip()
    try:
        val = int(raw) if raw else 2
    except ValueError:
        val = 2
    return max(1, min(8, val))


def build_faster_whisper_pipeline(model, env=None):
    """按批处理大小封装 faster-whisper BatchedInferencePipeline（batch_size>1 优先批处理，不支持时优雅回退单路模型）。"""
    batch_size = resolve_fw_batch_size(env)
    if batch_size <= 1:
        return model, 1
    try:
        from faster_whisper import BatchedInferencePipeline
        try:
            sig = _to_inspect.signature(BatchedInferencePipeline)
            if "batch_size" in sig.parameters:
                return BatchedInferencePipeline(model, batch_size=batch_size), batch_size
        except (TypeError, ValueError):
            pass
        return BatchedInferencePipeline(model), batch_size
    except Exception as exc:
        print(f"[语音转写] 提示：BatchedInferencePipeline 不可用（{type(exc).__name__}），回退标准单路转写", flush=True)
        return model, 1


def load_sensevoice_with_vad(mid, hub, device):
    """加载 SenseVoice 并挂载 fsmn-vad（max_single_segment_time=30000）根治长音频截断，兼容精简测试替身优雅回退。"""
    from funasr import AutoModel
    from funasr.utils.postprocess_utils import rich_transcription_postprocess

    print(f"[语音转写] 正在加载 SenseVoice 模型 {mid}（下载源 hub={hub}，设备={device}，挂载 fsmn-vad）...", flush=True)
    vad_ok = True
    try:
        engine = AutoModel(
            model=mid,
            hub=hub,
            vad_model="fsmn-vad",
            vad_kwargs={"max_single_segment_time": 30000},
            trust_remote_code=False,
            device=device,
        )
    except TypeError:
        vad_ok = False
        engine = AutoModel(model=mid, hub=hub, trust_remote_code=False, device=device)
    except ModuleNotFoundError as exc:
        missing = exc.name or "huggingface_hub"
        msg = f"[语音转写][启动失败] SenseVoice 从 hub={hub} 加载模型 {mid} 缺少运行依赖 {missing}，请安装：python3 -m pip install {missing} huggingface_hub modelscope"
        print(msg, file=_to_sys.stderr, flush=True)
        raise RuntimeError(msg) from exc
    _ASR_RUNTIME_INFO.update({
        "engine": "sensevoice",
        "compute_type": "fp16" if device != "cpu" else "fp32",
        "vad_enabled": vad_ok,
        "vad_status": "fsmn-vad" if vad_ok else "fallback_no_vad",
    })
    return engine, rich_transcription_postprocess


def run_sensevoice_infer(engine, postprocess, data, lang=""):
    """执行 SenseVoice 推理，优先传入 batch_size_s=60 与 merge_vad=True 保障长录音完整转写。"""
    gen_kw = {
        "input": data,
        "cache": {},
        "language": lang or "auto",
        "use_itn": True,
        "batch_size_s": 60,
        "merge_vad": True,
    }
    try:
        output = engine.generate(**gen_kw)
    except TypeError:
        output = engine.generate(input=data, cache={}, language=lang or "auto", use_itn=True)
    return output


def load_fun_asr_nano_engine(mid, cuda):
    """使用原生 transformers AutoProcessor + AutoModelForSpeechSeq2Seq 加载 Fun-ASR-Nano-2512-hf（严守 trust_remote_code=False）。"""
    try:
        import torch
        from transformers import AutoModelForSpeechSeq2Seq, AutoProcessor
    except (ModuleNotFoundError, ImportError) as exc:
        msg = (
            f"[语音转写][启动失败] Fun-ASR-Nano 需要 transformers>=5.17.0（缺少：{exc}），"
            "请执行：python3 -m pip install 'transformers>=5.17.0' accelerate soundfile"
        )
        print(msg, file=_to_sys.stderr, flush=True)
        raise RuntimeError(msg) from exc

    device = "cuda:0" if cuda else "cpu"
    if cuda:
        major = int(torch.cuda.get_device_capability(0)[0])
        dtype = torch.bfloat16 if major >= 8 else torch.float16
    else:
        dtype = torch.float32
    print(f"[语音转写] 正在加载 Fun-ASR-Nano 模型 {mid}（设备={device}，精度={dtype}，trust_remote_code=False）...", flush=True)
    processor = AutoProcessor.from_pretrained(mid, trust_remote_code=False)
    load_kw = {"device_map": device, "dtype": dtype, "trust_remote_code": False}
    if cuda:
        load_kw["attn_implementation"] = "sdpa"
    try:
        model = AutoModelForSpeechSeq2Seq.from_pretrained(mid, **load_kw)
    except TypeError as exc:
        err_l = str(exc).lower()
        if any(k in err_l for k in ("dtype", "attn_implementation", "unexpected keyword")):
            fb_kw = {"device_map": device, "torch_dtype": dtype, "trust_remote_code": False}
            try:
                model = AutoModelForSpeechSeq2Seq.from_pretrained(mid, **fb_kw)
            except TypeError:
                model = AutoModelForSpeechSeq2Seq.from_pretrained(mid, trust_remote_code=False)
        else:
            raise
    model.eval()
    _ASR_RUNTIME_INFO.update({
        "engine": "fun_asr_nano",
        "compute_type": str(dtype).replace("torch.", ""),
        "vad_enabled": False,
        "vad_status": "native_chunked",
    })
    return (processor, model), "fun_asr_nano"


def _move_asr_batch_inputs(raw_inputs, target_model):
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
                is_fp = bool(callable(getattr(v, "is_floating_point", None)) and v.is_floating_point())
                try:
                    moved[k] = v.to(dev, dt) if (is_fp and dt is not None) else v.to(dev)
                except TypeError:
                    moved[k] = v.to(dev)
            else:
                moved[k] = v
        return moved
    return raw_inputs


def run_fun_asr_nano_infer(engine, data, sr, language=None):
    """调用 Fun-ASR-Nano 原生 apply_transcription_request -> model.generate -> batch_decode，支持长音频自动分段。"""
    import numpy as np

    processor, model = engine
    sr_i = max(1, int(sr or 16000))
    clean_lang = (language or "").strip() if isinstance(language, str) else ""
    arr = np.asarray(data, dtype=np.float32).reshape(-1)
    infer_ctx_fn = globals().get("_asr_inference_ctx")
    rel_gpu_fn = globals().get("_release_asr_gpu_memory")
    is_oom_fn = globals().get("_is_cuda_oom_error")

    def _infer_seg(seg_arr):
        req_kw = {
            "audio": seg_arr,
            "processor_kwargs": {"return_tensors": "pt", "audio_kwargs": {"sampling_rate": sr_i}},
        }
        if clean_lang:
            req_kw["language"] = clean_lang
        try:
            sig = _to_inspect.signature(processor.apply_transcription_request)
            params = sig.parameters
            if not any(p.kind == _to_inspect.Parameter.VAR_KEYWORD for p in params.values()):
                req_kw = {k: v for k, v in req_kw.items() if k in params}
        except (TypeError, ValueError):
            pass
        try:
            ctx = infer_ctx_fn() if callable(infer_ctx_fn) else _to_nullctx()
            with ctx:
                inputs = _move_asr_batch_inputs(processor.apply_transcription_request(**req_kw), model)
                gen = model.generate(**inputs, max_new_tokens=512, do_sample=False)
                in_ids = inputs["input_ids"] if (isinstance(inputs, dict) or hasattr(inputs, "__getitem__")) else inputs.input_ids
                prompt_len = in_ids.shape[1]
                gen_ids = gen[:, prompt_len:]
                decoded = processor.batch_decode(gen_ids, skip_special_tokens=True)
            return str(decoded[0] if isinstance(decoded, (list, tuple)) and decoded else decoded or "").strip()
        except Exception as exc:
            if callable(is_oom_fn) and is_oom_fn(exc) and callable(rel_gpu_fn):
                rel_gpu_fn()
            raise

    chunk_samples = 30 * sr_i
    if arr.size <= chunk_samples:
        return _infer_seg(arr), None
    parts, chunks, pos = [], [], 0
    while pos < arr.size:
        end = min(arr.size, pos + chunk_samples)
        piece = _infer_seg(arr[pos:end])
        if piece:
            parts.append(piece)
            chunks.append({"timestamp": [round(pos / sr_i, 3), round(end / sr_i, 3)], "text": piece})
        pos = end
    return " ".join(parts).strip(), chunks


def build_asr_health_payload(mid, mode, max_concurrent):
    """构造语音转写 /health 响应载荷：保留 status/model 并透出 engine/compute_type/vad_enabled/max_concurrent。"""
    info = dict(_ASR_RUNTIME_INFO)
    return {
        "status": "ok",
        "model": mid,
        "engine": str(mode or info.get("engine") or "whisper"),
        "compute_type": str(info.get("compute_type") or "auto"),
        "vad_enabled": bool(info.get("vad_enabled", False)),
        "vad_status": str(info.get("vad_status") or "unset"),
        "beam_size": int(info.get("beam_size") or 1),
        "batch_size": int(info.get("batch_size") or 1),
        "max_concurrent": int(max_concurrent),
    }
