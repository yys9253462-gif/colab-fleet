#!/usr/bin/env bash
# 星穹算力台二代：纯只读远端模型就绪度与实时显卡遥测探针（含 nvidia-smi 显存/算力/温度）
NEXUS_PROBE_TAG=__NEXUS_HEALTH_PROBE__
umask 077
PORT={{PORT}}
HPATH='{{HEALTH_PATH}}'
EXPECTED_LOG='{{EXPECTED_LOG}}'
{{RUN_PATH}}
_nexus_home_ok=0
if [ -z "${NEXUS_RUN_DIR:-}" ]; then
  if [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ] && [ -O "$_nh" ]; then
    NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"
    _nexus_home_ok=1
  else
    NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"
  fi
fi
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

# 收集自身与 8 层祖先进程号白名单，先于内嵌测速脚本做存活判定，彻底避免并发探针互相匹配或截断假存活。
NEXUS_SELF=$$
NEXUS_ANCESTORS=" $$ "
_nexus_p=$$
for _nexus_i in 1 2 3 4 5 6 7 8; do
  _nexus_p=$(ps -o ppid= -p "$_nexus_p" 2>/dev/null | tr -d ' ' || true)
  case "$_nexus_p" in ''|0|1|*[!0-9]*) break ;; esac
  NEXUS_ANCESTORS="$NEXUS_ANCESTORS$_nexus_p "
done
_nexus_uid=$(id -u 2>/dev/null || echo "")
_nexus_pid_target=""
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  _nexus_pf="${NEXUS_RUN_DIR}/nexus_port_${PORT}.pid"
  if command -v python3 >/dev/null 2>&1; then
    _nexus_pid_target=$(python3 - "$_nexus_pf" <<'__NEXUS_PID_CHK__' 2>/dev/null || true
import os, stat, sys
path = sys.argv[1]
uid = os.getuid() if hasattr(os, "getuid") else None
try:
    lst = os.lstat(path)
    if not stat.S_ISREG(lst.st_mode) or (uid is not None and lst.st_uid != uid):
        sys.exit(0)
    fd = os.open(path, os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0) | getattr(os, "O_NONBLOCK", 0))
except OSError:
    sys.exit(0)
try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode) or st.st_size > 64 or (uid is not None and st.st_uid != uid) or (st.st_dev, st.st_ino) != (lst.st_dev, lst.st_ino):
        sys.exit(0)
    raw = os.read(fd, 32)
except OSError:
    sys.exit(0)
finally:
    os.close(fd)
try:
    s = raw.decode("ascii").strip()
except UnicodeDecodeError:
    sys.exit(0)
if not (s.isascii() and s.isdigit()) or len(s) > 7:
    sys.exit(0)
pid = int(s)
if pid <= 1 or pid > 4194304:
    sys.exit(0)
proc_stat = "/proc/stat"
if os.path.isfile(proc_stat):
    btime = 0
    try:
        with open(proc_stat, encoding="ascii", errors="ignore") as f:
            for ln in f:
                if ln.startswith("btime "):
                    btime = int(ln.split()[1]); break
        pdir = f"/proc/{pid}"
        pst = os.lstat(pdir)
        if not stat.S_ISDIR(pst.st_mode) or (uid is not None and pst.st_uid != uid):
            sys.exit(0)
        with open(f"{pdir}/stat", "rb") as sf:
            fields = sf.read().rsplit(b")", 1)[1].split()
        if not fields or fields[0] in (b"Z", b"X", b"x"):
            sys.exit(0)
        clk = max(1, os.sysconf("SC_CLK_TCK")) if hasattr(os, "sysconf") else 100
        if btime > 0 and len(fields) > 19 and btime + int(fields[19]) / clk > st.st_mtime + 2.0:
            sys.exit(0)
    except (OSError, ValueError, IndexError):
        sys.exit(0)
print(pid)
__NEXUS_PID_CHK__
)
  elif [ "$(uname -s 2>/dev/null || true)" != "Linux" ] && [ ! -L "$_nexus_pf" ] && [ -f "$_nexus_pf" ] && [ -O "$_nexus_pf" ]; then
    IFS= read -r _nexus_raw_pid < "$_nexus_pf" 2>/dev/null || true
    _nexus_raw_pid=$(printf '%s' "${_nexus_raw_pid:-}" | tr -d ' \t\r\n')
    case "$_nexus_raw_pid" in
      ''|0|1|*[!0-9]*) _nexus_pid_target="" ;;
      *) _nexus_pid_target="$_nexus_raw_pid" ;;
    esac
  fi
fi
PROC_ALIVE=0
if command -v ss >/dev/null 2>&1 && ss -ltn 2>/dev/null | grep -qE "[:.]${PORT}[[:space:]]"; then
  PROC_ALIVE=1
else
  _nexus_ps_tbl=$(ps -ww -eo uid=,pid=,ppid=,stat=,args= 2>/dev/null || ps -eo uid=,pid=,ppid=,stat=,args= 2>/dev/null || true)
  _nexus_port_pat="(--port[= ]*${PORT}|-p[= ]*${PORT}|:${PORT}|nexus_gguf_runner_${PORT}[.]sh|nexus_mm_runner_${PORT}[.]sh|nexus_mm_server_${PORT}[.]py|nexus_vllm_runner_${PORT}[.]sh|nexus_strata_runner_${PORT}[.]sh|nexus_strata_profile_${PORT}[.]json|nexus_basalt_runner_${PORT}[.]sh|nexus_basalt_config_${PORT}[.]json|nexus_custom_runner_${PORT}[.]sh|nexus_asr_server_${PORT}[.]py)([^0-9]|$)"
  # 优先核验已落盘端口进程号文件，再以宽行参数按当前用户扫描引擎进程，彻底排除并发探针与只读查看命令。
  _nexus_alive_hit=$(printf '%s\n' "$_nexus_ps_tbl" | awk \
    -v uid="$_nexus_uid" \
    -v anc="$NEXUS_ANCESTORS" \
    -v self="$NEXUS_SELF" \
    -v pat="$_nexus_port_pat" \
    -v fpid="$_nexus_pid_target" \
    -v ptag="$NEXUS_PROBE_TAG" \
    '
    NF >= 5 {
      p_uid = $1; pid = $2; ppid = $3; st = $4
      if (uid != "" && p_uid != uid) next
      if (pid == self || ppid == self || pid <= 1) next
      if (index(anc, " " pid " ")) next
      if (st ~ /^Z/) next
      cmd = $0
      sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]*/, "", cmd)
      # 排除同行并发健康探针（含新旧版本探针命令行特征，避免误跳过模型路径中偶然含 health_probe 的推理进程）。
      if (index(cmd, ptag) || index(cmd, "EXPECTED_LOG=") || index(cmd, "__NEXUS_ALIVE__") || cmd ~ /(^|[\/[:space:]])health_probe([.]sh)?([[:space:]]|$)/) next
      # 排除只读日志查看与文本过滤命令，防止 tail -f 日志触发假存活。
      first = cmd
      sub(/[[:space:]].*$/, "", first)
      sub(/^.*\//, "", first)
      if (first ~ /^(tail|cat|head|less|more|grep|egrep|fgrep|awk|gawk|mawk|sed|ps|ss|curl|wc|ls|stat|journalctl)$/) next
      lcmd = tolower(cmd)
      if (fpid != "" && pid == fpid) {
        if (lcmd !~ /(nexus_train_job|voice_train[.]py)/ && lcmd !~ /(^|[\/[:space:]])(sshd|jupyter([-a-z0-9_]*)?|ipykernel([_a-z0-9]*)?|colab[-_]fileshim|colab[-_]kernel[-_]launcher|google[-_]guest[-_]agent|google[-_]osconfig[-_]agent|google[-_]fluentd|nginx|caddy|apache2|httpd|dockerd|containerd|systemd)([[:space:]:]|$)|(^|[[:space:]])\/(opt\/google|datalab)\/|-m[[:space:]]+(ipykernel|jupyter|colab_kernel_launcher)([._[:space:]]|$)/) {
          print 1; exit
        }
      }
      if (cmd ~ /(vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_strata_runner_|nexus_basalt_runner_|nexus_custom_runner_|nexus_asr_server_|sglang|(^|[\/[:space:]])(sgl-omni|ollama|uvicorn|basalt|strata(-q4-lite|-nemochonk|-engine|-hy4|-ling32|-dsv41)?)([[:space:]:]|$)|-m[[:space:]]+(uvicorn|sglang)([._[:space:]]|$))/) {
        if (cmd ~ pat) {
          print 1; exit
        }
      }
    }
    ' || true)
  if [ "$_nexus_alive_hit" = "1" ]; then
    PROC_ALIVE=1
  fi
fi

# 纯内存捕获 HTTP 状态码与响应体，避免磁盘写满时 curl -o 失败或回退 /dev/null 丢失模型清单。
# 全段使用纯 POSIX sh 换行变量与管道限流，确保默认登录壳为 dash 的自有 SSH 主机零兼容退化。
_nexus_nl=$(printf '\n_')
_nexus_nl="${_nexus_nl%_}"
HTTP_CODE="000"
RESP_BODY=""
_nexus_raw=$(curl --noproxy '*' --max-filesize 1048576 -sS -w "${_nexus_nl}%{http_code}" --max-time 5 "http://127.0.0.1:${PORT}${HPATH}" 2>/dev/null) && {
  HTTP_CODE="${_nexus_raw##*"$_nexus_nl"}"
  [ "$_nexus_raw" != "$HTTP_CODE" ] && RESP_BODY="${_nexus_raw%"$_nexus_nl"*}"
} || HTTP_CODE="000"
case "${HTTP_CODE:-}" in [0-9][0-9][0-9]) ;; *) HTTP_CODE="000"; RESP_BODY="" ;; esac
if [ "$HTTP_CODE" = "404" ] || [ "$HTTP_CODE" = "405" ]; then
  ALT_CODE="000"
  _nexus_alt=$(curl --noproxy '*' --max-filesize 1048576 -sS -w "${_nexus_nl}%{http_code}" --max-time 3 "http://127.0.0.1:${PORT}/health" 2>/dev/null) && {
    ALT_CODE="${_nexus_alt##*"$_nexus_nl"}"
    if [ "$ALT_CODE" = "200" ]; then
      HTTP_CODE="200"
      [ "$_nexus_alt" != "$ALT_CODE" ] && RESP_BODY="${_nexus_alt%"$_nexus_nl"*}" || RESP_BODY=""
    fi
  } || true
fi
# 兼容 Strata /health 就绪契约：未完成模型载入（"loaded": false）或引擎崩溃重载中（reloading/loading/unhealthy/ready:false）绝不误报 200 就绪。
if [ "$HTTP_CODE" = "200" ] && [ -n "$RESP_BODY" ]; then
  _nexus_compact_health=$(printf '%s' "$RESP_BODY" | tr -d ' \t\r\n' | tr '[:upper:]' '[:lower:]')
  case "$_nexus_compact_health" in
    *'"loaded":false'*|*'"reloading":true'*|*'"ready":false'*|*'"engine_alive":false'*|*'"status":"loading"'*|*'"status":"reloading"'*|*'"status":"restarting"'*|*'"status":"starting"'*|*'"status":"error"'*|*'"status":"unhealthy"'*) HTTP_CODE="503" ;;
  esac
fi
echo "__NEXUS_HTTP__:${HTTP_CODE}"
_nexus_run_model_probe() {
  NEXUS_RESP_FILE="$1" NEXUS_SPEED_PORT="$PORT" NEXUS_SPEED_ENGINE='{{SPEED_ENGINE}}' NEXUS_SPEED_MODEL='{{SPEED_MODEL}}' NEXUS_SEMANTIC_PROBE='{{SEMANTIC_PROBE}}' python3 - <<'__NEXUS_PARSE_MODELS__' 2>/dev/null
{{MODEL_SPEED_PROBE_PY}}
__NEXUS_PARSE_MODELS__
}
if [ "$HTTP_CODE" = "200" ] && [ -n "$RESP_BODY" ]; then
  _nexus_probe_ok=0
  if [ -e /proc/self/fd/0 ]; then
    _nexus_probe_out=$(printf '%s' "$RESP_BODY" | head -c 65536 | { _nexus_run_model_probe "/proc/self/fd/7" 7<&0; }) && case "$_nexus_probe_out" in *__NEXUS_SERVED_MODELS__*) printf '%s\n' "$_nexus_probe_out"; _nexus_probe_ok=1 ;; esac || true
  fi
  if [ "$_nexus_probe_ok" -eq 0 ]; then
    _nexus_tmp=$(mktemp -d 2>/dev/null || true)
    if [ -n "$_nexus_tmp" ] && [ -d "$_nexus_tmp" ]; then
      trap 'rm -rf -- "$_nexus_tmp" 2>/dev/null || true' EXIT INT TERM
      printf '%s' "$RESP_BODY" | head -c 65536 > "${_nexus_tmp}/resp.tmp" 2>/dev/null || true
      _nexus_run_model_probe "${_nexus_tmp}/resp.tmp" || true
      rm -rf -- "$_nexus_tmp" 2>/dev/null || true
      trap - EXIT INT TERM
    fi
  fi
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
    for _engine in vllm gguf mm strata basalt custom; do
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
    # Strata 独立引擎日志与退出回执按当次部署尝试绑定（mtime 校验杜绝串读同端口旧部署残留）
    _STRATA_DIR="${LOG_FILE%/*}"
    _STRATA_ATTEMPT_FILE="${_STRATA_DIR}/nexus_strata_attempt_${PORT}.txt"
    _STRATA_EXIT_FILE="${_STRATA_DIR}/nexus_strata_exit_${PORT}.txt"
    _STRATA_ENG_LOG=""
    _STRATA_ATTEMPT_ID=""
    case "${LOG_FILE##*/}" in
      nexus_strata_${PORT}.log)
        if _nexus_readable_log "$_STRATA_ATTEMPT_FILE"; then
          _STRATA_ATTEMPT_ID=$(head -n 1 "$_STRATA_ATTEMPT_FILE" 2>/dev/null | tr -cd 'A-Za-z0-9._-' || true)
        fi
        _cand_eng="${_STRATA_DIR}/nexus_strata_engine_${PORT}.log"
        if _nexus_readable_log "$_cand_eng"; then
          if [ -z "$_STRATA_ATTEMPT_ID" ] || ! _nexus_readable_log "$_STRATA_ATTEMPT_FILE" || [ ! "$_cand_eng" -ot "$_STRATA_ATTEMPT_FILE" ]; then
            _STRATA_ENG_LOG="$_cand_eng"
          fi
        fi
        ;;
    esac
    # vLLM 的分词器原因位于多行异常中间。保留一条内层原因，避免被后续各进程的退出报错挤出十行窗口。
    ERR_HITS=$(awk '
      /^[[:space:]]*(\([^)]+\)[[:space:]]+)?(INFO|DEBUG)([[:space:]:]|$)|non-default args:[[:space:]]*\{|^[[:space:]]*\[(自检通过|分词器检查通过|解析器探测)\]|^[[:space:]]*\[自检警告\].*不阻塞启动|^[[:space:]]*\[自检提示\].*按默认启动/ { next }
      /instantiate the backend tokenizer|分词器(预检|检查)失败/ { root = $0; next }
      /sentencepiece or tiktoken installed to convert/ { hint = $0; next }
      /Engine core initialization failed/ { next }
      {
        low = tolower($0)
        if ($0 ~ /OOMKilled|ReadTimeoutError|No matching distribution found|RuntimeError|ValueError|ValidationError|AcceleratorError|KeyError:|OutOfMemoryError|CUDA error|cudaError|AssertionError|ImportError|ModuleNotFoundError|GatedRepo|RepositoryNotFoundError|401 Client Error|403 Client Error|404 Client Error|429 Too Many Requests|Too Many Requests|CAS Client Error|File reconstruction error|No space left|Address already in use|Errno 98|显卡不兼容|架构不兼容|硬件不兼容|磁盘空间不足拦截|门控模型拦截|转写需要|未找到.*sgl-?omni|CUDA 异常|依赖解析失败|ResolutionImpossible|启动脚本异常退出|权重下载异常退出|Python[[:space:]]*版本不兼容|需要[[:space:]]*Python[[:space:]]*3\.|虚拟环境.*失败|独立隔离环境|\[Strata 配置错误\]|\[星穹退出\]|FAILED/ ||
            low ~ /cuda out of memory|hip out of memory|no host memory|cannot allocate memory|glibc_2\.|too old for strata|too old for basalt|libcublas\.so\.13|sm_120|checksum mismatch|exceeds available mamba cache blocks|mtp speculative decoding needs|modelopt currently only supports|provided ptx was compiled with an unsupported toolchain|repository not found|429 too many requests|too many requests|cas client error|file reconstruction error|rate limit exceeded|requires a different python|unsupported python version|compute capability|gptq[-_ ]?marlin|ffmpeg.*(not found|is required)|sgl-?omni.*not found|torch\.cuda\.is_available\(\)|found no nvidia driver|cuda initialization|dealing-with-dependency-conflicts|no solution found when resolving|conflicting dependencies|no such option:|ensurepip|invalid choice|unrecognized arguments:|unknown option|is a native \(iq\) pack|needs --native|needs the profile-filled vram expert tier|no vram is left for the expert cache|is not a resident bf16 tensor|hc_attn_up|engine stopped unexpectedly|engine-death|requires --jinja|failed to parse chat template|error rendering chat template|(tool[-_ ]call[-_ ]parser|reasoning[-_ ]parser)[^,{};]*(not registered|not found|unsupported|invalid)|(invalid|unsupported|unknown) (tool[-_ ]call[-_ ]parser|reasoning[-_ ]parser)|chat[_ ]template[^,{};]*(does not support|not supported|invalid|syntax error)/) {
          lines[n % 10] = $0; n++
        }
      }
      END {
        if (!root) root = hint
        limit = root ? 9 : 10
        for (i = (n > limit ? n - limit : 0); i < n; i++) print lines[i % 10]
        if (root) print root
      }
    ' "$LOG_FILE" ${_STRATA_ENG_LOG:+"$_STRATA_ENG_LOG"} 2>/dev/null || true)
    if [ -n "$_STRATA_ATTEMPT_ID" ] && _nexus_readable_log "$_STRATA_EXIT_FILE"; then
      _ex_aid=$(awk -F= '$1=="attempt_id"{print $2}' "$_STRATA_EXIT_FILE" 2>/dev/null | head -n 1 || true)
      if [ "$_ex_aid" = "$_STRATA_ATTEMPT_ID" ] && ! printf '%s\n' "$ERR_HITS" | grep -q '\[星穹退出\]'; then
        _ex_line=$(awk -F= '{printf "%s=%s ", $1, $2}' "$_STRATA_EXIT_FILE" 2>/dev/null || true)
        [ -n "$_ex_line" ] && echo "[星穹退出] ${_ex_line% }"
      fi
    fi
    if [ -n "$ERR_HITS" ]; then
      printf '%s\n' "$ERR_HITS"
      echo "--- 日志末尾 ---"
    fi
    if [ -n "$_STRATA_ENG_LOG" ]; then
      echo "--- 引擎日志末尾 ---"
      tail -c 16384 "$_STRATA_ENG_LOG" 2>/dev/null | tail -n 30 | tr '\r' '\n' | tail -n 15 || true
      echo "--- 运行日志末尾 ---"
    fi
    tail -c 32768 "$LOG_FILE" 2>/dev/null | tail -n 40 | tr '\r' '\n' | tail -n 20 || true
  else
    tail -c 32768 "$LOG_FILE" 2>/dev/null | tail -n 60 | tr '\r' '\n' | tail -n 30 || true
  fi
  printf '\n'
fi
echo "__NEXUS_LOG_END__"
GPU_LINE=$(nvidia-smi --query-gpu=memory.total,memory.used,utilization.gpu,temperature.gpu --format=csv,noheader,nounits 2>/dev/null | head -n 1 || true)
if [ -n "$GPU_LINE" ]; then
  echo "__NEXUS_GPU__:${GPU_LINE}"
fi
