//go:build windows

package colab

import (
	"os/exec"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// bindCLIToParent 在 Windows 上不设置 Unix 专属进程属性，由 startCLICmd 绑定至匿名 Job Object 管理整棵进程树。
func bindCLIToParent(_ *exec.Cmd) {}

func killCLIProcessTree(cmd *exec.Cmd) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}

// startCLICmd 启动子进程并绑定至配置 JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE 的 Windows Job Object，
// 确保取消、超时、Close 或父进程崩溃时操作系统自动回收子进程及其全部孙进程。
func startCLICmd(cmd *exec.Cmd) (func(), error) {
	if cmd == nil {
		return func() {}, nil
	}
	job, jobErr := windows.CreateJobObject(nil, nil)
	if jobErr == nil && job != 0 {
		info := windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION{}
		info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
		if _, err := windows.SetInformationJobObject(
			job,
			windows.JobObjectExtendedLimitInformation,
			uintptr(unsafe.Pointer(&info)),
			uint32(unsafe.Sizeof(info)),
		); err != nil {
			_ = windows.CloseHandle(job)
			job = 0
		}
	} else {
		job = 0
	}

	var mu sync.Mutex
	jobHandle := job
	terminateJob := func() {
		mu.Lock()
		h := jobHandle
		mu.Unlock()
		if h != 0 {
			_ = windows.TerminateJobObject(h, 1)
		}
	}
	closeJob := sync.OnceFunc(func() {
		mu.Lock()
		h := jobHandle
		jobHandle = 0
		mu.Unlock()
		if h != 0 {
			_ = windows.TerminateJobObject(h, 1)
			_ = windows.CloseHandle(h)
		}
	})

	prevCancel := cmd.Cancel
	cmd.Cancel = func() error {
		terminateJob()
		if prevCancel != nil {
			return prevCancel()
		}
		return killCLIProcessTree(cmd)
	}

	if err := cmd.Start(); err != nil {
		closeJob()
		return func() {}, err
	}

	if job != 0 && cmd.Process != nil && cmd.Process.Pid > 0 {
		hProc, err := windows.OpenProcess(windows.PROCESS_SET_QUOTA|windows.PROCESS_TERMINATE, false, uint32(cmd.Process.Pid))
		if err == nil {
			assignErr := windows.AssignProcessToJobObject(job, hProc)
			_ = windows.CloseHandle(hProc)
			if assignErr != nil {
				// 极少数受限嵌套 Job 环境无法挂入时平滑回退常规 Kill，不阻断正常命令运行。
				mu.Lock()
				h := jobHandle
				jobHandle = 0
				mu.Unlock()
				if h != 0 {
					_ = windows.CloseHandle(h)
				}
			}
		} else {
			mu.Lock()
			h := jobHandle
			jobHandle = 0
			mu.Unlock()
			if h != 0 {
				_ = windows.CloseHandle(h)
			}
		}
	}
	return closeJob, nil
}
