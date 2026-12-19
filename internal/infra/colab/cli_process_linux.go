//go:build linux

package colab

import (
	"os/exec"
	"runtime"
	"sync"
	"syscall"
)

var (
	linuxCLIStartMu sync.Mutex
	linuxCLIStartCh chan *exec.Cmd
	linuxCLIRespCh  chan error
)

// init 启动单条进程级常驻锁线程协程专门执行 cmd.Start()，且通信通道在包初始化期预先创建：
// 1）始终在任何 testing/synctest 气泡之外创建通道，杜绝跨气泡发送触发 runtime fatal error；
// 2）保留 Pdeathsig: SIGKILL 在父进程崩溃时回收子进程的护盾，同时杜绝 Go 调度器销毁普通工作线程误杀存活子进程。
func init() {
	linuxCLIStartCh = make(chan *exec.Cmd)
	linuxCLIRespCh = make(chan error)
	go func() {
		runtime.LockOSThread()
		for cmd := range linuxCLIStartCh {
			linuxCLIRespCh <- cmd.Start()
		}
	}()
}

// bindCLIToParent 为子进程建立独立进程组（Setpgid）并绑定父死强杀（Pdeathsig），
// 取消或超时时按负进程组号清杀整棵进程树，彻底回收 Python 派生的孙进程。
func bindCLIToParent(cmd *exec.Cmd) {
	if cmd == nil {
		return
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{
		Setpgid:   true,
		Pdeathsig: syscall.SIGKILL,
	}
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
	linuxCLIStartMu.Lock()
	linuxCLIStartCh <- cmd
	err := <-linuxCLIRespCh
	linuxCLIStartMu.Unlock()
	if err != nil {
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
