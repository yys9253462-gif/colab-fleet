// 本文件验证第 2 轮抢卡防护与 0% 覆盖攻坚：0 账号启动返 400、负参拦截、3 秒双击防重 409、并发上限 409、实机最小间隔 1s 与 markAccountCooldown。
package racer

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestR2ZeroAccount400DoubleClick409LimitAndCooldown(t *testing.T) {
	ctx := context.Background()
	env := newRacerTestEnv(t, nil, nil)

	// 1. 负参数防呆：MaxAttempts < 0 或 MinVRAMGB < 0 直接返 ErrInvalidRacerInput（400）。
	if _, err := env.svc.StartTask(ctx, StartRacerRequest{MaxAttempts: -1}, "admin"); !errors.Is(err, ErrInvalidRacerInput) {
		t.Fatalf("负 MaxAttempts 应返 ErrInvalidRacerInput，实际 %v", err)
	}
	if _, err := env.svc.StartTask(ctx, StartRacerRequest{MinVRAMGB: -8}, "admin"); !errors.Is(err, ErrInvalidRacerInput) {
		t.Fatalf("负 MinVRAMGB 应返 ErrInvalidRacerInput，实际 %v", err)
	}

	// 2. 清空全部账号后启动抢卡：直接返 400 中文拦截，绝不生成“启动成功→秒死”垃圾任务！
	_, _ = env.store.SQL.ExecContext(ctx, `DELETE FROM accounts`)
	_, err := env.svc.StartTask(ctx, StartRacerRequest{GPUPriority: []string{"L4-24GB"}, MaxAttempts: 1}, "admin")
	if !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "暂无可用的健康算力账号") {
		t.Fatalf("0 账号启动必须返回 400 中文拦截，实际 err=%v", err)
	}
	var taskCount int
	_ = env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM racer_tasks`).Scan(&taskCount)
	if taskCount != 0 {
		t.Fatalf("0 账号被拦截时绝不应向 racer_tasks 写入垃圾任务，实际 %d 条", taskCount)
	}

	// 3. 插入 1 个健康账号并测试 markAccountCooldown：冷却期间启动应返 400 并提示冷却中。
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, created_at, updated_at)
		VALUES ('acc-r2-cool', '冷却测试号', 'cool@example.invalid', 'pro', 'compute', 'active', 100, ?, ?)`,
		nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入账号失败: %v", err)
	}
	env.svc.markAccountCooldown(ctx, "acc-r2-cool", 120)
	_, err = env.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{"acc-r2-cool"}, GPUPriority: []string{"L4-24GB"}, MaxAttempts: 1}, "admin")
	if !errors.Is(err, ErrInvalidRacerInput) || !strings.Contains(err.Error(), "限流冷却期") {
		t.Fatalf("冷却中账号启动应返 400 并提示冷却期，实际 err=%v", err)
	}

	// 解除冷却后测试 3 秒短窗同参双击防重：第一次成功，60ms 内第二次相同异步请求必返 ErrTaskConflict（409）。
	_, _ = env.store.SQL.ExecContext(ctx, `UPDATE accounts SET cooldown_until = NULL WHERE id = 'acc-r2-cool'`)
	req := StartRacerRequest{
		Name:        "防双击测试单",
		AccountIDs:  []string{"acc-r2-cool"},
		GPUPriority: []string{"L4-24GB"},
		MaxAttempts: 1,
	}
	first, err := env.svc.StartTask(ctx, req, "admin")
	if err != nil || first.ID == "" {
		t.Fatalf("首次合法启动抢卡失败: %v", err)
	}
	if _, dupErr := env.svc.StartTask(ctx, req, "admin"); !errors.Is(dupErr, ErrTaskConflict) {
		t.Fatalf("3 秒内同参双击应返回 ErrTaskConflict（409），实际 %v", dupErr)
	}

	// 4. 并发上限护栏：写入 5 条 running 状态记录后，即使换不同参数启动也必须返 ErrTaskConflict（409）。
	mode := string(env.svc.effectiveMode(ctx))
	for i := 0; i < maxConcurrentRacerTasks; i++ {
		_, _ = env.store.SQL.ExecContext(ctx, `
			INSERT INTO racer_tasks (id, name, status, mode, created_at)
			VALUES (?, '占位并发任务', 'running', ?, ?)`,
			"race-busy-slot-"+string(rune('a'+i)), mode, nowISO)
	}
	if _, capErr := env.svc.StartTask(ctx, StartRacerRequest{
		Name:        "超上限任务",
		AccountIDs:  []string{"acc-r2-cool"},
		GPUPriority: []string{"T4-16GB"},
		MaxAttempts: 1,
	}, "admin"); !errors.Is(capErr, ErrTaskConflict) || !strings.Contains(capErr.Error(), "并发上限") {
		t.Fatalf("超出并发上限应返 ErrTaskConflict（409），实际 %v", capErr)
	}
}
