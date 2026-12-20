package ipcert

import (
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

func publishAccount(root *os.Root, stage string) error {
	d, err := root.Open(".")
	if err != nil {
		return err
	}
	defer d.Close()
	fd := int(d.Fd())
	if err = unix.Renameat2(fd, stage, fd, accountFile, unix.RENAME_NOREPLACE); err != nil {
		// 极少数老内核或特殊文件系统不支持 RENAME_NOREPLACE 时，安全回退到原子硬链接发布，并在链接成功后立即摘除暂存名把 Nlink==2 窗口压至最小。
		if err == unix.ENOSYS || err == unix.EINVAL {
			if linkErr := root.Link(stage, accountFile); linkErr != nil {
				return linkErr
			}
			_ = root.Remove(stage)
			return d.Sync()
		}
		return err
	}
	return d.Sync()
}

// VPS 上只使用当前安装用户拥有的独立账号文件，拒绝其他位置指向这里的硬链接。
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
