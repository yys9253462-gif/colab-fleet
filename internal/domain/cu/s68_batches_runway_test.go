// 包 cu S68 专项回归测试：验证迁移 0048 双向可逆、未确认到期日不静默清零/截断，以及四层续航批次模拟算法。
package cu

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/pressly/goose/v3"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestS68_Migration0048_UpDownAndColumnDefault(t *testing.T) {
	ctx := context.Background()
	st, err := db.Open(ctx, filepath.Join(t.TempDir(), "s68_0048.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer st.Close()

	// 1. 核验迁移 0048 文件存在且已升级至 48，并确认默认 expiry_confirmed = 0。
	migDir := filepath.Join("..", "..", "infra", "db", "migrations")
	migFile := filepath.Join(migDir, "0048_cu_batch_expiry_confirmed.sql")
	if _, err := os.Stat(migFile); err != nil {
		t.Fatalf("缺少迁移文件 0048_cu_batch_expiry_confirmed.sql: %v", err)
	}

	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	nowISO := now.Format(time.RFC3339)
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-m48', '迁移测试号', 'm48@example.invalid', 'pro', 'compute', 'active', 50, 50, ?, ?)`,
		nowISO, nowISO); err != nil {
		t.Fatalf("写入测试账号失败: %v", err)
	}
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
		VALUES ('b-m48', 'acc-m48', 50, 50, ?, ?, '默认未确认批')`,
		nowISO, now.AddDate(0, 0, 90).Format(time.RFC3339)); err != nil {
		t.Fatalf("写入批次失败: %v", err)
	}
	var confirmed int
	if err := st.SQL.QueryRowContext(ctx, `SELECT expiry_confirmed FROM cu_batches WHERE id = 'b-m48'`).Scan(&confirmed); err != nil {
		t.Fatalf("查询 expiry_confirmed 列失败（可能迁移 0048 尚未生效）: %v", err)
	}
	if confirmed != 0 {
		t.Fatalf("历史未声明确认标记的批次默认值必须为 0，实际=%d", confirmed)
	}

	// 2. 验证 0048 Down 可逆回退且重新 Up 正常恢复。
	provider, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, os.DirFS(migDir), goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatalf("构建 goose 迁移提供器失败: %v", err)
	}
	if _, err := provider.DownTo(ctx, 47); err != nil {
		t.Fatalf("执行 0048 Down 回退至 47 失败: %v", err)
	}
	if err := st.SQL.QueryRowContext(ctx, `SELECT expiry_confirmed FROM cu_batches WHERE id = 'b-m48'`).Scan(&confirmed); err == nil {
		t.Fatalf("回退至 47 后 cu_batches 不应再包含 expiry_confirmed 列")
	}
	if _, err := provider.UpTo(ctx, 48); err != nil {
		t.Fatalf("重新执行 0048 Up 升级失败: %v", err)
	}
	if err := st.SQL.QueryRowContext(ctx, `SELECT expiry_confirmed FROM cu_batches WHERE id = 'b-m48'`).Scan(&confirmed); err != nil || confirmed != 0 {
		t.Fatalf("重升 0048 后 expiry_confirmed 应恢复并默认为 0，err=%v val=%d", err, confirmed)
	}
}

func TestS68_TC01_UnconfirmedBatchNotZeroedOrMarkedSoon(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	bs := Batches{
		{
			ID:              "b-unconfirmed-old",
			GrantedCU:       100,
			RemainingCU:     100,
			GrantedAt:       now.AddDate(0, 0, -190).Format(time.RFC3339),
			ExpiresAt:       now.AddDate(0, 0, -100).Format(time.RFC3339),
			ExpiryConfirmed: false,
		},
		{
			ID:              "b-confirmed-expired",
			GrantedCU:       40,
			RemainingCU:     40,
			GrantedAt:       now.AddDate(0, 0, -95).Format(time.RFC3339),
			ExpiresAt:       now.AddDate(0, 0, -5).Format(time.RFC3339),
			ExpiryConfirmed: true,
		},
		{
			ID:              "b-confirmed-soon",
			GrantedCU:       30,
			RemainingCU:     30,
			GrantedAt:       now.AddDate(0, 0, -80).Format(time.RFC3339),
			ExpiresAt:       now.AddDate(0, 0, 10).Format(time.RFC3339),
			ExpiryConfirmed: true,
		},
	}

	bs.Prepare(now)
	active, soon := bs.Totals(0)
	if active != 130 {
		t.Fatalf("未确认批次超过 90 天严禁静默清零，预期有效余额 130（100+30），实际 %.4f", active)
	}
	if soon != 30 {
		t.Fatalf("仅已确认到期日的临期批次计入 14 天临期总额，预期 30，实际 %.4f", soon)
	}
	if !bs.HasUnconfirmedExpiry() {
		t.Fatalf("存在剩余额大于 0 且未确认到期日的批次，HasUnconfirmedExpiry 必须返回 true")
	}
}

func TestS68_TC05_RunwayHoursWithBatches(t *testing.T) {
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)

	// 用例 1：单批 100 CU、已确认 24h 后到期、燃速 2.0 CU/h => 24.0h（硬截断，而非 50.0h）。
	oneBatch := Batches{{
		ID: "b1", GrantedCU: 100, RemainingCU: 100,
		GrantedAt:       now.Add(-24 * time.Hour).Format(time.RFC3339),
		ExpiresAt:       now.Add(24 * time.Hour).Format(time.RFC3339),
		ExpiryConfirmed: true,
	}}
	got1 := RunwayHoursWithBatches(oneBatch, 0, 2.0, 0, now)
	if got1 == nil || *got1 != 24.0 {
		t.Fatalf("TC-05 单批硬截断预期 24.0h，实际 %+v", got1)
	}

	// 用例 2：双批 50 CU（确认 10h 到期）+ 100 CU（确认 80h 到期），燃速 2.0 CU/h => 10 + 50 = 60.0h（而非 75.0h）。
	twoBatches := Batches{
		{
			ID: "bA", GrantedCU: 50, RemainingCU: 50,
			GrantedAt:       now.Add(-48 * time.Hour).Format(time.RFC3339),
			ExpiresAt:       now.Add(10 * time.Hour).Format(time.RFC3339),
			ExpiryConfirmed: true,
		},
		{
			ID: "bB", GrantedCU: 100, RemainingCU: 100,
			GrantedAt:       now.Add(-24 * time.Hour).Format(time.RFC3339),
			ExpiresAt:       now.Add(80 * time.Hour).Format(time.RFC3339),
			ExpiryConfirmed: true,
		},
	}
	got2 := RunwayHoursWithBatches(twoBatches, 0, 2.0, 0, now)
	if got2 == nil || *got2 != 60.0 {
		t.Fatalf("TC-05 双批 FIFO 模拟预期 60.0h，实际 %+v", got2)
	}

	// 用例 3：未确认批次（expiry_confirmed=false）即使假到期日已过 90 天，也不得被清零或截断 => 50.0h。
	unconfirmed := Batches{{
		ID: "bU", GrantedCU: 100, RemainingCU: 100,
		GrantedAt:       now.AddDate(0, 0, -180).Format(time.RFC3339),
		ExpiresAt:       now.AddDate(0, 0, -90).Format(time.RFC3339),
		ExpiryConfirmed: false,
	}}
	got3 := RunwayHoursWithBatches(unconfirmed, 0, 2.0, 0, now)
	if got3 == nil || *got3 != 50.0 {
		t.Fatalf("未确认批次严禁被假到期日清零或截断，预期 50.0h，实际 %+v", got3)
	}

	// 用例 4：扣除在途估算消耗 2.0 CU => (10 - 2) / 2.0 = 4.0h。
	inflightBatches := Batches{{
		ID: "bI", GrantedCU: 10, RemainingCU: 10,
		GrantedAt:       now.Add(-time.Hour).Format(time.RFC3339),
		ExpiresAt:       now.Add(48 * time.Hour).Format(time.RFC3339),
		ExpiryConfirmed: true,
	}}
	got4 := RunwayHoursWithBatches(inflightBatches, 0, 2.0, 2.0, now)
	if got4 == nil || *got4 != 4.0 {
		t.Fatalf("扣除在途估算消耗后预期 4.0h，实际 %+v", got4)
	}

	// 用例 5：微额余额 < 0.1h 保留 4 位精度不抹零。
	tiny := Batches{{
		ID: "bT", GrantedCU: 1, RemainingCU: 0.05,
		GrantedAt:       now.Add(-time.Hour).Format(time.RFC3339),
		ExpiresAt:       now.Add(48 * time.Hour).Format(time.RFC3339),
		ExpiryConfirmed: true,
	}}
	got5 := RunwayHoursWithBatches(tiny, 0, 2.0, 0, now)
	if got5 == nil || *got5 != 0.025 {
		t.Fatalf("微额余额预期保留 4 位精度 0.025h，实际 %+v", got5)
	}
}
