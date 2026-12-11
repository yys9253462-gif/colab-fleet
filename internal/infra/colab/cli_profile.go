package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/mail"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// CLIProfile runs the unmodified upstream CLI with the operator-selected binary and private home.
type CLIProfile struct {
	bin, home, webADC string
	directOnly        bool
	// proxyMu 保护 defaultProxy：同一 profile 会被 60 秒缓存共享给并发的多区域探测、扫描与释放调用。
	proxyMu      sync.RWMutex
	defaultProxy string
}

func (p *CLIProfile) currentDefaultProxy() string {
	p.proxyMu.RLock()
	defer p.proxyMu.RUnlock()
	return p.defaultProxy
}

func (p *CLIProfile) UsesWebADC() bool { return p.webADC != "" }

// SetDefaultProxy 配置原生命令行默认出口代理（当未传入单次多区域代理桥时生效）。
func (p *CLIProfile) SetDefaultProxy(proxyURL string) {
	if p == nil {
		return
	}
	clean := strings.TrimSpace(proxyURL)
	p.proxyMu.Lock()
	defer p.proxyMu.Unlock()
	if clean == "" {
		p.defaultProxy = ""
		return
	}
	if strings.ContainsAny(clean, "\r\n\x00 ") {
		return
	}
	lower := strings.ToLower(clean)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") ||
		strings.HasPrefix(lower, "socks5://") || strings.HasPrefix(lower, "socks5h://") {
		p.defaultProxy = clean
	}
}

type CLIIdentity struct {
	Email  string
	Scopes []string
}

// Name is empty for a cloud assignment without a session owned by this profile.
type CLIListedSession struct{ Name, Endpoint, Accelerator string }

func (s CLIListedSession) Assignment() ListedAssignment {
	return ListedAssignment{CLISessionName: s.Name, Endpoint: s.Endpoint, Accelerator: s.Accelerator}
}

func CLIAssignments(sessions []CLIListedSession) []ListedAssignment {
	assignments := make([]ListedAssignment, len(sessions))
	for i, session := range sessions {
		assignments[i] = session.Assignment()
	}
	return assignments
}

var (
	cliName            = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	cliPrunedSessions  = regexp.MustCompile(`^\[colab\] Pruned [1-9][0-9]* stale local session\(s\)\.$`)
	cliSessionLine     = regexp.MustCompile(`^\[([^\]]+)\]\s+([A-Za-z0-9][A-Za-z0-9_.-]{0,255})\s+\|\s+Hardware:\s*([^|]+?)\s+\|\s+Shape:\s*[^|]+\s+\|\s+Variant:\s*[^|]+$`)
	cliBalance         = regexp.MustCompile(`(?m)^Current balance:\s*([0-9]+(?:\.[0-9]+)?) compute units[ \t]*$`)
	cliRate            = regexp.MustCompile(`(?m)^Usage rate:\s*([0-9]+(?:\.[0-9]+)?)/hr[ \t]*$`)
	cliCount           = regexp.MustCompile(`(?m)^Active assignments:\s*(\d+)[ \t]*$`)
	cliAssignHTTPError = regexp.MustCompile(`(?m)^(?:colab_cli\.client\.)?ColabRequestError:\s+Failed to issue request (GET|POST)\s+https://colab\.research\.google\.com/tun/m/assign(?:\?[a-zA-Z0-9%_=&.\s+-]*)?:\s*(?i:(Too\s+Many\s+Requests|Unauthorized|Forbidden))(?:[ \t]*\(|[ \t]*\r?$)`)
	errCLIReply        = errors.New("官方 Colab CLI 未返回可核对的结果")
	errCLINotStarted   = errors.New("未能启动官方 Colab CLI 进程")
	errCLISessionReply = fmt.Errorf("%w：无法确认会话列表，请稍后重试", errCLIReply)
	errCLIWrongSession = errors.New("该 CLI 环境中的会话名称与目标云端实例不匹配")
)

func NewCLIProfile(bin, dir string) (*CLIProfile, error) {
	if bin == "" {
		var err error
		bin, err = exec.LookPath("colab")
		if err != nil {
			return nil, errors.New("未找到官方 Colab CLI 可执行文件")
		}
	}
	if !filepath.IsAbs(bin) || !filepath.IsAbs(dir) {
		return nil, errors.New("请指定官方 Colab CLI 和独立账号环境的绝对路径")
	}
	executable, err := os.Stat(bin)
	if err != nil || !executable.Mode().IsRegular() {
		return nil, errors.New("官方 Colab CLI 可执行文件不可用")
	}
	home, err := os.Lstat(dir)
	if err != nil || !home.IsDir() {
		return nil, errors.New("账号 CLI 环境目录不可用")
	}
	adc, err := cliWebADCPath(dir, home)
	if err != nil {
		return nil, err
	}
	return &CLIProfile{bin: filepath.Clean(bin), home: filepath.Clean(dir), webADC: adc}, nil
}

const (
	defaultCLIRequestTimeoutSec = 45
	minCLIRequestTimeoutSec     = 15
	maxCLIRequestTimeoutSec     = 180
)

// cliRequestTimeoutSeconds 读取官方 Colab CLI 单次请求超时秒数（默认 45 秒适配 G4 慢分配，支持 COLAB_NEXUS_CLI_REQUEST_TIMEOUT 覆盖）。
func cliRequestTimeoutSeconds() int {
	raw := strings.TrimSpace(os.Getenv("COLAB_NEXUS_CLI_REQUEST_TIMEOUT"))
	if raw == "" {
		return defaultCLIRequestTimeoutSec
	}
	v, err := strconv.Atoi(raw)
	if err != nil || v < minCLIRequestTimeoutSec || v > maxCLIRequestTimeoutSec {
		return defaultCLIRequestTimeoutSec
	}
	return v
}

func isCLIReadTimeout(lowerLine string) bool {
	if strings.Contains(lowerLine, "proxyerror") ||
		strings.Contains(lowerLine, "cannot connect to proxy") ||
		strings.Contains(lowerLine, "tunnel connection failed") ||
		strings.Contains(lowerLine, "proxy authentication required") ||
		strings.Contains(lowerLine, "connecttimeout") ||
		strings.Contains(lowerLine, "connect timed out") {
		return false
	}
	if strings.Contains(lowerLine, "allocation request for") && strings.Contains(lowerLine, "timed out") {
		return true
	}
	return strings.Contains(lowerLine, "readtimeout") || strings.Contains(lowerLine, "read timed out")
}

// extractCLIDiagSummary 从官方 CLI 的 stderr/stdout 提取最后一行最具诊断价值的脱敏错因摘要，杜绝黑盒吞错。
func extractCLIDiagSummary(stderrText, stdoutText string) string {
	combined := strings.ReplaceAll(stderrText+"\n"+stdoutText, "\r\n", "\n")
	lines := strings.Split(combined, "\n")
	var fallback string
	for i := len(lines) - 1; i >= 0; i-- {
		ln := strings.TrimSpace(lines[i])
		if ln == "" {
			continue
		}
		lower := strings.ToLower(ln)
		// 官方 CLI 的进度提示（如 "[colab] Creating session 'xxx'..."）不含失败原因，不能当作错误摘要。
		if strings.HasPrefix(lower, "[colab] creating session") || strings.HasPrefix(lower, "[colab] session ready") {
			continue
		}
		if fallback == "" {
			fallback = ln
		}
		if strings.Contains(lower, "error") ||
			strings.Contains(lower, "exception") ||
			strings.Contains(lower, "timed out") ||
			strings.Contains(lower, "tunnel") ||
			strings.Contains(lower, "[colab]") ||
			strings.Contains(lower, "refused") ||
			strings.Contains(lower, "reset") {
			return truncateCLIDiag(RedactSecrets(ln), 180)
		}
	}
	if fallback == "" {
		return "CLI 未输出错误原因（多为代理连接被中途断开或超时）"
	}
	return truncateCLIDiag(RedactSecrets(fallback), 180)
}

func truncateCLIDiag(s string, maxRunes int) string {
	clean := strings.Join(strings.Fields(strings.TrimSpace(s)), " ")
	if clean == "" {
		return ""
	}
	runes := []rune(clean)
	if len(runes) <= maxRunes {
		return clean
	}
	return string(runes[:maxRunes]) + "..."
}

func (p *CLIProfile) command(ctx context.Context, args ...string) *exec.Cmd {
	return p.commandWithEnv(ctx, nil, args...)
}

func (p *CLIProfile) commandWithEnv(ctx context.Context, extraEnv []string, args ...string) *exec.Cmd {
	options := []string{"--config", filepath.Join(p.home, "sessions.json")}
	if p.UsesWebADC() {
		options = append(options, "--auth", "adc", "--public-api")
	}
	return p.profileCommand(ctx, p.bin, append(options, args...), extraEnv)
}

func (p *CLIProfile) profileCommand(ctx context.Context, program string, args, extraEnv []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, program, args...)
	bindCLIToParent(cmd)
	cmd.Dir, cmd.WaitDelay = p.home, time.Second
	data := filepath.Join(p.home, ".local", "share")
	cmd.Env = []string{"HOME=" + p.home, "USERPROFILE=" + p.home,
		"XDG_CONFIG_HOME=" + filepath.Join(p.home, ".config"), "XDG_DATA_HOME=" + data,
		"XDG_CACHE_HOME=" + filepath.Join(p.home, ".cache"), "LOCALAPPDATA=" + data, "APPDATA=" + data,
		"COLAB_CLI_NO_BROWSER=1", "PYTHONUNBUFFERED=1", "PYTHONUTF8=1", "NO_COLOR=1",
		"COLAB_CLI_ASSIGN_RETRIES=0", "COLAB_CLI_RETRY_BACKOFF=0",
		fmt.Sprintf("COLAB_CLI_REQUEST_TIMEOUT=%d", cliRequestTimeoutSeconds()),
		"PYTHON_KEYRING_BACKEND=keyrings.alt.file.PlaintextKeyring"}
	if p.UsesWebADC() {
		cmd.Env = append(cmd.Env, "GOOGLE_APPLICATION_CREDENTIALS="+p.webADC)
	}
	for _, name := range []string{"PATH", "SYSTEMROOT", "WINDIR", "TMP", "TEMP", "TMPDIR", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE", "WEBSOCKET_CLIENT_CA_BUNDLE"} {
		if v, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+v)
		}
	}
	hasExplicitProxy := false
	for _, kv := range extraEnv {
		if strings.HasPrefix(strings.ToUpper(kv), "HTTPS_PROXY=") || strings.HasPrefix(strings.ToUpper(kv), "HTTP_PROXY=") {
			hasExplicitProxy = true
			break
		}
	}
	if p.directOnly {
		cmd.Env = append(cmd.Env, "NO_PROXY=*", "no_proxy=*")
	} else if !hasExplicitProxy {
		if dp := p.currentDefaultProxy(); dp != "" {
			cmd.Env = append(cmd.Env,
				"HTTP_PROXY="+dp,
				"HTTPS_PROXY="+dp,
				"ALL_PROXY="+dp,
				"http_proxy="+dp,
				"https_proxy="+dp,
				"all_proxy="+dp,
				"NO_PROXY=localhost,127.0.0.1,::1",
				"no_proxy=localhost,127.0.0.1,::1",
			)
		} else {
			for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
				if v, ok := os.LookupEnv(name); ok && strings.TrimSpace(v) != "" {
					cmd.Env = append(cmd.Env, name+"="+v)
				}
			}
		}
	}
	if len(extraEnv) > 0 {
		cmd.Env = append(cmd.Env, extraEnv...)
	}
	return cmd
}

// InteractiveWhoAmI attaches the operator's terminal to upstream. Nothing in this path parses or persists the exchange.
func (p *CLIProfile) InteractiveWhoAmI(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer) error {
	if p.UsesWebADC() {
		return errCLIWebCommand
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	cmd := p.command(ctx, "whoami")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdin, stdout, stderr
	return cmd.Run()
}

type cliOutput struct {
	strings.Builder
	overflow bool
}

func (o *cliOutput) Write(b []byte) (int, error) {
	limit := 256*1024 - o.Len()
	if len(b) > limit {
		o.overflow = true
	}
	o.Builder.Write(b[:min(limit, len(b))])
	return len(b), nil
}

func (p *CLIProfile) run(ctx context.Context, args ...string) (string, error) {
	return p.runWithEnv(ctx, nil, args...)
}

// 官方 0.8.1 的 new 将申请回执写入 stderr。stdout 可能包含更新检查和公告。
func cliAllocationReply(stderr string) error {
	for _, line := range strings.Split(stderr, "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "[colab] Backend returned HTTP 503 while allocating "):
			return ErrNoCapacity
		case strings.HasPrefix(line, "[colab] Backend returned HTTP 502 while allocating "):
			return &APIError{StatusCode: 502, Message: "上游网关返回 HTTP 502"}
		case strings.HasPrefix(line, "[colab] Backend returned HTTP 504 while allocating "):
			return &APIError{StatusCode: 504, Message: "上游网关返回 HTTP 504"}
		case strings.HasPrefix(line, "[colab] Allocation refused (precondition failed)."):
			return ErrTooManyAssignments
		case strings.HasPrefix(line, "[colab] Backend rejected accelerator '"):
			return ErrAcceleratorRejected
		}
	}
	// 401/403/429 由官方 CLI 以 ColabRequestError 抛出，必须核实方法、端点和原因。
	if match := cliAssignHTTPError.FindStringSubmatch(stderr); match != nil {
		code := http.StatusUnauthorized
		err := ErrAuth
		switch strings.ToLower(strings.Join(strings.Fields(match[2]), " ")) {
		case "too many requests":
			code, err = http.StatusTooManyRequests, ErrRateLimit
		case "forbidden":
			code = http.StatusForbidden
		}
		return &APIError{Method: match[1], StatusCode: code, Err: err, Message: err.Error()}
	}
	return nil
}

func (p *CLIProfile) runWithEnv(ctx context.Context, extraEnv []string, args ...string) (string, error) {
	outerTimeout := max(75*time.Second, time.Duration(cliRequestTimeoutSeconds()+30)*time.Second)
	check, cancel := context.WithTimeout(ctx, outerTimeout)
	defer cancel()
	cmd := p.commandWithEnv(check, extraEnv, args...)
	var out, diag cliOutput
	cmd.Stdout, cmd.Stderr = &out, &diag
	err := cmd.Run()
	allocating := len(args) > 0 && args[0] == "new"
	if err != nil && allocating {
		if reply := cliAllocationReply(diag.String()); reply != nil {
			return "", reply
		}
	}
	if err != nil && cmd.Process == nil {
		if check.Err() != nil {
			return "", fmt.Errorf("%w：%w", errCLINotStarted, check.Err())
		}
		return "", fmt.Errorf("%w：请检查安装路径和执行权限", errCLINotStarted)
	}
	if check.Err() != nil {
		return "", check.Err()
	}
	if err != nil {
		line := strings.ToLower(diag.String() + "\n" + out.String())
		viaProxy := len(extraEnv) > 0
		summary := extractCLIDiagSummary(diag.String(), out.String())
		wrapProxyErr := func() error {
			if summary != "" {
				return fmt.Errorf("%w：%s", ErrCLIProxyFailed, summary)
			}
			return ErrCLIProxyFailed
		}
		switch {
		case isCLIReadTimeout(line):
			timeoutErr := ErrCLIAllocationTimeout
			if len(args) == 0 || args[0] != "new" {
				timeoutErr = fmt.Errorf("官方 Colab CLI 请求超时：%w", context.DeadlineExceeded)
			}
			if summary != "" {
				return "", fmt.Errorf("%w：%s", timeoutErr, summary)
			}
			return "", timeoutErr
		case strings.Contains(line, "proxyerror"), strings.Contains(line, "cannot connect to proxy"),
			strings.Contains(line, "tunnel connection failed"), strings.Contains(line, "proxy authentication required"):
			return "", wrapProxyErr()
		case viaProxy && (strings.Contains(line, "remotedisconnected") ||
			strings.Contains(line, "connectionreseterror") ||
			strings.Contains(line, "connecttimeout") ||
			strings.Contains(line, "connect timed out") ||
			strings.Contains(line, "sslerror") ||
			strings.Contains(line, "eof occurred in violation") ||
			strings.Contains(line, "broken pipe") ||
			strings.Contains(line, "connection aborted") ||
			strings.Contains(line, "failed to establish a new connection")):
			return "", wrapProxyErr()
		case !allocating && (strings.Contains(line, "authorization code") || strings.Contains(line, "http 401") || strings.Contains(line, "http 403") || strings.Contains(line, "unauthorized") || strings.Contains(line, "forbidden")):
			return "", ErrAuth
		case !allocating && (strings.Contains(line, "http 502") || strings.Contains(line, "502 bad gateway")):
			return "", &APIError{StatusCode: 502, Message: "上游网关返回 HTTP 502"}
		case !allocating && (strings.Contains(line, "http 504") || strings.Contains(line, "504 gateway timeout")):
			return "", &APIError{StatusCode: 504, Message: "上游网关返回 HTTP 504"}
		case !allocating && (strings.Contains(line, "http 503") || strings.Contains(line, "503 service unavailable") || strings.Contains(line, "no capacity")):
			return "", ErrNoCapacity
		case !allocating && (strings.Contains(line, "http 429") || strings.Contains(line, "429 too many requests")):
			return "", ErrRateLimit
		case !allocating && (strings.Contains(line, "http 412") || strings.Contains(line, "precondition failed") || strings.Contains(line, "too many active sessions") || strings.Contains(line, "allocation refused")):
			return "", ErrTooManyAssignments
		case !allocating && (strings.Contains(line, "http 400") || strings.Contains(line, "400 bad request") || strings.Contains(line, "backend rejected accelerator") || strings.Contains(line, "not have quota or entitlement")):
			return "", ErrAcceleratorRejected
		default:
			if summary != "" {
				return "", fmt.Errorf("官方 Colab CLI 命令失败：%s", summary)
			}
			return "", errors.New("官方 Colab CLI 命令失败，请检查 CLI 环境和连接")
		}
	}
	if out.overflow {
		return "", errCLIReply
	}
	return strings.ReplaceAll(out.String(), "\r\n", "\n"), nil
}

func (p *CLIProfile) WhoAmI(ctx context.Context) (CLIIdentity, error) {
	unlock, err := p.lock(ctx)
	if err != nil {
		return CLIIdentity{}, err
	}
	defer unlock()
	return p.whoAmI(ctx)
}

func (p *CLIProfile) whoAmI(ctx context.Context) (CLIIdentity, error) {
	output, err := p.run(ctx, "whoami")
	if err != nil {
		return CLIIdentity{}, err
	}
	return parseCLIIdentity(output)
}

func parseCLIIdentity(output string) (CLIIdentity, error) {
	var result CLIIdentity
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		label, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(label, "email") {
			email := strings.TrimSpace(value)
			addr, err := mail.ParseAddress(email)
			if err != nil || addr.Address != email || result.Email != "" {
				return CLIIdentity{}, errCLIReply
			}
			result.Email = email
			continue
		}
		if ok && (strings.EqualFold(label, "scope") || strings.EqualFold(label, "scopes")) {
			line = value
		}
		for _, field := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
			if field == "openid" || strings.HasPrefix(field, "https://www.googleapis.com/auth/") {
				if !slices.Contains(result.Scopes, field) {
					result.Scopes = append(result.Scopes, field)
				}
			}
		}
	}
	if result.Email == "" {
		return CLIIdentity{}, errCLIReply
	}
	if !slices.Contains(result.Scopes, GoogleColabScope) || !slices.Contains(result.Scopes, "https://www.googleapis.com/auth/userinfo.email") {
		return CLIIdentity{}, ErrAuth
	}
	return result, nil
}

func (p *CLIProfile) Usage(ctx context.Context) (*CCUInfo, error) {
	if p.UsesWebADC() {
		// Upstream 0.8.1 usage still calls /tun/ccu-info under --public-api.
		return &CCUInfo{BalanceUnavailable: true}, nil
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.usage(ctx)
}

func (p *CLIProfile) usage(ctx context.Context) (*CCUInfo, error) {
	output, err := p.run(ctx, "usage")
	if err != nil {
		return nil, err
	}
	return parseCLIUsage(output)
}

func parseCLIUsage(output string) (*CCUInfo, error) {
	values := make([]string, 0, 3)
	for _, pattern := range []*regexp.Regexp{cliBalance, cliRate, cliCount} {
		matches := pattern.FindAllStringSubmatch(output, 2)
		if len(matches) != 1 {
			return nil, errCLIReply
		}
		values = append(values, matches[0][1])
	}
	balance, e1 := strconv.ParseFloat(values[0], 64)
	rate, e2 := strconv.ParseFloat(values[1], 64)
	count, e3 := strconv.Atoi(values[2])
	if e1 != nil || e2 != nil || e3 != nil {
		return nil, errCLIReply
	}
	return &CCUInfo{CurrentBalance: balance, ConsumptionRateHourly: rate, AssignmentsCount: count}, nil
}

// sessions may prune stale alias records, so serialize it with state-changing commands across workers.
func (p *CLIProfile) Sessions(ctx context.Context) ([]CLIListedSession, error) {
	unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.sessions(ctx)
}

func (p *CLIProfile) sessions(ctx context.Context) ([]CLIListedSession, error) {
	output, err := p.run(ctx, "sessions")
	if errors.Is(err, errCLIReply) {
		return nil, errCLISessionReply
	}
	if err != nil {
		return nil, err
	}
	return parseCLISessions(output)
}

// SessionCreatedAt 从官方 CLI 本地历史记录读取会话的真实创建时间（谷歌分配成功的时刻），用于 24 小时销卡倒计时。
func (p *CLIProfile) SessionCreatedAt(name string) (time.Time, bool) {
	if !cliName.MatchString(name) {
		return time.Time{}, false
	}
	raw, err := os.ReadFile(filepath.Join(p.home, ".config", "colab-cli", "history", name+".jsonl"))
	if err != nil {
		return time.Time{}, false
	}
	for _, line := range strings.Split(string(raw), "\n") {
		var ev struct {
			Timestamp string `json:"timestamp"`
			EventType string `json:"event_type"`
		}
		if json.Unmarshal([]byte(strings.TrimSpace(line)), &ev) != nil || ev.EventType != "session_created" {
			continue
		}
		if t, perr := time.Parse(time.RFC3339Nano, ev.Timestamp); perr == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// localSession 读取官方 CLI 本地会话状态文件中的指定会话（只读，不发起网络请求）。
func (p *CLIProfile) localSession(name string) (*CLIListedSession, bool) {
	raw, err := os.ReadFile(filepath.Join(p.home, "sessions.json"))
	if err != nil || len(raw) == 0 {
		return nil, false
	}
	var state map[string]struct {
		Name        string `json:"name"`
		Endpoint    string `json:"endpoint"`
		Accelerator string `json:"accelerator"`
	}
	if json.Unmarshal(raw, &state) != nil {
		return nil, false
	}
	entry, ok := state[name]
	endpoint := strings.TrimSpace(entry.Endpoint)
	if !ok || endpoint == "" || !cliEndpointValue.MatchString(endpoint) {
		return nil, false
	}
	return &CLIListedSession{Name: name, Endpoint: endpoint, Accelerator: strings.TrimSpace(entry.Accelerator)}, true
}

var cliEndpointValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{2,200}$`)

func parseCLISessions(output string) ([]CLIListedSession, error) {
	output = strings.TrimSpace(strings.ReplaceAll(output, "\r\n", "\n"))
	// 上游 0.8.1 的全局检查会在 sessions 的 stdout 前输出一段或两段公告。
	// 仅跳过以空行收尾、且每行都有官方前缀的完整公告；后续清单仍须逐行通过。
	for strings.HasPrefix(output, "[colab] A new version of Colab CLI is available: ") || strings.HasPrefix(output, "[colab] Notice: ") {
		block, rest, ok := strings.Cut(output, "\n\n")
		if !ok {
			return nil, errCLISessionReply
		}
		for line := range strings.SplitSeq(block, "\n") {
			if !strings.HasPrefix(line, "[colab] ") {
				return nil, errCLISessionReply
			}
		}
		output = strings.TrimLeft(rest, "\n")
	}
	// CLI 0.8.1 清理本地别名时在清单前输出这一行。清单本身仍须完整通过校验。
	if first, rest, ok := strings.Cut(output, "\n"); ok && cliPrunedSessions.MatchString(strings.TrimSuffix(first, "\r")) {
		output = rest
	}
	if output == "[colab] No active sessions found on server." {
		return []CLIListedSession{}, nil
	}
	rows := []CLIListedSession{}
	names, endpoints := map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		match := cliSessionLine.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil || endpoints[match[2]] {
			return nil, errCLISessionReply
		}
		name := match[1]
		if name == "?" {
			name = ""
		} else if names[name] {
			return nil, errCLISessionReply
		}
		names[name], endpoints[match[2]] = true, true
		rows = append(rows, CLIListedSession{name, match[2], strings.TrimSpace(match[3])})
	}
	return rows, nil
}

func (p *CLIProfile) Allocate(ctx context.Context, name, accelerator string, highMem bool) (*CLIListedSession, error) {
	return p.AllocateViaProxy(ctx, name, accelerator, highMem, nil)
}

func unconfirmedCLIAllocation(name string, attemptErr error, detail string) error {
	var gateway *APIError
	var cause string
	switch {
	case errors.As(attemptErr, &gateway):
		cause = fmt.Sprintf("上游网关返回 HTTP %d", gateway.StatusCode)
	case errors.Is(attemptErr, ErrCLIAllocationTimeout), errors.Is(attemptErr, context.DeadlineExceeded):
		cause = "等待分配回执超时"
	case errors.Is(attemptErr, ErrCLIProxyFailed):
		cause = "代理连接中断，未收到分配回执"
	case errors.Is(attemptErr, context.Canceled):
		cause = "等待分配回执时申请被取消"
	default:
		cause = "CLI 未返回可确认的分配回执"
	}
	return fmt.Errorf("%w；%s；%s，请核对本次 CLI 会话 %s", ErrRuntimeCleanupUnconfirmed, cause, detail, name)
}

func cliInventoryOutcome(err error) string {
	switch {
	case err == nil:
		return "云端清单暂未列出本次会话"
	case errors.Is(err, errCLISessionReply):
		return "未能识别云端会话清单格式"
	case errors.Is(err, context.DeadlineExceeded):
		return "查询云端会话清单超时"
	case errors.Is(err, ErrAuth):
		return "查询云端会话清单时认证失败"
	default:
		return "查询云端会话清单失败"
	}
}

func cliAllocationRejected(err error) bool {
	return errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrRateLimit) || errors.Is(err, ErrAuth) ||
		errors.Is(err, ErrAcceleratorRejected) || errors.Is(err, ErrTooManyAssignments)
}

// AllocateViaProxy 通过官方命令行申请显卡；当传入区域代理拨号函数 dialFn 时，自动拉起短命本机回环代理桥
// 将官方命令行流量经由代理池指定国家节点发出，支持同账号多国家真并发探测且严格按会话名核验防双扣费。
func (p *CLIProfile) AllocateViaProxy(ctx context.Context, name, accelerator string, highMem bool, dialFn DialContextFunc) (*CLIListedSession, error) {
	return p.AllocateViaProxyWithReceipt(ctx, name, accelerator, highMem, dialFn, nil)
}

// AllocateViaProxyWithReceipt 仅记录本次 new 的回执，清单、预检或代理诊断不能据此推定分配 HTTP 状态。
func (p *CLIProfile) AllocateViaProxyWithReceipt(ctx context.Context, name, accelerator string, highMem bool, dialFn DialContextFunc, receipt *AllocationReceipt) (*CLIListedSession, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if p.UsesWebADC() {
		return nil, errCLIWebCommand
	}
	if !cliName.MatchString(name) || !slices.Contains([]string{"T4", "L4", "G4", "A100", "H100"}, accelerator) {
		return nil, errors.New("Colab CLI 会话名或 GPU 型号无效")
	}

	// 无代理（纯本机直连）继续走原有严格串行分配逻辑，保持与历史行为 100% 一致。
	if dialFn == nil {
		unlock, err := p.lock(ctx)
		if err != nil {
			return nil, err
		}
		defer unlock()
		before, err := p.sessions(ctx)
		if err != nil {
			return nil, err
		}
		return p.allocateDirectLocked(ctx, name, accelerator, highMem, receipt, before)
	}

	// 多区域代理并发模式：为本路探测拉起独立本机回环临时代理桥，用完立即关闭。
	bridge, err := startCLIProxyBridge(dialFn)
	if err != nil {
		return nil, fmt.Errorf("%w：%s", ErrCLIProxyFailed, err.Error())
	}
	proxyURL := bridge.ProxyURL()
	proxyEnv := []string{
		"HTTP_PROXY=" + proxyURL,
		"HTTPS_PROXY=" + proxyURL,
		"ALL_PROXY=" + proxyURL,
		"http_proxy=" + proxyURL,
		"https_proxy=" + proxyURL,
		"all_proxy=" + proxyURL,
		"NO_PROXY=localhost,127.0.0.1,::1",
		"no_proxy=localhost,127.0.0.1,::1",
	}

	args := []string{"new", "-s", name, "--gpu", accelerator}
	if highMem {
		args = append(args, "--high-mem")
	}
	_, attemptErr := p.runWithEnv(ctx, proxyEnv, args...)
	receipt.observeCLI(attemptErr)
	// 先关闭并等待全部转发协程，确保判断涵盖本次 CLI 的所有连接。
	_ = bridge.Close()
	if errors.Is(attemptErr, errCLINotStarted) {
		return nil, attemptErr
	}
	if local, ok := p.localSession(name); ok {
		return local, nil
	}
	if cliAllocationRejected(attemptErr) {
		return nil, attemptErr
	}
	var gateway *APIError
	if dialErr := bridge.LastDialError(); dialErr != nil && attemptErr != nil && !errors.As(attemptErr, &gateway) {
		// 仅当本地代理桥确实录到拨号、懒握手或 403/407 故障时，才归类为代理故障并附真实底层错因。
		attemptErr = fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
		if !bridge.forwardedUpstream.Load() {
			// 本次代理桥从未连接上游，没有云端申请需要核对。
			return nil, attemptErr
		}
	}

	// 超时、代理中断或未知错误时，请求可能已在谷歌侧建出实例：持锁做一次远程核对，以便上层立刻补释防双扣费。
	reconcile, done := context.WithTimeout(context.WithoutCancel(ctx), 60*time.Second)
	defer done()
	unlock, lockErr := p.lock(reconcile)
	if lockErr == nil {
		defer unlock()
		after, listErr := p.sessions(reconcile)
		if listErr == nil {
			unattributed := false
			for _, s := range after {
				if s.Name == name {
					return &s, nil
				}
				if s.Name == "" {
					unattributed = true
				}
			}
			if unattributed {
				return nil, unconfirmedCLIAllocation(name, attemptErr, "云端存在无法归属的实例")
			}
		}
		return nil, unconfirmedCLIAllocation(name, attemptErr, cliInventoryOutcome(listErr))
	}
	return nil, unconfirmedCLIAllocation(name, attemptErr, "未能取得账号锁以查询会话清单")
}

// 调用方持有该账号的 CLI 文件锁，已有端点永远不能作为本次申请结果。
func (p *CLIProfile) allocateDirectLocked(ctx context.Context, name, accelerator string, highMem bool, receipt *AllocationReceipt, before []CLIListedSession) (*CLIListedSession, error) {
	known := map[string]bool{}
	for _, s := range before {
		if s.Name == name {
			return nil, fmt.Errorf("%w；会话 %s 已存在", ErrRuntimeCleanupUnconfirmed, name)
		}
		known[s.Endpoint] = true
	}
	args := []string{"new", "-s", name, "--gpu", accelerator}
	if highMem {
		args = append(args, "--high-mem")
	}
	_, attemptErr := p.run(ctx, args...)
	receipt.observeCLI(attemptErr)
	if errors.Is(attemptErr, errCLINotStarted) || cliAllocationRejected(attemptErr) {
		return nil, attemptErr
	}
	// A deadline during new does not prove the provider rejected the allocation.
	// Inspect the same profile once even when the request's caller disconnected.
	reconcile, done := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer done()
	after, err := p.sessions(reconcile)
	if err == nil {
		unattributed := false
		for _, s := range after {
			if s.Name == name && !known[s.Endpoint] {
				return &s, nil
			}
			if !known[s.Endpoint] {
				unattributed = true
			}
		}
		if unattributed {
			return nil, unconfirmedCLIAllocation(name, attemptErr, "云端存在无法归属的实例")
		}
	}
	return nil, unconfirmedCLIAllocation(name, attemptErr, cliInventoryOutcome(err))
}

func cliOwner(rows []CLIListedSession, name, endpoint string) (bool, error) {
	for _, row := range rows {
		if row.Endpoint == endpoint || row.Name == name {
			if row.Endpoint == endpoint && row.Name == name {
				return true, nil
			}
			return false, errCLIWrongSession
		}
	}
	return false, nil
}

func (p *CLIProfile) Stop(ctx context.Context, name, endpoint string) error {
	if p.UsesWebADC() {
		return errCLIWebCommand
	}
	if !cliName.MatchString(name) || endpoint == "" {
		return errCLIWrongSession
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()
	before, err := p.sessions(ctx)
	if err != nil {
		return err
	}
	found, err := cliOwner(before, name, endpoint)
	if err != nil {
		return err
	}
	if found {
		if _, err = p.run(ctx, "stop", "-s", name); err != nil {
			return err
		}
	}
	var prior map[string]bool
	for range 2 {
		after, err := p.sessions(ctx)
		if err != nil {
			return err
		}
		found, err = cliOwner(after, name, endpoint)
		if err != nil {
			return err
		}
		if found {
			return errors.New("官方 Colab CLI 仍列有目标实例，释放尚未确认")
		}
		usage, err := p.usage(ctx)
		if err != nil {
			return err
		}
		endpoints, err := LegacyInventoryEndpoints(usage, CLIAssignments(after))
		if err != nil {
			return err
		}
		if prior != nil && !maps.Equal(prior, endpoints) {
			return errors.New("官方 Colab CLI 两次实例清单不同，释放尚未确认")
		}
		prior = endpoints
	}
	return nil
}

func (p *CLIProfile) lock(ctx context.Context) (func(), error) {
	f, err := os.OpenFile(filepath.Join(p.home, ".nexus-operation.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, errors.New("无法锁定 Colab CLI 环境")
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		acquired, err := tryCLIFileLock(f)
		if err != nil {
			f.Close()
			return nil, errors.New("无法锁定 Colab CLI 环境")
		}
		if acquired {
			return func() { f.Close() }, nil
		}
		select {
		case <-ctx.Done():
			f.Close()
			return nil, ctx.Err()
		case <-ticker.C:
		}
	}
}
