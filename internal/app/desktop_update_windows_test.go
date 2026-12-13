package app

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"golang.org/x/sys/windows"
)

func TestUpdatedDesktopReturnsToNativeWithoutConsole(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "星穹统一启动器.exe")
	cmd := updatedDesktopCommand(exe, dir, 57654)
	if !slices.Equal(cmd.Args, []string{exe, "desktop", "--no-browser"}) || cmd.Dir != dir {
		t.Fatalf("桌面更新未沿用原生入口与目录：%v", cmd.Args)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 ||
		cmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_CONSOLE != 0 {
		t.Fatal("自动更新后不应出现终端窗口")
	}
	if !slices.Contains(cmd.Env, "COLAB_NEXUS_DATA_DIR="+dir) || !slices.Contains(cmd.Env, "COLAB_NEXUS_PORT=57654") {
		t.Fatal("重新启动时必须沿用数据目录和端口")
	}
	if !slices.Contains(cmd.Env, "COLAB_NEXUS_NATIVE_RESUME=1") {
		t.Fatal("更新后原生服务无人管理，需恢复状态窗口且不重复打开浏览器")
	}
}

func TestDesktopUpdateTracksLiveWorkerAndInterruptedAttempt(t *testing.T) {
	s := core.Settings{DataDir: t.TempDir(), RequestDesktopShutdown: func() {}}
	if processStart(os.Getpid()) == 0 {
		t.Fatal("未识别当前进程")
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		if inspectPanelUpdate(s).Supported {
			t.Fatal("提升权限的桌面进程不应使用用户目录中的更新助手")
		}
		return
	}
	if err := setDesktopProgress(s.DataDir, "v2.0.2", "running", "下载中", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if got := inspectPanelUpdate(s); got.State != "running" {
		t.Fatalf("运行中的更新被判定为 %q", got.State)
	}
	if err := setDesktopProgress(s.DataDir, "v2.0.2", "running", "下载中", 0); err != nil {
		t.Fatal(err)
	}
	if got := inspectPanelUpdate(s); got.State != "failed" {
		t.Fatalf("失去更新进程后状态为 %q", got.State)
	}
}

func TestDesktopUpdateRejectsChangedFile(t *testing.T) {
	dir := t.TempDir()
	current, stage := filepath.Join(dir, "program.exe"), filepath.Join(dir, "download.new")
	if err := os.WriteFile(current, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stage, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := applyDesktopCandidate(current, stage, "invalid"); err == nil {
		t.Fatal("接受了摘要不一致的文件")
	}
	data, err := os.ReadFile(current)
	if err != nil || string(data) != "original" {
		t.Fatal("原程序已被更改")
	}
}
