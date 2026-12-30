# 按音频旗舰引擎家族准备官方源码仓与轻量依赖（严守宿主机 CUDA torch、有限超时、残缺自愈与无单引号插值）。
export PIP_PREFER_BINARY=1
export PIP_DEFAULT_TIMEOUT=60

_nexus_run_timeout() {
  local sec="$1"; shift
  if command -v timeout >/dev/null 2>&1; then
    timeout "$sec" "$@"
  else
    "$@"
  fi
}

_nexus_repo_valid() {
  local d="$1" req_sub="${2:-}"
  [ -d "$d/.git" ] && [ ! -L "$d" ] && [ ! -L "$d/.git" ] || return 1
  git -C "$d" rev-parse --verify HEAD >/dev/null 2>&1 || return 1
  if [ -n "$req_sub" ]; then
    [ -d "$d/$req_sub" ] && [ ! -L "$d/$req_sub" ] && [ -n "$(ls -A "$d/$req_sub" 2>/dev/null || true)" ] || return 1
  fi
  return 0
}

_nexus_clone_repo_safe() {
  local repo_url="$1" target_dir="$2" recursive="${3:-0}" req_sub="${4:-}" pin_ref="${5:-}"
  local parent_dir="${target_dir%/*}" tmp_dir="" rev=""
  if declare -F _nexus_mm_safe_chain >/dev/null 2>&1; then
    _nexus_mm_safe_chain "$parent_dir" || { echo "[安全拦截] 源码父目录路径非法：$parent_dir" >&2; return 1; }
  fi
  if declare -F _nexus_mm_dir_usable >/dev/null 2>&1; then
    _nexus_mm_dir_usable "$parent_dir" || { echo "[安全拦截] 源码父目录不可写或权限异常：$parent_dir" >&2; return 1; }
  else
    [ -d "$parent_dir" ] || mkdir -m 700 -p "$parent_dir" 2>/dev/null || return 1
    [ ! -L "$parent_dir" ] && [ -d "$parent_dir" ] && [ -O "$parent_dir" ] || { echo "[安全拦截] 源码父目录存在符号链接或属主异常：$parent_dir" >&2; return 1; }
  fi
  if [ -L "$target_dir" ]; then
    echo "[安全拦截] 源码目录为符号链接：$target_dir" >&2
    return 1
  fi
  if [ -e "$target_dir" ]; then
    if _nexus_repo_valid "$target_dir" "$req_sub"; then
      if [ -z "$pin_ref" ]; then
        return 0
      fi
      local cur_rev=""
      cur_rev="$(git -C "$target_dir" rev-parse HEAD 2>/dev/null || echo "")"
      if [ "$cur_rev" = "$pin_ref" ]; then
        return 0
      fi
      echo "[星穹音频] 检测到源码仓版本漂移（${cur_rev:-unknown} != ${pin_ref}），正在原子切换至锁定修订..." >&2
      if GIT_TERMINAL_PROMPT=0 _nexus_run_timeout 180 git -C "$target_dir" fetch --depth 1 origin "$pin_ref" \
        && git -C "$target_dir" checkout --detach FETCH_HEAD \
        && { [ "$recursive" != "1" ] || GIT_TERMINAL_PROMPT=0 _nexus_run_timeout 180 git -C "$target_dir" submodule update --init --recursive --depth 1; } \
        && _nexus_repo_valid "$target_dir" "$req_sub" \
        && [ "$(git -C "$target_dir" rev-parse HEAD 2>/dev/null || echo "")" = "$pin_ref" ]; then
        return 0
      fi
      echo "[星穹音频] 原地切换锁定修订未完成，清理后重新安全拉取：${target_dir}" >&2
    else
      echo "[星穹音频] 检测到残缺源码仓目录，正在自动清理并重新拉取：${target_dir}" >&2
    fi
    rm -rf -- "$target_dir" 2>/dev/null || return 1
  fi
  tmp_dir="$(mktemp -d "${parent_dir}/.clone.XXXXXX")" || return 1
  echo "[星穹音频] 正在拉取官方源码仓：${repo_url} -> ${target_dir}"
  if [ "$recursive" = "1" ]; then
    GIT_TERMINAL_PROMPT=0 _nexus_run_timeout 300 git clone --depth 1 --recursive --shallow-submodules "$repo_url" "$tmp_dir" || { rm -rf -- "$tmp_dir" 2>/dev/null || true; return 1; }
  else
    GIT_TERMINAL_PROMPT=0 _nexus_run_timeout 300 git clone --depth 1 "$repo_url" "$tmp_dir" || { rm -rf -- "$tmp_dir" 2>/dev/null || true; return 1; }
  fi
  if [ -n "$pin_ref" ]; then
    GIT_TERMINAL_PROMPT=0 _nexus_run_timeout 180 git -C "$tmp_dir" fetch --depth 1 origin "$pin_ref" && \
      git -C "$tmp_dir" checkout --detach FETCH_HEAD && \
      { [ "$recursive" != "1" ] || GIT_TERMINAL_PROMPT=0 _nexus_run_timeout 180 git -C "$tmp_dir" submodule update --init --recursive --depth 1; } || { rm -rf -- "$tmp_dir" 2>/dev/null || true; return 1; }
  fi
  if ! _nexus_repo_valid "$tmp_dir" "$req_sub"; then
    echo "[星穹音频] 错误：源码仓完整性校验未通过：${repo_url}" >&2
    rm -rf -- "$tmp_dir" 2>/dev/null || true
    return 1
  fi
  rev="$(git -C "$tmp_dir" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)"
  mv -f "$tmp_dir" "$target_dir" || { rm -rf -- "$tmp_dir" 2>/dev/null || true; return 1; }
  echo "[星穹音频] 源码仓已就绪（提交 ${rev}）：${target_dir}"
}

_nexus_detect_cuda_whl_tag() {
  local cu_ver="" cap=""
  if [ -n "${NEXUS_SYS_PY:-}" ] && [ -x "$NEXUS_SYS_PY" ]; then
    cu_ver="$("$NEXUS_SYS_PY" -c 'import torch; print(torch.version.cuda or "")' 2>/dev/null || true)"
  fi
  if [ -z "$cu_ver" ] && command -v nvidia-smi >/dev/null 2>&1; then
    cap="$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader 2>/dev/null | head -n 1 | tr -d ' \r' || true)"
    case "$cap" in
      12.*|13.*) echo "cu128"; return 0 ;;
    esac
    cu_ver="$(nvidia-smi 2>/dev/null | sed -n 's/.*CUDA Version:[[:space:]]*\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p' | head -n 1 || true)"
  fi
  case "$cu_ver" in
    13.*) echo "cu130" ;;
    12.8*|12.9*) echo "cu128" ;;
    12.6*|12.7*) echo "cu126" ;;
    12.4*|12.5*) echo "cu124" ;;
    12.1*|12.2*|12.3*) echo "cu121" ;;
    11.8*) echo "cu118" ;;
    *) echo "cu124" ;;
  esac
}

_nexus_audio_torch_snapshot() {
  "$NEXUS_MM_PY" -c 'import torch; print("{}|{}|{}".format(1 if torch.cuda.is_available() else 0, torch.__version__, torch.version.cuda or ""))' 2>/dev/null || echo "0||"
}

_nexus_ensure_isolated_cuda_torch() {
  local pkgs="$1" has_gpu=0 cu_tag="" cap="" idx_list="" idx="" ok=0 snap=""
  if "$NEXUS_MM_PY" -c 'import importlib, sys, torch
for m in sys.argv[1:]: importlib.import_module(m)
' $pkgs >/dev/null 2>&1; then
    snap="$(_nexus_audio_torch_snapshot)"
    if [ "${snap%%|*}" = "1" ] || ! command -v nvidia-smi >/dev/null 2>&1; then
      return 0
    fi
  fi
  if command -v nvidia-smi >/dev/null 2>&1; then
    has_gpu=1
    cap="$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader 2>/dev/null | head -n 1 | tr -d ' \r' || true)"
  fi
  cu_tag="$(_nexus_detect_cuda_whl_tag)"
  case "$cap" in
    12.*|13.*)
      # Blackwell（sm_120+）严禁回退 cu126/cu124 安装不兼容旧轮子，仅尝试 cu130 与 cu128。
      idx_list="https://download.pytorch.org/whl/cu130 https://download.pytorch.org/whl/cu128"
      ;;
    *)
      idx_list="https://download.pytorch.org/whl/${cu_tag} https://download.pytorch.org/whl/cu130 https://download.pytorch.org/whl/cu128 https://download.pytorch.org/whl/cu126 https://download.pytorch.org/whl/cu124"
      ;;
  esac
  # 若历史隔离环境已混装不同 CUDA ABI 的 torch 与 torchaudio，须使用 --reinstall 从单一 PyTorch 源成对对齐重装。
  echo "[星穹音频] 正在为隔离环境从 PyTorch 官方 ${cu_tag} 单一 CUDA 源成对对齐安装 ${pkgs}..."
  local _re_flags=() _p=""
  for _p in $pkgs; do _re_flags+=(--reinstall-package "$_p"); done
  for idx in $idx_list; do
    if [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] && [ "$NEXUS_USE_SYS_SITE_PKGS" = "0" ] && declare -F _nexus_uv_pip_install >/dev/null 2>&1; then
      if NEXUS_PIP_TIMEOUT=600 _nexus_uv_pip_install --index-url "$idx" --extra-index-url https://pypi.org/simple --index-strategy first-index "${_re_flags[@]}" $pkgs; then
        if "$NEXUS_MM_PY" -c 'import importlib,sys,torch
for m in sys.argv[1:]: importlib.import_module(m)' $pkgs >/dev/null 2>&1; then
          ok=1; break
        fi
      fi
    fi
    if _nexus_run_timeout 600 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 120 --retries 2 --progress-bar off --force-reinstall --index-url "$idx" --extra-index-url https://pypi.org/simple $pkgs; then
      if "$NEXUS_MM_PY" -c 'import importlib,sys,torch
for m in sys.argv[1:]: importlib.import_module(m)' $pkgs >/dev/null 2>&1; then
        ok=1; break
      fi
    fi
  done
  if [ "$ok" != "1" ]; then
    echo "[星穹音频] 错误：无法从 PyTorch 官方单一 CUDA 源成对安装 ${pkgs}（${cu_tag}）" >&2
    return 1
  fi
  "$NEXUS_MM_PY" -c 'import importlib, sys, torch
for m in sys.argv[2:]: importlib.import_module(m)
if sys.argv[1] == "1":
    assert torch.cuda.is_available(), "CUDA 不可用"
' "$has_gpu" $pkgs || { echo "[星穹音频] 错误：补装 ${pkgs} 后导入或 CUDA 校验未通过" >&2; return 1; }
}

_nexus_write_uv_override() {
  local pyproject="$1" out_file="$2" default_pb="${3:-protobuf>=5.26.1,<7.0.0}"
  "$NEXUS_MM_PY" - "$pyproject" "$out_file" "$default_pb" <<'__NEXUS_UV_OV__' 2>/dev/null || printf '%s\n' "$default_pb" > "$out_file"
import sys
from pathlib import Path
lines = []
p = Path(sys.argv[1])
if p.is_file():
    try:
        import tomllib
        data = tomllib.loads(p.read_text(encoding="utf-8"))
        ovs = ((data.get("tool") or {}).get("uv") or {}).get("override-dependencies") or []
        lines = [str(x).strip() for x in ovs if str(x).strip()]
    except Exception:
        pass
if not any(x.lower().startswith("protobuf") for x in lines):
    lines.append(sys.argv[3])
Path(sys.argv[2]).write_text("\n".join(lines) + "\n", encoding="utf-8")
__NEXUS_UV_OV__
}

_nexus_audio_pip_install() {
  local snap_before="" cuda_before="0" ver_before="" cfile="" cu_idx="" rc=0 snap_after="" cuda_after="0" ver_after=""
  snap_before="$(_nexus_audio_torch_snapshot)"
  cuda_before="${snap_before%%|*}"
  ver_before="${snap_before#*|}"
  ver_before="${ver_before%%|*}"
  if [ -n "$ver_before" ] && [ -n "${NEXUS_RUN_DIR:-}" ] && [ -d "$NEXUS_RUN_DIR" ]; then
    cfile="$(mktemp "${NEXUS_RUN_DIR}/.audio_c.XXXXXX")" || return 1
    _NEXUS_AUDIO_TMP_FILES="${_NEXUS_AUDIO_TMP_FILES:-} ${cfile}"
    "$NEXUS_MM_PY" - "$cfile" <<'__NEXUS_AUDIO_CONSTRAINTS__' 2>/dev/null || true
import importlib.metadata as md, sys
lines = []
for name in ("torch", "torchvision", "torchaudio"):
    try:
        v = md.version(name)
        if v:
            lines.append(f"{name}=={v}")
    except Exception:
        pass
if lines:
    with open(sys.argv[1], "w", encoding="utf-8") as f:
        f.write("\n".join(lines) + "\n")
__NEXUS_AUDIO_CONSTRAINTS__
    if [ ! -s "$cfile" ] && [ -n "$ver_before" ]; then
      printf 'torch==%s\n' "$ver_before" > "$cfile"
    fi
    cu_idx="$(sed -n 's/.*+\(cu[0-9][0-9]*\).*/\1/p' "$cfile" 2>/dev/null | head -n 1 || true)"
  fi
  if [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] && [ "$NEXUS_USE_SYS_SITE_PKGS" = "0" ] && declare -F _nexus_uv_pip_install >/dev/null 2>&1; then
    NEXUS_PIP_TIMEOUT=600 _nexus_uv_pip_install ${cfile:+-c "$cfile"} ${cu_idx:+--extra-index-url "https://download.pytorch.org/whl/${cu_idx}"} ${NEXUS_AUDIO_UV_OVERRIDE:+--override "$NEXUS_AUDIO_UV_OVERRIDE"} "$@" || rc=$?
    if [ "$rc" -ne 0 ]; then
      rc=0
      _nexus_run_timeout 600 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 --retries 2 --progress-bar off --upgrade-strategy only-if-needed ${cfile:+-c "$cfile"} "$@" || rc=$?
    fi
  else
    _nexus_run_timeout 600 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 --retries 2 --progress-bar off --upgrade-strategy only-if-needed ${cfile:+-c "$cfile"} "$@" || rc=$?
  fi
  [ -n "$cfile" ] && rm -f -- "$cfile" 2>/dev/null || true
  [ "$rc" -eq 0 ] || return "$rc"
  if [ "$cuda_before" = "1" ]; then
    snap_after="$(_nexus_audio_torch_snapshot)"
    cuda_after="${snap_after%%|*}"
    ver_after="${snap_after#*|}"
    ver_after="${ver_after%%|*}"
    if [ "$cuda_after" != "1" ] || { [ -n "$ver_before" ] && [ -n "$ver_after" ] && [ "$ver_after" != "$ver_before" ]; }; then
      echo "[星穹音频] 严重拦截：安装依赖后 CUDA torch 异常降级或版本漂移（${ver_before} -> ${ver_after}）！" >&2
      return 1
    fi
  fi
  return 0
}

_NEXUS_REPOS_BASE=""
if _nexus_mm_dir_usable "/opt/nexus-repos"; then
  _NEXUS_REPOS_BASE="/opt/nexus-repos"
else
  _repo_home="${HOME:-}"
  while [ "$_repo_home" != "/" ] && [ "${_repo_home%/}" != "$_repo_home" ]; do _repo_home="${_repo_home%/}"; done
  if [ -n "$_repo_home" ] && _nexus_mm_safe_chain "$_repo_home" && [ -d "$_repo_home" ] && [ -O "$_repo_home" ]; then
    _repo_fb="$_repo_home/.local/opt/nexus-repos"
    for _rd in "$_repo_home/.local" "$_repo_home/.local/opt" "$_repo_fb"; do
      [ ! -L "$_rd" ] || { _repo_fb=""; break; }
      [ -e "$_rd" ] || mkdir -m 700 "$_rd" 2>/dev/null || true
      [ -d "$_rd" ] && [ ! -L "$_rd" ] && [ -O "$_rd" ] || { _repo_fb=""; break; }
    done
    if [ -n "$_repo_fb" ] && chmod 700 "$_repo_fb" 2>/dev/null && _nexus_mm_dir_usable "$_repo_fb"; then
      _NEXUS_REPOS_BASE="$_repo_fb"
    fi
  fi
  if [ -z "$_NEXUS_REPOS_BASE" ]; then
    _NEXUS_REPOS_BASE="${NEXUS_RUN_DIR}/repos"
    [ -e "$_NEXUS_REPOS_BASE" ] || mkdir -m 700 "$_NEXUS_REPOS_BASE" 2>/dev/null || true
    chmod 700 "$_NEXUS_REPOS_BASE" 2>/dev/null || true
  fi
fi

if [ "$NEXUS_MM_ENV_PROFILE" = "cosyvoice3" ]; then
  _nexus_ensure_isolated_cuda_torch "torch torchaudio"
  export NEXUS_COSYVOICE_DIR="${_NEXUS_REPOS_BASE}/CosyVoice"
  _nexus_clone_repo_safe "https://github.com/FunAudioLLM/CosyVoice.git" "$NEXUS_COSYVOICE_DIR" "1" "third_party/Matcha-TTS" "${NEXUS_AUDIO_REF_COSYVOICE:-06becc8476ae40d1cb9afe8143e7311e650a301c}"
  if ! "$NEXUS_MM_PY" -c 'import sys; sys.path.insert(0, sys.argv[1]); sys.path.insert(0, sys.argv[2]); import cosyvoice.cli.cosyvoice, cosyvoice.dataset.processor, matcha.utils.audio, matcha.hifigan.models, matcha.models.components.flow_matching, wetext, pyworld, pyarrow, diffusers, einops, tiktoken, transformers, scipy, regex, gdown' "$NEXUS_COSYVOICE_DIR/third_party/Matcha-TTS" "$NEXUS_COSYVOICE_DIR" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 CosyVoice3 完整运行时依赖（含 pyworld/pyarrow/wetext/diffusers 与 CUDA torch 约束保护）..."
    _nexus_audio_pip_install \
      conformer diffusers einops gdown HyperPyYAML inflect librosa lightning modelscope \
      omegaconf onnxruntime-gpu openai-whisper pyarrow pydantic pyyaml regex rich scipy \
      soundfile tiktoken tqdm transformers wetext wget x-transformers
    if ! "$NEXUS_MM_PY" -c 'import pyworld' >/dev/null 2>&1; then
      _nexus_audio_pip_install pyworld-prebuilt || _nexus_audio_pip_install pyworld
    fi
  fi
  export PYTHONPATH="${NEXUS_COSYVOICE_DIR}/third_party/Matcha-TTS:${NEXUS_COSYVOICE_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "chatterbox" ]; then
  _nexus_ensure_isolated_cuda_torch "torch torchaudio"
  if ! "$NEXUS_MM_PY" -c 'import chatterbox.mtl_tts' >/dev/null 2>&1; then
    echo "[星穹音频] 正在独立隔离环境安全安装 Chatterbox（跳过上游 torch==2.6.0 硬锁保护 Blackwell CUDA）..."
    _nexus_audio_pip_install \
      "transformers>=4.46.0,<4.58.0" diffusers accelerate safetensors librosa conformer \
      resemble-perth s3tokenizer omegaconf pykakasi spacy-pkuseg einops numpy scipy soundfile
    _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 --retries 2 --progress-bar off --no-deps chatterbox-tts
  fi
elif [ "$NEXUS_MM_ENV_PROFILE" = "kokoro" ]; then
  _nexus_ensure_isolated_cuda_torch "torch"
  if ! "$NEXUS_MM_PY" -c 'import kokoro' >/dev/null 2>&1; then
    echo "[星穹音频] 正在为 Kokoro Python 3.12 隔离环境安装 kokoro（带 CUDA torch 约束保护）..."
    _nexus_audio_pip_install kokoro soundfile fastapi uvicorn huggingface_hub
  fi
  # Kokoro 依赖安装完毕后再预检安装英文词法包 en_core_web_sm，杜绝运行期临时调 spacy/uv 崩盘且确保不先于 CUDA torch 抢装依赖。
  if ! "$NEXUS_MM_PY" -c 'import en_core_web_sm' >/dev/null 2>&1; then
    echo "[星穹多模态] 正在为 Kokoro 预装英文词法包 en_core_web_sm..."
    NEXUS_SPACY_MM=$("$NEXUS_MM_PY" -c "import spacy; p=spacy.__version__.split('.'); print(f'{p[0]}.{p[1]}.0')" 2>/dev/null || echo "3.8.0")
    _en_whl="https://github.com/explosion/spacy-models/releases/download/en_core_web_sm-${NEXUS_SPACY_MM}/en_core_web_sm-${NEXUS_SPACY_MM}-py3-none-any.whl"
    { declare -F _nexus_uv_pip_install >/dev/null 2>&1 && _nexus_uv_pip_install --no-deps "$_en_whl"; } \
      || "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --no-deps "$_en_whl" \
      || "$NEXUS_MM_PY" -m spacy download en_core_web_sm \
      || true
  fi
elif [ "$NEXUS_MM_ENV_PROFILE" = "indextts25" ]; then
  _nexus_ensure_isolated_cuda_torch "torch torchaudio"
  export NEXUS_INDEXTTS_DIR="${_NEXUS_REPOS_BASE}/index-tts"
  _nexus_clone_repo_safe "https://github.com/index-tts/index-tts.git" "$NEXUS_INDEXTTS_DIR" "0" "" "${NEXUS_AUDIO_REF_INDEXTTS:-d9e41aac89fd00b3d71497fddb287b7f24613712}"
  if ! "$NEXUS_MM_PY" -c 'import platform, sys; sys.path.insert(0, sys.argv[1]); from transformers.cache_utils import QuantizedCacheConfig; import indextts.infer_v2_5, importlib_resources, rich, tensorboard, audiotools; (platform.system() != "Linux" or __import__("tn.chinese.normalizer"))' "$NEXUS_INDEXTTS_DIR" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 IndexTTS-2.5 源码与精确锁定依赖（transformers==4.52.1 + audiotools/WeTextProcessing 完整运行依赖）..."
    _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --progress-bar off --no-deps -e "$NEXUS_INDEXTTS_DIR"
    _nexus_audio_pip_install \
      accelerate cn2an einops ffmpeg-python fugashi unidic-lite importlib-resources \
      g2p-en jieba json5 librosa matplotlib modelscope munch numba omegaconf openai-whisper \
      pandas rich safetensors sentencepiece tensorboard textstat requests tqdm "transformers==4.52.1" "tokenizers==0.21.0" soundfile wetext "WeTextProcessing; sys_platform == 'linux'" \
      argbind pyloudnorm julius ffmpy pystoi torch-stoi flatten-dict markdown2 randomname
    # descript-audiotools 硬锁 protobuf<3.20，隔离 --no-deps 安装以防与现代 transformers/modelscope 死锁。
    _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 --retries 2 --progress-bar off --no-deps descript-audiotools
  fi
  export PYTHONPATH="${NEXUS_INDEXTTS_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "acestep15" ]; then
  _nexus_ensure_isolated_cuda_torch "torch torchaudio"
  export NEXUS_ACESTEP_DIR="${_NEXUS_REPOS_BASE}/ACE-Step-1.5"
  _nexus_clone_repo_safe "https://github.com/ACE-Step/ACE-Step-1.5.git" "$NEXUS_ACESTEP_DIR" "0" "" "${NEXUS_AUDIO_REF_ACESTEP:-2e59c9d00d62c86ddb3d3b779203a20663f001f7}"
  if ! "$NEXUS_MM_PY" -c 'import sys; sys.path.insert(0, sys.argv[1]); import toml; from acestep.inference import generate_music' "$NEXUS_ACESTEP_DIR" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 ACE-Step 1.5 源码与轻量依赖（含 toml、transformers<4.58 与 CUDA torch 约束保护）..."
    _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --progress-bar off --no-deps -e "$NEXUS_ACESTEP_DIR"
    _nexus_audio_pip_install \
      diffusers accelerate "transformers>=4.51.0,<4.58.0" toml scipy soundfile loguru einops diskcache numba \
      vector-quantize-pytorch python-multipart fastapi uvicorn safetensors
  fi
  export PYTHONPATH="${NEXUS_ACESTEP_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "yue2" ]; then
  _nexus_ensure_isolated_cuda_torch "torch torchaudio"
  export NEXUS_YUE2_DIR="${_NEXUS_REPOS_BASE}/YuE"
  _nexus_clone_repo_safe "https://github.com/multimodal-art-projection/YuE.git" "$NEXUS_YUE2_DIR" "0" "" "${NEXUS_AUDIO_REF_YUE2:-1116bea76032bee5668e5f097294d082fa0b84f0}"
  if ! "$NEXUS_MM_PY" -c 'import sys; sys.path.insert(0, sys.argv[1]); from yue2 import YuE2Pipeline' "$NEXUS_YUE2_DIR/src" >/dev/null 2>&1; then
    echo "[星穹音频] 正在安装 YuE2 源码与轻量依赖（带 transformers<5.0 与 CUDA torch 约束保护）..."
    _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --progress-bar off --no-deps -e "$NEXUS_YUE2_DIR"
    _nexus_audio_pip_install \
      huggingface-hub safetensors tiktoken numpy soundfile accelerate "transformers>=4.46.0,<5.0.0" fastapi uvicorn
  fi
  export PYTHONPATH="${NEXUS_YUE2_DIR}/src:${NEXUS_YUE2_DIR}:${PYTHONPATH:-}"
elif [ "$NEXUS_MM_ENV_PROFILE" = "moss-tts" ]; then
  if ! "$NEXUS_MM_PY" -c 'import orjson, librosa, tiktoken, scipy, einops, transformers; v=tuple(int(x) for x in transformers.__version__.split(".")[:2] if x.isdigit()); assert v >= (5, 0)' >/dev/null 2>&1; then
    echo "[星穹音频] 正在补装 MOSS-TTS v1.5 依赖（transformers>=5.0，带 CUDA torch 约束保护）..."
    _nexus_audio_pip_install \
      "transformers>=5.0.0" accelerate safetensors orjson scipy librosa tiktoken einops pyyaml soundfile fastapi uvicorn
  fi
elif [ "$NEXUS_MM_ENV_PROFILE" = "sglang-omni" ]; then
  # SGLang Omni 高并发语音栈（Drama 3 / ZONOS3 / Ming-3.0-tts / Fish S2-Pro / VoxCPM2 / Qwen3-TTS / CosyVoice3）要求 sm >= 8.0（L4/A100/G4）。
  _cap_maj=""
  if command -v nvidia-smi >/dev/null 2>&1; then
    _cap_raw="$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader 2>/dev/null | head -n 1 | tr -d ' \r' || true)"
    case "$_cap_raw" in
      [0-9]*.[0-9]*)
        _cap_maj="${_cap_raw%%.*}"
        echo "[星穹音频] 检测到 CUDA 算力 ${_cap_raw}"
        ;;
    esac
  fi
  if [ -n "$_cap_maj" ]; then
    if [ "$_cap_maj" -lt 8 ] 2>/dev/null; then
      echo "[星穹音频] 错误：SGLang Omni 高并发语音引擎需要 Compute Capability >= 8.0（L4 / A100 / G4 等显卡），当前显卡不支持。" >&2
      exit 1
    fi
  else
    _cap_py="${NEXUS_SYS_PY:-$NEXUS_MM_PY}"
    "$_cap_py" -c 'import torch,sys; assert torch.cuda.is_available(), "未检测到可用 CUDA 显卡"; maj,min=torch.cuda.get_device_capability(0); print(f"[星穹音频] 检测到 CUDA 算力 {maj}.{min}"); sys.exit(0 if maj >= 8 else 19)' || {
      _cap_rc=$?
      if [ "$_cap_rc" -eq 19 ]; then
        echo "[星穹音频] 错误：SGLang Omni 高并发语音引擎需要 Compute Capability >= 8.0（L4 / A100 / G4 等显卡），当前显卡不支持。" >&2
      fi
      exit 1
    }
  fi
  export NEXUS_SGLANG_OMNI_DIR="${_NEXUS_REPOS_BASE}/sglang-omni"
  _nexus_clone_repo_safe "https://github.com/sgl-project/sglang-omni.git" "$NEXUS_SGLANG_OMNI_DIR" "0" "" "${NEXUS_AUDIO_REF_SGLANG_OMNI:-43ec483659cffdbab56416e24654cd5bf7b776fc}"
  if ! { { [ -x "${NEXUS_ENV_ROOT:-}/bin/sgl-omni" ] || "$NEXUS_MM_PY" -c "import shutil,sys; sys.exit(0 if shutil.which('sgl-omni') else 1)" >/dev/null 2>&1; } && "$NEXUS_MM_PY" -c "import sglang_omni, dac, audiotools, torch" >/dev/null 2>&1; }; then
    echo "[星穹音频] 正在安装 SGLang Omni（含 ZONOS3/Ming3/Fish S2-Pro/Drama 3/VoxCPM2/Qwen3-TTS/CosyVoice3 全栈，采用官方 uv 覆写防 protobuf 冲突）..."
    command -v uv >/dev/null 2>&1 || _nexus_run_timeout 120 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q uv >/dev/null 2>&1 || true
    _sgl_rc=1
    if command -v uv >/dev/null 2>&1 && declare -F _nexus_uv_pip_install >/dev/null 2>&1; then
      _sgl_ov="$(mktemp "${NEXUS_RUN_DIR:-/tmp}/.sgl_ov.XXXXXX")" || exit 1
      _NEXUS_AUDIO_TMP_FILES="${_NEXUS_AUDIO_TMP_FILES:-} ${_sgl_ov}"
      _nexus_write_uv_override "${NEXUS_SGLANG_OMNI_DIR}/pyproject.toml" "$_sgl_ov" "protobuf>=6.33.5,<7.0.0"
      _sgl_rc=0
      (cd "$NEXUS_SGLANG_OMNI_DIR" && NEXUS_PIP_TIMEOUT=900 _nexus_uv_pip_install --prerelease=allow --override "$_sgl_ov" -e ".[fishaudio]") || _sgl_rc=$?
      rm -f -- "$_sgl_ov" 2>/dev/null || true
    fi
    if [ "$_sgl_rc" -ne 0 ]; then
      echo "[星穹音频] uv 安装未完成（退出码=${_sgl_rc}），正在切换两阶段防冲突 pip 安装..." >&2
      if [ "${NEXUS_USE_SYS_SITE_PKGS:-0}" = "1" ]; then
        _nexus_audio_pip_install -e "$NEXUS_SGLANG_OMNI_DIR"
        _nexus_audio_pip_install argbind pyloudnorm julius ffmpy pystoi torch-stoi flatten-dict markdown2 randomname einops
      else
        _nexus_run_timeout 900 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 120 --retries 2 --progress-bar off -e "$NEXUS_SGLANG_OMNI_DIR"
        _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 120 --retries 2 --progress-bar off \
          argbind pyloudnorm julius ffmpy pystoi torch-stoi flatten-dict markdown2 randomname einops
      fi
      _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 120 --retries 2 --progress-bar off --no-deps \
        "descript-audiotools==0.7.2" "descript-audio-codec==1.0.0"
    fi
  fi
  if [ "${NEXUS_MM_PIPELINE_KIND:-}" = "qwen3_tts_sglang_omni" ] || [ "${NEXUS_MM_PIPELINE_KIND:-}" = "qwen3_tts_06b_sglang_omni" ] || [ "${NEXUS_MM_PIPELINE_KIND:-}" = "cosyvoice3_sglang_omni" ]; then
    if [ "$(id -u 2>/dev/null || echo 1)" -eq 0 ] && command -v apt-get >/dev/null 2>&1 && ! command -v sox >/dev/null 2>&1; then
      (DEBIAN_FRONTEND=noninteractive timeout 120 apt-get update -qq && DEBIAN_FRONTEND=noninteractive timeout 180 apt-get install -y --no-install-recommends -qq sox libsox-fmt-all) || true
    fi
  fi
  if { [ "${NEXUS_MM_PIPELINE_KIND:-}" = "qwen3_tts_sglang_omni" ] || [ "${NEXUS_MM_PIPELINE_KIND:-}" = "qwen3_tts_06b_sglang_omni" ]; } && ! "$NEXUS_MM_PY" -c 'import qwen_tts, sox, einops' >/dev/null 2>&1; then
    echo "[星穹音频] 为 SGLang Omni Qwen3-TTS 补装轻量扩展（sox/einops/qwen-tts==0.1.1，--no-deps 保护 torch）..."
    _nexus_uv_pip_install --no-deps sox einops "qwen-tts==0.1.1" || _nexus_run_timeout 300 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --prefer-binary --no-deps sox einops "qwen-tts==0.1.1"
  elif [ "${NEXUS_MM_PIPELINE_KIND:-}" = "cosyvoice3_sglang_omni" ]; then
    export NEXUS_COSYVOICE_SGL_DIR="${_NEXUS_REPOS_BASE}/CosyVoice-sgl"
    _nexus_clone_repo_safe "https://github.com/FunAudioLLM/CosyVoice.git" "$NEXUS_COSYVOICE_SGL_DIR" "1" "third_party/Matcha-TTS" "${NEXUS_AUDIO_REF_COSYVOICE_SGL:-074ca6dc9e80a2f424f1f74b48bdd7d3fea531cc}"
    if ! "$NEXUS_MM_PY" -c 'import sys; sys.path.insert(0,sys.argv[1]); sys.path.insert(0,sys.argv[2]); import cosyvoice, matcha, onnxruntime, conformer' "$NEXUS_COSYVOICE_SGL_DIR" "$NEXUS_COSYVOICE_SGL_DIR/third_party/Matcha-TTS" >/dev/null 2>&1; then
      echo "[星穹音频] 为 SGLang Omni Fun-CosyVoice3 补装 .[fun-cosyvoice3] 扩展..."
      _cv_ov="$(mktemp "${NEXUS_RUN_DIR:-/tmp}/.cv_ov.XXXXXX")" || exit 1
      _NEXUS_AUDIO_TMP_FILES="${_NEXUS_AUDIO_TMP_FILES:-} ${_cv_ov}"
      _nexus_write_uv_override "${NEXUS_SGLANG_OMNI_DIR}/pyproject.toml" "$_cv_ov" "protobuf>=6.33.5,<7.0.0"
      (cd "$NEXUS_SGLANG_OMNI_DIR" && NEXUS_PIP_TIMEOUT=600 _nexus_uv_pip_install --prerelease=allow --override "$_cv_ov" -e ".[fun-cosyvoice3]") || _nexus_audio_pip_install conformer HyperPyYAML inflect librosa lightning modelscope omegaconf onnxruntime-gpu wetext x-transformers
      rm -f -- "$_cv_ov" 2>/dev/null || true
    fi
  fi
  if command -v nvidia-smi >/dev/null 2>&1; then
    _sgl_snap="$(_nexus_audio_torch_snapshot)"
    if [ "${_sgl_snap%%|*}" != "1" ]; then
      echo "[星穹音频] 错误：SGLang Omni 安装后 torch CUDA 异常（${_sgl_snap}）" >&2
      "$NEXUS_MM_PY" -c 'import torch; print("torch=", torch.__version__, "cuda=", torch.version.cuda, "avail=", torch.cuda.is_available())' >&2 || true
      exit 1
    fi
    echo "[星穹音频] SGLang Omni CUDA 自检通过（${_sgl_snap}）"
  fi
fi
