package pool

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func seedP207Notice(t *testing.T, e *poolTestEnv, id, acc, ep, ownerEmail string, at time.Time) {
	t.Helper()
	meta := map[string]string{"account_id": acc, "endpoint": ep, "mode": "live"}
	if ownerEmail != "" {
		meta["owner"] = core.HashToken(ownerEmail)
	}
	raw, _ := json.Marshal(meta)
	if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
		VALUES(?,'system','racer.winner_unlocated','task-p207','warning','',?,?)`,
		id, string(raw), at.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

func seedP207EmailChanged(t *testing.T, e *poolTestEnv, acc string, at time.Time) {
	t.Helper()
	if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
		VALUES(?,'admin','account.registered_email_changed',?,'ok','换绑登记邮箱','{}',?)`,
		"aud-email-chg-"+acc+"-"+at.Format("150405"), acc, at.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatal(err)
	}
}

// TestS54P207ResolveWinnerNoticesRespectsOwnerAndEmailChangeBoundary 验证：
// 账号换绑登记邮箱后，ResolveWinnerNoticesForEndpoint 及依赖它的保活回收、单卡核对、
// 释放停机与离线扫描均严守邮箱归属哈希与 account.registered_email_changed 时间边界，
// 绝不误关原邮箱名下（带旧 owner 或换绑前无 owner）的未定位胜卡告警。
func TestS54P207ResolveWinnerNoticesRespectsOwnerAndEmailChangeBoundary(t *testing.T) {
	t.Run("直接调用按邮箱归属与换绑时间防线过滤", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return t0 })

		seedAccountAndColabNode(t, e.store, "acc-p207", "n-p207", 100, 1.96, t0.Add(-2*time.Hour).Format(time.RFC3339), "")
		// 原邮箱期间产生带旧 owner 和无 owner 两条同端点告警，随后换绑为新邮箱，再产生两条新邮箱告警。
		seedP207Notice(t, e, "n-old-owner", "acc-p207", "m-s-ep-207", "old@example.test", t0.Add(-30*time.Minute))
		seedP207Notice(t, e, "n-old-legacy", "acc-p207", "m-s-ep-207", "", t0.Add(-25*time.Minute))
		seedP207EmailChanged(t, e, "acc-p207", t0.Add(-20*time.Minute))
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='new@example.test' WHERE id='acc-p207'`); err != nil {
			t.Fatal(err)
		}
		seedP207Notice(t, e, "n-new-owner", "acc-p207", "m-s-ep-207", "new@example.test", t0.Add(-10*time.Minute))
		seedP207Notice(t, e, "n-new-after-change", "acc-p207", "m-s-ep-207", "", t0.Add(-5*time.Minute))

		tx, err := e.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ResolveWinnerNoticesForEndpoint(ctx, tx, "live", "acc-p207", "m-s-ep-207", "停机核销", t0); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		if s53Acked(t, e, "n-old-owner") {
			t.Fatal("换绑后误关了携带原邮箱 owner 摘要的旧告警")
		}
		if s53Acked(t, e, "n-old-legacy") {
			t.Fatal("换绑后误关了换绑边界之前无 owner 历史告警")
		}
		if !s53Acked(t, e, "n-new-owner") {
			t.Fatal("归属新邮箱且携带新 owner 摘要的告警应被正常关闭")
		}
		if !s53Acked(t, e, "n-new-after-change") {
			t.Fatal("晚于换绑边界的无 owner 告警应被正常关闭")
		}
	})

	t.Run("保活回收与单卡核对和停机路径均不穿透换绑防线", func(t *testing.T) {
		for _, pathName := range []string{"keepalive_session_gone", "reconcile_vanished", "stop_node"} {
			t.Run(pathName, func(t *testing.T) {
				e := newPoolTestEnv(t)
				ctx := t.Context()
				t0 := time.Date(2026, 12, 17, 11, 0, 0, 0, time.UTC)
				e.svc.SetNowFunc(func() time.Time { return t0 })

				seedAccountAndColabNode(t, e.store, "acc-p207-p", "n-p207-p", 100, 1.96, t0.Add(-2*time.Hour).Format(time.RFC3339), "")
				if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-p207-ep' WHERE id='n-p207-p'`); err != nil {
					t.Fatal(err)
				}
				seedP207Notice(t, e, "old-owner-"+pathName, "acc-p207-p", "m-s-p207-ep", "old@example.test", t0.Add(-30*time.Minute))
				seedP207Notice(t, e, "old-legacy-"+pathName, "acc-p207-p", "m-s-p207-ep", "", t0.Add(-25*time.Minute))
				seedP207EmailChanged(t, e, "acc-p207-p", t0.Add(-20*time.Minute))
				if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='new@example.test' WHERE id='acc-p207-p'`); err != nil {
					t.Fatal(err)
				}
				seedP207Notice(t, e, "new-owner-"+pathName, "acc-p207-p", "m-s-p207-ep", "new@example.test", t0.Add(-5*time.Minute))

				switch pathName {
				case "keepalive_session_gone":
					e.op.keepAliveResult = KeepAliveResult{SessionGone: true}
					if _, err := e.svc.HeartbeatNode(ctx, "n-p207-p", "admin"); err != nil {
						t.Fatal(err)
					}
				case "reconcile_vanished":
					e.svc.operator = &reconcileOperator{
						fakePoolOperator: *e.op,
						check:            func(string, string) (bool, error) { return true, nil },
					}
					if _, err := e.svc.ReconcileNode(ctx, "n-p207-p", "admin"); err != nil {
						t.Fatal(err)
					}
				case "stop_node":
					if _, err := e.svc.StopNode(ctx, "n-p207-p", StopNodeRequest{Force: true}, "admin"); err != nil {
						t.Fatal(err)
					}
				}

				if s53Acked(t, e, "old-owner-"+pathName) || s53Acked(t, e, "old-legacy-"+pathName) {
					t.Fatalf("路径 %s 穿透换绑防线误关了原邮箱告警", pathName)
				}
				if !s53Acked(t, e, "new-owner-"+pathName) {
					t.Fatalf("路径 %s 未关闭归属当前新邮箱的告警", pathName)
				}
			})
		}
	})

	t.Run("离线二次确认扫描不穿透换绑防线", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return t0 })

		seedAccountAndColabNode(t, e.store, "acc-p207-v", "n-p207-v", 100, 1.96, t0.Add(-2*time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-p207-v' WHERE id='n-p207-v'`); err != nil {
			t.Fatal(err)
		}
		seedP207Notice(t, e, "old-owner-vanish", "acc-p207-v", "m-s-p207-v", "old@example.test", t0.Add(-30*time.Minute))
		seedP207Notice(t, e, "old-legacy-vanish", "acc-p207-v", "m-s-p207-v", "", t0.Add(-25*time.Minute))
		seedP207EmailChanged(t, e, "acc-p207-v", t0.Add(-20*time.Minute))
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='new@example.test' WHERE id='acc-p207-v'`); err != nil {
			t.Fatal(err)
		}
		seedP207Notice(t, e, "new-owner-vanish", "acc-p207-v", "m-s-p207-v", "new@example.test", t0.Add(-5*time.Minute))

		e.svc.operator = &reconcileOperator{
			fakePoolOperator: *e.op,
			check:            func(string, string) (bool, error) { return true, nil },
		}
		candidates, err := e.svc.scanCandidates(ctx, "acc-p207-v", "live")
		if err != nil {
			t.Fatal(err)
		}
		if err := e.svc.markVanishedCloudNodes(ctx, "acc-p207-v", "live", candidates, map[string]bool{}, "admin"); err != nil {
			t.Fatal(err)
		}
		if s53Acked(t, e, "old-owner-vanish") || s53Acked(t, e, "old-legacy-vanish") {
			t.Fatal("离线扫描穿透换绑防线误关了原邮箱告警")
		}
		if !s53Acked(t, e, "new-owner-vanish") {
			t.Fatal("离线扫描未关闭归属当前新邮箱的告警")
		}
	})

	_ = context.Background()
}
