package accounts

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M1507TransferManualBatchDuplicateAndDanglingIDs 验证 S55-P2-37（M15-07）：
// 1. DeleteExpiredBatches 物理删除已耗尽（remaining_cu<=0）手工批时必须同步将其从快照 manual_batch_ids/manual_batch_amounts 移出；
// 2. 凭证迁移导入重映射 manual_batch_ids/manual_batch_amounts 时仅保留命中 batchIDMap 的目标新批号，丢弃悬空源旧批号；
// 3. 同账号批次数组存在重复非空源批号 b.ID 时返回 ErrInvalidInput，禁止静默覆盖。
func TestS55M1507TransferManualBatchDuplicateAndDanglingIDs(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 18, 0, 0, 0, time.UTC)

	t.Run("DeleteExpiredBatches删除归零手工批同步清理快照追踪批号", func(t *testing.T) {
		svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "m1507-prune", Email: "m1507-prune@example.invalid",
			Role: "compute", Tier: "pro", CUBalance: 100,
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `
			UPDATE accounts
			SET last_cu_observed_at=?, last_cu_observed_balance=100,
			    last_cu_official_snapshot='{"current_balance":100,"observed_stop_ids":[]}'
			WHERE id=?`, formatISOUTC(now), acc.ID); err != nil {
			t.Fatal(err)
		}
		added, err := svc.AddBatch(ctx, acc.ID, AddBatchInput{GrantedCU: 20, ValidDays: 10, Note: "待耗尽手工批"}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 模拟该未过期手工批被停机估算耗尽至 0，随后执行 DeleteExpiredBatches 物理删除。
		if _, err := store.SQL.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu=0 WHERE id=?`, added.ID); err != nil {
			t.Fatal(err)
		}
		n, err := svc.DeleteExpiredBatches(ctx, acc.ID, "admin")
		if err != nil || n != 1 {
			t.Fatalf("期望清理 1 笔归零批次，实际 n=%d err=%v", n, err)
		}

		var snapRaw string
		if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(last_cu_official_snapshot,'') FROM accounts WHERE id=?`, acc.ID).Scan(&snapRaw); err != nil {
			t.Fatal(err)
		}
		var snap officialBalanceSnapshot
		if err := json.Unmarshal([]byte(snapRaw), &snap); err != nil {
			t.Fatal(err)
		}
		for _, id := range snap.ManualBatchIDs {
			if id == added.ID {
				t.Fatalf("DeleteExpiredBatches 删除归零手工批后快照仍残留已删批号 %q：%s", added.ID, snapRaw)
			}
		}
		if _, exists := snap.ManualBatchAmounts[added.ID]; exists {
			t.Fatalf("DeleteExpiredBatches 删除归零手工批后 manual_batch_amounts 仍残留 %q：%s", added.ID, snapRaw)
		}
	})

	t.Run("迁移导入丢弃悬空旧批号并仅保留命中映射的新批号", func(t *testing.T) {
		dst, dstStore, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		amt := 100.0
		payload := transferPayload{
			Accounts: []transferAccount{
				{
					Alias:          "m1507-dangling",
					Email:          "m1507-dangling@example.invalid",
					Tier:           "pro",
					Role:           "compute",
					Status:         "active",
					CUBalance:      120,
					CUTotalGranted: 120,
					Credentials: map[string]any{
						"access_token": "FAKE-TOK-M1507-TEST-ONLY",
						"expires_at":   formatISOUTC(now.Add(24 * time.Hour)),
					},
					Batches: []transferBatch{
						{
							ID:          "",
							GrantedCU:   100,
							RemainingCU: 100,
							GrantedAt:   formatISOUTC(now.Add(-time.Hour)),
							ExpiresAt:   formatISOUTC(now.AddDate(0, 0, 90)),
							Note:        "官方批",
						},
						{
							ID:          "src-manual-valid",
							GrantedCU:   20,
							RemainingCU: 20,
							GrantedAt:   formatISOUTC(now.Add(-10 * time.Minute)),
							ExpiresAt:   formatISOUTC(now.AddDate(0, 0, 2)),
							Note:        "有效手工批",
						},
					},
					transferOrigin: transferOrigin{
						ObservedAt:      formatISOUTC(now),
						ObservedBalance: 100,
						OfficialSnapshot: transferOfficialSnapshot{
							Amount:             &amt,
							ManualBatchDeltaCU: 20,
							ManualBatchIDs:     []string{"src-manual-valid", "src-manual-dangling-gone"},
							ManualBatchAmounts: map[string]float64{
								"src-manual-valid":         20,
								"src-manual-dangling-gone": 15,
							},
						},
					},
				},
			},
		}
		bundle, err := plainTransfer(payload, now)
		if err != nil {
			t.Fatal(err)
		}
		imp, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: string(bundle)}, "admin")
		if err != nil || imp.Created != 1 {
			t.Fatalf("导入失败：out=%+v err=%v", imp, err)
		}
		dstAccID := imp.Items[0].AccountID
		var snapRaw string
		if err := dstStore.Reader().QueryRowContext(ctx, `SELECT COALESCE(last_cu_official_snapshot,'') FROM accounts WHERE id=?`, dstAccID).Scan(&snapRaw); err != nil {
			t.Fatal(err)
		}
		var snap officialBalanceSnapshot
		if err := json.Unmarshal([]byte(snapRaw), &snap); err != nil {
			t.Fatal(err)
		}
		if len(snap.ManualBatchIDs) != 1 {
			t.Fatalf("悬空源旧批号未被丢弃，期望仅保留 1 条已映射批号，实际：%v (raw=%s)", snap.ManualBatchIDs, snapRaw)
		}
		if snap.ManualBatchIDs[0] == "src-manual-dangling-gone" || snap.ManualBatchIDs[0] == "src-manual-valid" {
			t.Fatalf("目标快照仍含未重映射的源库旧批号：%v", snap.ManualBatchIDs)
		}
		var exists int
		if err := dstStore.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM cu_batches WHERE id=? AND account_id=?`, snap.ManualBatchIDs[0], dstAccID).Scan(&exists); err != nil || exists != 1 {
			t.Fatalf("重映射后的批号 %q 在目标库不存在", snap.ManualBatchIDs[0])
		}
		if len(snap.ManualBatchAmounts) != 1 || snap.ManualBatchAmounts[snap.ManualBatchIDs[0]] != 20 {
			t.Fatalf("manual_batch_amounts 未同步重映射或未丢弃悬空键：%v", snap.ManualBatchAmounts)
		}
	})

	t.Run("同账号重复非空源批号被prepareTransferAccount拦截返回ErrInvalidInput", func(t *testing.T) {
		dst, _, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }))
		payload := transferPayload{
			Accounts: []transferAccount{
				{
					Alias:          "m1507-dup",
					Email:          "m1507-dup@example.invalid",
					Tier:           "pro",
					Role:           "compute",
					Status:         "active",
					CUBalance:      40,
					CUTotalGranted: 40,
					Credentials: map[string]any{
						"access_token": "FAKE-TOK-M1507-DUP-ONLY",
						"expires_at":   formatISOUTC(now.Add(24 * time.Hour)),
					},
					Batches: []transferBatch{
						{
							ID:          "dup-batch-id",
							GrantedCU:   20,
							RemainingCU: 20,
							GrantedAt:   formatISOUTC(now.Add(-time.Hour)),
							ExpiresAt:   formatISOUTC(now.AddDate(0, 0, 5)),
						},
						{
							ID:          "dup-batch-id",
							GrantedCU:   20,
							RemainingCU: 20,
							GrantedAt:   formatISOUTC(now.Add(-30 * time.Minute)),
							ExpiresAt:   formatISOUTC(now.AddDate(0, 0, 5)),
						},
					},
				},
			},
		}
		// 1. 直接验证 prepareTransferAccount 拦截重复源批号并返回 ErrInvalidInput。
		var row preparedTransferAccount
		if prepErr := dst.prepareTransferAccount(ctx, payload.Accounts[0], &row); !errors.Is(prepErr, ErrInvalidInput) {
			t.Fatalf("同账号重复非空源批号应由 prepareTransferAccount 返回 ErrInvalidInput，实际：%v", prepErr)
		}
		// 2. 验证 ImportCredentials 端到端拒绝该账号入库（Failed=1, Created=0）。
		bundle, err := plainTransfer(payload, now)
		if err != nil {
			t.Fatal(err)
		}
		imp, err := dst.ImportCredentials(ctx, CredentialImportInput{Bundle: string(bundle)}, "admin")
		if err != nil || imp.Created != 0 || imp.Failed != 1 || len(imp.Items) != 1 || imp.Items[0].Result != "failed" {
			t.Fatalf("重复非空源批号账号不应导入成功：imp=%+v err=%v", imp, err)
		}
	})
}
