//go:build !linux

package ipcert

import (
	"os"
	"runtime"
)

func privateAccountPath(_ string, info os.FileInfo) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0
}
