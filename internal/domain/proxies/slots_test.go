// 本文件验证 BUG-V2-01（多区域多备胎槽位排序与按节点懒建连）与 BUG-V2-13（TestNodes 统计计数一致性防重试翻倍）。
package proxies_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func seedProxyNodeRow(t *testing.T, env *testEnv, id, name, regionCode, regionLabel string, enabled int, okVal any, latVal any, rec int) {
	t.Helper()
	ctx := context.Background()
	now := core.UTCNowISO()
	subEnc, _ := env.vault.Encrypt("https://sub.example.test/fake-slot")
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT OR IGNORE INTO proxy_subscriptions (id, name, source_type, url_encrypted, enabled, created_at, updated_at)
		VALUES ('sub-slot-1', '槽位测试订阅', 'url', ?, 1, ?, ?)`, subEnc, now, now)
	cfgEnc, err := env.vault.EncryptJSON(proxycore.NodeConfig{
		Protocol: "socks",
		Server:   "203.0.113.55",
		Port:     1080,
		Password: "FAKE-PROXY-PASS-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("加密测试代理配置失败: %v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label, region_flag,
			colab_recommended, config_encrypted, enabled, latency_ms, last_test_ok, created_at, updated_at
		) VALUES (?, 'sub-slot-1', ?, 'socks', ?, ?, '🇺🇸', ?, ?, ?, ?, ?, ?, ?)`,
		id, name, regionCode, regionLabel, rec, cfgEnc, enabled, latVal, okVal, now, now)
	if err != nil {
		t.Fatalf("写入测试代理节点 %s 失败: %v", id, err)
	}
}

func TestListRegionCandidatesMultiBackupAndLazyDialByID(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()

	// 同国 US 种 3 个节点：1 个慢但已测通、1 个最快已测通、1 个未测、1 个已停用（应排除）
	seedProxyNodeRow(t, env, "pn-us-slow", "美国慢备胎", "US", "美国", 1, 1, 220, 1)
	seedProxyNodeRow(t, env, "pn-us-fast", "美国快主胎", "US", "美国", 1, 1, 65, 1)
	seedProxyNodeRow(t, env, "pn-us-untested", "美国未测备胎", "US", "美国", 1, nil, nil, 1)
	seedProxyNodeRow(t, env, "pn-us-disabled", "美国已停用", "US", "美国", 0, 1, 10, 1)
	seedProxyNodeRow(t, env, "pn-jp-1", "日本节点", "JP", "日本", 1, 1, 90, 1)

	slots, err := env.proxySvc.ListRegionCandidates(ctx, []string{"US", "JP"}, true)
	if err != nil {
		t.Fatalf("检索多区域候选槽位失败: %v", err)
	}
	if len(slots) != 3 {
		t.Fatalf("期望 US + JP + DIRECT 共 3 个槽位，实际 %d", len(slots))
	}
	if slots[0].RegionCode != "US" || len(slots[0].Candidates) != 3 {
		t.Fatalf("US 槽位应包含 3 个启用备胎（排除已停用），实际 %+v", slots[0])
	}
	if slots[0].Candidates[0].NodeID != "pn-us-fast" || slots[0].Candidates[1].NodeID != "pn-us-slow" || slots[0].Candidates[2].NodeID != "pn-us-untested" {
		t.Fatalf("US 同国备胎排序不符（应已测通低延迟优先）: %+v", slots[0].Candidates)
	}
	if !slots[2].IsDirect || slots[2].RegionCode != "DIRECT" {
		t.Fatalf("尾部应附带 DIRECT 直连槽位，实际 %+v", slots[2])
	}

	// 不含 DIRECT 模式验证
	slotsNoDirect, err := env.proxySvc.ListRegionCandidates(ctx, []string{"US"}, false)
	if err != nil || len(slotsNoDirect) != 1 || slotsNoDirect[0].IsDirect {
		t.Fatalf("includeDirect=false 不应包含直连槽位: slots=%+v err=%v", slotsNoDirect, err)
	}

	// 按节点直连懒拨号：direct 应成功且 Close 幂等
	directRD, err := env.proxySvc.DialNodeByID(ctx, "direct")
	if err != nil || directRD == nil || !directRD.IsDirect || directRD.DialContext == nil {
		t.Fatalf("direct 懒拨号失败: rd=%+v err=%v", directRD, err)
	}
	if err := directRD.Close(); err != nil {
		t.Fatalf("direct Close 不应报错: %v", err)
	}

	// 反向拦截：不存在或已停用节点严返 ErrNoAvailableNode
	for _, badID := range []string{"pn-not-exists", "pn-us-disabled"} {
		if _, err := env.proxySvc.DialNodeByID(ctx, badID); !errors.Is(err, proxies.ErrNoAvailableNode) {
			t.Fatalf("节点 %s 应返回 ErrNoAvailableNode，实际 %v", badID, err)
		}
	}
}

func TestTestNodesNoDoubleCountUnderContention(t *testing.T) {
	// 搭建本地轻量 HTTP 测活目标，不依赖公网
	probeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer probeSrv.Close()

	env := setupTestEnv(t,
		proxies.WithTestTargetURL(probeSrv.URL),
		proxies.WithTestConcurrency(2),
	)
	ctx := context.Background()

	seedProxyNodeRow(t, env, "pn-cnt-1", "测活节点1", "US", "美国", 1, nil, nil, 1)
	seedProxyNodeRow(t, env, "pn-cnt-2", "测活节点2", "US", "美国", 1, nil, nil, 1)

	// 制造短暂 SQLite 并发写压力后调用 TestNodes，校验统计计数绝不翻倍（BUG-V2-13）
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 6; i++ {
			_, _ = env.store.SQL.ExecContext(ctx, `UPDATE proxy_nodes SET updated_at = ? WHERE id = 'pn-cnt-1'`, core.UTCNowISO())
			time.Sleep(5 * time.Millisecond)
		}
	}()

	res, err := env.proxySvc.TestNodes(ctx, proxies.TestNodesInput{
		NodeIDs:        []string{"pn-cnt-1", "pn-cnt-2"},
		TimeoutSeconds: 2,
	}, "admin")
	<-done
	if err != nil {
		t.Fatalf("批量测活执行失败: %v", err)
	}
	if res.Tested != 2 || len(res.Results) != 2 || res.Healthy+res.Failed != res.Tested {
		t.Fatalf("测活统计发生漂移或翻倍（BUG-V2-13）: tested=%d healthy=%d failed=%d results=%d",
			res.Tested, res.Healthy, res.Failed, len(res.Results))
	}
}
