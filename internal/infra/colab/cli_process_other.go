//go:build !linux && !windows

package colab

import (
	"os/exec"
	"sync"
	"syscall"
)

// bindCLIToParent 为子进程建立独立进程组（Setpgid），取消或收尾时按负进程组号清杀整棵进程树。
func bindCLIToParent(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return killCLIProcessTree(cmd)
	}
}

func killCLIProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	pid := cmd.Process.Pid
	if pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGKILL)
	}
	return cmd.Process.Kill()
}

func startCLICmd(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return func() {}, nil
	}
	if cmd.SysProcAttr == nil {
		bindCLIToParent(cmd)
	}
	if err := cmd.Start(); err != nil {
		return func() {}, err
	}
	pid := 0
	if cmd.Process != nil {
		pid = cmd.Process.Pid
	}
	cleanup := sync.OnceFunc(func() {
		if pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
		}
	})
	return cleanup, nil
}
