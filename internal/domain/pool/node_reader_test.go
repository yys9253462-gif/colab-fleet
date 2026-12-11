package pool

import (
	"context"
	"testing"
	"time"
)

func TestPoolReadsCommittedTelemetryWhileWriterIsBusy(t *testing.T) {
	e := newPoolTestEnv(t)
	seedAccountAndColabNode(t, e.store, "account", "node", 200, 1.96, "2026-12-10T08:00:00Z", "")
	tx, err := e.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec("UPDATE pool_nodes SET vram_used_gb=1, status='stopped' WHERE id='node'"); err != nil {
		t.Fatal(err)
	}
	t.Run("列表及统计", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		items, stats, err := e.svc.ListNodes(ctx, "colab", "running")
		if err != nil || len(items) != 1 || items[0].ID != "node" || stats.UsedVRAMGB != 24 || stats.ActiveBillingNodes != 1 {
			t.Fatalf("读取已提交的显存与计费统计失败：%v，节点数 %d，已用 %.1f", err, len(items), stats.UsedVRAMGB)
		}
	})
	t.Run("详情", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		node, err := e.svc.GetNode(ctx, "node")
		if err != nil || node.Status != "running" || node.VRAMUsedGB != 24 {
			t.Fatalf("读取已提交的节点详情失败：%v，状态 %s，已用 %.1f", err, node.Status, node.VRAMUsedGB)
		}
	})
}
