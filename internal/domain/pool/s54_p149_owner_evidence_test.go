package pool

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestS54P149PlaceholderAndEmptyEndpointNoticesNeverAutoClosed 验证：
// 1）中文占位标签、显式 endpoint_is_label=true 标记、空端点结构化线索均绝不被 WinnerNoticesForSync、
//
//	CloseMissingWinnerNotices 或 ResolveWinnerNoticesForEndpoint 自动关闭；
//
// 2）上述告警仍会在显卡池列表展示，不被在池活跃卡静默过滤，且仅可由管理员人工确认关闭；
// 3）真实云端端点告警仍可按原有规则由同步正常核销。
func TestS54P149PlaceholderAndEmptyEndpointNoticesNeverAutoClosed(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, e.store, "acc-p149", "node-real", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='p149@example.test' WHERE id='acc-p149'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-real-gpu-999' WHERE id='node-real'`); err != nil {
		t.Fatal(err)
	}

	insertMeta := func(id string, meta map[string]any, at time.Time) {
		t.Helper()
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES(?,'system','racer.winner_unlocated','task-p149','warning','重启补查未定位',?,?)`,
			id, string(raw), at.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}

	noticeAt := now.Add(-5 * time.Minute)
	// 1. 历史遗留中文占位标签
	insertMeta("aud-p149-cli-label", map[string]any{"account_id": "acc-p149", "endpoint": "CLI 会话 peer", "mode": "live", "phase": "restart_peer_recheck"}, noticeAt)
	insertMeta("aud-p149-accel-label", map[string]any{"account_id": "acc-p149", "endpoint": "未定位的 T4 创建请求", "mode": "live", "phase": "restart_peer_recheck"}, noticeAt)
	insertMeta("aud-p149-generic-label", map[string]any{"account_id": "acc-p149", "endpoint": "未定位的创建请求", "mode": "live", "phase": "restart_peer_recheck"}, noticeAt)
	// 2. 显式标记 endpoint_is_label=true（即使文本为纯 ASCII）
	insertMeta("aud-p149-explicit-flag", map[string]any{"account_id": "acc-p149", "endpoint": "peer-session-ascii", "endpoint_is_label": true, "mode": "live"}, noticeAt)
	// 3. 新版 racer-resume 写入的空端点结构化线索（精准对齐 claim_label / account_alias / source_type / kind）
	insertMeta("aud-p149-empty-struct", map[string]any{
		"account_id":        "acc-p149",
		"account_alias":     "东京主力号",
		"endpoint":          "",
		"endpoint_is_label": true,
		"claim_label":       "CLI 会话 peer-empty",
		"source_type":       "restart_peer_recheck",
		"phase":             "restart_peer_recheck",
		"kind":              "cli",
		"mode":              "live",
	}, noticeAt)
	// 4. 对照组：真实云端端点（已不在云端）
	insertMeta("aud-p149-real-gone", map[string]any{"account_id": "acc-p149", "endpoint": "m-s-real-gone-123", "mode": "live"}, noticeAt)

	// 1) WinnerNoticesForSync 只能挑出真实云端端点，绝不能把占位标签或空端点交给同步或公开接口 GetAssignment。
	syncNotices, err := WinnerNoticesForSync(ctx, e.store.Reader(), "acc-p149", "p149@example.test", now)
	if err != nil {
		t.Fatalf("查询同步告警失败：%v", err)
	}
	if len(syncNotices) != 1 || syncNotices[0].NoticeID != "aud-p149-real-gone" {
		t.Fatalf("WinnerNoticesForSync 不应返回占位标签或空端点告警，实际=%+v", syncNotices)
	}

	// 2) 直接向 CloseMissingWinnerNotices 传入占位标签、空端点和真实缺失端点：仅真实缺失端点允许被自动关闭。
	tx, err := e.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	directEntries := []UnlocatedWinner{
		{NoticeID: "aud-p149-cli-label", Endpoint: "CLI 会话 peer"},
		{NoticeID: "aud-p149-accel-label", Endpoint: "未定位的 T4 创建请求"},
		{NoticeID: "aud-p149-generic-label", Endpoint: "未定位的创建请求"},
		{NoticeID: "aud-p149-explicit-flag", Endpoint: "peer-session-ascii"},
		{NoticeID: "aud-p149-empty-struct", Endpoint: ""},
		{NoticeID: "aud-p149-real-gone", Endpoint: "m-s-real-gone-123"},
	}
	visible := map[string]bool{"m-s-real-gpu-999": true}
	if err := CloseMissingWinnerNotices(ctx, tx, "acc-p149", "p149@example.test", directEntries, visible, now); err != nil {
		_ = tx.Rollback()
		t.Fatalf("CloseMissingWinnerNotices 返回错误：%v", err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"aud-p149-cli-label", "aud-p149-accel-label", "aud-p149-generic-label", "aud-p149-explicit-flag", "aud-p149-empty-struct"} {
		if s53Acked(t, e, id) {
			t.Fatalf("非真实云端端点/占位标签告警 %s 被 CloseMissingWinnerNotices 自动误关", id)
		}
	}
	if !s53Acked(t, e, "aud-p149-real-gone") {
		t.Fatal("真实云端缺失端点告警 aud-p149-real-gone 应被正常自动关闭")
	}

	// 3) ResolveWinnerNoticesForEndpoint 同样不得自动关闭占位标签或显式 endpoint_is_label 告警。
	tx2, err := e.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, ep := range []string{"CLI 会话 peer", "peer-session-ascii", ""} {
		if err := ResolveWinnerNoticesForEndpoint(ctx, tx2, "live", "acc-p149", ep, "不应误关", now); err != nil {
			_ = tx2.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx2.Commit(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"aud-p149-cli-label", "aud-p149-explicit-flag", "aud-p149-empty-struct"} {
		if s53Acked(t, e, id) {
			t.Fatalf("占位标签告警 %s 被 ResolveWinnerNoticesForEndpoint 自动误关", id)
		}
	}

	// 4) 显卡池列表仍须向管理员展示全部 5 条占位/空端点线索，且支持人工手动确认关闭。
	res := e.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
	var body struct {
		Alerts []UnlocatedWinner `json:"unlocated_winners"`
	}
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &body) != nil {
		t.Fatalf("读取显卡池列表失败：HTTP %d %s", res.Code, res.Body.String())
	}
	if len(body.Alerts) != 5 {
		t.Fatalf("期望显卡池保留展示 5 条未定位占位/结构化告警，实际 %d 条：%+v", len(body.Alerts), body.Alerts)
	}
	var foundClaim bool
	for _, a := range body.Alerts {
		if a.NoticeID == "aud-p149-empty-struct" {
			foundClaim = true
			if a.Endpoint != "CLI 会话 peer-empty" || !a.EndpointIsLabel || a.AccountID != "acc-p149" || a.AccountAlias != "东京主力号" || a.SourceType != "restart_peer_recheck" || a.Kind != "cli" {
				t.Fatalf("空端点结构化线索透传字段不完整：%+v", a)
			}
		}
	}
	if !foundClaim {
		t.Fatal("未在显卡池列表找到空端点结构化线索告警 aud-p149-empty-struct")
	}
	if ackRes := e.doJSON(t, http.MethodPost, "/api/pool/unlocated-winners/aud-p149-empty-struct/acknowledge", nil, true); ackRes.Code != http.StatusOK {
		t.Fatalf("管理员人工关闭空端点结构化告警失败：HTTP %d %s", ackRes.Code, ackRes.Body.String())
	}
	if !s53Acked(t, e, "aud-p149-empty-struct") {
		t.Fatal("人工确认后空端点结构化告警未落盘确认记录")
	}
}
