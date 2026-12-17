#!/usr/bin/env bash
# 星穹算力台二代：平台级 GGUF / llama-server 自动安装、智能选片与 --reasoning-format 自动识别启动脚本
set -e
umask 077

export NEXUS_GGUF_REPO="{{MODEL_ID}}"
export NEXUS_GGUF_QUANT="{{QUANT_TAG}}"
export NEXUS_GGUF_CTX="{{CTX_SIZE}}"
export NEXUS_GGUF_NGL="{{NGL}}"
export NEXUS_GGUF_PORT="{{PORT}}"
export NEXUS_GGUF_CHAT_TEMPLATE="{{CHAT_TEMPLATE}}"
export NEXUS_GGUF_DISABLE_JINJA="{{DISABLE_JINJA}}"
export HF_XET_HIGH_PERFORMANCE="1"
if "${NEXUS_MM_PY:-python3}" -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi
export HF_HUB_DOWNLOAD_TIMEOUT="60"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
{{HF_ENV}}
{{RUN_DIR}}
RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_gguf_runner_${NEXUS_GGUF_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_gguf_${NEXUS_GGUF_PORT}.log"
rm -f "$RUNNER_SCRIPT"
cat <<'__NEXUS_GGUF_RUNNER__' > "$RUNNER_SCRIPT"
#!/usr/bin/env bash
set -e
umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_GGUF_PORT}.pid" 2>/dev/null || true
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
export HF_XET_HIGH_PERFORMANCE="1"
if "${NEXUS_MM_PY:-python3}" -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi
export HF_HUB_DOWNLOAD_TIMEOUT="60"
export HF_HUB_DISABLE_PROGRESS_BARS="1"

# 注入 Colab CUDA 12/13 驱动与共享库路径，保障 libggml-cuda.so 在 --version 自检与真卡卸载阶段均生效
__nexus_export_cuda_libs() {
  for _ndir in /usr/lib64-nvidia /usr/local/lib/python*/dist-packages/nvidia/*/lib /usr/lib/python*/dist-packages/nvidia/*/lib /usr/local/cuda/lib64; do
    if [ -d "$_ndir" ]; then
      case ":${LD_LIBRARY_PATH:-}:" in *":${_ndir}:"*) ;; *) export LD_LIBRARY_PATH="${_ndir}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}" ;; esac
    fi
  done
}
__nexus_llama_server_usable() {
  command -v llama-server >/dev/null 2>&1 && llama-server --version >/dev/null 2>&1
}
__nexus_export_cuda_libs

# 阶段 A：按需自动安装原生 CUDA 加速 llama-server（已有且 --version 与 --jinja 均通过则 0 秒跳过，旧版或损坏则自动重装）
if __nexus_llama_server_usable && llama-server --help 2>&1 | grep -q -- "--jinja"; then
  echo "[自检通过] 已检测到支持 Jinja 工具调用的原生 llama-server，跳过重复安装"
else
  if command -v llama-server >/dev/null 2>&1; then
    if ! llama-server --version >/dev/null 2>&1; then
      echo "[引擎修复] 检测到节点现有 llama-server 无法正常执行（疑似动态库不兼容），正在重新拉取..."
    else
      echo "[引擎升级] 检测到节点现有 llama-server 版本偏旧（未支持 --jinja 工具调用），正在拉取新版..."
    fi
  fi
  python3 - <<'__NEXUS_GGUF_INSTALLER__'
{{GGUF_INSTALLER_PY}}
__NEXUS_GGUF_INSTALLER__
fi
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
__nexus_export_cuda_libs
if ! __nexus_llama_server_usable; then
  echo "[兼容兜底] 原生 llama-server 暂不可用或 --version 自检未通过，确保 llama-cpp-python[server] 可用..."
  if command -v nvidia-smi >/dev/null 2>&1; then
    echo "[性能告警] __NEXUS_CPU_FALLBACK__ 检测到 GPU 但原生 CUDA llama-server 不可用，pip 版 llama-cpp-python 默认为 CPU 构建，推理会显著变慢；请查看上方安装日志后重新部署"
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
__nexus_export_cuda_libs
if __nexus_llama_server_usable; then
  echo "[星穹GGUF] 探测加速设备列表："
  llama-server --list-devices 2>/dev/null | head -n 6 || true
  LLAMA_HELP="$(llama-server --help 2>&1 || true)"
  LLAMA_EXTRA_FLAGS=("-np" "1")
  if printf "%s" "$LLAMA_HELP" | grep -q -- "--metrics"; then
    LLAMA_EXTRA_FLAGS+=("--metrics")
  fi
  if [ "${NEXUS_GGUF_DISABLE_JINJA:-0}" != "1" ]; then
    if printf "%s" "$LLAMA_HELP" | grep -q -- "--jinja"; then
      LLAMA_EXTRA_FLAGS+=("--jinja")
    else
      echo "[星穹GGUF] 警告：当前 llama-server 未提供 --jinja 参数，函数与工具调用可能受限"
    fi
  fi
  if [ -n "${NEXUS_GGUF_CHAT_TEMPLATE:-}" ] && printf "%s" "$LLAMA_HELP" | grep -q -- "--chat-template"; then
    LLAMA_EXTRA_FLAGS+=("--chat-template" "$NEXUS_GGUF_CHAT_TEMPLATE")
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
  echo "[星穹GGUF] 启动附加参数：${LLAMA_EXTRA_FLAGS[*]}"
  exec llama-server -m "$LOCAL_GGUF" --alias "$NEXUS_GGUF_REPO" --host 127.0.0.1 --port "$NEXUS_GGUF_PORT" -c "$NEXUS_GGUF_CTX" -ngl "$NEXUS_GGUF_NGL" "${LLAMA_EXTRA_FLAGS[@]}"
else
  echo "[功能告警] 已回退至 llama-cpp-python 服务端，原生 Jinja 工具模板解析不可用；已尝试启用 chatml-function-calling 兼容模式"
  PY_LLAMA_FLAGS=()
  if python3 -m llama_cpp.server --help 2>&1 | grep -q -- "--chat_format"; then
    PY_LLAMA_FLAGS+=("--chat_format" "chatml-function-calling")
  fi
  exec python3 -m llama_cpp.server --model "$LOCAL_GGUF" --model_alias "$NEXUS_GGUF_REPO" --host 127.0.0.1 --port "$NEXUS_GGUF_PORT" --n_ctx "$NEXUS_GGUF_CTX" --n_gpu_layers "$NEXUS_GGUF_NGL" "${PY_LLAMA_FLAGS[@]}"
fi
__NEXUS_GGUF_RUNNER__
chmod 700 "$RUNNER_SCRIPT"
{{PORT_GUARD_BLOCK}}
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE"
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
