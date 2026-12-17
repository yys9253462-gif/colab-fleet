package pool

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// TestS54REV202LabelNoticesNeverFoldedOrBatchAcked 验证：
// 1）同账号多条同展示文案的空端点/占位标签告警（isLabelNotice==true）在 unlocatedWinners 中
//
//	必须按 NoticeID 独立展示，绝不按展示文本折叠吞没；
//
// 2）管理员确认关闭其中一条标签型告警时，仅核销目标 NoticeID，绝不连坐关闭同账号其余同名标签告警；
// 3）真实云端端点重复告警仍保持去重展示与按序清理旧重复行为，且绝不连坐关闭碰巧同文案的标签型告警。
func TestS54REV202LabelNoticesNeverFoldedOrBatchAcked(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 22, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	insertMeta := func(id string, meta map[string]any, at time.Time) {
		t.Helper()
		raw, err := json.Marshal(meta)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES(?,'system','racer.winner_unlocated','task-rev202','warning','',?,?)`,
			id, string(raw), at.UTC().Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
	}

	// 同账号两条独立空端点告警（均为「未定位的 T4 创建请求」）。
	insertMeta("aud-label-old", map[string]any{
		"account_id":        "acc-rev202",
		"endpoint":          "",
		"endpoint_is_label": true,
		"claim_label":       "未定位的 T4 创建请求",
		"mode":              "live",
	}, now.Add(-10*time.Minute))
	insertMeta("aud-label-new", map[string]any{
		"account_id":        "acc-rev202",
		"endpoint":          "",
		"endpoint_is_label": true,
		"claim_label":       "未定位的 T4 创建请求",
		"mode":              "live",
	}, now.Add(-2*time.Minute))

	// 同账号两条真实云端端点重复告警 + 一条同文本但显式 endpoint_is_label=true 的标签告警。
	insertMeta("aud-real-old", map[string]any{
		"account_id": "acc-rev202",
		"endpoint":   "m-s-real-202",
		"mode":       "live",
	}, now.Add(-15*time.Minute))
	insertMeta("aud-real-new", map[string]any{
		"account_id": "acc-rev202",
		"endpoint":   "m-s-real-202",
		"mode":       "live",
	}, now.Add(-3*time.Minute))
	insertMeta("aud-label-same-ep-text", map[string]any{
		"account_id":        "acc-rev202",
		"endpoint":          "m-s-real-202",
		"endpoint_is_label": true,
		"mode":              "live",
	}, now.Add(-20*time.Minute))

	fetchAlerts := func() []UnlocatedWinner {
		t.Helper()
		res := e.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
		var body struct {
			Alerts []UnlocatedWinner `json:"unlocated_winners"`
		}
		if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &body) != nil {
			t.Fatalf("读取显卡池列表失败：HTTP %d %s", res.Code, res.Body.String())
		}
		return body.Alerts
	}

	// 1) 应展示 4 条：aud-label-new、aud-label-old、aud-real-new（折叠 aud-real-old）、aud-label-same-ep-text。
	alerts := fetchAlerts()
	gotIDs := map[string]bool{}
	for _, a := range alerts {
		gotIDs[a.NoticeID] = true
	}
	for _, want := range []string{"aud-label-old", "aud-label-new", "aud-real-new", "aud-label-same-ep-text"} {
		if !gotIDs[want] {
			t.Fatalf("期望展示告警 %s，实际列表=%+v", want, alerts)
		}
	}
	if gotIDs["aud-real-old"] {
		t.Fatalf("同端点真实云端告警应去重保留最新条，不应重复展示 aud-real-old：%+v", alerts)
	}

	// 2) 管理员确认较新的标签型告警 aud-label-new，绝不可连坐关闭更早的 aud-label-old。
	if res := e.doJSON(t, http.MethodPost, "/api/pool/unlocated-winners/aud-label-new/acknowledge", nil, true); res.Code != http.StatusOK {
		t.Fatalf("关闭 aud-label-new 失败：HTTP %d %s", res.Code, res.Body.String())
	}
	if !s53Acked(t, e, "aud-label-new") {
		t.Fatal("aud-label-new 应已写入确认记录")
	}
	if s53Acked(t, e, "aud-label-old") {
		t.Fatal("关闭 aud-label-new 不得连坐关闭同账号同文案的另一条独立标签告警 aud-label-old")
	}

	// 3) 管理员确认真实端点告警 aud-real-new：连同旧重复 aud-real-old 一起关闭，但绝不连坐关闭同文本的标签告警 aud-label-same-ep-text。
	if res := e.doJSON(t, http.MethodPost, "/api/pool/unlocated-winners/aud-real-new/acknowledge", nil, true); res.Code != http.StatusOK {
		t.Fatalf("关闭 aud-real-new 失败：HTTP %d %s", res.Code, res.Body.String())
	}
	if !s53Acked(t, e, "aud-real-new") || !s53Acked(t, e, "aud-real-old") {
		t.Fatal("关闭真实端点最新告警应同时关闭更早的同端点重复告警")
	}
	if s53Acked(t, e, "aud-label-same-ep-text") {
		t.Fatal("关闭真实端点告警不得连坐关闭 endpoint_is_label=true 的标签型告警")
	}
}
