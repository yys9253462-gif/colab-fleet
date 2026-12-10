package colab

import "os"

// TryCLIEnvironmentLease holds an OS lock for the lifetime of a native login or profile cleanup.
// Its file lives outside the profile so that cleanup can remove the profile while holding the lease.
func TryCLIEnvironmentLease(path string) (*os.File, bool, error) {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, false, err
	}
	ok, err := tryCLIFileLock(file)
	if err != nil || !ok {
		_ = file.Close()
		return nil, false, err
	}
	return file, true, nil
}
