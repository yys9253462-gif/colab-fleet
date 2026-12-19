//go:build windows

package colab

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func tryCLIFileLock(f *os.File) (bool, error) {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

func isWindowsTransientShareErr(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
		errors.Is(err, windows.ERROR_LOCK_VIOLATION) ||
		errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

func openCLILockFile(path string) (*os.File, error) {
	var lastErr error
	for attempt := range 8 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
		if err == nil {
			return f, nil
		}
		lastErr = err
		if !isWindowsTransientShareErr(err) {
			return nil, err
		}
		time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
	}
	return nil, lastErr
}

func renameCLIFileAtomic(src, dst string) error {
	var lastErr error
	for attempt := range 8 {
		err := os.Rename(src, dst)
		if err == nil {
			return nil
		}
		lastErr = err
		if !isWindowsTransientShareErr(err) {
			return err
		}
		time.Sleep(time.Duration(attempt+1) * 15 * time.Millisecond)
	}
	return lastErr
}
