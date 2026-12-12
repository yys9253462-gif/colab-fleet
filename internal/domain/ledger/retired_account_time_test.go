package ledger

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

func TestRetiredAccountAliasFollowsLatestUTCInstant(t *testing.T) {
	e := newLedgerTestEnv(t)
	e.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 12, 18, 0, 0, 0, time.UTC) })
	const insert = `INSERT INTO ledger_records
		(id,account_id,account_alias,gpu_type,cu_consumed,mode,created_at) VALUES(?,?,?,?,?,?,?)`
	for _, row := range [][]any{
		{"fixture-z", "retired", "旧别名", "T4", 2, "simulation", "2026-12-12T08:45:00Z"},
		{"fixture-a", "retired", "最新别名", "T4", 3, "simulation", "2026-12-12 08:45:00.500+00:00"},
		{"fixture-other", "retired", "另一模式", "T4", 8, "live", "2026-12-12T09:00:00Z"},
	} {
		if _, err := e.store.SQL.ExecContext(t.Context(), insert, row...); err != nil {
			t.Fatal(err)
		}
	}
	response := e.doJSON(t, http.MethodGet, "/api/ledger/summary?mode=simulation&days=1", nil, true)
	var data struct {
		Accounts []AccountSpendStat `json:"by_account"`
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &data) != nil || len(data.Accounts) != 1 {
		t.Fatalf("读取历史账号汇总失败，HTTP %d，条数 %d", response.Code, len(data.Accounts))
	}
	a := data.Accounts[0]
	if a.AccountID != "retired" || a.AccountAlias != "最新别名" || a.ConsumedCU != 5 {
		t.Fatalf("退役账号汇总没有使用窗口中当前模式的最新历史别名，实际别名 %q、用量 %v", a.AccountAlias, a.ConsumedCU)
	}
}
