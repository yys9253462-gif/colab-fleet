//go:build !windows

package colab

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func tryCLIFileLock(f *os.File) (bool, error) {
	err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB)
	if errors.Is(err, unix.EWOULDBLOCK) || errors.Is(err, unix.EAGAIN) {
		return false, nil
	}
	return err == nil, err
}

func openCLILockFile(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
}

func renameCLIFileAtomic(src, dst string) error {
	if err := os.Rename(src, dst); err != nil {
		return err
	}
	syncParentDir(dst)
	return nil
}
