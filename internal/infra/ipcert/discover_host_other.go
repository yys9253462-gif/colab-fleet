//go:build !linux

package ipcert

import "os"

// 非 Linux 不开启宿主机发现。跨平台解析回归只访问传入的测试根。
func trustedHostConfig(fi os.FileInfo) bool { return fi != nil }
