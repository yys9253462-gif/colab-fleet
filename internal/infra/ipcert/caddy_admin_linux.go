//go:build linux

package ipcert

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

// containerAdminDialer 在 Linux 上经独立 OS 线程切入容器网络命名空间直连容器内 127.0.0.1:2019，
// 无需在容器内执行任何命令，不依赖容器内存在 curl/wget/sh，兼容极简无壳镜像。
func containerAdminDialer(pid int) (func(context.Context, string, string) (net.Conn, error), bool, bool) {
	if pid <= 1 {
		return nil, false, false
	}
	nsPath := "/proc/" + strconv.Itoa(pid) + "/ns/net"
	targetInfo, err := os.Stat(nsPath)
	if err != nil {
		return nil, false, false
	}
	if selfInfo, err := os.Stat("/proc/self/ns/net"); err == nil && os.SameFile(selfInfo, targetInfo) {
		return nil, true, true
	}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != caddyAdminAddr {
			return nil, errors.New("仅允许连接容器回环 Caddy 管理端口")
		}
		return dialWithCancelGuard(ctx, func(dialCtx context.Context) (net.Conn, error) {
			runtime.LockOSThread()
			// 故意不解锁 OS 线程：协程退出后 Go 运行时自动回收该线程，确保主进程其他协程网络命名空间绝对隔离。
			f, err := openVerifiedNetNS(nsPath, targetInfo)
			if err != nil {
				return nil, err
			}
			err = unix.Setns(int(f.Fd()), unix.CLONE_NEWNET)
			_ = f.Close()
			if err != nil {
				return nil, fmt.Errorf("无法切入容器网络命名空间：%w", err)
			}
			d := &net.Dialer{Timeout: 2 * time.Second}
			return d.DialContext(dialCtx, "tcp4", caddyAdminAddr)
		})
	}
	return dial, false, true
}

// openVerifiedNetNS 打开网络命名空间并严格核验句柄与初始发现时为同一命名空间对象，
// 防止容器重启退出后操作系统复用同一进程号导致误切入其他容器或宿主机的网络命名空间。
func openVerifiedNetNS(nsPath string, expected os.FileInfo) (*os.File, error) {
	f, err := os.Open(nsPath)
	if err != nil {
		return nil, fmt.Errorf("无法打开容器网络命名空间：%w", err)
	}
	curInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("无法核验容器网络命名空间身份：%w", err)
	}
	if !os.SameFile(expected, curInfo) {
		_ = f.Close()
		return nil, errors.New("容器网络命名空间身份已变化（目标容器可能已重启或进程号已被复用），已中止切入")
	}
	return f, nil
}
