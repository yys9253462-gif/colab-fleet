package colab

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"
	"os/exec"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
)

var driveAuthURLRe = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/(?:v2/)?auth\?[^\s"'<>]+`)
var driveDiagnosticURL = regexp.MustCompile(`https?://[^\s"'<>]+`)

var ErrDriveMountPending = errors.New("挂载仍在进行，请稍后再点「我已授权」查看结果")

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

// extractCompleteDriveAuthURL 仅在授权链接后已出现空白/引号结束边界（或子进程已退出）时提取链接，
// 并剥离常见外围包裹标点，防止分块写入或 stderr 插花造成链接截断。
func extractCompleteDriveAuthURL(text string, exited bool) (string, bool) {
	loc := driveAuthURLRe.FindStringIndex(text)
	if loc == nil {
		return "", false
	}
	if !exited && loc[1] >= len(text) {
		return "", false
	}
	u := strings.TrimRight(text[loc[0]:loc[1]], ").,]>};")
	if u == "" {
		return "", false
	}
	return u, true
}

func findDriveAuthURL(stdout, stderr *syncBuffer, exited bool) (string, bool) {
	if u, ok := extractCompleteDriveAuthURL(stdout.String(), exited); ok {
		return u, true
	}
	return extractCompleteDriveAuthURL(stderr.String(), exited)
}

func validateDriveAuthURL(u string) bool {
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	return strings.EqualFold(parsed.Scheme, "https") &&
		strings.EqualFold(parsed.Host, "accounts.google.com") &&
		parsed.User == nil &&
		(parsed.Path == "/o/oauth2/auth" || parsed.Path == "/o/oauth2/v2/auth") &&
		parsed.Fragment == "" &&
		len(parsed.Query()) > 0
}

// DriveMount 一次进行中的 `colab drivemount`：官方 CLI 打印谷歌授权链接后等待回车。
type DriveMount struct {
	AuthURL string
	stdin   io.WriteCloser
	stdout  *syncBuffer
	stderr  *syncBuffer
	done    chan struct{}
	waitErr error
	confirm sync.Once
	sendErr error
	cancel  context.CancelFunc
	Started time.Time
}

// StartDriveMount 在指定会话上启动挂载；若无需授权直接挂载成功，返回的 AuthURL 为空且已结束。
func (p *CLIProfile) StartDriveMount(session, mountPath string) (*DriveMount, error) {
	return p.StartDriveMountContext(context.Background(), session, mountPath)
}

// StartDriveMountContext 由服务生命周期管理交互进程；单个网页请求离开不会中断其他等待者。
func (p *CLIProfile) StartDriveMountContext(owner context.Context, session, mountPath string) (*DriveMount, error) {
	if p == nil || p.UsesWebADC() {
		return nil, errCLIWebCommand
	}
	if !cliName.MatchString(session) || !path.IsAbs(mountPath) || path.Clean(mountPath) != mountPath || strings.ContainsAny(mountPath, "\r\n\x00") {
		return nil, errors.New("云盘挂载参数无效")
	}
	// 若本机启用原生凭据通道，拉起官方 Python drivemount 子进程前先原子预刷临近过期的访问令牌，
	// 降低子进程在交互挂载期间非原子截断覆写 keyring_pass.cfg 的竞态窗口。
	if p.nativeTransportEnabled() {
		warmCtx, warmCancel := context.WithTimeout(owner, 5*time.Second)
		_, _ = p.nativeAccessToken(warmCtx, nil, false)
		warmCancel()
	}
	ctx, cancel := context.WithTimeout(owner, 15*time.Minute)
	cmd := p.command(ctx, "drivemount", "-s", session, mountPath)
	if cmd.Err != nil {
		cancel()
		cmd.closeBridge()
		return nil, cmd.Err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		cancel()
		cmd.closeBridge()
		return nil, err
	}
	stdout, stderr := &syncBuffer{}, &syncBuffer{}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		cancel()
		return nil, err
	}
	m := &DriveMount{stdin: stdin, stdout: stdout, stderr: stderr, done: make(chan struct{}), cancel: cancel, Started: time.Now()}
	go func() {
		defer cancel()
		err := cmd.Wait()
		if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
			// 主进程已正常零退出，仅因派生助手持有继承管道触发 WaitDelay 排空结束，不得误判为挂载失败。
			err = nil
		}
		m.waitErr = err
		close(m.done)
	}()
	deadline := time.NewTimer(90 * time.Second)
	defer deadline.Stop()
	tick := time.NewTicker(300 * time.Millisecond)
	defer tick.Stop()
	for {
		if u, ok := findDriveAuthURL(stdout, stderr, false); ok {
			if !validateDriveAuthURL(u) {
				m.Close()
				<-m.done
				return nil, errors.New("官方命令行返回了无效的云盘授权链接")
			}
			m.AuthURL = u
			return m, nil
		}
		select {
		case <-m.done:
			if owner.Err() != nil {
				return nil, owner.Err()
			}
			if err := m.result(); err != nil {
				return nil, err
			}
			if u, ok := findDriveAuthURL(stdout, stderr, true); ok {
				if !validateDriveAuthURL(u) {
					return nil, errors.New("官方命令行返回了无效的云盘授权链接")
				}
				m.AuthURL = u
			}
			return m, nil
		case <-deadline.C:
			m.Close()
			<-m.done
			return nil, errors.New("等待谷歌授权链接超时：" + m.diagnostic())
		case <-tick.C:
		}
	}
}

func (m *DriveMount) Done() <-chan struct{} { return m.done }

func (m *DriveMount) diagnostic() string {
	var parts []string
	if s := strings.TrimSpace(m.stdout.String()); s != "" {
		parts = append(parts, s)
	}
	if s := strings.TrimSpace(m.stderr.String()); s != "" {
		parts = append(parts, s)
	}
	clean := driveDiagnosticURL.ReplaceAllString(strings.Join(parts, "\n"), "[已隐藏授权链接]")
	return truncateCLIDiag(RedactSecrets(lastLines(clean, 4)), 300)
}

// result 在 done 关闭后读取，以便每位等待者都收到同一个结果。
func (m *DriveMount) result() error {
	if m.waitErr != nil {
		return errors.New("挂载谷歌云盘失败：" + m.diagnostic())
	}
	return nil
}

// Finished 表示 CLI 已经退出，其授权链接也已失效。
func (m *DriveMount) Finished() bool {
	select {
	case <-m.done:
		return true
	default:
		return false
	}
}

// Continue 用户在浏览器授权后，向 CLI 发送回车并等待挂载结束。
func (m *DriveMount) Continue(wait time.Duration) error {
	return m.ContinueContext(context.Background(), wait)
}

func (m *DriveMount) ContinueContext(ctx context.Context, wait time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.Finished() {
		return m.result()
	}
	m.confirm.Do(func() { _, m.sendErr = io.WriteString(m.stdin, "\n") })
	if m.sendErr != nil {
		return errors.New("挂载进程已结束，请重新开始授权")
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-m.done:
		return m.result()
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return ErrDriveMountPending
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
