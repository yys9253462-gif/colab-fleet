//go:build unix && !linux

package ipcert

import (
	"os"
	"path/filepath"
	"syscall"
)

// 非 Linux 类 Unix 平台同样补齐属主 UID、无硬链接复用（Nlink==1）与目录无符号链接校验，与 Linux 标准对齐。
func privateAccountPath(path string, info os.FileInfo) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || stat.Uid != uint32(os.Geteuid()) || info.Mode().Perm()&0077 != 0 {
		return false
	}
	if !info.IsDir() {
		return stat.Nlink == 1
	}
	actual, err := filepath.EvalSymlinks(path)
	return err == nil && actual == path
}

func publishAccount(root *os.Root, stage string) error {
	if err := root.Link(stage, accountFile); err != nil {
		return err
	}
	_ = root.Remove(stage)
	if d, err := root.Open("."); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
