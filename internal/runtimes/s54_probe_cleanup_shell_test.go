package runtimes

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

type localProbeTestServer struct {
	*httptest.Server
	port int
}

func newLocalProbeTestServer(t *testing.T, modeFn func() string) *localProbeTestServer {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch modeFn() {
		case "health_fallback":
			if r.URL.Path == "/health" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"model":"my/audio-model"}`)
				return
			}
			http.NotFound(w, r)
		default:
			if r.URL.Path == "/v1/models" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprint(w, `{"data":[{"id":"Qwen/Qwen3-32B-FP8"}]}`)
				return
			}
			http.NotFound(w, r)
		}
	}))
	addr := strings.TrimPrefix(ts.URL, "http://127.0.0.1:")
	port, err := strconv.Atoi(addr)
	if err != nil {
		ts.Close()
		t.Fatalf("解析本地测试端口失败: %v", err)
	}
	return &localProbeTestServer{Server: ts, port: port}
}

// TestS54P257PortCleanupAndHealthProbeProtectSSHDColonProcessTitle 验证 P2-57：
// 当旧端口 .pid 文件中的进程号被非祖先的 `sshd: root@notty` 会话复用时，
// port_cleanup.sh 绝不误杀该 sshd: 会话，且 health_probe.sh 绝不误报 __NEXUS_ALIVE__:1。
func TestS54P257PortCleanupAndHealthProbeProtectSSHDColonProcessTitle(t *testing.T) {
	bashBin := findBashForR29Test(t)

	t.Run("port_cleanup不误杀复用了旧PID的sshd冒号进程", func(t *testing.T) {
		script, err := RenderPortCleanup(8090)
		if err != nil {
			t.Fatalf("渲染 port_cleanup.sh 失败: %v", err)
		}
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sshdPID := "42001"
		if runtime.GOOS == "linux" {
			sshdPID = strconv.Itoa(startRealSleepProcess(t))
		}
		if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8090.pid"), []byte(sshdPID+"\n"), 0o600); err != nil {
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
    echo "1"
    return 0
  fi
  case "$*" in
    *"uid="*)
      echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
      echo "${TEST_UID} ` + sshdPID + ` 1 sshd: root@notty"
      echo "${TEST_UID} 42002 ` + sshdPID + ` -bash"
      return 0 ;;
  esac
  return 0
}
kill() { printf '%s\n' "$*" >> "$TEST_KILL_LOG"; return 0; }
fuser() { return 0; }
ss() { return 0; }
sleep() { return 0; }
` + strings.ReplaceAll(script, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行 port_cleanup.sh 失败: %v\n%s", rErr, string(out))
		}
		killBytes, _ := os.ReadFile(killLog)
		if strings.Contains(string(killBytes), sshdPID) || strings.Contains(string(killBytes), "42002") {
			t.Fatalf("port_cleanup.sh 误杀了复用了旧 PID 的 sshd: 会话，kill 记录:\n%s", string(killBytes))
		}
	})

	t.Run("health_probe不将复用了旧PID的sshd冒号进程误报存活", func(t *testing.T) {
		probe, err := RenderHealthProbe(HealthProbeParams{
			Port:            8090,
			HealthPath:      "/v1/models",
			ExpectedLogFile: "nexus_vllm_8090.log",
		})
		if err != nil {
			t.Fatalf("渲染 health_probe.sh 失败: %v", err)
		}
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		sshdPID := "42001"
		if runtime.GOOS == "linux" {
			sshdPID = strconv.Itoa(startRealSleepProcess(t))
		}
		if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8090.pid"), []byte(sshdPID+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		harness := `set -e
export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
TEST_SELF_PID=$$
TEST_UID=$(id -u)
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ] && [ "$3" = "-p" ]; then
    echo "1"
    return 0
  fi
  case "$*" in
    *"uid="*)
      echo "${TEST_UID} ${TEST_SELF_PID} 1 S bash"
      echo "${TEST_UID} ` + sshdPID + ` 1 S sshd: root@notty"
      return 0 ;;
  esac
  return 0
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() { return 7; }
` + strings.ReplaceAll(probe, "/tmp/", toPOSIXPathForBash(tmpDir)+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行 health_probe.sh 失败: %v\n%s", rErr, string(out))
		}
		if !strings.Contains(string(out), "__NEXUS_ALIVE__:0") {
			t.Fatalf("health_probe.sh 将复用旧 PID 的 sshd: 会话误报为存活，实际输出:\n%s", string(out))
		}
	})
}

// TestS54S53P254HealthProbePreservesServedModelsWhenDiskFull 验证 S53-P2-54：
// 当磁盘写满导致 mktemp 失败或临时目录不可写时，health_probe.sh 不得回退 /dev/null 丢失响应体，
// 必须通过零落盘内存管道正常输出 __NEXUS_HTTP__:200 与 __NEXUS_SERVED_MODELS__，防止在线内置模型被误降级。
func TestS54S53P254HealthProbePreservesServedModelsWhenDiskFull(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("涉及 Linux /proc/self/fd 零落盘内存管道与 POSIX 目录只读权限，已在 WSL Linux 真机实跑")
	}
	bashBin := findBashForR29Test(t)
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("缺少 curl")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("缺少 python3（已在 WSL Linux 强制实跑）")
	}

	// 启动真实本机 HTTP 服务端提供 /v1/models 与 /health 回退。
	srvMode := "models"
	ts := newLocalProbeTestServer(t, func() string { return srvMode })
	defer ts.Close()
	port := ts.port

	t.Run("满盘无法创建临时目录时仍完整上报模型清单", func(t *testing.T) {
		srvMode = "models"
		probe, err := RenderHealthProbe(HealthProbeParams{
			Port:       port,
			HealthPath: "/v1/models",
		})
		if err != nil {
			t.Fatalf("渲染 health_probe.sh 失败: %v", err)
		}
		tmpDir := t.TempDir()
		roDir := filepath.Join(tmpDir, "ro")
		if err := os.MkdirAll(roDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// 模拟满盘：mktemp 永远返回 ENOSPC 失败，且运行目录只读不可写。
		if err := os.Chmod(roDir, 0o500); err != nil {
			t.Fatal(err)
		}
		defer os.Chmod(roDir, 0o700)

		harness := `export HOME="` + toPOSIXPathForBash(roDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(roDir) + `"
mktemp() { return 1; }
nvidia-smi() { return 1; }
` + probe
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("满盘场景执行 health_probe.sh 失败: %v\n%s", rErr, string(out))
		}
		got := string(out)
		if !strings.Contains(got, "__NEXUS_HTTP__:200") {
			t.Fatalf("满盘场景应返回 __NEXUS_HTTP__:200，实际输出:\n%s", got)
		}
		if !strings.Contains(got, "__NEXUS_SERVED_MODELS__:Qwen/Qwen3-32B-FP8") {
			t.Fatalf("满盘场景丢失模型清单 __NEXUS_SERVED_MODELS__，将导致在线模型被误降级，实际输出:\n%s", got)
		}
	})

	t.Run("满盘下404回退health接口同样零落盘解析模型清单", func(t *testing.T) {
		srvMode = "health_fallback"
		probe, err := RenderHealthProbe(HealthProbeParams{
			Port:       port,
			HealthPath: "/v1/models",
		})
		if err != nil {
			t.Fatalf("渲染 health_probe.sh 失败: %v", err)
		}
		tmpDir := t.TempDir()
		harness := `export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(tmpDir) + `"
mktemp() { return 1; }
nvidia-smi() { return 1; }
` + probe
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("满盘 /health 回退执行失败: %v\n%s", rErr, string(out))
		}
		got := string(out)
		if !strings.Contains(got, "__NEXUS_HTTP__:200") || !strings.Contains(got, "__NEXUS_SERVED_MODELS__:my/audio-model") {
			t.Fatalf("满盘 /health 回退未正确上报 200 与模型清单，实际输出:\n%s", got)
		}
	})
}

// TestS55M2201HealthProbePurePOSIXDashCompat 验证 S55-P1-35（M22-01）：
// health_probe.sh 不得使用 bash 专属语法（如 $'\n' 与 ${RESP_BODY:0:65536}），
// 在默认登录壳为 /bin/sh（dash）的自有 SSH 主机上必须可经 dash -n 校验并在真实 dash -s 下正确解析 HTTP 200、404 回退 /health 与模型清单。
func TestS55M2201HealthProbePurePOSIXDashCompat(t *testing.T) {
	probeRaw, err := RenderHealthProbe(HealthProbeParams{
		Port:            8090,
		HealthPath:      "/v1/models",
		ExpectedLogFile: "nexus_vllm_8090.log",
	})
	if err != nil {
		t.Fatalf("渲染 health_probe.sh 失败: %v", err)
	}
	// 静态阻断回归：剥离内嵌 Python 段后检查脚本层不得出现 $'\n' 或 bash 子串切片。
	shellOnly := probeRaw
	if idx := strings.Index(shellOnly, "<<'__NEXUS_PARSE_MODELS__'"); idx >= 0 {
		if end := strings.Index(shellOnly[idx:], "\n__NEXUS_PARSE_MODELS__\n"); end >= 0 {
			shellOnly = shellOnly[:idx] + shellOnly[idx+end:]
		}
	}
	if strings.Contains(shellOnly, `$'\n'`) {
		t.Errorf("health_probe.sh 仍包含 bash 专属 ANSI-C 换行引用 $'\\n'，在 POSIX dash 下会致状态码拆分恒报 000")
	}
	if strings.Contains(shellOnly, "${RESP_BODY:0:") {
		t.Errorf("health_probe.sh 仍包含 bash 专属切片语法 ${RESP_BODY:0:...}，在 POSIX dash 下会报 Bad substitution 崩溃")
	}

	// Windows Git Bash（MSYS2）自带的 /usr/bin/dash 管道与路径语义与真实 Linux dash 不兼容，
	// 非 Linux 平台仅执行上方静态语法回归阻断；Linux/WSL 上继续强制实跑真实 dash -n 与 dash -s。
	if runtime.GOOS != "linux" {
		return
	}

	dashBin, lookErr := exec.LookPath("dash")
	if lookErr != nil {
		t.Skip("当前 Linux 环境未安装 dash，跳过 dash 实跑验证")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("缺少 curl")
	}
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("缺少 python3")
	}

	// 1) dash -n 语法检查。
	chkCmd := exec.Command(dashBin, "-n")
	chkCmd.Stdin = strings.NewReader(probeRaw)
	if out, cErr := chkCmd.CombinedOutput(); cErr != nil {
		t.Fatalf("dash -n 语法检查失败: %v\n%s", cErr, string(out))
	}

	// 2) 真实 dash -s 实跑主路径、404 回退 /health 路径与满盘日志路径。
	srvMode := "models"
	ts := newLocalProbeTestServer(t, func() string { return srvMode })
	defer ts.Close()
	port := ts.port

	runInDash := func(t *testing.T, mode, wantModel string, withLog bool) {
		t.Helper()
		srvMode = mode
		probe, pErr := RenderHealthProbe(HealthProbeParams{
			Port:            port,
			HealthPath:      "/v1/models",
			ExpectedLogFile: fmt.Sprintf("nexus_vllm_%d.log", port),
		})
		if pErr != nil {
			t.Fatalf("渲染 health_probe.sh 失败: %v", pErr)
		}
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if withLog {
			logPath := filepath.Join(runDir, fmt.Sprintf("nexus_vllm_%d.log", port))
			if err := os.WriteFile(logPath, []byte("server ready\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		harness := `export HOME="` + toPOSIXPathForBash(tmpDir) + `"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(runDir) + `"
mktemp() { return 1; }
` + probe
		cmd := exec.Command(dashBin, "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		got := string(out)
		if rErr != nil {
			t.Fatalf("真实 dash -s 执行 health_probe.sh 失败 (mode=%s): %v\n%s", mode, rErr, got)
		}
		if strings.Contains(got, "Bad substitution") {
			t.Fatalf("真实 dash -s 出现展开错误 (mode=%s):\n%s", mode, got)
		}
		if !strings.Contains(got, "__NEXUS_HTTP__:200") {
			t.Fatalf("真实 dash -s 未正确提取 __NEXUS_HTTP__:200 (mode=%s)，实际输出:\n%s", mode, got)
		}
		if !strings.Contains(got, "__NEXUS_SERVED_MODELS__:"+wantModel) {
			t.Fatalf("真实 dash -s 未正确上报模型清单 %s (mode=%s)，实际输出:\n%s", wantModel, mode, got)
		}
	}

	t.Run("dash主路径200解析模型清单与日志", func(t *testing.T) {
		runInDash(t, "models", "Qwen/Qwen3-32B-FP8", true)
	})
	t.Run("dash下404回退health接口解析模型清单", func(t *testing.T) {
		runInDash(t, "health_fallback", "my/audio-model", false)
	})
}
