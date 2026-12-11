package main

import (
	"bufio"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

const wslLauncherName = "colab-nexus-v2-windows-wsl2-amd64"

func isWSL2Launcher(name string) bool {
	base := strings.ToLower(filepath.Base(name))
	base, ok := strings.CutSuffix(base, ".exe")
	if !ok {
		return false
	}
	if base == wslLauncherName {
		return true
	}
	// 浏览器重复下载会在扩展名前添加 " (1)"。
	copyNumber, ok := strings.CutPrefix(base, wslLauncherName+" (")
	digits, closing := strings.CutSuffix(copyNumber, ")")
	if !ok || !closing || digits == "" || strings.Trim(digits, "0123456789") != "" {
		return false
	}
	num, err := strconv.Atoi(digits)
	return err == nil && num > 0
}

func watchDesktopCloudShortcut() {
	var mode uint32
	if windows.GetConsoleMode(windows.Handle(os.Stdin.Fd()), &mode) != nil {
		return
	}
	log.Print("需要绑定 Google 账号、申请 Colab 云卡时，在此窗口输入 W 并按回车，安装或打开 WSL2 云卡面板。")
	go func() {
		lines := bufio.NewScanner(os.Stdin)
		for lines.Scan() {
			if strings.EqualFold(strings.TrimSpace(lines.Text()), "w") {
				exe, err := os.Executable()
				if err != nil {
					log.Printf("获取桌面程序路径失败：%v", err)
					continue
				}
				// 云卡窗口作为独立进程运行，关闭原生面板不会中断安装。
				cmd := exec.Command(exe, "desktop-wsl2", "--gui")
				cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
				if err := cmd.Run(); err != nil {
					log.Printf("打开云卡安装器失败：%v", err)
				}
			}
		}
	}()
}
