package ledger

import (
	"testing"
	"time"
)

func TestAccountSpendKeepsOneGroupAcrossRenames(t *testing.T) {
	e := newLedgerTestEnv(t)
	e.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 12, 12, 0, 0, 0, time.UTC) })
	ctx := t.Context()
	for _, acc := range [][2]string{{"alpha", "当前显示名"}, {"beta", "第二个账号"}} {
		if _, err := e.store.SQL.ExecContext(ctx, "INSERT INTO accounts(id,alias,email,created_at,updated_at) VALUES(?,?,?,'2026-12-01','2026-12-01')", acc[0], acc[1], acc[0]+"@example.invalid"); err != nil {
			t.Fatal(err)
		}
	}
	// 两个不同编号保留过同一名称；被删除的账号仍在账本中，且最近一笔未存别名。
	for _, r := range []struct {
		id                string
		account           any
		alias, mode, date string
		cu                float64
	}{
		{"1", "alpha", "早期名称", "live", "2026-12-10T10:00:00Z", 2}, {"2", "alpha", "曾共用的别名", "live", "2026-12-11T10:00:00Z", 5},
		{"3", "beta", "曾共用的别名", "live", "2026-12-10T10:00:00Z", 4},
		{"4", "removed", "Z旧称", "live", "2026-12-10T08:00:00Z", 1}, {"5", "removed", "A末次名称", "live", "2026-12-10 10:00:00", 2},
		{"6", "removed", "", "live", "2026-12-11T10:00:00Z", 1}, {"7", "removed", "其他模式的名称", "simulation", "2026-12-12T10:00:00Z", 30},
		{"8", nil, "无编号甲", "live", "2026-12-10T10:00:00Z", 1}, {"9", nil, "无编号乙", "live", "2026-12-11T10:00:00Z", 2},
	} {
		if _, err := e.store.SQL.ExecContext(ctx, "INSERT INTO ledger_records(id,account_id,account_alias,gpu_type,cu_consumed,mode,created_at) VALUES(?,?,?,'T4',?,?,?)",
			r.id, r.account, r.alias, r.cu, r.mode, r.date); err != nil {
			t.Fatal(err)
		}
	}
	summary, err := e.svc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]AccountSpendStat{
		"alpha":   {AccountID: "alpha", AccountAlias: "当前显示名", ConsumedCU: 7, RecordsCount: 2},
		"beta":    {AccountID: "beta", AccountAlias: "第二个账号", ConsumedCU: 4, RecordsCount: 1},
		"removed": {AccountID: "removed", AccountAlias: "A末次名称", ConsumedCU: 4, RecordsCount: 3},
		"无编号甲":    {AccountAlias: "无编号甲", ConsumedCU: 1, RecordsCount: 1},
		"无编号乙":    {AccountAlias: "无编号乙", ConsumedCU: 2, RecordsCount: 1},
	}
	if len(summary.ByAccount) != len(want) {
		t.Errorf("分组数 %d，预期 %d", len(summary.ByAccount), len(want))
	}
	for _, g := range summary.ByAccount {
		key := g.AccountID
		if key == "" {
			key = g.AccountAlias
		}
		if expected, ok := want[key]; !ok || g != expected {
			t.Errorf("分组 %q 返回 %+v", key, g)
		}
		delete(want, key)
	}
	rows, count, err := e.svc.ListRecords(ctx, "live", "alpha", "", 7, 20, 0)
	if err != nil || count != 2 || len(rows) != 2 || rows[0].AccountAlias != "曾共用的别名" || rows[1].AccountAlias != "早期名称" {
		t.Fatalf("明细没有保留按编号筛选的历史别名，记录 %d，错误 %v", count, err)
	}
}
