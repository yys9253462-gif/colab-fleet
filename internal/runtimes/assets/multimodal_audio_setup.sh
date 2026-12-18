# 按音频旗舰引擎家族准备官方源码仓与轻量依赖（严守宿主机 CUDA torch，不硬编码全网卡监听）。
_nexus_clone_repo_safe() {
  local repo_url="$1" target_dir="$2" recursive="$3"
  local parent_dir="${target_dir%/*}"
  mkdir -m 700 -p "$parent_dir" 2>/dev/null || return 1
  [ ! -L "$parent_dir" ] && [ -d "$parent_dir" ] && [ -O "$parent_dir" ] || { echo "[安全拦截] 源码父目录存在符号链接或属主异常：$parent_dir" >&2; return 1; }
  if [ -L "$target_dir" ]; then
    echo "[安全拦截] 源码目录为符号链接：$target_dir" >&2
    return 1
  fi
  if [ ! -d "$target_dir/.git" ]; then
    rm -rf -- "$target_dir" 2>/dev/null || true
    echo "[星穹音频] 正在拉取官方源码仓：${repo_url} -> ${target_dir}"
    if [ "$recursive" = "1" ]; then
      git clone --depth 1 --recursive "$repo_url" "$target_dir"
    else
      git clone --depth 1 "$repo_url" "$target_dir"
    fi
  fi
}

_NEXUS_REPOS_BASE="/opt/nexus-repos"
if ! _nexus_mm_dir_usable "$_NEXUS_REPOS_BASE"; then
  _NEXUS_REPOS_BASE="${HOME}/.local/opt/nexus-repos"
  mkdir -m 700 -p "$_NEXUS_REPOS_BASE" 2>/dev/null || true
fi

if [ "$NEXUS_MM_ENV_PROFILE" = "cosyvoice3" ]; then
  export NEXUS_COSYVOICE_DIR="${_NEXUS_REPOS_BASE}/CosyVoice"
  _nexus_clone_repo_safe "https://github.com/FunAudioLLM/CosyVoice.git" "$NEXUS_COSYVOICE_DIR" "1"
  if ! "$NEXUS_MM_PY" -c "import sys; sys.path.insert(0, '$NEXUS_COSYVOICE_DIR/third_party/Matcha-TTS'); sys.path.insert(0, '$NEXUS_COSYVOICE_DIR'); import cosyvoice.cli.cosyvoice" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 CosyVoice3 轻量运行时依赖（跳过 torch/deepspeed/tensorrt 保护宿主机 CUDA）..."
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q \
      conformer hydra-core HyperPyYAML inflect librosa lightning modelscope onnxruntime-gpu \
      openai-whisper omegaconf pydantic rich soundfile wget x-transformers
  fi
  export PYTHONPATH="${NEXUS_COSYVOICE_DIR}/third_party/Matcha-TTS:${NEXUS_COSYVOICE_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "indextts25" ]; then
  export NEXUS_INDEXTTS_DIR="${_NEXUS_REPOS_BASE}/index-tts"
  _nexus_clone_repo_safe "https://github.com/index-tts/index-tts.git" "$NEXUS_INDEXTTS_DIR" "0"
  if ! "$NEXUS_MM_PY" -c "import sys; sys.path.insert(0, '$NEXUS_INDEXTTS_DIR'); import indextts.infer_v2_5" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 IndexTTS-2.5 源码与轻量依赖..."
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --no-deps -e "$NEXUS_INDEXTTS_DIR"
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q \
      accelerate cn2an descript-audiotools einops ffmpeg-python fugashi unidic-lite \
      g2p-en jieba json5 librosa matplotlib modelscope munch numba omegaconf \
      pandas safetensors sentencepiece textstat requests tqdm transformers soundfile
  fi
  export PYTHONPATH="${NEXUS_INDEXTTS_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "acestep15" ]; then
  export NEXUS_ACESTEP_DIR="${_NEXUS_REPOS_BASE}/ACE-Step-1.5"
  _nexus_clone_repo_safe "https://github.com/ACE-Step/ACE-Step-1.5.git" "$NEXUS_ACESTEP_DIR" "0"
  if ! "$NEXUS_MM_PY" -c "import sys; sys.path.insert(0, '$NEXUS_ACESTEP_DIR'); from acestep.inference import generate_music" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 ACE-Step 1.5 源码与轻量依赖..."
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --no-deps -e "$NEXUS_ACESTEP_DIR"
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q \
      diffusers accelerate scipy soundfile loguru einops diskcache numba \
      vector-quantize-pytorch python-multipart fastapi uvicorn safetensors
  fi
  export PYTHONPATH="${NEXUS_ACESTEP_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "yue2" ]; then
  export NEXUS_YUE2_DIR="${_NEXUS_REPOS_BASE}/YuE"
  _nexus_clone_repo_safe "https://github.com/multimodal-art-projection/YuE.git" "$NEXUS_YUE2_DIR" "0"
  if ! "$NEXUS_MM_PY" -c "import sys; sys.path.insert(0, '$NEXUS_YUE2_DIR/src'); from yue2 import YuE2Pipeline" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 YuE2 源码与轻量依赖..."
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --no-deps -e "$NEXUS_YUE2_DIR"
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q \
      huggingface-hub safetensors tiktoken numpy soundfile accelerate transformers fastapi uvicorn
  fi
  export PYTHONPATH="${NEXUS_YUE2_DIR}/src:${NEXUS_YUE2_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "moss-tts" ]; then
  if ! "$NEXUS_MM_PY" -c "import orjson, librosa, tiktoken, scipy, einops, transformers; v=tuple(int(x) for x in transformers.__version__.split('.')[:2] if x.isdigit()); assert v >= (5, 0)" >/dev/null 2>&1; then
    echo "[星穹音频] 正在补装 MOSS-TTS v1.5 依赖（transformers>=5.0）..."
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q \
      "transformers>=5.0.0" accelerate safetensors orjson scipy librosa tiktoken einops pyyaml soundfile fastapi uvicorn
  fi
elif [ "$NEXUS_MM_ENV_PROFILE" = "sglang-omni" ]; then
  # Fish Audio Drama 3 INT4 依赖 GPTQ-Marlin 算子，仅支持 Compute Capability >= 8.0（A100/L4/G4）。
  "$NEXUS_MM_PY" -c 'import torch,sys; assert torch.cuda.is_available(), "未检测到可用 CUDA 显卡"; maj,min=torch.cuda.get_device_capability(0); print(f"[星穹音频] 检测到 CUDA 算力 {maj}.{min}"); sys.exit(0 if maj >= 8 else 19)' || {
    _cap_rc=$?
    if [ "$_cap_rc" -eq 19 ]; then
      echo "[星穹音频] 错误：Fish Audio Drama 3 INT4 需要 Compute Capability >= 8.0（A100 / G4 等显卡），当前显卡不支持 GPTQ-Marlin。" >&2
    fi
    exit 1
  }
  export NEXUS_SGLANG_OMNI_DIR="${_NEXUS_REPOS_BASE}/sglang-omni"
  _nexus_clone_repo_safe "https://github.com/sgl-project/sglang-omni.git" "$NEXUS_SGLANG_OMNI_DIR" "0"
  if ! "$NEXUS_MM_PY" -c "import shutil,sys; sys.exit(0 if shutil.which('sgl-omni') else 1)" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 SGLang Omni（含 Fish Audio Drama 3 支持）..."
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --pre -e "${NEXUS_SGLANG_OMNI_DIR}[fishaudio]"
  fi
fi
