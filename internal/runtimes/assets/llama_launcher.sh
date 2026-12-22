#!/usr/bin/env bash
# 星穹算力台二代：平台级 GGUF / llama-server 自动安装、排他锁保护、智能选片与推理格式自动识别启动脚本
set -e
set -f
umask 077

export NEXUS_GGUF_REPO="{{MODEL_ID}}"
export NEXUS_GGUF_QUANT="{{QUANT_TAG}}"
export NEXUS_GGUF_CTX="{{CTX_SIZE}}"
export NEXUS_GGUF_NGL="{{NGL}}"
export NEXUS_GGUF_PORT="{{PORT}}"
export NEXUS_GGUF_CHAT_TEMPLATE="{{CHAT_TEMPLATE}}"
export NEXUS_GGUF_DISABLE_JINJA="{{DISABLE_JINJA}}"
_NEXUS_CFG_PARALLEL="{{PARALLEL_SLOTS}}"
if [ -n "$_NEXUS_CFG_PARALLEL" ]; then export NEXUS_LLAMA_PARALLEL="$_NEXUS_CFG_PARALLEL"; else export NEXUS_LLAMA_PARALLEL="${NEXUS_LLAMA_PARALLEL:-}"; fi
_NEXUS_CFG_FLASH_ATTN="{{FLASH_ATTN}}"
if [ -n "$_NEXUS_CFG_FLASH_ATTN" ]; then export NEXUS_LLAMA_FLASH_ATTN="$_NEXUS_CFG_FLASH_ATTN"; else export NEXUS_LLAMA_FLASH_ATTN="${NEXUS_LLAMA_FLASH_ATTN:-}"; fi
_NEXUS_CFG_REASONING_FORMAT="{{REASONING_FORMAT}}"
if [ -n "$_NEXUS_CFG_REASONING_FORMAT" ]; then export NEXUS_LLAMA_REASONING_FORMAT="$_NEXUS_CFG_REASONING_FORMAT"; else export NEXUS_LLAMA_REASONING_FORMAT="${NEXUS_LLAMA_REASONING_FORMAT:-}"; fi
_NEXUS_CFG_REASONING_EFFORT="{{REASONING_EFFORT}}"
if [ -n "$_NEXUS_CFG_REASONING_EFFORT" ]; then export NEXUS_LLAMA_REASONING_EFFORT="$_NEXUS_CFG_REASONING_EFFORT"; else export NEXUS_LLAMA_REASONING_EFFORT="${NEXUS_LLAMA_REASONING_EFFORT:-}"; fi
_NEXUS_CFG_REASONING_BUDGET="{{REASONING_BUDGET}}"
if [ -n "$_NEXUS_CFG_REASONING_BUDGET" ]; then export NEXUS_LLAMA_REASONING_BUDGET="$_NEXUS_CFG_REASONING_BUDGET"; else export NEXUS_LLAMA_REASONING_BUDGET="${NEXUS_LLAMA_REASONING_BUDGET:-}"; fi
_NEXUS_CFG_KV_CACHE_TYPE="{{KV_CACHE_TYPE}}"
if [ -n "$_NEXUS_CFG_KV_CACHE_TYPE" ]; then export NEXUS_LLAMA_KV_CACHE_TYPE="$_NEXUS_CFG_KV_CACHE_TYPE"; else export NEXUS_LLAMA_KV_CACHE_TYPE="${NEXUS_LLAMA_KV_CACHE_TYPE:-}"; fi
_NEXUS_CFG_SPEC_DFLASH="{{SPEC_DFLASH}}"
if [ -n "$_NEXUS_CFG_SPEC_DFLASH" ]; then export NEXUS_LLAMA_SPEC_DFLASH="$_NEXUS_CFG_SPEC_DFLASH"; else export NEXUS_LLAMA_SPEC_DFLASH="${NEXUS_LLAMA_SPEC_DFLASH:-}"; fi
_NEXUS_CFG_SPEC_MODE="{{SPEC_MODE}}"; export NEXUS_LLAMA_SPEC_MODE="${_NEXUS_CFG_SPEC_MODE:-${NEXUS_LLAMA_SPEC_MODE:-}}"
_NEXUS_CFG_SPEC_DRAFT_N_MAX="{{SPEC_DRAFT_N_MAX}}"; export NEXUS_LLAMA_SPEC_DRAFT_N_MAX="${_NEXUS_CFG_SPEC_DRAFT_N_MAX:-${NEXUS_LLAMA_SPEC_DRAFT_N_MAX:-}}"
_NEXUS_CFG_N_CPU_MOE="{{N_CPU_MOE}}"; export NEXUS_LLAMA_N_CPU_MOE="${_NEXUS_CFG_N_CPU_MOE:-${NEXUS_LLAMA_N_CPU_MOE:-}}"
_NEXUS_CFG_MMPROJ="{{MMPROJ}}"; export NEXUS_LLAMA_MMPROJ="${_NEXUS_CFG_MMPROJ:-${NEXUS_LLAMA_MMPROJ:-}}"
export NEXUS_LLAMA_TOTAL_LAYERS="{{TOTAL_LAYERS}}" NEXUS_GGUF_LORA_REPO="{{LORA_REPO}}" NEXUS_GGUF_LORA_FILE="{{LORA_FILE}}"
export NEXUS_REQUIRED_DISK_GB="{{REQUIRED_DISK_GB}}" NEXUS_CURRENT_REPO="{{MODEL_ID}}"
export HF_HUB_DOWNLOAD_TIMEOUT="60" HF_HUB_ETAG_TIMEOUT="15"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
{{HF_ENV}}
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
{{RUN_DIR}}
{{PORT_GUARD_BLOCK}}
RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_gguf_runner_${NEXUS_GGUF_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_gguf_${NEXUS_GGUF_PORT}.log"
RUNNER_TMP="$(mktemp "${NEXUS_RUN_DIR}/.gguf_run_${NEXUS_GGUF_PORT}.XXXXXX")"
trap 'rm -f -- "${RUNNER_TMP:-}" 2>/dev/null || true' EXIT
cat <<'__NEXUS_GGUF_RUNNER__' > "$RUNNER_TMP"
#!/usr/bin/env bash
set -e
set -f
umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_GGUF_PORT}.pid" 2>/dev/null || true
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
export HF_HUB_DOWNLOAD_TIMEOUT="60" HF_HUB_ETAG_TIMEOUT="15"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
{{DISK_RECLAIM_BLOCK}}
_nexus_disk_reclaim

# 注入 Colab CUDA 12/13 驱动与共享库路径，局部允许通配符展开并立即恢复 set -f
__nexus_export_cuda_libs() {
  set +f
  for _ndir in /usr/lib64-nvidia /usr/local/lib/python*/dist-packages/nvidia/*/lib /usr/lib/python*/dist-packages/nvidia/*/lib /usr/local/cuda/lib64; do
    if [ -d "$_ndir" ]; then
      case ":${LD_LIBRARY_PATH:-}:" in *":${_ndir}:"*) ;; *) export LD_LIBRARY_PATH="${_ndir}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" ;; esac
    fi
  done
  set -f
}
_NEXUS_LLAMA_USABLE=""
__nexus_llama_server_usable() {
  if [ -z "$_NEXUS_LLAMA_USABLE" ]; then
    if command -v llama-server >/dev/null 2>&1 && llama-server --version >/dev/null 2>&1; then
      _NEXUS_LLAMA_USABLE="1"
    else
      _NEXUS_LLAMA_USABLE="0"
    fi
  fi
  [ "$_NEXUS_LLAMA_USABLE" = "1" ]
}
__nexus_llama_lock_path() {
  # 锁文件始终固定落在 NEXUS_RUN_DIR，杜绝 /opt/nexus-llama 初创前后形成双路径锁脑裂，并避免被安装器旧物清理误删。
  printf '%s/.nexus_llama_launcher.lock' "${NEXUS_RUN_DIR}"
}
__nexus_export_cuda_libs

# 阶段 A：按需自动安装原生 CUDA 加速 llama-server（并发受排他锁保护，拿到锁后双重检查避免重复拉取）
if __nexus_llama_server_usable && llama-server --help 2>&1 | grep -q -- "--jinja"; then
  echo "[自检通过] 已检测到支持 Jinja 工具调用的原生 llama-server，跳过重复安装"
else
  _ll_lock="$(__nexus_llama_lock_path)"
  if [ -L "$_ll_lock" ] || { [ -e "$_ll_lock" ] && { [ ! -f "$_ll_lock" ] || [ ! -O "$_ll_lock" ]; }; }; then
    echo "[安全拦截] llama 安装锁文件非法：$_ll_lock" >&2
    exit 1
  fi
  _ll_lock_mode=""
  _nexus_ll_unlock() {
    if [ "$_ll_lock_mode" = "flock" ]; then
      flock -u 8 2>/dev/null || true
      exec 8>&- 2>/dev/null || true
    elif [ "$_ll_lock_mode" = "py" ]; then
      [ -n "${_LL_LOCK_CO[1]:-}" ] && eval "exec ${_LL_LOCK_CO[1]}>&-" 2>/dev/null || true
      [ -n "${_LL_LOCK_CO[0]:-}" ] && eval "exec ${_LL_LOCK_CO[0]}<&-" 2>/dev/null || true
      [ -n "${_LL_LOCK_CO_PID:-}" ] && { kill -TERM "$_LL_LOCK_CO_PID" 2>/dev/null || true; wait "$_LL_LOCK_CO_PID" 2>/dev/null || true; }
      unset _LL_LOCK_CO _LL_LOCK_CO_PID 2>/dev/null || true
    fi
    _ll_lock_mode=""
    trap - EXIT 2>/dev/null || true
  }
  if command -v flock >/dev/null 2>&1; then
    exec 8>>"$_ll_lock"
    if ! flock -x -w "${NEXUS_LOCK_TIMEOUT:-300}" 8; then
      exec 8>&- 2>/dev/null || true
      echo "[安全拦截] 等待 llama-server 安装排他锁超时：$_ll_lock" >&2
      exit 1
    fi
    _ll_lock_mode="flock"
    trap _nexus_ll_unlock EXIT
  elif command -v python3 >/dev/null 2>&1; then
    _ll_ok=""
    coproc _LL_LOCK_CO { python3 -c 'import fcntl,os,stat,sys,time;fd=os.open(sys.argv[1],os.O_CREAT|os.O_RDWR|getattr(os,"O_NOFOLLOW",0),0o600);st=os.fstat(fd);uid=os.getuid() if hasattr(os,"getuid") else None;assert stat.S_ISREG(st.st_mode) and (uid is None or st.st_uid==uid);end=time.monotonic()+float(sys.argv[2]);
while True:
 try: fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB); break
 except BlockingIOError:
  if time.monotonic()>=end: sys.exit(2)
  time.sleep(0.1)
print("OK",flush=True);sys.stdin.read()' "$_ll_lock" "${NEXUS_LOCK_TIMEOUT:-300}"; }
    _ll_lock_mode="py"
    [ -n "${_LL_LOCK_CO[0]:-}" ] && IFS= read -r -t "${NEXUS_LOCK_TIMEOUT:-300}" _ll_ok <&"${_LL_LOCK_CO[0]}" || true
    [ "${_ll_ok%$'\r'}" = "OK" ] || { _nexus_ll_unlock; echo "[安全拦截] 获取 llama-server 安装排他锁失败：$_ll_lock" >&2; exit 1; }
    trap _nexus_ll_unlock EXIT
  fi
  _NEXUS_LLAMA_USABLE=""
  if __nexus_llama_server_usable && llama-server --help 2>&1 | grep -q -- "--jinja"; then
    echo "[自检通过] 并发前置部署已完成 llama-server 安装，跳过重复拉取"
  else
    if command -v llama-server >/dev/null 2>&1; then
      if ! __nexus_llama_server_usable; then
        echo "[引擎修复] 检测到节点现有 llama-server 无法正常执行（疑似动态库不兼容），正在重新拉取..."
      else
        echo "[引擎升级] 检测到节点现有 llama-server 版本偏旧（未支持 --jinja 工具调用），正在拉取新版..."
      fi
    fi
    python3 - <<'__NEXUS_GGUF_INSTALLER__'
{{GGUF_INSTALLER_PY}}
__NEXUS_GGUF_INSTALLER__
  fi
  _nexus_ll_unlock
fi
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
__nexus_export_cuda_libs
_NEXUS_LLAMA_USABLE=""
if ! __nexus_llama_server_usable; then
  echo "[兼容兜底] 原生 llama-server 暂不可用或 --version 自检未通过，确保 llama-cpp-python[server] 可用..."
  if command -v nvidia-smi >/dev/null 2>&1; then
    echo "[性能告警] __NEXUS_CPU_FALLBACK__ 检测到 GPU 但原生 CUDA llama-server 不可用，pip 版 llama-cpp-python 默认为 CPU 构建，推理会显著变慢；请查看上方安装日志后重新部署"
  fi
  if ! python3 -c "import llama_cpp" >/dev/null 2>&1; then
    python3 -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 --retries 2 -q "llama-cpp-python[server]" \
      || echo "[星穹GGUF] 警告：安装兜底 llama-cpp-python[server] 失败" >&2
  fi
fi
python3 -c "import huggingface_hub" >/dev/null 2>&1 || python3 -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 -q huggingface_hub || true
if ! python3 -c "import hf_transfer" >/dev/null 2>&1; then
  (command -v uv >/dev/null 2>&1 && uv pip install --system hf_transfer) || python3 -m pip install --prefer-binary --timeout 60 -q hf_transfer || true
fi
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
if python3 -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi

# 阶段 B：权重解析拉取与推理拉起（带前置防爆盘体检与 3 秒字节进度）
export NEXUS_GGUF_PATH_FILE="${NEXUS_RUN_DIR}/nexus_gguf_path_${NEXUS_GGUF_PORT}.txt"
export NEXUS_GGUF_DRAFT_PATH_FILE="${NEXUS_RUN_DIR}/nexus_gguf_draft_${NEXUS_GGUF_PORT}.txt"
export NEXUS_GGUF_DRAFT_KIND_FILE="${NEXUS_RUN_DIR}/nexus_gguf_draft_kind_${NEXUS_GGUF_PORT}.txt"
export NEXUS_GGUF_MMPROJ_PATH_FILE="${NEXUS_RUN_DIR}/nexus_gguf_mmproj_${NEXUS_GGUF_PORT}.txt"
export NEXUS_GGUF_LORA_PATH_FILE="${NEXUS_RUN_DIR}/nexus_gguf_lora_${NEXUS_GGUF_PORT}.txt"
rm -f "$NEXUS_GGUF_PATH_FILE" "$NEXUS_GGUF_DRAFT_PATH_FILE" "$NEXUS_GGUF_DRAFT_KIND_FILE" "$NEXUS_GGUF_MMPROJ_PATH_FILE" "$NEXUS_GGUF_LORA_PATH_FILE"
python3 - <<'__NEXUS_GGUF_RESOLVER__'
{{GGUF_RESOLVER_PY}}
__NEXUS_GGUF_RESOLVER__
LOCAL_GGUF="$(cat "$NEXUS_GGUF_PATH_FILE")"
if [ -z "$LOCAL_GGUF" ] || [ ! -f "$LOCAL_GGUF" ]; then
  echo "[星穹GGUF] 错误：未能获取有效本地权重文件路径" >&2
  exit 1
fi
_nexus_read_safe_path() {
  local pf="$1" v=""
  if [ -n "$pf" ] && [ -f "$pf" ] && [ ! -L "$pf" ]; then
    v="$(cat "$pf" 2>/dev/null || true)"
    if [ -n "$v" ] && [ -f "$v" ] && [ ! -L "$v" ]; then
      printf '%s' "$v"
    fi
  fi
  return 0
}
LOCAL_DRAFT="$(_nexus_read_safe_path "$NEXUS_GGUF_DRAFT_PATH_FILE")"
LOCAL_DRAFT_KIND=""
if [ -f "$NEXUS_GGUF_DRAFT_KIND_FILE" ] && [ ! -L "$NEXUS_GGUF_DRAFT_KIND_FILE" ]; then
  LOCAL_DRAFT_KIND="$(cat "$NEXUS_GGUF_DRAFT_KIND_FILE" 2>/dev/null || true)"
fi
LOCAL_MMPROJ="$(_nexus_read_safe_path "$NEXUS_GGUF_MMPROJ_PATH_FILE")"
LOCAL_LORA="$(_nexus_read_safe_path "$NEXUS_GGUF_LORA_PATH_FILE")"
echo "[星穹GGUF] 权重已就绪，开始加载模型：$LOCAL_GGUF"
__nexus_export_cuda_libs
if __nexus_llama_server_usable; then
  echo "[星穹GGUF] 探测加速设备列表："
  llama-server --list-devices 2>/dev/null | head -n 6 || true
  LLAMA_HELP="$(llama-server --help 2>&1 || true)"

  # 统一采集显卡显存、主模型与配套 DFlash 草稿权重体积，供无损投机加速与并发槽位决策共享。
  _gpu_csv="$(nvidia-smi --query-gpu=memory.total,memory.free --format=csv,noheader,nounits 2>/dev/null | head -n 1 || true)"
  _gpu_tot="$(printf '%s' "$_gpu_csv" | awk -F',' '{gsub(/[^0-9]/,"",$1); print $1}')"
  _gpu_free="$(printf '%s' "$_gpu_csv" | awk -F',' '{gsub(/[^0-9]/,"",$2); print $2}')"
  _w_bytes="${NEXUS_LLAMA_MOCK_WEIGHT_BYTES:-}"
  if [ -z "$_w_bytes" ]; then
    _w_bytes="$(stat -c%s "$LOCAL_GGUF" 2>/dev/null || wc -c < "$LOCAL_GGUF" 2>/dev/null || echo 0)"
  fi
  _w_bytes="${_w_bytes//[^0-9]/}"
  : "${_w_bytes:=0}"
  _w_mib=$(( _w_bytes / 1048576 ))
  _draft_mib=0; _mmproj_mib=0
  if [ -n "$LOCAL_DRAFT" ]; then
    _draft_bytes="${NEXUS_LLAMA_MOCK_DRAFT_BYTES:-$(stat -c%s "$LOCAL_DRAFT" 2>/dev/null || wc -c < "$LOCAL_DRAFT" 2>/dev/null || echo 0)}"
    _draft_bytes="${_draft_bytes//[^0-9]/}"; _draft_mib=$(( ${_draft_bytes:-0} / 1048576 ))
  fi
  if [ -n "$LOCAL_MMPROJ" ]; then
    _mm_bytes="${NEXUS_LLAMA_MOCK_MMPROJ_BYTES:-$(stat -c%s "$LOCAL_MMPROJ" 2>/dev/null || wc -c < "$LOCAL_MMPROJ" 2>/dev/null || echo 0)}"
    _mm_bytes="${_mm_bytes//[^0-9]/}"; _mmproj_mib=$(( ${_mm_bytes:-0} / 1048576 ))
  fi

  # 场景化投机解码判定（支持 DFlash2/DFlash、MTP 外部/内置草稿头及关闭逃生口，均受显存余量守卫）。
  _dflash_active=0; _dflash_type=""; _spec_n_max=""
  _spec_mode="$(printf '%s' "${NEXUS_LLAMA_SPEC_MODE:-}" | tr '[:upper:]' '[:lower:]')"
  if [ -z "$_spec_mode" ]; then
    _dflash_req="$(printf '%s' "${NEXUS_LLAMA_SPEC_DFLASH:-auto}" | tr '[:upper:]' '[:lower:]')"
    case "$_dflash_req" in off|0|false|none) _spec_mode="off" ;; on|1|true) _spec_mode="on" ;; *) _spec_mode="auto" ;; esac
  fi
  if [ "$_spec_mode" != "off" ] && printf "%s" "$LLAMA_HELP" | grep -q -- "--spec-type"; then
    _want_mtp=0
    if [ "$_spec_mode" = "mtp" ] || { [ "$_spec_mode" = "auto" ] && [ "$LOCAL_DRAFT_KIND" = "mtp" ]; }; then
      _want_mtp=1
    fi
    if [ "$_want_mtp" = "1" ]; then
      if printf "%s" "$LLAMA_HELP" | grep -q -- "draft-mtp"; then
        _dflash_type="draft-mtp"; _spec_n_max="${NEXUS_LLAMA_SPEC_DRAFT_N_MAX:-1}"
      fi
    elif [ -n "$LOCAL_DRAFT" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-md|--model-draft|--spec-draft-model)([[:space:]=,]|$)'; then
      if printf "%s" "$LLAMA_HELP" | grep -q -- "draft-dflash2"; then _dflash_type="draft-dflash2"
      elif printf "%s" "$LLAMA_HELP" | grep -q -- "draft-dflash"; then _dflash_type="draft-dflash"
      fi
      _spec_n_max="${NEXUS_LLAMA_SPEC_DRAFT_N_MAX:-15}"
    fi
    if [ -n "$_dflash_type" ]; then
      _dflash_min_headroom=1536
      if [ "$_spec_mode" = "on" ] || [ "$_spec_mode" = "dflash" ] || [ "$_spec_mode" = "mtp" ]; then
        _dflash_min_headroom=512
      fi
      if [ -n "$_gpu_free" ] && [ "$_w_mib" -gt 0 ]; then
        _dflash_headroom=$(( _gpu_free - _w_mib - _draft_mib ))
        if [ "$_dflash_headroom" -ge "$_dflash_min_headroom" ]; then
          _dflash_active=1
        else
          echo "[星穹GGUF] 提示：显卡显存余量紧凑（扣除主/草稿权重后仅剩 ${_dflash_headroom} MiB），已自动跳过 DFlash 投机加速以保障主模型稳跑"
        fi
      else
        _dflash_active=1
      fi
    fi
  fi

  # 按显式覆盖或显卡物理显存余量安全决策并发槽位（-np）与有效总上下文（-c），防止爆显存或切碎大上下文。
  # 自动启用 DFlash 投机加速时优先单槽以最大化单路提速（2.3x~3.1x），显式 parallel_slots 覆盖仍完全尊重。
  _nexus_effective_ctx="${NEXUS_GGUF_CTX:-16384}"
  _nexus_np="1"
  _nexus_raw_np="${NEXUS_LLAMA_PARALLEL:-}"
  case "$_nexus_raw_np" in
    ""|auto|AUTO|0)
      if [ "$_dflash_active" = "0" ] && [ -n "$_gpu_tot" ] && [ -n "$_gpu_free" ] && [ "$_gpu_tot" -ge 48000 ] && [ "$_gpu_free" -ge 40000 ]; then
        _net_free_mib=$(( _gpu_free - _w_mib ))
        if [ "$_nexus_effective_ctx" -ge 2048 ] && [ "$_nexus_effective_ctx" -le 32768 ] && [ "$_net_free_mib" -ge 20480 ]; then
          _nexus_np="2"
          _nexus_effective_ctx=$(( _nexus_effective_ctx * 2 ))
        elif [ "$_nexus_effective_ctx" -gt 32768 ] && [ "$_nexus_effective_ctx" -le 65536 ] && [ "$_net_free_mib" -ge 32768 ]; then
          _nexus_np="2"
          _nexus_effective_ctx=$(( _nexus_effective_ctx * 2 ))
        fi
      fi
      ;;
    *[!0-9]*)
      echo "[星穹GGUF] 警告：忽略非法 NEXUS_LLAMA_PARALLEL 值，已保守回退单槽"
      _nexus_np="1"
      ;;
    *)
      if [ "$_nexus_raw_np" -ge 1 ] && [ "$_nexus_raw_np" -le 16 ]; then
        _nexus_np="$_nexus_raw_np"
      else
        echo "[星穹GGUF] 警告：NEXUS_LLAMA_PARALLEL 越界（允许 1..16），已保守回退单槽"
        _nexus_np="1"
      fi
      ;;
  esac
  LLAMA_EXTRA_FLAGS=("-np" "$_nexus_np")
  echo "[星穹GGUF] 并发槽位与上下文规划：-np=${_nexus_np}，总上下文 -c=${_nexus_effective_ctx}"

  # 先解析期望 KV 缓存精度，确保量化 V 缓存强制要求 -fa on。
  _kv_k=""; _kv_v=""
  _kv_req="$(printf '%s' "${NEXUS_LLAMA_KV_CACHE_TYPE:-auto}" | tr '[:upper:]' '[:lower:]')"
  case "$_kv_req" in
    off|0|false|none) ;;
    q8_0_q4_0|q8_0/q4_0) _kv_k="q8_0"; _kv_v="q4_0" ;;
    auto_128k_q4)
      if [ "$_nexus_effective_ctx" -ge 131072 ]; then _kv_k="q4_0"; _kv_v="q4_0"; else _kv_k="q8_0"; _kv_v="q4_0"; fi ;;
    q8_0|q4_0|q4_1|f16|bf16) _kv_k="$_kv_req"; _kv_v="$_kv_req" ;;
    ""|auto)
      if [ "$_dflash_active" = "1" ] || [ "$_nexus_effective_ctx" -ge 16384 ]; then _kv_k="q8_0"; _kv_v="q8_0"; fi ;;
    *) echo "[星穹GGUF] 警告：忽略非法 NEXUS_LLAMA_KV_CACHE_TYPE 值" ;;
  esac

  # 按 --help 能力探测自动开启闪存注意力（量化 V 缓存将 auto 升级为显式 -fa on；保留 flash_attn=off 逃生口）。
  _fa_enabled=0; _fa_explicit_on=0
  _fa_help="$(printf "%s" "$LLAMA_HELP" | grep -A 2 -E '(^|[[:space:],])(-fa|--flash-attn)([[:space:]=,\[]|$)' || true)"
  if [ -n "$_fa_help" ]; then
    _fa_req="$(printf '%s' "${NEXUS_LLAMA_FLASH_ATTN:-}" | tr '[:upper:]' '[:lower:]')"
    _fa_takes_arg=0
    if printf "%s" "$_fa_help" | grep -qiE '(on\|off|\[on|\{on|\bauto\b)'; then
      _fa_takes_arg=1
    fi
    case "$_kv_v" in
      q4_0|q4_1|q8_0)
        if [ "$_fa_req" = "auto" ]; then
          _fa_req="on"
        fi
        ;;
    esac
    case "$_fa_req" in
      off|0|false)
        if [ "$_fa_takes_arg" = "1" ]; then
          LLAMA_EXTRA_FLAGS+=("-fa" "off")
        fi
        ;;
      auto)
        _fa_enabled=1
        if [ "$_fa_takes_arg" = "1" ]; then LLAMA_EXTRA_FLAGS+=("-fa" "auto"); else LLAMA_EXTRA_FLAGS+=("-fa"); fi ;;
      ""|on|1|true)
        _fa_enabled=1; _fa_explicit_on=1
        if [ "$_fa_takes_arg" = "1" ]; then LLAMA_EXTRA_FLAGS+=("-fa" "on"); else LLAMA_EXTRA_FLAGS+=("-fa"); fi ;;
    esac
  fi

  if [ -n "$_kv_k" ] && [ -n "$_kv_v" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ctk|--cache-type-k)([[:space:]=,]|$)' && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ctv|--cache-type-v)([[:space:]=,]|$)'; then
    _v_quant=0
    case "$_kv_v" in q4_0|q4_1|q8_0) _v_quant=1 ;; esac
    if [ "$_fa_enabled" = "1" ] && { [ "$_v_quant" = "0" ] || [ "$_fa_explicit_on" = "1" ]; }; then
      LLAMA_EXTRA_FLAGS+=("-ctk" "$_kv_k" "-ctv" "$_kv_v")
    else
      echo "[星穹GGUF] 提示：量化 V 缓存需开启 -fa on，当前未启用显式闪存注意力，已安全跳过 KV 量化"
    fi
  fi

  # 挂载投机解码（DFlash2/DFlash 或 MTP）与可选视觉投影/无审查 LoRA，并按需扫描最小可行 --n-cpu-moe N。
  if [ "$_dflash_active" = "1" ]; then
    if [ -n "$LOCAL_DRAFT" ]; then
      LLAMA_EXTRA_FLAGS+=("-md" "$LOCAL_DRAFT")
      if printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ngld|--n-gpu-layers-draft|--spec-draft-ngl)([[:space:]=,]|$)'; then
        LLAMA_EXTRA_FLAGS+=("-ngld" "$NEXUS_GGUF_NGL")
      fi
    fi
    LLAMA_EXTRA_FLAGS+=("--spec-type" "$_dflash_type")
    if [ -n "$_spec_n_max" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--spec-draft-n-max([[:space:]=,]|$)'; then
      LLAMA_EXTRA_FLAGS+=("--spec-draft-n-max" "$_spec_n_max")
    fi
    echo "[星穹GGUF] 已自动启用无损投机加速：${_dflash_type}（草稿权重 $(basename "${LOCAL_DRAFT:-内置MTP}")，n_max=${_spec_n_max:-默认}）"
  fi
  if [ -n "$LOCAL_MMPROJ" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-mm|--mmproj)([[:space:]=,]|$)'; then
    if [ -z "$_gpu_free" ] || [ "$_w_mib" -le 0 ] || [ $(( _gpu_free - _w_mib - _draft_mib - _mmproj_mib )) -ge 768 ]; then
      LLAMA_EXTRA_FLAGS+=("--mmproj" "$LOCAL_MMPROJ")
      echo "[星穹GGUF] 已挂载多模态视觉投影：$(basename "$LOCAL_MMPROJ")"
    else
      echo "[星穹GGUF] 提示：显卡显存余量紧凑，已跳过视觉投影 $(basename "$LOCAL_MMPROJ") 以优先保障主模型运行"
    fi
  fi
  if [ -n "$LOCAL_LORA" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--lora([[:space:]=,]|$)'; then
    LLAMA_EXTRA_FLAGS+=("--lora" "$LOCAL_LORA")
    echo "[星穹GGUF] 已挂载无审查 LoRA 适配器：$(basename "$LOCAL_LORA")"
  fi
  _ncmoe_req="$(printf '%s' "${NEXUS_LLAMA_N_CPU_MOE:-}" | tr '[:upper:]' '[:lower:]')"
  if [ -n "$_ncmoe_req" ] && [ "$_ncmoe_req" != "off" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])(-ncmoe|--n-cpu-moe)([[:space:]=,]|$)'; then
    case "$_ncmoe_req" in
      auto)
        if [ -n "$_gpu_free" ] && [ "$_w_mib" -gt 0 ]; then
          _tot_l="${NEXUS_LLAMA_TOTAL_LAYERS:-40}"; _tot_l="${_tot_l//[^0-9]/}"
          if [ "${_tot_l:-0}" -le 0 ]; then _tot_l=40; fi
          _kv_rate=24
          if [ "$_kv_v" = "q4_0" ]; then _kv_rate=18; fi
          if [ "$_kv_k" = "f16" ] || [ -z "$_kv_k" ]; then _kv_rate=36; fi
          _est_kv_mib=$(( (_nexus_effective_ctx * _nexus_np / 1024) * _kv_rate ))
          _need_mib=$(( _w_mib + _draft_mib + _mmproj_mib + _est_kv_mib + 1024 ))
          _layer_mib=$(( (_w_mib * 85) / (100 * _tot_l) ))
          if [ "$_layer_mib" -lt 64 ]; then _layer_mib=64; fi
          _pick_n=0
          while [ "$_pick_n" -lt "$_tot_l" ] && [ $(( _need_mib - _pick_n * _layer_mib )) -gt "$_gpu_free" ]; do
            _pick_n=$(( _pick_n + 1 ))
          done
          if [ "$_pick_n" -gt 0 ]; then
            LLAMA_EXTRA_FLAGS+=("--n-cpu-moe" "$_pick_n")
            echo "[星穹GGUF] MoE 显存紧凑，自动扫描最小可行卸载层数：--n-cpu-moe ${_pick_n}/${_tot_l}"
          else
            echo "[星穹GGUF] MoE 全层可驻留显存（--n-cpu-moe 最小可行 N=0，全 GPU 满速）"
          fi
        fi ;;
      *[!0-9]*) echo "[星穹GGUF] 警告：忽略非法 NEXUS_LLAMA_N_CPU_MOE 值" ;;
      *)
        if [ "$_ncmoe_req" -ge 1 ] && [ "$_ncmoe_req" -le 128 ]; then
          LLAMA_EXTRA_FLAGS+=("--n-cpu-moe" "$_ncmoe_req")
        fi ;;
    esac
  fi

  if printf "%s" "$LLAMA_HELP" | grep -q -- "--metrics"; then
    LLAMA_EXTRA_FLAGS+=("--metrics")
  fi
  if printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--slots([[:space:]=,]|$)'; then
    LLAMA_EXTRA_FLAGS+=("--slots")
  fi
  if [ "${NEXUS_GGUF_DISABLE_JINJA:-0}" != "1" ]; then
    if printf "%s" "$LLAMA_HELP" | grep -q -- "--jinja"; then
      LLAMA_EXTRA_FLAGS+=("--jinja")
    else
      echo "[星穹GGUF] 警告：当前 llama-server 未提供 --jinja 参数，函数与工具调用可能受限"
    fi
  fi
  if [ -n "${NEXUS_GGUF_CHAT_TEMPLATE:-}" ] && printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--chat-template([[:space:]=,]|$)'; then
    LLAMA_EXTRA_FLAGS+=("--chat-template=${NEXUS_GGUF_CHAT_TEMPLATE}")
  fi
  if printf "%s" "$LLAMA_HELP" | grep -q -- "--reasoning-format"; then
    _rf_override="$(printf '%s' "${NEXUS_LLAMA_REASONING_FORMAT:-}" | tr '[:upper:]' '[:lower:]')"
    case "$_rf_override" in
      auto|deepseek|deepseek-legacy|none)
        LLAMA_EXTRA_FLAGS+=("--reasoning-format" "$_rf_override")
        ;;
      "")
        _rf_help="$(printf "%s" "$LLAMA_HELP" | grep -A 4 -- "--reasoning-format" || true)"
        if printf "%s" "$_rf_help" | grep -qiE '(^|[^a-z0-9_-])auto([^a-z0-9_-]|$)'; then
          LLAMA_EXTRA_FLAGS+=("--reasoning-format" "auto")
        elif printf "%s" "$_rf_help" | grep -qiE '(^|[^a-z0-9_-])deepseek([^a-z0-9_-]|$)'; then
          LLAMA_EXTRA_FLAGS+=("--reasoning-format" "deepseek")
        fi
        ;;
      *)
        echo "[星穹GGUF] 警告：忽略非法 NEXUS_LLAMA_REASONING_FORMAT 覆盖值"
        ;;
    esac
  fi
  if [ -n "${NEXUS_LLAMA_REASONING_EFFORT:-}" ]; then
    _re_val="$(printf '%s' "${NEXUS_LLAMA_REASONING_EFFORT}" | tr '[:upper:]' '[:lower:]')"
    case "$_re_val" in
      low|medium|high|xhigh|minimal|none)
        if printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--reasoning-effort([[:space:]=,]|$)'; then
          LLAMA_EXTRA_FLAGS+=("--reasoning-effort" "$_re_val")
        else
          echo "[星穹GGUF] 提示：当前 llama-server 不支持 --reasoning-effort，已安全跳过"
        fi
        ;;
    esac
  fi
  if [ -n "${NEXUS_LLAMA_REASONING_BUDGET:-}" ]; then
    _rb_val="${NEXUS_LLAMA_REASONING_BUDGET}"
    case "$_rb_val" in
      -1|[0-9]|[0-9][0-9]|[0-9][0-9][0-9]|[0-9][0-9][0-9][0-9]|[0-9][0-9][0-9][0-9][0-9]|[0-9][0-9][0-9][0-9][0-9][0-9])
        if [ "$_rb_val" -ge -1 ] && [ "$_rb_val" -le 131072 ]; then
          if printf "%s" "$LLAMA_HELP" | grep -qE '(^|[[:space:],])--reasoning-budget([[:space:]=,]|$)'; then
            LLAMA_EXTRA_FLAGS+=("--reasoning-budget" "$_rb_val")
          else
            echo "[星穹GGUF] 提示：当前 llama-server 不支持 --reasoning-budget，已安全跳过"
          fi
        fi
        ;;
    esac
  fi
  echo "[星穹GGUF] 启动附加参数：${LLAMA_EXTRA_FLAGS[*]}"
  unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
  exec llama-server -m "$LOCAL_GGUF" --alias "$NEXUS_GGUF_REPO" --host 127.0.0.1 --port "$NEXUS_GGUF_PORT" -c "$_nexus_effective_ctx" -ngl "$NEXUS_GGUF_NGL" "${LLAMA_EXTRA_FLAGS[@]}"
else
  echo "[功能告警] 已回退至 llama-cpp-python 服务端，原生 Jinja 工具模板解析不可用；已尝试启用 chatml-function-calling 兼容模式"
  PY_LLAMA_FLAGS=()
  if python3 -m llama_cpp.server --help 2>&1 | grep -q -- "--chat_format"; then
    PY_LLAMA_FLAGS+=("--chat_format" "chatml-function-calling")
  fi
  unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
  exec python3 -m llama_cpp.server --model "$LOCAL_GGUF" --model_alias "$NEXUS_GGUF_REPO" --host 127.0.0.1 --port "$NEXUS_GGUF_PORT" --n_ctx "$NEXUS_GGUF_CTX" --n_gpu_layers "$NEXUS_GGUF_NGL" "${PY_LLAMA_FLAGS[@]}"
fi
__NEXUS_GGUF_RUNNER__
chmod 700 "$RUNNER_TMP" && mv -f "$RUNNER_TMP" "$RUNNER_SCRIPT" && RUNNER_TMP=""
trap - EXIT
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE" || true
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
