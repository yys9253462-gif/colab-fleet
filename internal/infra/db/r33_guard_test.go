package db

import (
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
)

func TestR33ReaderAndRetry(t *testing.T) {
	if IsRetryableDBError(errors.New("operation blocked")) || IsRetryableDBError(errors.New("busywork")) {
		t.Error("错误文本误判")
	}
	for _, msg := range []string{"database is locked", "SQLSTATE 40001", "deadlock detected", "SQLITE_BUSY"} {
		if !IsRetryableDBError(errors.New(msg)) {
			t.Errorf("应允许重试 %s", msg)
		}
	}
	var st *Store
	if st.Reader() != nil {
		t.Error("空读池")
	}
}
func TestR33MultiHost(t *testing.T) {
	for _, v := range []string{"postgresql://db1:5432,db2:5433/db", "postgresql://[::1]:5432,[::2]:5432/db"} {
		if _, err := ValidatePostgresDSN(v); err != nil {
			t.Errorf("多主机 %v", err)
		}
	}
	for _, hosts := range []string{"[::1]:5432,[::2]:5432", "db1:5432,db2", "[::1],db2"} {
		raw := "postgresql://test:fixture@" + hosts + "/db?sslmode=disable"
		if _, err := ValidatePostgresDSN(raw); err != nil || MaskDSN(raw) != "postgresql://test:***@"+hosts+"/db" {
			t.Errorf("多主机校验与脱敏不一致 %s", hosts)
		}
	}
	for _, v := range []string{"postgresql://:5432,db2/db?host=ignored", "postgresql://db1,[]:1234/db?host=ignored", "postgresql://db1:65536,db2/db", "postgresql://db1,,db2/db"} {
		if _, err := ValidatePostgresDSN(v); err == nil {
			t.Error("无效主机被接受")
		}
	}
}

func TestR35RejectOrphanGuard(t *testing.T) {
	st, err := Open(t.Context(), filepath.Join(t.TempDir(), "guard.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	_, release, err := st.GuardTrainingReservation(t.Context(), "gone")
	if release != nil {
		defer release()
	}
	if !errors.Is(err, sql.ErrNoRows) {
		t.Errorf("缺卡未拒绝 %v", err)
	}
	var n int
	if err := st.SQL.QueryRow("SELECT COUNT(*) FROM training_node_guards").Scan(&n); err != nil || n != 0 {
		t.Errorf("孤儿保护记录 %v %v", n, err)
	}
}
