#!/usr/bin/env bash
# 星穹算力台二代：平台级多模态（生图/音画视频/语音与音乐）隔离虚拟环境与防毒扩展补装启动脚本
set -e
set -f
umask 077

export NEXUS_MM_MODALITY="{{MODALITY}}"
export NEXUS_MM_REPO="{{MODEL_ID}}"
export NEXUS_MM_PIPELINE_KIND="{{PIPELINE_KIND}}"
export NEXUS_MM_TRUST_REMOTE_CODE="{{TRUST_REMOTE_CODE}}"
export NEXUS_MM_PORT="{{PORT}}"
export NEXUS_MM_STEPS="{{STEPS}}"
export NEXUS_MM_FRAMES="{{FRAMES}}"
export NEXUS_MM_FPS="{{FPS}}"
export NEXUS_MM_RESOLUTION="{{RESOLUTION}}"
export NEXUS_MM_IGNORE_PATTERNS="{{IGNORE_PATTERNS}}"
export NEXUS_MM_PREFER_FP16_VARIANT="{{PREFER_FP16}}"
export NEXUS_MM_EAGER_LOAD="1"
export NEXUS_MM_ENV_PROFILE="{{ENV_PROFILE}}"
{{MM_L4_ENV_BLOCK}}
export NEXUS_REQUIRED_DISK_GB="{{REQUIRED_DISK_GB}}"
export NEXUS_CURRENT_REPO="{{MODEL_ID}}"
export HF_HUB_DOWNLOAD_TIMEOUT="60"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"
{{HF_ENV}}
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
{{RUN_DIR}}
{{PORT_GUARD_BLOCK}}
SERVER_SCRIPT="${NEXUS_RUN_DIR}/nexus_mm_server_${NEXUS_MM_PORT}.py"
RUNNER_SCRIPT="${NEXUS_RUN_DIR}/nexus_mm_runner_${NEXUS_MM_PORT}.sh"
LOG_FILE="${NEXUS_RUN_DIR}/nexus_mm_${NEXUS_MM_PORT}.log"
SERVER_TMP="$(mktemp "${NEXUS_RUN_DIR}/.mm_srv_${NEXUS_MM_PORT}.XXXXXX")"
RUNNER_TMP="$(mktemp "${NEXUS_RUN_DIR}/.mm_run_${NEXUS_MM_PORT}.XXXXXX")"
trap 'rm -f -- "${SERVER_TMP:-}" "${RUNNER_TMP:-}" 2>/dev/null || true' EXIT
cat <<'__NEXUS_MM_SERVER__' > "$SERVER_TMP"
{{MULTIMODAL_SERVER_PY}}
__NEXUS_MM_SERVER__
chmod 700 "$SERVER_TMP"
mv -f "$SERVER_TMP" "$SERVER_SCRIPT"
SERVER_TMP=""

cat <<'__NEXUS_MM_RUNNER__' > "$RUNNER_TMP"
#!/usr/bin/env bash
set -e
set -f
umask 077
echo "$$" > "${NEXUS_RUN_DIR}/nexus_port_${NEXUS_MM_PORT}.pid" 2>/dev/null || true
export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
export HF_HUB_DOWNLOAD_TIMEOUT="60"
export HF_HUB_DISABLE_PROGRESS_BARS="1"
_NEXUS_STEP="init"
_nexus_mm_on_exit() { local _rc=$?; [ -n "${_NEXUS_AUDIO_TMP_FILES:-}" ] && rm -f -- $_NEXUS_AUDIO_TMP_FILES 2>/dev/null || true; _nexus_env_lock_release 2>/dev/null || true; [ "$_rc" -eq 0 ] || echo "[星穹多模态] 启动脚本异常退出（退出码=${_rc}，阶段=${_NEXUS_STEP:-unknown}）" >&2; }
trap _nexus_mm_on_exit EXIT
{{DISK_RECLAIM_BLOCK}}
_NEXUS_STEP="disk_reclaim"; _nexus_disk_reclaim

# 按引擎家族准备独立隔离虚拟环境，彻底防跨引擎依赖冲突
if [ "$(id -u 2>/dev/null || echo 1)" -eq 0 ] && command -v apt-get >/dev/null 2>&1; then
  if [ "$NEXUS_MM_ENV_PROFILE" = "qwen-tts" ] && ! command -v sox >/dev/null 2>&1; then
    (DEBIAN_FRONTEND=noninteractive timeout 120 apt-get update -qq && DEBIAN_FRONTEND=noninteractive timeout 180 apt-get install -y --no-install-recommends -qq sox libsox-fmt-all) || echo "[星穹多模态] 警告：自动安装 sox 失败，继续启动" >&2
  elif [ "$NEXUS_MM_ENV_PROFILE" = "kokoro" ] && ! command -v espeak-ng >/dev/null 2>&1; then
    (DEBIAN_FRONTEND=noninteractive timeout 120 apt-get update -qq && DEBIAN_FRONTEND=noninteractive timeout 180 apt-get install -y --no-install-recommends -qq espeak-ng) || echo "[星穹多模态] 警告：自动安装 espeak-ng 失败，继续启动" >&2
  fi
fi

_nexus_mm_safe_chain() {
  local p="$1"
  case "$p" in /*) ;; *) return 1 ;; esac
  [[ "$p" == *$'\n'* || "$p" == *$'\r'* ]] && return 1
  [ "$(printf '%s' "$p" | LC_ALL=C tr -d '\001-\037\177')" = "$p" ] || return 1
  case "$p/" in /|//|/tmp/|/var/tmp/|/dev/shm/|/opt/|/usr/|/var/|/etc/|/run/|*//*|*/../*|*/./*) return 1 ;; esac
  while [ -n "$p" ]; do
    [ ! -L "$p" ] || return 1
    p="${p%/*}"
  done
  return 0
}
_nexus_mm_dir_usable() {
  local d="$1" _probe=""
  _nexus_mm_safe_chain "$d" || return 1
  if [ ! -e "$d" ]; then
    mkdir -m 700 -p "$d" 2>/dev/null || return 1
  fi
  [ -d "$d" ] && [ ! -L "$d" ] && [ -O "$d" ] && [ -w "$d" ] || return 1
  if command -v python3 >/dev/null 2>&1; then
    python3 -c 'import os,sys; st=os.lstat(sys.argv[1]); uid=os.getuid() if hasattr(os,"getuid") else None; ok=(uid is None or (st.st_uid==uid and (st.st_mode & 0o022)==0)); sys.exit(0 if ok else 1)' "$d" 2>/dev/null || return 1
  fi
  _probe="$d/.nexus-probe-$$"
  mkdir "$_probe" 2>/dev/null || return 1
  rmdir "$_probe" 2>/dev/null || true
  return 0
}
_NEXUS_ENV_BASE=""
if _nexus_mm_dir_usable "/opt/nexus-envs"; then
  _NEXUS_ENV_BASE="/opt/nexus-envs"
else
  _mm_home="${HOME:-}"
  while [ "$_mm_home" != "/" ] && [ "${_mm_home%/}" != "$_mm_home" ]; do _mm_home="${_mm_home%/}"; done
  if _nexus_mm_safe_chain "$_mm_home" && [ -d "$_mm_home" ] && [ -O "$_mm_home" ]; then
    _mm_fb="$_mm_home/.local/opt/nexus-envs"
    for _md in "$_mm_home/.local" "$_mm_home/.local/opt" "$_mm_fb"; do
      [ ! -L "$_md" ] || { _mm_fb=""; break; }
      [ -e "$_md" ] || mkdir -m 700 "$_md" 2>/dev/null || true
      [ -d "$_md" ] && [ ! -L "$_md" ] && [ -O "$_md" ] || { _mm_fb=""; break; }
    done
    if [ -n "$_mm_fb" ] && chmod 700 "$_mm_fb" 2>/dev/null && _nexus_mm_dir_usable "$_mm_fb"; then
      _NEXUS_ENV_BASE="$_mm_fb"
    fi
  fi
  if [ -z "$_NEXUS_ENV_BASE" ]; then
    _mm_fb="${NEXUS_RUN_DIR}/envs"
    mkdir -m 700 -p "$_mm_fb" 2>/dev/null || true
    chmod 700 "$_mm_fb" 2>/dev/null || true
    _NEXUS_ENV_BASE="$_mm_fb"
  fi
fi
NEXUS_ENV_ROOT="${_NEXUS_ENV_BASE}/${NEXUS_MM_ENV_PROFILE}"
if [ -L "$NEXUS_ENV_ROOT" ] || { [ -e "$NEXUS_ENV_ROOT" ] && { [ ! -d "$NEXUS_ENV_ROOT" ] || [ ! -O "$NEXUS_ENV_ROOT" ]; }; }; then
  echo "[安全拦截] 多模态虚拟环境目录存在符号链接或属主异常：$NEXUS_ENV_ROOT" >&2
  exit 1
fi
NEXUS_SYS_PY="$(command -v python3)"
NEXUS_MM_PY="python3"
NEXUS_USE_ISOLATED_VENV="0"
NEXUS_USE_SYS_SITE_PKGS="0"

_nexus_verify_mm_py() {
  local py_bin="$1"
  [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] || return 0
  _nexus_mm_safe_chain "$NEXUS_ENV_ROOT" || return 1
  [ -d "$NEXUS_ENV_ROOT" ] && [ ! -L "$NEXUS_ENV_ROOT" ] && [ -O "$NEXUS_ENV_ROOT" ] || return 1
  [ -d "$NEXUS_ENV_ROOT/bin" ] && [ ! -L "$NEXUS_ENV_ROOT/bin" ] && [ -O "$NEXUS_ENV_ROOT/bin" ] || return 1
  [ -x "$py_bin" ] || return 1
  if command -v python3 >/dev/null 2>&1; then
    python3 - "$NEXUS_ENV_ROOT" "$py_bin" <<'__NEXUS_PY_OWNER_CHK__' || return 1
import os, sys
from pathlib import Path
env_root, py_bin = Path(sys.argv[1]), Path(sys.argv[2])
uid = os.getuid() if hasattr(os, "getuid") else None
if uid is None:
    sys.exit(0)
for d in (env_root.parent, env_root, env_root / "bin"):
    if d.is_symlink() or not d.is_dir():
        sys.exit(1)
    st = d.lstat()
    if st.st_uid != uid or (st.st_mode & 0o022) != 0:
        sys.exit(1)
if py_bin.lstat().st_uid != uid:
    sys.exit(1)
try:
    real_py = py_bin.resolve()
    st_r = real_py.stat()
    st_rp = real_py.parent.lstat()
except (OSError, RuntimeError):
    sys.exit(1)
if not real_py.is_file() or st_r.st_uid not in (0, uid) or (st_r.st_mode & 0o002) != 0:
    sys.exit(1)
if st_rp.st_uid not in (0, uid) or (st_rp.st_mode & 0o002) != 0:
    sys.exit(1)
__NEXUS_PY_OWNER_CHK__
  fi
  return 0
}

_nexus_has_uv() { [ "${NEXUS_DISABLE_UV:-0}" != "1" ] && command -v uv >/dev/null 2>&1; }

_nexus_uv_pip_install() {
  _nexus_has_uv || return 127
  local _t="${NEXUS_PIP_TIMEOUT:-600}"
  if [ "$NEXUS_USE_ISOLATED_VENV" = "1" ]; then
    if command -v timeout >/dev/null 2>&1; then timeout "$_t" uv pip install --python "$NEXUS_MM_PY" "$@"; else uv pip install --python "$NEXUS_MM_PY" "$@"; fi
  else
    if command -v timeout >/dev/null 2>&1; then timeout "$_t" uv pip install --system --python "$NEXUS_MM_PY" "$@"; else uv pip install --system --python "$NEXUS_MM_PY" "$@"; fi
  fi
}

_nexus_py_ver_ok() {
  local py="$1" mm=""
  case "$NEXUS_MM_ENV_PROFILE" in
    sglang-omni|indextts25|kokoro|acestep15) ;;
    *) return 0 ;;
  esac
  mm="$("$py" -c 'import sys; print(f"{sys.version_info[0]}.{sys.version_info[1]}")' 2>/dev/null || echo "")"
  case "$NEXUS_MM_ENV_PROFILE:$mm" in
    sglang-omni:3.11|sglang-omni:3.12|indextts25:3.10|indextts25:3.11|kokoro:3.10|kokoro:3.11|kokoro:3.12|acestep15:3.10|acestep15:3.11|acestep15:3.12) return 0 ;;
  esac
  return 1
}

_nexus_venv_ready() {
  [ -d "$NEXUS_ENV_ROOT" ] && [ ! -L "$NEXUS_ENV_ROOT" ] && [ -O "$NEXUS_ENV_ROOT" ] \
    && [ -x "$NEXUS_ENV_ROOT/bin/python" ] && [ -f "$NEXUS_ENV_ROOT/pyvenv.cfg" ] || return 1
  _nexus_py_ver_ok "$NEXUS_ENV_ROOT/bin/python" || return 1
  if [ -f "$NEXUS_ENV_ROOT/.nexus_venv_ready" ] && [ ! -L "$NEXUS_ENV_ROOT/.nexus_venv_ready" ]; then
    return 0
  fi
  NEXUS_USE_ISOLATED_VENV=1 _nexus_verify_mm_py "$NEXUS_ENV_ROOT/bin/python" || return 1
  if "$NEXUS_ENV_ROOT/bin/python" -m pip --version >/dev/null 2>&1 || _nexus_has_uv; then
    : > "$NEXUS_ENV_ROOT/.nexus_venv_ready" 2>/dev/null || true
    return 0
  fi
  return 1
}
_nexus_clean_broken_venv() {
  if [ -d "$NEXUS_ENV_ROOT" ] && [ ! -L "$NEXUS_ENV_ROOT" ] && [ -O "$NEXUS_ENV_ROOT" ]; then
    rm -rf -- "$NEXUS_ENV_ROOT" 2>/dev/null || true
  fi
}

NEXUS_ENV_LOCK="${_NEXUS_ENV_BASE}/.${NEXUS_MM_ENV_PROFILE}.lock"
_NEXUS_LOCK_MODE=""
_nexus_env_lock_acquire() {
  local _lwait="${NEXUS_LOCK_TIMEOUT:-900}"
  if [ -L "$NEXUS_ENV_LOCK" ] || { [ -e "$NEXUS_ENV_LOCK" ] && { [ ! -f "$NEXUS_ENV_LOCK" ] || [ ! -O "$NEXUS_ENV_LOCK" ]; }; }; then
    echo "[安全拦截] 多模态环境锁文件非法（符号链接、非常规文件或属主异常）：$NEXUS_ENV_LOCK" >&2
    exit 1
  fi
  if command -v flock >/dev/null 2>&1; then
    if command -v python3 >/dev/null 2>&1; then
      python3 -c 'import os,stat,sys;fd=os.open(sys.argv[1],os.O_CREAT|os.O_RDWR|getattr(os,"O_NOFOLLOW",0),0o600);st=os.fstat(fd);os.close(fd);uid=os.getuid() if hasattr(os,"getuid") else None;sys.exit(0 if stat.S_ISREG(st.st_mode) and (uid is None or st.st_uid==uid) else 1)' "$NEXUS_ENV_LOCK" || { echo "[安全拦截] 多模态环境锁文件防软链与属主校验失败：$NEXUS_ENV_LOCK" >&2; exit 1; }
    fi
    exec 9>>"$NEXUS_ENV_LOCK"
    if ! flock -x -w "$_lwait" 9; then
      exec 9>&- 2>/dev/null || true
      echo "[安全拦截] 等待多模态环境排他锁超时（${_lwait}s）：$NEXUS_ENV_LOCK" >&2
      exit 1
    fi
    _NEXUS_LOCK_MODE="flock"
  elif command -v python3 >/dev/null 2>&1; then
    _nexus_lock_ok=""
    coproc _NEXUS_LOCK_CO { python3 -c 'import fcntl,os,stat,sys,time;fd=os.open(sys.argv[1],os.O_CREAT|os.O_RDWR|getattr(os,"O_NOFOLLOW",0),0o600);st=os.fstat(fd);uid=os.getuid() if hasattr(os,"getuid") else None;assert stat.S_ISREG(st.st_mode) and (uid is None or st.st_uid==uid);end=time.monotonic()+float(sys.argv[2]);
while True:
 try: fcntl.flock(fd,fcntl.LOCK_EX|fcntl.LOCK_NB); break
 except BlockingIOError:
  if time.monotonic()>=end: sys.exit(2)
  time.sleep(0.1)
print("OK",flush=True);sys.stdin.read()' "$NEXUS_ENV_LOCK" "$_lwait"; }
    _NEXUS_LOCK_MODE="py"
    [ -n "${_NEXUS_LOCK_CO[0]:-}" ] && IFS= read -r -t "$_lwait" _nexus_lock_ok <&"${_NEXUS_LOCK_CO[0]}" || true
    _nexus_lock_ok="${_nexus_lock_ok%$'\r'}"
    if [ "${_nexus_lock_ok:-}" != "OK" ]; then
      _nexus_env_lock_release
      echo "[安全拦截] 无法获取多模态环境排他锁或等待超时（${_lwait}s），已中止：$NEXUS_ENV_LOCK" >&2
      exit 1
    fi
  else
    echo "[安全拦截] 缺少 flock 与 python3，无法获取多模态环境排他锁：$NEXUS_ENV_LOCK" >&2
    exit 1
  fi
}
_nexus_env_lock_release() {
  if [ "$_NEXUS_LOCK_MODE" = "flock" ]; then
    flock -u 9 2>/dev/null || true
    exec 9>&- 2>/dev/null || true
  elif [ "$_NEXUS_LOCK_MODE" = "py" ]; then
    [ -n "${_NEXUS_LOCK_CO[1]:-}" ] && eval "exec ${_NEXUS_LOCK_CO[1]}>&-" 2>/dev/null || true
    [ -n "${_NEXUS_LOCK_CO[0]:-}" ] && eval "exec ${_NEXUS_LOCK_CO[0]}<&-" 2>/dev/null || true
    if [ -n "${_NEXUS_LOCK_CO_PID:-}" ]; then
      kill -TERM "${_NEXUS_LOCK_CO_PID}" 2>/dev/null || true
      wait "${_NEXUS_LOCK_CO_PID}" 2>/dev/null || true
    fi
    unset _NEXUS_LOCK_CO _NEXUS_LOCK_CO_PID 2>/dev/null || true
  fi
  _NEXUS_LOCK_MODE=""
}

_nexus_env_lock_acquire
if ! _nexus_venv_ready; then
  if [ -e "$NEXUS_ENV_ROOT" ]; then
    echo "[星穹多模态] 检测到残缺或版本不兼容的虚拟环境目录，正在清理重建：$NEXUS_ENV_ROOT" >&2
    _nexus_clean_broken_venv
  fi
  _nexus_venv_rc=1 _nexus_venv_py_bin="" _nexus_uv_py="" _nexus_py_req="" _nexus_strict_py="0" _nexus_no_host_fb="0"
  case "$NEXUS_MM_ENV_PROFILE" in qwen-tts|chatterbox) _nexus_no_host_fb="1" ;; esac
  if [ "$NEXUS_MM_ENV_PROFILE" = "indextts25" ]; then
    _nexus_uv_py="3.11" _nexus_py_req="Python 3.10/3.11" _nexus_strict_py="1"
    for _cand_py in python3.11 python3.10; do command -v "$_cand_py" >/dev/null 2>&1 && { _nexus_venv_py_bin="$_cand_py"; break; }; done
    [ -z "$_nexus_venv_py_bin" ] && _nexus_py_ver_ok python3 && _nexus_venv_py_bin="python3"
  elif [ "$NEXUS_MM_ENV_PROFILE" = "sglang-omni" ]; then
    _nexus_uv_py="3.12" _nexus_py_req="Python 3.11/3.12" _nexus_strict_py="1"
    for _cand_py in python3.12 python3.11; do command -v "$_cand_py" >/dev/null 2>&1 && { _nexus_venv_py_bin="$_cand_py"; break; }; done
    [ -z "$_nexus_venv_py_bin" ] && _nexus_py_ver_ok python3 && _nexus_venv_py_bin="python3"
  elif [ "$NEXUS_MM_ENV_PROFILE" = "kokoro" ] || [ "$NEXUS_MM_ENV_PROFILE" = "acestep15" ]; then
    _nexus_uv_py="3.12" _nexus_py_req="Python 3.10~3.12" _nexus_strict_py="1"
    for _cand_py in python3.12 python3.11 python3.10; do command -v "$_cand_py" >/dev/null 2>&1 && { _nexus_venv_py_bin="$_cand_py"; break; }; done
    [ -z "$_nexus_venv_py_bin" ] && _nexus_py_ver_ok python3 && _nexus_venv_py_bin="python3"
  else
    _nexus_venv_py_bin="python3"
  fi
  _NEXUS_STEP="venv_setup"
  _nexus_venv_ok() {
    [ "$_nexus_venv_rc" -eq 0 ] && [ -x "$NEXUS_ENV_ROOT/bin/python" ] && _nexus_py_ver_ok "$NEXUS_ENV_ROOT/bin/python" \
      && NEXUS_USE_ISOLATED_VENV=1 _nexus_verify_mm_py "$NEXUS_ENV_ROOT/bin/python" \
      && { "$NEXUS_ENV_ROOT/bin/python" -m pip --version >/dev/null 2>&1 || _nexus_has_uv; }
  }
  _nexus_run_uv_venv() { local _rc=0; if command -v timeout >/dev/null 2>&1; then timeout 300 uv venv "$@" || _rc=$?; else uv venv "$@" || _rc=$?; fi; return "$_rc"; }
  if [ -n "$_nexus_venv_py_bin" ]; then
    _nexus_venv_rc=0
    if [ "$NEXUS_MM_ENV_PROFILE" = "chatterbox" ] || [ "$_nexus_strict_py" = "1" ]; then
      if _nexus_has_uv; then
        _nexus_run_uv_venv --python "$_nexus_venv_py_bin" --seed "$NEXUS_ENV_ROOT" || { _nexus_clean_broken_venv; _nexus_run_uv_venv --python "$_nexus_venv_py_bin" "$NEXUS_ENV_ROOT"; } || _nexus_venv_rc=$?
        if [ "$_nexus_venv_rc" -ne 0 ] || ! _nexus_venv_ok; then _nexus_clean_broken_venv; _nexus_venv_rc=0; "$_nexus_venv_py_bin" -m venv "$NEXUS_ENV_ROOT" || _nexus_venv_rc=$?; fi
      else
        "$_nexus_venv_py_bin" -m venv "$NEXUS_ENV_ROOT" || _nexus_venv_rc=$?
      fi
    else
      if _nexus_has_uv; then
        _nexus_run_uv_venv --system-site-packages --python "$_nexus_venv_py_bin" --seed "$NEXUS_ENV_ROOT" || { _nexus_clean_broken_venv; _nexus_run_uv_venv --system-site-packages --python "$_nexus_venv_py_bin" "$NEXUS_ENV_ROOT"; } || _nexus_venv_rc=$?
        if [ "$_nexus_venv_rc" -ne 0 ] || ! _nexus_venv_ok; then _nexus_clean_broken_venv; _nexus_venv_rc=0; "$_nexus_venv_py_bin" -m venv --system-site-packages "$NEXUS_ENV_ROOT" || _nexus_venv_rc=$?; fi
      else
        "$_nexus_venv_py_bin" -m venv --system-site-packages "$NEXUS_ENV_ROOT" || _nexus_venv_rc=$?
      fi
    fi
    chmod 700 "$NEXUS_ENV_ROOT" "$NEXUS_ENV_ROOT/bin" 2>/dev/null || true
  fi
  if [ "$_nexus_strict_py" = "1" ] && ! _nexus_venv_ok; then
    _nexus_clean_broken_venv
    _nexus_has_uv || { [ "${NEXUS_DISABLE_UV:-0}" != "1" ] && "$NEXUS_SYS_PY" -m pip install --disable-pip-version-check --no-input --timeout 60 -q uv >/dev/null 2>&1; } || true
    if _nexus_has_uv; then
      echo "[星穹音频] 正在通过 uv 为 ${NEXUS_MM_ENV_PROFILE} 创建独立 Python ${_nexus_uv_py} 隔离环境..."
      _nexus_venv_rc=0
      _nexus_run_uv_venv --python "$_nexus_uv_py" --seed "$NEXUS_ENV_ROOT" || _nexus_venv_rc=$?
      chmod 700 "$NEXUS_ENV_ROOT" "$NEXUS_ENV_ROOT/bin" 2>/dev/null || true
    fi
  fi
  if ! _nexus_venv_ok; then
    _nexus_clean_broken_venv
    if [ "$_nexus_strict_py" = "1" ] || [ "$_nexus_no_host_fb" = "1" ]; then
      echo "[星穹音频] 错误：${NEXUS_MM_ENV_PROFILE} 必须运行在独立隔离环境（${_nexus_py_req:-隔离依赖防污染}），创建失败已中止避免污染宿主机。" >&2
      _nexus_env_lock_release
      exit 1
    fi
    echo "[星穹多模态] 警告：创建隔离虚拟环境未完成（退出码=${_nexus_venv_rc}），已清理残缺目录并回退宿主机环境" >&2
  else
    : > "$NEXUS_ENV_ROOT/.nexus_venv_ready" 2>/dev/null || true
  fi
fi
if _nexus_venv_ready; then
  NEXUS_MM_PY="$NEXUS_ENV_ROOT/bin/python"
  NEXUS_USE_ISOLATED_VENV="1"
  _nexus_verify_mm_py "$NEXUS_MM_PY" || { echo "[安全拦截] 隔离虚拟环境解释器或父目录属主/权限异常，已拒绝执行" >&2; exit 1; }
  # BUG-V2-P3-04：显式导出 VIRTUAL_ENV 与 PATH，确保安装期及运行期 spacy/uv 等子进程正确识别隔离虚拟环境
  export VIRTUAL_ENV="$NEXUS_ENV_ROOT"
  export PATH="$NEXUS_ENV_ROOT/bin:$PATH"
  if [ -f "$NEXUS_ENV_ROOT/pyvenv.cfg" ] && grep -qiE '^include-system-site-packages[[:space:]]*=[[:space:]]*true' "$NEXUS_ENV_ROOT/pyvenv.cfg"; then
    NEXUS_USE_SYS_SITE_PKGS="1"
  fi
fi

NEXUS_MISSING_PKGS=$("$NEXUS_MM_PY" - {{INSTALL_PKGS}} <<'__NEXUS_MM_PKG_CHK__'
import importlib.metadata as md, os, re, sys
missing = []
for pkg in sys.argv[1:]:
    # chatterbox-tts 硬锁 torch==2.6.0，延后交由 AUDIO_ENV_SETUP 先装 Blackwell CUDA torch 后 --no-deps 安装。
    if os.environ.get("NEXUS_MM_ENV_PROFILE") == "chatterbox" and re.split(r"[\[<>=!~;\s]", pkg, maxsplit=1)[0].lower() == "chatterbox-tts":
        continue
    # 含可选扩展 [extra] 的依赖保守走安装检查，防止漏装扩展子依赖；其余按包名与版本约束精确核验。
    if "[" in pkg:
        missing.append(pkg)
        continue
    name = re.split(r"[\[<>=!~;\s]", pkg, maxsplit=1)[0]
    try:
        installed = md.version(name)
    except Exception:
        missing.append(pkg)
        continue
    try:
        from packaging.requirements import Requirement
        spec = Requirement(pkg).specifier
        if spec and not spec.contains(installed, prereleases=True):
            missing.append(pkg)
    except Exception:
        if "==" in pkg and installed != pkg.split("==", 1)[1]:
            missing.append(pkg)
print(" ".join(missing))
__NEXUS_MM_PKG_CHK__
)
if [ -n "${NEXUS_MISSING_PKGS:-}" ]; then
  echo "[星穹多模态] 正在隔离环境补装缺失依赖：${NEXUS_MISSING_PKGS}"
  # BUG-V2-P3-05：uv pip install 不感知 --system-site-packages 会重复下载 2GB+ torch/CUDA；
  # 共用宿主机包的虚拟环境一律走原生 pip 秒装真正缺失的轻量包，仅完全隔离环境（如 chatterbox）使用 uv
  if [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] && [ "$NEXUS_USE_SYS_SITE_PKGS" = "0" ] && command -v uv >/dev/null 2>&1; then
    _nexus_uv_pip_install $NEXUS_MISSING_PKGS || "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q -U --upgrade-strategy only-if-needed $NEXUS_MISSING_PKGS
  elif "$NEXUS_MM_PY" -m pip --version >/dev/null 2>&1; then
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --upgrade-strategy only-if-needed $NEXUS_MISSING_PKGS
  else
    _nexus_uv_pip_install $NEXUS_MISSING_PKGS
  fi
fi

# BUG-V2-P3-04：Kokoro 启动前主动预检并安装英文词法包 en_core_web_sm，杜绝运行期临时调 spacy/uv 崩盘
if [ "$NEXUS_MM_ENV_PROFILE" = "kokoro" ]; then
  if ! "$NEXUS_MM_PY" -c "import en_core_web_sm" >/dev/null 2>&1; then
    echo "[星穹多模态] 正在为 Kokoro 预装英文词法包 en_core_web_sm..."
    NEXUS_SPACY_MM=$("$NEXUS_MM_PY" -c "import spacy; p=spacy.__version__.split('.'); print(f'{p[0]}.{p[1]}.0')" 2>/dev/null || echo "3.8.0")
    "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input -q --no-deps "https://github.com/explosion/spacy-models/releases/download/en_core_web_sm-${NEXUS_SPACY_MM}/en_core_web_sm-${NEXUS_SPACY_MM}-py3-none-any.whl" \
      || "$NEXUS_MM_PY" -m spacy download en_core_web_sm \
      || true
  fi
fi

{{MM_EXT_SETUP}}

export NEXUS_MM_PY="$NEXUS_MM_PY"
if ! "$NEXUS_MM_PY" -c "import hf_transfer" >/dev/null 2>&1; then
  if [ "$NEXUS_USE_ISOLATED_VENV" = "1" ]; then
    (command -v uv >/dev/null 2>&1 && uv pip install --python "$NEXUS_MM_PY" hf_transfer) || "$NEXUS_MM_PY" -m pip install -q hf_transfer || true
  else
    (command -v uv >/dev/null 2>&1 && uv pip install --system --python "$NEXUS_MM_PY" hf_transfer) || "$NEXUS_MM_PY" -m pip install -q hf_transfer || true
  fi
fi
if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi
"$NEXUS_MM_PY" -c "import hf_transfer" >/dev/null 2>&1 && export HF_HUB_ENABLE_HF_TRANSFER="1" || export HF_HUB_ENABLE_HF_TRANSFER="0"
{{AUDIO_ENV_SETUP}}
if ! "$NEXUS_MM_PY" -c "import {{VERIFY_IMPORTS}}" >/dev/null 2>&1; then
  echo "[星穹多模态] 错误：核心依赖导入失败（需要 {{VERIFY_IMPORTS}}）" >&2
  "$NEXUS_MM_PY" -c "import {{VERIFY_IMPORTS}}" >&2
  _nexus_env_lock_release
  exit 1
fi
_nexus_env_lock_release

_NEXUS_STEP="download"
export NEXUS_MM_PATH_FILE="${NEXUS_RUN_DIR}/nexus_mm_path_${NEXUS_MM_PORT}.txt"
rm -f "$NEXUS_MM_PATH_FILE"
_nexus_run_mm_dl() {
  "$NEXUS_MM_PY" - <<'__NEXUS_MM_DOWNLOADER__'
{{MM_DOWNLOADER_PY}}
__NEXUS_MM_DOWNLOADER__
}
_dl_rc=0; _nexus_run_mm_dl || _dl_rc=$?
if [ "$_dl_rc" -ne 0 ] && [ "$_dl_rc" -ne 22 ]; then
  echo "[星穹多模态] 警告：权重下载异常退出（退出码=${_dl_rc}），自动关闭 XET/加速扩展并降并发重试..." >&2
  _dl_rc=0; HF_HUB_DISABLE_XET=1 HF_HUB_ENABLE_HF_TRANSFER=0 HF_XET_HIGH_PERFORMANCE=0 NEXUS_MM_MAX_WORKERS=2 _nexus_run_mm_dl || _dl_rc=$?
fi
[ "$_dl_rc" -eq 0 ] || { echo "[星穹多模态] 权重下载异常退出（最终退出码=${_dl_rc}）" >&2; exit "$_dl_rc"; }
NEXUS_MM_LOCAL_DIR="$(cat "$NEXUS_MM_PATH_FILE")"; export NEXUS_MM_LOCAL_DIR
[ -n "$NEXUS_MM_LOCAL_DIR" ] && [ -d "$NEXUS_MM_LOCAL_DIR" ] || { echo "[星穹多模态] 错误：未能获取有效本地模型权重目录" >&2; exit 1; }

# 阶段 B.5：前沿 Diffusers 模块化管线专属组件自检（含 MiniMaxMusic3ConditionEncoder）
_nexus_diffusers_preflight() {
  "$NEXUS_MM_PY" - <<'__NEXUS_DIFFUSERS_PREFLIGHT__'
{{MM_PREFLIGHT_PY}}
__NEXUS_DIFFUSERS_PREFLIGHT__
}
if [ "$NEXUS_MM_MODALITY" = "image" ] || [ "$NEXUS_MM_MODALITY" = "video" ] || [ "$NEXUS_MM_ENV_PROFILE" = "diffusers" ] || [ "$NEXUS_MM_PIPELINE_KIND" = "modular_minimax_music3" ]; then
  NEXUS_DF_RC=0; _nexus_diffusers_preflight || NEXUS_DF_RC=$?
  if [ "$NEXUS_DF_RC" -eq 15 ]; then
    _nexus_env_lock_acquire
    NEXUS_DF_RC=0; _nexus_diffusers_preflight || NEXUS_DF_RC=$?
    if [ "$NEXUS_DF_RC" -eq 15 ]; then
      _NEXUS_STEP="diffusers_install"
      echo "[星穹多模态] 正在隔离环境按需安装已固定修订版的官方 diffusers（--no-deps 保护 torch）..."
      _df_ref="git+https://github.com/huggingface/diffusers.git@c09288269fc9aa6902686dc29c38ef6af77c8d65"
      _df_rc=0
      GIT_TERMINAL_PROMPT=0 _nexus_uv_pip_install --no-deps --upgrade "$_df_ref" || GIT_TERMINAL_PROMPT=0 "$NEXUS_MM_PY" -m pip install --disable-pip-version-check --no-input --timeout 120 --progress-bar off -U --no-deps "$_df_ref" || _df_rc=$?
      if [ "$_df_rc" -ne 0 ] || ! _nexus_diffusers_preflight; then
        echo "[星穹多模态] 错误：固定修订版 diffusers 安装或组件复检失败（退出码=${_df_rc}）" >&2
        _nexus_env_lock_release; exit 1
      fi
    fi
    _nexus_env_lock_release
  fi
fi

_NEXUS_STEP="serve"
_nexus_verify_mm_py "$NEXUS_MM_PY" || { echo "[安全拦截] 执行前复核多模态解释器属主与父目录链异常，已中止启动" >&2; exit 1; }
if [ "$NEXUS_MM_ENV_PROFILE" = "sglang-omni" ]; then
  SGL_OMNI_BIN=""; [ "$NEXUS_USE_ISOLATED_VENV" = "1" ] && [ -x "$NEXUS_ENV_ROOT/bin/sgl-omni" ] && SGL_OMNI_BIN="$NEXUS_ENV_ROOT/bin/sgl-omni"
  [ -n "$SGL_OMNI_BIN" ] || SGL_OMNI_BIN="$(command -v sgl-omni || true)"
  [ -n "$SGL_OMNI_BIN" ] || { echo "[星穹音频] 错误：未找到 sgl-omni 可执行文件" >&2; exit 1; }
  unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
  echo "[星穹音频] 权重已就绪，正在拉起 SGLang Omni（127.0.0.1:${NEXUS_MM_PORT}）..."
  trap - EXIT
  if "$SGL_OMNI_BIN" serve --help 2>&1 | grep -q -- "--model-name"; then
    exec "$SGL_OMNI_BIN" serve --model-path "$NEXUS_MM_LOCAL_DIR" --model-name "$NEXUS_MM_REPO" --host 127.0.0.1 --port "$NEXUS_MM_PORT" --tts_engine.gpu_memory_fraction 0.62 --vocoder.gpu_memory_fraction 0.2
  fi
  exec "$SGL_OMNI_BIN" serve --model-path "$NEXUS_MM_LOCAL_DIR" --host 127.0.0.1 --port "$NEXUS_MM_PORT" --tts_engine.gpu_memory_fraction 0.62 --vocoder.gpu_memory_fraction 0.2
fi
unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH
echo "[星穹多模态] 权重已就绪，正在拉起并预加载 HTTP 服务（端口 ${NEXUS_MM_PORT}）..."
trap - EXIT
exec "$NEXUS_MM_PY" "${NEXUS_RUN_DIR}/nexus_mm_server_${NEXUS_MM_PORT}.py"
__NEXUS_MM_RUNNER__
chmod 700 "$RUNNER_TMP" && mv -f "$RUNNER_TMP" "$RUNNER_SCRIPT" && RUNNER_TMP=""
trap - EXIT
[ -L "$LOG_FILE" ] && rm -f "$LOG_FILE"
nohup bash "$RUNNER_SCRIPT" > "$LOG_FILE" 2>&1 &
sleep 2
tail -n 25 "$LOG_FILE" 2>/dev/null || true
