// 本文件验证阶段二代理池核心修复：停用节点不计入健康统计、按地区一键批量启停、自动测活仅测新导入节点与网络错因中文化。
package proxies

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type phase2ProxyEnv struct {
	store  *db.Store
	svc    *Service
	router chi.Router
	token  string
}

func newPhase2ProxyEnv(t *testing.T, opts ...ServiceOption) *phase2ProxyEnv {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "phase2_proxies.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-PROXY-PHASE2-KEY-TEST-ONLY")
	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-PROXY-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}

	svc := NewService(store, vault, opts...)
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("代理池阶段二测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	return &phase2ProxyEnv{store: store, svc: svc, router: r, token: tok}
}

func (e *phase2ProxyEnv) doJSON(t *testing.T, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Authorization", "Bearer "+e.token)
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func TestPhase2DisabledNodesExcludedFromHealthyCountsAndRegionToggle(t *testing.T) {
	env := newPhase2ProxyEnv(t)
	ctx := context.Background()
	nowISO := core.UTCNowISO()

	// 造 1 条订阅和 3 个日本节点（2 个曾测活成功但其中 1 个已停用，1 个未测活）
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, enabled, created_at, updated_at)
		VALUES ('sub-jp-1', '日本主订阅', 'content', 1, ?, ?)`, nowISO, nowISO)
	if err != nil {
		t.Fatalf("造订阅失败: %v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, server, port, config_encrypted, enabled, latency_ms, last_test_ok, created_at, updated_at) VALUES
		('pn-1', 'sub-jp-1', 'JP-启用健康', 'http', 'JP', '日本', '🇯🇵', '203.0.113.1', 8080, 'enc1', 1, 180, 1, ?, ?),
		('pn-2', 'sub-jp-1', 'JP-停用曾健康', 'http', 'JP', '日本', '🇯🇵', '203.0.113.2', 8080, 'enc2', 0, 50, 1, ?, ?),
		('pn-3', 'sub-jp-1', 'JP-启用未测', 'http', 'JP', '日本', '🇯🇵', '203.0.113.3', 8080, 'enc3', 1, NULL, NULL, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("造代理节点失败: %v", err)
	}

	// 1. 地区统计：停用节点（延迟更低的 50ms）绝对不可计入 healthy_count 与 best_latency_ms
	ov, err := env.svc.Overview(ctx)
	if err != nil || len(ov.Regions) != 1 {
		t.Fatalf("查询地区汇总失败: ov=%+v err=%v", ov, err)
	}
	jp := ov.Regions[0]
	if jp.TotalNodes != 3 || jp.EnabledNodes != 2 || jp.HealthyNodes != 1 {
		t.Fatalf("停用节点被误计入地区健康数: %+v", jp)
	}
	if jp.BestLatencyMs == nil || *jp.BestLatencyMs != 180 {
		t.Fatalf("停用节点的 50ms 延迟污染了地区最佳延迟，预期 180ms 实际 %v", jp.BestLatencyMs)
	}

	// 2. 订阅统计：同样仅统计 enabled=1 且 last_test_ok=1
	subs, err := env.svc.ListSubscriptions(ctx)
	if err != nil || len(subs) != 1 || subs[0].HealthyNodeCount != 1 {
		t.Fatalf("停用节点被误计入订阅健康数: subs=%+v err=%v", subs, err)
	}

	// 3. 按地区一键批量停用 -> 全部 3 个节点停用，健康数归 0
	recOff := env.doJSON(t, http.MethodPost, "/api/proxies/regions/jp/toggle", map[string]any{"enabled": false})
	if recOff.Code != http.StatusOK {
		t.Fatalf("按地区批量停用失败: %d %s", recOff.Code, recOff.Body.String())
	}
	ovAfterOff, _ := env.svc.Overview(ctx)
	if len(ovAfterOff.Regions) != 1 || ovAfterOff.Regions[0].EnabledNodes != 0 || ovAfterOff.Regions[0].HealthyNodes != 0 {
		t.Fatalf("批量停用后地区启用/健康数未归零: %+v", ovAfterOff.Regions)
	}

	// 4. 按地区一键批量启用 -> 3 个节点全部重新启用，健康数恢复 2，最佳延迟 50ms
	recOn := env.doJSON(t, http.MethodPost, "/api/proxies/regions/JP/toggle", map[string]any{"enabled": true})
	if recOn.Code != http.StatusOK {
		t.Fatalf("按地区批量启用失败: %d %s", recOn.Code, recOn.Body.String())
	}
	ovAfterOn, _ := env.svc.Overview(ctx)
	if len(ovAfterOn.Regions) != 1 || ovAfterOn.Regions[0].EnabledNodes != 3 || ovAfterOn.Regions[0].HealthyNodes != 2 || ovAfterOn.Regions[0].BestLatencyMs == nil || *ovAfterOn.Regions[0].BestLatencyMs != 50 {
		t.Fatalf("批量启用后统计异常: %+v", ovAfterOn.Regions)
	}

	// 5. 反向验证：不存在的地区码必须返回 404
	rec404 := env.doJSON(t, http.MethodPost, "/api/proxies/regions/ZZ/toggle", map[string]any{"enabled": false})
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("切换不存在地区应返 404，实际 %d %s", rec404.Code, rec404.Body.String())
	}
}

func TestPhase2AutoTestOnlyNewImportedNodesAndErrorCN(t *testing.T) {
	// 错误中文化覆盖常见英文网络异常
	cases := map[string]string{
		"context deadline exceeded":                         "超时",
		"dial tcp 1.2.3.4:443: connect: connection refused": "拒绝连接",
		"tls: handshake failure":                            "安全传输握手",
		"proxy authentication required (407)":               "鉴权失败",
		"no such host":                                      "域名解析",
	}
	for raw, want := range cases {
		got := formatProxyProbeErrorCN(raw)
		if !strings.Contains(got, want) {
			t.Fatalf("代理错因 %q 中文化未含 %q，实际 %q", raw, want, got)
		}
	}

	// 验证 CreateSubscription 开启 auto_test 时只测本次新导入节点，不重测旧订阅节点
	env := newPhase2ProxyEnv(t, WithTestTargetURL("http://127.0.0.1:1/unreachable"))
	ctx := context.Background()
	nowISO := core.UTCNowISO()
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, enabled, created_at, updated_at)
		VALUES ('sub-old', '历史老订阅', 'content', 1, ?, ?)`, nowISO, nowISO)
	if err != nil {
		t.Fatalf("造老订阅失败: %v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, server, port, config_encrypted, enabled, latency_ms, last_test_ok, last_tested_at, created_at, updated_at)
		VALUES ('pn-old-1', 'sub-old', 'US-历史节点', 'http', 'US', '美国', '🇺🇸', '198.51.100.9', 8080, 'enc-old', 1, 99, 1, '2026-01-01T00:00:00Z', ?, ?)`,
		nowISO, nowISO)
	if err != nil {
		t.Fatalf("造老节点失败: %v", err)
	}

	res, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name:       "新增订阅测试",
		RawContent: "http://1.2.3.4:18888#SG-新导入节点",
		AutoTest:   true,
	}, "admin")
	if err != nil {
		t.Fatalf("创建新订阅失败: %v", err)
	}
	if res.ImportedNodes != 1 {
		t.Fatalf("预期导入 1 个新节点，实际 %d", res.ImportedNodes)
	}
	// 核验新节点已触发测活，而历史老节点的测活时间未被篡改
	var newTestedCount int
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM proxy_nodes WHERE subscription_id = ? AND last_tested_at IS NOT NULL`, res.Subscription.ID).Scan(&newTestedCount)
	if newTestedCount != 1 {
		t.Fatalf("新导入节点未执行自动测活，已测数量=%d", newTestedCount)
	}
	// 核验历史老节点的测活时间未被篡改
	var oldTestedAt string
	var oldOK int
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT last_tested_at, last_test_ok FROM proxy_nodes WHERE id = 'pn-old-1'`).Scan(&oldTestedAt, &oldOK); err != nil {
		t.Fatalf("查询历史节点失败: %v", err)
	}
	if oldTestedAt != "2026-01-01T00:00:00Z" || oldOK != 1 {
		t.Fatalf("新订阅 auto_test 误重测了历史老节点: tested_at=%q ok=%d", oldTestedAt, oldOK)
	}
}
