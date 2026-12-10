//go:build !linux

package colab

import "os/exec"

func bindCLIToParent(_ *exec.Cmd) {}
