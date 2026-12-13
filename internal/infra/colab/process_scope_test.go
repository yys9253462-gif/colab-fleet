package colab

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCLIFallsBackToSiblingPython3(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux 解释器")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "colab")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 1"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "python3"), []byte(`#!/bin/sh
if [ "$2" = "-c" ];then
 echo '{"balance":0,"rate":1,"count":0}'
else
 echo '{"Models":["sample"],"Slugs":[]}'
fi
`), 0700); err != nil {
		t.Fatal(err)
	}
	p := &CLIProfile{bin: bin, home: dir}
	if _, err := p.ObserveRuntime(t.Context(), "endpoint"); err != nil {
		t.Error("python3 观测未运行", err)
	}
	if _, err := p.exactUsage(t.Context()); err != nil {
		t.Error("python3 用量查询未运行", err)
	}
}
func TestCLIRefusesExposedEnvironment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Linux 权限")
	}
	p := fixtureCLIProfile(t)
	if err := os.Chmod(p.home, 0755); err != nil {
		t.Fatal(err)
	}
	if _, err := NewCLIProfile(p.bin, p.home); err == nil {
		t.Fatal("允许读取非私有的账号工作目录")
	}
}
func TestCLIProxyShutdownIgnoresInheritedStdout(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	switch os.Getenv("NEXUS_TMP_PROCESS_FIXTURE") {
	case "orphan":
		time.Sleep(3 * time.Second)
		return
	case "parent":
		child := exec.Command(exe, "-test.run=^TestCLIProxyShutdownIgnoresInheritedStdout$")
		child.Env = []string{"NEXUS_TMP_PROCESS_FIXTURE=orphan"}
		child.Stdout = os.Stdout
		if child.Start() != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestCLIProxyShutdownIgnoresInheritedStdout$")
	cmd.Env = []string{"NEXUS_TMP_PROCESS_FIXTURE=parent"}
	cmd.WaitDelay = 100 * time.Millisecond
	dir := t.TempDir()
	socket, done, err := startCLIProxy(cmd, dir)
	if err != nil {
		t.Fatal(err)
	}
	socket.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("命令退出但管道未回收")
		<-done
	}
}
func TestDriveMountRejectsOptionLikeArgs(t *testing.T) {
	if driveAuthURLRe.MatchString("https://accounts.google.com/o/oauth2/unrelated?abc=1") {
		t.Error("接受无关 Google 页面")
	}
	p := fixtureCLIProfile(t)
	for _, args := range [][2]string{{"--option", "/content/drive"}, {"name", "--option"}} {
		m, err := p.StartDriveMount(args[0], args[1])
		if m != nil {
			m.Close()
		}
		if err == nil || !strings.Contains(err.Error(), "参数") {
			t.Error("缺少本地参数校验")
		}
	}
}
