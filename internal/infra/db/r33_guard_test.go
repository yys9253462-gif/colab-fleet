package db

import (
	"errors"
	"testing"
)

func TestR33ReaderAndRetry(t *testing.T) {
	if isRetryableDBError(errors.New("operation blocked")) || isRetryableDBError(errors.New("busywork")) {
		t.Error("错误文本误判")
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
	for _, v := range []string{"postgresql://db1:65536,db2/db", "postgresql://db1,,db2/db"} {
		if _, err := ValidatePostgresDSN(v); err == nil {
			t.Error("无效主机被接受")
		}
	}
}
