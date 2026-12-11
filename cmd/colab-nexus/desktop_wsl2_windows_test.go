package main

import "testing"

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
	for name, want := range map[string]bool{
		"colab-nexus-v2-windows-wsl2-amd64.exe":            true,
		"C:/下载/Colab-Nexus-V2-Windows-WSL2-amd64 (12).EXE": true,
		"colab-nexus-v2-windows-amd64.exe":                 false,
		"colab-nexus-v2-windows-wsl2-amd64.backup.exe":     false,
		"colab-nexus-v2-windows-wsl2-amd64 (abc).exe":      false,
	} {
		if got := isWSL2Launcher(name); got != want {
			t.Errorf("文件 %q 启动类型 = %v，期望 %v", name, got, want)
		}
	}
}
