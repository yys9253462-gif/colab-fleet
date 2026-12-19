package main

import (
	"log"
	"os"

	"golang.org/x/sys/windows"
)

// Windows GUI 子系统默认不带终端。父进程明确传入的管道及重定向文件
// 不能被 AttachConsole 替换，尤其是自动更新、命令输出和口令标准输入。
func canAttachCommandConsole(files ...*os.File) bool {
	for _, file := range files {
		if file != nil {
			if _, err := windows.GetFileType(windows.Handle(file.Fd())); err == nil {
				return false
			}
		}
	}
	return true
}

func isValidConsoleHandle(h windows.Handle) bool {
	return h != 0 && h != windows.InvalidHandle
}

func attachCommandConsole() {
	if !canAttachCommandConsole(os.Stdin, os.Stdout, os.Stderr) {
		return
	}
	attach := windows.NewLazySystemDLL("kernel32.dll").NewProc("AttachConsole")
	if ok, _, _ := attach.Call(uintptr(^uint32(0))); ok == 0 {
		return
	}
	if h, err := windows.GetStdHandle(windows.STD_INPUT_HANDLE); err == nil && isValidConsoleHandle(h) {
		os.Stdin = os.NewFile(uintptr(h), "stdin")
	}
	if h, err := windows.GetStdHandle(windows.STD_OUTPUT_HANDLE); err == nil && isValidConsoleHandle(h) {
		os.Stdout = os.NewFile(uintptr(h), "stdout")
	}
	if h, err := windows.GetStdHandle(windows.STD_ERROR_HANDLE); err == nil && isValidConsoleHandle(h) {
		os.Stderr = os.NewFile(uintptr(h), "stderr")
		log.SetOutput(os.Stderr)
	}
}
