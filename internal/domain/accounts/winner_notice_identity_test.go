package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type noticePublicFixture struct {
	stagedSyncResponse
	called   int
	behavior string
}

func (a *noticePublicFixture) GetAssignment(_ context.Context, _ string, endpoint string) (*colab.ListedAssignment, error) {
	a.called++
	switch a.behavior {
	case "清单漏列":
		return &colab.ListedAssignment{Endpoint: endpoint, Accelerator: "T4"}, nil
	case "单查失败":
		return nil, errors.New("读取失败")
	case "返回别的端点":
		return &colab.ListedAssignment{Endpoint: "another", Accelerator: "T4"}, nil
	}
	return nil, nil
}

func addNotice44(t *testing.T, st *db.Store, id, acc, ep, owner string, at time.Time) string {
	t.Helper()
	m := map[string]string{"account_id": acc, "endpoint": ep, "mode": "live"}
	if owner != "" {
		m["owner"] = owner
	}
	raw, _ := json.Marshal(m)
	if _, err := st.SQL.Exec(`INSERT INTO audit_logs(id,action,resource,status,metadata_json,created_at) VALUES(?,'racer.winner_unlocated','task','warning',?,?)`, id, string(raw), at.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestR44PublicWinnerNeedsEndpointConfirmation(t *testing.T) {
	for _, kind := range []string{"清单漏列", "单查失败", "返回别的端点", "确认消失"} {
		t.Run(kind, func(t *testing.T) {
			fx := &noticePublicFixture{stagedSyncResponse: stagedSyncResponse{unavailable: true}, behavior: kind}
			svc, st, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
			acc := managedAccount(t, svc, "notice")
			addNotice44(t, st, "n1", acc, "mine", "", time.Now().Add(-time.Minute))
			addNotice44(t, st, "n2", acc, "mine", "", time.Now().Add(-2*time.Minute))
			addNotice44(t, st, "n3", acc, "old-owner", core.HashToken("other@example.invalid"), time.Now().Add(-time.Minute))
			_, err := svc.SyncAccount(t.Context(), acc, "test")
			if err != nil && kind != "单查失败" && kind != "返回别的端点" {
				t.Fatal("同步失败", err)
			}
			var closed int
			if err := st.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='pool.winner_reviewed'").Scan(&closed); err != nil {
				t.Fatal(err)
			}
			expected := 0
			if kind == "确认消失" {
				expected = 2
			}
			if fx.called != 1 || closed != expected {
				t.Errorf("公开接口端点补查 %d 次，自动关闭 %d 条，期望 %d 条", fx.called, closed, expected)
			}
		})
	}
}

func TestR44OldWinnerSurvivesEmailChange(t *testing.T) {
	fx := stagedSyncResponse{balance: 100}
	owner := &entitlementOAuth{email: "original@example.invalid"}
	svc, st, _, _ := newTestEnv(t, core.ModeLive,
		WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }),
		WithOAuthClientFactory(func(colab.OAuthConfig, string) (OAuthAPI, error) { return owner, nil }))
	ctx := t.Context()
	a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "登记", Email: "original@example.invalid", Tier: "pro", Role: "compute", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	old := addNotice44(t, st, "historic", a.ID, "gone", "", time.Now().Add(-time.Hour))
	updated := "edited@example.invalid"
	if _, err = svc.UpdateAccount(ctx, a.ID, AccountUpdateInput{Email: &updated, ConfirmNodeOwnerChange: true}, "admin"); err != nil {
		t.Fatal(err)
	}
	addNotice44(t, st, "present", a.ID, "new", core.HashToken(updated), time.Now().Add(-time.Second))
	if _, err = svc.SyncAccount(ctx, a.ID, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatal("登记邮箱变化后不得使用旧身份关闭提醒", err)
	}
	var closed int
	if err = st.Reader().QueryRow(`SELECT count(*) FROM audit_logs WHERE action='pool.winner_reviewed' AND resource IN ('historic','present')`).Scan(&closed); err != nil || closed != 0 {
		t.Fatal("未核实授权身份就关闭了提醒", err)
	}
	owner.email = updated
	if _, err = svc.SyncAccount(ctx, a.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	var prev, next, boundary int
	var raw string
	if err = st.Reader().QueryRow(`SELECT (SELECT COUNT(*) FROM audit_logs WHERE action='pool.winner_reviewed' AND resource='historic'), (SELECT COUNT(*) FROM audit_logs WHERE action='pool.winner_reviewed' AND resource='present'),(SELECT COUNT(*) FROM audit_logs WHERE action='account.registered_email_changed' AND resource=?),metadata_json FROM audit_logs WHERE id='historic'`, a.ID).Scan(&prev, &next, &boundary, &raw); err != nil {
		t.Fatal(err)
	}
	if prev != 0 || next != 1 || boundary != 1 || raw != old {
		t.Errorf("旧身份关闭 %d 条，新身份关闭 %d 条，变更审计 %d 条，原记录保留 %t", prev, next, boundary, raw == old)
	}
}

func TestR44NoticeCreatedDuringSyncSurvivesClockSkew(t *testing.T) {
	fx := &stagedSyncResponse{balance: 100}
	svc, st, _, _ := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return fx, nil }))
	ctx := t.Context()
	a, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "同端点", Email: "snapshot@example.invalid", Tier: "pro", Role: "compute", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)}}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	addNotice44(t, st, "old", a.ID, "missing", "", time.Now().Add(-time.Hour))
	fx.wait = func(context.Context) error {
		addNotice44(t, st, "new", a.ID, "missing", "", time.Now().Add(-time.Second))
		return nil
	}
	if _, err := svc.SyncAccount(ctx, a.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := st.Reader().QueryRow("SELECT COUNT(*) FROM audit_logs WHERE action='pool.winner_reviewed' AND resource='new'").Scan(&n); err != nil || n != 0 {
		t.Errorf("清单请求期间到达的新告警被较早快照关闭 %d 条", n)
	}
}
