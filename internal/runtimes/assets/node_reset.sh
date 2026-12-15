# 星穹算力台二代：一键把显卡节点重置到纯净状态（不释放运行时，不影响节点保活）
# 1) 结束本站拉起的全部推理进程及其子孙进程（强制重置时同步终止残留训练进程）；2) Colab 云卡额外结束其余占用显存的计算进程（跳过 Jupyter/Colab/sshd 守护进程）；
# 3) 删除私有运行目录及历史遗留部署脚本、日志与临时文件；4) 可选删除已下载的模型权重缓存。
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
NEXUS_PAT='vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_custom_runner_|nexus_asr_server_'
if [ "$NEXUS_KILL_TRAINING" = "1" ]; then
  NEXUS_PAT="${NEXUS_PAT}|nexus_train_job|voice_train\.py"
fi
NEXUS_ROOTS=$(ps -eo pid=,args= 2>/dev/null | grep -E "$NEXUS_PAT" | grep -v -E 'grep|node_reset' | awk -v anc="$NEXUS_ANCESTORS" '!index(anc, " " $1 " ") {print $1}' || true)
NEXUS_ALL=$(echo $NEXUS_ROOTS)
NEXUS_FRONTIER="$NEXUS_ALL"
for _depth in 1 2 3 4 5 6; do
  [ -z "$NEXUS_FRONTIER" ] && break
  NEXUS_CHILDREN=$(ps -eo pid=,ppid= 2>/dev/null | awk -v parents=" $NEXUS_FRONTIER " -v anc="$NEXUS_ANCESTORS" 'index(parents, " " $2 " ") && !index(anc, " " $1 " ") {print $1}' || true)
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
  NEXUS_KILLED=$(echo $NEXUS_ALL | wc -w)
  echo "[重置] 正在结束 $NEXUS_KILLED 个推理相关进程..."
  kill -TERM $NEXUS_ALL 2>/dev/null || true
  for _w in 1 2 3 4 5 6; do
    sleep 0.5
    alive=""
    for p in $NEXUS_ALL; do kill -0 "$p" 2>/dev/null && alive="$alive $p"; done
    [ -z "$alive" ] && break
  done
  [ -n "${alive:-}" ] && kill -KILL $alive 2>/dev/null || true
fi
# 进程清杀完毕即刻上报 __NEXUS_RESET_KILLED__，防止后续清理数十 GB 缓存超时或失败导致已死部署漏回写停服。
echo "__NEXUS_RESET_KILLED__:${NEXUS_KILLED}"
if [ "$_nexus_run_ok" = 1 ] && _nexus_safe_path "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ]; then
  rm -f "${NEXUS_RUN_DIR}"/nexus_*_runner_*.sh "${NEXUS_RUN_DIR}"/nexus_mm_server_*.py "${NEXUS_RUN_DIR}"/nexus_asr_server_*.py "${NEXUS_RUN_DIR}"/nexus_*_*.log "${NEXUS_RUN_DIR}"/nexus_*_path_*.txt "${NEXUS_RUN_DIR}"/nexus_port_*.pid "${NEXUS_RUN_DIR}"/nexus_model_*.json 2>/dev/null || true
  # 仅重置时清理已停止引擎的私有副本和未完成暂存。
  rm -rf -- "$NEXUS_RUN_DIR"/qwen4-tokenizer-*-* "$NEXUS_RUN_DIR"/.qwen4-stage-* "$NEXUS_RUN_DIR"/voice_refs 2>/dev/null || true
  rm -rf "${NEXUS_RUN_DIR}"/probe.* "${NEXUS_RUN_DIR}"/whl.* "${NEXUS_RUN_DIR}"/asr_tmp 2>/dev/null || true
fi
rm -f /tmp/nexus_*_runner_*.sh /tmp/nexus_mm_server_*.py /tmp/nexus_asr_server_*.py /tmp/nexus_vllm_*.log /tmp/nexus_gguf_*.log /tmp/nexus_mm_*.log /tmp/nexus_custom_*.log /tmp/nexus_*_path_*.txt 2>/dev/null || true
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
  rm -rf -- /tmp/nexus_mm_models /tmp/nexus_gguf_models /tmp/nexus-llama-dl-* 2>/dev/null || true
  _hub="${HF_HUB_CACHE:-$HOME/.cache/huggingface/hub}"
  if _nexus_safe_path "$_hub" && [ -d "$_hub" ] && [ -O "$_hub" ]; then
    rm -rf -- "$_hub" 2>/dev/null || true
  elif [ -e "$_hub" ]; then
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
