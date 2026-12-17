package colab

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestS55M0905StopOnRouteIsolatesShortLivedProxyBridgePerCommand 验证 M09-05：
// stopOnRouteLocked 与 verifyStoppedOnRouteLocked 中 stop -s 与每次 usage 必须各自按需启停独立短命代理桥，
// 前序 stop 命令期间的瞬断桥错重试成功后绝不得串扰后续 usage 的非代理失败并误改写为 ErrCLIProxyFailed。
func TestS55M0905StopOnRouteIsolatesShortLivedProxyBridgePerCommand(t *testing.T) {
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "s53", "s55-m0905-bridge-isolation")

	var dialCalls atomic.Int32
	transientDial := func(_ context.Context, _, _ string) (net.Conn, error) {
		dialCalls.Add(1)
		return nil, errors.New("transient stop proxy glitch")
	}

	err := p.stopOnRouteLocked(t.Context(), "late-m0905", "ep-late-m0905", transientDial)
	if err == nil {
		t.Fatal("usage 返回非零错误，stopOnRouteLocked 应返回错误")
	}
	if errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("前序 stop 瞬断桥错不得串扰后续 usage 的非代理失败并改写为 ErrCLIProxyFailed，实际：%v", err)
	}
	if !strings.Contains(err.Error(), "unexpected usage payload format") {
		t.Fatalf("应保留 usage 自身原始非代理错因，实际：%v", err)
	}

	raw, readErr := os.ReadFile(filepath.Join(p.home, "s55-m0905-proxies"))
	if readErr != nil {
		t.Fatalf("未读取到子进程代理记录：%v", readErr)
	}
	var stopProxy, usageProxy string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		if k == "stop" {
			stopProxy = v
		}
		if k == "usage" {
			usageProxy = v
		}
	}
	if stopProxy == "" || usageProxy == "" {
		t.Fatalf("stop 与 usage 均应走临时代理桥，实际记录：\n%s", string(raw))
	}
	if stopProxy == usageProxy {
		t.Fatalf("stop 与 usage 不得复用同一长寿命代理桥（串扰风险）：stop=%s usage=%s", stopProxy, usageProxy)
	}
}
