// 本文件验证节点条件认领：已被他人加锁的节点不可再被认领。
package pool

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestR10ClaimNodeLockIsExclusive(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := core.UTCNowISO()
	if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-r10', 'r10', 'colab', 'L4-24GB', 24, 'running', 'live', ?, ?, ?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := env.svc.ClaimNodeLock(ctx, "node-r10", "agent-a"); err != nil || !ok {
		t.Fatalf("首次认领应成功: ok=%v err=%v", ok, err)
	}
	if _, ok, err := env.svc.ClaimNodeLock(ctx, "node-r10", "agent-b"); err != nil || ok {
		t.Fatalf("已加锁节点不得被第二个智能体认领: ok=%v err=%v", ok, err)
	}
	var holder string
	_ = env.store.SQL.QueryRow(`SELECT lock_holder FROM pool_nodes WHERE id='node-r10'`).Scan(&holder)
	if holder != "agent-a" {
		t.Fatalf("锁持有者被覆盖: %q", holder)
	}
}
