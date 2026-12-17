package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// startRealSleepProcess 启动一个真实的当前用户后台占位进程，用于 Linux /proc/<pid>/stat 真实验证，测试结束自动清理。
func startRealSleepProcess(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("启动真实测试占位进程失败: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd.Process.Pid
}

// TestS55X801PIDFileAntiReuseSymlinkAndTrainingGuard 验证 S55-P1-44（X8-01）：
//  1. node_reset.sh / port_cleanup.sh / health_probe.sh 读取 nexus_port_*.pid 时必须通过 O_NOFOLLOW 拒绝符号链接，
//     并结合 /proc/<pid>/stat 校验进程启动时刻不晚于 PID 文件修改时间加 2 秒容差且非僵尸态，防 PID 复用误杀或假存活；
//  2. 普通重置（NEXUS_KILL_TRAINING=0）下，即使残留 PID 文件命中训练进程（nexus_train_job / voice_train.py），
//     也不得穿透训练保护；强制重置（NEXUS_KILL_TRAINING=1）则允许清理。
func TestS55X801PIDFileAntiReuseSymlinkAndTrainingGuard(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("涉及真实 Linux /proc/<pid>/stat 启动时刻、僵尸态与 O_NOFOLLOW 校验，在 WSL Linux 强制实跑")
	}
	bashBin := findBashForR29Test(t)
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("缺少 python3")
	}

	t.Run("进程启动晚于PID文件mtime加2秒容差时判定复用并全部拦截", func(t *testing.T) {
		realPID := startRealSleepProcess(t)
		pidStr := strconv.Itoa(realPID)
		staleMtime := time.Now().Add(-60 * time.Second)

		// 1) node_reset.sh 不得清杀复用了旧 PID 文件的新进程。
		{
			script := RenderNodeReset(false, false, true)
			tmpDir := t.TempDir()
			runDir := filepath.Join(tmpDir, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			pidFile := filepath.Join(runDir, "nexus_port_8000.pid")
			if err := os.WriteFile(pidFile, []byte(pidStr+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(pidFile, staleMtime, staleMtime); err != nil {
				t.Fatal(err)
			}
			killLog := filepath.Join(tmpDir, "kill.log")
			harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG=%q
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
  echo "${TEST_UID} %s 1 python3 /opt/unrelated/reused_app.py"
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
`, tmpDir, runDir, killLog, pidStr) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("执行 node_reset.sh 失败: %v\n%s", err, string(out))
			}
			killBytes, _ := os.ReadFile(killLog)
			if strings.Contains(" "+strings.ReplaceAll(string(killBytes), "\n", " ")+" ", " "+pidStr+" ") {
				t.Fatalf("node_reset.sh 未校验 /proc/<pid>/stat 启动时刻，误杀了复用旧 PID 文件的新进程 %s，kill 记录:\n%s", pidStr, string(killBytes))
			}
		}

		// 2) port_cleanup.sh 不得清杀复用了旧 PID 文件的新进程。
		{
			script, err := RenderPortCleanup(8000)
			if err != nil {
				t.Fatal(err)
			}
			tmpDir := t.TempDir()
			runDir := filepath.Join(tmpDir, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			pidFile := filepath.Join(runDir, "nexus_port_8000.pid")
			if err := os.WriteFile(pidFile, []byte(pidStr+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(pidFile, staleMtime, staleMtime); err != nil {
				t.Fatal(err)
			}
			killLog := filepath.Join(tmpDir, "kill.log")
			harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG=%q
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
  echo "${TEST_UID} %s 1 python3 /opt/unrelated/reused_app.py"
}
kill() { printf '%%s\n' "$*" >> "$TEST_KILL_LOG"; return 0; }
fuser() { return 0; }
ss() { return 0; }
sleep() { :; }
`, tmpDir, runDir, killLog, pidStr) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("执行 port_cleanup.sh 失败: %v\n%s", err, string(out))
			}
			killBytes, _ := os.ReadFile(killLog)
			if strings.Contains(" "+strings.ReplaceAll(string(killBytes), "\n", " ")+" ", " "+pidStr+" ") {
				t.Fatalf("port_cleanup.sh 未校验 /proc/<pid>/stat 启动时刻，误杀了复用旧 PID 文件的新进程 %s，kill 记录:\n%s", pidStr, string(killBytes))
			}
		}

		// 3) health_probe.sh 不得将复用旧 PID 文件的新进程误报存活。
		{
			probe, err := RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/v1/models"})
			if err != nil {
				t.Fatal(err)
			}
			tmpDir := t.TempDir()
			runDir := filepath.Join(tmpDir, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			pidFile := filepath.Join(runDir, "nexus_port_8000.pid")
			if err := os.WriteFile(pidFile, []byte(pidStr+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(pidFile, staleMtime, staleMtime); err != nil {
				t.Fatal(err)
			}
			harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 S bash"
  echo "${TEST_UID} %s 1 S python3 /opt/unrelated/reused_app.py"
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() { return 7; }
`, tmpDir, runDir, pidStr) + strings.ReplaceAll(probe, "/tmp/", tmpDir+"/legacy/")
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("执行 health_probe.sh 失败: %v\n%s", err, string(out))
			}
			if !strings.Contains(string(out), "__NEXUS_ALIVE__:0") {
				t.Fatalf("health_probe.sh 未校验 /proc/<pid>/stat 启动时刻，将复用旧 PID 的新进程误报存活:\n%s", string(out))
			}
		}
	})

	t.Run("符号链接PID文件与僵尸进程均被O_NOFOLLOW与状态校验拒绝", func(t *testing.T) {
		realPID := startRealSleepProcess(t)
		pidStr := strconv.Itoa(realPID)
		// 构造真实 Linux 僵尸子进程（不 Wait，保持 Z 状态直到测试结束回收）。
		zombieCmd := exec.Command("true")
		if err := zombieCmd.Start(); err != nil {
			t.Fatalf("启动短命子进程制造僵尸态失败: %v", err)
		}
		zombiePID := zombieCmd.Process.Pid
		t.Cleanup(func() { _, _ = zombieCmd.Process.Wait() })
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			raw, rErr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", zombiePID))
			if rErr == nil {
				if idx := strings.LastIndexByte(string(raw), ')'); idx >= 0 {
					fields := strings.Fields(string(raw)[idx+1:])
					if len(fields) > 0 && fields[0] == "Z" {
						break
					}
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		zombieStr := strconv.Itoa(zombiePID)

		script := RenderNodeReset(false, false, true)
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		targetFile := filepath.Join(tmpDir, "real_target.pid")
		if err := os.WriteFile(targetFile, []byte(pidStr+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(targetFile, filepath.Join(runDir, "nexus_port_8000.pid")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8001.pid"), []byte(zombieStr+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		killLog := filepath.Join(tmpDir, "kill.log")
		harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG=%q
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
  echo "${TEST_UID} %s 1 python3 /opt/custom/sym_target.py"
  echo "${TEST_UID} %s 1 python3 /opt/custom/zombie_proc.py"
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
`, tmpDir, runDir, killLog, pidStr, zombieStr) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("执行 node_reset.sh 失败: %v\n%s", err, string(out))
		}
		killBytes, _ := os.ReadFile(killLog)
		killText := " " + strings.ReplaceAll(string(killBytes), "\n", " ") + " "
		if strings.Contains(killText, " "+pidStr+" ") {
			t.Fatalf("node_reset.sh 跟随了符号链接 PID 文件并清杀目标 %s", pidStr)
		}
		if strings.Contains(killText, " "+zombieStr+" ") {
			t.Fatalf("node_reset.sh 未过滤僵尸态 PID %s，kill 记录:\n%s", zombieStr, string(killBytes))
		}
	})

	t.Run("普通重置下PID文件命中训练进程时不穿透训练保护且强制重置可清理", func(t *testing.T) {
		trainPID := startRealSleepProcess(t)
		trainStr := strconv.Itoa(trainPID)

		runReset := func(killTraining bool) string {
			script := RenderNodeReset(false, false, killTraining)
			tmpDir := t.TempDir()
			runDir := filepath.Join(tmpDir, "run")
			if err := os.MkdirAll(runDir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(trainStr+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			killLog := filepath.Join(tmpDir, "kill.log")
			harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG=%q
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
  echo "${TEST_UID} %s 1 python3 /root/.cache/colab-nexus/run/voice_train.py --job nexus_train_job_01"
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
`, tmpDir, runDir, killLog, trainStr) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("执行 node_reset.sh(killTraining=%v) 失败: %v\n%s", killTraining, err, string(out))
			}
			b, _ := os.ReadFile(killLog)
			return " " + strings.ReplaceAll(string(b), "\n", " ") + " "
		}

		if got := runReset(false); strings.Contains(got, " "+trainStr+" ") {
			t.Fatalf("普通重置（NEXUS_KILL_TRAINING=0）下 fpids 分支穿透训练保护误杀了训练进程 %s，kill 记录:%s", trainStr, got)
		}
		if got := runReset(true); !strings.Contains(got, " "+trainStr+" ") {
			t.Fatalf("强制重置（NEXUS_KILL_TRAINING=1）应清理训练进程 %s，kill 记录:%s", trainStr, got)
		}
	})
}

// TestS55M2203DaemonBlacklistUnifiedAcrossThreeScripts 验证 S55-P1-44（合并 M22-03）：
// node_reset.sh、port_cleanup.sh 与 health_probe.sh 三处的 PID 文件复用守护进程排除规则
// 必须与 node_reset.sh:83 的完整白名单完全对齐（忽略大小写），覆盖 ipykernel_launcher、jupyter-*、
// colab-fileshim、colab-kernel-launcher、google-guest-agent、google-osconfig-agent、google-fluentd、/opt/google/、/datalab/，
// 同时绝不误放行 google/gemma 等真实推理模型进程，且无 awk 英文转义告警。
func TestS55M2203DaemonBlacklistUnifiedAcrossThreeScripts(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("涉及真实 Linux /proc 校验与 POSIX awk 实跑，在 WSL Linux 强制实跑")
	}
	bashBin := findBashForR29Test(t)

	protectedCmds := []string{
		"/usr/bin/python3 -m ipykernel_launcher -f /root/.local/share/jupyter/runtime/kernel-1.json",
		"/usr/local/bin/jupyter-server --port=8888",
		"/usr/local/bin/Jupyter-Lab --no-browser",
		"/usr/local/bin/colab-fileshim",
		"/usr/local/bin/colab_kernel_launcher",
		"/usr/bin/google_guest_agent",
		"/usr/bin/google-osconfig-agent",
		"/usr/sbin/google-fluentd",
		"/opt/google/colab/server",
		"/datalab/run.sh",
		"sshd: root@notty",
	}

	realPID := startRealSleepProcess(t)
	pidStr := strconv.Itoa(realPID)

	for idx, daemonCmd := range protectedCmds {
		t.Run(fmt.Sprintf("三脚本保护守护进程_%d", idx), func(t *testing.T) {
			// 1) node_reset.sh
			{
				script := RenderNodeReset(false, false, true)
				tmpDir := t.TempDir()
				runDir := filepath.Join(tmpDir, "run")
				if err := os.MkdirAll(runDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(pidStr+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				killLog := filepath.Join(tmpDir, "kill.log")
				harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG=%q
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
  printf '%%s %%s 1 %%s\n' "${TEST_UID}" %q %q
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
`, tmpDir, runDir, killLog, pidStr, daemonCmd) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
				cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
				cmd.Dir = tmpDir
				cmd.Stdin = strings.NewReader(harness)
				var stdoutBuf, stderrBuf strings.Builder
				cmd.Stdout, cmd.Stderr = &stdoutBuf, &stderrBuf
				if err := cmd.Run(); err != nil {
					t.Fatalf("node_reset.sh 失败: %v\nstderr=%s", err, stderrBuf.String())
				}
				if strings.Contains(stderrBuf.String(), "warning:") || strings.Contains(stderrBuf.String(), "escape sequence") {
					t.Fatalf("node_reset.sh 存在 awk 英文转义告警:\n%s", stderrBuf.String())
				}
				killBytes, _ := os.ReadFile(killLog)
				if strings.Contains(" "+strings.ReplaceAll(string(killBytes), "\n", " ")+" ", " "+pidStr+" ") {
					t.Fatalf("node_reset.sh 误杀守护进程 [%s]，kill 记录:\n%s", daemonCmd, string(killBytes))
				}
			}

			// 2) port_cleanup.sh
			{
				script, err := RenderPortCleanup(8000)
				if err != nil {
					t.Fatal(err)
				}
				tmpDir := t.TempDir()
				runDir := filepath.Join(tmpDir, "run")
				if err := os.MkdirAll(runDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(pidStr+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				killLog := filepath.Join(tmpDir, "kill.log")
				harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG=%q
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
  printf '%%s %%s 1 %%s\n' "${TEST_UID}" %q %q
}
kill() { printf '%%s\n' "$*" >> "$TEST_KILL_LOG"; return 0; }
fuser() { return 0; }
ss() { return 0; }
sleep() { :; }
`, tmpDir, runDir, killLog, pidStr, daemonCmd) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
				cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
				cmd.Dir = tmpDir
				cmd.Stdin = strings.NewReader(harness)
				var stdoutBuf, stderrBuf strings.Builder
				cmd.Stdout, cmd.Stderr = &stdoutBuf, &stderrBuf
				if err := cmd.Run(); err != nil {
					t.Fatalf("port_cleanup.sh 失败: %v\nstderr=%s", err, stderrBuf.String())
				}
				if strings.Contains(stderrBuf.String(), "warning:") || strings.Contains(stderrBuf.String(), "escape sequence") {
					t.Fatalf("port_cleanup.sh 存在 awk 英文转义告警:\n%s", stderrBuf.String())
				}
				killBytes, _ := os.ReadFile(killLog)
				if strings.Contains(" "+strings.ReplaceAll(string(killBytes), "\n", " ")+" ", " "+pidStr+" ") {
					t.Fatalf("port_cleanup.sh 误杀守护进程 [%s]，kill 记录:\n%s", daemonCmd, string(killBytes))
				}
			}

			// 3) health_probe.sh
			{
				probe, err := RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/v1/models"})
				if err != nil {
					t.Fatal(err)
				}
				tmpDir := t.TempDir()
				runDir := filepath.Join(tmpDir, "run")
				if err := os.MkdirAll(runDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(pidStr+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 S bash"
  printf '%%s %%s 1 S %%s\n' "${TEST_UID}" %q %q
}
ss() { return 1; }
nvidia-smi() { return 1; }
curl() { return 7; }
`, tmpDir, runDir, pidStr, daemonCmd) + strings.ReplaceAll(probe, "/tmp/", tmpDir+"/legacy/")
				cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
				cmd.Dir = tmpDir
				cmd.Stdin = strings.NewReader(harness)
				var stdoutBuf, stderrBuf strings.Builder
				cmd.Stdout, cmd.Stderr = &stdoutBuf, &stderrBuf
				if err := cmd.Run(); err != nil {
					t.Fatalf("health_probe.sh 失败: %v\nstderr=%s", err, stderrBuf.String())
				}
				if strings.Contains(stderrBuf.String(), "warning:") || strings.Contains(stderrBuf.String(), "escape sequence") {
					t.Fatalf("health_probe.sh 存在 awk 英文转义告警:\n%s", stderrBuf.String())
				}
				if !strings.Contains(stdoutBuf.String(), "__NEXUS_ALIVE__:0") {
					t.Fatalf("health_probe.sh 将守护进程 [%s] 误报存活:\n%s", daemonCmd, stdoutBuf.String())
				}
			}
		})
	}

	t.Run("正常google模型推理进程不被守护黑名单误放行", func(t *testing.T) {
		script := RenderNodeReset(false, false, false)
		tmpDir := t.TempDir()
		runDir := filepath.Join(tmpDir, "run")
		if err := os.MkdirAll(runDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(runDir, "nexus_port_8000.pid"), []byte(pidStr+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		killLog := filepath.Join(tmpDir, "kill.log")
		harness := fmt.Sprintf(`set -e
export HOME=%q
export NEXUS_RUN_DIR=%q
TEST_SELF_PID=$$
TEST_UID=$(id -u)
TEST_KILL_LOG=%q
: > "$TEST_KILL_LOG"
ps() {
  if [ "$1" = "-o" ] && [ "$2" = "ppid=" ]; then echo "1"; return 0; fi
  echo "${TEST_UID} ${TEST_SELF_PID} 1 bash"
  echo "${TEST_UID} %s 1 python3 /opt/custom/serve.py --model google/gemma-3-27b-it"
}
kill() {
  if [ "$1" = "-0" ]; then return 1; fi
  printf '%%s\n' "$*" >> "$TEST_KILL_LOG"
  return 0
}
sleep() { :; }
nvidia-smi() { return 1; }
`, tmpDir, runDir, killLog, pidStr) + strings.ReplaceAll(script, "/tmp/", tmpDir+"/legacy/")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("执行 node_reset.sh 失败: %v\n%s", err, string(out))
		}
		killBytes, _ := os.ReadFile(killLog)
		if !strings.Contains(" "+strings.ReplaceAll(string(killBytes), "\n", " ")+" ", " "+pidStr+" ") {
			t.Fatalf("正常 google 模型推理进程被误放行未清理，kill 记录:\n%s", string(killBytes))
		}
	})
}
