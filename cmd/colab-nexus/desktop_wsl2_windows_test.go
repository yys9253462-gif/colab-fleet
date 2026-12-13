package main

import (
	"errors"
	"os"
	"slices"
	"testing"

	windowssetup "github.com/yys9253462-gif/colab-nexus-v2/deploy/windows"
)

func TestDesktopWSL2HelpDoesNotStartInstallation(t *testing.T) {
	handled, err := handleDesktopLaunch([]string{"desktop-wsl2", "--help"})
	if !handled || err != nil {
		t.Fatalf("没有识别 WSL2 安装入口的帮助命令：handled=%v err=%v", handled, err)
	}
	handled, err = handleDesktopLaunch([]string{"desktop-wsl2", "unexpected"})
	if !handled || err == nil {
		t.Fatalf("安装入口应拒绝多余参数：handled=%v err=%v", handled, err)
	}
}

func TestDesktopWSL2DownloadName(t *testing.T) {
	old := os.Args[0]
	t.Cleanup(func() { os.Args[0] = old })
	for _, name := range []string{
		"colab-nexus-v2-windows-wsl2-amd64.exe",
		"C:/下载/Colab-Nexus-V2-Windows-WSL2-amd64 (12).EXE",
		"colab-nexus-v2-windows-amd64.exe",
		"colab-nexus-v2-windows-wsl2-amd64.backup.exe",
		"colab-nexus-v2-windows-wsl2-amd64 (abc).exe",
		"星穹算力台 (2).exe",
	} {
		os.Args[0] = name
		calls := 0
		handled, err := dispatchDesktopLaunch(nil, func(args []string, gui bool) error {
			calls++
			if args != nil || !gui {
				t.Fatalf("无参数没有进入图形窗口：%q", name)
			}
			return nil
		}, nil, nil)
		if !handled || err != nil || calls != 1 {
			t.Errorf("文件 %q 未正确分发到图形启动器：%v", name, err)
		}
	}
}

func TestUnifiedWindowsLauncherNativeRequiresExplicitSelection(t *testing.T) {
	failed := errors.New("云卡安装失败")
	for _, tc := range []struct {
		result, want error
		native       int
	}{
		{nil, nil, 0},
		{failed, failed, 0},
		{windowssetup.ErrNativeDesktop, nil, 1},
	} {
		calls := 0
		_, err := dispatchDesktopLaunch(nil, func([]string, bool) error { return tc.result }, func(hidden bool) error {
			calls++
			if hidden {
				t.Fatal("用户选择原生面板后仍需显示图形状态")
			}
			return nil
		}, nil)
		if !errors.Is(err, tc.want) || calls != tc.native {
			t.Fatalf("返回 %v 后启动原生服务 %d 次，错误 %v", tc.result, calls, err)
		}
	}
}

func TestUnifiedWindowsLauncherNativeAndUpdateBypassWSL(t *testing.T) {
	for _, tc := range []struct {
		args   []string
		hidden bool
	}{
		{[]string{"desktop"}, false},
		{[]string{"desktop", "--no-browser"}, true},
	} {
		calls := 0
		ok, err := dispatchDesktopLaunch(tc.args, nil, func(hidden bool) error {
			calls++
			if hidden != tc.hidden {
				t.Errorf("参数 %v 的静默模式不符", tc.args)
			}
			return nil
		}, nil)
		if !ok || err != nil || calls != 1 {
			t.Errorf("未按预期使用原生入口：%v", err)
		}
	}
	called := false
	_, err := dispatchDesktopLaunch([]string{"desktop-apply-update", "stage", "tag"}, nil, nil, func(args []string) error {
		called = slices.Equal(args, []string{"stage", "tag"})
		return nil
	})
	if !called || err != nil {
		t.Fatalf("自动更新参数未正确传递：%v", err)
	}
}
