#!/usr/bin/env bash
# 星穹算力台二代：纯只读远端模型就绪度与实时显卡遥测探针（含 nvidia-smi 显存/算力/温度）
PORT={{PORT}}
HPATH='{{HEALTH_PATH}}'
EXPECTED_LOG='{{EXPECTED_LOG}}'
RESP_FILE="/tmp/.nexus_probe_resp_${PORT}_$$.tmp"
rm -f "$RESP_FILE" 2>/dev/null || true
HTTP_CODE=$(curl -sS -o "$RESP_FILE" -w '%{http_code}' --max-time 5 "http://127.0.0.1:${PORT}${HPATH}" 2>/dev/null || echo '000')
if [ "$HTTP_CODE" = "404" ] || [ "$HTTP_CODE" = "405" ]; then
  ALT_CODE=$(curl -sS -o "$RESP_FILE" -w '%{http_code}' --max-time 3 "http://127.0.0.1:${PORT}/health" 2>/dev/null || echo '000')
  [ "$ALT_CODE" = "200" ] && HTTP_CODE="200"
fi
echo "__NEXUS_HTTP__:${HTTP_CODE}"
if [ "$HTTP_CODE" = "200" ] && [ -s "$RESP_FILE" ]; then
  NEXUS_RESP_FILE="$RESP_FILE" NEXUS_SPEED_PORT="$PORT" NEXUS_SPEED_ENGINE='{{SPEED_ENGINE}}' NEXUS_SPEED_MODEL='{{SPEED_MODEL}}' python3 - <<'__NEXUS_PARSE_MODELS__' 2>/dev/null || true
{{MODEL_SPEED_PROBE_PY}}
__NEXUS_PARSE_MODELS__
fi
rm -f "$RESP_FILE" 2>/dev/null || true
PROC_ALIVE=0
if (command -v ss >/dev/null 2>&1 && ss -ltn 2>/dev/null | grep -qE "[:.]${PORT}[[:space:]]") \
   || ps -ef 2>/dev/null | grep -v grep | grep -E "vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_custom_runner_|uvicorn|sglang|ollama|nexus_" | grep -qE "(--port[= ]*${PORT}|-p[= ]*${PORT}|:${PORT}|_${PORT}\.log|nexus_gguf_runner_${PORT}\.sh|nexus_mm_runner_${PORT}\.sh|nexus_mm_server_${PORT}\.py|nexus_vllm_runner_${PORT}\.sh|nexus_custom_runner_${PORT}\.sh)([^0-9]|$)"; then
  PROC_ALIVE=1
fi
echo "__NEXUS_ALIVE__:${PROC_ALIVE}"
LOG_FILE=""
if [ -n "$EXPECTED_LOG" ] && [ -r "$EXPECTED_LOG" ] && [ ! -L "$EXPECTED_LOG" ]; then
  LOG_FILE="$EXPECTED_LOG"
fi
if [ -z "$EXPECTED_LOG" ] && [ -z "$LOG_FILE" ]; then
  LOG_FILE=$(ls -1t /tmp/nexus_vllm_${PORT}.log /tmp/nexus_gguf_${PORT}.log /tmp/nexus_mm_${PORT}.log /tmp/nexus_custom_${PORT}.log /tmp/nexus_*_${PORT}.log 2>/dev/null | head -n 1)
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
