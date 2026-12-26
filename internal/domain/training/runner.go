package training

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// pythonEnvSafetyPrelude 生成远端虚拟环境父目录、解释器逐跳防符号链接与属主/权限校验函数，
// 与 recipes/adapters.go 保持同等安全基线，彻底消除多用户共享主机上的本地提权与锁文件截断风险。
const pythonEnvSafetyPrelude = `_nexus_train_dir_usable() {
  local d="$1" p=""
  [ -n "$d" ] && [ ! -L "$d" ] && [ -d "$d" ] && [ -O "$d" ] && [ -w "$d" ] || return 1
  p="$(ls -ld -- "$d" 2>/dev/null | awk '{print $1}')"
  case "$p" in ?????w*|????????w*) return 1 ;; esac
  return 0
}
_nexus_train_py_safe() {
  local root="$1" py="$1/bin/python"
  [ ! -L "$root" ] && [ -d "$root" ] && [ -O "$root" ] || return 1
  [ ! -L "$root/bin" ] && [ -d "$root/bin" ] && [ -O "$root/bin" ] || return 1
  [ ! -L "$root/pyvenv.cfg" ] && [ -f "$root/pyvenv.cfg" ] || return 1
  [ -x "$py" ] || return 1
  python3 - "$root" "$py" <<'__NEXUS_TRAIN_PY_CHK__'
import os, stat, sys
from pathlib import Path
root, py = Path(sys.argv[1]), Path(sys.argv[2])
uid = os.getuid() if hasattr(os, "getuid") else None
for d in (root, root / "bin"):
    if d.is_symlink() or not d.is_dir(): sys.exit(1)
    st = d.lstat()
    if uid is not None and (st.st_uid != uid or (st.st_mode & 0o022) != 0): sys.exit(1)
cur = py
for _ in range(16):
    lst = cur.lstat()
    if uid is not None and lst.st_uid not in (0, uid): sys.exit(1)
    if not stat.S_ISLNK(lst.st_mode): break
    nxt = Path(os.readlink(cur))
    cur = nxt if nxt.is_absolute() else (cur.parent / nxt)
else:
    sys.exit(1)
real_py, real_root, host_py = py.resolve(), root.resolve(), Path(sys.executable).resolve()
st_r, st_rp = real_py.stat(), real_py.parent.lstat()
if not real_py.is_file() or not os.access(real_py, os.X_OK): sys.exit(1)
if uid is not None and (st_r.st_uid not in (0, uid) or (st_r.st_mode & 0o002) != 0): sys.exit(1)
if uid is not None and (st_rp.st_uid not in (0, uid) or (st_rp.st_mode & 0o002) != 0): sys.exit(1)
in_venv = real_root in real_py.parents
trusted_sys = real_py == host_py or (real_py.name.startswith("python") and str(real_py).startswith(("/usr/", "/bin/", "/opt/", str(Path.home() / ".local/share/uv/"))))
sys.exit(0 if (in_venv or trusted_sys) else 1)
__NEXUS_TRAIN_PY_CHK__
}
_nexus_train_pick_env_base() {
  if [ ! -L "/opt/nexus-envs" ]; then
    if [ ! -e "/opt/nexus-envs" ]; then
      mkdir -m 700 -p "/opt/nexus-envs" 2>/dev/null || true
    fi
    if _nexus_train_dir_usable "/opt/nexus-envs"; then
      printf '%s' "/opt/nexus-envs"
      return 0
    fi
  fi
  local _th="${HOME:-}"
  while [ "$_th" != "/" ] && [ "${_th%/}" != "$_th" ]; do _th="${_th%/}"; done
  if [ -z "$_th" ] || [ "$_th" = "/" ] || [ -L "$_th" ] || [ ! -d "$_th" ] || [ ! -O "$_th" ]; then
    return 1
  fi
  local fb="$_th/.local/opt/nexus-envs"
  for _td in "$_th/.local" "$_th/.local/opt" "$fb"; do
    [ ! -L "$_td" ] || return 1
    [ -e "$_td" ] || mkdir -m 700 "$_td" 2>/dev/null || true
    [ ! -L "$_td" ] && [ -d "$_td" ] && [ -O "$_td" ] || return 1
  done
  chmod 700 "$fb" 2>/dev/null || true
  _nexus_train_dir_usable "$fb" || return 1
  printf '%s' "$fb"
}
`

// pythonCmd 选定节点上的 Python：整理录音用独立的转写环境（首次自动创建），训练与导出用所选模型的部署环境。
func pythonCmd(sub string, spec ModelSpec) string {
	if sub == "status" || sub == "cancel" || sub == "cleanup" {
		return "PY=python3"
	}
	if sub == "prep" {
		return pythonEnvSafetyPrelude + `ENV_BASE="$(_nexus_train_pick_env_base)" || { echo "` + resultMark + `{\"ok\":false,\"error\":\"创建或校验语音识别环境父目录失败（疑似符号链接或权限异常）\"}"; exit 0; }
E="${ENV_BASE}/nexus-asr"; PY="$E/bin/python"; LOCK="${ENV_BASE}/.nexus-asr.lock"
if ! (_nexus_train_py_safe "$E" && "$PY" -c "import funasr, librosa, soundfile, torch" >/dev/null 2>&1); then
  _nexus_asr_install_body='
set -e
if _nexus_train_py_safe "$E" && "$PY" -c "import funasr, librosa, soundfile, torch" >/dev/null 2>&1; then
  exit 0
fi
[ ! -L "$E" ] || { echo "安全拦截：语音识别环境路径为符号链接" >>"$call/asr.log"; exit 1; }
if [ -e "$E" ]; then
  [ -d "$E" ] && [ -O "$E" ] && rm -rf -- "$E" >>"$call/asr.log" 2>&1 || exit 1
fi
(command -v uv >/dev/null 2>&1 || python3 -m pip install -q uv >>"$call/asr.log" 2>&1)
(uv venv -q --clear --python 3.11 "$E" >>"$call/asr.log" 2>&1 || uv venv -q --python 3.11 "$E" >>"$call/asr.log" 2>&1)
chmod 700 "$E" "$E/bin" 2>/dev/null || true
_nexus_train_py_safe "$E" || { echo "安全拦截：新建语音识别虚拟环境权限或解释器校验失败" >>"$call/asr.log"; exit 1; }
_cu_idx=""
_cap=""
if command -v nvidia-smi >/dev/null 2>&1; then
  _cap="$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader 2>/dev/null | head -n 1 | tr -d " \r" || true)"
  case "$_cap" in
    12.*|13.*) _cu_idx="https://download.pytorch.org/whl/cu130 https://download.pytorch.org/whl/cu128" ;;
    *)
      _cu_ver="$(python3 -c "import torch; print(torch.version.cuda or \"\")" 2>/dev/null || true)"
      [ -n "$_cu_ver" ] || _cu_ver="$(nvidia-smi 2>/dev/null | sed -n "s/.*CUDA Version:[[:space:]]*\([0-9][0-9]*\.[0-9][0-9]*\).*/\1/p" | head -n 1 || true)"
      case "$_cu_ver" in
        13.*) _cu_tag="cu130" ;;
        12.8*|12.9*) _cu_tag="cu128" ;;
        12.6*|12.7*) _cu_tag="cu126" ;;
        12.4*|12.5*) _cu_tag="cu124" ;;
        12.1*|12.2*|12.3*) _cu_tag="cu121" ;;
        11.8*) _cu_tag="cu118" ;;
        *) _cu_tag="cu124" ;;
      esac
      _cu_idx="https://download.pytorch.org/whl/${_cu_tag} https://download.pytorch.org/whl/cu128 https://download.pytorch.org/whl/cu124"
      ;;
  esac
fi
_torch_ok=0
for _idx in $_cu_idx; do
  if uv pip install -q --python "$PY" --index-url "$_idx" --extra-index-url https://pypi.org/simple --index-strategy first-index torch torchaudio >>"$call/asr.log" 2>&1; then
    _torch_ok=1; break
  fi
done
if [ "$_torch_ok" != "1" ]; then
  _nexus_train_py_safe "$E" && uv pip install -q --python "$PY" torch torchaudio >>"$call/asr.log" 2>&1
fi
_tc="$call/.torch_pin.txt"
"$PY" -c "import importlib.metadata as m; print(\"\n\".join(f\"{p}=={m.version(p)}\" for p in (\"torch\", \"torchaudio\")))" > "$_tc" 2>/dev/null || rm -f -- "$_tc"
if [ -s "$_tc" ]; then
  _nexus_train_py_safe "$E" && uv pip install -q --python "$PY" -c "$_tc" funasr librosa soundfile >>"$call/asr.log" 2>&1
else
  _nexus_train_py_safe "$E" && uv pip install -q --python "$PY" funasr librosa soundfile >>"$call/asr.log" 2>&1
fi
rm -f -- "$_tc" 2>/dev/null || true
'
  export E PY call
  export NEXUS_TRAIN_ASR_PRELUDE="$(declare -f _nexus_train_dir_usable _nexus_train_py_safe)"
  export NEXUS_TRAIN_ASR_BODY="$_nexus_asr_install_body"
  python3 - "$LOCK" <<'__NEXUS_ASR_LOCK__'
import fcntl, os, shutil, stat, subprocess, sys
lock_path = sys.argv[1]
uid = os.getuid() if hasattr(os, "getuid") else None
fd = os.open(lock_path, os.O_CREAT | os.O_RDWR | getattr(os, "O_NOFOLLOW", 0), 0o600)
try:
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode) or (uid is not None and (st.st_uid != uid or (st.st_mode & 0o022) != 0)):
        sys.stderr.write("安全拦截：语音识别环境锁文件属主或权限异常\n")
        sys.exit(1)
    script = os.environ.get("NEXUS_TRAIN_ASR_PRELUDE", "") + "\n" + os.environ.get("NEXUS_TRAIN_ASR_BODY", "")
    if shutil.which("flock"):
        os.set_inheritable(fd, True)
        wrapped = f"flock -x {fd}\n" + script
        sys.exit(subprocess.call(["bash", "-e", "-c", wrapped], pass_fds=(fd,)))
    fcntl.flock(fd, fcntl.LOCK_EX)
    sys.exit(subprocess.call(["bash", "-e", "-c", script]))
finally:
    os.close(fd)
__NEXUS_ASR_LOCK__
  _asr_rc=$?
  unset NEXUS_TRAIN_ASR_PRELUDE NEXUS_TRAIN_ASR_BODY
  if [ "$_asr_rc" -ne 0 ] || ! _nexus_train_py_safe "$E"; then
    echo "` + resultMark + `{\"ok\":false,\"error\":\"创建语音识别环境失败\"}"; tail -c 800 "$call/asr.log" >&2; exit 0
  fi
fi`
	}
	return pythonEnvSafetyPrelude + `PY=""
for _cand_root in "/opt/nexus-envs/` + spec.Env + `" "$HOME/.local/opt/nexus-envs/` + spec.Env + `"; do
  if _nexus_train_py_safe "$_cand_root"; then
    PY="${_cand_root}/bin/python"
    break
  fi
done
[ -n "$PY" ] || { echo "` + resultMark + `{\"ok\":false,\"error\":\"这张卡上没有通过安全校验的 ` + spec.Label + ` 运行环境，请先部署 ` + spec.Label + `\"}"; exit 0; }`
}

func shellQuote(v string) string { return "'" + strings.ReplaceAll(v, "'", `'\''`) + "'" }

var (
	// errStageStopUnconfirmed 表示准备或导出阶段失败后尚未收到远端明确停止回执，禁止提前释放节点占用。
	errStageStopUnconfirmed = errors.New("未确认远端阶段进程已停止")
	// voiceCacheIDRe 严格限定可清理的远端私有音色缓存目录名，阻断路径穿越与命令注入。
	voiceCacheIDRe = regexp.MustCompile(`^voice-[a-f0-9]{12}$`)
)

type cleanupVoiceCacheKey struct{}

// withCleanupVoiceCache 为仅存云盘（save_server=0）导出、取消或清理命令附加远端私有音色缓存安全清理标识。
func withCleanupVoiceCache(ctx context.Context, voiceID string) context.Context {
	clean := strings.TrimSpace(voiceID)
	if !voiceCacheIDRe.MatchString(clean) {
		return ctx
	}
	return context.WithValue(ctx, cleanupVoiceCacheKey{}, clean)
}

func cleanupVoiceCacheFrom(ctx context.Context) string {
	v, _ := ctx.Value(cleanupVoiceCacheKey{}).(string)
	if !voiceCacheIDRe.MatchString(v) {
		return ""
	}
	return v
}

// remoteVoiceCacheCleanupSnippet 生成逐级校验非符号链接与属主的远端私有音色缓存清理函数，
// 与 Python 侧 voice_train_core.py 严格对齐 $HOME 全祖先路径非软链校验，避免软链家目录导致读写/清理目录分裂。
func remoteVoiceCacheCleanupSnippet(voiceID string) string {
	return `_cleanup_tmp_voice_cache() {
  H="${HOME:-}"
  while [ "${H%/}" != "$H" ] && [ "$H" != "/" ]; do H="${H%/}"; done
  USE_HOME=0
  case "$H" in
    /*)
      case "$H" in
        //*) ;;
        "/"|"/tmp") ;;
        */..|*/../*) ;;
        *)
          if [ -d "$H" ]; then
            USE_HOME=1
            _chk="$H"
            while [ -n "$_chk" ] && [ "$_chk" != "/" ]; do
              if [ -L "$_chk" ]; then USE_HOME=0; break; fi
              _next="${_chk%/*}"
              [ "$_next" = "$_chk" ] && break
              _chk="$_next"
            done
          fi
          ;;
      esac
      ;;
  esac
  OK=0
  if [ "$USE_HOME" = "1" ]; then
    BASE="$H/.cache/colab-nexus/voice_loras"
    OK=1
    for d in "$H/.cache" "$H/.cache/colab-nexus" "$BASE"; do
      if [ -L "$d" ] || [ ! -d "$d" ] || [ ! -O "$d" ]; then OK=0; break; fi
    done
  else
    BASE="/tmp/colab-nexus-voice-loras-$(id -u)"
    if [ ! -L "$BASE" ] && [ -d "$BASE" ] && [ -O "$BASE" ]; then OK=1; fi
  fi
  if [ "$OK" = "1" ]; then
    TARGET="$BASE/` + voiceID + `"
    if [ ! -L "$TARGET" ] && [ -d "$TARGET" ] && [ -O "$TARGET" ]; then
      rm -rf -- "$TARGET" >/dev/null 2>&1 || true
    fi
  fi
}
`
}

// remoteTrainDirSafetyPrelude 校验 /content/nexus_train、bin、任务目录及 ensure_repo 源码缓存目录，
// 强制非符号链接、属主为当前用户且禁止组/他人可写权限，阻断多用户共享主机本地提权。
func remoteTrainDirSafetyPrelude(jobID, sub string, spec ModelSpec) string {
	var b strings.Builder
	b.WriteString(`umask 077
_nexus_check_safe_dir() {
  _d="$1"
  _create="$2"
  if [ -L "$_d" ]; then echo "` + resultMark + `{\"ok\":false,\"error\":\"训练目录存在非法符号链接\"}"; exit 0; fi
  if [ "$_create" = "1" ] && [ ! -e "$_d" ]; then mkdir -p -m 0700 "$_d" || exit 1; fi
  if [ ! -e "$_d" ]; then return 0; fi
  if [ -L "$_d" ] || [ ! -d "$_d" ] || [ ! -O "$_d" ]; then echo "` + resultMark + `{\"ok\":false,\"error\":\"训练目录属主或类型异常\"}"; exit 0; fi
  _perm=$(ls -ld -- "$_d" 2>/dev/null | awk '{print $1}')
  case "$_perm" in ?????w*|????????w*) echo "` + resultMark + `{\"ok\":false,\"error\":\"训练目录权限过宽，禁止组或他人写入\"}"; exit 0;; esac
}
_nexus_check_safe_dir ` + shellQuote(remoteRoot) + ` 1
_nexus_check_safe_dir ` + shellQuote(remoteRoot+"/bin") + ` 1
_nexus_check_safe_dir ` + shellQuote(remoteJobDir(jobID)) + ` 0
`)
	if sub == "train" && spec.RepoDir != "" {
		repoPath := remoteRoot + "/" + spec.RepoDir
		b.WriteString(`_nexus_check_safe_dir ` + shellQuote(repoPath) + ` 0
_nexus_check_safe_dir ` + shellQuote(repoPath+".tmp") + ` 0
if [ -L ` + shellQuote(repoPath+"/.nexus_commit") + ` ]; then echo "` + resultMark + `{\"ok\":false,\"error\":\"训练代码标记存在非法符号链接\"}"; exit 0; fi
if [ -e ` + shellQuote(repoPath+"/.nexus_commit") + ` ]; then
  if [ ! -f ` + shellQuote(repoPath+"/.nexus_commit") + ` ] || [ ! -O ` + shellQuote(repoPath+"/.nexus_commit") + ` ]; then echo "` + resultMark + `{\"ok\":false,\"error\":\"训练代码标记属主异常\"}"; exit 0; fi
  _mperm=$(ls -ld -- ` + shellQuote(repoPath+"/.nexus_commit") + ` 2>/dev/null | awk '{print $1}')
  case "$_mperm" in ?????w*|????????w*) echo "` + resultMark + `{\"ok\":false,\"error\":\"训练代码标记权限过宽，禁止组或他人写入\"}"; exit 0;; esac
fi
`)
	}
	return b.String()
}

// remoteTrainClearCancelPrelude 在发起新一轮草稿训练启动前，在文件锁保护下安全清理残留的 .train.cancel 与 stop_requested，
// 仅在确认任务目录属主合法、标记非符号链接且无活跃训练进程时清理，根治重试死循环。
func remoteTrainClearCancelPrelude(jobID string) string {
	return `python3 - ` + shellQuote(remoteJobDir(jobID)) + ` <<'__NEXUS_CLR_CANCEL__'
import os, sys, stat
from pathlib import Path
job = Path(sys.argv[1])
if not job.exists():
    sys.exit(0)
if job.is_symlink() or not job.is_dir():
    print('` + resultMark + `{"ok":false,"error":"训练任务目录存在非法符号链接或类型异常"}', flush=True)
    sys.exit(42)
uid = os.getuid() if hasattr(os, "getuid") else None
st = job.lstat()
if uid is not None and (st.st_uid != uid or (st.st_mode & 0o022) != 0):
    print('` + resultMark + `{"ok":false,"error":"训练任务目录属主或权限异常"}', flush=True)
    sys.exit(42)
lock_fd = None
try:
    flags = os.O_CREAT | os.O_WRONLY | getattr(os, "O_NOFOLLOW", 0)
    lock_fd = os.open(str(job / ".train.lock"), flags, 0o600)
    try:
        import fcntl
        fcntl.flock(lock_fd, fcntl.LOCK_EX)
    except ImportError:
        pass
    alive = False
    pid_file = job / "train.pid"
    if pid_file.is_file() and not pid_file.is_symlink():
        try:
            pid = int(pid_file.read_text().strip())
            cmdline = Path(f"/proc/{pid}/cmdline").read_bytes().decode(errors="replace")
            if "nexus_train_job" in cmdline and str(job / "runner.sh") in cmdline:
                alive = True
        except Exception:
            pass
    if not alive:
        for name in (".train.cancel", "stop_requested"):
            p = job / name
            if p.is_symlink():
                print('` + resultMark + `{"ok":false,"error":"取消标记存在非法符号链接"}', flush=True)
                sys.exit(42)
            if p.exists():
                pst = p.lstat()
                if not stat.S_ISREG(pst.st_mode) or (uid is not None and pst.st_uid != uid):
                    print('` + resultMark + `{"ok":false,"error":"取消标记属主或类型异常"}', flush=True)
                    sys.exit(42)
                p.unlink(missing_ok=True)
finally:
    if lock_fd is not None:
        os.close(lock_fd)
__NEXUS_CLR_CANCEL__
_clr_rc=$?; if [ $_clr_rc -eq 42 ]; then exit 0; elif [ $_clr_rc -ne 0 ]; then exit $_clr_rc; fi
`
}

func isRemoteTrainCancelledErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "该训练任务已取消") || strings.Contains(msg, "任务已取消")
}

// runScript 推送最新的节点脚本并执行一个子命令，返回脚本输出的 JSON。
func (s *Service) runScript(ctx context.Context, nodeID, sub, jobID string, spec ModelSpec, args map[string]any, timeout time.Duration) (map[string]any, error) {
	argJSON, err := json.Marshal(args)
	if err != nil {
		return nil, fmt.Errorf("训练参数无效：%w", err)
	}
	marker := "__NEXUS_VT_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
	lease, hasLease := leaseFrom(ctx)
	wrappedStage := (sub == "prep" || sub == "export") && hasLease && lease.token != ""
	cleanupID := ""
	if sub == "export" || sub == "cancel" || sub == "cleanup" {
		cleanupID = cleanupVoiceCacheFrom(ctx)
	}
	// 每次执行使用独立目录，避免状态查询、手动取消和后台保存互相截断源码或覆盖日志。
	var stagePrefix, stageSuffix string
	if cleanupID != "" {
		stagePrefix = remoteVoiceCacheCleanupSnippet(cleanupID)
		if wrappedStage {
			// 独立阶段子壳拥有独立 EXIT/TERM 陷阱，不覆盖外层清理 $call 的陷阱。
			stagePrefix += "trap '_cleanup_tmp_voice_cache' EXIT\ntrap '_cleanup_tmp_voice_cache; exit 143' TERM INT\n"
		}
		stageSuffix = "_cleanup_tmp_voice_cache; "
	}
	if sub == "train" {
		stagePrefix += remoteTrainClearCancelPrelude(jobID)
	}
	stageCmd := stagePrefix + pythonCmd(sub, spec) + "\n" + `"$PY" "$call"/voice_train.py ` + sub + " " + shellQuote(remoteJobDir(jobID)) + " " + shellQuote(string(argJSON)) + ` 2>"$call/stderr"
rc=$?; [ $rc -ne 0 ] && { echo "` + resultMark + `{\"ok\":false,\"error\":\"训练脚本异常退出（$rc）\"}"; tail -c 1500 "$call/stderr" >&2; }; ` + stageSuffix + `exit 0`
	if wrappedStage {
		opts, _ := json.Marshal(map[string]string{"stage": sub, "token": lease.token})
		stageCmd = `export call; python3 "$call"/voice_train.py stage ` + shellQuote(remoteJobDir(jobID)) + " " + shellQuote(string(opts)) + " " + shellQuote(stageCmd)
	}
	cmd := remoteTrainDirSafetyPrelude(jobID, sub, spec) + `call=$(mktemp -d ` + remoteRoot + `/bin/call.XXXXXXXX) || exit 1
trap 'rm -f -- "$call/voice_train.py" "$call/stderr" "$call/asr.log"; rmdir -- "$call" 2>/dev/null || true' EXIT
cat > "$call/voice_train.py" <<'` + marker + "' || exit 1\n" + runtimes.VoiceTrainScript() + "\n" + marker + "\n" +
		stageCmd
	// 为 timeout 显式派生带截止时间的子上下文，避免外层无截止时间时超时无法取消并触发远端阶段回收。
	execCtx := ctx
	var cancelExec context.CancelFunc
	if timeout > 0 {
		execCtx, cancelExec = context.WithTimeout(ctx, timeout)
	}
	stdout, stderr, exitCode, err := s.nodes.ExecNodeCommand(execCtx, nodeID, cmd, timeout)
	if cancelExec != nil {
		cancelExec()
	}
	ensureStageStopped := func(cause error) error {
		if !wrappedStage {
			return cause
		}
		// 若同实例 cancelPreparing 已在主动下发 confirmPrepStop，跳过重复并发取消。
		if sub == "prep" && s.isPrepCancelInProgress(jobID) {
			return cause
		}
		cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		if cleanupID != "" {
			cleanCtx = withCleanupVoiceCache(cleanCtx, cleanupID)
		}
		stopErr := s.confirmStageStop(cleanCtx, nodeID, sub, jobID, spec, lease.token)
		cancel()
		if stopErr != nil {
			return fmt.Errorf("%s（%w：%s）", cause.Error(), errStageStopUnconfirmed, core.RedactSecrets(stopErr.Error()))
		}
		return cause
	}
	if err != nil {
		baseErr := fmt.Errorf("连接显卡失败：%s", core.RedactSecrets(err.Error()))
		return nil, ensureStageStopped(baseErr)
	}
	stdout = strings.TrimRight(stdout, "\r\n")
	last := stdout[strings.LastIndexByte(stdout, '\n')+1:]
	line, ok := strings.CutPrefix(last, resultMark)
	if !ok || exitCode != 0 {
		baseErr := fmt.Errorf("显卡没有返回结果：%s", tailText(stderr+stdout, 400))
		return nil, ensureStageStopped(baseErr)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(line), &out); err != nil {
		return nil, ensureStageStopped(errors.New("显卡返回的结果无法解析"))
	}
	if ok, _ := out["ok"].(bool); !ok {
		msg, _ := out["error"].(string)
		msg = core.RedactSecrets(strings.TrimSpace(msg))
		if t := strings.TrimSpace(stderr); t != "" && strings.Contains(msg, "异常退出") {
			msg += "：" + tailText(t, 600)
		}
		return out, errors.New(msg)
	}
	return out, nil
}

// tailText 清洗非法字符与零字节、先执行全量凭据脱敏再按字符数截尾，防止边界切片泄露半截凭据。
func tailText(s string, n int) string {
	cleaned := strings.ReplaceAll(strings.ToValidUTF8(s, ""), "\x00", "")
	cleaned = core.RedactSecrets(strings.TrimSpace(cleaned))
	r := []rune(cleaned)
	if len(r) > n {
		r = r[len(r)-n:]
	}
	return string(r)
}

// StartTraining 按用户修改后的文字写训练清单并在显卡上启动训练。
func (s *Service) StartTraining(ctx context.Context, id string, in StartInput) (Job, error) {
	j, err := s.Get(ctx, id)
	if err != nil {
		return Job{}, err
	}
	if err := s.requireLiveNode(ctx, j.NodeID); err != nil {
		return Job{}, err
	}
	if j.Status != StatusReview {
		return Job{}, fmt.Errorf("%w: 只有在「检查文字」阶段才能开始训练", ErrConflict)
	}
	if !in.SaveServer && !in.SaveDrive {
		return Job{}, fmt.Errorf("%w: 请至少选择一个保存位置", ErrInvalid)
	}
	if in.SaveServer && s.voices != nil {
		if _, err := s.voices.ValidateVoiceName(ctx, j.Name); err != nil {
			return Job{}, fmt.Errorf("%w: %s", ErrInvalid, strings.TrimPrefix(err.Error(), "请求参数无效: "))
		}
	}
	if in.SaveDrive {
		st := s.DriveState(ctx, j.NodeID)
		if !st.Mounted {
			return Job{}, fmt.Errorf("%w: 谷歌云盘还没有挂载到这张卡，请先完成云盘授权", ErrInvalid)
		}
	}
	edits := map[int]SegmentEdit{}
	for _, e := range in.Segments {
		edits[e.Idx] = e
	}
	var manifest bytes.Buffer
	used := 0
	for i := range j.Segments {
		if e, ok := edits[j.Segments[i].Idx]; ok {
			j.Segments[i].Text = strings.TrimSpace(e.Text)
			j.Segments[i].Enabled = e.Enabled
		}
		seg := j.Segments[i]
		if !seg.Enabled || seg.Text == "" {
			continue
		}
		line, _ := json.Marshal(map[string]any{"audio": fmt.Sprintf("clips/%04d.wav", seg.Idx), "text": seg.Text, "dur": seg.End - seg.Start})
		manifest.Write(line)
		manifest.WriteByte('\n')
		used++
	}
	if used < 10 {
		return Job{}, fmt.Errorf("%w: 至少保留 10 句有文字的录音才能训练，当前 %d 句", ErrInvalid, used)
	}
	spec := specOf(j.Model)
	steps := in.Steps
	if steps == 0 {
		steps = spec.DefaultSteps
	}
	if steps < spec.MinSteps || steps > spec.MaxSteps {
		return Job{}, fmt.Errorf("%w: %s 的训练步数需在 %d～%d 之间", ErrInvalid, spec.Label, spec.MinSteps, spec.MaxSteps)
	}
	segJSON, _ := json.Marshal(j.Segments)
	at, err := s.sharedNow(ctx)
	if err != nil {
		return Job{}, err
	}
	now := at.Format(time.RFC3339Nano)
	lease := s.newLease()
	launchCtx, cancelLaunch := context.WithCancel(lease.bind(s.baseCtx))
	var leaseLost atomic.Bool
	onLeaseLost := func() {
		leaseLost.Store(true)
		cancelLaunch()
	}
	s.mu.Lock()
	if s.launching[id] || s.isShuttingDown() {
		s.mu.Unlock()
		cancelLaunch()
		return Job{}, ErrConflict
	}
	s.bg.Add(1)
	s.launching[id] = true
	s.launchStops[id] = watchStop{token: lease.token, cancel: onLeaseLost}
	s.mu.Unlock()

	cleanupLaunch := func() {
		cancelLaunch()
		s.mu.Lock()
		delete(s.launching, id)
		if s.launchStops[id].token == lease.token {
			delete(s.launchStops, id)
		}
		s.mu.Unlock()
		s.bg.Done()
	}

	checkVoiceName := ""
	if in.SaveServer {
		checkVoiceName = j.Name
	}
	err = s.reserveNodeWithVoiceCheck(ctx, j.NodeID, spec, id, checkVoiceName, `UPDATE training_jobs SET status = ?, message = ?, segments_json = ?, steps = ?, save_server = ?, save_drive = ?,
		drive_dataset = ?, progress_step = 0, progress_total = ?, started_at = '', error = '', owner_id = ?, owner_token = ?, owner_heartbeat_at = ?, updated_at = ? WHERE id = ? AND status = ?`,
		StatusTraining, "正在启动训练", string(segJSON), steps, b2i(in.SaveServer), b2i(in.SaveDrive), b2i(in.SaveDrive && in.DriveDataset), steps, lease.owner, lease.token, now, now, id, StatusReview)
	if err != nil {
		cleanupLaunch()
		return Job{}, err
	}

	// 事务已原子占位节点并落盘 training 受理态：改为后台协程基于服务根上下文完成清单上传与远端 train 启动，
	// 彻底消除最长 17 分钟的 HTTP 同步阻塞与反代超时假 502。
	manifestData := append([]byte(nil), manifest.Bytes()...)
	go func() {
		defer cleanupLaunch()
		s.launchTraining(launchCtx, id, j.NodeID, j.Language, spec, manifestData, steps, used, lease, &leaseLost, onLeaseLost)
	}()

	dbCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	return s.Get(dbCtx, id)
}

func (s *Service) launchTraining(
	ctx context.Context,
	id, nodeID, language string,
	spec ModelSpec,
	manifestData []byte,
	steps, used int,
	lease ownerLease,
	leaseLost *atomic.Bool,
	onLeaseLost func(),
) {
	stopHB := s.runOwnerHeartbeat(ctx, id, []string{StatusTraining}, onLeaseLost)
	defer stopHB()

	upCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	err := s.nodes.UploadToNode(upCtx, nodeID, remoteJobDir(id)+"/train_manifest.jsonl", bytes.NewReader(manifestData))
	cancel()
	if err != nil {
		if leaseLost.Load() {
			return
		}
		if s.isShuttingDown() {
			s.releaseOwnerLease(ctx, id, []string{StatusTraining})
			return
		}
		_, _ = s.rejectLaunch(ctx, id, fmt.Errorf("写入训练清单失败：%w", err))
		return
	}
	if leaseLost.Load() {
		return
	}
	if s.isShuttingDown() {
		s.releaseOwnerLease(ctx, id, []string{StatusTraining})
		return
	}
	if err := ctx.Err(); err != nil {
		_, _ = s.rejectLaunch(ctx, id, err)
		return
	}
	if err := s.renewLease(ctx, id, StatusTraining); err != nil {
		if errors.Is(err, ErrConflict) || leaseLost.Load() {
			return
		}
		if s.isShuttingDown() {
			s.releaseOwnerLease(ctx, id, []string{StatusTraining})
			return
		}
		_, _ = s.rejectLaunch(ctx, id, err)
		return
	}
	out, err := s.runScript(ctx, nodeID, "train", id, spec, map[string]any{"model": spec.ID, "steps": steps, "language": language}, launchTimeout)
	if err != nil {
		if leaseLost.Load() {
			return
		}
		if s.isShuttingDown() {
			s.releaseOwnerLease(ctx, id, []string{StatusTraining})
			return
		}
		if out != nil {
			// 若远端明确回报“该训练任务已取消”，直接落为终态 cancelled，严禁退回草稿引发重试死循环。
			if isRemoteTrainCancelledErr(err) {
				dbCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				_ = s.recordStopped(dbCtx, id)
				done()
				return
			}
			_, _ = s.rejectLaunch(ctx, id, fmt.Errorf("%w: %s", ErrInvalid, err.Error()))
			return
		}
		stopHB()
		s.watch(id, lease)
		return
	}
	dbCtx, done := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer done()
	msg := fmt.Sprintf("%s 训练已启动（%d 句）", spec.Label, used)
	err = s.finishPendingLaunch(dbCtx, id, StatusTraining, msg, s.sharedNowISO(dbCtx))
	if !errors.Is(err, ErrConflict) {
		stopHB()
		s.watch(id, lease)
	}
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Service) watch(id string, lease ownerLease) {
	watchToken := lease.token
	if watchToken == "" {
		watchToken = "watch-" + uuid.NewString()
	}
	s.mu.Lock()
	if s.isShuttingDown() {
		s.mu.Unlock()
		s.releaseOwnerLease(lease.bind(context.Background()), id, []string{StatusTraining, StatusSaving})
		return
	}
	// 按当前活跃租约令牌去重，防止旧监控尚未完成退出清理时吞掉新租约的监控启动。
	if s.watching[id] == watchToken {
		s.mu.Unlock()
		return
	}
	s.watching[id] = watchToken
	watchCtx, watchCancel := context.WithCancel(s.baseCtx)
	s.watchStops[id] = watchStop{token: watchToken, cancel: watchCancel}
	s.bg.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.bg.Done()
		defer func() {
			s.mu.Lock()
			if s.watching[id] == watchToken {
				delete(s.watching, id)
			}
			if s.watchStops[id].token == watchToken {
				delete(s.watchStops, id)
			}
			s.mu.Unlock()
			watchCancel()
		}()
		s.monitor(watchCtx, id, lease)
	}()
}

// watchStop 保存本地监控协程的取消入口，供节点确认停机或删除后打断挂起的归档传输与退避睡眠。
type watchStop struct {
	token  string
	cancel context.CancelFunc
}

// interruptWatch 取消该任务当前的本地启动或监控协程。只应在任务已按租约落为终态后调用。
func (s *Service) interruptWatch(id string) {
	s.mu.Lock()
	watchCancel := s.watchStops[id].cancel
	launchCancel := s.launchStops[id].cancel
	s.mu.Unlock()
	if watchCancel != nil {
		watchCancel()
	}
	if launchCancel != nil {
		launchCancel()
	}
}

// lostTransportThreshold 连续查询失败次数达到此值（约 3 分钟）后进入失联待核。
const lostTransportThreshold = 9

// lostTransportMessage 失联待核时写入任务说明，前端按原训练中状态显示并保留停止入口。
const lostTransportMessage = "失联待核：连续 3 分钟连不上显卡，尚未确认远端训练已停止，显卡继续保留给本任务。" +
	"恢复连接后会自动继续；也可点停止训练，或在显卡池确认停机后自动释放。"

// pendingLaunchIdleMessage 启动回执丢失转交监控后、远端回报空闲且尚在 15 分钟等待期内时写入，
// 既替代过期的「正在启动训练」或失联待核提示，也让多控制面集群模式可安全放行取消，且不刷新 updated_at 基准。
const pendingLaunchIdleMessage = "已恢复连接，显卡暂未启动训练；可点停止训练，或等待超时后自动退回草稿。"

// monitorBackoff 失联后逐步拉长巡检间隔，最长为常规间隔的 15 倍。
func monitorBackoff(failures int) time.Duration {
	if failures < lostTransportThreshold {
		return pollInterval
	}
	return pollInterval * time.Duration(min(failures-lostTransportThreshold+2, 15))
}

func (s *Service) monitor(parent context.Context, id string, lease ownerLease) {
	monCtx, monCancel := context.WithCancel(lease.bind(parent))
	defer monCancel()
	stopHB := s.runOwnerHeartbeat(monCtx, id, []string{StatusTraining, StatusSaving}, monCancel)
	defer stopHB()
	keepLease := false
	defer func() {
		if keepLease {
			return
		}
		// 监控异常退出时也主动释放，供下一次巡检续传。
		s.releaseOwnerLease(monCtx, id, []string{StatusTraining, StatusSaving})
	}()

	failures := 0
	for {
		if s.isShuttingDown() || monCtx.Err() != nil {
			return
		}
		j, err := s.Get(monCtx, id)
		if err != nil || j.lease != lease {
			return
		}
		switch j.Status {
		case StatusSaving:
			keepLease = s.save(monCtx, j)
			return
		case StatusTraining:
		default:
			return
		}
		out, err := s.runScript(monCtx, j.NodeID, "status", id, specOf(j.Model), nil, 2*time.Minute)
		if s.isShuttingDown() || monCtx.Err() != nil {
			return
		}
		var writeErr error
		var failure string
		if err != nil {
			failures++
			// 连不上不等于远端已停：节点已删除或在显卡池确认停机时立即结束任务、释放占用，不必等满失联阈值；
			// 否则满阈值后保留节点占用，标为失联待核并退避继续巡检，用户仍可从停止入口人工终止。
			missing, verifiedStopped, stateErr := s.nodeReclaimState(monCtx, j.NodeID)
			if stateErr == nil && (missing || verifiedStopped) {
				failure = "连不上显卡，且节点已确认停机或已删除，训练中断：" + core.RedactSecrets(err.Error())
			} else if failures >= lostTransportThreshold && j.Message != lostTransportMessage {
				writeErr = s.updateTrainingKeepUpdatedAt(monCtx, id, "message = ?", lostTransportMessage)
			}
		} else {
			failures = 0
			step, _ := out["step"].(float64)
			total, _ := out["total"].(float64)
			loss, _ := out["loss"].(float64)
			switch out["state"] {
			case "running":
				stage, _ := out["stage"].(string)
				if stage == "" {
					stage = "训练中"
				}
				writeErr = s.updateTraining(monCtx, id, "progress_step = ?, progress_total = ?, loss = ?, message = ?, started_at = CASE WHEN started_at = '' THEN ? ELSE started_at END",
					int(step), int(total), loss, specOf(j.Model).Label+" "+stage, s.sharedNowISO(monCtx))
			case "done":
				progressTotal := int(total)
				if progressTotal <= 0 {
					progressTotal = j.ProgressTotal
				}
				progressStep := int(total)
				if progressStep <= 0 && int(step) > 0 {
					progressStep = int(step)
				}
				if progressStep <= 0 {
					progressStep = progressTotal
				}
				writeErr = s.updateTraining(
					monCtx, id,
					"status = ?, message = ?, progress_step = ?, progress_total = ?, loss = ?, started_at = CASE WHEN started_at = '' THEN ? ELSE started_at END",
					StatusSaving, "训练完成，正在保存结果", progressStep, progressTotal, loss, s.sharedNowISO(monCtx),
				)
				if writeErr == nil {
					continue // 下一轮从已持久化的 saving 状态进入归档。
				}
			case "cancelled":
				writeErr = s.recordStopped(monCtx, id)
				if writeErr == nil {
					return
				}
			default:
				if out["state"] == "idle" && j.StartedAt == "" {
					// 回执丢失后引导命令可能仍在准备模型。等启动时限过去并确认空闲，先下发远端取消屏障防止滞后拉起孤儿训练，再允许退回草稿重试（P2-069 / T-05）。
					reservedAt, ok := core.ParseUTCTimestamp(j.UpdatedAt)
					now, clockErr := s.sharedNow(monCtx)
					if clockErr != nil || (ok && now.Sub(reservedAt) < launchTimeout) {
						if j.Message != pendingLaunchIdleMessage {
							writeErr = s.updateTrainingKeepUpdatedAt(monCtx, id, "message = ?", pendingLaunchIdleMessage)
						}
						break
					}
					if _, cancelErr := s.runScript(monCtx, j.NodeID, "cancel", id, specOf(j.Model), nil, 30*time.Second); cancelErr != nil {
						slog.Warn("启动超时退回草稿前未能下发远端取消屏障，保留节点占用待下轮重试", "job", id, "error", cancelErr)
						break
					}
					writeErr = s.finishPendingLaunch(monCtx, id, StatusReview, "显卡未启动训练，可以重试", "")
					if writeErr == nil {
						return
					}
					break
				}
				tail, _ := out["error_tail"].(string)
				if tail == "" {
					tail = "训练进程意外结束"
				}
				failure = "训练失败：" + tailText(tail, 1200)
			}
		}
		if failure != "" {
			writeErr = s.updateTraining(monCtx, id, "status = ?, error = ?, message = '', finished_at = ?, owner_id = '', owner_heartbeat_at = '', owner_token = ''", StatusFailed, failure, s.sharedNowISO(monCtx))
			if writeErr == nil {
				slog.Warn("训练任务失败", "job", id, "error", failure)
				return
			}
		}
		if errors.Is(writeErr, ErrConflict) {
			return
		}
		if writeErr != nil {
			if s.isShuttingDown() || monCtx.Err() != nil {
				return
			}
			slog.Warn("训练回执写入失败，将重新巡检", "job", id, "error", writeErr)
		}
		select {
		case <-monCtx.Done():
			return
		case <-s.stop:
			return
		case <-time.After(monitorBackoff(failures)):
		}
	}
}
