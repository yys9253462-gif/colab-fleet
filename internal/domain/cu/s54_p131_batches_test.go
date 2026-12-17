package cu

import (
	"testing"
	"time"
)

// TestS54P131DeductIDsAndRestoreExcluding 验证 P1-31 底层批次操作：
// DeductIDs 仅扣指定手工批次而不动原临期官方批次；RestoreExcluding 回补时不灌回已撤回手工批次。
func TestS54P131DeductIDsAndRestoreExcluding(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	bs := Batches{
		{ID: "official-10d", GrantedCU: 100, RemainingCU: 80, GrantedAt: now.AddDate(0, 0, -80).Format(time.RFC3339), ExpiresAt: now.AddDate(0, 0, 10).Format(time.RFC3339)},
		{ID: "manual-90d", GrantedCU: 30, RemainingCU: 30, GrantedAt: now.Format(time.RFC3339), ExpiresAt: now.AddDate(0, 0, 90).Format(time.RFC3339)},
	}
	bs.Prepare(now)
	ids := map[string]bool{"manual-90d": true}

	if got := bs.DeductIDs(30, ids); got != 30 {
		t.Fatalf("DeductIDs 实际扣减=%.4f want=30", got)
	}
	if bs[0].RemainingCU != 80 || bs[1].RemainingCU != 0 {
		t.Fatalf("扣回手工批时误动官方批：official=%.4f manual=%.4f", bs[0].RemainingCU, bs[1].RemainingCU)
	}
	if rem := bs.RestoreExcluding(20, ids); rem != 0 {
		t.Fatalf("RestoreExcluding 剩余未回补=%.4f want=0", rem)
	}
	if bs[0].RemainingCU != 100 || bs[1].RemainingCU != 0 {
		t.Fatalf("回补估算时灌回了手工批：official=%.4f manual=%.4f", bs[0].RemainingCU, bs[1].RemainingCU)
	}
}

// TestS54REV205RestoreIDsAndRemainingByIDs 验证 REV2-05：
// RestoreIDs 仅向指定手工批封顶回补已印证额度，RemainingByIDs 准确汇总指定批次剩余额度。
func TestS54REV205RestoreIDsAndRemainingByIDs(t *testing.T) {
	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	bs := Batches{
		{ID: "official-10d", GrantedCU: 100, RemainingCU: 0, GrantedAt: now.AddDate(0, 0, -80).Format(time.RFC3339), ExpiresAt: now.AddDate(0, 0, 10).Format(time.RFC3339)},
		{ID: "manual-90d", GrantedCU: 10, RemainingCU: 0, GrantedAt: now.Format(time.RFC3339), ExpiresAt: now.AddDate(0, 0, 90).Format(time.RFC3339)},
	}
	bs.Prepare(now)
	ids := map[string]bool{"manual-90d": true}

	if got := bs.RemainingByIDs(ids); got != 0 {
		t.Fatalf("初始手工批剩余应为 0，实际 %.4f", got)
	}
	if applied := bs.RestoreIDs(4, ids); applied != 4 {
		t.Fatalf("RestoreIDs 实际回补=%.4f want=4", applied)
	}
	if bs[0].RemainingCU != 0 || bs[1].RemainingCU != 4 || bs.RemainingByIDs(ids) != 4 {
		t.Fatalf("手工批封顶回补异常：official=%.4f manual=%.4f", bs[0].RemainingCU, bs[1].RemainingCU)
	}
	if rem := bs.RestoreExcluding(5, ids); rem != 0 {
		t.Fatalf("RestoreExcluding 剩余未回补=%.4f want=0", rem)
	}
	if bs[0].RemainingCU != 5 || bs[1].RemainingCU != 4 {
		t.Fatalf("剩余回补未精准归回官方批：official=%.4f manual=%.4f", bs[0].RemainingCU, bs[1].RemainingCU)
	}
}
