# 阶段 D：FlashAttention2 核函数真机 PTX 自检 + FlashInfer 官方预编译 CUBIN 核函数预拉取
if python3 -c "import vllm" >/dev/null 2>&1; then
  NEXUS_FA_PROBE_RC=0
  NEXUS_VLLM_DTYPE="$NEXUS_VLLM_DTYPE" python3 - <<'__NEXUS_VLLM_FA_PROBE__' || NEXUS_FA_PROBE_RC=$?
import os, sys
try:
    import torch
    if not torch.cuda.is_available(): sys.exit(0)
    major, _ = torch.cuda.get_device_capability(0)
    dt = torch.float16 if (major < 8 or os.environ.get("NEXUS_VLLM_DTYPE") == "float16") else torch.bfloat16
    from vllm.vllm_flash_attn import flash_attn_varlen_func
    q, k, v = [torch.randn(16, 4, 64, device="cuda", dtype=dt) for _ in range(3)]
    cu = torch.tensor([0, 16], device="cuda", dtype=torch.int32)
    flash_attn_varlen_func(q, k, v, max_seqlen_q=16, cu_seqlens_q=cu, max_seqlen_k=16, cu_seqlens_k=cu, fa_version=2)
    torch.cuda.synchronize()
except Exception as exc:
    if any(k in str(exc).lower() for k in ("unsupported toolchain", "unsupportedptxversion", "no kernel image", "ptx")):
        sys.exit(30)
sys.exit(0)
__NEXUS_VLLM_FA_PROBE__
  if [ "$NEXUS_FA_PROBE_RC" -eq 30 ]; then
    NEXUS_VLLM_HELP=$(python3 -m vllm.entrypoints.openai.api_server --help 2>/dev/null || true)
    printf "%s" "$NEXUS_VLLM_HELP" | grep -q -- "--mm-encoder-attn-backend" && NEXUS_VLLM_MM_ATTN_ARGS="--mm-encoder-attn-backend TORCH_SDPA" || true
    printf "%s" "$NEXUS_VLLM_HELP" | grep -q -- "--attention-backend" && NEXUS_VLLM_ATTN_ARGS="--attention-backend TRITON_ATTN" || true
    echo "[CUDA核自愈] 已自动切换兼容注意力后端：${NEXUS_VLLM_MM_ATTN_ARGS} ${NEXUS_VLLM_ATTN_ARGS}"
  fi
  if command -v flashinfer >/dev/null 2>&1; then
    echo "[核函数预热] 检测到 flashinfer，正在预拉取官方预编译 CUBIN 核函数（跳过漫长现场编译）..."
    if command -v timeout >/dev/null 2>&1; then timeout 120 flashinfer download-kernels || true; else flashinfer download-kernels || true; fi
  fi
fi
