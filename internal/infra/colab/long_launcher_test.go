package colab

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
	"golang.org/x/crypto/ssh"
)

// 接管回环 SSH 的一次 exec 请求。Linux 真正调用 shell -c，其他平台模拟单参数上限。
// 真实模型只做 bash -n 语法检查，绝不执行清理、联网、启动或下载。
func launcherFixture(ch ssh.NewChannel, script string, run bool) {
	conn, requests, err := ch.Accept()
	if err != nil {
		return
	}
	defer conn.Close()
	req := <-requests
	var x struct{ Command string }
	if req == nil || req.Type != "exec" || ssh.Unmarshal(req.Payload, &x) != nil {
		return
	}
	_ = req.Reply(true, nil)
	data, err := io.ReadAll(conn)
	if err != nil {
		return
	}
	code := 0
	if len(x.Command) >= 128<<10 {
		code = 1
		fmt.Fprint(conn.Stderr(), "Argument list too long")
	} else if !bytes.Contains(data, []byte(script)) {
		code = 2
	} else if runtime.GOOS == "linux" {
		var cmd *exec.Cmd
		if !run {
			cmd = exec.Command("bash", "--noprofile", "--norc", "-n", "-s")
		} else {
			cmd = exec.Command("sh", "-c", x.Command)
		}
		cmd.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
		cmd.Stdin = bytes.NewReader(data)
		cmd.Stdout = conn
		cmd.Stderr = conn.Stderr()
		if e := cmd.Run(); e != nil {
			code = cmd.ProcessState.ExitCode()
		}
	} else if run {
		code = 17
		fmt.Fprint(conn, "原样传输")
	}
	var wire [4]byte
	binary.BigEndian.PutUint32(wire[:], uint32(code))
	_, _ = conn.SendRequest("exit-status", false, wire[:])
}

func TestLargeQwenLauncherSSH(t *testing.T) {
	script, err := runtimes.RenderMultimodalLauncher(runtimes.MultimodalParams{
		Modality: "image", ModelID: "Qwen/Qwen-Image-2.1-Turbo", Port: 8188, Steps: 8, Resolution: "1024x1024", Frames: 49, FPS: 24, TrustRemoteCode: true,
		Packages: []string{"huggingface_hub", "diffusers", "transformers", "accelerate", "safetensors", "pillow", "einops", "sentencepiece", "protobuf", "fastapi", "uvicorn"},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("多模态启动脚本 %d 字节", len(script))
	if runtime.GOOS == "linux" && os.Getpagesize() == 4096 && len(script) >= 128<<10 {
		// 仅用 -n 解析，不能让测试执行实际部署脚本。
		probe := exec.Command("bash", "--noprofile", "--norc", "-n", "-c", script)
		probe.Env = []string{"PATH=/usr/bin:/bin"}
		if err := probe.Run(); err == nil || !strings.Contains(err.Error(), "argument list too long") {
			t.Fatal("未复现 Linux 的单个参数限制", err)
		}
		t.Log("Linux 原始 bash -c 复现 argument list too long")
	}
	if len(script) < 128<<10 {
		script += "\n#" + strings.Repeat("x", 128<<10)
	}
	harmless := "#!/usr/bin/env bash\nset -e\n" + strings.Repeat("# 长脚本\n", 17000) + "if read -r line; then exit 9; fi\ncat <<'END' | tr -d '\\n'\n原样传输\nEND\nexit 17\n"
	for _, cloud := range []bool{false, true} {
		t.Run(fmt.Sprintf("cloud=%t", cloud), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			secret := rand.Text()
			server := startFakeSSHTestServer(t, "fixture", secret, nil, func(string) (string, int) { return "ok", 0 })
			mgr := NewTunnelManager()
			mgr.SetAllowLoopbackSSHForTest(true)
			defer mgr.CloseAll()
			direct := SSHDirectOptions{NodeID: "fixture", Host: server.host, Port: server.port, User: "fixture", AuthType: "password", Credential: secret}
			if _, err := mgr.ExecCommandSSH(ctx, direct, "setup"); err != nil {
				t.Fatal(err)
			}
			opts := TunnelConnectOptions{NodeID: direct.NodeID, ProxyURL: "http://127.0.0.1:1", ProxyToken: secret}
			if cloud {
				mgr.mu.Lock()
				mgr.tunnels[direct.NodeID].targetKey = tunnelTargetKey(opts)
				mgr.mu.Unlock()
			}
			invoke := func(command string) (*ExecResult, error) {
				if cloud {
					return mgr.ExecCommandIO(ctx, opts, command, nil, nil)
				}
				return mgr.ExecCommandSSHIO(ctx, direct, command, nil, nil)
			}
			for _, test := range []struct {
				s    string
				run  bool
				rc   int
				want string
			}{{script, false, 0, ""}, {harmless, true, 17, "原样传输"}} {
				server.nextSession <- func(ch ssh.NewChannel) { launcherFixture(ch, test.s, test.run) }
				res, err := invoke(test.s)
				if err != nil || res == nil {
					t.Fatal("下发长脚本失败", err)
				}
				if res.ExitCode != test.rc || res.Stdout != test.want {
					t.Errorf("脚本长度 %d，退出 %d，期望 %d，参数过长=%v", len(test.s), res.ExitCode, test.rc, strings.Contains(res.Stderr, "Argument list too long"))
				}
			}
			if r, e := invoke("check"); e != nil || r.Stdout != "ok" {
				t.Error("共享通道无法继续复用")
			}
		})
	}
}

func TestLauncherStreamPreservesOtherCommands(t *testing.T) {
	big := "#!/usr/bin/env bash\n" + strings.Repeat("# 大脚本\n", 18000)
	src := strings.NewReader("上传载荷")
	for _, tc := range []struct {
		cmd string
		in  io.Reader
	}{
		{"#!/usr/bin/env bash\nprintf ok\n", nil},
		{big, src},
		{strings.Repeat("x", 1<<18), nil},
		{big + "\x00", nil},
	} {
		command, in := launcherTransport(tc.cmd, tc.in)
		if command != tc.cmd || in != tc.in {
			t.Fatal("短命令、非 Bash 命令和上传输入均不应转换")
		}
	}
}

func TestLauncherStreamInterruptedBeforeExecution(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux Bash 真实断流检查")
	}
	// 第一行模拟清理端口等不可提前执行的操作；后面包含大段尚未收齐的数据。
	script := "#!/usr/bin/env bash\nprintf premature\n" + strings.Repeat("# unfinished\n", 16000)
	cmd, in := launcherTransport(script, nil)
	if in == nil {
		t.Fatal("未启用流式传输")
	}
	data, err := io.ReadAll(in)
	if err != nil {
		t.Fatal(err)
	}
	for _, cut := range []int{100, len(script) - 10, bytes.Index(data, []byte(script)) + len(script)} {
		remote := exec.CommandContext(t.Context(), "sh", "-c", cmd)
		remote.Env = []string{"PATH=/usr/bin:/bin", "LANG=C"}
		remote.Stdin = bytes.NewReader(data[:cut])
		if out, err := remote.Output(); err == nil || len(out) != 0 {
			t.Fatal("未收完整脚本就执行了前半段", cut)
		}
	}
}
