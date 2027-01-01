#!/usr/bin/env bash
# 星穹算力台二代：锁版本安全 Basalt v0.12.0（Blackwell 专属）无头远端启动脚本（前后台分离，2 秒返回）
set -e
set -f
umask 077

export NEXUS_BASALT_REPO="{{MODEL_ID}}"
export NEXUS_BASALT_ALIAS="{{MODEL_ALIAS}}"
export NEXUS_BASALT_VARIANT="{{VARIANT}}"
export NEXUS_BASALT_PORT="{{PORT}}"
export NEXUS_BASALT_CTX="{{CTX_SIZE}}"
export NEXUS_BASALT_KV="{{KV_CACHE_TYPE}}"
export NEXUS_BASALT_PLE_IO="{{PLE_IO}}"
export NEXUS_BASALT_DRAFTER="{{DRAFTER}}"
export NEXUS_BASALT_VISION="{{VISION_MODE}}"
export NEXUS_BASALT_MAX_RUNNING="{{MAX_RUNNING}}"
export NEXUS_REQUIRED_DISK_GB="{{REQUIRED_DISK_GB}}"
export NEXUS_CURRENT_REPO="{{MODEL_ID}}"

export HF_HUB_DOWNLOAD_TIMEOUT="60" HF_HUB_ETAG_TIMEOUT="15"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
{{HF_ENV}}
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
{{RUN_DIR}}
{{PORT_GUARD_BLOCK}}

RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_basalt_runner_${NEXUS_BASALT_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_basalt_${NEXUS_BASALT_PORT}.log"
RUNNER_TMP="$(mktemp "${NEXUS_RUN_DIR}/.basalt_run_${NEXUS_BASALT_PORT}.XXXXXX")"
trap 'rm -f -- "${RUNNER_TMP:-}" 2>/dev/null || true' EXIT
cat <<'__NEXUS_BASALT_RUNNER__' > "$RUNNER_TMP"
#!/usr/bin/env bash
set -e
set -f
umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_BASALT_PORT}.pid" 2>/dev/null || true
export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
export HF_HUB_DOWNLOAD_TIMEOUT="60" HF_HUB_ETAG_TIMEOUT="15"
export HF_HUB_DISABLE_PROGRESS_BARS="1"

{{DISK_RECLAIM_BLOCK}}
_nexus_disk_reclaim

export NEXUS_BASALT_INSTALL_META="${NEXUS_RUN_DIR}/nexus_basalt_install_${NEXUS_BASALT_PORT}.json"
export NEXUS_BASALT_PATH_FILE="${NEXUS_RUN_DIR}/nexus_basalt_path_${NEXUS_BASALT_PORT}.txt"
export NEXUS_BASALT_MANIFEST_FILE="${NEXUS_RUN_DIR}/nexus_basalt_manifest_${NEXUS_BASALT_PORT}.json"
export NEXUS_BASALT_CONFIG_FILE="${NEXUS_RUN_DIR}/nexus_basalt_config_${NEXUS_BASALT_PORT}.json"
rm -f -- "$NEXUS_BASALT_INSTALL_META" "$NEXUS_BASALT_PATH_FILE" "$NEXUS_BASALT_MANIFEST_FILE" "$NEXUS_BASALT_CONFIG_FILE"

echo "[阶段 1/4] 正在校验 Blackwell 架构门槛并按锁定版本安装 Basalt v0.12.0..."
_bs_lock="${NEXUS_RUN_DIR}/.nexus_basalt_launcher.lock"
if [ -L "$_bs_lock" ] || { [ -e "$_bs_lock" ] && { [ ! -f "$_bs_lock" ] || [ ! -O "$_bs_lock" ]; }; }; then
  echo "[安全拦截] Basalt 安装锁文件非法：$_bs_lock" >&2
  exit 1
fi
_bs_lock_fd_open=0
_nexus_bs_unlock() {
  if [ "$_bs_lock_fd_open" = "1" ]; then
    flock -u 8 2>/dev/null || true
    exec 8>&- 2>/dev/null || true
    _bs_lock_fd_open=0
  fi
  rm -f -- "${_RES_PY:-}" 2>/dev/null || true
}
trap _nexus_bs_unlock EXIT
if command -v flock >/dev/null 2>&1; then
  exec 8>>"$_bs_lock"
  if ! flock -x -w "${NEXUS_LOCK_TIMEOUT:-300}" 8; then
    exec 8>&- 2>/dev/null || true
    echo "[安全拦截] 等待 Basalt 安装排他锁超时：$_bs_lock" >&2
    exit 1
  fi
  _bs_lock_fd_open=1
fi
python3 - <<'__NEXUS_BASALT_INSTALLER__'
{{BASALT_INSTALLER_PY}}
__NEXUS_BASALT_INSTALLER__
if [ "$_bs_lock_fd_open" = "1" ]; then
  flock -u 8 2>/dev/null || true
  exec 8>&- 2>/dev/null || true
  _bs_lock_fd_open=0
fi

eval "$(python3 - "$NEXUS_BASALT_INSTALL_META" <<'__NEXUS_BASALT_META__'
import json, shlex, sys
m = json.load(open(sys.argv[1], encoding="utf-8"))
for k, env_k in (("basalt_bin", "BASALT_BIN"), ("basalt_dir", "BASALT_DIR"), ("ld_library_path", "BASALT_LD_LIB")):
    print(f"{env_k}={shlex.quote(str(m.get(k, '')))}")
__NEXUS_BASALT_META__
)"
if [ -z "${BASALT_BIN:-}" ] || [ ! -x "$BASALT_BIN" ]; then
  echo "[星穹Basalt] 错误：安装元数据异常，未定位到可执行 bin/basalt" >&2
  exit 1
fi
if [ -n "${BASALT_LD_LIB:-}" ]; then
  export LD_LIBRARY_PATH="${BASALT_LD_LIB}${LD_LIBRARY_PATH:+:${LD_LIBRARY_PATH}}"
fi

echo "[阶段 2/4] 正在准备下载加速组件并拉取 .basalt 模型包（精度=${NEXUS_BASALT_VARIANT}）..."
python3 -c "import huggingface_hub" >/dev/null 2>&1 || python3 -m pip install --disable-pip-version-check --no-input --prefer-binary --timeout 60 -q huggingface_hub || true
if ! python3 -c "import hf_transfer" >/dev/null 2>&1; then
  (command -v uv >/dev/null 2>&1 && uv pip install --system hf_transfer) || python3 -m pip install --prefer-binary --timeout 60 -q hf_transfer || true
fi
if python3 -c "import hf_transfer" >/dev/null 2>&1; then
  export HF_HUB_ENABLE_HF_TRANSFER="1"
else
  export HF_HUB_ENABLE_HF_TRANSFER="0"
fi
_RES_PY="$(mktemp "${NEXUS_RUN_DIR}/.nexus_basalt_res_${NEXUS_BASALT_PORT}.XXXXXX.py")"
chmod 600 "$_RES_PY"
cat <<'__NEXUS_BASALT_RESOLVER__' > "$_RES_PY"
{{BASALT_RESOLVER_PY}}
__NEXUS_BASALT_RESOLVER__
python3 "$_RES_PY"
rm -f -- "$_RES_PY"
_RES_PY=""

if [ ! -f "$NEXUS_BASALT_MANIFEST_FILE" ] || [ -L "$NEXUS_BASALT_MANIFEST_FILE" ]; then
  echo "[星穹Basalt] 错误：未能获取有效本地 .basalt 模型清单" >&2
  exit 1
fi

echo "[阶段 3/4] 正在生成 basalt_config.json（version 2，127.0.0.1:${NEXUS_BASALT_PORT}）..."
python3 - "$NEXUS_BASALT_MANIFEST_FILE" "$NEXUS_BASALT_CONFIG_FILE" <<'__NEXUS_BASALT_CFG__'
import json, os, pathlib, sys, tempfile
man = json.loads(pathlib.Path(sys.argv[1]).read_text(encoding="utf-8"))
repo_low = (os.environ.get("NEXUS_BASALT_REPO") or "").strip().lower()
alias_val = (os.environ.get("NEXUS_BASALT_ALIAS") or os.environ.get("NEXUS_BASALT_REPO") or "basalt-model").strip()
is_glimmer = ("muse-glimmer" in repo_low) or ("museglimmer" in repo_low) or ("muse-glimmer" in alias_val.lower()) or ("museglimmer" in alias_val.lower())
drafter = (os.environ.get("NEXUS_BASALT_DRAFTER") or "dflash2").strip().lower()
vision_val = (os.environ.get("NEXUS_BASALT_VISION") or "off").strip().lower()
if vision_val == "on":
    vision_val = "dynamic"
ple_io = (os.environ.get("NEXUS_BASALT_PLE_IO") or "").strip().lower()
model_entry = {
    "model": str(man["model_path"]),
    "alias": alias_val,
    "gpu": 0,
    "kv": (os.environ.get("NEXUS_BASALT_KV") or "int8").strip().lower(),
    "max-context": int((os.environ.get("NEXUS_BASALT_CTX") or "131072").strip()),
    "vision": vision_val,
    "max-running": int((os.environ.get("NEXUS_BASALT_MAX_RUNNING") or "4").strip()),
}
if not is_glimmer and ple_io in ("ram", "direct"):
    model_entry["ple-io"] = ple_io
if drafter == "off":
    model_entry["spec"] = 0
elif is_glimmer:
    model_entry["spec"] = 16
elif drafter:
    model_entry["drafter"] = drafter
cfg = {
    "version": 2,
    "models": [model_entry],
    "server": {
        "host": "127.0.0.1",
        "port": int((os.environ.get("NEXUS_BASALT_PORT") or "8000").strip()),
        "health-loading": 503,
    },
}
dst = pathlib.Path(sys.argv[2])
with tempfile.NamedTemporaryFile(dir=str(dst.parent), prefix=f".{dst.name}.", suffix=".tmp", delete=False) as tf:
    tmp = tf.name
    if os.name == "posix":
        os.chmod(tmp, 0o600)
    tf.write((json.dumps(cfg, ensure_ascii=False, indent=2) + "\n").encode("utf-8"))
os.replace(tmp, dst)
print(f"[星穹Basalt] 已生成配置 {dst}（模型={model_entry['alias']}，上下文={model_entry['max-context']}，投机={drafter}）", flush=True)
__NEXUS_BASALT_CFG__

echo "[阶段 4/4] 正在载入 .basalt 模型包并启动 Basalt 本地回环服务（127.0.0.1:${NEXUS_BASALT_PORT}）..."
trap - EXIT
unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
exec "$BASALT_BIN" serve --config "$NEXUS_BASALT_CONFIG_FILE"
__NEXUS_BASALT_RUNNER__
chmod 700 "$RUNNER_TMP" && mv -f "$RUNNER_TMP" "$RUNNER_SCRIPT" && RUNNER_TMP=""
trap - EXIT
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE" || true
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
