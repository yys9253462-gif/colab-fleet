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
  SERVED_MODELS=$(NEXUS_RESP_FILE="$RESP_FILE" python3 - <<'__NEXUS_PARSE_MODELS__' 2>/dev/null || true
import json, os
fp = os.environ.get('NEXUS_RESP_FILE') or ''
ids = []
try:
    with open(fp, 'r', encoding='utf-8', errors='replace') as f:
        data = json.loads(f.read(65536))
    if isinstance(data, dict):
        if isinstance(data.get('data'), list):
            for it in data['data'][:10]:
                if isinstance(it, dict) and it.get('id'):
                    ids.append(str(it['id']).replace(',', ' ').strip())
        elif data.get('model'):
            ids.append(str(data['model']).replace(',', ' ').strip())
except Exception:
    pass
if ids:
    print(','.join(ids))
__NEXUS_PARSE_MODELS__
  )
  if [ -n "$SERVED_MODELS" ]; then
    echo "__NEXUS_SERVED_MODELS__:${SERVED_MODELS}"
  fi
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
    ERR_HITS=$(grep -E "(RuntimeError|ValueError|OutOfMemoryError|CUDA error|cudaError|AssertionError|ImportError|ModuleNotFoundError|GatedRepo|401 Client Error|403 Client Error|No space left|Address already in use|Errno 98|显卡不兼容|磁盘空间不足拦截|FAILED)" "$LOG_FILE" 2>/dev/null | grep -v "Engine core initialization failed" | tail -n 10 || true)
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
