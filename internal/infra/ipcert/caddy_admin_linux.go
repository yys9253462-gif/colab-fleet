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
		type result struct {
			conn net.Conn
			err  error
		}
		ch := make(chan result, 1)
		go func() {
			runtime.LockOSThread()
			// 故意不解锁 OS 线程：协程退出后 Go 运行时自动回收该线程，确保主进程其他协程网络命名空间绝对隔离。
			f, err := os.Open(nsPath)
			if err != nil {
				ch <- result{err: fmt.Errorf("无法打开容器网络命名空间：%w", err)}
				return
			}
			err = unix.Setns(int(f.Fd()), unix.CLONE_NEWNET)
			_ = f.Close()
			if err != nil {
				ch <- result{err: fmt.Errorf("无法切入容器网络命名空间：%w", err)}
				return
			}
			d := &net.Dialer{Timeout: 2 * time.Second}
			conn, err := d.DialContext(ctx, "tcp4", caddyAdminAddr)
			ch <- result{conn: conn, err: err}
		}()
		select {
		case res := <-ch:
			return res.conn, res.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return dial, false, true
}
