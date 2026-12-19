package colab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os/exec"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	// DefaultCLILoginStartTimeout 为等待官方命令行输出授权链接的默认最长耗时。
	DefaultCLILoginStartTimeout = 30 * time.Second
	// DefaultCLILoginCodeTimeout 为提交一次性授权码后等待官方命令行换证完成的默认最长耗时。
	DefaultCLILoginCodeTimeout = 45 * time.Second
	// DefaultCLILoginSessionTTL 为单个托管授权子进程在内存中的默认最长存活时间。
	DefaultCLILoginSessionTTL = 15 * time.Minute
)

var (
	cliLoginCloseGraceTimeout = 3 * time.Second
	cliLoginCloseKillTimeout  = 2 * time.Second
)

var (
	// ErrCLILoginSessionClosed 表示托管的官方命令行授权进程已结束或已失效。
	ErrCLILoginSessionClosed = errors.New("官方命令行授权会话已失效或已超时，请重新生成授权链接")
	// ErrCLILoginInvalidCode 表示用户提交的授权码格式不合法或被谷歌拒绝。
	ErrCLILoginInvalidCode = errors.New("授权码无效、已过期或与本次授权链接不匹配，请重新生成授权链接并再试一次")
	// ErrCLILoginNetwork 表示换证期间发生网络错误或等待上游超时。
	ErrCLILoginNetwork = errors.New("服务器连接谷歌换取令牌时网络异常，请稍后重新生成授权链接再试")

	officialCLIAuthURLRe = regexp.MustCompile(`https://accounts\.google\.com/o/oauth2/(?:v2/)?auth\?[^\s"'<>]+`)
)

type cliLoginWaitError struct{ cause error }

func (e cliLoginWaitError) Error() string {
	if e.cause == context.Canceled {
		return "本次授权换证已取消"
	}
	return "向谷歌换取登录凭据超时，请检查服务器网络后重新生成链接再试"
}

func (e cliLoginWaitError) Unwrap() error { return e.cause }

func (e cliLoginWaitError) Is(target error) bool {
	return e.cause == context.DeadlineExceeded && target == ErrCLILoginNetwork
}

// lockedCLIOutput 为并发安全的有界输出缓冲区，供托管子进程流式捕获标准输出与标准错误。
type lockedCLIOutput struct {
	mu         sync.Mutex
	buf        cliOutput
	afterWrite func()
}

func (o *lockedCLIOutput) Write(b []byte) (int, error) {
	o.mu.Lock()
	n, err := o.buf.Write(b)
	o.mu.Unlock()
	if o.afterWrite != nil {
		o.afterWrite()
	}
	return n, err
}

func (o *lockedCLIOutput) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.buf.String()
}

// ExtractOfficialCLIAuthURL 从完整的官方命令行输出中提取并白名单校验谷歌官方开放授权链接。
func ExtractOfficialCLIAuthURL(raw string) (string, bool) {
	return extractCompleteOfficialCLIAuthURL(raw, true)
}

// extractCompleteOfficialCLIAuthURL 仅在授权链接后已出现空白/引号等结束边界（或子进程已退出）时提取并校验链接，
// 防止管道分块写入在链接尚未完整送达时提前截断关键授权参数。
func extractCompleteOfficialCLIAuthURL(raw string, exited bool) (string, bool) {
	locs := officialCLIAuthURLRe.FindAllStringIndex(raw, -1)
	for _, loc := range locs {
		if !exited && loc[1] >= len(raw) {
			continue
		}
		cleaned := strings.TrimRight(raw[loc[0]:loc[1]], ".,;:!?)】）」》")
		if validated, ok := ValidateOfficialCLIAuthURL(cleaned); ok {
			return validated, true
		}
	}
	return "", false
}

func findOfficialCLIAuthURL(stderr, stdout *lockedCLIOutput, exited bool) (string, bool) {
	if link, ok := extractCompleteOfficialCLIAuthURL(stderr.String(), exited); ok {
		return link, true
	}
	return extractCompleteOfficialCLIAuthURL(stdout.String(), exited)
}

// ValidateOfficialCLIAuthURL 严格校验链接是否为谷歌官方授权页地址，防止非受信任外链注入。
func ValidateOfficialCLIAuthURL(raw string) (string, bool) {
	text := strings.TrimSpace(raw)
	if text == "" {
		return "", false
	}
	parsed, err := url.Parse(text)
	if err != nil {
		return "", false
	}
	if !strings.EqualFold(parsed.Scheme, "https") || !strings.EqualFold(parsed.Host, "accounts.google.com") {
		return "", false
	}
	if parsed.User != nil || parsed.Fragment != "" {
		return "", false
	}
	if parsed.Path != "/o/oauth2/auth" && parsed.Path != "/o/oauth2/v2/auth" {
		return "", false
	}
	q := parsed.Query()
	if q.Get("response_type") != "code" ||
		strings.TrimSpace(q.Get("client_id")) == "" ||
		strings.TrimSpace(q.Get("scope")) == "" ||
		strings.TrimSpace(q.Get("redirect_uri")) == "" {
		return "", false
	}
	redirect, err := url.Parse(strings.TrimSpace(q.Get("redirect_uri")))
	if err != nil || redirect.User != nil || redirect.Fragment != "" {
		return "", false
	}
	hostLower := strings.ToLower(redirect.Hostname())
	isLoopback := hostLower == "localhost" || hostLower == "127.0.0.1" || hostLower == "::1"
	if !strings.EqualFold(redirect.Scheme, "https") && !(strings.EqualFold(redirect.Scheme, "http") && isLoopback) {
		return "", false
	}
	for _, forbidden := range []string{"code", "state", "error", "access_token", "refresh_token", "id_token", "client_secret"} {
		if redirect.Query().Has(forbidden) {
			return "", false
		}
	}
	return parsed.String(), true
}

// ExtractCLIAuthCode 从用户输入中提取一次性授权码，兼容纯授权码或完整回调链接并拒绝控制字符。
func ExtractCLIAuthCode(rawInput string) (string, error) {
	text := strings.TrimSpace(rawInput)
	if text == "" {
		return "", errors.New("请先粘贴谷歌授权页面显示的一次性授权码")
	}
	if strings.HasPrefix(text, "http://") || strings.HasPrefix(text, "https://") ||
		strings.Contains(text, "code=") || strings.Contains(text, "error=") {
		target := text
		if !strings.Contains(target, "://") {
			target = "http://callback.local/?" + strings.TrimLeft(target, "?")
		}
		parsed, err := url.Parse(target)
		if err != nil {
			return "", errors.New("粘贴的回调链接格式无效，请改为直接粘贴一次性授权码")
		}
		q := parsed.Query()
		switch strings.TrimSpace(q.Get("error")) {
		case "access_denied":
			return "", errors.New("谷歌页面显示您已取消授权，请重新打开授权链接并点击允许")
		case "":
		default:
			return "", errors.New("谷歌页面返回了授权失败状态，请重新打开授权链接并重试")
		}
		code := strings.TrimSpace(q.Get("code"))
		if code == "" {
			return "", errors.New("回调链接中未找到授权码，请复制页面上显示的一次性授权码")
		}
		text = code
	}
	if len(text) > 2048 {
		return "", errors.New("授权码长度异常，请确认仅复制了谷歌页面给出的一次性授权码")
	}
	for _, r := range text {
		if r <= 0x20 || r == 0x7f {
			return "", errors.New("授权码包含空白或非法控制字符，请仅粘贴单行一次性授权码")
		}
	}
	return text, nil
}

// CLILoginSession 托管一个正在等待网页端输入一次性授权码的官方命令行子进程。
type CLILoginSession struct {
	cmd               *exec.Cmd
	killTree          func() error
	closeCmd          func()
	cancel            context.CancelFunc
	stdin             io.WriteCloser
	unlock            func()
	authURL           string
	alreadyAuthorized bool
	identity          CLIIdentity

	stdout   lockedCLIOutput
	stderr   lockedCLIOutput
	waitDone chan struct{}
	waitErr  error

	mu        sync.Mutex
	submitted bool
	closed    bool
	closeDone chan struct{}
}

// StartWebLogin 在隔离环境中以无终端管道方式启动官方命令行登录，捕获官方谷歌授权链接并保持进程存活等待提交授权码。
func (p *CLIProfile) StartWebLogin(ctx context.Context, sessionTTL time.Duration) (*CLILoginSession, error) {
	if p.UsesWebADC() {
		return nil, errCLIWebCommand
	}
	if sessionTTL <= 0 {
		sessionTTL = DefaultCLILoginSessionTTL
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}

	sessionCtx, cancel := context.WithTimeout(context.Background(), sessionTTL)
	cmd := p.command(sessionCtx, "whoami")
	if cmd.Err != nil {
		cmdErr := cmd.Err
		cmd.closeBridge()
		cancel()
		unlock()
		return nil, cmdErr
	}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		cmd.closeBridge()
		cancel()
		unlock()
		return nil, fmt.Errorf("建立官方命令行输入管道失败: %w", err)
	}
	session := &CLILoginSession{
		cmd:       cmd.Cmd,
		killTree:  cmd.killTree,
		closeCmd:  cmd.closeBridge,
		cancel:    cancel,
		stdin:     stdinPipe,
		unlock:    unlock,
		waitDone:  make(chan struct{}),
		closeDone: make(chan struct{}),
	}

	urlCh := make(chan string, 1)
	var urlOnce sync.Once
	scanOutput := func(exited bool) {
		if link, ok := findOfficialCLIAuthURL(&session.stderr, &session.stdout, exited); ok {
			urlOnce.Do(func() {
				urlCh <- link
			})
		}
	}

	session.stdout.afterWrite = func() { scanOutput(false) }
	session.stderr.afterWrite = func() { scanOutput(false) }
	cmd.Stdout, cmd.Stderr = &session.stdout, &session.stderr
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		cmd.closeBridge()
		cancel()
		unlock()
		return nil, fmt.Errorf("启动官方命令行登录进程失败: %w", err)
	}
	go func() {
		// 让 os/exec 在主进程退出后排空输出。助手继承写端时，已有 WaitDelay 会结束排空。
		defer cancel()
		err := cmd.Wait()
		if errors.Is(err, exec.ErrWaitDelay) && sessionCtx.Err() == nil {
			// 此错误表示主进程正常退出；成功身份仍须由下游从已缓存的完整回执解析。
			err = nil
		}
		session.waitErr = err
		scanOutput(true)
		close(session.waitDone)
	}()

	startWaitCtx, startWaitCancel := context.WithTimeout(ctx, DefaultCLILoginStartTimeout)
	defer startWaitCancel()

	select {
	case link := <-urlCh:
		session.authURL = link
		// 极短复检进程是否异常瞬退，若已退出且未能解析身份则返回明确失败。
		select {
		case <-session.waitDone:
			stdoutText := strings.ReplaceAll(session.stdout.String(), "\r\n", "\n")
			if session.waitErr == nil {
				if identity, parseErr := parseCLIIdentity(stdoutText); parseErr == nil {
					_ = session.Close()
					session.alreadyAuthorized = true
					session.identity = identity
					return session, nil
				}
			}
			diag := strings.TrimSpace(session.stderr.String() + "\n" + session.stdout.String())
			_ = session.Close()
			return nil, mapCLILoginStartError(diag)
		default:
			return session, nil
		}
	case <-session.waitDone:
		stdoutText := strings.ReplaceAll(session.stdout.String(), "\r\n", "\n")
		if session.waitErr == nil {
			if identity, parseErr := parseCLIIdentity(stdoutText); parseErr == nil {
				_ = session.Close()
				session.alreadyAuthorized = true
				session.identity = identity
				return session, nil
			}
		}
		diag := strings.TrimSpace(session.stderr.String() + "\n" + session.stdout.String())
		_ = session.Close()
		return nil, mapCLILoginStartError(diag)
	case <-startWaitCtx.Done():
		_ = session.Close()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, errors.New("等待官方命令行生成谷歌授权链接超时，请检查服务器网络与官方工具状态后重试")
	}
}

func mapCLILoginStartError(diag string) error {
	lower := strings.ToLower(diag)
	switch {
	case strings.Contains(lower, "timeout"),
		strings.Contains(lower, "timed out"),
		strings.Contains(lower, "connection"),
		strings.Contains(lower, "network"),
		strings.Contains(lower, "proxyerror"),
		strings.Contains(lower, "tunnel connection failed"):
		return errors.New("服务器连接谷歌生成授权链接失败，请检查服务器网络后重试")
	case (strings.Contains(lower, "http://") || strings.Contains(lower, "https://")) &&
		!strings.Contains(lower, "traceback (most recent call last)"):
		return errors.New("官方命令行返回的授权链接未通过谷歌官方域名校验，已安全拦截")
	default:
		return errors.New("官方命令行未能生成谷歌授权链接，请检查服务器上的官方工具配置后重试")
	}
}

// AuthURL 返回官方命令行生成的谷歌开放授权链接。
func (s *CLILoginSession) AuthURL() string {
	return s.authURL
}

// AlreadyAuthorized 报告该独立环境在启动时是否已完成登录且无需再次走授权页。
func (s *CLILoginSession) AlreadyAuthorized() (CLIIdentity, bool) {
	return s.identity, s.alreadyAuthorized
}

// Done 返回底层官方命令行子进程退出时关闭的信号通道。
func (s *CLILoginSession) Done() <-chan struct{} {
	return s.waitDone
}

// Alive 报告当前托管子进程是否仍在运行等待提交授权码。
func (s *CLILoginSession) Alive() bool {
	if s.alreadyAuthorized {
		return false
	}
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return false
	}
	select {
	case <-s.waitDone:
		return false
	default:
		return true
	}
}

// SubmitCode 将用户在网页中粘贴的一次性授权码写入正在等待的官方命令行标准输入并等待换证完成。
func (s *CLILoginSession) SubmitCode(ctx context.Context, rawInput string) (CLIIdentity, error) {
	if s.alreadyAuthorized {
		return s.identity, nil
	}
	code, err := ExtractCLIAuthCode(rawInput)
	if err != nil {
		return CLIIdentity{}, fmt.Errorf("%w：%s", ErrCLILoginInvalidCode, err.Error())
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return CLIIdentity{}, ErrCLILoginSessionClosed
	}
	if s.submitted {
		s.mu.Unlock()
		return CLIIdentity{}, errors.New("授权码正在提交换证中，请勿重复点击")
	}
	select {
	case <-s.waitDone:
		s.mu.Unlock()
		_ = s.Close()
		return CLIIdentity{}, ErrCLILoginSessionClosed
	default:
	}
	s.submitted = true
	stdin := s.stdin
	s.stdin = nil
	s.mu.Unlock()

	defer func() {
		_ = s.Close()
	}()

	if stdin == nil {
		return CLIIdentity{}, ErrCLILoginSessionClosed
	}
	// 两条输出流此前已有授权链接和输入提示。只用交码后的输出判断这次换证为何失败。
	stdoutStart, stderrStart := len(s.stdout.String()), len(s.stderr.String())
	if _, err := io.WriteString(stdin, code+"\n"); err != nil {
		_ = stdin.Close()
		return CLIIdentity{}, ErrCLILoginSessionClosed
	}
	_ = stdin.Close()

	waitCtx, cancel := context.WithTimeout(ctx, DefaultCLILoginCodeTimeout)
	defer cancel()

	select {
	case <-s.waitDone:
		stdoutText := s.stdout.String()
		if s.waitErr == nil {
			identity, parseErr := parseCLIIdentity(strings.ReplaceAll(stdoutText, "\r\n", "\n"))
			if parseErr != nil {
				return CLIIdentity{}, parseErr
			}
			return identity, nil
		}
		return CLIIdentity{}, mapCLILoginCodeError(s.stderr.String()[stderrStart:] + "\n" + stdoutText[stdoutStart:])
	case <-waitCtx.Done():
		return CLIIdentity{}, cliLoginWaitError{waitCtx.Err()}
	}
}

func mapCLILoginCodeError(diag string) error {
	lower := strings.ToLower(diag)
	switch {
	case strings.Contains(lower, "invalid_grant"),
		strings.Contains(lower, "invalid authorization code"),
		strings.Contains(lower, "malformed auth code"),
		strings.Contains(lower, "expired authorization code"):
		return ErrCLILoginInvalidCode
	// requests 的上游拒绝与代理 CONNECT 拒绝都可能含 403；代理未连通时尚未向上游交码。
	case strings.Contains(lower, "proxyerror"), strings.Contains(lower, "tunnel connection failed"):
		return ErrCLILoginNetwork
	case strings.Contains(lower, "access_denied"),
		strings.Contains(lower, "http 401"), strings.Contains(lower, "401 client error"), strings.Contains(lower, "401 unauthorized"),
		strings.Contains(lower, "http 403"), strings.Contains(lower, "403 client error"), strings.Contains(lower, "403 forbidden"):
		return ErrCLILoginInvalidCode
	case strings.Contains(lower, "timeout"),
		strings.Contains(lower, "timed out"),
		strings.Contains(lower, "connectionerror"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "connection reset"),
		strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "name or service not known"),
		strings.Contains(lower, "sslerror"),
		strings.Contains(lower, "tlsv1"),
		strings.Contains(lower, "cannot connect to proxy"):
		return ErrCLILoginNetwork
	case strings.Contains(lower, "invalid_request"),
		strings.Contains(lower, "unauthorized"),
		strings.Contains(lower, "forbidden"),
		strings.Contains(lower, "http 400"),
		strings.Contains(lower, "400 bad request"):
		return ErrCLILoginInvalidCode
	default:
		return errors.New("官方命令行换取登录凭据失败，请检查服务器上的官方工具配置后重新生成授权链接")
	}
}

// Close 幂等终止托管的官方命令行子进程并释放环境操作锁；
// 并发进入的调用方均阻塞等待首次 Close 完成回收；若强杀超时仍未退出，严禁提前释放操作锁，交由后台等子进程真正退出后再放锁。
func (s *CLILoginSession) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	if s.closeDone == nil {
		s.closeDone = make(chan struct{})
	}
	done := s.closeDone
	if s.closed {
		s.mu.Unlock()
		<-done
		return nil
	}
	s.closed = true
	stdin := s.stdin
	s.stdin = nil
	cancel := s.cancel
	killTree := s.killTree
	closeCmd := s.closeCmd
	s.closeCmd = nil
	unlock := s.unlock
	s.unlock = nil
	s.mu.Unlock()

	defer close(done)

	if stdin != nil {
		_ = stdin.Close()
	}
	if cancel != nil {
		cancel()
	}
	exited := true
	if s.waitDone != nil {
		exited = false
		grace := cliLoginCloseGraceTimeout
		if grace <= 0 {
			grace = 3 * time.Second
		}
		killWait := cliLoginCloseKillTimeout
		if killWait <= 0 {
			killWait = 2 * time.Second
		}
		select {
		case <-s.waitDone:
			exited = true
		case <-time.After(grace):
			if killTree != nil {
				_ = killTree()
			} else if s.cmd != nil && s.cmd.Process != nil {
				_ = s.cmd.Process.Kill()
			}
			select {
			case <-s.waitDone:
				exited = true
			case <-time.After(killWait):
			}
		}
	}
	releaseAll := func() {
		if closeCmd != nil {
			closeCmd()
		}
		if unlock != nil {
			unlock()
		}
	}
	if exited {
		releaseAll()
		return nil
	}
	// 子进程尚未真正退出：保持环境操作锁直至 waitDone 关闭再释放，杜绝并发进入写坏同一账号目录。
	go func() {
		<-s.waitDone
		releaseAll()
	}()
	return nil
}
