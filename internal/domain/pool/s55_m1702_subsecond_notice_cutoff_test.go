package pool

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

func seedRawCreatedNotice(t *testing.T, e *poolTestEnv, id, acc, ep, rawCreated string) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"account_id": acc, "endpoint": ep, "mode": "live"})
	if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
		VALUES(?,'system','racer.winner_unlocated','task-m1702','warning','',?,?)`, id, string(raw), rawCreated); err != nil {
		t.Fatal(err)
	}
}

// TestS55M1702WholeSecondNoticeConservativeCutoffProtection 验证 M17-02（S55-P2-42）：
// 1）ResolveWinnerNoticesForEndpoint 对整秒历史告警（无小数点）仅在严格早于 at.Truncate(time.Second) 时关闭，
//
//	防止冻结在同自然秒前半段（如 14:00:00.200Z）的核销截止时刻误关同秒后半段被截断为 14:00:00Z 的新告警；
//
// 2）带亚秒纳秒精度的告警仍按精确纳秒不晚于 at 判定；
// 3）保活回收、单卡核对、WinnerNoticesForSync 与 loadWinnerNoticesForScan 四条路径口径全部一致。
func TestS55M1702WholeSecondNoticeConservativeCutoffProtection(t *testing.T) {
	t.Run("ResolveWinnerNoticesForEndpoint区分整秒保守边界与纳秒精确边界", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		cutoff := time.Date(2026, 12, 18, 14, 0, 0, 200_000_000, time.UTC) // 14:00:00.200Z
		e.svc.SetNowFunc(func() time.Time { return cutoff })

		seedAccountAndColabNode(t, e.store, "acc-m1702-dir", "n-m1702-dir", 100, 1.96, cutoff.Add(-time.Hour).Format(time.RFC3339), "")

		seedRawCreatedNotice(t, e, "aud-prev-sec-whole", "acc-m1702-dir", "ep-m1702", "2026-12-18T13:59:59Z")
		seedRawCreatedNotice(t, e, "aud-same-sec-whole", "acc-m1702-dir", "ep-m1702", "2026-12-18T14:00:00Z")
		seedRawCreatedNotice(t, e, "aud-nano-before", "acc-m1702-dir", "ep-m1702", "2026-12-18T14:00:00.15Z")
		seedRawCreatedNotice(t, e, "aud-nano-equal", "acc-m1702-dir", "ep-m1702", "2026-12-18T14:00:00.2Z")
		seedRawCreatedNotice(t, e, "aud-nano-after", "acc-m1702-dir", "ep-m1702", "2026-12-18T14:00:00.7Z")

		tx, err := e.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ResolveWinnerNoticesForEndpoint(ctx, tx, "live", "acc-m1702-dir", "ep-m1702", "停机核销", cutoff); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		for _, tc := range []struct {
			id   string
			want bool
		}{
			{"aud-prev-sec-whole", true},
			{"aud-same-sec-whole", false},
			{"aud-nano-before", true},
			{"aud-nano-equal", true},
			{"aud-nano-after", false},
		} {
			if got := s53Acked(t, e, tc.id); got != tc.want {
				t.Fatalf("告警 %s 关闭状态=%v，期望=%v", tc.id, got, tc.want)
			}
		}
	})

	t.Run("保活回收与单卡核对同自然秒交叉绝不误关整秒在途新告警", func(t *testing.T) {
		for _, modePath := range []string{"keepalive", "reconcile"} {
			t.Run(modePath, func(t *testing.T) {
				e := newPoolTestEnv(t)
				ctx := t.Context()
				tStart := time.Date(2026, 12, 18, 14, 10, 0, 200_000_000, time.UTC) // 14:10:00.200Z
				cur := tStart
				e.svc.SetNowFunc(func() time.Time { return cur })

				seedAccountAndColabNode(t, e.store, "acc-m1702-race", "n-m1702-race", 100, 1.96, tStart.Add(-time.Hour).Format(time.RFC3339), "")
				if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-m1702-race' WHERE id='n-m1702-race'`); err != nil {
					t.Fatal(err)
				}
				// 前一秒整秒旧告警应正常关闭。
				seedRawCreatedNotice(t, e, "aud-old-prev-sec", "acc-m1702-race", "ep-m1702-race", "2026-12-18T14:09:59Z")

				injectSameSecondNotice := func() {
					// 模拟同自然秒后半段（14:10:00.700Z）重启补查落库但被整秒截断为 14:10:00Z 的新告警。
					cur = time.Date(2026, 12, 18, 14, 10, 0, 700_000_000, time.UTC)
					seedRawCreatedNotice(t, e, "aud-in-flight-whole-sec", "acc-m1702-race", "ep-m1702-race", "2026-12-18T14:10:00Z")
					cur = time.Date(2026, 12, 18, 14, 10, 2, 0, time.UTC)
				}

				if modePath == "keepalive" {
					e.svc.operator = &rev207KeepAliveOperator{
						fakePoolOperator: e.op,
						onPing: func(_ context.Context, _ KeepAliveRequest) (KeepAliveResult, error) {
							injectSameSecondNotice()
							return KeepAliveResult{SessionGone: true}, nil
						},
					}
					if _, err := e.svc.HeartbeatNode(ctx, "n-m1702-race", "admin"); err != nil {
						t.Fatal(err)
					}
				} else {
					e.svc.operator = &reconcileOperator{
						fakePoolOperator: *e.op,
						check: func(_, _ string) (bool, error) {
							injectSameSecondNotice()
							return true, nil
						},
					}
					if _, err := e.svc.ReconcileNode(ctx, "n-m1702-race", "admin"); err != nil {
						t.Fatal(err)
					}
				}

				if !s53Acked(t, e, "aud-old-prev-sec") {
					t.Fatalf("路径 %s 应正常关闭前一自然秒旧告警", modePath)
				}
				if s53Acked(t, e, "aud-in-flight-whole-sec") {
					t.Fatalf("路径 %s 误关了同自然秒后半段被整秒截断的在途新告警", modePath)
				}
			})
		}
	})

	t.Run("WinnerNoticesForSync与loadWinnerNoticesForScan同自然秒整秒告警保守保护", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		started := time.Date(2026, 12, 18, 14, 20, 0, 200_000_000, time.UTC) // 14:20:00.200Z

		seedAccountAndColabNode(t, e.store, "acc-m1702-sync", "n-m1702-sync", 100, 1.96, started.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET email='sync@example.test' WHERE id='acc-m1702-sync'`); err != nil {
			t.Fatal(err)
		}
		seedRawCreatedNotice(t, e, "aud-sync-prev-whole", "acc-m1702-sync", "ep-m1702-sync", "2026-12-18T14:19:59Z")
		seedRawCreatedNotice(t, e, "aud-sync-same-whole", "acc-m1702-sync", "ep-m1702-sync", "2026-12-18T14:20:00Z")
		seedRawCreatedNotice(t, e, "aud-sync-nano-before", "acc-m1702-sync", "ep-m1702-sync", "2026-12-18T14:20:00.1Z")

		syncList, err := WinnerNoticesForSync(ctx, e.store.Reader(), "acc-m1702-sync", "sync@example.test", started)
		if err != nil {
			t.Fatal(err)
		}
		gotSync := map[string]bool{}
		for _, item := range syncList {
			gotSync[item.NoticeID] = true
		}
		if !gotSync["aud-sync-prev-whole"] || !gotSync["aud-sync-nano-before"] || gotSync["aud-sync-same-whole"] {
			t.Fatalf("WinnerNoticesForSync 未保守拦截同自然秒整秒告警，实得=%v", gotSync)
		}

		snap, err := loadWinnerNoticesForScan(ctx, e.store.Reader(), "acc-m1702-sync", "sync@example.test", started)
		if err != nil {
			t.Fatal(err)
		}
		gotMissing := map[string]bool{}
		for _, item := range snap.forMissing {
			gotMissing[item.NoticeID] = true
		}
		gotByEp := map[string]bool{}
		for _, item := range snap.byEndpoint["ep-m1702-sync"] {
			gotByEp[item.notice.NoticeID] = true
		}
		if gotMissing["aud-sync-same-whole"] || gotByEp["aud-sync-same-whole"] {
			t.Fatalf("loadWinnerNoticesForScan 未保守拦截同自然秒整秒告警：missing=%v byEp=%v", gotMissing, gotByEp)
		}
		if !gotMissing["aud-sync-prev-whole"] || !gotMissing["aud-sync-nano-before"] || !gotByEp["aud-sync-prev-whole"] || !gotByEp["aud-sync-nano-before"] {
			t.Fatalf("loadWinnerNoticesForScan 漏收前一秒与早于截止的纳秒告警：missing=%v byEp=%v", gotMissing, gotByEp)
		}
	})
}
