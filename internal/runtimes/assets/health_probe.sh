#!/usr/bin/env bash
# 星穹算力台二代：纯只读远端模型就绪度与实时显卡遥测探针（含 nvidia-smi 显存/算力/温度）
umask 077
PORT={{PORT}}
HPATH='{{HEALTH_PATH}}'
EXPECTED_LOG='{{EXPECTED_LOG}}'
_nh="${HOME:-}"; while [ "$_nh" != "/" ] && [ "${_nh%/}" != "$_nh" ]; do _nh="${_nh%/}"; done
_nexus_home_ok=0
if [ -z "${NEXUS_RUN_DIR:-}" ]; then
  if [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ]; then
    NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"
    _nexus_home_ok=1
  else
    NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"
  fi
fi
_nr="$NEXUS_RUN_DIR"; while [ "$_nr" != "/" ] && [ "${_nr%/}" != "$_nr" ]; do _nr="${_nr%/}"; done
NEXUS_PROBE_TMP=""
if [ "$_nr" != "" ] && [ "$_nr" != "/" ] && [ "$_nr" != "/tmp" ] && [ ! -L "$NEXUS_RUN_DIR" ]; then
  if [ "$_nexus_home_ok" = "1" ]; then
    _ok=1
    for _nd in "$_nh/.cache" "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"; do
      if [ -L "$_nd" ]; then _ok=0; break; fi
      [ -e "$_nd" ] || mkdir -m 700 "$_nd" 2>/dev/null || true
      if [ ! -d "$_nd" ] || [ -L "$_nd" ] || [ ! -O "$_nd" ]; then _ok=0; break; fi
    done
    [ "$_ok" = "1" ] && chmod 700 "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR" 2>/dev/null || true
  else
    [ -e "$NEXUS_RUN_DIR" ] || mkdir -m 700 "$NEXUS_RUN_DIR" 2>/dev/null || true
    [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" 2>/dev/null || true
  fi
fi
if [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  NEXUS_PROBE_TMP=$(mktemp -d "${NEXUS_RUN_DIR}/probe.XXXXXX" 2>/dev/null || true)
fi
if [ -z "$NEXUS_PROBE_TMP" ]; then
  NEXUS_PROBE_TMP=$(mktemp -d 2>/dev/null || true)
fi
RESP_FILE="${NEXUS_PROBE_TMP}/resp.tmp"
trap 'rm -rf "$NEXUS_PROBE_TMP" 2>/dev/null || true' EXIT

# 收集自身与 8 层祖先进程号白名单，先于内嵌测速脚本做存活判定，彻底避免 ps 行宽截断时自匹配假存活。
NEXUS_SELF=$$
NEXUS_ANCESTORS=" $$ "
_nexus_p=$$
for _nexus_i in 1 2 3 4 5 6 7 8; do
  _nexus_p=$(ps -o ppid= -p "$_nexus_p" 2>/dev/null | tr -d ' ' || true)
  case "$_nexus_p" in ''|0|1|*[!0-9]*) break ;; esac
  NEXUS_ANCESTORS="$NEXUS_ANCESTORS$_nexus_p "
done
PROC_ALIVE=0
if (command -v ss >/dev/null 2>&1 && ss -ltn 2>/dev/null | grep -qE "[:.]${PORT}[[:space:]]") \
   || ps -ef 2>/dev/null | awk -v anc="$NEXUS_ANCESTORS" -v self="$NEXUS_SELF" '!index(anc, " " $2 " ") && $3 != self' | grep -E "vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_custom_runner_|nexus_asr_server_|uvicorn|sglang|ollama|nexus_" | grep -qE "(--port[= ]*${PORT}|-p[= ]*${PORT}|:${PORT}|_${PORT}\.log|nexus_gguf_runner_${PORT}\.sh|nexus_mm_runner_${PORT}\.sh|nexus_mm_server_${PORT}\.py|nexus_vllm_runner_${PORT}\.sh|nexus_custom_runner_${PORT}\.sh|nexus_asr_server_${PORT}\.py)([^0-9]|$)"; then
  PROC_ALIVE=1
fi

HTTP_CODE=$(curl --noproxy '*' -sS -o "$RESP_FILE" -w '%{http_code}' --max-time 5 "http://127.0.0.1:${PORT}${HPATH}" 2>/dev/null) || HTTP_CODE="000"
[ -z "$HTTP_CODE" ] && HTTP_CODE="000"
if [ "$HTTP_CODE" = "404" ] || [ "$HTTP_CODE" = "405" ]; then
  ALT_CODE=$(curl --noproxy '*' -sS -o "$RESP_FILE" -w '%{http_code}' --max-time 3 "http://127.0.0.1:${PORT}/health" 2>/dev/null) || ALT_CODE="000"
  [ "$ALT_CODE" = "200" ] && HTTP_CODE="200"
fi
echo "__NEXUS_HTTP__:${HTTP_CODE}"
if [ "$HTTP_CODE" = "200" ] && [ -s "$RESP_FILE" ]; then
  NEXUS_RESP_FILE="$RESP_FILE" NEXUS_SPEED_PORT="$PORT" NEXUS_SPEED_ENGINE='{{SPEED_ENGINE}}' NEXUS_SPEED_MODEL='{{SPEED_MODEL}}' python3 - <<'__NEXUS_PARSE_MODELS__' 2>/dev/null || true
{{MODEL_SPEED_PROBE_PY}}
__NEXUS_PARSE_MODELS__
fi
echo "__NEXUS_ALIVE__:${PROC_ALIVE}"
LOG_FILE=""
if [ -n "$EXPECTED_LOG" ]; then
  _exp_base="${EXPECTED_LOG##*/}"
  _priv_log="${NEXUS_RUN_DIR}/${_exp_base}"
  if [ -r "$_priv_log" ] && [ ! -L "$_priv_log" ] && [ -O "$_priv_log" ]; then
    LOG_FILE="$_priv_log"
  elif [ -r "$EXPECTED_LOG" ] && [ ! -L "$EXPECTED_LOG" ] && [ -O "$EXPECTED_LOG" ]; then
    LOG_FILE="$EXPECTED_LOG"
  fi
fi
if [ -z "$EXPECTED_LOG" ] && [ -z "$LOG_FILE" ]; then
  for _cand in $(ls -1t "${NEXUS_RUN_DIR}"/nexus_vllm_${PORT}.log "${NEXUS_RUN_DIR}"/nexus_gguf_${PORT}.log "${NEXUS_RUN_DIR}"/nexus_mm_${PORT}.log "${NEXUS_RUN_DIR}"/nexus_custom_${PORT}.log "${NEXUS_RUN_DIR}"/nexus_*_${PORT}.log /tmp/nexus_vllm_${PORT}.log /tmp/nexus_gguf_${PORT}.log /tmp/nexus_mm_${PORT}.log /tmp/nexus_custom_${PORT}.log /tmp/nexus_*_${PORT}.log 2>/dev/null); do
    if [ -r "$_cand" ] && [ ! -L "$_cand" ] && [ -O "$_cand" ]; then
      LOG_FILE="$_cand"
      break
    fi
  done
fi
echo "__NEXUS_LOG_START__"
if [ -n "$LOG_FILE" ] && [ -r "$LOG_FILE" ] && [ ! -L "$LOG_FILE" ]; then
  if [ "$PROC_ALIVE" = "0" ] && [ "$HTTP_CODE" != "200" ]; then
    # vLLM 的分词器原因位于多行异常中间。保留一条内层原因，避免被后续各进程的退出报错挤出十行窗口。
    ERR_HITS=$(awk '
      /instantiate the backend tokenizer|分词器(预检|检查)失败/ { root = $0; next }
      /sentencepiece or tiktoken installed to convert/ { hint = $0; next }
      /Engine core initialization failed/ { next }
      /OOMKilled|ReadTimeoutError|No matching distribution found|RuntimeError|ValueError|OutOfMemoryError|CUDA error|cudaError|AssertionError|ImportError|ModuleNotFoundError|GatedRepo|401 Client Error|403 Client Error|No space left|Address already in use|Errno 98|显卡不兼容|磁盘空间不足拦截|FAILED/ {
        lines[n % 10] = $0; n++
      }
      END {
        if (!root) root = hint
        limit = root ? 9 : 10
        for (i = (n > limit ? n - limit : 0); i < n; i++) print lines[i % 10]
        if (root) print root
      }
    ' "$LOG_FILE" 2>/dev/null || true)
    if [ -n "$ERR_HITS" ]; then
      printf '%s\n' "$ERR_HITS"
      echo "--- 日志末尾 ---"
    fi
    tail -n 40 "$LOG_FILE" 2>/dev/null | tr '\r' '\n' | tail -n 18 || true
  else
    tail -n 60 "$LOG_FILE" 2>/dev/null | tr '\r' '\n' | tail -n 30 || true
  fi
  printf '\n'
fi
echo "__NEXUS_LOG_END__"
GPU_LINE=$(nvidia-smi --query-gpu=memory.total,memory.used,utilization.gpu,temperature.gpu --format=csv,noheader,nounits 2>/dev/null | head -n 1 || true)
if [ -n "$GPU_LINE" ]; then
  echo "__NEXUS_GPU__:${GPU_LINE}"
fi
