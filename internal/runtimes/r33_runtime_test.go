package runtimes

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestR33RuntimeOffline(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("涉及 Linux 软链和目录权限")
	}
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("需 Python 3")
	}
	cmd := exec.Command(python, "-I", "-B", "testdata/r33_runtime.py", "-v")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s %v", out, err)
	}
}
func TestR33MirrorNoToken(t *testing.T) {
	const token = "dummy-test-token"
	const endpoint = "https://mirror.example.test"
	s, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", HFEndpoint: endpoint, HFToken: token})
	if err != nil || strings.Contains(s, token) {
		t.Error("镜像脚本带有令牌", err)
	}
	if !strings.Contains(s, "--allowed-media-domains") {
		t.Error("缺少媒体限制选项探测")
	}
}
