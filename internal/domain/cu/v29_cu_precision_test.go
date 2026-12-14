// 本文件验证 v2.2.29 计算单元内核修复（LED-P2-F7）：NeedsWrite 与 Settle 浮点容差对齐消除 IEEE 754 死循环、NaN/Inf 防护与脏负数落盘修复。
package cu

import (
	"encoding/json"
	"math"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestV29NeedsWriteAndSettleAlignOnIEEE754HalfStep(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cu_precision.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	nowISO := now.Format(time.RFC3339)
	expISO := now.AddDate(0, 0, 30).Format(time.RFC3339)

	// 2.00005 / 3.00005 / 10.00005 在 IEEE 754 双精度下距整数的绝对差略小于 0.00005，
	// 修复前 NeedsWrite 返回 true 但 Settle 的 ABS>=0.00005 影响 0 行，导致只读接口死循环打写锁。
	for _, tc := range []struct {
		id      string
		stored  float64
		batched float64
	}{
		{"acc-half-2", 2.00005, 2.0},
		{"acc-half-3", 3.00005, 3.0},
		{"acc-half-10", 10.00005, 10.0},
	} {
		t.Run(tc.id, func(t *testing.T) {
			if _, err := store.SQL.ExecContext(ctx, `
				INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
				VALUES (?, ?, ?, 'pro', 'compute', 'active', ?, ?, ?, ?)`,
				tc.id, tc.id, tc.id+"@example.invalid", tc.stored, tc.batched, nowISO, nowISO,
			); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.ExecContext(ctx, `
				INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
				VALUES (?, ?, ?, ?, ?, ?, '精度对齐测试')`,
				"bat-"+tc.id, tc.id, tc.batched, tc.batched, nowISO, expISO,
			); err != nil {
				t.Fatal(err)
			}

			bs, err := Load(ctx, store.Reader(), tc.id, now)
			if err != nil {
				t.Fatal(err)
			}
			active, _ := bs.Totals(tc.stored)
			if !bs.NeedsWrite(tc.stored, active) {
				t.Fatalf("初始残值 %.8f 与有效批次 %.4f 存在四位小数偏差，NeedsWrite 必须为 true", tc.stored, active)
			}

			tx, err := store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, settledActive, _, err := Settle(ctx, tx, tc.id, 0, now)
			if err != nil {
				_ = tx.Rollback()
				t.Fatalf("Settle 校准失败: %v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if settledActive != tc.batched {
				t.Fatalf("Settle 返回有效余额 %.6f，期望 %.4f", settledActive, tc.batched)
			}

			var dbBal float64
			if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = ?`, tc.id).Scan(&dbBal); err != nil {
				t.Fatal(err)
			}
			if dbBal != tc.batched {
				t.Fatalf("Settle 未能落盘修正 IEEE 754 半步长漂移：库内仍为 %.10f，期望 %.4f", dbBal, tc.batched)
			}
			bsAfter, err := Load(ctx, store.Reader(), tc.id, now)
			if err != nil {
				t.Fatal(err)
			}
			activeAfter, _ := bsAfter.Totals(dbBal)
			if bsAfter.NeedsWrite(dbBal, activeAfter) {
				t.Fatalf("校准落盘后 NeedsWrite 仍返回 true（存在死循环隐患）：dbBal=%.10f active=%.4f", dbBal, activeAfter)
			}
		})
	}
}

func TestV29NaNInfAndNegativeDirtyCleanup(t *testing.T) {
	// 1. Round 与 RunwayHours 面对 NaN / ±Inf / 超大溢出数均不得产出 NaN 或 Inf。
	for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1e305} {
		got := Round(bad)
		if math.IsNaN(got) || math.IsInf(got, 0) || got != 0 {
			t.Fatalf("Round(%v) 应安全归零，实际=%v", bad, got)
		}
	}
	if h := RunwayHours(math.NaN(), 5.0); h == nil || *h != 0 || math.IsNaN(*h) {
		t.Fatalf("余额为 NaN 时 RunwayHours 应归零且可安全 JSON 编码，实际=%+v", h)
	} else if _, err := json.Marshal(h); err != nil {
		t.Fatalf("RunwayHours 结果 JSON 编码失败: %v", err)
	}
	if h := RunwayHours(10.0, math.NaN()); h != nil {
		t.Fatalf("燃速为 NaN 时 RunwayHours 应返回 nil，实际=%v", *h)
	}
	if h := RunwayHours(10.0, math.Inf(1)); h != nil {
		t.Fatalf("燃速为 +Inf 时 RunwayHours 应返回 nil，实际=%v", *h)
	}

	// 2. 负数残批与无批次负余额脏数据均应由 NeedsWrite 识别并在 Settle 中真实落盘归零。
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cu_dirty.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
	nowISO := now.Format(time.RFC3339)
	expISO := now.AddDate(0, 0, 30).Format(time.RFC3339)

	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at) VALUES
			('acc-neg-batch', '负批号', 'nb@example.invalid', 'pro', 'compute', 'active', 0.0, 10.0, ?, ?),
			('acc-neg-bare',  '负裸号', 'nr@example.invalid', 'pro', 'compute', 'active', -5.25, 0.0, ?, ?),
			('acc-safe',      '正常号', 'ok@example.invalid', 'pro', 'compute', 'active', 12.5, 12.5, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
		VALUES ('bat-neg', 'acc-neg-batch', 10.0, -3.5, ?, ?, '脏负残批')`,
		nowISO, expISO,
	); err != nil {
		t.Fatal(err)
	}

	bsNeg, err := Load(ctx, store.Reader(), "acc-neg-batch", now)
	if err != nil {
		t.Fatal(err)
	}
	if !bsNeg.NeedsWrite(0, 0) {
		t.Fatal("负数残批清理后必须标记 NeedsWrite=true 以触发落盘修复")
	}

	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, active, _, err := Settle(ctx, tx, "acc-neg-batch", 0, now); err != nil || active != 0 {
		_ = tx.Rollback()
		t.Fatalf("修复负残批失败: active=%v err=%v", active, err)
	}
	if _, active, _, err := Settle(ctx, tx, "acc-neg-bare", 0, now); err != nil || active != 0 {
		_ = tx.Rollback()
		t.Fatalf("修复无批次负余额失败: active=%v err=%v", active, err)
	}
	if _, active, _, err := Settle(ctx, tx, "acc-safe", math.NaN(), now); err != nil || active != 12.5 {
		_ = tx.Rollback()
		t.Fatalf("NaN 扣款不应破坏正常余额: active=%v err=%v", active, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	var batchRem, bareBal, safeBal float64
	if err := store.Reader().QueryRowContext(ctx, `SELECT remaining_cu FROM cu_batches WHERE id = 'bat-neg'`).Scan(&batchRem); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = 'acc-neg-bare'`).Scan(&bareBal); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = 'acc-safe'`).Scan(&safeBal); err != nil {
		t.Fatal(err)
	}
	if batchRem != 0 || bareBal != 0 || safeBal != 12.5 {
		t.Fatalf("脏数据落盘修复结果异常: batchRem=%v bareBal=%v safeBal=%v", batchRem, bareBal, safeBal)
	}
}
