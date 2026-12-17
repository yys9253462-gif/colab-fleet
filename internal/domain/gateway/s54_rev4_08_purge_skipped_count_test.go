package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54REV408PurgeDisabledKeysReportsSkippedActiveCount 验证 REV4-08：
// DELETE /api/gateway/keys/disabled 在同一写事务内原子返回 deleted_count 与 skipped_active_count，
// 准确覆盖同模式与跨模式活跃部署引用的已停用非固定密钥，且不把无活跃部署的已停用固定密钥误计入。
func TestS54REV408PurgeDisabledKeysReportsSkippedActiveCount(t *testing.T) {
	svc, store, r, adminTok, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	ctx := t.Context()

	createDisabled := func(name string) string {
		t.Helper()
		res, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: name, Scopes: []string{"chat"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET enabled=0 WHERE id=?`, res.Key.ID); err != nil {
			t.Fatal(err)
		}
		return res.Key.ID
	}

	orphanID := createDisabled("仅历史停服引用的停用密钥")
	sameModeActiveID := createDisabled("同模式活跃部署引用的停用密钥")
	crossModeActiveID := createDisabled("跨模式活跃部署引用的停用密钥")
	fixedDisabledID := createDisabled("无活跃部署的已停用固定密钥")
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='simulation', fixed_model='org/fixed-idle' WHERE id=?`, fixedDisabledID); err != nil {
		t.Fatal(err)
	}

	// 1) orphanID 仅关联 stopped 历史部署 -> 可清理
	seedR29NodeAndDep(t, svc, "n-stopped", "http://example.test", "org/old", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?, status='stopped' WHERE node_id='n-stopped'`, orphanID); err != nil {
		t.Fatal(err)
	}
	// 2) sameModeActiveID 被 simulation 模式 running 部署引用 -> 跳过 +1
	seedR29NodeAndDep(t, svc, "n-sim-active", "http://example.test", "org/sim", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?, status='running' WHERE node_id='n-sim-active'`, sameModeActiveID); err != nil {
		t.Fatal(err)
	}
	// 3) crossModeActiveID 被 live 跨模式 starting 部署引用 -> 跳过 +1
	seedR29NodeAndDep(t, svc, "n-live-active", "http://example.test", "org/live", "openai-chat", "live", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?, status='starting' WHERE node_id='n-live-active'`, crossModeActiveID); err != nil {
		t.Fatal(err)
	}

	callPurge := func() (map[string]any, string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodDelete, "/api/gateway/keys/disabled", nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("DELETE /api/gateway/keys/disabled 应返 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("解析清理响应失败: %v", err)
		}
		return body, rec.Body.String()
	}

	// 第一次清理：部分删除 1 条 + 跳过 2 条（同模式 1 + 跨模式 1，不含无活跃部署的已停用固定密钥）
	res1, raw1 := callPurge()
	if _, hasKey := res1["skipped_active_count"]; !hasKey {
		t.Fatalf("响应缺少 skipped_active_count 字段: %s", raw1)
	}
	if res1["deleted_count"] != float64(1) || res1["skipped_active_count"] != float64(2) {
		t.Fatalf("首次清理期望 deleted_count=1 skipped_active_count=2，实际 %s", raw1)
	}
	if msg, _ := res1["message"].(string); !strings.Contains(msg, "2") || !strings.Contains(msg, "跳过") {
		t.Fatalf("存在跳过密钥时 message 应包含跳过数量说明，实际 %q", msg)
	}

	// 第二次清理：0 删除 + 2 跳过
	res2, raw2 := callPurge()
	if res2["deleted_count"] != float64(0) || res2["skipped_active_count"] != float64(2) {
		t.Fatalf("二次清理期望 deleted_count=0 skipped_active_count=2，实际 %s", raw2)
	}

	// 将同模式与跨模式活跃部署均停服后，第三次清理删掉剩余 2 条且 skipped_active_count 显式为 0
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status='stopped' WHERE node_id IN ('n-sim-active','n-live-active')`); err != nil {
		t.Fatal(err)
	}
	res3, raw3 := callPurge()
	if _, hasKey := res3["skipped_active_count"]; !hasKey {
		t.Fatalf("无跳过时响应也必须显式输出 skipped_active_count=0: %s", raw3)
	}
	if res3["deleted_count"] != float64(2) || res3["skipped_active_count"] != float64(0) {
		t.Fatalf("停服后清理期望 deleted_count=2 skipped_active_count=0，实际 %s", raw3)
	}
}
