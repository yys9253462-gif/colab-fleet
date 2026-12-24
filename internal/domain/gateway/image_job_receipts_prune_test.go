package gateway

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestImageJobReceiptPruningProtectsNonTerminalAndUncertain 验证终态回执按保留窗口与数量上限裁剪，
// 同时严格保护所有非终态与未确认态回执不被误删。
func TestImageJobReceiptPruningProtectsNonTerminalAndUncertain(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "prune.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	defer store.Close()

	svc := &Service{store: store}
	now := time.Date(2026, 12, 24, 14, 0, 0, 0, time.UTC)

	insert := func(id, status string, updated time.Time) {
		t.Helper()
		ts := updated.UTC().Format(time.RFC3339Nano)
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_image_job_receipts
			(id, key_id, model, mode, status, node_id, delivery, cached, error_code, created_at, updated_at)
			VALUES (?, 'k-1', 'flux', 'live', ?, '', 'file_url', 0, '', ?, ?)`,
			id, status, ts, ts); err != nil {
			t.Fatalf("写入测试回执 %s 失败：%v", id, err)
		}
	}

	// 1. 超过保留期的终态回执：应当被清理
	insert("old-completed", "completed", now.Add(-10*24*time.Hour))
	insert("old-failed", "failed", now.Add(-8*24*time.Hour))
	insert("old-cancelled", "cancelled", now.Add(-9*24*time.Hour))

	// 2. 保留期内的终态回执（共 4 条，后续将上限设为 2 条，应仅保留最新的 2 条）
	insert("recent-term-1", "completed", now.Add(-4*time.Hour))
	insert("recent-term-2", "failed", now.Add(-3*time.Hour))
	insert("recent-term-3", "cancelled", now.Add(-2*time.Hour))
	insert("recent-term-4", "completed", now.Add(-1*time.Hour))

	// 3. 远早于保留期的非终态与未确认态回执：绝对不能被清理
	insert("old-queued", "queued", now.Add(-30*24*time.Hour))
	insert("old-running", "running", now.Add(-30*24*time.Hour))
	insert("old-cancelling", "cancelling", now.Add(-30*24*time.Hour))
	insert("old-uncertain", "uncertain", now.Add(-30*24*time.Hour))

	deleted, err := svc.pruneImageJobReceipts(ctx, now, 7*24*time.Hour, 2)
	if err != nil {
		t.Fatalf("执行回执裁剪失败：%v", err)
	}
	if deleted != 5 {
		t.Fatalf("期望删除 5 条终态回执（3 条超期 + 2 条超上限），实际删除 %d 条", deleted)
	}

	remaining := map[string]string{}
	rows, err := store.Reader().QueryContext(ctx, `SELECT id, status FROM gateway_image_job_receipts`)
	if err != nil {
		t.Fatalf("回读剩余回执失败：%v", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			t.Fatalf("扫描回执失败：%v", err)
		}
		remaining[id] = status
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("遍历回执失败：%v", err)
	}

	mustKeep := []string{
		"recent-term-3", "recent-term-4",
		"old-queued", "old-running", "old-cancelling", "old-uncertain",
	}
	if len(remaining) != len(mustKeep) {
		t.Fatalf("剩余回执数量不符：实际 %v，期望仅保留 %v", remaining, mustKeep)
	}
	for _, id := range mustKeep {
		if _, ok := remaining[id]; !ok {
			t.Fatalf("受保护或应保留的回执 %s 被误删，当前剩余：%v", id, remaining)
		}
	}

	// 验证裁剪语句符合外部关系库静态方言守卫。
	for _, q := range []string{
		`DELETE FROM gateway_image_job_receipts WHERE status IN ('completed', 'failed', 'cancelled') AND updated_at < ?`,
		`DELETE FROM gateway_image_job_receipts WHERE status IN ('completed', 'failed', 'cancelled') AND id NOT IN (SELECT id FROM gateway_image_job_receipts WHERE status IN ('completed', 'failed', 'cancelled') ORDER BY updated_at DESC, id DESC LIMIT ?)`,
	} {
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, q); err != nil {
			t.Fatalf("裁剪语句未通过外部关系库方言守卫：%v", err)
		}
	}
}
