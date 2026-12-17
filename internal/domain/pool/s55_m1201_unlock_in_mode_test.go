package pool

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestS55M1201UnlockNodeByHolderInMode 验证 M12-01（S55-P1-14）：
// 1）节点在实机模式下被领卡加锁后，即便运行模式并发切为演练模式，外部 UnlockNodeByHolder 仍严格拒绝跨模式解锁；
// 2）新增受限补偿方法 UnlockNodeByHolderInMode(ctx, id, nodeMode, expectedHolder) 按已知原模式与明确持有人原子 CAS 释放独占锁；
// 3）空模式、空持有者、错模式、错持有者均返回 ErrNodeStateConflict 且不解锁，不存在节点返回 ErrNodeNotFound，重复调用幂等返回 nil。
func TestS55M1201UnlockNodeByHolderInMode(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	seedAccountAndColabNode(t, e.store, "acc-m1201", "n-m1201", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
	// 在 live 模式下为节点加独占锁。
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET lock_holder='mcp-holder-1', locked_at=? WHERE id='n-m1201'`, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	// 模拟管理员并发将全局运行模式切换为 simulation。
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings(key, value_json, updated_at) VALUES('runtime_mode', '"simulation"', ?)`, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	readHolder := func() string {
		t.Helper()
		var h string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(lock_holder, '') FROM pool_nodes WHERE id='n-m1201'`).Scan(&h); err != nil {
			t.Fatal(err)
		}
		return h
	}

	// 1. 外部 UnlockNodeByHolder 跨模式拦截契约必须保持不变。
	if unlocked, err := e.svc.UnlockNodeByHolder(ctx, "n-m1201", "mcp-holder-1"); unlocked || !errors.Is(err, ErrNodeStateConflict) {
		t.Fatalf("跨模式 UnlockNodeByHolder 必须继续返回 ErrNodeStateConflict，实际 unlocked=%v err=%v", unlocked, err)
	}
	if got := readHolder(); got != "mcp-holder-1" {
		t.Fatalf("跨模式拦截失败，锁已被意外清除：%q", got)
	}

	// 2. UnlockNodeByHolderInMode 校验必填参数、错模式与错持有者。
	for _, tc := range []struct {
		name   string
		id     string
		mode   string
		holder string
		want   error
	}{
		{"空节点编号", "", "live", "mcp-holder-1", ErrNodeNotFound},
		{"不存在节点", "n-m1201-missing", "live", "mcp-holder-1", ErrNodeNotFound},
		{"空模式拒绝", "n-m1201", "", "mcp-holder-1", ErrNodeStateConflict},
		{"空持有者拒绝", "n-m1201", "live", "   ", ErrNodeStateConflict},
		{"错模式拒绝", "n-m1201", "simulation", "mcp-holder-1", ErrNodeStateConflict},
		{"错持有者拒绝", "n-m1201", "live", "other-holder", ErrNodeStateConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := e.svc.UnlockNodeByHolderInMode(ctx, tc.id, tc.mode, tc.holder)
			if !errors.Is(err, tc.want) {
				t.Fatalf("用例「%s」期望错误 %v，实得 %v", tc.name, tc.want, err)
			}
			if got := readHolder(); got != "mcp-holder-1" {
				t.Fatalf("用例「%s」异常修改了独占锁：%q", tc.name, got)
			}
		})
	}

	// 3. 传入正确原模式与原持有者完成原子 CAS 补偿解锁（即便当前全局模式已切为 simulation）。
	if err := e.svc.UnlockNodeByHolderInMode(ctx, "n-m1201", "live", "mcp-holder-1"); err != nil {
		t.Fatalf("按原模式与持有者补偿解锁失败：%v", err)
	}
	if got := readHolder(); got != "" {
		t.Fatalf("补偿解锁后数据库 lock_holder 应清空，实得 %q", got)
	}
	var lockedAt *string
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT locked_at FROM pool_nodes WHERE id='n-m1201'`).Scan(&lockedAt); err != nil {
		t.Fatal(err)
	}
	if lockedAt != nil {
		t.Fatalf("补偿解锁后 locked_at 应置空，实得 %q", *lockedAt)
	}
	// 核对审计日志已记录释放事件。
	var auditCount int
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_logs WHERE action='pool.node_unlocked' AND resource='n-m1201'`).Scan(&auditCount); err != nil {
		t.Fatal(err)
	}
	if auditCount != 1 {
		t.Fatalf("期望写入 1 条 pool.node_unlocked 审计记录，实得 %d", auditCount)
	}

	// 4. 重复调用幂等返回 nil。
	if err := e.svc.UnlockNodeByHolderInMode(context.Background(), "n-m1201", "live", "mcp-holder-1"); err != nil {
		t.Fatalf("无锁节点重复补偿解锁应幂等返回 nil，实得 %v", err)
	}
}
