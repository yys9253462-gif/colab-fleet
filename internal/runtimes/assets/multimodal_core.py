import base64, concurrent.futures, gc, inspect, io, json, os, re, sys, tempfile, threading, time, traceback, uuid, wave
from contextlib import nullcontext
from pathlib import Path
from typing import Any, Dict, List, Optional, Tuple
import uvicorn
from fastapi import FastAPI, HTTPException, Response
from fastapi.responses import JSONResponse
from pydantic import BaseModel, Field

MODALITY = (os.environ.get("NEXUS_MM_MODALITY") or "image").strip().lower()
MODEL_ID = (os.environ.get("NEXUS_MM_REPO") or "nexus-multimodal").strip()
MODEL_DIR = (os.environ.get("NEXUS_MM_LOCAL_DIR") or MODEL_ID).strip()
PIPELINE_KIND_HINT = (os.environ.get("NEXUS_MM_PIPELINE_KIND") or "").strip().lower()
_DEFAULT_PORTS = {"image": 8188, "video": 8200, "audio": 8090}
SERVER_PORT = int(os.environ.get("NEXUS_MM_PORT") or str(_DEFAULT_PORTS.get(MODALITY, 8188)))
DEFAULT_STEPS = max(1, min(200, int(os.environ.get("NEXUS_MM_STEPS") or "8")))
DEFAULT_FRAMES = max(8, min(362, int(os.environ.get("NEXUS_MM_FRAMES") or "49")))
_RAW_ENV_FPS = (os.environ.get("NEXUS_MM_FPS") or "").strip()
_PARSED_ENV_FPS = max(4, min(60, int(_RAW_ENV_FPS))) if (_RAW_ENV_FPS.isdigit()) else None
HAS_EXPLICIT_DEPLOY_FPS = (_PARSED_ENV_FPS is not None) and ((os.environ.get("NEXUS_MM_FPS_EXPLICIT") or "").strip().lower() != "0")
DEFAULT_FPS = _PARSED_ENV_FPS if _PARSED_ENV_FPS is not None else 24
_RAW_ENV_RESOLUTION = (os.environ.get("NEXUS_MM_RESOLUTION") or "").strip()
DEFAULT_RESOLUTION = _RAW_ENV_RESOLUTION or "1024x1024"
EAGER_LOAD = (os.environ.get("NEXUS_MM_EAGER_LOAD") or "0").strip().lower() in {"1", "true", "yes"}
# 是否执行模型仓库自带代码：内置配方或自定义配方显式声明时才开启，未知仓库默认不执行任意代码。
TRUST_REMOTE_CODE = (os.environ.get("NEXUS_MM_TRUST_REMOTE_CODE") or "0").strip().lower() in {"1", "true", "yes"}


def _torch_inference_ctx() -> Any:
    try:
        import torch as _infer_torch
        fn = getattr(_infer_torch, "inference_mode", None)
        if callable(fn):
            return fn()
    except Exception:
        pass
    return nullcontext()

_LOCK = threading.Lock()
# 单常驻显卡工作线程：保证 EAGER_LOAD 预加载与图像/视频/音频全部推理永久绑定同一条 OS 线程，
# 彻底根治短命预加载线程退出销毁 CUDA/cuBLAS 上下文导致跨线程推理触发 CUBLAS_STATUS_INTERNAL_ERROR
_GPU_EXECUTOR = concurrent.futures.ThreadPoolExecutor(max_workers=1, thread_name_prefix="nexus-gpu")
_GPU_THREAD_ID: Optional[int] = None


# 排队上限：GPU 串行执行，积压过多时请求线程会耗尽线程池并拖垮健康探针，超限直接返回 429。
try:
    _MAX_PENDING = max(1, min(32, int(os.environ.get("NEXUS_MM_MAX_PENDING", "6") or "6")))
except ValueError:
    _MAX_PENDING = 6
_PENDING = 0
_PENDING_LOCK = threading.Lock()
_CURRENT_TASK_STARTED_AT: Optional[float] = None


def _is_oom_error(exc: BaseException) -> bool:
    msg = f"{type(exc).__name__} {exc}".lower()
    return "out of memory" in msg or "cudaerrormemoryallocation" in msg or "outofmemoryerror" in msg


def _release_gpu_memory() -> None:
    gc.collect()
    try:
        import torch as _rel_torch
        if _rel_torch.cuda.is_available():
            _rel_torch.cuda.empty_cache()
    except Exception:
        pass


def _run_on_gpu_thread(fn: Any, *args: Any, **kwargs: Any) -> Any:
    global _PENDING
    def _task() -> Any:
        global _GPU_THREAD_ID, _CURRENT_TASK_STARTED_AT
        _GPU_THREAD_ID = threading.get_ident()
        _CURRENT_TASK_STARTED_AT = time.monotonic()
        try:
            return fn(*args, **kwargs)
        except Exception:
            # 推理失败（尤其 OOM）后释放缓存显存，避免后续正常请求连环 OOM。
            _release_gpu_memory()
            raise
        finally:
            _CURRENT_TASK_STARTED_AT = None
    if _GPU_THREAD_ID is not None and threading.get_ident() == _GPU_THREAD_ID:
        return fn(*args, **kwargs)
    with _PENDING_LOCK:
        if _PENDING >= _MAX_PENDING:
            raise HTTPException(status_code=429, detail=f"推理队列已满（上限 {_MAX_PENDING}），请稍后重试")
        _PENDING += 1
    try:
        return _GPU_EXECUTOR.submit(_task).result()
    finally:
        with _PENDING_LOCK:
            _PENDING -= 1
_PIPELINE: Any = None
_PIPELINE_KIND: str = ""
# VoxCPM2 训练音色（LoRA）：加载时预留 LoRA 结构（与训练配置 r=32 一致），按请求热切换权重。
_VOXCPM_LORA_READY: bool = False
_VOXCPM_LORA_CURRENT: str = ""
# OmniVoice 训练音色（peft 适配器，最多同时缓存 3 个）与 Qwen3-TTS 训练模型（完整权重，最多缓存 2 个）
_OMNI_PEFT: Any = None
_OMNI_ADAPTERS: List[str] = []
_QWEN_TRAINED: Dict[str, Any] = {}
def _default_voice_lora_dir(env: Optional[Dict[str, str]] = None, uid: Optional[int] = None) -> str:
    """解析当前用户私有训练音色目录（与控制面 node_access.go 保持完全一致，绝不使用公用固定路径）。"""
    src = os.environ if env is None else env
    my_uid = uid if uid is not None else (os.getuid() if hasattr(os, "getuid") else None)
    h = src.get("HOME") or ""
    h_norm = h.rstrip("/")
    hp = Path(h_norm) if h_norm else None
    if hp is not None and hp.is_absolute() and ".." not in hp.parts and not h_norm.startswith("//") and hp not in (Path("/"), Path("/tmp")) and not any(os.path.islink(str(p)) for p in (hp, *hp.parents)) and os.path.isdir(h_norm):
        if uid is not None or my_uid is None or hp.lstat().st_uid == my_uid:
            return str(hp / ".cache" / "colab-nexus" / "voice_loras")
    u = my_uid if my_uid is not None else 0
    return f"/tmp/colab-nexus-voice-loras-{u}"


VOICE_LORA_DIR = _default_voice_lora_dir()
# 加载过程中发生的降级回退说明（会在 /health 中如实上报，便于控制台识别"看似就绪实则降级"）。
_FALLBACK_NOTE: str = ""
_BUILTIN_PE_ENABLED: Optional[bool] = None
_PIPELINE_CLS_NAME: str = ""
_MODEL_INDEX_META: Dict[str, Any] = {}
_KOKORO_ZH_PIPELINE: Any = None
_KOKORO_ZH_FAIL_AT: float = 0.0
_LOAD_ERROR: Optional[str] = None
_CJK_RE = re.compile(r"[\u4e00-\u9fff]")
_DEFAULT_VOICE_ALIASES = {"", "default", "alloy", "nova", "shimmer", "echo", "onyx", "fable"}
_LYRICS_TAG_RE = re.compile(r"\[(?:verse|chorus|bridge|intro|outro|pre-chorus|interlude)\b", re.IGNORECASE)

app = FastAPI(title=f"Colab-Nexus Multimodal Server ({MODALITY})")


def _pick_torch_dtype():
    import torch
    if torch.cuda.is_available():
        major, _minor = torch.cuda.get_device_capability(0)
        return torch.bfloat16 if major >= 8 else torch.float16
    return torch.float32


def _is_sdxl_family(model_id: str, idx_cls: str = "") -> bool:
    low_id, low_cls = (model_id or "").lower(), (idx_cls or "").lower()
    return "sdxl" in low_id or "xl-turbo" in low_id or "stablediffusionxl" in low_cls


def _get_system_ram_gb() -> float:
    try:
        if os.path.isfile("/proc/meminfo"):
            with open("/proc/meminfo", "r", encoding="utf-8") as fh:
                for line in fh:
                    if line.startswith("MemTotal:"):
                        return int(line.split()[1]) / (1024.0 * 1024.0)
    except Exception:
        pass
    try:
        if hasattr(os, "sysconf"):
            pages, page_size = os.sysconf("SC_PHYS_PAGES"), os.sysconf("SC_PAGE_SIZE")
            if pages > 0 and page_size > 0:
                return (pages * page_size) / float(1024 ** 3)
    except Exception:
        pass
    return 0.0


def _has_fp16_variant_files(model_dir: str) -> bool:
    if not model_dir or not os.path.isdir(model_dir):
        return False
    try:
        for dp, _dn, fns in os.walk(str(model_dir)):
            if os.path.relpath(dp, str(model_dir)) == ".":
                continue
            for fn in fns:
                if fn.endswith(".fp16.safetensors"):
                    return True
    except OSError:
        return False
    return False


def _effective_weight_size_gb(model_dir: str, prefer_fp16: bool = False) -> float:
    if not model_dir or not os.path.isdir(model_dir):
        return 0.0
    total = 0
    try:
        for dp, _dn, fns in os.walk(str(model_dir)):
            fn_set = set(fns)
            for fn in fns:
                if prefer_fp16 and fn.endswith(".safetensors") and not fn.endswith(".fp16.safetensors"):
                    fp16_twin = fn[:-len(".safetensors")] + ".fp16.safetensors"
                    if fp16_twin in fn_set:
                        continue
                fp = os.path.join(dp, fn)
                try:
                    if not os.path.islink(fp):
                        total += os.path.getsize(fp)
                except OSError:
                    pass
    except OSError:
        return 0.0
    return total / (1024 ** 3)


def _resolve_diffusers_load_options(model_id: str, idx_cls: str, dtype: Any, torch_mod: Any, model_dir: str) -> Dict[str, Any]:
    sys_ram_gb = _get_system_ram_gb()
    is_sdxl = MODALITY == "image" and _is_sdxl_family(model_id, idx_cls)
    has_local_fp16 = _has_fp16_variant_files(model_dir)
    env_prefer_fp16 = (os.environ.get("NEXUS_MM_PREFER_FP16_VARIANT") or "").strip().lower() in {"1", "true", "yes"}
    fp16_dtype = getattr(torch_mod, "float16", dtype)
    cuda_ok = bool(hasattr(torch_mod, "cuda") and torch_mod.cuda.is_available())
    prefer_fp16_variant = bool(cuda_ok and is_sdxl and (dtype == fp16_dtype or 0.0 < sys_ram_gb <= 20.0 or has_local_fp16 or env_prefer_fp16))
    return {
        "is_sdxl": is_sdxl, "dtype": fp16_dtype if (prefer_fp16_variant and cuda_ok) else dtype,
        "prefer_fp16_variant": prefer_fp16_variant, "use_safetensors": is_sdxl,
        "low_cpu_mem_usage": is_sdxl, "sys_ram_gb": sys_ram_gb, "has_local_fp16": has_local_fp16,
    }


def _invoke_diffusers_from_pretrained(diff_cls: Any, model_dir: str, load_dtype: Any, base_kw: Dict[str, Any]) -> Any:
    try:
        return diff_cls.from_pretrained(model_dir, torch_dtype=load_dtype, trust_remote_code=TRUST_REMOTE_CODE, **base_kw)
    except TypeError as exc:
        err_l = str(exc).lower()
        if "torch_dtype" in err_l or "unexpected keyword" in err_l:
            return diff_cls.from_pretrained(model_dir, dtype=load_dtype, trust_remote_code=TRUST_REMOTE_CODE, **base_kw)
        raise


def _load_diffusers_pipeline_with_fallback(
    diff_cls: Any,
    model_dir: str,
    load_opts: Dict[str, Any],
    extra_load_kw: Dict[str, Any],
) -> Any:
    load_dtype = load_opts["dtype"]
    common_kw: Dict[str, Any] = dict(extra_load_kw)
    if load_opts.get("use_safetensors"):
        common_kw["use_safetensors"] = True
    if load_opts.get("low_cpu_mem_usage"):
        common_kw["low_cpu_mem_usage"] = True

    if load_opts.get("prefer_fp16_variant"):
        fp16_kw = dict(common_kw, variant="fp16")
        try:
            print(f"[星穹多模态] 为 SDXL 家族启用低内存半精度变体加载：dtype={load_dtype}, variant=fp16, use_safetensors=True, low_cpu_mem_usage=True", flush=True)
            return _invoke_diffusers_from_pretrained(diff_cls, model_dir, load_dtype, fp16_kw)
        except Exception as fp16_exc:
            if _is_oom_error(fp16_exc):
                _release_gpu_memory()
                raise
            print(f"[星穹多模态] 目标仓库未提供完整 fp16 变体（{type(fp16_exc).__name__}: {fp16_exc}），优雅回退无 variant 加载...", flush=True)
            del fp16_exc
            _release_gpu_memory()

    try:
        return _invoke_diffusers_from_pretrained(diff_cls, model_dir, load_dtype, common_kw)
    except Exception as sf_exc:
        if common_kw.get("use_safetensors") and not _is_oom_error(sf_exc):
            print(f"[星穹多模态] safetensors 优先加载未命中（{type(sf_exc).__name__}），回退标准权重加载...", flush=True)
            del sf_exc
            _release_gpu_memory()
            fallback_kw = {k: v for k, v in common_kw.items() if k != "use_safetensors"}
            return _invoke_diffusers_from_pretrained(diff_cls, model_dir, load_dtype, fallback_kw)
        if _is_oom_error(sf_exc):
            _release_gpu_memory()
        raise


def _read_model_index_meta(model_dir: str) -> Dict[str, Any]:
    for fname in ("modular_model_index.json", "model_index.json"):
        try:
            idx_path = Path(model_dir) / fname
            if idx_path.is_file():
                data = json.loads(idx_path.read_text(encoding="utf-8"))
                if isinstance(data, dict):
                    return data
        except Exception:
            pass
    return {}


def _read_model_index_class(model_dir: str) -> str:
    return str(_read_model_index_meta(model_dir).get("_class_name") or "").strip()


def _localize_modular_model_index(model_dir: str) -> None:
    # 防止 ModularPipeline.load_components 因 model_index.json / modular_model_index.json 硬编码远端 repo_id 而重复下载爆盘
    try:
        root = Path(model_dir).resolve()
        root_str = str(root)
        def _safe_sub_dir(sub_name: str) -> bool:
            if not sub_name or sub_name.startswith(("/", "\\")) or ".." in Path(sub_name).parts:
                return False
            sub_p = root / sub_name
            if sub_p.is_symlink() or not sub_p.is_dir():
                return False
            try:
                sub_res = sub_p.resolve()
                return os.path.commonpath([root_str, str(sub_res)]) == root_str and sub_res != root
            except (OSError, RuntimeError, ValueError):
                return False
        for fname in ("model_index.json", "modular_model_index.json"):
            idx_path = root / fname
            if idx_path.is_symlink() or not idx_path.is_file():
                continue
            data = json.loads(idx_path.read_text(encoding="utf-8"))
            if not isinstance(data, dict):
                continue
            changed = False
            for _k, spec in data.items():
                cfg = spec[2] if (isinstance(spec, list) and len(spec) >= 3 and isinstance(spec[2], dict)) else (spec if isinstance(spec, dict) else None)
                if cfg is None:
                    continue
                sub = str(cfg.get("subfolder") or "").strip()
                src = str(cfg.get("pretrained_model_name_or_path") or "").strip()
                if sub and src and src != root_str and _safe_sub_dir(sub):
                    cfg["pretrained_model_name_or_path"] = root_str
                    changed = True
            if changed:
                tmp_path = None
                try:
                    with tempfile.NamedTemporaryFile(mode="w", encoding="utf-8", dir=root_str, prefix=f".{fname}.", suffix=".tmp", delete=False) as tf:
                        tmp_path = tf.name
                        tf.write(json.dumps(data, ensure_ascii=False, indent=2))
                        tf.flush()
                        os.fsync(tf.fileno())
                    os.replace(tmp_path, idx_path)
                    tmp_path = None
                finally:
                    if tmp_path:
                        try:
                            os.unlink(tmp_path)
                        except OSError:
                            pass
                print(f"[星穹多模态] 已将 {fname} 组件路径本地化至 {root_str}，避免重复下载", flush=True)
    except Exception as exc:
        print(f"[星穹多模态] 本地化模块化索引文件遇可忽略警告：{type(exc).__name__}: {exc}", flush=True)


def _filter_kwargs_for_callable(fn: Any, raw_kwargs: Dict[str, Any]) -> Dict[str, Any]:
    try:
        sig = inspect.signature(fn)
    except (TypeError, ValueError):
        return dict(raw_kwargs)
    params = sig.parameters
    if any(p.kind == inspect.Parameter.VAR_KEYWORD for p in params.values()):
        return dict(raw_kwargs)
    return {k: v for k, v in raw_kwargs.items() if k in params}


def _align_minimax_frames(frames: int) -> int:
    # MiniMax-H3 音画旗舰硬件强约束最小 124 帧（且严格满足 17*n + 5，24fps 约 5~15 秒），自动向上钳位防新手点 49/81 帧按钮报错
    clamped = max(124, min(362, int(frames or 124)))
    n = max(7, round((clamped - 5) / 17.0))
    return int(17 * n + 5)


def _align_mod_plus_one(frames: int, step: int, lo: int, hi: int) -> int:
    clamped = max(lo, min(hi, int(frames or lo)))
    n = max(1, round((clamped - 1) / float(step)))
    val = int(step * n + 1)
    while val > hi and n > 1:
        n -= 1
        val = int(step * n + 1)
    return max(lo, val)


def _align_multiple(val: int, mult: int, lo: int = 256, hi: int = 2048) -> int:
    clamped = max(lo, min(hi, int(val)))
    return max(lo, (clamped // mult) * mult)


def _align_32(val: int, lo: int = 256, hi: int = 1344) -> int:
    return _align_multiple(val, 32, lo=lo, hi=hi)


def _dir_size_gb(root_path: str) -> float:
    total = 0
    try:
        for dp, _dn, fns in os.walk(str(root_path)):
            for fn in fns:
                fp = os.path.join(dp, fn)
                try:
                    if not os.path.islink(fp):
                        total += os.path.getsize(fp)
                except OSError:
                    pass
    except OSError:
        pass
    return total / (1024 ** 3)


_CRITICAL_PIPELINE_COMPONENTS = (
    "processor", "tokenizer", "text_encoder", "text_encoder_2", "text_encoder_3",
    "transformer", "unet", "vae", "audio_vae", "language_model", "vocoder", "condition_encoder", "rvq_depth_decoder",
)


def _assert_pipeline_components_ready(pipe: Any, kind: str, model_dir: str) -> None:
    # 通用防假就绪硬校验（BUG-91）：核验模块化管线与扩散管线所有索引声明的非空关键组件绝不为 None，杜绝静默缺包报假绿灯
    if pipe is None:
        raise RuntimeError("模型管线对象为空（None），加载未成功")
    if kind not in {"modular_minimax_h3", "modular_minimax_h3_image", "modular_flux3_distilled", "modular_flux3", "modular_minimax_music3", "diffusers"}:
        return

    declared_non_null: List[str] = []
    declared_null = set()
    if model_dir and os.path.isdir(model_dir):
        for idx_name in ("modular_model_index.json", "model_index.json"):
            idx_path = Path(model_dir) / idx_name
            if not idx_path.is_file():
                continue
            try:
                doc = json.loads(idx_path.read_text(encoding="utf-8"))
            except Exception:
                continue
            if not isinstance(doc, dict):
                continue
            for ck, spec in doc.items():
                if not isinstance(ck, str) or ck.startswith("_"):
                    continue
                if spec is None or (isinstance(spec, list) and (not spec or all(item is None for item in spec))):
                    if ck not in declared_non_null:
                        declared_null.add(ck)
                    continue
                declared_null.discard(ck)
                if ck in _CRITICAL_PIPELINE_COMPONENTS and ck not in declared_non_null:
                    declared_non_null.append(ck)
            if idx_name == "modular_model_index.json":
                break

    comps_dict = getattr(pipe, "components", None)
    opt_comps = set(getattr(pipe, "_optional_components", None) or ()) if kind == "diffusers" else set()
    def _is_optional_missing(ck_name: str) -> bool:
        if ck_name not in opt_comps:
            return False
        if not model_dir:
            return True
        sub_dir = Path(model_dir) / ck_name
        if not sub_dir.is_dir():
            return True
        has_w = globals().get("_subdir_has_model_weights")
        return callable(has_w) and not has_w(sub_dir)
    missing: List[str] = []

    if isinstance(comps_dict, dict):
        for ck in declared_non_null:
            val = comps_dict.get(ck) if ck in comps_dict else getattr(pipe, ck, None)
            if val is None and not _is_optional_missing(ck) and ck not in missing:
                missing.append(ck)
        for ck in _CRITICAL_PIPELINE_COMPONENTS:
            if ck in declared_null or _is_optional_missing(ck):
                continue
            if ck in comps_dict and comps_dict.get(ck) is None and ck not in missing:
                missing.append(ck)
    else:
        for ck in declared_non_null:
            if getattr(pipe, ck, None) is None and not _is_optional_missing(ck) and ck not in missing:
                missing.append(ck)

    if kind == "modular_minimax_h3":
        for req_ck in ("processor", "text_encoder", "transformer", "vae"):
            has_slot = (isinstance(comps_dict, dict) and req_ck in comps_dict) or hasattr(pipe, req_ck)
            val = comps_dict.get(req_ck) if (isinstance(comps_dict, dict) and req_ck in comps_dict) else getattr(pipe, req_ck, None)
            if has_slot and val is None and req_ck not in missing:
                missing.append(req_ck)
    elif kind in {"modular_minimax_h3_image", "modular_flux3_distilled", "modular_flux3"}:
        for req_ck in ("text_encoder", "transformer", "vae"):
            has_slot = (isinstance(comps_dict, dict) and req_ck in comps_dict) or hasattr(pipe, req_ck)
            val = comps_dict.get(req_ck) if (isinstance(comps_dict, dict) and req_ck in comps_dict) else getattr(pipe, req_ck, None)
            if has_slot and val is None and req_ck not in missing:
                missing.append(req_ck)
    elif kind == "modular_minimax_music3":
        for req_ck in ("condition_encoder", "language_model", "vae", "vocoder"):
            has_slot = (isinstance(comps_dict, dict) and req_ck in comps_dict) or hasattr(pipe, req_ck)
            val = comps_dict.get(req_ck) if (isinstance(comps_dict, dict) and req_ck in comps_dict) else getattr(pipe, req_ck, None)
            if has_slot and val is None and req_ck not in missing:
                missing.append(req_ck)

    if missing:
        raise RuntimeError(
            "核心组件加载失败（为 None）："
            + ", ".join(missing)
            + "，请检查是否缺少 torchvision / torchaudio / pillow / einops 等运行依赖"
        )

