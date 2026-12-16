package accounts

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type timedPlanAccount struct {
	now     time.Time
	balance float64
	delay   time.Duration
	stopped bool
}

func (p *timedPlanAccount) GetCCUInfo(context.Context, string) (*colab.CCUInfo, error) {
	if p.stopped {
		return &colab.CCUInfo{CurrentBalance: p.balance}, nil
	}
	return &colab.CCUInfo{CurrentBalance: p.balance, ConsumptionRateHourly: 12, AssignmentsCount: 1, Hardware: &colab.HardwareEligibility{EligibleGPUs: []string{"T4"}}}, nil
}
func (p *timedPlanAccount) ListAssignments(context.Context, string) ([]colab.ListedAssignment, error) {
	p.now = p.now.Add(p.delay)
	if p.stopped {
		return nil, nil
	}
	return []colab.ListedAssignment{{Endpoint: "fixture-live-account", Accelerator: "L4"}}, nil
}
func newTimedPlanAccount(t *testing.T) (*Service, *timedPlanAccount, string) {
	t.Helper()
	p := &timedPlanAccount{now: time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second), delay: 7 * time.Second}
	svc, _, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return p.now }), WithColabClientFactory(func(string) (ColabAPI, error) { return p, nil }))
	a, err := svc.CreateAccount(t.Context(), AccountCreateInput{Alias: "测试", Email: "fixture@example.invalid", Role: "compute", Tier: "free", CredentialsJSON: map[string]any{"access_token": "fixture", "expires_at": p.now.Add(time.Hour * 5).Format(time.RFC3339)}}, "test")
	if err != nil {
		t.Fatal(err)
	}
	return svc, p, a.ID
}
func readPlanCache(t *testing.T, s *Service, id string) entitlementCache {
	t.Helper()
	var raw string
	if err := s.store.Reader().QueryRow("SELECT colab_entitlements FROM accounts WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	return decodeEntitlements(raw)
}
func TestPlan49DebitBelongsToSample(t *testing.T) {
	s, p, id := newTimedPlanAccount(t)
	ctx := t.Context()
	base := p.now
	// 同一张卡持续使用，三段用量分别 2、3、4 CU；第二段到账 200，余额净增 197。
	for _, x := range []struct {
		minutes int
		balance float64
	}{{0, 300}, {10, 298}, {25, 495}, {45, 491}} {
		p.now = base.Add(time.Duration(x.minutes) * time.Minute)
		p.balance = x.balance
		if _, err := s.SyncAccount(ctx, id, "test"); err != nil {
			t.Fatal(err)
		}
	}
	for _, x := range []struct{ amount, offset int }{{2, 10}, {4, 45}} {
		var stamp string
		if err := s.store.Reader().QueryRow("SELECT created_at FROM ledger_records WHERE account_id=? AND cu_consumed=?", id, x.amount).Scan(&stamp); err != nil {
			t.Fatal(err)
		}
		if stamp != formatISOUTC(base.Add(time.Duration(x.offset)*time.Minute)) {
			t.Errorf("扣费 %d CU 未归属余额采样时刻", x.amount)
		}
	}
	for _, mode := range []string{"实时", "历史回放"} {
		t.Run(mode, func(t *testing.T) {
			c := readPlanCache(t, s, id)
			if mode == "历史回放" {
				c = entitlementCache{}
				if err := s.replayPlanHistory(ctx, id, &c, p.now); err != nil {
					t.Fatal(err)
				}
			}
			if c.ConflictAt != "" || len(c.RecentGrants) != 1 {
				t.Fatalf("到账未识别，冲突=%t 记录数=%d", c.ConflictAt != "", len(c.RecentGrants))
			}
			e := c.RecentGrants[0]
			if e.NetCU != 197 || e.UsageCU != 3 || !e.UsageEstimated || e.EstimatedCU != 200 || e.ObservedAt != formatISOUTC(base.Add(25*time.Minute)) {
				t.Fatal("上一段实扣不应叠加到本期", e)
			}
		})
	}
}

// 对只读连接上的一条指定查询返回与数据库超时相同的错误，其他语句仍在真实 SQLite 执行。
type oncePlanTimeout struct {
	base       driver.Driver
	dsn, match string
	hit        atomic.Bool
}
type oncePlanConn struct {
	driver.Conn
	parent *oncePlanTimeout
}

func (d *oncePlanTimeout) Connect(context.Context) (driver.Conn, error) {
	c, err := d.base.Open(d.dsn)
	if err != nil {
		return nil, err
	}
	return &oncePlanConn{c, d}, nil
}
func (c *oncePlanConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if strings.Contains(q, c.parent.match) && c.parent.hit.CompareAndSwap(false, true) {
		return nil, context.DeadlineExceeded
	}
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func (d *oncePlanTimeout) Driver() driver.Driver { return d.base }

func TestPlan49RetryReadFailure(t *testing.T) {
	for _, tc := range []struct {
		name, match string
		replay      bool
	}{
		{"区间流水", "SELECT created_at,cu_consumed,balance_adjustment_cu,note", false},
		{"区间审计", "SELECT action,created_at,metadata_json FROM audit_logs", false},
		{"历史回放", "SELECT action,created_at,metadata_json FROM audit_logs", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, p, id := newTimedPlanAccount(t)
			ctx := t.Context()
			base := p.now
			p.balance = 60
			if _, err := s.SyncAccount(ctx, id, "initial"); err != nil {
				t.Fatal(err)
			}
			prior := readPlanCache(t, s, id)
			if tc.replay {
				prior.PlanHistory = 0
				raw, _ := json.Marshal(prior)
				if _, err := s.store.SQL.Exec("UPDATE accounts SET colab_entitlements=? WHERE id=?", string(raw), id); err != nil {
					t.Fatal(err)
				}
			}
			original := s.store.ReadSQL
			fail := &oncePlanTimeout{base: s.store.SQL.Driver(), dsn: "file:" + filepath.ToSlash(s.store.DSN) + "?mode=ro", match: tc.match}
			s.store.ReadSQL = sql.OpenDB(fail)
			defer func() { s.store.ReadSQL.Close(); s.store.ReadSQL = original }()
			p.now = base.Add(15 * time.Minute)
			p.balance = 257
			got, err := s.SyncAccount(ctx, id, "test")
			if err != nil || got.Account.CUBalance != 257 || !fail.hit.Load() {
				t.Fatalf("应只让目标查询失败，余额同步不受影响，触发=%t err=%v", fail.hit.Load(), err)
			}
			c := readPlanCache(t, s, id)
			if c.LastBalanceAt != prior.LastBalanceAt || c.LastReportedBalance == nil || *c.LastReportedBalance != 60 || c.ConflictAt != "" || len(c.RecentGrants) != 0 {
				t.Error("短暂读库失败丢失原基线或产生永久冲突")
			}
			if c.HardwareCheckedAt != formatISOUTC(base.Add(15*time.Minute)) {
				t.Error("推测失败不应中断硬件刷新")
			}
			p.now = base.Add(35 * time.Minute)
			p.balance = 253
			if _, err = s.SyncAccount(ctx, id, "test"); err != nil {
				t.Fatal(err)
			}
			c = readPlanCache(t, s, id)
			if c.ConflictAt != "" || len(c.RecentGrants) != 1 || c.RecentGrants[0].EstimatedCU != 200 || c.RecentGrants[0].ObservedAt != formatISOUTC(base.Add(15*time.Minute)) || *c.LastReportedBalance != 253 {
				t.Errorf("下一次同步未准确恢复到账区间，冲突=%t 记录数=%d", c.ConflictAt != "", len(c.RecentGrants))
			}
		})
	}
}

func TestPlan49LegacyObservedDebit(t *testing.T) {
	s, p, id := newTimedPlanAccount(t)
	ctx := t.Context()
	base := p.now
	for _, x := range []struct {
		minutes int
		balance float64
	}{{0, 300}, {10, 298}, {25, 495}} {
		p.now = base.Add(time.Duration(x.minutes) * time.Minute)
		p.balance = x.balance
		if _, err := s.SyncAccount(ctx, id, "test"); err != nil {
			t.Fatal(err)
		}
	}
	// 固定旧版数据格式：账本迟于采样 7 秒，与审计里记录的实扣金额对应。
	if _, err := s.store.SQL.Exec("UPDATE ledger_records SET created_at=? WHERE account_id=? AND cu_consumed=2", formatISOUTC(base.Add(10*time.Minute+7*time.Second)), id); err != nil {
		t.Fatal(err)
	}
	var c entitlementCache
	if err := s.replayPlanHistory(ctx, id, &c, p.now); err != nil {
		t.Fatal(err)
	}
	if c.ConflictAt != "" || len(c.RecentGrants) != 1 || c.RecentGrants[0].EstimatedCU != 200 {
		t.Fatal("回放旧库时把前一笔实扣再次带入下一段")
	}
}

func TestPlan49IncompleteWindowDoesNotMarkConflict(t *testing.T) {
	s, st, _, _ := newTestEnv(t, core.ModeLive)
	now := time.Now().UTC().Truncate(time.Second)
	base := samplePlan(entitlementCache{}, now.Add(-time.Hour), 80, 0)
	base.PlanHistory = 1
	if _, err := st.SQL.Exec("WITH RECURSIVE seq(k) AS (SELECT 1 UNION ALL SELECT k+1 FROM seq WHERE k<24001) INSERT INTO ledger_records(id,account_id,gpu_type,cu_consumed,mode,note,created_at) SELECT 'test-'||k,'limited','G4',1,'live',?,? FROM seq", LiveBalanceSyncLedgerNotePrefix, formatISOUTC(now.Add(-time.Hour*6))); err != nil {
		t.Fatal(err)
	}
	c := decodeEntitlements(s.observeEntitlements(t.Context(), "limited", base, &colab.CCUInfo{CurrentBalance: 280}, now, false))
	if c.ConflictAt != "" {
		t.Fatal("达到读取上限不能写成数据冲突")
	}
	if len(c.RecentGrants) != 1 || c.RecentGrants[0].EstimatedCU != 200 {
		t.Fatal("窗口外的流水不应卡住到账判定")
	}
}

func TestPlan49StopSeenAfterSample(t *testing.T) {
	s, p, id := newTimedPlanAccount(t)
	base := p.now
	p.balance = 300
	if _, err := s.SyncAccount(t.Context(), id, "test"); err != nil {
		t.Fatal(err)
	}
	p.now, p.balance, p.stopped = base.Add(10*time.Minute), 298, true
	got, err := s.SyncAccount(t.Context(), id, "test")
	if err != nil {
		t.Fatal(err)
	}
	if got.CCUInfo.LoggedCUConsumed != 2 {
		t.Fatalf("清单晚到不能漏记消失卡实扣，实际 %v", got.CCUInfo.LoggedCUConsumed)
	}
	var at string
	if err := s.store.Reader().QueryRow("SELECT created_at FROM ledger_records WHERE account_id=? AND cu_consumed=2 AND node_id IS NOT NULL", id).Scan(&at); err != nil || at != formatISOUTC(base.Add(10*time.Minute)) {
		t.Fatal("消失卡的实扣应归回余额采样", err)
	}
}

func TestPlan49IdleSampleBeforeRetry(t *testing.T) {
	s, p, id := newTimedPlanAccount(t)
	base := p.now
	p.balance = 150
	if _, err := s.SyncAccount(t.Context(), id, "test"); err != nil {
		t.Fatal(err)
	}
	cached := samplePlan(entitlementCache{}, base.Add(time.Minute), 100, 0)
	p.now, p.balance = base.Add(15*time.Minute), 350
	if _, err := s.SyncAccount(t.Context(), id, "test"); err != nil {
		t.Fatal(err)
	}
	cached.PlanHistory = 0
	if err := s.replayPlanHistory(t.Context(), id, &cached, p.now); err != nil {
		t.Fatal(err)
	}
	if len(cached.RecentGrants) != 0 {
		t.Fatal("回放跳过了上次闲置采样，把 100 到 350 误认作 200 到账")
	}
}

func TestPlan49ConsecutiveReadFailure(t *testing.T) {
	s, p, id := newTimedPlanAccount(t)
	base := p.now
	p.stopped = true
	original := s.store.ReadSQL
	fail := &oncePlanTimeout{base: s.store.SQL.Driver(), dsn: "file:" + filepath.ToSlash(s.store.DSN) + "?mode=ro", match: "SELECT created_at,cu_consumed,balance_adjustment_cu,note"}
	s.store.ReadSQL = sql.OpenDB(fail)
	defer func() { s.store.ReadSQL.Close(); s.store.ReadSQL = original }()
	for i, b := range []float64{100, 110, 220, 310} {
		p.now, p.balance = base.Add(time.Duration(i)*10*time.Minute), b
		if i == 1 || i == 2 {
			fail.hit.Store(false)
		}
		if _, err := s.SyncAccount(t.Context(), id, "test"); err != nil {
			t.Fatal(err)
		}
		if i > 0 && !fail.hit.Load() {
			t.Fatal("没有注入超时")
		}
	}
	c := readPlanCache(t, s, id)
	if len(c.RecentGrants) != 0 || c.LastReportedBalance == nil || *c.LastReportedBalance != 310 {
		t.Fatal("连续重试不能跳过中间采样、拼出虚假的 200 到账")
	}
}
