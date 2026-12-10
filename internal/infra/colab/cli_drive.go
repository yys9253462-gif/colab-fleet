package colab

import (
	"bytes"
	"context"
	"errors"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
)

var driveAuthURLRe = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/[^\s"']+`)

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() > 256<<10 {
		return len(p), nil
	}
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// DriveMount 一次进行中的 `colab drivemount`：官方 CLI 打印谷歌授权链接后等待回车。
type DriveMount struct {
	AuthURL string
	stdin   io.WriteCloser
	out     *syncBuffer
	done    chan error
	cancel  context.CancelFunc
	Started time.Time
}

// StartDriveMount 在指定会话上启动挂载；若无需授权直接挂载成功，返回的 AuthURL 为空且已结束。
func (p *CLIProfile) StartDriveMount(session, mountPath string) (*DriveMount, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	cmd := p.command(ctx, "drivemount", "-s", session, mountPath)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		return nil, err
	}
	out := &syncBuffer{}
	cmd.Stdout, cmd.Stderr = out, out
	if err := cmd.Start(); err != nil {
		cancel()
		return nil, err
	}
	m := &DriveMount{stdin: stdin, out: out, done: make(chan error, 1), cancel: cancel, Started: time.Now()}
	go func() { m.done <- cmd.Wait(); close(m.done) }()
	deadline := time.After(90 * time.Second)
	for {
		if u := driveAuthURLRe.FindString(out.String()); u != "" {
			m.AuthURL = u
			return m, nil
		}
		select {
		case err := <-m.done:
			cancel()
			if err != nil {
				return nil, errors.New("挂载谷歌云盘失败：" + truncateCLIDiag(strings.TrimSpace(out.String()), 300))
			}
			return m, nil
		case <-deadline:
			m.Close()
			return nil, errors.New("等待谷歌授权链接超时：" + truncateCLIDiag(strings.TrimSpace(out.String()), 300))
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// Continue 用户在浏览器授权后，向 CLI 发送回车并等待挂载结束。
func (m *DriveMount) Continue(wait time.Duration) error {
	if _, err := io.WriteString(m.stdin, "\n"); err != nil {
		return errors.New("挂载进程已结束，请重新开始授权")
	}
	select {
	case err := <-m.done:
		m.cancel()
		if err != nil {
			return errors.New("挂载谷歌云盘失败：" + truncateCLIDiag(lastLines(m.out.String(), 4), 300))
		}
		return nil
	case <-time.After(wait):
		return errors.New("挂载仍在进行，请稍后刷新状态")
	}
}

// Close 结束挂载进程。
func (m *DriveMount) Close() {
	_ = m.stdin.Close()
	m.cancel()
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}
