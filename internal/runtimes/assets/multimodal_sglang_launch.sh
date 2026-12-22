# 星穹算力台二代：SGLang Omni 多模型统一拉起片段（支持 Drama 3 / ZONOS3-Mini / Ming-3.0-tts / Fish S2-Pro / VoxCPM2 / Qwen3-TTS / Fun-CosyVoice3）
SGL_OMNI_BIN=""
if [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] && [ -x "$NEXUS_ENV_ROOT/bin/sgl-omni" ]; then
  SGL_OMNI_BIN="$NEXUS_ENV_ROOT/bin/sgl-omni"
fi
if [ -z "$SGL_OMNI_BIN" ]; then
  SGL_OMNI_BIN="$(command -v sgl-omni || true)"
fi
if [ -z "$SGL_OMNI_BIN" ]; then
  echo "[星穹音频] 错误：未找到 sgl-omni 可执行文件" >&2
  exit 1
fi
SGL_REPO_DIR="${NEXUS_SGLANG_OMNI_DIR:-}"
SGL_KIND="$(printf '%s' "${NEXUS_MM_PIPELINE_KIND:-}" | tr '[:upper:]' '[:lower:]')"
SGL_ARGS=()
if [ "$SGL_KIND" = "voxcpm2_sglang_omni" ]; then
  SGL_CFG="${NEXUS_RUN_DIR}/sgl_voxcpm2_${NEXUS_MM_PORT}.yaml"
  rm -f "$SGL_CFG"
  "$NEXUS_MM_PY" - "$SGL_CFG" "$NEXUS_MM_LOCAL_DIR" <<'__NEXUS_SGL_VOX_CFG__'
import json, os, sys
from pathlib import Path
out_p, mdir = Path(sys.argv[1]), sys.argv[2]
text = "config_cls: VoxCPM2PipelineConfig\nmodel_path: " + json.dumps(mdir, ensure_ascii=False) + "\n"
out_p.write_text(text, encoding="utf-8")
if os.name == "posix":
    os.chmod(out_p, 0o600)
__NEXUS_SGL_VOX_CFG__
  SGL_ARGS+=(--config "$SGL_CFG" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
elif [ "$SGL_KIND" = "qwen3_tts_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ -n "$SGL_REPO_DIR" ] && [ -f "$SGL_REPO_DIR/examples/configs/qwen3_tts_1_7b_customvoice.yaml" ]; then
    SGL_ARGS+=(--config "$SGL_REPO_DIR/examples/configs/qwen3_tts_1_7b_customvoice.yaml")
  fi
elif [ "$SGL_KIND" = "fish_s2_pro" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ -n "$SGL_REPO_DIR" ] && [ -f "$SGL_REPO_DIR/examples/configs/s2pro_tts.yaml" ]; then
    SGL_ARGS+=(--config "$SGL_REPO_DIR/examples/configs/s2pro_tts.yaml")
  fi
  _sgl_tot_mib="$(nvidia-smi --query-gpu=memory.total --format=csv,noheader,nounits 2>/dev/null | head -n 1 | tr -dc '0-9' || true)"
  if [ -n "$_sgl_tot_mib" ] && [ "$_sgl_tot_mib" -lt 26000 ] 2>/dev/null; then
    echo "[星穹音频] 检测到 24GB 级显卡（${_sgl_tot_mib} MiB），自动为 Fish S2-Pro 将参考音频编码改走 CPU 以留足双自回归显存"
    SGL_ARGS+=(--preprocessing.gpu null --preprocessing.total_reserve_bytes null)
  fi
elif [ "$SGL_KIND" = "drama3_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT" --tts_engine.gpu_memory_fraction 0.62 --vocoder.gpu_memory_fraction 0.2)
else
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
fi
if [ "$SGL_KIND" = "cosyvoice3_sglang_omni" ] && [ -n "${NEXUS_COSYVOICE_SGL_DIR:-}" ] && [ -d "${NEXUS_COSYVOICE_SGL_DIR}" ]; then
  export PYTHONPATH="${NEXUS_COSYVOICE_SGL_DIR}:${NEXUS_COSYVOICE_SGL_DIR}/third_party/Matcha-TTS:${PYTHONPATH:-}"
fi
if "$SGL_OMNI_BIN" serve --help 2>&1 | grep -q -- "--model-name"; then
  SGL_ARGS+=(--model-name "$NEXUS_MM_REPO")
fi
unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
echo "[星穹音频] 权重已就绪，正在拉起 SGLang Omni（kind=${SGL_KIND:-auto}，127.0.0.1:${NEXUS_MM_PORT}）..."
trap - EXIT
exec "$SGL_OMNI_BIN" serve "${SGL_ARGS[@]}"
