package colab

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
	"time"
)

func TestOfficialAllocationReplySurvivesOptionalProxyFailure(t *testing.T) {
	p := fixtureCLIProfile(t)
	dial := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("不应连接被拦截的更新地址")
	}
	_, err := p.AllocateViaProxy(t.Context(), "update-and-reject", "G4", false, dial)
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("应保留官方对分配的明确答复，得到 %v", err)
	}
}

func TestUnrelatedCLIStatusIsNotAnAllocationRejection(t *testing.T) {
	p := fixtureCLIProfile(t)
	_, err := p.Allocate(t.Context(), "unrelated-503", "G4", false)
	if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !strings.Contains(err.Error(), "未列出") {
		t.Fatalf("其他操作的 503 不能确定分配结果；预期区分已查清单，得到 %v", err)
	}
}

func TestSentCLIAllocationTimeoutStaysUnconfirmed(t *testing.T) {
	p := fixtureCLIProfile(t)
	dial := func(context.Context, string, string) (net.Conn, error) {
		client, server := net.Pipe()
		go func() {
			defer server.Close()
			_, _ = bufio.NewReader(server).ReadString('\n')
		}()
		return client, nil
	}
	for _, inventory := range []struct{ raw, why string }{
		{"", "未列出"},
		{"malformed", "清单格式"},
	} {
		writeCLIState(t, p, "sessions", inventory.raw)
		_, err := p.AllocateViaProxy(t.Context(), "alloc-timeout", "G4", false, dial)
		if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrCLIAllocationTimeout) ||
			!strings.Contains(err.Error(), "超时") || !strings.Contains(err.Error(), inventory.why) {
			t.Errorf("已发出的超时申请应保留原因与清单结果 %q，得到 %v", inventory.why, err)
		}
	}
}

func TestCLISessionInventoryWithOfficialNotices(t *testing.T) {
	const banners = "[colab] A new version of Colab CLI is available: 0.8.2 (current: 0.8.1)\n[ colab ]\n"
	const upgrade = "[colab] A new version of Colab CLI is available: 0.8.2 (current: 0.8.1)\n[colab] Run 'colab update' to update.\n\n"
	const notice = "[colab] Notice: Maintenance window\n[colab] To silence this check, set \"enable_update_check\": false in ~/.config/colab-cli/settings.json\n\n"
	const empty = "[colab] No active sessions found on server."
	const one = "[colab] Pruned 1 stale local session(s).\n[my-session] gpu-t4-one | Hardware: T4 | Shape: STANDARD | Variant: GPU"
	rows, err := parseCLISessions(upgrade + notice + one)
	if err != nil || len(rows) != 1 || rows[0].Name != "my-session" {
		t.Fatalf("官方公告和清理提示后应读出完整云端清单：%v，%v", rows, err)
	}
	for _, broken := range []string{upgrade + "incomplete", notice, banners + "\n" + empty, empty + "\ntruncated"} {
		if _, err := parseCLISessions(broken); !errors.Is(err, errCLISessionReply) {
			t.Errorf("清单被截断或有未知行时应拒绝：%v", err)
		}
	}
}

func TestCLIExplicitRejectionBeforeProcessDeadline(t *testing.T) {
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "assign-stderr", "[colab] Backend returned HTTP 503 while allocating G4. wait and retry.")
	ctx, cancel := context.WithTimeout(t.Context(), 750*time.Millisecond)
	defer cancel()
	_, err := p.run(ctx, "new", "-s", "late-exit", "--gpu", "G4")
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("进程已写出明确的分配拒绝回执才超时，得到 %v", err)
	}
}

func TestCLIAssignmentHTTPErrorBelongsToThisRequest(t *testing.T) {
	p := fixtureCLIProfile(t)
	for _, tc := range []struct {
		endpoint, reason string
		want             error
	}{
		{"/tun/m/assign?variant=GPU", "Too Many Requests", ErrRateLimit},
		{"/tun/m/assign?variant=GPU", "Unauthorized", ErrAuth},
		{"/tun/m/assign?variant=GPU", "Forbidden (Run 'colab whoami' to check auth access)", ErrAuth},
		{"/tun/m/assignments", "Too Many Requests", ErrRuntimeCleanupUnconfirmed},
	} {
		writeCLIState(t, p, "assign-stderr", "ColabRequestError: Failed to issue request POST https://colab.research.google.com"+tc.endpoint+": "+tc.reason)
		_, err := p.Allocate(t.Context(), "typed-error", "G4", false)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s %s：得到 %v", tc.endpoint, tc.reason, err)
		}
	}
}

func TestCLIProxyUnconfirmedInventoryStopsAdditionalAllocations(t *testing.T) {
	p := fixtureCLIProfile(t)
	dial := func(context.Context, string, string) (net.Conn, error) {
		local, remote := net.Pipe()
		go func() {
			defer remote.Close()
			// 上游已经收到请求，在返回回执前断开。
			_, _ = bufio.NewReader(remote).ReadString('\n')
		}()
		return local, nil
	}
	for _, tc := range []struct{ name, sessions string }{
		{"无法读清单", "partial inventory"},
		{"发现无法归属的云端实例", "[?] new-unowned-runtime | Hardware: G4 | Shape: STANDARD | Variant: GPU"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeCLIState(t, p, "sessions", tc.sessions)
			result, err := p.AllocateViaProxy(context.Background(), "proxy-fail", "G4", false, dial)
			if result != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !strings.Contains(err.Error(), "proxy-fail") {
				t.Fatalf("申请中断且结果不可核对时得到 result=%v err=%v", result, err)
			}
		})
	}
}

func TestCLIProxyCancelledBeforeDispatchSkipsReconciliation(t *testing.T) {
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "sessions", "partial inventory")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := p.AllocateViaProxy(ctx, "not-sent", "G4", false, func(context.Context, string, string) (net.Conn, error) {
		t.Error("不应开启连接")
		return nil, context.Canceled
	})
	if res != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("尚未派发的申请被误报待核对，res=%v err=%v", res, err)
	}
}

func TestCLIProxyKnownUndeliveredNeedsNoInventory(t *testing.T) {
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "sessions", "partial inventory")
	dial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("模拟拨号失败") }
	res, err := p.AllocateViaProxy(context.Background(), "proxy-fail", "G4", false, dial)
	if res != nil || !errors.Is(err, ErrCLIProxyFailed) {
		t.Fatalf("所有拨号均失败时应保留线路错误，得到 %v", err)
	}
}

func TestCLIGatewayResponseReconcilesExactAllocation(t *testing.T) {
	for _, status := range []string{"502", "504"} {
		for _, route := range []string{"直连", "代理"} {
			for _, outcome := range []string{"owned", "unknown"} {
				t.Run(status+"/"+route+"/"+outcome, func(t *testing.T) {
					p := fixtureCLIProfile(t)
					name := "gateway-" + status + "-" + outcome
					var dial DialContextFunc
					if route == "代理" {
						dial = func(context.Context, string, string) (net.Conn, error) {
							return nil, errors.New("本地替身不应联网")
						}
					}
					s, err := p.AllocateViaProxy(context.Background(), name, "G4", false, dial)
					if outcome == "owned" {
						if err != nil || s == nil || s.Name != name {
							t.Fatalf("精确匹配的会话未被收回：%v，%v", s, err)
						}
					} else if s != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrNoCapacity) || !strings.Contains(err.Error(), status) || !strings.Contains(err.Error(), name) {
						t.Fatalf("网关状态 %s 未保留申请核对信息：%v，%v", status, s, err)
					}
				})
			}
		}
	}
}
