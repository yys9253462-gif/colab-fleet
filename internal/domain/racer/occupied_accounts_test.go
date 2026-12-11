package racer

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const insertOccupiedGPU = `INSERT INTO pool_nodes
	(id,name,source_type,account_id,gpu_type,status,mode,created_at,updated_at,last_heartbeat_at)
	VALUES ('held-gpu','已持有显卡','colab','acc-r1','T4-16GB','running',?,'2026-01-01','2026-01-01','2026-01-01')`

func confirmFixtureWinnerStopped(t *testing.T, env *racerTestEnv, task RacerTaskOut) {
	t.Helper()
	if task.WinnerNodeID == nil {
		t.Fatal("演练任务没有胜出节点")
	}
	res, err := env.store.SQL.Exec(`UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id=?`, *task.WinnerNodeID)
	if err != nil {
		t.Fatal(err)
	}
	if changed, err := res.RowsAffected(); err != nil || changed != 1 {
		t.Fatalf("更新演练节点 %s 的确认停机状态失败：%v", *task.WinnerNodeID, err)
	}
}

func TestOccupiedAccountStartAndRetry(t *testing.T) {
	ctx := context.Background()
	env := newRacerTestEnv(t, nil, nil)
	const alias = "主力竞速号A"
	mode := string(env.svc.effectiveMode(ctx))
	if _, err := env.store.SQL.Exec(insertOccupiedGPU, mode); err != nil {
		t.Fatal(err)
	}
	req := StartRacerRequest{AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, ExecuteSync: true}
	checkBlocked := func(err error) {
		t.Helper()
		if !errors.Is(err, ErrTaskConflict) || !strings.Contains(err.Error(), "显卡") || !strings.Contains(err.Error(), alias) {
			t.Fatalf("应说明哪个账号已持有显卡，实际 %v", err)
		}
	}
	_, err := env.svc.StartTask(ctx, req, "admin")
	checkBlocked(err)
	_, err = env.svc.StartTask(ctx, StartRacerRequest{MaxAttempts: 1, ExecuteSync: true}, "admin")
	if err == nil || !strings.Contains(err.Error(), "显卡") {
		t.Fatalf("全池均已占卡应说明原因，实际 %v", err)
	}
	if _, err = env.store.SQL.Exec(`INSERT INTO accounts (id,alias,email,tier,role,status,cu_balance,created_at,updated_at)
		VALUES ('free','空闲号','free@example.test','pro','compute','active',300,'2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	req.AccountIDs = []string{"acc-r1", "free"}
	_, err = env.svc.StartTask(ctx, req, "admin")
	checkBlocked(err)
	var count int
	if err = env.store.Reader().QueryRowContext(ctx, "SELECT count(*) FROM racer_tasks").Scan(&count); err != nil || count != 0 {
		t.Fatalf("拦截时已产生 %d 条任务：%v", count, err)
	}
	if _, err = env.store.SQL.Exec(`INSERT INTO racer_tasks (id,name,status,account_ids_json,created_at,mode)
		VALUES ('previous','历史抢卡','failed','["acc-r1"]','2026-01-01',?)`, mode); err != nil {
		t.Fatal(err)
	}
	_, err = env.svc.RetryTask(ctx, "previous", "admin")
	checkBlocked(err)
}

func TestOccupiedAccountFullPoolDispatch(t *testing.T) {
	ctx := context.Background()
	var occupiedCalls, freeCalls atomic.Int32
	alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		if r.AccountID == "acc-r1" {
			occupiedCalls.Add(1)
		} else if r.AccountID == "free" {
			freeCalls.Add(1)
		}
		return nil, errors.New("no capacity")
	}}
	env := newRacerTestEnv(t, alloc, nil)
	if _, err := env.store.SQL.Exec(insertOccupiedGPU, env.svc.effectiveMode(ctx)); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`INSERT INTO accounts (id,alias,email,tier,role,status,cu_balance,created_at,updated_at)
		VALUES ('free','空闲号','free@example.test','pro','compute','active',300,'2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.StartTask(ctx, StartRacerRequest{MaxAttempts: 1, ExecuteSync: true}, "admin"); err != nil {
		t.Fatal(err)
	}
	if occupiedCalls.Load() != 0 || freeCalls.Load() != 1 {
		t.Fatalf("占卡账号申请 %d 次，空闲账号申请 %d 次", occupiedCalls.Load(), freeCalls.Load())
	}
}

func TestOccupiedAccountRecheckedBeforeNextRound(t *testing.T) {
	var env *racerTestEnv
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		if calls.Add(1) == 1 {
			if _, err := env.store.SQL.ExecContext(ctx, insertOccupiedGPU, r.Mode); err != nil {
				t.Error(err)
			}
		}
		return nil, errors.New("no capacity")
	}}
	env = newRacerTestEnv(t, alloc, nil)
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		AccountIDs: []string{"acc-r1"}, MaxAttempts: 2, IntervalSeconds: 0.05, ExecuteSync: true,
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 1 || task.Status != "failed" || len(task.Logs) == 0 || !strings.Contains(task.Logs[len(task.Logs)-1].Message, "已持有显卡") {
		t.Fatalf("账号持卡后应终止派发并说明原因，实际 %d 次申请，终态 %s，日志 %v", calls.Load(), task.Status, task.Logs)
	}
}

func TestOccupiedAccountOverlapWhileOtherTaskAllocating(t *testing.T) {
	for _, tc := range []struct {
		name   string
		first  []string
		second []string
		sync   bool
	}{
		{"全池后显式", nil, []string{"acc-r1"}, false},
		{"显式后全池", []string{"acc-r1"}, nil, false},
		{"同步请求重叠", []string{"acc-r1"}, []string{"acc-r1"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			var calls atomic.Int32
			entered := make(chan struct{})
			release := make(chan struct{})
			alloc := &scriptedAllocator{fn: func(ctx context.Context, _ AllocateRequest) (*AllocateResult, error) {
				if calls.Add(1) == 1 {
					close(entered)
					select {
					case <-release:
					case <-ctx.Done():
					}
				}
				return nil, errors.New("no capacity")
			}}
			env := newRacerTestEnv(t, alloc, nil)
			defer close(release)
			_, err := env.svc.StartTask(ctx, StartRacerRequest{Name: "先发请求", AccountIDs: tc.first, MaxAttempts: 1}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("先发请求未进入分配器")
			}
			_, err = env.svc.StartTask(ctx, StartRacerRequest{Name: "重叠请求", AccountIDs: tc.second, MaxAttempts: 1, ExecuteSync: tc.sync}, "admin")
			if !errors.Is(err, ErrTaskConflict) {
				t.Fatalf("同号在途申请发生重叠，后发请求错误 %v", err)
			}
		})
	}
}

func TestFullPoolAndExplicitPublicAccountCanRaceIndependently(t *testing.T) {
	for _, fullFirst := range []bool{true, false} {
		first, second := []string(nil), []string{"acc-r1"}
		name := "全池先启动"
		if !fullFirst {
			first, second = second, first
			name = "公开账号先启动"
		}
		t.Run(name, func(t *testing.T) {
			firstAccount := make(chan string, 1)
			secondAccount := make(chan string, 1)
			release := make(chan struct{})
			var calls atomic.Int32
			alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if calls.Add(1) == 1 {
					firstAccount <- r.AccountID
					select {
					case <-release:
					case <-ctx.Done():
					}
				} else {
					secondAccount <- r.AccountID
				}
				return nil, errors.New("no capacity")
			}}
			env := newRacerTestEnv(t, alloc, nil)
			defer close(release)
			if _, err := env.store.SQL.Exec(`INSERT INTO accounts (id,alias,email,tier,role,status,cu_balance,created_at,updated_at)
				VALUES ('free','空闲号','free@example.test','pro','compute','active',300,'2026-01-01','2026-01-01')`); err != nil {
				t.Fatal(err)
			}
			if _, err := env.store.SQL.Exec(`INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES ('acc-r1','live','fixture')`); err != nil {
				t.Fatal(err)
			}
			ctx := context.Background()
			if _, err := env.svc.StartTask(ctx, StartRacerRequest{AccountIDs: first, MaxAttempts: 1}, "admin"); err != nil {
				t.Fatal(err)
			}
			var active string
			select {
			case active = <-firstAccount:
			case <-time.After(5 * time.Second):
				t.Fatal("先发请求未调用分配器")
			}
			if _, err := env.svc.StartTask(ctx, StartRacerRequest{AccountIDs: second, MaxAttempts: 1, ExecuteSync: true}, "admin"); err != nil {
				t.Fatalf("全池不含公开授权账号，两种请求应可独立执行：%v", err)
			}
			select {
			case next := <-secondAccount:
				if next == active {
					t.Fatalf("两个任务派给了相同账号 %s", active)
				}
			default:
				t.Fatal("独立任务未向分配器发送请求")
			}
		})
	}
}
