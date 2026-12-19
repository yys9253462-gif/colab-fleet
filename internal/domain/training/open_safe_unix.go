//go:build !windows

package training

import (
	"errors"
	"io"
	"os"
	"syscall"
)

var errNotRegularFile = errors.New("目标不是有效的普通文件")

// openRegularReadOnlyNoFollow 以不跟随符号链接且非阻塞模式打开本地只读普通文件，
// 防御符号链接逃逸与命名管道阻塞。
func openRegularReadOnlyNoFollow(path string) (*os.File, os.FileInfo, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return nil, nil, errNotRegularFile
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, errNotRegularFile
	}
	return f, info, nil
}

// readRegularFileNoFollow 在不跟随符号链接且限长保护下读取本地普通文件全部字节。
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
