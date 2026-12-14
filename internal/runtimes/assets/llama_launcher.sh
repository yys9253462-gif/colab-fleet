#!/usr/bin/env bash
# 星穹算力台二代：平台级 GGUF / llama-server 自动安装、智能选片与 --reasoning-format 自动识别启动脚本
set -e
umask 077

export NEXUS_GGUF_REPO="{{MODEL_ID}}"
export NEXUS_GGUF_QUANT="{{QUANT_TAG}}"
export NEXUS_GGUF_CTX="{{CTX_SIZE}}"
export NEXUS_GGUF_NGL="{{NGL}}"
export NEXUS_GGUF_PORT="{{PORT}}"
export HF_XET_HIGH_PERFORMANCE="1"
if "${NEXUS_MM_PY:-python3}" -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi
export HF_HUB_DOWNLOAD_TIMEOUT="60"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"
NEXUS_HF_ENDPOINT="{{HF_ENDPOINT}}"
NEXUS_HF_TOKEN="{{HF_TOKEN}}"
if [ -n "${NEXUS_HF_ENDPOINT:-}" ]; then
  export HF_ENDPOINT="$NEXUS_HF_ENDPOINT"
fi
if [ -n "${NEXUS_HF_TOKEN:-}" ]; then
  export HF_TOKEN="$NEXUS_HF_TOKEN"
  export HUGGING_FACE_HUB_TOKEN="$NEXUS_HF_TOKEN"
fi

# 将按需安装、权重拉取与服务启动并入用户私有 0700 目录下的后台 runner（拆清有效 HOME 与 /tmp 回退分支，绝不对 /tmp 或 / 执行 chmod）
_nh="${HOME:-}"; while [ "$_nh" != "/" ] && [ "${_nh%/}" != "$_nh" ]; do _nh="${_nh%/}"; done
if [ -n "${NEXUS_RUN_DIR:-}" ]; then
  _nr="$NEXUS_RUN_DIR"; while [ "$_nr" != "/" ] && [ "${_nr%/}" != "$_nr" ]; do _nr="${_nr%/}"; done
  case "$_nr" in ""|/|/tmp) echo "[安全拦截] 私有运行目录路径非法" >&2; exit 1 ;; esac
  [ ! -L "$NEXUS_RUN_DIR" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }
  mkdir -p "$NEXUS_RUN_DIR" && [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
elif [ -n "$_nh" ] && [ "$_nh" != "/" ] && [ "$_nh" != "/tmp" ] && [ ! -L "$_nh" ] && [ -d "$_nh" ]; then
  NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"
  for _nd in "$_nh/.cache" "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"; do
    [ ! -L "$_nd" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }
    [ -e "$_nd" ] || mkdir -m 700 "$_nd" 2>/dev/null || true
    [ -d "$_nd" ] && [ ! -L "$_nd" ] && [ -O "$_nd" ] || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
  done
  chmod 700 "$_nh/.cache/colab-nexus" "$NEXUS_RUN_DIR"
else
  NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"
  [ ! -L "$NEXUS_RUN_DIR" ] || { echo "[安全拦截] 私有运行目录存在符号链接" >&2; exit 1; }
  [ -e "$NEXUS_RUN_DIR" ] || mkdir -m 700 "$NEXUS_RUN_DIR" 2>/dev/null || true
  [ -d "$NEXUS_RUN_DIR" ] && [ ! -L "$NEXUS_RUN_DIR" ] && [ -O "$NEXUS_RUN_DIR" ] && chmod 700 "$NEXUS_RUN_DIR" || { echo "[安全拦截] 私有运行目录属主异常" >&2; exit 1; }
fi
export NEXUS_RUN_DIR
RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_gguf_runner_${NEXUS_GGUF_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_gguf_${NEXUS_GGUF_PORT}.log"
rm -f "$RUNNER_SCRIPT"
cat <<'__NEXUS_GGUF_RUNNER__' > "$RUNNER_SCRIPT"
#!/usr/bin/env bash
set -e
umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_GGUF_PORT}.pid" 2>/dev/null || true
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"
export HF_XET_HIGH_PERFORMANCE="1"
if "${NEXUS_MM_PY:-python3}" -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi
export HF_HUB_DOWNLOAD_TIMEOUT="60"
export HF_HUB_DISABLE_PROGRESS_BARS="1"

# 阶段 A：按需自动安装原生 CUDA 加速 llama-server（已有且可执行则 0 秒跳过）
if command -v llama-server >/dev/null 2>&1 && llama-server --version >/dev/null 2>&1; then
  echo "[自检通过] 已检测到原生 llama-server，跳过重复安装"
else
  python3 - <<'__NEXUS_GGUF_INSTALLER__'
{{GGUF_INSTALLER_PY}}
__NEXUS_GGUF_INSTALLER__
fi
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"
if ! command -v llama-server >/dev/null 2>&1; then
  echo "[兼容兜底] 原生 llama-server 暂不可用，确保 llama-cpp-python[server] 可用..."
  if command -v nvidia-smi >/dev/null 2>&1; then
    echo "[性能告警] __NEXUS_CPU_FALLBACK__ 检测到 GPU 但原生 CUDA llama-server 安装失败，pip 版 llama-cpp-python 默认为 CPU 构建，推理会显著变慢；请查看上方安装日志后重新部署"
  fi
  python3 -c "import llama_cpp" >/dev/null 2>&1 || python3 -m pip install -q -U "llama-cpp-python[server]" || true
fi
python3 -c "import huggingface_hub" >/dev/null 2>&1 || python3 -m pip install -q -U huggingface_hub || true
if ! python3 -c "import hf_transfer" >/dev/null 2>&1; then
  (command -v uv >/dev/null 2>&1 && uv pip install --system hf_transfer) || python3 -m pip install -q hf_transfer || true
fi
export HF_XET_HIGH_PERFORMANCE="1"
if python3 -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi

# 阶段 B：权重解析拉取与推理拉起（带前置防爆盘体检与 3 秒字节进度）
export NEXUS_GGUF_PATH_FILE="${NEXUS_RUN_DIR}/nexus_gguf_path_${NEXUS_GGUF_PORT}.txt"
rm -f "$NEXUS_GGUF_PATH_FILE"
python3 - <<'__NEXUS_GGUF_RESOLVER__'
{{GGUF_RESOLVER_PY}}
__NEXUS_GGUF_RESOLVER__
LOCAL_GGUF="$(cat "$NEXUS_GGUF_PATH_FILE")"
if [ -z "$LOCAL_GGUF" ] || [ ! -f "$LOCAL_GGUF" ]; then
  echo "[星穹GGUF] 错误：未能获取有效本地权重文件路径" >&2
  exit 1
fi
echo "[星穹GGUF] 权重已就绪，开始加载模型：$LOCAL_GGUF"
# 注入 Colab CUDA 12/13 驱动与共享库路径，保障 libggml-cuda.so 真卡卸载生效
for _ndir in /usr/lib64-nvidia /usr/local/lib/python*/dist-packages/nvidia/*/lib /usr/lib/python*/dist-packages/nvidia/*/lib /usr/local/cuda/lib64; do
  [ -d "$_ndir" ] && export LD_LIBRARY_PATH="${_ndir}:${LD_LIBRARY_PATH:-}"
done
if command -v llama-server >/dev/null 2>&1; then
  echo "[星穹GGUF] 探测加速设备列表："
  llama-server --list-devices 2>/dev/null | head -n 6 || true
  LLAMA_HELP="$(llama-server --help 2>&1 || true)"
  LLAMA_EXTRA_FLAGS=("-np" "1")
  if printf "%s" "$LLAMA_HELP" | grep -q -- "--metrics"; then
    LLAMA_EXTRA_FLAGS+=("--metrics")
  fi
  if printf "%s" "$LLAMA_HELP" | grep -q -- "--jinja"; then
    LLAMA_EXTRA_FLAGS+=("--jinja")
  fi
  if printf "%s" "$LLAMA_HELP" | grep -q -- "--reasoning-format"; then
    if printf "%s" "$LLAMA_HELP" | grep -A 4 -- "--reasoning-format" | grep -qi "auto"; then
      LLAMA_EXTRA_FLAGS+=("--reasoning-format" "auto")
    elif printf "%s" "$LLAMA_HELP" | grep -A 4 -- "--reasoning-format" | grep -qi "deepseek"; then
      LLAMA_EXTRA_FLAGS+=("--reasoning-format" "deepseek")
    else
      LLAMA_EXTRA_FLAGS+=("--reasoning-format" "auto")
    fi
  fi
  exec llama-server -m "$LOCAL_GGUF" --alias "$NEXUS_GGUF_REPO" --host 127.0.0.1 --port "$NEXUS_GGUF_PORT" -c "$NEXUS_GGUF_CTX" -ngl "$NEXUS_GGUF_NGL" "${LLAMA_EXTRA_FLAGS[@]}"
else
  exec python3 -m llama_cpp.server --model "$LOCAL_GGUF" --model_alias "$NEXUS_GGUF_REPO" --host 127.0.0.1 --port "$NEXUS_GGUF_PORT" --n_ctx "$NEXUS_GGUF_CTX" --n_gpu_layers "$NEXUS_GGUF_NGL"
fi
__NEXUS_GGUF_RUNNER__
chmod 700 "$RUNNER_SCRIPT"
{{PORT_GUARD_BLOCK}}
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE"
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
