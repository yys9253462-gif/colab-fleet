package proxies_test

import (
	"context"
	"net/netip"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
)

func TestS56SelfLoopProxyDetectionAndStaleTestSummary(t *testing.T) {
	hostIP := "198.51.100.10"
	env := setupTestEnv(t,
		proxies.WithHostPublicIPs(hostIP),
		proxies.WithHostResolver(func(_ context.Context, host string) ([]netip.Addr, error) {
			switch host {
			case "rd1.example.com":
				return []netip.Addr{netip.MustParseAddr(hostIP)}, nil
			case "us1.example.com":
				return []netip.Addr{netip.MustParseAddr("203.0.113.10")}, nil
			default:
				return nil, nil
			}
		}),
	)

	now := time.Now().UTC()
	staleAt := now.Add(-48 * time.Hour).Format(time.RFC3339)
	freshAt := now.Add(-1 * time.Hour).Format(time.RFC3339)

	if _, err := env.store.SQL.Exec(`
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		VALUES ('sub-s56', '测试订阅', 'content', '', 2, 2, 1, ?, ?)
	`, freshAt, freshAt); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`
		INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, server, port, config_encrypted, enabled, latency_ms, last_test_ok, last_tested_at, created_at, updated_at)
		VALUES
		('node-se-loop', 'sub-s56', '瑞典自环', 'vmess', 'SE', '瑞典', '🇸🇪', 1, 'rd1.example.com', 2087, '', 1, 174, 1, ?, ?, ?),
		('node-us-ok',   'sub-s56', '美国节点', 'hysteria2', 'US', '美国', '🇺🇸', 1, 'us1.example.com', 443, '', 1, 668, 1, ?, ?, ?)
	`, staleAt, freshAt, freshAt, freshAt, freshAt, freshAt); err != nil {
		t.Fatal(err)
	}

	ov, err := env.proxySvc.Overview(t.Context())
	if err != nil {
		t.Fatalf("Overview 失败：%v", err)
	}
	byID := map[string]proxies.NodeOut{}
	for _, n := range ov.Nodes {
		byID[n.ID] = n
	}
	if !byID["node-se-loop"].SelfLoop {
		t.Fatalf("指向宿主机公网 IP 的节点应标记 SelfLoop=true：%+v", byID["node-se-loop"])
	}
	if byID["node-us-ok"].SelfLoop {
		t.Fatalf("正常异地美国节点不应标记 SelfLoop=true：%+v", byID["node-us-ok"])
	}
	regByCode := map[string]proxies.RegionSummaryOut{}
	for _, r := range ov.Regions {
		regByCode[r.RegionCode] = r
	}
	if !regByCode["SE"].SelfLoopOnly || !regByCode["SE"].HasStaleTest {
		t.Fatalf("瑞典地区应同时标记 SelfLoopOnly=true 与 HasStaleTest=true：%+v", regByCode["SE"])
	}
	if regByCode["US"].SelfLoopOnly || regByCode["US"].HasStaleTest {
		t.Fatalf("美国地区不应标记 SelfLoopOnly 或 HasStaleTest：%+v", regByCode["US"])
	}

	slots, err := env.proxySvc.ListRegionCandidates(t.Context(), []string{"SE", "US"}, true)
	if err != nil {
		t.Fatalf("ListRegionCandidates 失败：%v", err)
	}
	foundSELoop := false
	for _, sl := range slots {
		if sl.RegionCode == "SE" && len(sl.Candidates) == 1 && sl.Candidates[0].SelfLoop {
			foundSELoop = true
		}
	}
	if !foundSELoop {
		t.Fatalf("ListRegionCandidates 未透传 SelfLoop 标记：%+v", slots)
	}
}
