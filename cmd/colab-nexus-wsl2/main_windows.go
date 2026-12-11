// 云卡安装器单独使用 Windows GUI 子系统，双击时无需打开控制台。
package main

import (
	"fmt"
	"os"

	windowssetup "github.com/yys9253462-gif/colab-nexus-v2/deploy/windows"
	"golang.org/x/sys/windows"
)

var (
	version   = "开发版"
	buildTime = "本地构建"
)

// 图形程序从终端运行时可能没有控制台句柄，管道和文件重定向优先沿用。
func attachDiagnosticOutput() {
	valid := func(f *os.File) bool {
		_, err := windows.GetFileType(windows.Handle(f.Fd()))
		return err == nil
	}
	stdout, stderr := valid(os.Stdout), valid(os.Stderr)
	if stdout && stderr {
		return
	}
	attach := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole")
	if ok, _, _ := attach.Call(uintptr(^uint32(0))); ok == 0 {
		return
	}
	if !stdout {
		if h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE); err == nil {
			os.Stdout = os.NewFile(uintptr(h), "stdout")
		}
	}
	if !stderr {
		if h, err := windows.GetStdHandle(windows.STD_ERROR_HANDLE); err == nil {
			os.Stderr = os.NewFile(uintptr(h), "stderr")
		}
	}
}

func main() {
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "desktop-wsl2" {
		args = args[1:]
	}
	if len(args) > 0 {
		attachDiagnosticOutput()
		if len(args) == 1 && args[0] == "version" {
			fmt.Printf("星穹算力台云卡安装器 %s（构建时间：%s）\n", version, buildTime)
			return
		}
	}
	if err := windowssetup.Run(args, true); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
