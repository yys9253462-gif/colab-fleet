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
	if s.lockCount != 1 || s.locked {
		t.Error("升级未按事务互斥")
	}
	if len(s.alters) != 3 {
		t.Errorf("三项预算列应统一精度，实际升级 %d", len(s.alters))
	}
}
