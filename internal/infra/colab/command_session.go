package colab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/crypto/ssh"
)

// defaultOpenCommandSessionTimeout 防止调用方传入无截止或超长截止上下文时 client.NewSession() 在半开死链上长久阻塞。
var defaultOpenCommandSessionTimeout = 10 * time.Second

// defaultCommandAbortGrace 为上下文取消后等待远端会话退出收尾的有界宽限，超限则分离滞留会话避免半开死链永久卡死调用方。
var defaultCommandAbortGrace = 500 * time.Millisecond

// NewSession 没有上下文参数。使用无缓冲通道转移会话所有权，调用方取消后由
// 打开会话的协程回收迟到的通道，不能为了取消一条命令而关闭整条共享连接。
func openCommandSession(ctx context.Context, client *ssh.Client) (*ssh.Session, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	t := defaultOpenCommandSessionTimeout
	if t <= 0 {
		t = 10 * time.Second
	}
	waitCtx, cancel := context.WithTimeout(ctx, t)
	defer cancel()
	type result struct {
		session *ssh.Session
		err     error
	}
	opened := make(chan result)
	go func() {
		session, err := client.NewSession()
		select {
		case opened <- result{session, err}:
		case <-waitCtx.Done():
			if session != nil {
				_ = session.Close()
			}
		}
	}()
	select {
	case r := <-opened:
		if err := waitCtx.Err(); err != nil {
			if r.session != nil {
				_ = r.session.Close()
			}
			return nil, err
		}
		return r.session, r.err
	case <-waitCtx.Done():
		return nil, waitCtx.Err()
	}
}

// 写入器中断后不再消耗远端输出。统一经由 abortOnce 先发强杀信号再关闭本会话，
// 既避免发送端永远等待传输窗口，也防止与上下文取消并发时裸 Close 抢跑压掉 SIGKILL。保留最初的本地错误。
type commandOutput struct {
	dst      io.Writer
	abort    func()
	mu       sync.Mutex
	err      error
	detached bool
}

func (w *commandOutput) detach() {
	if w == nil {
		return
	}
	w.mu.Lock()
	w.detached = true
	w.mu.Unlock()
}

func (w *commandOutput) Write(data []byte) (int, error) {
	w.mu.Lock()
	if w.detached {
		w.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	w.mu.Unlock()
	n, err := w.dst.Write(data)
	if n != len(data) && err == nil {
		err = io.ErrShortWrite
	}
	if err != nil {
		w.mu.Lock()
		if w.err == nil {
			w.err = err
		}
		w.mu.Unlock()
		if w.abort != nil {
			w.abort()
		}
	}
	return n, err
}

func (w *commandOutput) loadErr() error {
	if w == nil {
		return nil
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.err
}

// 读取器中断后立即发送强杀信号并关闭本会话，阻止底层通道继续发送正常 EOF 导致远端落盘残缺数据，
// 同时保留最初的本地读取错误，不被远端退出状态覆盖。
type commandInput struct {
	src      io.Reader
	abort    func()
	mu       sync.Mutex
	err      error
	detached bool
}

func (r *commandInput) detach() {
	if r == nil {
		return
	}
	r.mu.Lock()
	r.detached = true
	r.mu.Unlock()
}

func (r *commandInput) Read(p []byte) (int, error) {
	r.mu.Lock()
	if r.detached {
		r.mu.Unlock()
		return 0, io.EOF
	}
	r.mu.Unlock()
	n, err := r.src.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		r.mu.Lock()
		if r.err == nil {
			r.err = err
		}
		r.mu.Unlock()
		if r.abort != nil {
			r.abort()
		}
		return 0, err
	}
	return n, err
}

func (r *commandInput) loadErr() error {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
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

// afterCommandSessionRun 仅供包内单测在 sess.Run 返回与输出拷贝之间注入确定性时序，生产路径恒为 nil。
var afterCommandSessionRun func()

func runCommandSession(ctx context.Context, tun *nodeTunnel, sess *ssh.Session, label, command string, stdin io.Reader, stdout io.Writer) (*ExecResult, error) {
	defer tun.adjustActiveChannels(-1)
	detached := false
	defer func() {
		if !detached {
			_ = sess.Close()
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// 统一经由 abortOnce 串行执行先发强杀信号再关闭会话，使输出写错、输入读错与上下文取消三条中止路径绝不抢跑压掉 SIGKILL。
	var abortOnce sync.Once
	abortSession := func() {
		abortOnce.Do(func() {
			_ = sess.Signal(ssh.SIGKILL)
			_ = sess.Close()
		})
	}
	var stdoutBuf *limitedOutputBuffer
	var stream *commandOutput
	if stdout != nil {
		stream = &commandOutput{dst: stdout, abort: abortSession}
		sess.Stdout = stream
	} else {
		stdoutBuf = newLimitedOutputBuffer(maxTunnelExecOutputBytes)
		sess.Stdout = stdoutBuf
	}
	stderrBuf := newLimitedOutputBuffer(maxTunnelExecOutputBytes)
	sess.Stderr = stderrBuf
	var inStream *commandInput
	command, stdin = launcherTransport(command, stdin)
	if stdin != nil {
		inStream = &commandInput{src: stdin, abort: abortSession}
		sess.Stdin = inStream
	}
	var killed atomic.Bool
	start := time.Now()
	runDone := make(chan error, 1)
	go func() {
		runDone <- sess.Run(command)
	}()

	var runErr error
	select {
	case runErr = <-runDone:
	case <-ctx.Done():
		killed.Store(true)
		go abortSession()
		grace := defaultCommandAbortGrace
		if grace <= 0 {
			grace = 500 * time.Millisecond
		}
		timer := time.NewTimer(grace)
		select {
		case runErr = <-runDone:
			timer.Stop()
		case <-timer.C:
			detached = true
			if stream != nil {
				stream.detach()
			}
			if inStream != nil {
				inStream.detach()
			}
			runErr = ctx.Err()
		}
	}
	if afterCommandSessionRun != nil {
		afterCommandSessionRun()
	}
	stdoutStr := ""
	if stdoutBuf != nil {
		stdoutStr = stdoutBuf.String()
	}
	result := &ExecResult{
		DurationMS: time.Since(start).Milliseconds(),
		Stdout:     stdoutStr,
		Stderr:     stderrBuf.String(),
	}
	// 优先保留本地输入读取与输出写入的原始错误，不能被关闭通道或远端退出状态覆盖。
	if inErr := inStream.loadErr(); inErr != nil {
		return nil, fmt.Errorf("%s输入读取失败: %w", label, inErr)
	}
	if outErr := stream.loadErr(); outErr != nil {
		return nil, fmt.Errorf("%s输出写入失败: %w", label, outErr)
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
