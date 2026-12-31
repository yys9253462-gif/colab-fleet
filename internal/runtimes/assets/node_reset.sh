# 星穹算力台二代：一键把显卡节点重置到纯净状态（不释放运行时，不影响节点保活）
# 1) 结束本站拉起的当前用户全部推理进程及其子孙进程（强制重置时同步终止残留训练进程）；2) Colab 云卡额外结束其余占用显存的计算进程（跳过 Jupyter/Colab/sshd 守护进程）；
# 3) 删除私有运行目录及当前用户历史遗留部署脚本、日志与临时文件；4) 可选删除当前用户已下载的模型权重缓存。
NEXUS_KILL_ALL_GPU="{{KILL_ALL_GPU}}"
NEXUS_CLEAR_CACHE="{{CLEAR_CACHE}}"
NEXUS_KILL_TRAINING="{{KILL_TRAINING}}"
{{RUN_PATH}}
if [ -z "${NEXUS_RUN_DIR:-}" ]; then
  if [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ] && [ -O "$_nh" ]; then
    NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"
  else
    NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"
  fi
fi
# 不信任的缓存目录不影响停止模型，文件清理仍须通过逐级路径检查。
_nexus_run_ok=0
if _nexus_safe_path "$NEXUS_RUN_DIR"; then
  _nexus_run_ok=1
else
  echo "[安全拦截] 已跳过不安全的私有目录" >&2
fi
NEXUS_SELF=$$
# 本脚本自身及其祖先（远端执行用的 shell）的命令行里也含匹配关键字，必须全程排除，防止沿祖先误收集旁系子进程。
NEXUS_ANCESTORS=" $$ "
_p=$$
for _i in 1 2 3 4 5 6 7 8; do
  _p=$(ps -o ppid= -p "$_p" 2>/dev/null | tr -d ' ')
  case "$_p" in ''|0|1|*[!0-9]*) break ;; esac
  NEXUS_ANCESTORS="$NEXUS_ANCESTORS$_p "
done
_nexus_uid=$(id -u 2>/dev/null || echo "")
NEXUS_PAT='vllm[.]entrypoints|llama-server|llama_cpp[.]server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_strata_runner_|nexus_basalt_runner_|nexus_custom_runner_|nexus_asr_server_|comfy_paths_[0-9]+[.]yaml|comfy_out_[0-9]+|comfy_tmp_[0-9]+|sglang|(^|[/[:space:]])(sgl-omni|ollama|uvicorn|basalt|strata(-q4-lite|-nemochonk|-engine|-hy4|-ling32|-dsv41)?)([[:space:]:]|$)|-m[[:space:]]+(uvicorn|sglang)([._[:space:]]|$)'
if [ "$NEXUS_KILL_TRAINING" = "1" ]; then
  NEXUS_PAT="${NEXUS_PAT}|nexus_train_job|voice_train[.]py|omnivoice[.]cli[.]train|sft_nexus[.]py|train_voxcpm_finetune[.]py|/(nexus_train|colab-nexus/train|colab-nexus-train-[0-9]+)/train-"
fi
# 删除前先以 O_NOFOLLOW 安全读取端口进程号文件，并经 /proc/<pid>/stat 启动时刻与非僵尸态防复用，覆盖命令行不含关键字的自定义推理进程。
_nexus_file_pids=""
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  if command -v python3 >/dev/null 2>&1; then
    _nexus_file_pids=$(python3 - "$NEXUS_RUN_DIR" <<'__NEXUS_PID_CHK__' 2>/dev/null || true
import glob, os, stat, sys
rdir = sys.argv[1]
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
for path in sorted(glob.glob(os.path.join(rdir, "nexus_port_*.pid")) + glob.glob(os.path.join(rdir, "nexus_comfy_*.pid"))):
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
    for _pf in "$NEXUS_RUN_DIR"/nexus_port_*.pid "$NEXUS_RUN_DIR"/nexus_comfy_*.pid; do
      [ ! -L "$_pf" ] && [ -f "$_pf" ] && [ -O "$_pf" ] || continue
      IFS= read -r _rpid < "$_pf" 2>/dev/null || true
      _rpid=$(printf '%s' "${_rpid:-}" | tr -d ' \t\r\n')
      case "$_rpid" in ''|0|1|*[!0-9]*) ;; *) _nexus_file_pids="$_nexus_file_pids $_rpid" ;; esac
    done
  fi
fi
# 严格限定当前用户标识枚举并加宽行参数，自有主机模式绝不触碰或统计同机其他用户进程。
_nexus_ps_tbl=$(ps -ww -eo uid=,pid=,ppid=,args= 2>/dev/null || ps -eo uid=,pid=,ppid=,args= 2>/dev/null || true)
NEXUS_ROOTS=$(printf '%s\n' "$_nexus_ps_tbl" | awk -v uid="$_nexus_uid" -v anc="$NEXUS_ANCESTORS" -v self="$NEXUS_SELF" -v pat="$NEXUS_PAT" -v fpids=" $_nexus_file_pids " -v kill_train="$NEXUS_KILL_TRAINING" '
  NF >= 4 {
    if (uid != "" && $1 != uid) next
    if ($2 == self || $3 == self || $2 <= 1 || index(anc, " " $2 " ")) next
    cmd = $0
    sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]*/, "", cmd)
    lcmd = tolower(cmd)
    # 守护黑名单与训练保护置于 PID 文件匹配与进程正则之前，确保任何路径都不误杀宿主守护或进行中的训练进程。
    if (lcmd ~ /(^|[\/[:space:]])(sshd|jupyter([-a-z0-9_]*)?|ipykernel([_a-z0-9]*)?|colab[-_]fileshim|colab[-_]kernel[-_]launcher|google[-_]guest[-_]agent|google[-_]osconfig[-_]agent|google[-_]fluentd|nginx|caddy|apache2|httpd|dockerd|containerd|systemd)([[:space:]:]|$)|(^|[[:space:]])\/(opt\/google|datalab)\/|-m[[:space:]]+(ipykernel|jupyter|colab_kernel_launcher)([._[:space:]]|$)/) next
    if (kill_train != "1" && lcmd ~ /(nexus_train_job|voice_train[.]py|omnivoice[.]cli[.]train|sft_nexus[.]py|train_voxcpm_finetune[.]py|\/(nexus_train|colab-nexus\/train|colab-nexus-train-[0-9]+)\/train-)/) next
    if (index(fpids, " " $2 " ")) {
      print $2
      next
    }
    first = cmd
    sub(/[[:space:]].*$/, "", first)
    sub(/^.*\//, "", first)
    if (first ~ /^(grep|egrep|fgrep|awk|gawk|mawk|sed|ps|ss|tail|cat|head|less|more|node_reset|node_reset[.]sh)$/) next
    if (cmd ~ pat) print $2
  }
' || true)
NEXUS_ALL=$(echo $NEXUS_ROOTS)
NEXUS_FRONTIER="$NEXUS_ALL"
for _depth in 1 2 3 4 5 6; do
  [ -z "$NEXUS_FRONTIER" ] && break
  NEXUS_CHILDREN=$(printf '%s\n' "$_nexus_ps_tbl" | awk -v uid="$_nexus_uid" -v parents=" $NEXUS_FRONTIER " -v anc="$NEXUS_ANCESTORS" -v self="$NEXUS_SELF" '
    NF >= 3 {
      if (uid != "" && $1 != uid) next
      if ($2 == self || $2 <= 1 || index(anc, " " $2 " ")) next
      if (index(parents, " " $3 " ")) print $2
    }
  ' || true)
  NEXUS_CHILDREN=$(echo $NEXUS_CHILDREN)
  [ -z "$NEXUS_CHILDREN" ] && break
  NEXUS_ALL="$NEXUS_ALL $NEXUS_CHILDREN"
  NEXUS_FRONTIER="$NEXUS_CHILDREN"
done
if [ "$NEXUS_KILL_ALL_GPU" = "1" ] && command -v nvidia-smi >/dev/null 2>&1; then
  for gpid in $(nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null | tr -d ' '); do
    case "$gpid" in ''|*[!0-9]*) continue ;; esac
    case "$NEXUS_ANCESTORS" in *" $gpid "*) continue ;; esac
    gargs=$(ps -o args= -p "$gpid" 2>/dev/null || true)
    if [ "$NEXUS_KILL_TRAINING" != "1" ] && printf '%s' "$gargs" | grep -qiE '(nexus_train_job|voice_train[.]py|omnivoice[.]cli[.]train|sft_nexus[.]py|train_voxcpm_finetune[.]py|/(nexus_train|colab-nexus/train|colab-nexus-train-[0-9]+)/train-)'; then
      echo "[重置] 跳过进行中的训练进程 $gpid：${gargs%% *}"
      continue
    fi
    if printf '%s' "$gargs" | grep -qiE '(^|[/[:space:]])(sshd|jupyter([-a-z0-9_]*)?|ipykernel([_a-z0-9]*)?|colab[-_]fileshim|colab[-_]kernel[-_]launcher|google[-_]guest[-_]agent|google[-_]osconfig[-_]agent|google[-_]fluentd|nginx|caddy|apache2|httpd|dockerd|containerd|systemd)([[:space:]:]|$)|(^|[[:space:]])/(opt/google|datalab)/|-m[[:space:]]+(ipykernel|jupyter|colab_kernel_launcher)([._[:space:]]|$)'; then
      echo "[重置] 跳过运行时守护进程 $gpid：${gargs%% *}"
      continue
    fi
    NEXUS_ALL="$NEXUS_ALL $gpid"
  done
fi
NEXUS_ALL=$(echo $NEXUS_ALL | tr ' ' '\n' | awk -v anc="$NEXUS_ANCESTORS" 'NF && !seen[$0]++ && !index(anc, " " $0 " ")' | tr '\n' ' ')
NEXUS_KILLED=0
if [ -n "$(echo $NEXUS_ALL)" ]; then
  echo "__NEXUS_RESET_KILLING__"
  _nexus_signaled=""
  for p in $NEXUS_ALL; do
    if kill -TERM "$p" 2>/dev/null; then
      _nexus_signaled="$_nexus_signaled $p"
    fi
  done
  _nexus_signaled=$(echo $_nexus_signaled)
  if [ -n "$_nexus_signaled" ]; then
    echo "[重置] 正在结束 $(echo $_nexus_signaled | wc -w | tr -d ' ') 个自有推理相关进程..."
    for _w in 1 2 3 4 5 6; do
      sleep 0.5
      alive=""
      for p in $_nexus_signaled; do kill -0 "$p" 2>/dev/null && alive="$alive $p"; done
      [ -z "$alive" ] && break
    done
    if [ -n "${alive:-}" ]; then
      for p in $alive; do kill -KILL "$p" 2>/dev/null || true; done
      sleep 0.2
    fi
    # 仅统计发送信号成功且最终确认已退出的自有进程，杜绝权限不足或顽固存活进程被虚报为已清杀。
    for p in $_nexus_signaled; do
      if ! kill -0 "$p" 2>/dev/null; then
        NEXUS_KILLED=$((NEXUS_KILLED + 1))
      fi
    done
  fi
fi
# 进程清杀完毕即刻上报 __NEXUS_RESET_KILLED__，防止后续清理数十 GB 缓存超时或失败导致已死部署漏回写停服。
echo "__NEXUS_RESET_KILLED__:${NEXUS_KILLED}"
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  rm -f "${NEXUS_RUN_DIR}"/nexus_*_runner_*.sh "${NEXUS_RUN_DIR}"/nexus_mm_server_*.py "${NEXUS_RUN_DIR}"/nexus_asr_server_*.py "${NEXUS_RUN_DIR}"/nexus_*_*.log "${NEXUS_RUN_DIR}"/nexus_*_path_*.txt "${NEXUS_RUN_DIR}"/nexus_strata_* "${NEXUS_RUN_DIR}"/nexus_basalt_* "${NEXUS_RUN_DIR}"/nexus_gguf_draft_*.txt "${NEXUS_RUN_DIR}"/nexus_gguf_draft_kind_*.txt "${NEXUS_RUN_DIR}"/nexus_gguf_mmproj_*.txt "${NEXUS_RUN_DIR}"/nexus_gguf_lora_*.txt "${NEXUS_RUN_DIR}"/nexus_gguf_weight_bytes_*.txt "${NEXUS_RUN_DIR}"/nexus_port_*.pid "${NEXUS_RUN_DIR}"/nexus_comfy_*.pid "${NEXUS_RUN_DIR}"/nexus_model_*.json "${NEXUS_RUN_DIR}"/nexus_vllm_parser_*.args "${NEXUS_RUN_DIR}"/nexus_vllm_spec_*.json "${NEXUS_RUN_DIR}"/sgl_*_*.yaml "${NEXUS_RUN_DIR}"/comfy_paths_*.yaml "${NEXUS_RUN_DIR}"/.audio_c.* "${NEXUS_RUN_DIR}"/.sgl_ov.* "${NEXUS_RUN_DIR}"/.vllm_c.* "${NEXUS_RUN_DIR}"/.nexus_strata_res_*.py "${NEXUS_RUN_DIR}"/.nexus_basalt_res_*.py 2>/dev/null || true
  # 仅重置时清理已停止引擎的私有副本、ComfyUI 临时产出和未完成暂存。
  rm -rf -- "$NEXUS_RUN_DIR"/qwen4-tokenizer-*-* "$NEXUS_RUN_DIR"/.qwen4-stage-* "$NEXUS_RUN_DIR"/voice_refs "$NEXUS_RUN_DIR"/comfy_out_* "$NEXUS_RUN_DIR"/comfy_tmp_* "$NEXUS_RUN_DIR"/comfy_models_* 2>/dev/null || true
  rm -rf "${NEXUS_RUN_DIR}"/probe.* "${NEXUS_RUN_DIR}"/whl.* "${NEXUS_RUN_DIR}"/asr_tmp 2>/dev/null || true
fi
# 历史 /tmp 文件严格校验非软链且属于当前用户才删除，防止超级用户或共享主机跨用户误删。
for _lf in /tmp/nexus_*_runner_*.sh /tmp/nexus_mm_server_*.py /tmp/nexus_asr_server_*.py /tmp/nexus_vllm_*.log /tmp/nexus_gguf_*.log /tmp/nexus_mm_*.log /tmp/nexus_strata_*.log /tmp/nexus_basalt_*.log /tmp/nexus_custom_*.log /tmp/nexus_*_path_*.txt /tmp/nexus_strata_* /tmp/nexus_basalt_*; do
  [ -e "$_lf" ] || [ -L "$_lf" ] || continue
  if [ ! -L "$_lf" ] && [ -f "$_lf" ] && [ -O "$_lf" ]; then
    rm -f -- "$_lf" 2>/dev/null || true
  else
    echo "[提示] 已跳过其他用户的历史临时文件或符号链接" >&2
  fi
done
for meta in /tmp/nexus_model_[0-9]*.json; do
  port=${meta#/tmp/nexus_model_}
  case "${port%.json}" in *[!0-9]*) continue ;; esac
  if [ ! -L "$meta" ] && [ -O "$meta" ]; then
    rm -f -- "$meta" || echo "[提示] 删除历史模型清单失败，已继续重置" >&2
  elif [ -e "$meta" ] || [ -L "$meta" ]; then
    echo "[提示] 已跳过其他用户的模型清单或符号链接" >&2
  fi
done
echo "[重置] 已清理部署脚本、推理日志与临时文件"
if [ "$NEXUS_CLEAR_CACHE" = "1" ]; then
  _nexus_clean_cache_dir() {
    local _cd="$1"
    [ -n "$_cd" ] || return 0
    [ -e "$_cd" ] || [ -L "$_cd" ] || return 0
    if [ ! -L "$_cd" ] && [ -d "$_cd" ] && [ -O "$_cd" ]; then
      rm -rf -- "$_cd" 2>/dev/null || true
    else
      echo "[安全拦截] 已跳过其他用户的缓存目录或符号链接" >&2
    fi
  }
  if [ -n "$_nh" ]; then
    for _cd in "$_nh/.cache/colab-nexus/mm_models" "$_nh/.cache/colab-nexus/gguf_models" "$_nh/.cache/colab-nexus/strata_models" "$_nh/.cache/colab-nexus/basalt_models" "$_nh/.cache/uv" "$_nh/.cache/pip" "$_nh/.cache/huggingface/xet"; do
      if _nexus_safe_path "$_cd"; then
        _nexus_clean_cache_dir "$_cd"
      elif [ -e "$_cd" ] || [ -L "$_cd" ]; then
        echo "[安全拦截] 已跳过不安全的私有模型缓存目录" >&2
      fi
    done
  fi
  for _cd in "/tmp/colab-nexus-mm-models-$(id -u)" "/tmp/colab-nexus-gguf-models-$(id -u)" "/tmp/colab-nexus-strata-models-$(id -u)" "/tmp/colab-nexus-basalt-models-$(id -u)" "/dev/shm/colab-nexus-strata-shm" /tmp/nexus_mm_models /tmp/nexus_gguf_models /tmp/nexus_strata_models /tmp/nexus_basalt_models /tmp/nexus-llama-dl-* /tmp/nexus-strata-dl-* /tmp/nexus-basalt-dl-*; do
    _nexus_clean_cache_dir "$_cd"
  done
  for _lb in "/opt/nexus-llama" "${_nh:+$_nh/.local/opt/nexus-llama}"; do
    [ -n "$_lb" ] && _nexus_safe_path "$_lb" && [ ! -L "$_lb" ] && [ -d "$_lb" ] && [ -O "$_lb" ] || continue
    for _cd in "$_lb"/nexus-llama-dl-*; do
      _nexus_clean_cache_dir "$_cd"
    done
  done
  for _sb in "/opt/nexus-strata" "${_nh:+$_nh/.local/opt/nexus-strata}"; do
    [ -n "$_sb" ] && _nexus_safe_path "$_sb" && [ ! -L "$_sb" ] && [ -d "$_sb" ] && [ -O "$_sb" ] || continue
    for _cd in "$_sb"/nexus-strata-dl-*; do
      _nexus_clean_cache_dir "$_cd"
    done
  done
  for _bb in "/opt/nexus-basalt" "${_nh:+$_nh/.local/opt/nexus-basalt}"; do
    [ -n "$_bb" ] && _nexus_safe_path "$_bb" && [ ! -L "$_bb" ] && [ -d "$_bb" ] && [ -O "$_bb" ] || continue
    for _cd in "$_bb"/nexus-basalt-dl-*; do
      _nexus_clean_cache_dir "$_cd"
    done
  done
  for _cd in "${NEXUS_MM_CACHE_DIR:-}" "${NEXUS_GGUF_CACHE_DIR:-}" "${NEXUS_STRATA_CACHE_DIR:-}" "${NEXUS_BASALT_CACHE_DIR:-}"; do
    [ -n "$_cd" ] || continue
    if _nexus_safe_path "$_cd"; then
      _nexus_clean_cache_dir "$_cd"
    elif [ -e "$_cd" ] || [ -L "$_cd" ]; then
      echo "[安全拦截] 已跳过不安全的自定义缓存目录" >&2
    fi
  done
  # 清理残缺源码仓与临时克隆目录（若显式设 NEXUS_CLEAR_REPOS=1 则清理全部属主合规源码仓）。
  for _rb in "/opt/nexus-repos" "${_nh:+$_nh/.local/opt/nexus-repos}" "${NEXUS_RUN_DIR:+$NEXUS_RUN_DIR/repos}"; do
    [ -n "$_rb" ] && _nexus_safe_path "$_rb" && [ ! -L "$_rb" ] && [ -d "$_rb" ] && [ -O "$_rb" ] || continue
    for _rd in "$_rb"/.clone.* "$_rb"/*; do
      [ -e "$_rd" ] || continue
      [ ! -L "$_rd" ] && [ -d "$_rd" ] && [ -O "$_rd" ] || continue
      case "${_rd##*/}" in
        .clone.*) _nexus_clean_cache_dir "$_rd"; continue ;;
      esac
      if [ "${NEXUS_CLEAR_REPOS:-0}" = "1" ]; then
        _nexus_clean_cache_dir "$_rd"
      elif command -v git >/dev/null 2>&1; then
        if ! git -C "$_rd" rev-parse --verify HEAD >/dev/null 2>&1; then
          _nexus_clean_cache_dir "$_rd"
        elif [ "${_rd##*/}" = "CosyVoice" ] && { [ ! -d "$_rd/third_party/Matcha-TTS" ] || [ -z "$(ls -A "$_rd/third_party/Matcha-TTS" 2>/dev/null || true)" ]; }; then
          _nexus_clean_cache_dir "$_rd"
        fi
      fi
    done
  done
  if [ -n "${HF_HUB_CACHE:-}" ]; then
    _hub="$HF_HUB_CACHE"
  elif [ -n "${HF_HOME:-}" ]; then
    _hub="${HF_HOME%/}/hub"
  else
    _hub="$HOME/.cache/huggingface/hub"
  fi
  if _nexus_safe_path "$_hub" && [ ! -L "$_hub" ] && [ -d "$_hub" ] && [ -O "$_hub" ]; then
    rm -rf -- "$_hub" 2>/dev/null || true
  elif [ -e "$_hub" ] || [ -L "$_hub" ]; then
    echo "[安全拦截] 已跳过不安全的模型权重目录" >&2
  fi
  echo "[重置] 已执行模型缓存清理（下次部署可能需要重新下载）"
fi
sleep 1
if command -v nvidia-smi >/dev/null 2>&1; then
  echo "__NEXUS_RESET_GPU__:$(nvidia-smi --query-gpu=memory.used,memory.total --format=csv,noheader,nounits 2>/dev/null | head -n 1)"
  if _rem_out=$(nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null); then
    _rem_cnt=$(printf '%s\n' "$_rem_out" | grep -c '[0-9]' || true)
    echo "__NEXUS_RESET_REMAINING__:${_rem_cnt}"
  else
    echo "__NEXUS_RESET_REMAINING__:unknown"
  fi
fi
echo "__NEXUS_RESET_DONE__"
