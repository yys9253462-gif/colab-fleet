//go:build !windows

package training

import "golang.org/x/sys/unix"

// availableDiskBytes 查询非特权用户在指定目录所在文件系统上的可用字节数。
func availableDiskBytes(path string) (uint64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(path, &st); err != nil {
		return 0, err
	}
	if int64(st.Bsize) <= 0 {
		return 0, nil
	}
	return uint64(st.Bavail) * uint64(st.Bsize), nil
}
