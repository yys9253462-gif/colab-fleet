# 星穹算力台二代：按目标端口安全精准清理旧推理进程（绝不误杀其他端口服务或隧道守护进程）
NEXUS_CLEAN_PORT={{PORT}}
if command -v fuser >/dev/null 2>&1; then
  fuser -k "${NEXUS_CLEAN_PORT}/tcp" >/dev/null 2>&1 || true
fi
PIDS=$(ps -ef 2>/dev/null | grep -v grep | grep -E "vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_custom_runner_|uvicorn" | grep -E "(--port[= ]*${NEXUS_CLEAN_PORT}|-p[= ]*${NEXUS_CLEAN_PORT}|:${NEXUS_CLEAN_PORT}|_${NEXUS_CLEAN_PORT}\.sh|_${NEXUS_CLEAN_PORT}\.py)([^0-9]|$)" | awk '{print $2}' || true)
if [ -n "${PIDS:-}" ]; then
  # 连带收集子孙进程（runner 正在执行的 uv/pip 安装、预检与引擎子进程），须在杀父进程前收集，否则子进程会被 init 收养成孤儿继续写环境。
  NEXUS_ALL_PIDS=$(echo $PIDS)
  NEXUS_FRONTIER="$NEXUS_ALL_PIDS"
  for _nexus_depth in 1 2 3 4 5 6; do
    NEXUS_CHILDREN=$(ps -eo pid=,ppid= 2>/dev/null | awk -v parents=" $NEXUS_FRONTIER " -v self="$$" 'index(parents, " " $2 " ") && $1 != self {print $1}' || true)
    NEXUS_CHILDREN=$(echo $NEXUS_CHILDREN)
    [ -z "$NEXUS_CHILDREN" ] && break
    NEXUS_ALL_PIDS="$NEXUS_ALL_PIDS $NEXUS_CHILDREN"
    NEXUS_FRONTIER="$NEXUS_CHILDREN"
  done
  kill -TERM $NEXUS_ALL_PIDS 2>/dev/null || true
  sleep 2
  kill -KILL $NEXUS_ALL_PIDS 2>/dev/null || true
fi
if command -v ss >/dev/null 2>&1; then
  for attempt in 1 2 3 4; do
    listeners=$(ss -H -ltn "sport = :$NEXUS_CLEAN_PORT") || exit 1
    [ -z "$listeners" ] && break
    sleep 0.25
  done
  [ -z "$listeners" ] || { echo "目标端口仍在监听" >&2; exit 1; }
else
  python3 - "$NEXUS_CLEAN_PORT" <<'__NEXUS_CHECK_PORT__' || exit 1
import socket, sys, time
port = int(sys.argv[1])
for attempt in range(4):
    for address in ("127.0.0.1", "::1"):
        try:
            with socket.create_connection((address, port), timeout=0.5):
                break
        except OSError:
            continue
    else:
        sys.exit(0)
    time.sleep(0.25)
sys.exit("目标端口仍在监听，无法确认模型进程已停止")
__NEXUS_CHECK_PORT__
fi
rm -f -- "/tmp/nexus_model_${NEXUS_CLEAN_PORT}.json" || exit 1
echo "__NEXUS_PORT_GUARD_DONE__"
