package colab

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

// 模拟交互式 whoami 的两个阶段，输入、输出与退出信号都走 SubmitCode 的正常路径。
// 不访问外网，每个诊断都包含合成标记，用来验证对用户的错误不会带出 CLI 原文。
func loginReceiptFixture(t *testing.T, report string, fail, wait bool) (*CLILoginSession, <-chan struct{}) {
	t.Helper()
	input, stdin := io.Pipe()
	life, stop := context.WithCancel(context.Background())
	session := &CLILoginSession{stdin: stdin, waitDone: make(chan struct{}), cancel: stop}
	_, _ = io.WriteString(&session.stdout, "Checking network configuration before sign-in\n")
	_, _ = io.WriteString(&session.stderr, fixtureOfficialAuthURL+"\nEnter the authorization code: ")
	received := make(chan struct{})
	go func() {
		defer close(session.waitDone)
		defer input.Close()
		line, err := bufio.NewReader(input).ReadString('\n')
		close(received)
		if err != nil || line != "fixture-input-only\n" {
			session.waitErr = errors.New("演练输入中断")
			return
		}
		if wait {
			<-life.Done()
			session.waitErr = life.Err()
			return
		}
		if fail {
			_, _ = io.WriteString(&session.stderr, report+" [演练私有诊断]")
			session.waitErr = errors.New("演练换证失败")
			return
		}
		_, _ = io.WriteString(&session.stdout, "Email: receipt@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email "+GoogleColabScope+"\n")
	}()
	t.Cleanup(func() { _ = session.Close() })
	return session, received
}

func TestCLILoginExchangeReceipt(t *testing.T) {
	for _, tc := range []struct {
		name, diag string
		invalid    bool
		network    bool
	}{
		{"连接中断", "requests.exceptions.ConnectionError: HTTPSConnectionPool(host='oauth2.googleapis.com'): connection reset", false, true},
		{"提示换行滞后且请求超时", "Enter the authorization code: The read operation timed out", false, true},
		{"明确拒绝", "OAuth connection to token endpoint: invalid_grant (Malformed auth code)", true, false},
		{"上游401与连接池日志", "urllib3.connectionpool: Starting new HTTPS connection\nHTTPError: 401 Client Error: Unauthorized for url: https://oauth2.googleapis.com/token", true, false},
		{"上游403与连接池日志", "urllib3.connectionpool: Resetting dropped connection\nHTTPError: 403 Client Error: Forbidden for url: https://oauth2.googleapis.com/token", true, false},
		{"代理隧道返回403", "ProxyError: HTTPSConnectionPool: Unable to connect to proxy (Tunnel connection failed: 403 Forbidden)", false, true},
		{"工具异常", "Unexpected local keyring backend failure", false, false},
		{"正常", "", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, _ := loginReceiptFixture(t, tc.diag, tc.diag != "", false)
			id, err := session.SubmitCode(context.Background(), "fixture-input-only")
			if tc.diag == "" {
				if err != nil || id.Email != "receipt@example.invalid" {
					t.Fatal("有效换证结果未正常返回")
				}
			} else {
				if err == nil || errors.Is(err, ErrCLILoginInvalidCode) != tc.invalid ||
					errors.Is(err, ErrCLILoginNetwork) != tc.network || strings.Contains(err.Error(), "网络") != tc.network {
					t.Fatal("换证错误分类与实际回执不符")
				}
				for _, private := range []string{"fixture-input-only", "演练私有诊断", "accounts.google.com", "oauth2.googleapis.com"} {
					if strings.Contains(err.Error(), private) {
						t.Fatal("用户提示包含 CLI 原始诊断或授权参数")
					}
				}
			}
			if session.Alive() {
				t.Fatal("换证结束后授权会话仍存活")
			}
		})
	}
}

func TestCLILoginExchangeInterrupted(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"用户取消", context.Canceled},
		{"等待超时", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session, received := loginReceiptFixture(t, "", false, true)
			var ctx context.Context
			var cancel context.CancelFunc
			if tc.want == context.Canceled {
				ctx, cancel = context.WithCancel(context.Background())
				go func() { <-received; cancel() }()
			} else {
				ctx, cancel = context.WithTimeout(context.Background(), 150*time.Millisecond)
			}
			defer cancel()
			_, err := session.SubmitCode(ctx, "fixture-input-only")
			if !errors.Is(err, tc.want) || errors.Is(err, ErrCLILoginInvalidCode) ||
				errors.Is(err, ErrCLILoginNetwork) != (tc.want == context.DeadlineExceeded) {
				t.Fatal("调用方取消或超时的原因未按原样保留")
			}
			select {
			case <-session.Done():
			default:
				t.Fatal("中断后仍有未结束的授权会话")
			}
		})
	}
}
