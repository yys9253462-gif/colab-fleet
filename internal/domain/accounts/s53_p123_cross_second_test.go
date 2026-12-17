package accounts

import (
	"context"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// P1-23：同一次同步在采样秒之后写入的冲回与余额调整，归属该采样，不能污染下一期套餐窗口。
func TestS53P123SameSyncReconcileProductsStayWithSample(t *testing.T) {
	for _, tc := range []struct {
		name, note    string
		paid, adjust  float64
		offsetSeconds int
		wantUncertain bool
	}{
		{"同轮停机估算冲回", settlementOffsetNotePrefix + "（测试）", -2, 0, 2, false},
		{"同轮账号余额调整", "账号余额调整（测试）", 0, -1.5, 2, false},
		// 同步完成之后才出现的停机估算仍属于下一期，必须保持不确定。
		{"同步之后的停机估算", settlementNotePrefix + "补记（测试）", 3, 0, 600, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			s, store, _, _ := newTestEnv(t, core.ModeLive)
			a, err := s.CreateAccount(ctx, AccountCreateInput{Alias: "p123", Email: "p123@example.invalid", CUBalance: 100}, "test")
			if err != nil {
				t.Fatal(err)
			}
			sampled := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			finished := sampled.Add(3 * time.Second)
			posted := sampled.Add(time.Duration(tc.offsetSeconds) * time.Second)
			if _, err := store.SQL.Exec(`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
				VALUES ('aud-p123','test','account.sync_live',?,'ok','',?,?)`, a.ID,
				`{"assignments_count":0,"balance_unavailable":false,"current_balance":100,"observed_at":"`+formatISOUTC(sampled)+`","consumption_rate_hourly":0,"logged_cu_consumed":0}`,
				formatISOUTC(finished)); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec(`INSERT INTO ledger_records (id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,balance_adjustment_cu,mode,note,created_at)
				VALUES ('led-p123',?,'p123',NULL,'L4',0,?,?,'live',?,?)`, a.ID, tc.paid, tc.adjust, tc.note, formatISOUTC(posted)); err != nil {
				t.Fatal(err)
			}
			balance := 100.0
			c := entitlementCache{}
			c.LastBalanceAt, c.LastReportedBalance = formatISOUTC(sampled), &balance
			if err := s.readPlanInterval(ctx, a.ID, &c, 300, sampled.Add(105*time.Minute)); err != nil {
				t.Fatal(err)
			}
			if c.pending.uncertain != tc.wantUncertain {
				t.Fatalf("uncertain=%v want=%v", c.pending.uncertain, tc.wantUncertain)
			}
		})
	}
}
