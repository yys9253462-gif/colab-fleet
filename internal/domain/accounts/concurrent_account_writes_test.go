package accounts

import (
	"context"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 默认在 SQLite 运行；测试 PostgreSQL 时，每个用例只在自己的临时 schema 建表。
func accountWriteTestService(t *testing.T) *Service {
	t.Helper()
	dsn := os.Getenv("NEXUS_TEST_ACCOUNT_PG_DSN")
	if dsn == "" {
		svc, _, _, _ := newTestEnv(t, core.ModeSimulation)
		return svc
	}
	u, err := url.Parse(dsn)
	if err != nil || (u.Scheme != "postgres" && u.Scheme != "postgresql") {
		t.Fatal("测试 PostgreSQL 需要有效的连接 URL")
	}
	ctx := t.Context()
	admin, err := db.OpenPostgresWithOptions(ctx, dsn, db.PostgresPoolOptions{SkipMigrate: true})
	if err != nil {
		t.Fatal("无法连接测试 PostgreSQL")
	}
	t.Cleanup(func() { admin.Close() })
	schema := "account_writes_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.SQL.ExecContext(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.SQL.Exec("DROP SCHEMA " + schema + " CASCADE"); err != nil {
			t.Error(err)
		}
	})
	params := u.Query()
	params.Set("search_path", schema)
	params.Set("application_name", schema)
	u.RawQuery = params.Encode()
	store, err := db.OpenPostgres(ctx, u.String())
	if err != nil {
		t.Fatal("无法初始化账号测试 schema")
	}
	t.Cleanup(func() { store.Close() })
	return NewService(store, nil, nil, core.Settings{Mode: core.ModeSimulation})
}

// 让两个服务都到达数据库写入点再放行，重现两个操作同时读取旧账号的情形。
func parallelAccountWrites(t *testing.T, svc *Service, id string, writes ...func(context.Context, *Service) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	store := svc.store
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if store.Dialect == db.DialectPostgres {
		var held string
		if err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=? FOR UPDATE", id).Scan(&held); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "LOCK TABLE cu_batches IN SHARE MODE"); err != nil {
			t.Fatal(err)
		}
	}
	before := store.SQL.Stats().WaitCount
	done := make(chan error, len(writes))
	for _, write := range writes {
		client := NewService(store, svc.vault, svc.lock, svc.settings)
		go func() { done <- write(ctx, client) }()
	}
	waitForAccountWriters(t, ctx, store, before, len(writes), done)
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	for range writes {
		if err := <-done; err != nil {
			t.Errorf("正常的并发写入失败：%v", err)
		}
	}
}

func waitForAccountWriters(t *testing.T, ctx context.Context, store *db.Store, before int64, count int, done <-chan error) {
	t.Helper()
	for {
		waiting := int(store.SQL.Stats().WaitCount - before)
		if store.Dialect == db.DialectPostgres {
			if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pg_stat_activity
				WHERE application_name=current_setting('application_name') AND wait_event_type='Lock'`).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
		}
		if waiting >= count {
			return
		}
		select {
		case err := <-done:
			t.Fatalf("事务未进入等待便返回：%v", err)
		case <-ctx.Done():
			t.Fatal("等待并发写入超时")
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func TestConcurrentAccountWrites(t *testing.T) {
	newAccount := func(t *testing.T) (*Service, *AccountOut) {
		t.Helper()
		svc := accountWriteTestService(t)
		acc, err := svc.CreateAccount(t.Context(), AccountCreateInput{Alias: "本地测试", Email: "fixture@example.invalid", CUBalance: 10}, "test")
		if err != nil {
			t.Fatal(err)
		}
		return svc, acc
	}
	t.Run("备注与冻结分别保存", func(t *testing.T) {
		svc, acc := newAccount(t)
		note, status := "已核对", "frozen"
		parallelAccountWrites(t, svc, acc.ID,
			func(ctx context.Context, client *Service) error {
				_, err := client.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Note: &note}, "test")
				return err
			},
			func(ctx context.Context, client *Service) error {
				_, err := client.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Status: &status}, "test")
				return err
			})
		var gotNote, gotStatus string
		if err := svc.store.Reader().QueryRow("SELECT note,status FROM accounts WHERE id=?", acc.ID).Scan(&gotNote, &gotStatus); err != nil {
			t.Fatal(err)
		}
		if gotNote != note || gotStatus != status {
			t.Errorf("分别保存后备注=%q，状态=%q，期望保留两项修改", gotNote, gotStatus)
		}
	})
	for _, scenario := range []string{"历史余额并发补录", "新增同时删除另一笔"} {
		t.Run(scenario, func(t *testing.T) {
			svc, acc := newAccount(t)
			add := func(amount float64) func(context.Context, *Service) error {
				return func(ctx context.Context, client *Service) error {
					_, err := client.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: amount}, "test")
					return err
				}
			}
			legacy := scenario == "历史余额并发补录"
			second := add(7)
			wantAmount, wantCount := float64(22), 3
			if legacy {
				// 旧版账号只保存裸余额 10 CU，必须恰好结转一次。
				if _, err := svc.store.SQL.Exec("DELETE FROM cu_batches WHERE account_id=?", acc.ID); err != nil {
					t.Fatal(err)
				}
			} else {
				second = func(ctx context.Context, client *Service) error {
					_, err := client.DeleteBatch(ctx, acc.ID, acc.Batches[0].ID, "test")
					return err
				}
				wantAmount, wantCount = 5, 1
			}
			parallelAccountWrites(t, svc, acc.ID, add(5), second)
			var balance, granted, batchSum float64
			var count, carry, five, seven int
			if err := svc.store.Reader().QueryRow("SELECT cu_balance,cu_total_granted FROM accounts WHERE id=?", acc.ID).Scan(&balance, &granted); err != nil {
				t.Fatal(err)
			}
			if err := svc.store.Reader().QueryRow(`SELECT COUNT(*),COALESCE(SUM(remaining_cu),0),
				COUNT(CASE WHEN granted_cu=10 AND note='初始余额结转批次' THEN 1 END),
				COUNT(CASE WHEN granted_cu=5 THEN 1 END),COUNT(CASE WHEN granted_cu=7 THEN 1 END)
				FROM cu_batches WHERE account_id=?`, acc.ID).Scan(&count, &batchSum, &carry, &five, &seven); err != nil {
				t.Fatal(err)
			}
			if balance != wantAmount || granted != wantAmount || batchSum != wantAmount || count != wantCount || five != 1 ||
				(legacy && (carry != 1 || seven != 1)) {
				t.Errorf("账号余额 %.0f、累计 %.0f、批次余额 %.0f；批次 %d、结转 %d、5 CU %d、7 CU %d。期望余额及累计 %.0f，合计 %d 笔", balance, granted, batchSum, count, carry, five, seven, wantAmount, wantCount)
			}
		})
	}
}

func TestAccountBatchMaintenancePreservesCommittedGrant(t *testing.T) {
	for _, operation := range []string{"批次列表", "账号详情", "账号列表", "清理已耗尽批次"} {
		t.Run(operation, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
			defer cancel()
			svc := accountWriteTestService(t)
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "测试", Email: "local@example.invalid", CUBalance: 10}, "test")
			if err != nil {
				t.Fatal(err)
			}
			// 磁盘上已有一笔耗尽但尚未归零到账号的旧批次。各入口会按需校准。
			if _, err := svc.store.SQL.ExecContext(ctx, "UPDATE cu_batches SET remaining_cu=0 WHERE account_id=?", acc.ID); err != nil {
				t.Fatal(err)
			}
			tx, err := svc.store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			if _, err := tx.ExecContext(ctx, "UPDATE accounts SET cu_balance=5,cu_total_granted=15 WHERE id=?", acc.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO cu_batches(id,account_id,granted_cu,remaining_cu,granted_at,expires_at,note)
				VALUES('new-grant',?,5,5,?,?,'新配额')`, acc.ID, acc.Batches[0].GrantedAt, acc.Batches[0].ExpiresAt); err != nil {
				t.Fatal(err)
			}
			before := svc.store.SQL.Stats().WaitCount
			done := make(chan error, 1)
			go func() {
				var err error
				switch operation {
				case "批次列表":
					_, err = svc.ListBatches(ctx, acc.ID)
				case "账号详情":
					_, err = svc.GetAccount(ctx, acc.ID)
				case "账号列表":
					_, err = svc.ListAccounts(ctx)
				case "清理已耗尽批次":
					_, err = svc.DeleteExpiredBatches(ctx, acc.ID, "test")
				}
				done <- err
			}()
			waitForAccountWriters(t, ctx, svc.store, before, 1, done)
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			var bal, total, batches float64
			if err := svc.store.Reader().QueryRowContext(ctx, `SELECT cu_balance,cu_total_granted,
				(SELECT SUM(remaining_cu) FROM cu_batches WHERE account_id=accounts.id) FROM accounts WHERE id=?`,
				acc.ID).Scan(&bal, &total, &batches); err != nil {
				t.Fatal(err)
			}
			if bal != 5 || total != 15 || batches != 5 {
				t.Errorf("补录提交后，操作把账号余额写成 %.0f，累计 %.0f，批次余额 %.0f；期望 5/15/5", bal, total, batches)
			}
		})
	}
}
