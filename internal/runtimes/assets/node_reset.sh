# 星穹算力台二代：一键把显卡节点重置到纯净状态（不释放运行时，不影响节点保活）
# 1) 结束本站拉起的全部推理进程及其子孙进程；2) Colab 云卡额外结束其余占用显存的计算进程（跳过 Jupyter/Colab/sshd 守护进程）；
# 3) 删除部署脚本、日志与临时文件；4) 可选删除已下载的模型权重缓存。
NEXUS_KILL_ALL_GPU="{{KILL_ALL_GPU}}"
NEXUS_CLEAR_CACHE="{{CLEAR_CACHE}}"
NEXUS_SELF=$$
# 本脚本自身及其祖先（远端执行用的 shell）的命令行里也含匹配关键字，必须排除，否则会把执行中的会话杀掉。
NEXUS_ANCESTORS=" $$ "
_p=$$
for _i in 1 2 3 4 5 6 7 8; do
  _p=$(ps -o ppid= -p "$_p" 2>/dev/null | tr -d ' ')
  case "$_p" in ''|0|1) break ;; esac
  NEXUS_ANCESTORS="$NEXUS_ANCESTORS$_p "
done
NEXUS_PAT='vllm\.entrypoints|llama-server|llama_cpp\.server|nexus_gguf_runner_|nexus_mm_runner_|nexus_mm_server_|nexus_vllm_runner_|nexus_custom_runner_'
NEXUS_ROOTS=$(ps -eo pid=,args= 2>/dev/null | grep -E "$NEXUS_PAT" | grep -v -E 'grep|node_reset' | awk -v self="$NEXUS_SELF" '$1 != self {print $1}' || true)
NEXUS_ALL=$(echo $NEXUS_ROOTS)
NEXUS_FRONTIER="$NEXUS_ALL"
for _depth in 1 2 3 4 5 6; do
  [ -z "$NEXUS_FRONTIER" ] && break
  NEXUS_CHILDREN=$(ps -eo pid=,ppid= 2>/dev/null | awk -v parents=" $NEXUS_FRONTIER " -v self="$NEXUS_SELF" 'index(parents, " " $2 " ") && $1 != self {print $1}' || true)
  NEXUS_CHILDREN=$(echo $NEXUS_CHILDREN)
  [ -z "$NEXUS_CHILDREN" ] && break
  NEXUS_ALL="$NEXUS_ALL $NEXUS_CHILDREN"
  NEXUS_FRONTIER="$NEXUS_CHILDREN"
done
if [ "$NEXUS_KILL_ALL_GPU" = "1" ] && command -v nvidia-smi >/dev/null 2>&1; then
  for gpid in $(nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null | tr -d ' '); do
    case "$gpid" in ''|*[!0-9]*) continue ;; esac
    [ "$gpid" = "$NEXUS_SELF" ] && continue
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
rm -f /tmp/nexus_*_runner_*.sh /tmp/nexus_mm_server_*.py /tmp/nexus_vllm_*.log /tmp/nexus_gguf_*.log /tmp/nexus_mm_*.log /tmp/nexus_custom_*.log /tmp/nexus_*_path_*.txt 2>/dev/null || true
for meta in /tmp/nexus_model_[0-9]*.json; do
  port=${meta#/tmp/nexus_model_}
  case "${port%.json}" in *[!0-9]*) continue ;; esac
  rm -f -- "$meta" || exit 1
done
echo "[重置] 已清理部署脚本、推理日志与临时文件"
if [ "$NEXUS_CLEAR_CACHE" = "1" ]; then
  rm -rf /tmp/nexus_mm_models /tmp/nexus_gguf_models /tmp/nexus-llama-dl-* "${HF_HUB_CACHE:-$HOME/.cache/huggingface/hub}" 2>/dev/null || true
  echo "[重置] 已删除已下载的模型权重缓存（下次部署将重新下载）"
fi
sleep 1
if command -v nvidia-smi >/dev/null 2>&1; then
  echo "__NEXUS_RESET_GPU__:$(nvidia-smi --query-gpu=memory.used,memory.total --format=csv,noheader,nounits 2>/dev/null | head -n 1)"
  echo "__NEXUS_RESET_REMAINING__:$(nvidia-smi --query-compute-apps=pid --format=csv,noheader 2>/dev/null | grep -c '[0-9]' || true)"
fi
echo "__NEXUS_RESET_KILLED__:${NEXUS_KILLED}"
echo "__NEXUS_RESET_DONE__"
