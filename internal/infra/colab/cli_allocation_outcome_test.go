package colab

import (
	"bufio"
	"context"
	"errors"
	"net"
	"strings"
	"testing"
)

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
