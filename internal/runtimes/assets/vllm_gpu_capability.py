import os
import sys


native_kv = os.environ.get("NEXUS_VLLM_SELECTED_QUANT") == "bf16_nvfp4_kv"
kv_dtype = (os.environ.get("NEXUS_VLLM_KV_DTYPE") or "").strip().lower()
try:
    import torch

    capability = torch.cuda.get_device_capability(0) if torch.cuda.is_available() else None
    if native_kv and capability != (12, 0):
        raise RuntimeError("NVFP4 缓存档需要 G4 / RTX PRO 6000 Blackwell（SM120）")
    if kv_dtype == "nvfp4" and (capability is None or capability[0] < 10):
        raise RuntimeError("NVFP4 键值缓存需要 NVIDIA Blackwell（G4 / SM100+）架构显卡")
    if kv_dtype == "fp8" and capability is not None and capability[0] < 8:
        raise RuntimeError("FP8 键值缓存需要算力 >= 8.0（L4 / A100 / H100 / G4）显卡")
    if capability is not None and capability[0] < 8:
        sys.exit(20)
except Exception as exc:
    if native_kv or kv_dtype in ("nvfp4", "fp8"):
        print(f"[显卡不兼容] 无法确认低精度缓存所需硬件：{exc}", file=sys.stderr)
        sys.exit(21)
