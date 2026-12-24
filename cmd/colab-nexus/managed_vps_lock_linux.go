//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

func managedVPSValidationLocked(exe string) (bool, error) {
	file, err := os.Open(exe)
	if err != nil {
		return false, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return false, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return false, errors.New("无法核对候选程序索引节点")
	}
	proof := filepath.Join(filepath.Dir(exe), ".upgrade-final-snapshot")
	pi, err := os.Lstat(proof)
	if err != nil {
		return false, err
	}
	pst, ok := pi.Sys().(*syscall.Stat_t)
	if !ok || pst.Uid != 0 || !pi.Mode().IsRegular() || pi.Mode().Perm()&0o022 != 0 {
		return false, errors.New("升级验证凭据属性异常")
	}
	raw, err := os.ReadFile(proof)
	if err != nil {
		return false, err
	}
	if strings.TrimSpace(string(raw)) != fmt.Sprintf("%d:%d", st.Dev, st.Ino) {
		return false, nil
	}
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	return false, syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
}
