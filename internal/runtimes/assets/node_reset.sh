# 星穹算力台二代：一键把显卡节点重置到纯净状态（不释放运行时，不影响节点保活）
# 1) 结束本站拉起的当前用户全部推理进程及其子孙进程（强制重置时同步终止残留训练进程）；2) Colab 云卡额外结束其余占用显存的计算进程（跳过 Jupyter/Colab/sshd 守护进程）；
# 3) 删除私有运行目录及当前用户历史遗留部署脚本、日志与临时文件；4) 可选删除当前用户已下载的模型权重缓存。
NEXUS_KILL_ALL_GPU="{{KILL_ALL_GPU}}"
NEXUS_CLEAR_CACHE="{{CLEAR_CACHE}}"
NEXUS_KILL_TRAINING="{{KILL_TRAINING}}"
{{RUN_PATH}}
if [ -z "${NEXUS_RUN_DIR:-}" ]; then
  if [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ]; then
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
NEXUS_PAT='vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_custom_runner_|nexus_asr_server_'
if [ "$NEXUS_KILL_TRAINING" = "1" ]; then
  NEXUS_PAT="${NEXUS_PAT}|nexus_train_job|voice_train\.py"
fi
# 严格限定当前用户标识枚举并加宽行参数，自有主机模式绝不触碰或统计同机其他用户进程。
_nexus_ps_tbl=$(ps -ww -eo uid=,pid=,ppid=,args= 2>/dev/null || ps -eo uid=,pid=,ppid=,args= 2>/dev/null || true)
NEXUS_ROOTS=$(printf '%s\n' "$_nexus_ps_tbl" | awk -v uid="$_nexus_uid" -v anc="$NEXUS_ANCESTORS" -v self="$NEXUS_SELF" -v pat="$NEXUS_PAT" '
  NF >= 4 {
    if (uid != "" && $1 != uid) next
    if ($2 == self || $3 == self || $2 <= 1 || index(anc, " " $2 " ")) next
    cmd = $0
    sub(/^[[:space:]]*[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]+[^[:space:]]+[[:space:]]*/, "", cmd)
    if (cmd ~ /(grep|node_reset)/) next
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
    if printf '%s' "$gargs" | grep -qiE 'jupyter|ipykernel|colab|sshd|google'; then
      echo "[重置] 跳过运行时守护进程 $gpid：${gargs%% *}"
      continue
    fi
    NEXUS_ALL="$NEXUS_ALL $gpid"
  done
fi
NEXUS_ALL=$(echo $NEXUS_ALL | tr ' ' '\n' | awk -v anc="$NEXUS_ANCESTORS" 'NF && !seen[$0]++ && !index(anc, " " $0 " ")' | tr '\n' ' ')
NEXUS_KILLED=0
if [ -n "$(echo $NEXUS_ALL)" ]; then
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
  rm -f "${NEXUS_RUN_DIR}"/nexus_*_runner_*.sh "${NEXUS_RUN_DIR}"/nexus_mm_server_*.py "${NEXUS_RUN_DIR}"/nexus_asr_server_*.py "${NEXUS_RUN_DIR}"/nexus_*_*.log "${NEXUS_RUN_DIR}"/nexus_*_path_*.txt "${NEXUS_RUN_DIR}"/nexus_port_*.pid "${NEXUS_RUN_DIR}"/nexus_model_*.json "${NEXUS_RUN_DIR}"/nexus_vllm_parser_*.args 2>/dev/null || true
  # 仅重置时清理已停止引擎的私有副本和未完成暂存。
  rm -rf -- "$NEXUS_RUN_DIR"/qwen4-tokenizer-*-* "$NEXUS_RUN_DIR"/.qwen4-stage-* "$NEXUS_RUN_DIR"/voice_refs 2>/dev/null || true
  rm -rf "${NEXUS_RUN_DIR}"/probe.* "${NEXUS_RUN_DIR}"/whl.* "${NEXUS_RUN_DIR}"/asr_tmp 2>/dev/null || true
fi
# 历史 /tmp 文件严格校验非软链且属于当前用户才删除，防止超级用户或共享主机跨用户误删。
for _lf in /tmp/nexus_*_runner_*.sh /tmp/nexus_mm_server_*.py /tmp/nexus_asr_server_*.py /tmp/nexus_vllm_*.log /tmp/nexus_gguf_*.log /tmp/nexus_mm_*.log /tmp/nexus_custom_*.log /tmp/nexus_*_path_*.txt; do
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
    rm -f -- "$meta" || exit 1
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
    for _cd in "$_nh/.cache/colab-nexus/mm_models" "$_nh/.cache/colab-nexus/gguf_models"; do
      if _nexus_safe_path "$_cd"; then
        _nexus_clean_cache_dir "$_cd"
      elif [ -e "$_cd" ] || [ -L "$_cd" ]; then
        echo "[安全拦截] 已跳过不安全的私有模型缓存目录" >&2
      fi
    done
  fi
  for _cd in "/tmp/colab-nexus-mm-models-$(id -u)" "/tmp/colab-nexus-gguf-models-$(id -u)" /tmp/nexus_mm_models /tmp/nexus_gguf_models /tmp/nexus-llama-dl-*; do
    _nexus_clean_cache_dir "$_cd"
  done
  for _cd in "${NEXUS_MM_CACHE_DIR:-}" "${NEXUS_GGUF_CACHE_DIR:-}"; do
    [ -n "$_cd" ] || continue
    if _nexus_safe_path "$_cd"; then
      _nexus_clean_cache_dir "$_cd"
    elif [ -e "$_cd" ] || [ -L "$_cd" ]; then
      echo "[安全拦截] 已跳过不安全的自定义缓存目录" >&2
    fi
  done
  _hub="${HF_HUB_CACHE:-$HOME/.cache/huggingface/hub}"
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
  echo "__NEXUS_RESET_REMAINING__:$(nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null | grep -c '[0-9]' || true)"
fi
echo "__NEXUS_RESET_DONE__"
