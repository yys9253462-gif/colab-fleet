package accounts

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestAuditTransferSimultaneousImports(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := os.Getenv("QA_PG_SOCK")
	if root == "" {
		t.Skip("设置 QA_PG_SOCK 后使用独立临时 PostgreSQL 库复核")
	}
	if !strings.HasPrefix(root, "/tmp/nexus-pg-audit-") || filepath.Clean(root) != root || !strings.HasSuffix(root, "/sock") {
		t.Fatal("只允许临时本地套接字")
	}
	store, err := db.OpenPostgres(ctx, "postgresql://nexusqa@/postgres?host="+root+"&sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	dir := t.TempDir()
	vault := core.NewVaultWithSecret(filepath.Join(dir, "vault"), "")
	b := bus.NewMemoryBus()
	defer b.Close()
	svc := NewService(store, vault, b, core.Settings{Mode: core.ModeSimulation, DataDir: dir, BillingReconcileIntervalSec: 900})
	payload := transferPayload{Accounts: []transferAccount{{Alias: "合成账号", Email: "case@example.invalid", Tier: "free", Role: "compute", Status: "active", CUBalance: 0, CUTotalGranted: 0}}}
	raw, err := plainTransfer(payload, time.Now())
	if err != nil {
		t.Fatal("合成导出失败")
	}
	input := CredentialImportInput{Bundle: string(raw)}
	gate, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer gate.Rollback()
	if _, err = gate.ExecContext(ctx, "LOCK TABLE accounts IN SHARE MODE"); err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		created, skipped, failed int
		err                      error
	}
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() {
			out, e := svc.ImportCredentials(ctx, input, "qa")
			results <- outcome{out.Created, out.Skipped, out.Failed, e}
		}()
	}
	var waiting int
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if err = store.SQL.QueryRowContext(ctx, "SELECT count(*) FROM pg_locks WHERE relation='accounts'::regclass AND mode='RowExclusiveLock' AND NOT granted").Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err = gate.Commit(); err != nil {
		t.Fatal(err)
	}
	a, c := <-results, <-results
	if a.err != nil || c.err != nil {
		t.Fatal("导入调用报错")
	}
	var n int
	if err = store.SQL.QueryRowContext(ctx, "SELECT count(*) FROM accounts WHERE email = ?", "case@example.invalid").Scan(&n); err != nil {
		t.Fatal(err)
	}
	out, err := svc.ImportCredentials(ctx, input, "qa")
	if err != nil {
		t.Fatal("顺序重试出错")
	}
	t.Logf("等候写入 %d，并发共新建 %d、跳过 %d、失败 %d，同邮箱库中 %d，顺序重试跳过 %d", waiting, a.created+c.created, a.skipped+c.skipped, a.failed+c.failed, n, out.Skipped)
	if n != 1 || a.created+c.created != 1 || a.skipped+c.skipped != 1 || out.Skipped != 1 {
		t.Error("两份相同来源的迁移不能重复创建同一邮箱")
	}
}
