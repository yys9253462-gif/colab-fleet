package gateway

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P245PruneRequestsAbortsOnModeReadError 验证 P2-45：
// 演练模式下清理网关历史流水时，若读取运行模式失败必须立即中止返回错误，
// 绝不静默回退默认生产模式并跨模式误删生产历史流水。
func TestS54P245PruneRequestsAbortsOnModeReadError(t *testing.T) {
	// 默认模式刻意设为 live，库内生效模式切换为 simulation，复现跨模式误删窗口。
	svc, store, r, adminTok, _ := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := t.Context()

	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES('runtime_mode','"simulation"',?) ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, core.UTCNowISO()); err != nil {
		t.Fatalf("写入演练模式配置失败: %v", err)
	}

	expiredAt := time.Now().UTC().Add(-60 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	recentAt := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02T15:04:05Z")
	insertLog := func(id, mode, createdAt string) {
		t.Helper()
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_requests (
			id, protocol, model, node_id, key_id, routing_strategy, status_code,
			prompt_tokens, completion_tokens, latency_ms, mode, error_message, created_at
		) VALUES (?, 'openai-chat', 'demo/model', 'n1', 'k1', 'lowest_latency', 200, 10, 5, 20, ?, '', ?)`,
			id, mode, createdAt); err != nil {
			t.Fatalf("写入测试流水 %s 失败: %v", id, err)
		}
	}
	insertLog("gwr-live-old", "live", expiredAt)
	insertLog("gwr-sim-old", "simulation", expiredAt)
	insertLog("gwr-sim-new", "simulation", recentAt)

	// 1. 模拟读取运行模式表异常（仅暂移 system_settings，不影响 gateway_requests 与管理员会话）
	if _, err := store.SQL.ExecContext(ctx, `ALTER TABLE system_settings RENAME TO tmp_broken_settings`); err != nil {
		t.Fatalf("模拟运行模式表异常失败: %v", err)
	}

	deleted, err := svc.PruneRequests(ctx, 30)
	if err == nil || deleted != 0 {
		t.Fatalf("运行模式读库失败时 PruneRequests 必须中止报错且零删除，实际 deleted=%d err=%v", deleted, err)
	}
	req := httptest.NewRequest(http.MethodDelete, "/api/gateway/requests/prune?older_than_days=30", nil)
	req.Header.Set("Authorization", "Bearer "+adminTok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("运行模式读库失败时清理接口应返 500，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	var liveCount, simCount int
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE mode='live'`).Scan(&liveCount); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE mode='simulation'`).Scan(&simCount); err != nil {
		t.Fatal(err)
	}
	if liveCount != 1 || simCount != 2 {
		t.Fatalf("读模式异常后生产与演练流水必须均完整保留，实际 live=%d sim=%d", liveCount, simCount)
	}

	// 2. 恢复运行模式表后，确认演练模式正常仅清理超期演练流水，不碰生产流水与未超期流水
	if _, err := store.SQL.ExecContext(ctx, `ALTER TABLE tmp_broken_settings RENAME TO system_settings`); err != nil {
		t.Fatalf("恢复运行模式表失败: %v", err)
	}
	deleted, err = svc.PruneRequests(ctx, 30)
	if err != nil || deleted != 1 {
		t.Fatalf("恢复后演练模式应精确清理 1 条超期演练流水，实际 deleted=%d err=%v", deleted, err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE mode='live'`).Scan(&liveCount); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE mode='simulation'`).Scan(&simCount); err != nil {
		t.Fatal(err)
	}
	if liveCount != 1 || simCount != 1 {
		t.Fatalf("演练清理不应误删生产流水或近期流水，实际 live=%d sim=%d", liveCount, simCount)
	}
}
