package core

import (
	"errors"
	"os"
	"time"

	"golang.org/x/sys/windows"
)

func tryVaultLock(f *os.File) (bool, error) {
	err := windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false, nil
	}
	return err == nil, err
}

// 原子重命名完成后，Windows 上目标可能暂时拒绝共享读取。只重试共享和锁冲突。
// 已经确认文件存在后，即使等待期间消失也不得把它当作首次启动并创建新密钥。
func readMasterKeyFile(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err == nil {
		return data, nil
	}
	deadline := time.Now().Add(vaultInitWaitLimit)
	for errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		remaining := time.Until(deadline)
		if remaining <= 0 {
			break
		}
		time.Sleep(min(exclusiveFallbackPollStep, remaining))
		next, readErr := os.ReadFile(path)
		if errors.Is(readErr, os.ErrNotExist) {
			return nil, err
		}
		data, err = next, readErr
	}
	return data, err
}
