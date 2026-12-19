//go:build !windows

package colab

import (
	"os"
	"path/filepath"
)

// syncParentDir 在类 Unix 平台上对父目录执行目录项刷盘，降低断电后原子改名丢失目录项的风险。
func syncParentDir(target string) {
	dir := filepath.Dir(target)
	if dir == "" {
		return
	}
	df, err := os.Open(dir)
	if err != nil {
		return
	}
	_ = df.Sync()
	_ = df.Close()
}
