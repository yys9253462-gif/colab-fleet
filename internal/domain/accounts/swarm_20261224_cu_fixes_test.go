package accounts

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestSwarm20261224ManualBatchPartialConsumeExpiryReconcileAndDelete 验证核心回归场景：
// 1. 官方 100 CU、手工 +30、消费 10（停机估算）、到期对账（官方仍 100）再删批，最终余额/累计授信必须为 100/100，而非 100/80；
// 2. 旧版快照缺失 manual_batch_amounts 时执行相同场景、叠加删官批或追加第二笔手工批均保持余额/累计授信守恒；
// 3. 官方同步实际降至 90 CU 时，到期对账再删批最终余额/累计授信必须为 90/100，而非 90/80；
// 4. DeleteBatch 在删批事务内触发另一手工批到期释放时，须重读最新 cu_total_granted 与 granted_cu，防止覆写扣减。
func TestSwarm20261224ManualBatchPartialConsumeExpiryReconcileAndDelete(t *testing.T) {
	t.Run("官方100_手工加30_消费10_到期对账再删批_最终必须100比100", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)
		curNow := t0
		upstream := &stagedSyncResponse{balance: 100.0, rate: 0}

		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "回归100-30-10", Email: "swarm-100-30-10@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-SWARM-CU-TEST-ONLY", "expires_at": t0.Add(72 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}

		// 手工追加 +30 CU（1 天到期，早于官方批，FIFO 优先消费）。
		mb, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1, Note: "手工短效批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}

		// 消费 10 CU（模拟本地停机估算扣减 10 CU，手工批变为 granted=30 / remaining=20）。
		curNow = t0.Add(time.Hour)
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deductCUFIFOExec(ctx, tx, acc.ID, 10, curNow); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ledger_records(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES('led-swarm-stop10', ?, ?, 'node-swarm-1', 'A100-40GB', 60.0, 10.0, 0.0, 'live', '节点停机估算：测试消费10', ?)`,
			acc.ID, acc.Alias, formatISOUTC(curNow),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// 推进至手工批到期后（+25h），直接官方对账（官方余额仍为 100 CU）。
		curNow = t0.Add(25 * time.Hour)
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		var bal, totalGranted, mbGranted, mbRem float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT granted_cu, remaining_cu FROM cu_batches WHERE id=?`, mb.ID).Scan(&mbGranted, &mbRem); err != nil {
			t.Fatal(err)
		}
		if bal != 100 || totalGranted != 100 || mbGranted != 0 || mbRem != 0 {
			t.Fatalf("到期对账后余额/累计授信或手工批授信不一致：bal=%.4f totalGranted=%.4f mbGranted=%.4f mbRem=%.4f (want 100 / 100 / 0 / 0)",
				bal, totalGranted, mbGranted, mbRem)
		}

		// 删除已到期撤回的手工批，最终余额/累计授信必须保持 100/100（绝不得降为 100/80）。
		if _, err := svc.DeleteBatch(ctx, acc.ID, mb.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if bal != 100 || totalGranted != 100 {
			t.Fatalf("删批后最终余额/累计授信错误：bal=%.4f totalGranted=%.4f (want 100 / 100)", bal, totalGranted)
		}
	})

	t.Run("旧版快照缺manual_batch_amounts_部分消费到期对账再删批仍100比100", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)
		curNow := t0
		upstream := &stagedSyncResponse{balance: 100.0, rate: 0}

		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "旧快照100-30-10", Email: "swarm-legacy-100@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-SWARM-LEG-TEST-ONLY", "expires_at": t0.Add(72 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		mb, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1, Note: "旧快照手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}

		// 剥离 manual_batch_amounts，模拟 v2.2.54~v2.2.61 旧版快照。
		var rawSnap string
		if err := store.SQL.QueryRowContext(ctx, `SELECT last_cu_official_snapshot FROM accounts WHERE id=?`, acc.ID).Scan(&rawSnap); err != nil {
			t.Fatal(err)
		}
		var snapObj map[string]any
		if err := json.Unmarshal([]byte(rawSnap), &snapObj); err != nil {
			t.Fatal(err)
		}
		delete(snapObj, "manual_batch_amounts")
		legacyBytes, _ := json.Marshal(snapObj)
		if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET last_cu_official_snapshot=? WHERE id=?`, string(legacyBytes), acc.ID); err != nil {
			t.Fatal(err)
		}

		// 消费 10 CU（停机估算）。
		curNow = t0.Add(time.Hour)
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deductCUFIFOExec(ctx, tx, acc.ID, 10, curNow); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO ledger_records(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES('led-swarm-leg10', ?, ?, 'node-swarm-leg', 'A100-40GB', 60.0, 10.0, 0.0, 'live', '节点停机估算：旧快照消费10', ?)`,
			acc.ID, acc.Alias, formatISOUTC(curNow),
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		// 到期后官方对账再删批。
		curNow = t0.Add(25 * time.Hour)
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		var bal, totalGranted, mbGranted float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id=?`, mb.ID).Scan(&mbGranted); err != nil {
			t.Fatal(err)
		}
		if bal != 100 || totalGranted != 100 || mbGranted != 0 {
			t.Fatalf("旧版快照到期对账后异常：bal=%.4f totalGranted=%.4f mbGranted=%.4f (want 100 / 100 / 0)", bal, totalGranted, mbGranted)
		}
		if _, err := svc.DeleteBatch(ctx, acc.ID, mb.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if bal != 100 || totalGranted != 100 {
			t.Fatalf("旧版快照删批后最终余额/累计授信错误：bal=%.4f totalGranted=%.4f (want 100 / 100)", bal, totalGranted)
		}
	})

	t.Run("官方100_手工加30_消费10_官方降至90到期对账再删批_最终90比100", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 24, 10, 0, 0, 0, time.UTC)
		curNow := t0
		upstream := &stagedSyncResponse{balance: 100.0, rate: 0}

		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "回归90-100", Email: "swarm-90-100@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-SWARM-90-TEST-ONLY", "expires_at": t0.Add(72 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		mb, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1, Note: "短效手工批90"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		curNow = t0.Add(time.Hour)
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deductCUFIFOExec(ctx, tx, acc.ID, 10, curNow); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		curNow = t0.Add(25 * time.Hour)
		upstream.balance = 90.0
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.DeleteBatch(ctx, acc.ID, mb.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		var bal, totalGranted float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
			t.Fatal(err)
		}
		if bal != 90 || totalGranted != 100 {
			t.Fatalf("官方降至90且删到期手工批后最终余额/累计授信错误：bal=%.4f totalGranted=%.4f (want 90 / 100)", bal, totalGranted)
		}
	})

	t.Run("DeleteBatch删存量批同时触发另一到期手工批释放不覆写累计授信", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 24, 11, 0, 0, 0, time.UTC)
		curNow := t0
		upstream := &stagedSyncResponse{balance: 100.0, rate: 0}

		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return curNow }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "删官同时手工到期", Email: "swarm-del-concurrent@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
			CredentialsJSON: map[string]any{"access_token": "FAKE-SWARM-DEL-TEST-ONLY", "expires_at": t0.Add(72 * time.Hour).Format(time.RFC3339)},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		var officialBatchID string
		if err := store.Reader().QueryRowContext(ctx, `SELECT id FROM cu_batches WHERE account_id=? LIMIT 1`, acc.ID).Scan(&officialBatchID); err != nil {
			t.Fatal(err)
		}
		mb, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30, ValidDays: 1, Note: "即将到期手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 消费 10 CU，手工批剩 20 CU；随后推进至手工批过期但不先同步，直接删官方批。
		curNow = t0.Add(time.Hour)
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := deductCUFIFOExec(ctx, tx, acc.ID, 10, curNow); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		curNow = t0.Add(25 * time.Hour)
		if _, err := svc.DeleteBatch(ctx, acc.ID, officialBatchID, "admin"); err != nil {
			t.Fatal(err)
		}
		var totalGranted, mbGranted float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&totalGranted); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id=?`, mb.ID).Scan(&mbGranted); err != nil {
			t.Fatal(err)
		}
		// 手工批 20 到期释放后 granted=10，官批 100 被删，账号 cu_total_granted 必须精确等于 10（而非 30）。
		if mbGranted != 10 || totalGranted != 10 {
			t.Fatalf("DeleteBatch 覆写了 ReleaseManualExpiry 的授信扣减：totalGranted=%.4f mbGranted=%.4f (want 10 / 10)", totalGranted, mbGranted)
		}
	})

	t.Run("旧版快照缺manual_batch_amounts叠加第二笔手工批与删官批均准确撤回", func(t *testing.T) {
		ctx := context.Background()
		t0 := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

		t.Run("叠加第二笔手工批", func(t *testing.T) {
			curNow := t0
			upstream := &stagedSyncResponse{balance: 100.0, rate: 0}
			svc, store, _, _ := newTestEnv(t, core.ModeLive,
				WithClock(func() time.Time { return curNow }),
				WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
			)
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{
				Alias: "旧快照加二批", Email: "swarm-leg-add2@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
				CredentialsJSON: map[string]any{"access_token": "FAKE-SWARM-LA2-TEST-ONLY", "expires_at": t0.Add(72 * time.Hour).Format(time.RFC3339)},
			}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30, ValidDays: 30, Note: "第一批"}, "admin"); err != nil {
				t.Fatal(err)
			}
			// 模拟旧版快照缺少 manual_batch_amounts，再追加第二笔手工批 +20。
			var rawSnap string
			_ = store.SQL.QueryRowContext(ctx, `SELECT last_cu_official_snapshot FROM accounts WHERE id=?`, acc.ID).Scan(&rawSnap)
			var obj map[string]any
			_ = json.Unmarshal([]byte(rawSnap), &obj)
			delete(obj, "manual_batch_amounts")
			b, _ := json.Marshal(obj)
			if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET last_cu_official_snapshot=? WHERE id=?`, string(b), acc.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 20, ValidDays: 30, Note: "第二批"}, "admin"); err != nil {
				t.Fatal(err)
			}
			curNow = t0.Add(15 * time.Minute)
			if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
				t.Fatal(err)
			}
			var bal, totalGranted float64
			if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
				t.Fatal(err)
			}
			if bal != 100 || totalGranted != 100 {
				t.Fatalf("旧快照叠加第二批手工批未全额撤回未印证授信：bal=%.4f totalGranted=%.4f (want 100 / 100)", bal, totalGranted)
			}
		})

		t.Run("叠加删除存量官批使净变动为负", func(t *testing.T) {
			curNow := t0
			upstream := &stagedSyncResponse{balance: 100.0, rate: 0}
			svc, store, _, _ := newTestEnv(t, core.ModeLive,
				WithClock(func() time.Time { return curNow }),
				WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
			)
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{
				Alias: "旧快照删官批", Email: "swarm-leg-deloff@example.invalid", Role: "compute", Tier: "pro", CUBalance: 100,
				CredentialsJSON: map[string]any{"access_token": "FAKE-SWARM-LDO-TEST-ONLY", "expires_at": t0.Add(72 * time.Hour).Format(time.RFC3339)},
			}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
				t.Fatal(err)
			}
			var offID string
			if err := store.Reader().QueryRowContext(ctx, `SELECT id FROM cu_batches WHERE account_id=? LIMIT 1`, acc.ID).Scan(&offID); err != nil {
				t.Fatal(err)
			}
			mbOld, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 30, ValidDays: 30, Note: "旧手工批"}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			// 剥离 manual_batch_amounts，再删掉官批 -100（此时 manual_batch_delta_cu = -70）。
			var rawSnap string
			_ = store.SQL.QueryRowContext(ctx, `SELECT last_cu_official_snapshot FROM accounts WHERE id=?`, acc.ID).Scan(&rawSnap)
			var obj map[string]any
			_ = json.Unmarshal([]byte(rawSnap), &obj)
			delete(obj, "manual_batch_amounts")
			b, _ := json.Marshal(obj)
			if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET last_cu_official_snapshot=? WHERE id=?`, string(b), acc.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := svc.DeleteBatch(ctx, acc.ID, offID, "admin"); err != nil {
				t.Fatal(err)
			}
			curNow = t0.Add(15 * time.Minute)
			if _, err := svc.SyncAccount(ctx, acc.ID, "admin"); err != nil {
				t.Fatal(err)
			}
			var bal, totalGranted, mbGranted, mbRem float64
			if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance, cu_total_granted FROM accounts WHERE id=?`, acc.ID).Scan(&bal, &totalGranted); err != nil {
				t.Fatal(err)
			}
			if err := store.Reader().QueryRowContext(ctx, `SELECT granted_cu, remaining_cu FROM cu_batches WHERE id=?`, mbOld.ID).Scan(&mbGranted, &mbRem); err != nil {
				t.Fatal(err)
			}
			if bal != 100 || totalGranted != 100 || mbGranted != 0 || mbRem != 0 {
				t.Fatalf("旧快照叠加删官批后未按库内手工批授信撤回：bal=%.4f totalGranted=%.4f mbGranted=%.4f mbRem=%.4f (want 100 / 100 / 0 / 0)", bal, totalGranted, mbGranted, mbRem)
			}
		})
	})
}
