# 星穹算力台二代：按目标端口安全精准清理旧推理进程（绝不误杀其他端口服务、隧道守护进程或当前执行会话）
NEXUS_CLEAN_PORT={{PORT}}
{{RUN_PATH}}
if [ -z "${NEXUS_RUN_DIR:-}" ]; then
  if [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ]; then
    NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"
  else
    NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"
  fi
fi
# 收集本脚本自身及祖先进程号白名单，避免外层 shell 命令行含匹配关键字时误杀正在执行的部署/清理会话。
# 不信任的缓存目录不影响停止模型，文件清理仍须通过逐级路径检查。
_nexus_run_ok=0
if _nexus_safe_path "$NEXUS_RUN_DIR"; then
  _nexus_run_ok=1
else
  echo "[安全拦截] 已跳过不安全的私有目录" >&2
fi
NEXUS_SELF=$$
NEXUS_ANCESTORS=" $$ "
_nexus_p=$$
for _nexus_i in 1 2 3 4 5 6 7 8; do
  _nexus_p=$(ps -o ppid= -p "$_nexus_p" 2>/dev/null | tr -d ' ' || true)
  case "$_nexus_p" in ''|0|1|*[!0-9]*) break ;; esac
  NEXUS_ANCESTORS="$NEXUS_ANCESTORS$_nexus_p "
done
_nexus_uid=$(id -u 2>/dev/null || echo "")
# 严禁在收集子孙进程树前直接强杀监听父进程，改用只读查询提取端口监听进程号，防显存工作子进程沦为孤儿。
_nexus_listen_pids=""
if command -v fuser >/dev/null 2>&1; then
  _nexus_fuser_out=$(fuser "${NEXUS_CLEAN_PORT}/tcp" 2>/dev/null | sed 's/^[^:]*://' | tr -cs '0-9' ' ' || true)
  _nexus_listen_pids="$_nexus_listen_pids $_nexus_fuser_out"
fi
if command -v ss >/dev/null 2>&1; then
  _nexus_ss_out=$(ss -H -ltnp "sport = :${NEXUS_CLEAN_PORT}" 2>/dev/null | awk '{ while (match($0, /pid=[0-9]+/)) { print substr($0, RSTART+4, RLENGTH-4); $0 = substr($0, RSTART+RLENGTH) } }' | tr '\n' ' ' || true)
  _nexus_listen_pids="$_nexus_listen_pids $_nexus_ss_out"
fi
# 安全读取四大启动器写入的端口进程号文件，覆盖尚未绑定端口的自定义 exec 启动进程。
_nexus_file_pid=""
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  _nexus_pid_file="${NEXUS_RUN_DIR}/nexus_port_${NEXUS_CLEAN_PORT}.pid"
  if [ ! -L "$_nexus_pid_file" ] && [ -f "$_nexus_pid_file" ] && [ -O "$_nexus_pid_file" ]; then
    IFS= read -r _nexus_raw_pid < "$_nexus_pid_file" 2>/dev/null || true
    _nexus_raw_pid=$(printf '%s' "${_nexus_raw_pid:-}" | tr -d ' \t\r\n')
    case "$_nexus_raw_pid" in
      ''|0|1|*[!0-9]*) _nexus_file_pid="" ;;
      *) _nexus_file_pid="$_nexus_raw_pid" ;;
    esac
  fi
fi
# 使用宽行参数一次性采集全量进程快照，既防窄伪终端截断长路径又零管道子进程自匹配风险。
_nexus_ps_tbl=$(ps -ww -eo uid=,pid=,ppid=,args= 2>/dev/null || ps -eo uid=,pid=,ppid=,args= 2>/dev/null || true)
PIDS=$(printf '%s\n' "$_nexus_ps_tbl" | awk \
  -v uid="$_nexus_uid" \
  -v anc="$NEXUS_ANCESTORS" \
  -v self="$NEXUS_SELF" \
  -v port="$NEXUS_CLEAN_PORT" \
  -v lpids=" $_nexus_listen_pids " \
  -v fpid="$_nexus_file_pid" \
  '
  NF >= 4 {
    p_uid = $1; pid = $2; ppid = $3
    if (uid != "" && p_uid != uid) next
    if (pid == self || ppid == self || pid <= 1) next
    if (index(anc, " " pid " ")) next
    cmd = $0
    sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]*/, "", cmd)
    matched = 0
    if (index(lpids, " " pid " ")) {
      matched = 1
    } else if (fpid != "" && pid == fpid) {
      # 防止极端进程号复用误伤系统守护进程。
      if (cmd !~ /(^|[\/[:space:]])(sshd|jupyter|ipykernel)([[:space:]]|$)/) {
        matched = 1
      }
    } else if (cmd ~ /(vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_custom_runner_|nexus_asr_server_|uvicorn)/) {
      pat = "(--port[= ]*" port "|-p[= ]*" port "|:" port "|_" port "\\.sh|_" port "\\.py)([^0-9]|$)"
      if (cmd ~ pat) {
        matched = 1
      }
    }
    if (matched && !seen[pid]++) print pid
  }
  ' | tr '\n' ' ' || true)
PIDS=$(echo "${PIDS:-}")
if [ -n "${PIDS:-}" ]; then
  # 连带收集当前用户的全部子孙进程（含推理引擎核心显存工作进程、依赖安装与预检子进程），须在发终止信号前收集完毕。
  NEXUS_ALL_PIDS="$PIDS"
  NEXUS_FRONTIER="$NEXUS_ALL_PIDS"
  for _nexus_depth in 1 2 3 4 5 6; do
    NEXUS_CHILDREN=$(printf '%s\n' "$_nexus_ps_tbl" | awk -v uid="$_nexus_uid" -v parents=" $NEXUS_FRONTIER " -v anc="$NEXUS_ANCESTORS" -v self="$NEXUS_SELF" '
      NF >= 3 {
        if (uid != "" && $1 != uid) next
        if ($2 == self || $2 <= 1 || index(anc, " " $2 " ")) next
        if (index(parents, " " $3 " ")) print $2
      }
    ' || true)
    NEXUS_CHILDREN=$(echo $NEXUS_CHILDREN)
    [ -z "$NEXUS_CHILDREN" ] && break
    NEXUS_ALL_PIDS="$NEXUS_ALL_PIDS $NEXUS_CHILDREN"
    NEXUS_FRONTIER="$NEXUS_CHILDREN"
  done
  NEXUS_ALL_PIDS=$(echo "$NEXUS_ALL_PIDS" | tr ' \t' '\n' | awk -v anc="$NEXUS_ANCESTORS" 'NF && !seen[$0]++ && !index(anc, " " $0 " ")' | tr '\n' ' ' || true)
  NEXUS_ALL_PIDS=$(echo "${NEXUS_ALL_PIDS:-}")
  if [ -n "${NEXUS_ALL_PIDS:-}" ]; then
    kill -TERM $NEXUS_ALL_PIDS 2>/dev/null || true
    sleep 2
    kill -KILL $NEXUS_ALL_PIDS 2>/dev/null || true
  fi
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
_nexus_meta="/tmp/nexus_model_${NEXUS_CLEAN_PORT}.json"
if [ ! -L "$_nexus_meta" ] && [ -O "$_nexus_meta" ]; then
  rm -f -- "$_nexus_meta" || exit 1
elif [ -e "$_nexus_meta" ] || [ -L "$_nexus_meta" ]; then
  echo "[提示] 已跳过其他用户的模型清单或符号链接" >&2
fi
for _nexus_old in "/tmp/nexus_mm_path_${NEXUS_CLEAN_PORT}.txt" "/tmp/nexus_gguf_path_${NEXUS_CLEAN_PORT}.txt"; do
  if [ ! -L "$_nexus_old" ] && [ -O "$_nexus_old" ]; then rm -f -- "$_nexus_old" || true; fi
done
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  # 模型路径登记随端口一并删除，否则已停模型的缓存会被低磁盘回收一直当作在用而跳过。
  rm -f -- "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_CLEAN_PORT}.pid" "${NEXUS_RUN_DIR}/nexus_model_${NEXUS_CLEAN_PORT}.json" "${NEXUS_RUN_DIR}/nexus_vllm_parser_${NEXUS_CLEAN_PORT}.args" "${NEXUS_RUN_DIR}/nexus_mm_path_${NEXUS_CLEAN_PORT}.txt" "${NEXUS_RUN_DIR}/nexus_gguf_path_${NEXUS_CLEAN_PORT}.txt" 2>/dev/null || true
fi
echo "__NEXUS_PORT_GUARD_DONE__"
