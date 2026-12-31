#!/usr/bin/env bash
# 星穹算力台二代：锁版本安全 Strata 无头远端启动脚本（前后台分离，2 秒返回防 180 秒下发超时）
set -e
set -f
umask 077

export NEXUS_STRATA_REPO="{{MODEL_ID}}"
export NEXUS_STRATA_ALIAS="{{MODEL_ALIAS}}"
export NEXUS_STRATA_FAMILY="{{FAMILY}}"
export NEXUS_STRATA_VARIANT="{{VARIANT}}"
export NEXUS_STRATA_COMPANION_REPO="{{COMPANION_REPO}}"
export NEXUS_STRATA_PORT="{{PORT}}"
export NEXUS_STRATA_CTX="{{CTX_SIZE}}"
export NEXUS_STRATA_KV="{{KV_CACHE_TYPE}}"
export NEXUS_STRATA_LOW_RAM="{{LOW_RAM_MODE}}"
export NEXUS_STRATA_SPEC_MODE="{{SPEC_MODE}}"
export NEXUS_STRATA_VISION_MODE="{{VISION_MODE}}"
export NEXUS_STRATA_PARALLEL="{{PARALLEL_SLOTS}}"
case "${NEXUS_STRATA_PARALLEL:-1}" in
  1|2|3|4) ;;
  *) export NEXUS_STRATA_PARALLEL="1" ;;
esac
export NEXUS_STRATA_MIN_RAM_GB="{{MIN_RAM_GB}}"
export NEXUS_STRATA_LOW_RAM_MIN_GB="{{LOW_RAM_MIN_GB}}"
export NEXUS_REQUIRED_DISK_GB="{{REQUIRED_DISK_GB}}"
export NEXUS_CURRENT_REPO="{{MODEL_ID}}"

# 硬锁 Strata 安全与容器防 OOM 环境变量，绝不允许静默自动更新或越权监听非回环网卡
export STRATA_NO_AUTO_UPDATE="1"
export STRATA_UPDATE_CHECK="0"
export STRATA_NO_ACQUIRE="1"
export STRATA_BIND="127.0.0.1"
export STRATA_RESIDENT_PIN="0"

export HF_HUB_DOWNLOAD_TIMEOUT="60" HF_HUB_ETAG_TIMEOUT="15"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
{{HF_ENV}}
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
{{RUN_DIR}}
{{PORT_GUARD_BLOCK}}

RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_strata_runner_${NEXUS_STRATA_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_strata_${NEXUS_STRATA_PORT}.log"
RUNNER_TMP="$(mktemp "${NEXUS_RUN_DIR}/.strata_run_${NEXUS_STRATA_PORT}.XXXXXX")"
trap 'rm -f -- "${RUNNER_TMP:-}" 2>/dev/null || true' EXIT
cat <<'__NEXUS_STRATA_RUNNER__' > "$RUNNER_TMP"
#!/usr/bin/env bash
set -e
set -f
umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_STRATA_PORT}.pid" 2>/dev/null || true
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
export STRATA_NO_AUTO_UPDATE="1"
export STRATA_UPDATE_CHECK="0"
export STRATA_NO_ACQUIRE="1"
export STRATA_BIND="127.0.0.1"
export STRATA_RESIDENT_PIN="0"
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
export HF_HUB_DOWNLOAD_TIMEOUT="60" HF_HUB_ETAG_TIMEOUT="15"
export HF_HUB_DISABLE_PROGRESS_BARS="1"

{{DISK_RECLAIM_BLOCK}}
_nexus_disk_reclaim

export NEXUS_STRATA_INSTALL_META="${NEXUS_RUN_DIR}/nexus_strata_install_${NEXUS_STRATA_PORT}.json"
export NEXUS_STRATA_PATH_FILE="${NEXUS_RUN_DIR}/nexus_strata_path_${NEXUS_STRATA_PORT}.txt"
export NEXUS_STRATA_MANIFEST_FILE="${NEXUS_RUN_DIR}/nexus_strata_manifest_${NEXUS_STRATA_PORT}.json"
export NEXUS_STRATA_PROFILE_FILE="${NEXUS_RUN_DIR}/nexus_strata_profile_${NEXUS_STRATA_PORT}.json"
export NEXUS_STRATA_ENGINE_LOG="${NEXUS_RUN_DIR}/nexus_strata_engine_${NEXUS_STRATA_PORT}.log"
READY_FILE="${NEXUS_RUN_DIR}/nexus_strata_ready_${NEXUS_STRATA_PORT}.json"
rm -f -- "$NEXUS_STRATA_INSTALL_META" "$NEXUS_STRATA_PATH_FILE" "$NEXUS_STRATA_MANIFEST_FILE" "$NEXUS_STRATA_PROFILE_FILE" "$READY_FILE"

echo "[阶段 1/4] 正在校验驱动并按锁定版本安装 Strata 控制台与 ${NEXUS_STRATA_FAMILY} 引擎..."
_st_lock="${NEXUS_RUN_DIR}/.nexus_strata_launcher.lock"
if [ -L "$_st_lock" ] || { [ -e "$_st_lock" ] && { [ ! -f "$_st_lock" ] || [ ! -O "$_st_lock" ]; }; }; then
  echo "[安全拦截] Strata 安装锁文件非法：$_st_lock" >&2
  exit 1
fi
_st_lock_fd_open=0
_nexus_st_unlock() {
  if [ "$_st_lock_fd_open" = "1" ]; then
    flock -u 8 2>/dev/null || true
    exec 8>&- 2>/dev/null || true
    _st_lock_fd_open=0
  fi
  rm -f -- "${_RES_PY:-}" "${_PROF_PY:-}" 2>/dev/null || true
}
trap _nexus_st_unlock EXIT
if command -v flock >/dev/null 2>&1; then
  exec 8>>"$_st_lock"
  if ! flock -x -w "${NEXUS_LOCK_TIMEOUT:-300}" 8; then
    exec 8>&- 2>/dev/null || true
    echo "[安全拦截] 等待 Strata 安装排他锁超时：$_st_lock" >&2
    exit 1
  fi
  _st_lock_fd_open=1
fi
python3 - <<'__NEXUS_STRATA_INSTALLER__'
{{STRATA_INSTALLER_PY}}
__NEXUS_STRATA_INSTALLER__
if [ "$_st_lock_fd_open" = "1" ]; then
  flock -u 8 2>/dev/null || true
  exec 8>&- 2>/dev/null || true
  _st_lock_fd_open=0
fi

eval "$(python3 - "$NEXUS_STRATA_INSTALL_META" <<'__NEXUS_STRATA_META__'
import json, shlex, sys
m = json.load(open(sys.argv[1], encoding="utf-8"))
for k, env_k in (("strata_bin", "STRATA_BIN"), ("ctrl_dir", "CTRL_DIR"), ("ctrl_python", "CTRL_PYTHON"), ("engine_bin", "ENGINE_BIN")):
    print(f"{env_k}={shlex.quote(str(m[k]))}")
__NEXUS_STRATA_META__
)"
if [ -z "${STRATA_BIN:-}" ] || [ ! -x "$STRATA_BIN" ] || [ -z "${CTRL_PYTHON:-}" ] || [ ! -x "$CTRL_PYTHON" ] || [ -z "${ENGINE_BIN:-}" ] || [ ! -x "$ENGINE_BIN" ]; then
  echo "[星穹Strata] 错误：安装元数据异常，未定位到可执行 strata、引擎二进制或内置 Python" >&2
  exit 1
fi

echo "[阶段 2/4] 正在准备下载加速组件并拉取主权重与伴生文件..."
python3 -c "import huggingface_hub" >/dev/null 2>&1 || python3 -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 -q huggingface_hub || true
if ! python3 -c "import hf_transfer" >/dev/null 2>&1; then
  (command -v uv >/dev/null 2>&1 && uv pip install --system hf_transfer) || python3 -m pip install --prefer-binary --timeout 60 -q hf_transfer || true
fi
if python3 -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi
_RES_PY="$(mktemp "${NEXUS_RUN_DIR}/.nexus_strata_res_${NEXUS_STRATA_PORT}.XXXXXX.py")"
chmod 600 "$_RES_PY"
cat <<'__NEXUS_STRATA_RESOLVER__' > "$_RES_PY"
{{STRATA_RESOLVER_PY}}
__NEXUS_STRATA_RESOLVER__
python3 "$_RES_PY" resolve

LOCAL_MODEL_DIR="$(cat "$NEXUS_STRATA_PATH_FILE" 2>/dev/null || true)"
if [ -z "$LOCAL_MODEL_DIR" ] || [ ! -d "$LOCAL_MODEL_DIR" ]; then
  echo "[星穹Strata] 错误：未能获取有效本地 Strata 模型目录" >&2
  exit 1
fi

echo "[阶段 3/4] 正在生成 profile.json 并执行离线启动计划校验..."
export STRATA_DATA_DIR="${NEXUS_RUN_DIR}/strata_data_${NEXUS_STRATA_PORT}"
mkdir -p -m 700 "$STRATA_DATA_DIR"
_PROF_PY="$(mktemp "${NEXUS_RUN_DIR}/.nexus_strata_prof_${NEXUS_STRATA_PORT}.XXXXXX.py")"
chmod 600 "$_PROF_PY"
cat <<'__NEXUS_STRATA_PROFILER__' > "$_PROF_PY"
{{STRATA_PROFILER_PY}}
__NEXUS_STRATA_PROFILER__
PYTHONPATH="$CTRL_DIR" "$CTRL_PYTHON" "$_PROF_PY"
rm -f -- "$_RES_PY" "$_PROF_PY"
_RES_PY=""
_PROF_PY=""
if [ ! -f "$NEXUS_STRATA_PROFILE_FILE" ] || [ -L "$NEXUS_STRATA_PROFILE_FILE" ]; then
  echo "[星穹Strata] 错误：未生成合法 profile.json" >&2
  exit 1
fi
case "${NEXUS_STRATA_PARALLEL:-1}" in
  1|2|3|4) ;;
  *) export NEXUS_STRATA_PARALLEL="1" ;;
esac
"$STRATA_BIN" serve --profile "$NEXUS_STRATA_PROFILE_FILE" --host 127.0.0.1 --port "$NEXUS_STRATA_PORT" --parallel "$NEXUS_STRATA_PARALLEL" --offline --plan --output json

echo "[阶段 4/4] 正在载入模型并启动 Strata 本地回环服务（127.0.0.1:${NEXUS_STRATA_PORT}，并发槽位=${NEXUS_STRATA_PARALLEL}）..."
trap - EXIT
unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
exec "$STRATA_BIN" serve --profile "$NEXUS_STRATA_PROFILE_FILE" --host 127.0.0.1 --port "$NEXUS_STRATA_PORT" --parallel "$NEXUS_STRATA_PARALLEL" --offline --ready-file "$READY_FILE"
__NEXUS_STRATA_RUNNER__
chmod 700 "$RUNNER_TMP" && mv -f "$RUNNER_TMP" "$RUNNER_SCRIPT" && RUNNER_TMP=""
trap - EXIT
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE" || true
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
