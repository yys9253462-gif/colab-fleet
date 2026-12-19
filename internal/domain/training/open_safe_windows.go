//go:build windows

package training

import (
	"errors"
	"io"
	"os"
)

var errNotRegularFile = errors.New("目标不是有效的普通文件")

// openRegularReadOnlyNoFollow 在 Windows 上通过打开前 Lstat 与打开后句柄身份复核拒绝符号链接与非普通文件。
func openRegularReadOnlyNoFollow(path string) (*os.File, os.FileInfo, error) {
	linfo, err := os.Lstat(path)
	if err != nil {
		return nil, nil, err
	}
	if linfo.Mode()&os.ModeSymlink != 0 || !linfo.Mode().IsRegular() {
		return nil, nil, errNotRegularFile
	}
	f, err := os.OpenFile(path, os.O_RDONLY, 0)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() || !os.SameFile(linfo, info) {
		_ = f.Close()
		return nil, nil, errNotRegularFile
	}
	return f, info, nil
}

// readRegularFileNoFollow 在防符号链接且限长保护下读取本地普通文件全部字节。
func readRegularFileNoFollow(path string, maxBytes int64) ([]byte, error) {
	f, info, err := openRegularReadOnlyNoFollow(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info.Size() <= 0 || (maxBytes > 0 && info.Size() > maxBytes) {
		return nil, errNotRegularFile
	}
	if maxBytes > 0 {
		b, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
		if err != nil {
			return nil, err
		}
		if len(b) == 0 || int64(len(b)) > maxBytes {
			return nil, errNotRegularFile
		}
		return b, nil
	}
	return io.ReadAll(f)
}
