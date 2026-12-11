import os
import sys


native_kv = os.environ.get("NEXUS_VLLM_SELECTED_QUANT") == "bf16_nvfp4_kv"
try:
    import torch

    capability = torch.cuda.get_device_capability(0) if torch.cuda.is_available() else None
    if native_kv and capability != (12, 0):
        raise RuntimeError("NVFP4 缓存档需要 G4 / RTX PRO 6000 Blackwell（SM120）")
    if capability is not None and capability[0] < 8:
        sys.exit(20)
except Exception as exc:
    if native_kv:
        print(f"[显卡不兼容] 无法确认 NVFP4 缓存所需硬件：{exc}", file=sys.stderr)
        sys.exit(21)
