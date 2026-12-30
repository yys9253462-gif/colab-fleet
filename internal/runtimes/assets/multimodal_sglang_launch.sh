# 星穹算力台二代：SGLang Omni 多模型统一拉起片段（按锁版 43ec4836 精确 stage_name 全面封顶显存与并发参数）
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
SGL_REPO_LOW="$(printf '%s' "${NEXUS_MM_REPO:-}" | tr '[:upper:]' '[:lower:]')"
_sgl_tot_mib="$(nvidia-smi --query-gpu=memory.total --format=csv,noheader,nounits 2>/dev/null | head -n 1 | tr -dc '0-9' || true)"
_sgl_is_24g="0"
_sgl_is_large="0"
if [ -n "$_sgl_tot_mib" ]; then
  if [ "$_sgl_tot_mib" -lt 26000 ] 2>/dev/null; then _sgl_is_24g="1"; else _sgl_is_large="1"; fi
fi
_sgl_co_res="0"
case "$(printf '%s' "${NEXUS_MM_CO_RESIDENT:-0}" | tr '[:upper:]' '[:lower:]')" in 1|true|on|yes) _sgl_co_res="1" ;; esac
_sgl_max_seqs="${NEXUS_MM_MAX_NUM_SEQS:-}"
case "$_sgl_max_seqs" in ''|*[!0-9]*) _sgl_max_seqs=0 ;; esac
if [ "$_sgl_max_seqs" -lt 1 ] || [ "$_sgl_max_seqs" -gt 64 ]; then _sgl_max_seqs=0; fi
if [ -n "${NEXUS_MM_QUANT_TAG:-}" ] && [ "$(printf '%s' "$NEXUS_MM_QUANT_TAG" | tr '[:upper:]' '[:lower:]')" = "fp8" ]; then
  echo "[星穹音频] 提示：锁版 sglang-omni 当前语音权重按原生 BF16 引擎加载，忽略静态 quant_tag=fp8 防无效参数报错"
fi
# 按目标绝对显存需求动态折算大卡安全显存封顶比例，防止轻量语音模型在 40G/80G/96G 大卡上默认霸占整卡显存。
_nexus_sgl_cap_frac() {
  awk -v tot="${_sgl_tot_mib:-0}" -v tgt="$1" -v lo="$2" -v hi="$3" 'BEGIN{
    if (tot+0 <= 0) { printf "%.2f", hi+0; exit }
    f = (tgt+0) / (tot+0); if (f < lo+0) f = lo+0; if (f > hi+0) f = hi+0; printf "%.2f", f
  }'
}
_nexus_sgl_co_frac() {
  local solo="$1" co="$2"
  if [ "$_sgl_co_res" = "1" ]; then printf '%s' "$co"; else printf '%s' "$solo"; fi
}
_nexus_sgl_pick_req() {
  local def_v="$1" cap_v="$2" v="$1"
  if [ "$_sgl_max_seqs" -gt 0 ]; then
    v="$_sgl_max_seqs"
    if [ "$cap_v" -gt 0 ] && [ "$v" -gt "$cap_v" ]; then v="$cap_v"; fi
  fi
  printf '%s' "$v"
}
_nexus_write_sgl_cfg() {
  local _cfg_path="$1" _cfg_cls="$2" _cfg_mdir="$3"
  rm -f "$_cfg_path"
  "$NEXUS_MM_PY" - "$_cfg_path" "$_cfg_cls" "$_cfg_mdir" <<'__NEXUS_SGL_CFG__'
import json, os, sys
from pathlib import Path
out_p, cls_name, mdir = Path(sys.argv[1]), sys.argv[2], sys.argv[3]
text = f"config_cls: {cls_name}\nmodel_path: " + json.dumps(mdir, ensure_ascii=False) + "\n"
out_p.write_text(text, encoding="utf-8")
if os.name == "posix":
    os.chmod(out_p, 0o600)
__NEXUS_SGL_CFG__
}
SGL_ARGS=()
if [ "$SGL_KIND" = "voxcpm2_sglang_omni" ]; then
  SGL_CFG="${NEXUS_RUN_DIR}/sgl_voxcpm2_${NEXUS_MM_PORT}.yaml"
  _nexus_write_sgl_cfg "$SGL_CFG" "VoxCPM2PipelineConfig" "$NEXUS_MM_LOCAL_DIR"
  SGL_ARGS+=(--config "$SGL_CFG" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.45 0.35)"
    _sgl_req="$(_nexus_sgl_pick_req 8 16)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 24GB 级显卡（${_sgl_tot_mib} MiB）：VoxCPM2 显存静态池封顶 ${_sgl_frac}，并发上限 ${_sgl_req}（图批 ${_sgl_bs}）"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 12000 0.14 0.45)"
    _sgl_req="$(_nexus_sgl_pick_req 12 64)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 高显存显卡（${_sgl_tot_mib} MiB）：VoxCPM2 按 12 GiB 折算封顶 ${_sgl_frac}（并发 ${_sgl_req}，图批 ${_sgl_bs}）"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "qwen3_tts_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  _q3_yaml="qwen3_tts_1_7b_customvoice.yaml"
  case "$SGL_REPO_LOW" in
    *voicedesign*) _q3_yaml="qwen3_tts_1_7b_voicedesign.yaml" ;;
    *-base*|*_base*) _q3_yaml="qwen3_tts_1_7b.yaml" ;;
  esac
  if [ -n "$SGL_REPO_DIR" ] && [ -f "$SGL_REPO_DIR/examples/configs/${_q3_yaml}" ]; then
    SGL_ARGS+=(--config "$SGL_REPO_DIR/examples/configs/${_q3_yaml}")
  fi
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.35 0.28)"
    _sgl_req="$(_nexus_sgl_pick_req 8 24)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 24GB 级显卡（${_sgl_tot_mib} MiB）：Qwen3-TTS 1.7B 显存封顶 ${_sgl_frac}，并发上限 ${_sgl_req}（图批 ${_sgl_bs}）"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 10000 0.12 0.35)"
    _sgl_req="$(_nexus_sgl_pick_req 16 64)"; _sgl_bs="$_sgl_req"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "qwen3_tts_06b_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  _q3s_yaml="qwen3_tts_0_6b.yaml"
  case "$SGL_REPO_LOW" in *customvoice*) _q3s_yaml="qwen3_tts_0_6b_customvoice.yaml" ;; esac
  if [ -n "$SGL_REPO_DIR" ] && [ -f "$SGL_REPO_DIR/examples/configs/${_q3s_yaml}" ]; then
    SGL_ARGS+=(--config "$SGL_REPO_DIR/examples/configs/${_q3s_yaml}")
  fi
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.25 0.20)"
    _sgl_req="$(_nexus_sgl_pick_req 12 32)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 24GB 级显卡（${_sgl_tot_mib} MiB）：Qwen3-TTS 0.6B 显存封顶 ${_sgl_frac}，并发上限 ${_sgl_req}（图批 ${_sgl_bs}）"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 7000 0.10 0.25)"
    _sgl_req="$(_nexus_sgl_pick_req 24 64)"; _sgl_bs="$_sgl_req"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "cosyvoice3_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.35 0.28)"
    _sgl_req="$(_nexus_sgl_pick_req 8 24)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 24GB 级显卡（${_sgl_tot_mib} MiB）：Fun-CosyVoice3 显存封顶 ${_sgl_frac}，并发上限 ${_sgl_req}（图批 ${_sgl_bs}）"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 10000 0.12 0.35)"
    _sgl_req="$(_nexus_sgl_pick_req 16 64)"; _sgl_bs="$_sgl_req"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "dots_tts_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ -n "$SGL_REPO_DIR" ] && [ -f "$SGL_REPO_DIR/examples/configs/dots_tts.yaml" ]; then
    SGL_ARGS+=(--config "$SGL_REPO_DIR/examples/configs/dots_tts.yaml")
  fi
  # dots.tts-mf 在 sglang-omni 43ec4836 中的精确引擎阶段名为 latent_engine（L4 实测权重占 4.27GB，最低门槛 >0.204）
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.30 0.26)"
    _sgl_req="$(_nexus_sgl_pick_req 8 16)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 24GB 级显卡（${_sgl_tot_mib} MiB）：dots.tts-mf 显存封顶 ${_sgl_frac}（stage=latent_engine），并发 ${_sgl_req}（图批 ${_sgl_bs}）"
    SGL_ARGS+=(--latent_engine.engine.mem_fraction_static "$_sgl_frac" --latent_engine.engine.max_running_requests "$_sgl_req" --latent_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="0.30"
    _sgl_req="$(_nexus_sgl_pick_req 8 64)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 高显存显卡（${_sgl_tot_mib} MiB）：dots.tts-mf 显存封顶 ${_sgl_frac}（stage=latent_engine），并发 ${_sgl_req}（图批 ${_sgl_bs}）"
    SGL_ARGS+=(--latent_engine.engine.mem_fraction_static "$_sgl_frac" --latent_engine.engine.max_running_requests "$_sgl_req" --latent_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "fun_asr_nano_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  # Fun-ASR-Nano 在 sglang-omni 43ec4836 中的精确引擎阶段名为 asr
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.30 0.22)"
    _sgl_req="$(_nexus_sgl_pick_req 16 32)"
    echo "[星穹音频] 24GB 级显卡（${_sgl_tot_mib} MiB）：Fun-ASR-Nano 显存封顶 ${_sgl_frac}（stage=asr），并发上限 ${_sgl_req}"
    SGL_ARGS+=(--asr.engine.mem_fraction_static "$_sgl_frac" --asr.engine.max_running_requests "$_sgl_req")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 8000 0.10 0.30)"
    _sgl_req="$(_nexus_sgl_pick_req 24 64)"
    SGL_ARGS+=(--asr.engine.mem_fraction_static "$_sgl_frac" --asr.engine.max_running_requests "$_sgl_req")
  fi
elif [ "$SGL_KIND" = "zonos3_mini" ]; then
  SGL_CFG="${NEXUS_RUN_DIR}/sgl_zonos3_${NEXUS_MM_PORT}.yaml"
  _nexus_write_sgl_cfg "$SGL_CFG" "Zonos3PipelineConfig" "$NEXUS_MM_LOCAL_DIR"
  SGL_ARGS+=(--config "$SGL_CFG" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.65 0.45)"
    _sgl_req="$(_nexus_sgl_pick_req 8 16)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 检测到 24GB 级显卡（${_sgl_tot_mib} MiB），自动为 ZONOS3-Mini 调整引擎显存配额至 ${_sgl_frac} 并设定并发上限 ${_sgl_req}（图批 ${_sgl_bs}）"
    SGL_ARGS+=(--tts_engine.gpu_memory_fraction "$_sgl_frac" --tts_engine.factory.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 16000 0.18 0.65)"
    _sgl_req="$(_nexus_sgl_pick_req 16 64)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 检测到高显存显卡（${_sgl_tot_mib} MiB），自动为 ZONOS3-Mini 按 16 GiB 目标折算显存封顶 ${_sgl_frac}（并发上限 ${_sgl_req}，图批 ${_sgl_bs}），防止霸占整卡"
    SGL_ARGS+=(--tts_engine.gpu_memory_fraction "$_sgl_frac" --tts_engine.factory.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "ming3_tts" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.35 0.28)"
    _sgl_req="$(_nexus_sgl_pick_req 8 16)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 检测到 24GB 级显卡（${_sgl_tot_mib} MiB），自动为 Ming-3.0-tts 收紧引擎静态显存比例至 ${_sgl_frac}（并发上限 ${_sgl_req}）并卸载预处理"
    SGL_ARGS+=(--preprocessing.gpu null --tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 10000 0.12 0.35)"
    _sgl_req="$(_nexus_sgl_pick_req 16 64)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 检测到高显存显卡（${_sgl_tot_mib} MiB），自动为 Ming-3.0-tts 按 10 GiB 静态池目标折算封顶 ${_sgl_frac}（并发上限 ${_sgl_req}，图批 ${_sgl_bs}），防止霸占整卡"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "fish_s2_pro" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
  if [ -n "$SGL_REPO_DIR" ] && [ -f "$SGL_REPO_DIR/examples/configs/s2pro_tts.yaml" ]; then
    SGL_ARGS+=(--config "$SGL_REPO_DIR/examples/configs/s2pro_tts.yaml")
  fi
  if [ "$_sgl_is_24g" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_co_frac 0.55 0.45)"
    _sgl_req="$(_nexus_sgl_pick_req 4 8)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 检测到 24GB 级显卡（${_sgl_tot_mib} MiB），自动为 Fish S2-Pro 将参考音编码移至 CPU 并锁定引擎静态显存比例 ${_sgl_frac}（并发上限 ${_sgl_req}）"
    SGL_ARGS+=(--preprocessing.gpu null --preprocessing.total_reserve_bytes null --tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  elif [ "$_sgl_is_large" = "1" ]; then
    _sgl_frac="$(_nexus_sgl_cap_frac 16000 0.18 0.55)"
    _sgl_req="$(_nexus_sgl_pick_req 8 64)"; _sgl_bs="$_sgl_req"
    echo "[星穹音频] 检测到高显存显卡（${_sgl_tot_mib} MiB），自动为 Fish S2-Pro 按 16 GiB 静态池目标折算封顶 ${_sgl_frac}（并发上限 ${_sgl_req}，图批 ${_sgl_bs}），防止霸占整卡"
    SGL_ARGS+=(--tts_engine.engine.mem_fraction_static "$_sgl_frac" --tts_engine.engine.max_running_requests "$_sgl_req" --tts_engine.engine.cuda_graph_max_bs "$_sgl_bs")
  fi
elif [ "$SGL_KIND" = "drama3_sglang_omni" ]; then
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT" --tts_engine.gpu_memory_fraction 0.62 --vocoder.gpu_memory_fraction 0.2)
else
  SGL_ARGS+=(--model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT")
fi
if [ "$SGL_KIND" = "cosyvoice3_sglang_omni" ] && [ -n "${NEXUS_COSYVOICE_SGL_DIR:-}" ] && [ -d "${NEXUS_COSYVOICE_SGL_DIR}" ]; then
  export PYTHONPATH="${NEXUS_COSYVOICE_SGL_DIR}:${NEXUS_COSYVOICE_SGL_DIR}/third_party/Matcha-TTS:${PYTHONPATH:-}"
fi
if "$SGL_OMNI_BIN" serve --help 2>&1 | sed 's/\x1b\[[0-9;]*m//g' | grep -q -- "--model-name"; then
  SGL_ARGS+=(--model-name "$NEXUS_MM_REPO")
fi
unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
echo "[星穹音频] 权重已就绪，正在拉起 SGLang Omni（kind=${SGL_KIND:-auto}，127.0.0.1:${NEXUS_MM_PORT}）..."
trap - EXIT
exec "$SGL_OMNI_BIN" serve "${SGL_ARGS[@]}"
