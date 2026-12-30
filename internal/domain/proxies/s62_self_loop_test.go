// 本文件为 S62 专题 3 回归测试：覆盖 R1-P1-1（自环检测脱离主库游标、缓存超 256 不全量清空、
// 批量只算一次宿主机公网 IP 集合与热路径非阻塞异步解析）及 R1-P2-5（CGNAT/TUN 排除与外探失败短退避）。
package proxies

import (
	"context"
	"fmt"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
)

// TestS62SelfLoopListRegionCandidatesDoesNotHoldDBCursorDuringDNS 验证 ListRegionCandidates 在执行自环 DNS 解析时
// 已释放 SQLite 单连接主库游标，绝不因 DNS 阻塞整个面板主写库。
func TestS62SelfLoopListRegionCandidatesDoesNotHoldDBCursorDuringDNS(t *testing.T) {
	var env *phase2ProxyEnv
	var dbProbeErr atomic.Value
	var dnsCalled atomic.Int32

	env = newPhase2ProxyEnv(t,
		WithHostPublicIPs("198.51.100.10"),
		WithHostResolver(func(_ context.Context, host string) ([]netip.Addr, error) {
			dnsCalled.Add(1)
			// 在 DNS 回调期间向 SQLite 唯一主连接（MaxOpenConns=1）发起查询：
			// 若外层仍持有 rows 游标，此处必在 150ms 超时死锁。
			qCtx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
			defer cancel()
			var cnt int
			if err := env.store.SQL.QueryRowContext(qCtx, "SELECT COUNT(*) FROM proxy_nodes").Scan(&cnt); err != nil {
				dbProbeErr.Store(err)
			}
			if host == "loop.example.com" {
				return []netip.Addr{netip.MustParseAddr("198.51.100.10")}, nil
			}
			return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
		}),
	)

	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := env.store.SQL.Exec(`
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		VALUES ('sub-s62-loop', 'S62自环游标测试', 'content', '', 2, 2, 1, ?, ?)
	`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`
		INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, server, port, config_encrypted, enabled, latency_ms, last_test_ok, last_tested_at, created_at, updated_at)
		VALUES
		('p-s62-loop', 'sub-s62-loop', '瑞典自环', 'vmess', 'SE', '瑞典', '🇸🇪', 1, 'loop.example.com', 443, '', 1, 50, 1, ?, ?, ?),
		('p-s62-us',   'sub-s62-loop', '美国正常', 'vmess', 'US', '美国', '🇺🇸', 1, 'ok.example.com', 443, '', 1, 80, 1, ?, ?, ?)
	`, now, now, now, now, now, now); err != nil {
		t.Fatal(err)
	}

	slots, err := env.svc.ListRegionCandidates(t.Context(), []string{"SE", "US"}, false)
	if err != nil {
		t.Fatalf("ListRegionCandidates 失败：%v", err)
	}
	if dnsCalled.Load() == 0 {
		t.Fatal("预期触发了自环域名解析")
	}
	if v := dbProbeErr.Load(); v != nil {
		t.Fatalf("自环 DNS 解析期间主写库连接仍被游标占用导致主库查询阻塞：%v", v)
	}
	foundLoop := false
	for _, sl := range slots {
		if sl.RegionCode == "SE" && len(sl.Candidates) == 1 && sl.Candidates[0].SelfLoop {
			foundLoop = true
		}
	}
	if !foundLoop {
		t.Fatalf("SE 节点应正确标注 SelfLoop=true：%+v", slots)
	}
}

// TestS62SelfLoopResolveCacheNoClearCliffAbove256 验证解析缓存超过 256 个唯一域名时不会整表 clear 引发雪崩。
func TestS62SelfLoopResolveCacheNoClearCliffAbove256(t *testing.T) {
	var calls atomic.Int32
	det := newSelfLoopDetector(serviceConfig{
		hostPublicIPs: []string{"198.51.100.10"},
		hostResolver: func(_ context.Context, host string) ([]netip.Addr, error) {
			calls.Add(1)
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		},
	})

	// 先解析 320 个不同域名。
	for i := 0; i < 320; i++ {
		_ = det.resolveHostCached(fmt.Sprintf("node-%03d.example.com", i))
	}
	if got := calls.Load(); got != 320 {
		t.Fatalf("首轮 320 个唯一域名应解析 320 次，实际 %d", got)
	}
	// 再次查询前 256 个域名，若未发生 clear 雪崩则全部命中缓存，总解析次数保持 320。
	for i := 0; i < 256; i++ {
		_ = det.resolveHostCached(fmt.Sprintf("node-%03d.example.com", i))
	}
	if got := calls.Load(); got != 320 {
		t.Fatalf("缓存超过 256 条后发生了整表清空雪崩：总解析次数暴涨至 %d（期望 320）", got)
	}
}

// TestS62SelfLoopPublicEgressIPExcludesCGNATAndTUN 验证 isPublicEgressIP 排除 CGNAT、代理 TUN 与保留网段。
func TestS62SelfLoopPublicEgressIPExcludesCGNATAndTUN(t *testing.T) {
	for _, raw := range []string{
		"100.64.0.1",    // CGNAT / Tailscale
		"100.100.100.2", // 共享地址段
		"198.18.0.1",    // 基准测试 / 代理 TUN 虚拟网段
		"192.0.2.1",     // RFC 5737 文档段
		"240.0.0.1",     // 保留地址段
		"169.254.169.254",
	} {
		if isPublicEgressIP(netip.MustParseAddr(raw)) {
			t.Fatalf("保留或虚拟网段地址 %s 不应被误判为宿主机公网出口 IP", raw)
		}
	}
	if !isPublicEgressIP(netip.MustParseAddr("93.184.216.34")) {
		t.Fatal("合法公网 IPv4 应被判定为有效公网出口 IP")
	}
}

// TestS62SelfLoopProbeFailureUsesShortBackoff 验证公网出口外探失败后仅触发 2 分钟短退避，
// 而探测成功后维持 30 分钟长刷新周期。
func TestS62SelfLoopProbeFailureUsesShortBackoff(t *testing.T) {
	det := newSelfLoopDetector(serviceConfig{})
	det.autoAllowed = true
	now := time.Now().UTC()

	// 上次探测失败且已过 3 分钟 -> 必须允许短退避重试。
	det.mu.Lock()
	det.probedIPs = nil
	det.probedSuccess = false
	det.probedAt = now.Add(-3 * time.Minute)
	needRetryAfterFail := det.shouldRefreshEgressLocked(now)
	det.mu.Unlock()
	if !needRetryAfterFail {
		t.Fatal("上次公网外探失败且已过 3 分钟，应允许短退避重试，不应被 30 分钟长冷却锁死")
	}

	// 上次探测成功且仅过 3 分钟 -> 维持 30 分钟冷却不重复外探。
	det.mu.Lock()
	det.probedIPs = []netip.Addr{netip.MustParseAddr("198.51.100.10")}
	det.probedSuccess = true
	det.probedAt = now.Add(-3 * time.Minute)
	needRetryAfterSuccess := det.shouldRefreshEgressLocked(now)
	det.mu.Unlock()
	if needRetryAfterSuccess {
		t.Fatal("上次公网外探成功且仅过 3 分钟，不应提前触发新一轮外探")
	}
}

// TestS62SelfLoopHotPathNonBlockingAndAsyncRefresh 验证生产异步热路径遇到慢 DNS 时零阻塞返回，
// 并在后台刷新完成后准确命中自环结果。
func TestS62SelfLoopHotPathNonBlockingAndAsyncRefresh(t *testing.T) {
	done := make(chan struct{}, 1)
	det := newSelfLoopDetector(serviceConfig{
		hostPublicIPs: []string{"198.51.100.10"},
		hostResolver: func(_ context.Context, host string) ([]netip.Addr, error) {
			time.Sleep(120 * time.Millisecond)
			select {
			case done <- struct{}{}:
			default:
			}
			return []netip.Addr{netip.MustParseAddr("198.51.100.10")}, nil
		},
	})
	det.asyncHotPath = true

	start := time.Now()
	first := det.isSelfLoopServer("slow-loop.example.com")
	elapsed := time.Since(start)
	if first {
		t.Fatal("首次冷缓存异步热路径应先返回 false")
	}
	if elapsed > 60*time.Millisecond {
		t.Fatalf("异步热路径发生同步 DNS 阻塞：耗时 %v（应远小于 120ms 解析时长）", elapsed)
	}

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("后台异步 DNS 刷新未在预期内完成")
	}
	// 等待后台 goroutine 写完缓存。
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if det.isSelfLoopServer("slow-loop.example.com") {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("后台异步 DNS 刷新完成后，热路径仍未命中自环标记")
}
