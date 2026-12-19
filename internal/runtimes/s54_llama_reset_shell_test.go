package runtimes

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func extractLlamaRunnerBody(t *testing.T, script string) string {
	t.Helper()
	const tag = "cat <<'__NEXUS_GGUF_RUNNER__'"
	idx := strings.Index(script, tag)
	if idx < 0 {
		t.Fatal("未找到 llama 内层运行脚本起始标记")
	}
	nl := strings.IndexByte(script[idx:], '\n')
	if nl < 0 {
		t.Fatal("llama 内层运行脚本起始行缺少换行")
	}
	rest := script[idx+nl+1:]
	body, _, ok := strings.Cut(rest, "\n__NEXUS_GGUF_RUNNER__\n")
	if !ok {
		t.Fatal("未找到 llama 内层运行脚本结束标记")
	}
	return body
}

// TestS54S53P252LlamaLauncherVerifiesVersionBeforeExecAndFallsBack 验证 S53-P2-52：
// 当节点上存在 llama-server 文件（command -v 成功）但因动态库缺失导致 --version 返回非零时，
// llama_launcher.sh 必须在安装后与启动前复核 --version，安装并回退至 llama-cpp-python[server]，而非直接 exec 崩溃。
func TestS54S53P252LlamaLauncherVerifiesVersionBeforeExecAndFallsBack(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderLlamaLauncher(LlamaParams{
		ModelID:  "unsloth/GLM-4.7-Flash-GGUF",
		QuantTag: "Q4_K_M",
		CtxSize:  8192,
		NGL:      99,
		Port:     8001,
	})
	if err != nil {
		t.Fatalf("渲染 llama_launcher.sh 失败: %v", err)
	}
	runner := extractLlamaRunnerBody(t, script)
	// 用桩命令替代真实 exec 启动以便捕获实际选择的服务端。
	runnerTest := strings.Replace(runner, "exec llama-server ", "capture_exec llama-server ", 1)
	runnerTest = strings.Replace(runnerTest, "exec python3 -m llama_cpp.server ", "capture_exec py-llama-server ", 1)

	t.Run("原生二进制动态库不兼容时触发pip兜底并回退python服务端", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "fakebin")
		runDir := filepath.Join(tmpDir, "run")
		for _, d := range []string{fakeBin, runDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		ggufFile := filepath.Join(tmpDir, "model.gguf")
		if err := os.WriteFile(ggufFile, []byte("GGUF"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 存在可执行的 llama-server 文件（command -v 命中），但 --version 模拟 GLIBC/CUDA 动态库缺失返回 127。
		brokenBin := `#!/usr/bin/env bash
echo "llama-server: error while loading shared libraries: libggml-cuda.so: cannot open shared object file" >&2
exit 127
`
		if err := os.WriteFile(filepath.Join(fakeBin, "llama-server"), []byte(brokenBin), 0o700); err != nil {
			t.Fatal(err)
		}
		callLog := filepath.Join(tmpDir, "calls.log")
		harness := `set -e
export NEXUS_GGUF_REPO="unsloth/GLM-4.7-Flash-GGUF"
export NEXUS_GGUF_QUANT="Q4_K_M"
export NEXUS_GGUF_CTX="8192"
export NEXUS_GGUF_NGL="99"
export NEXUS_GGUF_PORT="8001"
export NEXUS_GGUF_CHAT_TEMPLATE=""
export NEXUS_GGUF_DISABLE_JINJA="0"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
export PATH="` + toPOSIXPathForBash(fakeBin) + `:$PATH"
CALL_LOG="` + toPOSIXPathForBash(callLog) + `"
: > "$CALL_LOG"
# 覆盖 PATH 重置语句确保桩 fakebin 留在 PATH 最前。
` + strings.ReplaceAll(runnerTest, `export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"`, `export PATH="`+toPOSIXPathForBash(fakeBin)+`:$HOME/.local/bin:/usr/local/bin:$PATH"`)

		// 注入 python3 桩拦截安装器/解析器/pip/llama_cpp 检查。
		pyStub := `
python3() {
  case "$1" in
    -)
      src=$(cat)
      case "$src" in
        *gguf_installer*|*install_root*|*wrapper_path*)
          echo "[模拟安装器] 写入不兼容二进制"
          return 0 ;;
        *)
          printf '%s\n' "` + toPOSIXPathForBash(ggufFile) + `" > "$NEXUS_GGUF_PATH_FILE"
          return 0 ;;
      esac ;;
    -c)
      case "$2" in
        *"import llama_cpp"*) return 1 ;;
        *"fcntl.flock"*) echo "OK"; cat >/dev/null; return 0 ;;
        *) return 0 ;;
      esac ;;
    -m)
      printf 'PY_MOD:%s\n' "$*" >> "$CALL_LOG"
      case "$*" in
        *"llama_cpp.server --help"*) echo "--chat_format"; return 0 ;;
      esac
      return 0 ;;
  esac
  return 0
}
capture_exec() { printf 'EXEC:%s\n' "$*" >> "$CALL_LOG"; }
nvidia-smi() { return 0; }
`
		full := strings.Replace(harness, "set -e\n", "set -e\n"+pyStub+"\n", 1)
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(full)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行不兼容 llama-server 场景失败: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		calls := string(callsBytes)
		if !strings.Contains(calls, "llama-cpp-python[server]") {
			t.Fatalf("动态库不兼容的 llama-server 未触发 llama-cpp-python[server] 兜底安装，调用记录:\n%s\n输出:\n%s", calls, string(out))
		}
		if !strings.Contains(calls, "EXEC:py-llama-server") || strings.Contains(calls, "EXEC:llama-server") {
			t.Fatalf("动态库不兼容的 llama-server 未回退执行 llama_cpp.server，调用记录:\n%s\n输出:\n%s", calls, string(out))
		}
	})

	t.Run("健康原生llama-server通过version复核后直启不误回退", func(t *testing.T) {
		tmpDir := t.TempDir()
		fakeBin := filepath.Join(tmpDir, "fakebin")
		runDir := filepath.Join(tmpDir, "run")
		for _, d := range []string{fakeBin, runDir} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		ggufFile := filepath.Join(tmpDir, "model.gguf")
		if err := os.WriteFile(ggufFile, []byte("GGUF"), 0o600); err != nil {
			t.Fatal(err)
		}
		goodBin := `#!/usr/bin/env bash
case "${1:-}" in
  --version) echo "version: b5000"; exit 0 ;;
  --help) echo "--metrics --jinja --reasoning-format auto"; exit 0 ;;
  --list-devices) echo "CUDA0: Mock GPU"; exit 0 ;;
esac
exit 0
`
		if err := os.WriteFile(filepath.Join(fakeBin, "llama-server"), []byte(goodBin), 0o700); err != nil {
			t.Fatal(err)
		}
		callLog := filepath.Join(tmpDir, "calls.log")
		harness := `set -e
export NEXUS_GGUF_REPO="unsloth/GLM-4.7-Flash-GGUF"
export NEXUS_GGUF_QUANT="Q4_K_M"
export NEXUS_GGUF_CTX="8192"
export NEXUS_GGUF_NGL="99"
export NEXUS_GGUF_PORT="8001"
export NEXUS_GGUF_CHAT_TEMPLATE=""
export NEXUS_GGUF_DISABLE_JINJA="0"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
CALL_LOG="` + toPOSIXPathForBash(callLog) + `"
: > "$CALL_LOG"
python3() {
  case "$1" in
    -) cat >/dev/null; printf '%s\n' "` + toPOSIXPathForBash(ggufFile) + `" > "$NEXUS_GGUF_PATH_FILE"; return 0 ;;
    -c) case "$2" in *"fcntl.flock"*) echo "OK"; cat >/dev/null; return 0 ;; esac; return 0 ;;
    -m) printf 'PY_MOD:%s\n' "$*" >> "$CALL_LOG"; return 0 ;;
  esac
  return 0
}
capture_exec() { printf 'EXEC:%s\n' "$*" >> "$CALL_LOG"; }
` + strings.ReplaceAll(runnerTest, `export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"`, `export PATH="`+toPOSIXPathForBash(fakeBin)+`:$HOME/.local/bin:/usr/local/bin:$PATH"`)
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行健康 llama-server 场景失败: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		calls := string(callsBytes)
		if !strings.Contains(calls, "EXEC:llama-server") || strings.Contains(calls, "llama-cpp-python") {
			t.Fatalf("健康原生 llama-server 应直接启动而非回退，调用记录:\n%s\n输出:\n%s", calls, string(out))
		}
	})
}

// TestS54S53P253NodeResetReadsPIDFilesGuardsGoogleModelsAndNoAwkWarning 验证 S53-P2-53：
// 1) 删除前必须读取 ${NEXUS_RUN_DIR}/nexus_port_*.pid 并将自有自定义进程及其子孙纳入清杀（同时保护 sshd: 复用）；
// 2) 显存兜底过滤词必须按守护进程边界精确匹配，绝不误放行 google/gemma 等模型或 .cache/colab-nexus 路径进程；
// 3) 消除 awk -v 传入反斜杠转义引发的 GNU awk 英文 warning（覆盖 node_reset.sh 及相邻 health_probe.sh）。
func TestS54S53P253NodeResetReadsPIDFilesGuardsGoogleModelsAndNoAwkWarning(t *testing.T) {
	bashBin := findBashForR29Test(t)

	t.Run("读端口PID文件清杀自定义进程且零awk英文告警", func(t *testing.T) {
		script := RenderNodeReset(false, false, true)
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		customPID := "51001"
		sshdPID := "51009"
		if runtime.GOOS == "linux" {
			customPID = strconv.Itoa(startRealSleepProcess(t))
			sshdPID = strconv.Itoa(startRealSleepProcess(t))
		}
		if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(customPID+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8001.pid"), []byte(sshdPID+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		killLog := filepath.Join(tmpDir, "kill.log")
		harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG="` + toPOSIXPathForBash(killLog) + `"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    echo "1"; return 0
  fi
  case "$*" in
    *"uid="*)
      echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
      echo "${TEST_UID} ` + customPID + ` 1 python3 /opt/custom/my_srv.py"
      echo "${TEST_UID} 51002 ` + customPID + ` python3 /opt/custom/worker.py"
      echo "${TEST_UID} ` + sshdPID + ` 1 sshd: root@notty"
      return 0 ;;
  esac
  return 0
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
` + strings.ReplaceAll(script, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		var stdoutBuf, stderrBuf strings.Builder
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		if rErr := cmd.Run(); rErr != nil {
			t.Fatalf("执行 node_reset.sh 失败: %v\nstdout=%s\nstderr=%s", rErr, stdoutBuf.String(), stderrBuf.String())
		}
		if strings.Contains(stderrBuf.String(), "warning:") || strings.Contains(stderrBuf.String(), "escape sequence") {
			t.Fatalf("node_reset.sh 向 stderr 泄露了 awk 英文转义告警:\n%s", stderrBuf.String())
		}
		killBytes, _ := os.ReadFile(killLog)
		killText := " " + strings.ReplaceAll(string(killBytes), "\n", " ") + " "
		for _, want := range []string{customPID, "51002"} {
			if !strings.Contains(killText, " "+want+" ") {
				t.Errorf("node_reset.sh 未读取 nexus_port_*.pid 终止自定义进程及其子进程 %s，kill 记录:\n%s", want, string(killBytes))
			}
		}
		if strings.Contains(killText, " "+sshdPID+" ") {
			t.Errorf("node_reset.sh 误杀了复用旧 PID 的 sshd: 进程 %s，kill 记录:\n%s", sshdPID, string(killBytes))
		}
	})

	t.Run("显存兜底过滤词不误放行google模型与colab-nexus路径进程", func(t *testing.T) {
		script := RenderNodeReset(true, false, false)
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		killLog := filepath.Join(tmpDir, "kill.log")
		harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG="` + toPOSIXPathForBash(killLog) + `"
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    echo "1"; return 0
  fi
  if [ "$1" = "-o" ] && [ "$2" = "args=" ] && [ "$3" = "-p" ]; then
    case "$4" in
      61001) echo "python3 /opt/custom/serve.py --model google/gemma-3-27b-it" ;;
      61002) echo "python3 /root/.cache/colab-nexus/run/custom.py" ;;
      61003) echo "/usr/bin/python3 -m ipykernel_launcher -f /root/.local/share/jupyter/runtime/kernel-1.json" ;;
      61004) echo "sshd: root@notty" ;;
      61005) echo "/usr/local/bin/colab-fileshim" ;;
    esac
    return 0
  fi
  case "$*" in
    *"uid="*)
      echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
      return 0 ;;
  esac
  return 0
}
nvidia-smi() {
  case "$*" in
    *"--query-compute-apps=pid"*)
      printf '61001\n61002\n61003\n61004\n61005\n'
      return 0 ;;
    *"--query-gpu="*)
      echo "0, 40960"
      return 0 ;;
  esac
  return 0
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
` + strings.ReplaceAll(script, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		var stdoutBuf, stderrBuf strings.Builder
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		if rErr := cmd.Run(); rErr != nil {
			t.Fatalf("执行 Colab 显存兜底重置失败: %v\nstdout=%s\nstderr=%s", rErr, stdoutBuf.String(), stderrBuf.String())
		}
		killBytes, _ := os.ReadFile(killLog)
		killText := " " + strings.ReplaceAll(string(killBytes), "\n", " ") + " "
		for _, want := range []string{"61001", "61002"} {
			if !strings.Contains(killText, " "+want+" ") {
				t.Errorf("显存兜底误跳过了应清理的模型进程 %s（google 模型或 colab-nexus 路径），kill 记录:\n%s\nstdout:\n%s", want, string(killBytes), stdoutBuf.String())
			}
		}
		for _, keep := range []string{"61003", "61004", "61005"} {
			if strings.Contains(killText, " "+keep+" ") {
				t.Errorf("显存兜底误杀了运行时守护进程 %s，kill 记录:\n%s", keep, string(killBytes))
			}
		}
	})

	t.Run("相邻路径health_probe同样零awk英文转义告警", func(t *testing.T) {
		probe, err := RenderHealthProbe(HealthProbeParams{Port: 8090, HealthPath: "/v1/models"})
		if err != nil {
			t.Fatal(err)
		}
		tmpDir := t.TempDir()
		harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(tmpDir) + `/run"
mkdir -p "$NEXUS_RUN_DIR"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "$(id -u) $$ 1 S bash"
  return 0
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() { return 7; }
` + strings.ReplaceAll(probe, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		var stdoutBuf, stderrBuf strings.Builder
		cmd.Stdout = &stdoutBuf
		cmd.Stderr = &stderrBuf
		if rErr := cmd.Run(); rErr != nil {
			t.Fatalf("执行 health_probe 失败: %v\nstderr=%s", rErr, stderrBuf.String())
		}
		if strings.Contains(stderrBuf.String(), "warning:") || strings.Contains(stderrBuf.String(), "escape sequence") {
			t.Fatalf("health_probe.sh 存在同类 awk 英文转义告警:\n%s", stderrBuf.String())
		}
	})
}

// TestS55M2204LlamaLauncherPrefersUserLocalBinOverSystemDir 验证 S55-P2-56（M22-04）：
// 非 root 自有 SSH 主机上系统预装 /usr/local/bin/llama-server 损坏或过旧而无写权限时，
// gguf_installer.py 回退安装到 $HOME/.local/bin/llama-server；llama_launcher.sh 全部 PATH 导出
// 必须将 $HOME/.local/bin 排在 /usr/local/bin 之前，防止旧坏系统二进制遮蔽新装用户二进制。
func TestS55M2204LlamaLauncherPrefersUserLocalBinOverSystemDir(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderLlamaLauncher(LlamaParams{
		ModelID:  "unsloth/GLM-4.7-Flash-GGUF",
		QuantTag: "Q4_K_M",
		CtxSize:  8192,
		NGL:      99,
		Port:     8001,
	})
	if err != nil {
		t.Fatalf("渲染 llama_launcher.sh 失败: %v", err)
	}
	if strings.Contains(script, `export PATH="/usr/local/bin:$HOME/.local/bin:$PATH"`) {
		t.Errorf("llama_launcher.sh 仍将 /usr/local/bin 排在 $HOME/.local/bin 之前")
	}
	if got := strings.Count(script, `export PATH="$HOME/.local/bin:/usr/local/bin:$PATH"`); got < 3 {
		t.Errorf("llama_launcher.sh 应至少 3 处统一导出用户目录优先 PATH，实际 %d 处", got)
	}

	runner := extractLlamaRunnerBody(t, script)
	runnerTest := strings.Replace(runner, "exec llama-server ", "capture_exec llama-server ", 1)
	runnerTest = strings.Replace(runnerTest, "exec python3 -m llama_cpp.server ", "capture_exec py-llama-server ", 1)

	tmpDir := t.TempDir()
	fakeSysBin := filepath.Join(tmpDir, "sys_local_bin")
	fakeHome := filepath.Join(tmpDir, "home")
	userLocalBin := filepath.Join(fakeHome, ".local", "bin")
	runDir := filepath.Join(tmpDir, "run")
	for _, d := range []string{fakeSysBin, userLocalBin, runDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ggufFile := filepath.Join(tmpDir, "model.gguf")
	if err := os.WriteFile(ggufFile, []byte("GGUF"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 系统 /usr/local/bin/llama-server 损坏（退出码 127），模拟无写权限的旧坏系统文件。
	brokenSysBin := "#!/usr/bin/env bash\necho 'broken system llama-server' >&2\nexit 127\n"
	if err := os.WriteFile(filepath.Join(fakeSysBin, "llama-server"), []byte(brokenSysBin), 0o700); err != nil {
		t.Fatal(err)
	}
	// $HOME/.local/bin/llama-server 由安装器回退装好且支持 --jinja。
	goodUserBin := `#!/usr/bin/env bash
case "${1:-}" in
  --version) echo "version: b6000-user-local"; exit 0 ;;
  --help) echo "--metrics --jinja --reasoning-format auto"; exit 0 ;;
  --list-devices) echo "CUDA0: Mock GPU"; exit 0 ;;
esac
exit 0
`
	if err := os.WriteFile(filepath.Join(userLocalBin, "llama-server"), []byte(goodUserBin), 0o700); err != nil {
		t.Fatal(err)
	}

	callLog := filepath.Join(tmpDir, "calls.log")
	mappedRunner := strings.ReplaceAll(runnerTest, "/usr/local/bin", toPOSIXPathForBash(fakeSysBin))
	harness := `set -e
export HOME="` + toPOSIXPathForBash(fakeHome) + `"
export NEXUS_GGUF_REPO="unsloth/GLM-4.7-Flash-GGUF"
export NEXUS_GGUF_QUANT="Q4_K_M"
export NEXUS_GGUF_CTX="8192"
export NEXUS_GGUF_NGL="99"
export NEXUS_GGUF_PORT="8001"
export NEXUS_GGUF_CHAT_TEMPLATE=""
export NEXUS_GGUF_DISABLE_JINJA="0"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
CALL_LOG="` + toPOSIXPathForBash(callLog) + `"
: > "$CALL_LOG"
python3() {
  case "$1" in
    -)
      src=$(cat)
      case "$src" in
        *gguf_installer*|*install_root*|*wrapper_path*)
          echo "INSTALLER_CALLED" >> "$CALL_LOG"
          return 0 ;;
        *)
          printf '%s\n' "` + toPOSIXPathForBash(ggufFile) + `" > "$NEXUS_GGUF_PATH_FILE"
          return 0 ;;
      esac ;;
    -c)
      case "$2" in
        *"import llama_cpp"*) return 1 ;;
        *"fcntl.flock"*) echo "OK"; cat >/dev/null; return 0 ;;
        *) return 0 ;;
      esac ;;
    -m)
      printf 'PY_MOD:%s\n' "$*" >> "$CALL_LOG"
      return 0 ;;
  esac
  return 0
}
capture_exec() { printf 'EXEC:%s|WHICH=%s\n' "$*" "$(command -v llama-server || true)" >> "$CALL_LOG"; }
nvidia-smi() { return 0; }
` + mappedRunner
	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Dir = tmpDir
	cmd.Stdin = strings.NewReader(harness)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil {
		t.Fatalf("执行非 root PATH 优先场景失败: %v\n%s", rErr, string(out))
	}
	callsBytes, _ := os.ReadFile(callLog)
	calls := string(callsBytes)
	if !strings.Contains(calls, "EXEC:llama-server") || strings.Contains(calls, "EXEC:py-llama-server") || strings.Contains(calls, "llama-cpp-python") {
		t.Fatalf("用户私有 $HOME/.local/bin/llama-server 被旧坏 /usr/local/bin 遮蔽导致误回退 CPU 兜底，调用记录:\n%s\n输出:\n%s", calls, string(out))
	}
	if !strings.Contains(calls, ".local/bin/llama-server") {
		t.Fatalf("实际命中的 llama-server 非用户私有目录，调用记录:\n%s", calls)
	}
}
