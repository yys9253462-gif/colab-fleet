package colab

import (
	"os/exec"
	"syscall"
)

// The command owns the profile only while its parent holds the operation lock.
func bindCLIToParent(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL}
}
