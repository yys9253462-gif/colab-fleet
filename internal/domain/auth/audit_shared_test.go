package auth

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"testing"
)

func TestAuditSharedControllers(t *testing.T) {
	first := openTestAuthService(t)
	token, _, err := first.SetupAdmin(t.Context(), "test-only-passphrase")
	if err != nil {
		t.Fatal(err)
	}
	// 临时 SQLite 使用两实例共用的 SQL 路径，不访问线上 PostgreSQL。
	first.store.Dialect = db.DialectPostgres
	a, b := NewService(first.store, 24), NewService(first.store, 24)
	ticket, _, _, err := a.IssueStreamTicket("racer_sse", token)
	if err != nil {
		t.Fatal(err)
	}
	if !b.ConsumeStreamTicket(t.Context(), ticket, "racer_sse") || a.ConsumeStreamTicket(t.Context(), ticket, "racer_sse") {
		t.Error("票据须跨实例单次消费")
	}
	for range loginMaxFailures {
		a.RecordLoginFailure("192.0.2.7")
	}
	if b.CheckRateLimit("192.0.2.7") == 0 || len(b.LockoutsSnapshot()) != 1 {
		t.Error("多副本间未同步来源锁定")
	}
	if b.ClearAllLockouts() != 1 || a.CheckRateLimit("192.0.2.7") != 0 {
		t.Error("清除锁定结果未同步")
	}
}
