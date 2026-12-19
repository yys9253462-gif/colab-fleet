package colab

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

const cliQuotaProjectEnv = "COLAB_NEXUS_QUOTA_PROJECT"

//go:embed cli_entitlements.py
var cliEntitlementsScript string

// UsageWithEntitlements 仅供账号同步。抢卡、退卡和实时复核仍走原有的 Usage。
// 复用当前 CLI 的解释器、账号锁和出口；无 SDK 的安装仍可读取原有用量文本。
func (p *CLIProfile) UsageWithEntitlements(ctx context.Context) (*CCUInfo, error) {
	expected := ""
	if initial := p.initialIdentity.Load(); initial != nil {
		expected = *initial
	}
	return p.readUsageAndInventory(ctx, expected, nil)
}

// readUsageAndInventory 在同一账号租约内完成核验、取用量和首次清单，不给换号留出间隙。
func (p *CLIProfile) readUsageAndInventory(ctx context.Context, expected string, first *syncInventory) (*CCUInfo, error) {
	unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if expected != "" {
		if err := p.verifySyncIdentity(ctx, expected); err != nil {
			return nil, err
		}
	}
	info, err := p.usageWithEntitlementsLocked(ctx)
	if err == nil && first != nil {
		first.items, first.err = p.sessions(ctx)
	}
	return info, err
}

func (p *CLIProfile) usageWithEntitlementsLocked(ctx context.Context) (*CCUInfo, error) {
	probe := subscriptionRequested(ctx)
	adc := p.UsesWebADC()
	if adc && !probe {
		return &CCUInfo{BalanceUnavailable: true}, nil
	}
	info := &CCUInfo{BalanceUnavailable: adc}
	if probe {
		info.SubscriptionStatus = "unavailable"
	}
	if adc {
		// 不得在网页授权文件已丢失时退回其他默认身份。
		home, err := os.Lstat(p.home)
		if err != nil {
			return info, nil
		}
		path, err := cliWebADCPath(p.home, home)
		if err != nil || path != p.webADC {
			return info, nil
		}
	} else if p.nativeTransportEnabled() {
		return p.nativeUsageWithEntitlementsLocked(ctx)
	}
	bin, err := filepath.EvalSymlinks(p.bin)
	if err != nil {
		return nil, errCLINotStarted
	}
	python := siblingPython(bin)
	fallback := func() (*CCUInfo, error) {
		if adc {
			return info, nil
		}
		old, err := p.usage(ctx)
		if err == nil {
			// 与第 58-60 行及第 138 行对齐：仅在显式请求订阅探测时标记 unavailable，常规同步保持空串不抹除已有订阅缓存。
			old.SubscriptionStatus = info.SubscriptionStatus
		}
		return old, err
	}
	if file, err := os.Stat(python); err != nil || !file.Mode().IsRegular() {
		return fallback()
	}
	auth, action := "native", "usage"
	timeout := time.Duration(cliRequestTimeoutSeconds()+10) * time.Second
	if adc {
		auth = "adc"
		timeout = 5 * time.Second
	}
	if probe {
		// 不允许可选的订阅读取占满上层同步剩余时间。
		if until, ok := ctx.Deadline(); ok && time.Until(until) < 6*time.Second {
			if adc {
				return info, nil
			}
			probe = false
		} else {
			action = "probe"
		}
	}
	check, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var extraEnv []string
	if qp := p.QuotaProject(); qp != "" {
		extraEnv = append(extraEnv, cliQuotaProjectEnv+"="+qp)
	}
	cmd := p.profileCommand(check, python, []string{"-I", "-B", "-", auth, action}, extraEnv)
	if cmd.Err != nil {
		cmd.closeBridge()
		return nil, cmd.Err
	}
	cmd.Stdin = strings.NewReader(cliEntitlementsScript)
	var out cliOutput
	cmd.Stdout = &out
	runErr := cmd.Run()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if runErr != nil && cmd.bridge != nil {
		if dialErr := cmd.bridge.LastDialError(); dialErr != nil {
			return nil, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
		}
	}
	var exit *exec.ExitError
	if cmd.Process == nil || (errors.As(runErr, &exit) && exit.ExitCode() == 78) {
		return fallback()
	}
	if out.overflow {
		return nil, errCLIReply
	}
	return parseCLIEntitlements(info, strings.TrimSpace(out.String()), probe, check.Err())
}

func parseCLIEntitlements(info *CCUInfo, result string, probe bool, runErr error) (*CCUInfo, error) {
	if !info.BalanceUnavailable {
		line, rest, _ := strings.Cut(result, "\n")
		// 仅订阅查询失败时，前一行有效的用量仍应进入对账。
		got, err := parseCCUInfo([]byte(line))
		if err != nil {
			if runErr != nil {
				return nil, runErr
			}
			return nil, cliUsageFailure(line)
		}
		got.SubscriptionStatus = info.SubscriptionStatus
		info, result = got, strings.TrimSpace(rest)
	}
	if probe {
		var s string
		if json.Unmarshal([]byte(result), &s) == nil {
			switch s {
			case "api_disabled", "permission_denied", "unavailable":
				info.SubscriptionStatus = s
			default:
				info.subscription(s)
			}
		}
	}
	return info, nil
}

func cliUsageFailure(line string) error {
	var v struct{ HTTP int }
	if json.Unmarshal([]byte(line), &v) != nil {
		return errCLIReply
	}
	switch v.HTTP {
	case 401, 403:
		return ErrAuth
	case 429:
		return ErrRateLimit
	case 400, 412, 502, 503, 504:
		return &APIError{StatusCode: v.HTTP, Method: http.MethodGet, Endpoint: "/tun/m/ccu-info"}
	}
	return errCLIReply
}
