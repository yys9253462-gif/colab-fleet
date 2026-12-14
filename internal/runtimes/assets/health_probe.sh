#!/usr/bin/env bash
# 星穹算力台二代：纯只读远端模型就绪度与实时显卡遥测探针（含 nvidia-smi 显存/算力/温度）
umask 077
PORT={{PORT}}
HPATH='{{HEALTH_PATH}}'
EXPECTED_LOG='{{EXPECTED_LOG}}'
{{RUN_PATH}}
_nexus_home_ok=0
if [ -z "${NEXUS_RUN_DIR:-}" ]; then
  if [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ]; then
    NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"
    _nexus_home_ok=1
  else
    NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"
  fi
fi
NEXUS_PROBE_TMP=""
_nexus_run_ok=0
if _nexus_safe_path "$NEXUS_RUN_DIR"; then
  if [ "$_nexus_home_ok" = "1" ]; then
    _ok=1
    for _nd in "$_nh/.cache" "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"; do
      if [ -L "$_nd" ]; then _ok=0; break; fi
      [ -e "$_nd" ] || mkdir -m 700 "$_nd" 2>/dev/null || true
      if [ ! -d "$_nd" ] || [ -L "$_nd" ] || [ ! -O "$_nd" ]; then _ok=0; break; fi
    done
    [ "$_ok" = "1" ] && chmod 700 "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR" 2>/dev/null && _nexus_run_ok=1
  else
    [ -e "$NEXUS_RUN_DIR" ] || mkdir -m 700 "$NEXUS_RUN_DIR" 2>/dev/null || true
    [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" 2>/dev/null && _nexus_run_ok=1
  fi
fi
if [ "$_nexus_run_ok" = 1 ] && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  NEXUS_PROBE_TMP=$(mktemp -d "${NEXUS_RUN_DIR}/probe.XXXXXX" 2>/dev/null || true)
fi
if [ -z "$NEXUS_PROBE_TMP" ]; then
  NEXUS_PROBE_TMP=$(mktemp -d 2>/dev/null || true)
fi
# 磁盘满时只丢弃响应体，仍返回状态、进程、日志与 GPU 观测。
RESP_FILE=/dev/null
if [ -n "$NEXUS_PROBE_TMP" ] && [ -d "$NEXUS_PROBE_TMP" ]; then
  RESP_FILE="${NEXUS_PROBE_TMP}/resp.tmp"
  trap '[ -n "$NEXUS_PROBE_TMP" ] && rm -rf -- "$NEXUS_PROBE_TMP" 2>/dev/null || true' EXIT
fi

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
_nexus_readable_log() {
  [ ! -L "$1" ] && [ -f "$1" ] && [ -r "$1" ] && [ -O "$1" ]
}
if [ -n "$EXPECTED_LOG" ]; then
  _exp_base="${EXPECTED_LOG##*/}"
  # 调用方已校验引擎与端口。裸文件名只在私有目录和旧版 /tmp 下按原名查找。
  for _cand in "${NEXUS_RUN_DIR}/${_exp_base}" "/tmp/${_exp_base}"; do
    if [ "$_nexus_run_ok" != 1 ] && [ "$_cand" != "/tmp/${_exp_base}" ]; then continue; fi
    if _nexus_readable_log "$_cand"; then
      LOG_FILE="$_cand"
      break
    fi
  done
else
  # 兼容早期未传日志名的调用。仅在同目录按修改时间选择，优先私有目录。
  for _dir in "$NEXUS_RUN_DIR" /tmp; do
    if [ "$_nexus_run_ok" != 1 ] && [ "$_dir" != /tmp ]; then continue; fi
    for _engine in vllm gguf mm custom; do
      _cand="${_dir}/nexus_${_engine}_${PORT}.log"
      if _nexus_readable_log "$_cand" && { [ -z "$LOG_FILE" ] || [ "$_cand" -nt "$LOG_FILE" ]; }; then
        LOG_FILE="$_cand"
      fi
    done
    [ -z "$LOG_FILE" ] || break
  done
fi
echo "__NEXUS_LOG_START__"
if [ -n "$LOG_FILE" ] && [ ! -L "$LOG_FILE" ] && [ -f "$LOG_FILE" ] && [ -r "$LOG_FILE" ] && [ -O "$LOG_FILE" ]; then
  if [ "$PROC_ALIVE" = "0" ] && [ "$HTTP_CODE" != "200" ]; then
    # vLLM 的分词器原因位于多行异常中间。保留一条内层原因，避免被后续各进程的退出报错挤出十行窗口。
    ERR_HITS=$(awk '
      /instantiate the backend tokenizer|分词器(预检|检查)失败/ { root = $0; next }
      /sentencepiece or tiktoken installed to convert/ { hint = $0; next }
      /Engine core initialization failed/ { next }
      /OOMKilled|ReadTimeoutError|No matching distribution found|RuntimeError|ValueError|KeyError:|OutOfMemoryError|CUDA error|cudaError|AssertionError|ImportError|ModuleNotFoundError|GatedRepo|401 Client Error|403 Client Error|No space left|Address already in use|Errno 98|invalid choice|unrecognized arguments|tool-call-parser|reasoning-parser|requires --jinja|chat template|chat_template|显卡不兼容|磁盘空间不足拦截|FAILED/ {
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
