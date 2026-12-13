package ipcert

import (
	"os"
	"syscall"
)

// 自动续期由 root 执行。普通用户的隔离测试只信任自己或 root 拥有的配置。
func trustedHostConfig(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || (st.Uid != 0 && st.Uid != uint32(os.Geteuid())) {
		return false
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return true
	} // 仅允许 sites-enabled 指到已检查过的 sites-available。
	return fi.Mode().Perm()&0022 == 0 && (fi.IsDir() || fi.Mode().IsRegular() && st.Nlink == 1)
}
