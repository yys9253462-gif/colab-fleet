package ledger

import (
	"context"
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 直接按线上 JSON 字段取值，旧版本没有修订号时测试也能编译和报告失败。
type webhookRevisionView struct {
	SiteTitle string        `json:"site_title"`
	Revision  string        `json:"webhooks_revision"`
	Channels  []WebhookItem `json:"webhooks"`
}

func anotherWebhookClient(first *ledgerTestEnv) *ledgerTestEnv {
	second := *first
	second.svc = NewService(first.store, first.vault, first.svc.settings)
	second.router = chi.NewRouter()
	RegisterRoutes(humachi.New(second.router, huma.DefaultConfig("告警演练第二实例", "test")), second.svc, second.authSvc)
	return &second
}

func webhookRevisionRequest(t *testing.T, e *ledgerTestEnv, method string, body any, want int) webhookRevisionView {
	t.Helper()
	rec := e.doJSON(t, method, "/api/settings", body, true)
	if rec.Code != want {
		t.Fatalf("%s 设置实际 HTTP %d，期望 %d", method, rec.Code, want)
	}
	if want == http.StatusConflict {
		var failure struct{ Detail string }
		if json.Unmarshal(rec.Body.Bytes(), &failure) != nil || strings.TrimSpace(failure.Detail) == "" {
			t.Error("编辑冲突缺少可见说明")
		}
	}
	if want != http.StatusOK {
		return webhookRevisionView{}
	}
	var result webhookRevisionView
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.Revision == "" {
		t.Error("正常设置回执缺少可提交的告警修订号")
	}
	return result
}

func disabledRevisionFixtures() []WebhookItem {
	return []WebhookItem{
		{ID: "fixture-a", Name: "甲原名", Channel: "generic", Enabled: false, URL: "https://notice.example.invalid/rev/a"},
		{ID: "fixture-b", Name: "乙原名", Channel: "generic", Enabled: false, URL: "https://notice.example.invalid/rev/b"},
	}
}

func TestWebhookRevisionProtectsIndependentEditors(t *testing.T) {
	a := newLedgerTestEnv(t)
	b := anotherWebhookClient(a)
	fixed := func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }
	a.svc.SetNowFunc(fixed)
	b.svc.SetNowFunc(fixed)
	initial := webhookRevisionRequest(t, a, http.MethodGet, nil, 200)
	otherInitial := webhookRevisionRequest(t, b, http.MethodGet, nil, 200)
	if initial.Revision != otherInitial.Revision || initial.Channels == nil || len(initial.Channels) != 0 {
		t.Fatal("没有配置行时两实例应该得到相同的初始修订和空数组")
	}
	// 旧客户端仍可以整体设置列表，无条件保存也必须推进修订号。
	seed := webhookRevisionRequest(t, a, http.MethodPatch, map[string]any{"webhooks": disabledRevisionFixtures()}, 200)
	if seed.Revision == initial.Revision {
		t.Error("旧客户端保存后修订号没有变化")
	}
	first := webhookRevisionRequest(t, a, http.MethodGet, nil, 200)
	second := webhookRevisionRequest(t, b, http.MethodGet, nil, 200)
	if first.Revision != second.Revision || len(first.Channels) != 2 || len(second.Channels) != 2 {
		t.Fatal("两页未从同一已提交清单开始")
	}
	first.Channels[0].Name = "甲新名"
	saved := webhookRevisionRequest(t, a, http.MethodPatch, map[string]any{"expected_webhooks_revision": first.Revision, "webhooks": first.Channels}, 200)
	if saved.Revision == first.Revision {
		t.Error("同一秒内的独立保存仍须产生新修订号")
	}

	second.Channels[1].Name = "乙新名"
	webhookRevisionRequest(t, b, http.MethodPatch, map[string]any{"expected_webhooks_revision": second.Revision, "webhooks": second.Channels, "site_title": "不应覆盖站名"}, 409)
	reread := webhookRevisionRequest(t, b, http.MethodGet, nil, 200)
	if !reflect.DeepEqual(reread, saved) {
		t.Fatal("冲突请求仍改变了通道、修订号或一同提交的站名")
	}
	if reread.Channels[0].Name != "甲新名" || reread.Channels[1].Name != "乙原名" {
		t.Fatal("第一次确认的改名未保留")
	}
	reread.Channels[1].Name = "乙新名"
	retried := webhookRevisionRequest(t, b, http.MethodPatch, map[string]any{"expected_webhooks_revision": reread.Revision, "webhooks": reread.Channels}, 200)
	if retried.Revision == reread.Revision || retried.Channels[0].Name != "甲新名" || retried.Channels[1].Name != "乙新名" {
		t.Fatal("按最新修订重试后两项改名未共同保留")
	}
	ordinary := webhookRevisionRequest(t, a, http.MethodPatch, map[string]any{"site_title": "普通站名"}, 200)
	if ordinary.Revision != retried.Revision {
		t.Error("仅更新普通设置改变了告警修订号")
	}
	// 即使内容恢复到最初的空清单，也不能让之前缓存的初始版本重新有效。
	empty := webhookRevisionRequest(t, b, http.MethodPatch, map[string]any{"webhooks": []WebhookItem{}}, 200)
	if empty.Channels == nil || len(empty.Channels) != 0 || empty.Revision == ordinary.Revision || empty.Revision == initial.Revision {
		t.Error("清空后应返回空数组与未使用过的新修订号")
	}
	webhookRevisionRequest(t, a, http.MethodPatch, map[string]any{"expected_webhooks_revision": initial.Revision, "webhooks": disabledRevisionFixtures()}, 409)
	after := webhookRevisionRequest(t, b, http.MethodGet, nil, 200)
	if !reflect.DeepEqual(after, empty) {
		t.Fatal("旧初始版本重新写入了已经清空的通道")
	}
}

func TestWebhookRevisionBootstrapsExistingUnversionedList(t *testing.T) {
	a := newLedgerTestEnv(t)
	b := anotherWebhookClient(a)
	// 模拟旧发行写出的通道行，库内没有独立的修订记录。
	ciphertext, err := a.vault.Encrypt("https://notice.example.invalid/rev/legacy")
	if err != nil {
		t.Fatal("无法准备演练地址")
	}
	raw, err := json.Marshal([]storedWebhookItem{{ID: "fixture-legacy", Name: "旧演练", Channel: "generic", Enabled: false, URLEncrypted: ciphertext, URLMasked: "https://notice.example.invalid/***"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at)
		VALUES('webhooks',?,'') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, string(raw)); err != nil {
		t.Fatal(err)
	}
	view := webhookRevisionRequest(t, a, http.MethodGet, nil, 200)
	next := webhookRevisionRequest(t, b, http.MethodGet, nil, 200)
	if view.Revision != next.Revision || len(next.Channels) != 1 {
		t.Fatal("无修订旧库两次读取不一致")
	}
	next.Channels[0].Name = "更名后"
	saved := webhookRevisionRequest(t, b, http.MethodPatch, map[string]any{"expected_webhooks_revision": next.Revision, "webhooks": next.Channels}, 200)
	if saved.Revision == view.Revision || saved.Channels[0].Name != "更名后" {
		t.Fatal("旧库首次有条件保存没有成功建立新修订")
	}
}

func TestWebhookRevisionAndOtherSettingsRollBackTogether(t *testing.T) {
	e := newLedgerTestEnv(t)
	original := webhookRevisionRequest(t, e, http.MethodPatch, map[string]any{"site_title": "原站名", "webhooks": disabledRevisionFixtures()}, 200)
	// 真实数据库约束拒绝同一 PATCH 中的站名。仅替换该用例的临时表，SQLite 与 PG 均可回放。
	for _, query := range []string{
		"ALTER TABLE system_settings RENAME TO fixture_original_settings",
		`CREATE TABLE system_settings(key TEXT NOT NULL,value_json TEXT NOT NULL,updated_at TEXT NOT NULL,
			CONSTRAINT fixture_revision_pk PRIMARY KEY(key),CHECK(key<>'site_title' OR value_json<>'"演练拒绝"'))`,
		"INSERT INTO system_settings(key,value_json,updated_at) SELECT key,value_json,updated_at FROM fixture_original_settings",
	} {
		if _, err := e.store.SQL.ExecContext(t.Context(), query); err != nil {
			t.Fatal(err)
		}
	}
	change := append([]WebhookItem(nil), original.Channels...)
	change[0].Name = "不应提交的名称"
	webhookRevisionRequest(t, e, http.MethodPatch, map[string]any{"expected_webhooks_revision": original.Revision, "site_title": "演练拒绝", "webhooks": change}, 500)
	after := webhookRevisionRequest(t, e, http.MethodGet, nil, 200)
	if !reflect.DeepEqual(after, original) {
		t.Fatal("事务失败后告警清单、修订或其他字段发生变化")
	}
	change[0].Name = "重新保存"
	saved := webhookRevisionRequest(t, e, http.MethodPatch, map[string]any{"expected_webhooks_revision": original.Revision, "webhooks": change}, 200)
	if saved.Revision == original.Revision || saved.Channels[0].Name != "重新保存" {
		t.Fatal("失败后原有修订应仍能成功重试")
	}
}

func TestConcurrentWebhookEditsAdmitOneExpectedRevision(t *testing.T) {
	a := newLedgerTestEnv(t)
	b := anotherWebhookClient(a)
	start := webhookRevisionRequest(t, a, http.MethodPatch, map[string]any{"webhooks": disabledRevisionFixtures()}, 200)
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	gate, err := a.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	var gatePID int
	if a.store.Dialect == db.DialectPostgres {
		if err := gate.QueryRowContext(ctx, "SELECT pg_backend_pid()").Scan(&gatePID); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := gate.ExecContext(ctx, "UPDATE system_settings SET updated_at=updated_at WHERE key='webhooks'"); err != nil {
		t.Fatal(err)
	}
	before := a.store.SQL.Stats().WaitCount
	type receipt struct{ index, code int }
	done := make(chan receipt, 2)
	for i, e := range []*ledgerTestEnv{a, b} {
		change := append([]WebhookItem(nil), start.Channels...)
		change[i].Name = "并发改名"
		go func() {
			result := e.doJSON(t, http.MethodPatch, "/api/settings", map[string]any{"expected_webhooks_revision": start.Revision, "webhooks": change}, true)
			done <- receipt{i, result.Code}
		}()
	}
	for {
		waiting := int(a.store.SQL.Stats().WaitCount - before)
		if gatePID != 0 {
			// 同一行的第二个更新可能排在第一个请求之后，沿实际阻塞关系计数。
			if err := a.store.Reader().QueryRowContext(ctx, `WITH RECURSIVE blocked(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE ?=ANY(pg_blocking_pids(pid))
				UNION SELECT p.pid FROM pg_stat_activity p JOIN blocked b ON b.pid=ANY(pg_blocking_pids(p.pid))
			) SELECT COUNT(*) FROM blocked`, gatePID).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if waiting >= 2 {
			break
		}
		select {
		case r := <-done:
			t.Fatalf("待写请求在释放事务前返回 HTTP %d", r.code)
		case <-ctx.Done():
			t.Fatal("两项保存没有进入数据库等待")
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err := gate.Rollback(); err != nil {
		t.Fatal(err)
	}
	winner, conflicts := -1, 0
	for range 2 {
		select {
		case r := <-done:
			switch r.code {
			case http.StatusOK:
				winner = r.index
			case http.StatusConflict:
				conflicts++
			default:
				t.Errorf("并发保存得到意外 HTTP %d", r.code)
			}
		case <-ctx.Done():
			t.Fatal("释放写事务后仍未收到保存回执")
		}
	}
	if winner < 0 || conflicts != 1 {
		t.Fatalf("相同预期修订只能成功一次，冲突回执 %d", conflicts)
	}
	finally := webhookRevisionRequest(t, a, http.MethodGet, nil, 200)
	if finally.Revision == start.Revision || len(finally.Channels) != 2 || finally.Channels[winner].Name != "并发改名" ||
		finally.Channels[1-winner].Name != start.Channels[1-winner].Name {
		t.Fatal("数据库最终清单与成功请求不一致")
	}
}
