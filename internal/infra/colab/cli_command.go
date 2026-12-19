package colab

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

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

// CLI 的短命代理桥与跨平台进程树句柄随子进程退出同步回收；即使启动失败也不依赖调用方取消。
type cliCommand struct {
	*exec.Cmd
	finish      func()
	cleanupTree func()
	viaProxy    bool
	bridge      *cliProxyBridge
}

func (c *cliCommand) closeBridge() {
	if c.cleanupTree != nil {
		c.cleanupTree()
	}
	if c.finish != nil {
		c.finish()
	}
}
func (c *cliCommand) killTree() error {
	if c == nil {
		return nil
	}
	if c.Cmd != nil && c.Cmd.Cancel != nil {
		return c.Cmd.Cancel()
	}
	return killCLIProcessTree(c.Cmd)
}
func (c *cliCommand) Run() error {
	if err := c.Start(); err != nil {
		return err
	}
	return c.Wait()
}
func (c *cliCommand) Start() error {
	cleanup, err := startCLICmd(c.Cmd)
	if err != nil {
		c.closeBridge()
		return err
	}
	c.cleanupTree = cleanup
	return nil
}
func (c *cliCommand) Wait() error { defer c.closeBridge(); return c.Cmd.Wait() }

func (p *CLIProfile) command(ctx context.Context, args ...string) *cliCommand {
	return p.commandWithEnv(ctx, nil, args...)
}

func (p *CLIProfile) commandWithEnv(ctx context.Context, extraEnv []string, args ...string) *cliCommand {
	options := []string{"--config", filepath.Join(p.home, "sessions.json")}
	if p.UsesWebADC() {
		options = append(options, "--auth", "adc", "--public-api")
	}
	return p.profileCommand(ctx, p.bin, append(options, args...), extraEnv)
}

func (p *CLIProfile) profileCommand(ctx context.Context, program string, args, extraEnv []string) *cliCommand {
	cmd := &cliCommand{Cmd: exec.CommandContext(ctx, program, args...)}
	bindCLIToParent(cmd.Cmd)
	cmd.Dir, cmd.WaitDelay = p.home, time.Second
	data := filepath.Join(p.home, ".local", "share")
	cmd.Env = []string{"HOME=" + p.home, "USERPROFILE=" + p.home,
		"XDG_CONFIG_HOME=" + filepath.Join(p.home, ".config"), "XDG_DATA_HOME=" + data,
		"XDG_CACHE_HOME=" + filepath.Join(p.home, ".cache"), "LOCALAPPDATA=" + data, "APPDATA=" + data,
		"COLAB_CLI_NO_BROWSER=1", "PYTHONUNBUFFERED=1", "PYTHONUTF8=1", "PYTHONNOUSERSITE=1", "PYTHONSAFEPATH=1", "NO_COLOR=1",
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
	hasBypassAllProxy := false
	for _, kv := range extraEnv {
		key, val, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		upperKey := strings.ToUpper(strings.TrimSpace(key))
		cleanVal := strings.TrimSpace(val)
		if (upperKey == "HTTPS_PROXY" || upperKey == "HTTP_PROXY" || upperKey == "ALL_PROXY") && cleanVal != "" {
			hasExplicitProxy = true
			break
		}
		if upperKey == "NO_PROXY" && cleanVal == "*" {
			hasBypassAllProxy = true
		}
	}
	if p.directOnly || (hasBypassAllProxy && !hasExplicitProxy) {
		cmd.Env = append(cmd.Env, "NO_PROXY=*", "no_proxy=*")
	} else if hasExplicitProxy {
		cmd.viaProxy = true
	} else {
		p.proxyMu.RLock()
		dp, configErr := p.defaultProxy, p.defaultProxyErr
		p.proxyMu.RUnlock()
		if configErr != nil {
			cmd.Err = configErr
			return cmd
		}
		if dp != "" {
			resolved, bridge, err := prepareCLIOutboundProxy(ctx, dp)
			if err != nil {
				cmd.Err = err
				return cmd
			}
			cmd.viaProxy = true
			if bridge != nil {
				if ctx.Done() == nil {
					_ = bridge.Close()
					cmd.Err = errors.New("代理桥需要可取消的命令上下文")
					return cmd
				}
				cmd.bridge = bridge
				closeProxy := sync.OnceFunc(func() { _ = bridge.Close() })
				stop := context.AfterFunc(ctx, closeProxy)
				cmd.finish = func() { stop(); closeProxy() }
			}
			cmd.Env = append(cmd.Env, buildCLIProxyOverrideEnv(resolved)...)
		} else {
			for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"} {
				if v, ok := os.LookupEnv(name); ok && strings.TrimSpace(v) != "" {
					cmd.Env = append(cmd.Env, name+"="+v)
					if upper := strings.ToUpper(name); upper == "HTTP_PROXY" || upper == "HTTPS_PROXY" || upper == "ALL_PROXY" {
						cmd.viaProxy = true
					}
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
	child, stop := context.WithCancel(ctx)
	defer stop()
	cmd := p.command(child, "whoami")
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
	if cmd.Err != nil {
		cmd.closeBridge()
		return "", cmd.Err
	}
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
		viaProxy := cmd.viaProxy
		summary := extractCLIDiagSummary(diag.String(), out.String())
		var bridgeDialErr error
		if cmd.bridge != nil {
			bridgeDialErr = cmd.bridge.LastDialError()
		}
		wrapProxyErr := func() error {
			if bridgeDialErr != nil {
				return fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(bridgeDialErr.Error()))
			}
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
		case strings.Contains(line, "authorization code") && (!allocating || (!strings.Contains(line, "session ready") && !strings.Contains(line, "backend returned http"))):
			return "", ErrCLILoginRequired
		case cmd.bridge != nil && !cmd.bridge.forwardedUpstream.Load() && bridgeDialErr != nil:
			return "", wrapProxyErr()
		case !allocating && (strings.Contains(line, "http 401") || strings.Contains(line, "http 403") || strings.Contains(line, "unauthorized") || strings.Contains(line, "forbidden")):
			return "", ErrAuth
		case !allocating && (strings.Contains(line, "http 502") || strings.Contains(line, "502 bad gateway")):
			return "", &APIError{StatusCode: 502, Message: "上游网关返回 HTTP 502"}
		case !allocating && (strings.Contains(line, "http 504") || strings.Contains(line, "504 gateway timeout")):
			return "", &APIError{StatusCode: 504, Message: "上游网关返回 HTTP 504"}
		case !allocating && (strings.Contains(line, "http 503") || strings.Contains(line, "service unavailable")):
			return "", &APIError{StatusCode: http.StatusServiceUnavailable, Message: "上游服务暂时不可用（HTTP 503）"}
		case !allocating && (strings.Contains(line, "http 429") || strings.Contains(line, "429 too many requests") || strings.Contains(line, "too many requests")):
			return "", ErrRateLimit
		case !allocating && (strings.Contains(line, "http 412") || strings.Contains(line, "precondition failed")):
			return "", &APIError{StatusCode: http.StatusPreconditionFailed, Message: "上游接口返回前置条件失败（HTTP 412）"}
		case !allocating && (strings.Contains(line, "http 400") || strings.Contains(line, "400 bad request")):
			return "", &APIError{StatusCode: http.StatusBadRequest, Message: "上游接口返回无效请求（HTTP 400）"}
		case bridgeDialErr != nil:
			return "", wrapProxyErr()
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
