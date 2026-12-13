package ipcert

import (
	"context"
	"os"
	"os/exec"
	"syscall"
	"time"
)

// 仅允许宿主机 root 管理的标准套接字与内建命令客户端。无 Docker 时静默跳过。
func discoverContainerRoots(ctx context.Context, ip string) dockerPublication {
	var d dockerPublication
	info, err := os.Lstat("/run/docker.sock")
	if err != nil || info.Mode()&os.ModeSocket == 0 || info.Sys().(*syscall.Stat_t).Uid != 0 {
		return d
	}
	for _, bin := range []string{"/usr/bin/docker", "/usr/local/bin/docker"} {
		fi, err := os.Lstat(bin)
		if err != nil || !fi.Mode().IsRegular() || fi.Sys().(*syscall.Stat_t).Uid != 0 || fi.Mode().Perm()&0022 != 0 || fi.Mode().Perm()&0100 == 0 {
			continue
		}
		d.roots = d.discoverContainers(ctx, ip, func(ctx context.Context, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.Env = []string{"HOME=/proc/self", "PATH=/nonexistent", "LANG=C"}
			cmd.Dir = "/"
			cmd.WaitDelay = 250 * time.Millisecond
			var out dockerOutput
			cmd.Stdout = &out
			err := cmd.Run()
			return out, err
		}, func(root string) bool {
			if checkWebroot(root) != nil {
				return false
			}
			info, err := os.Lstat(root)
			const writeAndSearch = 2 | 1
			return err == nil && info.IsDir() && info.Mode().Perm()&0222 != 0 && syscall.Access(root, writeAndSearch) == nil
		})
		break
	}
	return d
}
