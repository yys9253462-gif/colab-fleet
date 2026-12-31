# 星穹算力台二代：按目标端口安全精准清理旧推理进程（绝不误杀其他端口服务、隧道守护进程或当前执行会话）
NEXUS_CLEAN_PORT={{PORT}}
{{RUN_PATH}}
if [ -z "${NEXUS_RUN_DIR:-}" ]; then
  if [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ] && [ -O "$_nh" ]; then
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
# 以 O_NOFOLLOW 安全读取四大启动器与无头 ComfyUI 写入的端口进程号文件，并经 /proc/<pid>/stat 启动时刻与非僵尸态防复用，覆盖尚未绑定端口或外层被强杀的孤儿进程。
_nexus_file_pids=""
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  _nexus_pid_file="${NEXUS_RUN_DIR}/nexus_port_${NEXUS_CLEAN_PORT}.pid"
  _nexus_comfy_pid_file="${NEXUS_RUN_DIR}/nexus_comfy_${NEXUS_CLEAN_PORT}.pid"
  if command -v python3 >/dev/null 2>&1; then
    _nexus_file_pids=$(python3 - "$_nexus_pid_file" "$_nexus_comfy_pid_file" <<'__NEXUS_PID_CHK__' 2>/dev/null || true
import os, stat, sys
uid = os.getuid() if hasattr(os, "getuid") else None
proc_stat, btime = "/proc/stat", 0
if os.path.isfile(proc_stat):
    try:
        with open(proc_stat, encoding="ascii", errors="ignore") as f:
            for ln in f:
                if ln.startswith("btime "):
                    btime = int(ln.split()[1]); break
    except (OSError, ValueError):
        pass
clk = max(1, os.sysconf("SC_CLK_TCK")) if hasattr(os, "sysconf") else 100
out = []
for path in sys.argv[1:]:
    try:
        lst = os.lstat(path)
        if not stat.S_ISREG(lst.st_mode) or (uid is not None and lst.st_uid != uid):
            continue
        fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0))
    except OSError:
        continue
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode) or st.st_size > 64 or (uid is not None and st.st_uid != uid) or (st.st_dev, st.st_ino) != (lst.st_dev, lst.st_ino):
            continue
        raw = os.read(fd, 32)
    except OSError:
        continue
    finally:
        os.close(fd)
    try:
        s = raw.decode("ascii").strip()
    except UnicodeDecodeError:
        continue
    if not (s.isascii() and s.isdigit()) or len(s) > 7:
        continue
    pid = int(s)
    if pid <= 1 or pid > 4194304:
        continue
    if os.path.isfile(proc_stat):
        pdir = f"/proc/{pid}"
        try:
            pst = os.lstat(pdir)
            if not stat.S_ISDIR(pst.st_mode) or (uid is not None and pst.st_uid != uid):
                continue
            with open(f"{pdir}/stat", "rb") as sf:
                fields = sf.read().rsplit(b")", 1)[1].split()
            if not fields or fields[0] in (b"Z", b"X", b"x"):
                continue
            if btime > 0 and len(fields) > 19 and btime + int(fields[19]) / clk > st.st_mtime + 2.0:
                continue
        except (OSError, ValueError, IndexError):
            continue
    out.append(str(pid))
print(" ".join(out))
__NEXUS_PID_CHK__
)
  elif [ "$(uname -s 2>/dev/null || true)" != "Linux" ]; then
    for _pf in "$_nexus_pid_file" "$_nexus_comfy_pid_file"; do
      [ ! -L "$_pf" ] && [ -f "$_pf" ] && [ -O "$_pf" ] || continue
      IFS= read -r _nexus_raw_pid < "$_pf" 2>/dev/null || true
      _nexus_raw_pid=$(printf '%s' "${_nexus_raw_pid:-}" | tr -d ' \t\r\n')
      case "$_nexus_raw_pid" in
        ''|0|1|*[!0-9]*) ;;
        *) _nexus_file_pids="$_nexus_file_pids $_nexus_raw_pid" ;;
      esac
    done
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
  -v fpids=" $_nexus_file_pids " \
  '
  NF >= 4 {
    p_uid = $1; pid = $2; ppid = $3
    if (uid != "" && p_uid != uid) next
    if (pid == self || ppid == self || pid <= 1) next
    if (index(anc, " " pid " ")) next
    cmd = $0
    sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]*/, "", cmd)
    lcmd = tolower(cmd)
    # 全部路径（含监听 PID、PID 文件与进程正则）统一优先执行训练与守护进程黑名单校验，绝不误杀系统或训练进程。
    if (lcmd ~ /(nexus_train_job|voice_train[.]py|omnivoice[.]cli[.]train|sft_nexus[.]py|train_voxcpm_finetune[.]py|\/(nexus_train|colab-nexus\/train|colab-nexus-train-[0-9]+)\/train-)/ || lcmd ~ /(^|[\/[:space:]])(sshd|jupyter([-a-z0-9_]*)?|ipykernel([_a-z0-9]*)?|colab[-_]fileshim|colab[-_]kernel[-_]launcher|google[-_]guest[-_]agent|google[-_]osconfig[-_]agent|google[-_]fluentd|nginx|caddy|apache2|httpd|dockerd|containerd|systemd)([[:space:]:]|$)|(^|[[:space:]])\/(opt\/google|datalab)\/|-m[[:space:]]+(ipykernel|jupyter|colab_kernel_launcher)([._[:space:]]|$)/) {
      next
    }
    matched = 0
    if (index(lpids, " " pid " ")) {
      matched = 1
    } else if (index(fpids, " " pid " ")) {
      matched = 1
    } else if (cmd ~ ("(comfy_paths_" port "\\.yaml|comfy_out_" port "|comfy_tmp_" port ")([^0-9A-Za-z_]|$)")) {
      matched = 1
    } else if (cmd ~ /(vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_strata_runner_|nexus_basalt_runner_|nexus_custom_runner_|nexus_asr_server_|sglang|(^|[\/[:space:]])(sgl-omni|ollama|uvicorn|basalt|strata(-q4-lite|-nemochonk|-engine|-hy4|-ling32|-dsv41)?)([[:space:]:]|$)|-m[[:space:]]+(uvicorn|sglang)([._[:space:]]|$))/) {
      pat = "(--port[= ]*" port "|-p[= ]*" port "|:" port "|_" port "\\.sh|_" port "\\.py|_" port "\\.json)([^0-9]|$)"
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
    _nexus_alive=""
    for _nexus_w in 1 2 3 4 5 6 7 8; do
      sleep 0.25
      _nexus_alive=""
      for _nexus_ap in $NEXUS_ALL_PIDS; do
        kill -0 "$_nexus_ap" 2>/dev/null && _nexus_alive="$_nexus_alive $_nexus_ap"
      done
      [ -z "$_nexus_alive" ] && break
    done
    if [ -n "$_nexus_alive" ]; then
      kill -KILL $_nexus_alive 2>/dev/null || true
    fi
  fi
fi
_nexus_port_checked=0
if command -v ss >/dev/null 2>&1; then
  _nexus_ss_ok=1
  listeners=""
  for _attempt in 1 2 3 4; do
    if ! listeners=$(ss -H -ltn "sport = :$NEXUS_CLEAN_PORT" 2>/dev/null); then
      _nexus_ss_ok=0
      break
    fi
    [ -z "$listeners" ] && break
    sleep 0.25
  done
  if [ "$_nexus_ss_ok" = "1" ]; then
    _nexus_port_checked=1
    [ -z "$listeners" ] || { echo "目标端口仍在监听" >&2; exit 1; }
  fi
fi
if [ "$_nexus_port_checked" != "1" ]; then
  python3 - "$NEXUS_CLEAN_PORT" <<'__NEXUS_CHECK_PORT__' || exit 1
import socket, sys, time
port = int(sys.argv[1])
for _attempt in range(4):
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
  rm -f -- "$_nexus_meta" || echo "[提示] 删除旧模型清单失败，已继续清理私有目录" >&2
elif [ -e "$_nexus_meta" ] || [ -L "$_nexus_meta" ]; then
  echo "[提示] 已跳过其他用户的模型清单或符号链接" >&2
fi
for _nexus_old in "/tmp/nexus_mm_path_${NEXUS_CLEAN_PORT}.txt" "/tmp/nexus_gguf_path_${NEXUS_CLEAN_PORT}.txt" "/tmp/nexus_strata_path_${NEXUS_CLEAN_PORT}.txt" "/tmp/nexus_basalt_path_${NEXUS_CLEAN_PORT}.txt"; do
  if [ ! -L "$_nexus_old" ] && [ -O "$_nexus_old" ]; then rm -f -- "$_nexus_old" || true; fi
done
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  # 清理本端口独占的 /dev/shm Strata 内存盘分载目录（无其他活跃端口 manifest 引用时回收，防内存盘泄露）。
  if [ -f "${NEXUS_RUN_DIR}/nexus_strata_manifest_${NEXUS_CLEAN_PORT}.json" ] && [ ! -L "${NEXUS_RUN_DIR}/nexus_strata_manifest_${NEXUS_CLEAN_PORT}.json" ]; then
    python3 - "${NEXUS_RUN_DIR}" "${NEXUS_CLEAN_PORT}" <<'__NEXUS_SHM_CLEAN__' 2>/dev/null || true
import json, pathlib, shutil, sys
rdir, port = pathlib.Path(sys.argv[1]), sys.argv[2]
mf = rdir / f"nexus_strata_manifest_{port}.json"
shm_root = pathlib.Path("/dev/shm/colab-nexus-strata-shm").resolve()
try:
    shm_raw = (json.loads(mf.read_text(encoding="utf-8")).get("shm_dir") or "").strip()
except Exception:
    shm_raw = ""
if shm_raw:
    cand = pathlib.Path(shm_raw)
    if not cand.is_symlink() and cand.is_dir() and cand.resolve().parent == shm_root:
        in_use = any(
            other.name != mf.name and not other.is_symlink() and (json.loads(other.read_text(encoding="utf-8")).get("shm_dir") or "").strip() == shm_raw
            for other in rdir.glob("nexus_strata_manifest_*.json")
        )
        if not in_use:
            shutil.rmtree(cand, ignore_errors=True)
__NEXUS_SHM_CLEAN__
  fi
  # 模型路径登记、草稿/投影/LoRA/Strata/ComfyUI 辅助登记文件随端口一并删除，防止已停模型缓存被清盘误判在用或残留堆积。
  rm -f -- \
    "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_CLEAN_PORT}.pid" \
    "${NEXUS_RUN_DIR}/nexus_comfy_${NEXUS_CLEAN_PORT}.pid" \
    "${NEXUS_RUN_DIR}/nexus_model_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_vllm_parser_${NEXUS_CLEAN_PORT}.args" \
    "${NEXUS_RUN_DIR}/nexus_vllm_spec_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_mm_path_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_strata_path_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_strata_profile_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_strata_manifest_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_strata_install_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_strata_ready_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_strata_engine_${NEXUS_CLEAN_PORT}.log" \
    "${NEXUS_RUN_DIR}/nexus_strata_attempt_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_strata_stage_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_strata_exit_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_basalt_path_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_basalt_config_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_basalt_manifest_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_basalt_install_${NEXUS_CLEAN_PORT}.json" \
    "${NEXUS_RUN_DIR}/nexus_gguf_path_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_gguf_draft_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_gguf_draft_kind_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_gguf_mmproj_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_gguf_lora_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/nexus_gguf_weight_bytes_${NEXUS_CLEAN_PORT}.txt" \
    "${NEXUS_RUN_DIR}/comfy_paths_${NEXUS_CLEAN_PORT}.yaml" \
    "${NEXUS_RUN_DIR}/nexus_comfy_${NEXUS_CLEAN_PORT}.log" 2>/dev/null || true
  _nexus_had_noglob=0
  case "$-" in *f*) _nexus_had_noglob=1; set +f ;; esac
  for _sgl_f in "${NEXUS_RUN_DIR}"/sgl_*_"${NEXUS_CLEAN_PORT}".yaml; do
    [ ! -L "$_sgl_f" ] && [ -f "$_sgl_f" ] && [ -O "$_sgl_f" ] && rm -f -- "$_sgl_f" 2>/dev/null || true
  done
  [ "$_nexus_had_noglob" = "1" ] && set -f || true
  for _cd in "${NEXUS_RUN_DIR}/comfy_out_${NEXUS_CLEAN_PORT}" "${NEXUS_RUN_DIR}/comfy_tmp_${NEXUS_CLEAN_PORT}" "${NEXUS_RUN_DIR}/comfy_models_${NEXUS_CLEAN_PORT}"; do
    [ ! -L "$_cd" ] && [ -d "$_cd" ] && [ -O "$_cd" ] && rm -rf -- "$_cd" 2>/dev/null || true
  done
fi
echo "__NEXUS_PORT_GUARD_DONE__"
