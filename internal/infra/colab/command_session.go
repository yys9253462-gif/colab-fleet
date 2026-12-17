package colab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// NewSession 没有上下文参数。使用无缓冲通道转移会话所有权，调用方取消后由
// 打开会话的协程回收迟到的通道，不能为了取消一条命令而关闭整条共享连接。
func openCommandSession(ctx context.Context, client *ssh.Client) (*ssh.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if ctx.Done() == nil {
		return client.NewSession()
	}
	type result struct {
		session *ssh.Session
		err     error
	}
	opened := make(chan result)
	go func() {
		session, err := client.NewSession()
		select {
		case opened <- result{session, err}:
		case <-ctx.Done():
			if session != nil {
				_ = session.Close()
			}
		}
	}()
	select {
	case r := <-opened:
		if err := ctx.Err(); err != nil {
			if r.session != nil {
				_ = r.session.Close()
			}
			return nil, err
		}
		return r.session, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// 写入器中断后不再消耗远端输出。若不及时关闭本会话，发送端可能永远在等
// 传输窗口，Session.Wait 也就无法收到退出状态。保留最初的本地错误。
type commandOutput struct {
	dst     io.Writer
	session *ssh.Session
	err     error
}

func (w *commandOutput) Write(data []byte) (int, error) {
	n, err := w.dst.Write(data)
	if n != len(data) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.err = err
		_ = w.session.Close()
	}
	return n, err
}

type tunnelOpener func(rebuild bool) (*nodeTunnel, error)

// 节点锁只覆盖连接选择与会话建立，不覆盖远端命令和文件传输。
func (m *TunnelManager) acquireCommandSession(ctx context.Context, nodeID, host string, open tunnelOpener) (*nodeTunnel, *ssh.Session, error) {
	unlock, err := m.acquireNodeLockContext(ctx, nodeID)
	if err != nil {
		return nil, nil, err
	}
	defer unlock()
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		tun, err := open(attempt != 0)
		if err != nil {
			return nil, nil, err
		}
		session, err := openCommandSession(ctx, tun.sshClient)
		if err == nil {
			tun.adjustActiveChannels(1)
			return tun, session, nil
		}
		if ctx.Err() != nil {
			return nil, nil, ctx.Err()
		}
		var refused *ssh.OpenChannelError
		if errors.As(err, &refused) {
			return nil, nil, fmt.Errorf("远端拒绝新建会话通道（可能已达并发会话上限，请稍后重试）: %w", err)
		}
		if attempt != 0 {
			return nil, nil, fmt.Errorf("在%s上打开会话失败: %w", host, err)
		}
	}
}

// OpenSSH 通常用登录 shell -c 执行命令。4 KiB 页的 Linux 上单个参数
// 最多 128 KiB（含结尾 NUL）。为长启动脚本预留余量，文件上传和普通命令不变。
// Bash 在读到整个命令组的结束标记后才开始执行；断流时不能先运行前半段的
// 端口清理。组内默认输入来自空设备，防止子命令意外读走后面的脚本内容。
func launcherTransport(command string, stdin io.Reader) (string, io.Reader) {
	const inlineLimit = 96 << 10
	if stdin != nil || len(command) < inlineLimit ||
		(!strings.HasPrefix(command, "#!/usr/bin/env bash\n") && !strings.HasPrefix(command, "#!/bin/bash\n")) ||
		strings.IndexByte(command, 0) >= 0 {
		return command, stdin
	}
	return "exec bash -s", io.MultiReader(strings.NewReader("{\n"), strings.NewReader(command), strings.NewReader("\n} </dev/null\n"))
}

func runCommandSession(ctx context.Context, tun *nodeTunnel, sess *ssh.Session, label, command string, stdin io.Reader, stdout io.Writer) (*ExecResult, error) {
	defer tun.adjustActiveChannels(-1)
	defer sess.Close()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stdoutBuf := newLimitedOutputBuffer(maxTunnelExecOutputBytes)
	stderrBuf := newLimitedOutputBuffer(maxTunnelExecOutputBytes)
	sess.Stdout = stdoutBuf
	stream := &commandOutput{dst: stdout, session: sess}
	if stdout != nil {
		sess.Stdout = stream
	}
	sess.Stderr = stderrBuf
	command, sess.Stdin = launcherTransport(command, stdin)
	var killed atomic.Bool
	stop := context.AfterFunc(ctx, func() {
		killed.Store(true)
		_ = sess.Signal(ssh.SIGKILL)
		_ = sess.Close()
	})
	defer stop()

	start := time.Now()
	runErr := sess.Run(command)
	result := &ExecResult{
		DurationMS: time.Since(start).Milliseconds(),
		Stdout:     stdoutBuf.String(),
		Stderr:     stderrBuf.String(),
	}
	// Run 已等待标准输出复制结束，关闭通道产生的退出错误不能覆盖写入错误。
	if stream.err != nil {
		return nil, fmt.Errorf("%s输出写入失败: %w", label, stream.err)
	}
	if runErr != nil {
		var exitErr *ssh.ExitError
		switch {
		// 本地已强杀时远端可能先回传 137 等退出码，仍按超时或取消上报，不能当作远端进程自行退出。
		case killed.Load() && ctx.Err() != nil:
			result.ExitCode = -1
			return result, fmt.Errorf("%s执行超时或已取消: %w", label, ctx.Err())
		case errors.As(runErr, &exitErr):
			result.ExitCode = exitErr.ExitStatus()
		case ctx.Err() != nil:
			result.ExitCode = -1
			return result, fmt.Errorf("%s执行超时或已取消: %w", label, ctx.Err())
		default:
			return nil, fmt.Errorf("%s执行失败: %w", label, runErr)
		}
	}
	return result, nil
}
