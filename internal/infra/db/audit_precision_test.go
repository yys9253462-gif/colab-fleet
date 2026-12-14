package db

import (
	"database/sql"
	"testing"
)

func TestAuditGuardPrecision(t *testing.T) {
	s := &fakePGColumnState{colTypes: map[string]string{"guard_policies.session_cu_limit": "real", "guard_policies.daily_cu_limit": "real", "guard_policies.low_balance_threshold": "real"}}
	db := sql.OpenDB(fakePGConnector{state: s})
	defer db.Close()
	store := &Store{SQL: db, Dialect: DialectPostgres}
	if err := store.ensurePostgresDoublePrecisionFinancialColumns(t.Context()); err != nil {
		t.Fatal(err)
	}
	if s.lockCount != 1 || s.locked || s.lockTimeoutCount != 1 {
		t.Errorf("升级未按单表事务互斥并设置锁超时: lockCount=%d locked=%v lockTimeout=%d", s.lockCount, s.locked, s.lockTimeoutCount)
	}
	if len(s.alters) != 1 {
		t.Errorf("guard_policies 三项预算列应合并为单条 ALTER TABLE 避免多次全表重写，实际执行 %d 条", len(s.alters))
	}
	for col, dt := range s.colTypes {
		if dt != "double precision" {
			t.Errorf("预算列 %s 应统一为 double precision，实际 %q", col, dt)
		}
	}
}
