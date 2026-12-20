//go:build !unix

package ipcert

import (
	"os"
	"runtime"
)

func privateAccountPath(_ string, info os.FileInfo) bool {
	return runtime.GOOS == "windows" || info.Mode().Perm()&0077 == 0
}

func publishAccount(root *os.Root, stage string) error {
	if err := root.Link(stage, accountFile); err != nil {
		return err
	}
	_ = root.Remove(stage)
	return nil
}
