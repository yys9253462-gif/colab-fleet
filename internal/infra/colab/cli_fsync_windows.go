//go:build windows

package colab

// syncParentDir 在 Windows 平台上为空实现（目录句柄不支持通用 fsync 语义）。
func syncParentDir(string) {}
