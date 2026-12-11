package racer

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
)

type timeoutFailoverAllocator struct {
	attempts atomic.Int32
}

func (a *timeoutFailoverAllocator) Allocate(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
	n := a.attempts.Add(1)
	if n == 1 && req.CandidateID == "pn-us-1" {
		return nil, context.DeadlineExceeded
	}
	return &AllocateResult{
		RuntimeID:       "rt-ok",
		AccountID:       req.AccountID,
		GPUType:         "L4-24GB",
		VRAMTotalGB:     24,
		VerifiedVRAMGB:  24,
		DiskTotalGB:     195,
		CUPerHour:       4.82,
		ColabEndpoint:   "m-s-timeout-failover",
		AllocatedRegion: req.RegionLabel,
		Mode:            "live",
	}, nil
}

func (a *timeoutFailoverAllocator) Release(_ context.Context, _ ReleaseRequest) (bool, error) {
	return true, nil
}

type twoNodeUSProvider struct{}

func (twoNodeUSProvider) PickRegionDialer(_ context.Context, _ string) (DialFunc, *RegionCandidate, error) {
	return nil, nil, nil
}

func (twoNodeUSProvider) ResolveRegionSlots(_ context.Context, _ []string, _ bool) ([]RegionExitSlot, error) {
	return []RegionExitSlot{
		{
			RegionCode:  "US",
			RegionLabel: "美国",
			RegionFlag:  "🇺🇸",
			Candidates: []RegionCandidate{
				{NodeID: "pn-us-1", NodeName: "美国主节点", RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸"},
				{NodeID: "pn-us-2", NodeName: "美国备胎节点", RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸"},
			},
		},
	}, nil
}

func TestPhase2RacerTimeoutFailoverNativeCLIEligibilityAndTaskCRUD(t *testing.T) {
	ctx := context.Background()
	alloc := &timeoutFailoverAllocator{}
	env := newRacerTestEnv(t, alloc, twoNodeUSProvider{})

	// 1. 验证未同步余额的原生 CLI 账号可参与全池抢卡（不再被静默踢出）。
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cli_profile_dir, created_at, updated_at)
		VALUES ('acc-cli-1', '原生CLI号', 'cli1@example.test', 'pro', 'compute', 'active', 0, 'cli-00000000000000000000000000000001', '2026-01-01T00:00:00Z', '2026-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, account_id, result_status, balance_synced, expires_at)
		VALUES ('cli-00000000000000000000000000000001', '原生CLI号', 'acc-cli-1', 'registered', 0, '2099-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatal(err)
	}
	skips := 0
	eligible, _, err := env.svc.loadEligibleAccounts(ctx, string(env.svc.effectiveMode(ctx)), nil, false, &skips, func(string, string, string, string, string, int) {}, 1)
	if err != nil {
		t.Fatal(err)
	}
	foundCLI := false
	for _, a := range eligible {
		if a.id == "acc-cli-1" {
			foundCLI = true
		}
	}
	if !foundCLI {
		t.Fatalf("待同步余额的原生 CLI 账号应允许参与全池抢卡，实际候选：%v", eligible)
	}

	// 2. 验证单路超时触发同国代理熔断并热切备胎，且启动日志省略“最低显存：0GB”。
	incDirect := false
	task, err := env.svc.StartTask(ctx, StartRacerRequest{
		Name:                   "超时熔断验证",
		AccountIDs:             []string{"acc-r1"},
		GPUPriority:            []string{"L4-24GB"},
		MinVRAMGB:              0,
		MaxAttempts:            1,
		MultiRegionEnabled:     true,
		RegionCodes:            []string{"US"},
		IncludeDirectRegion:    &incDirect,
		RegionProbeConcurrency: 1,
		ExecuteSync:            true,
	}, "admin")
	if err != nil || task.Status != "succeeded" {
		t.Fatalf("超时熔断热切备胎后应胜出: task=%+v err=%v", task, err)
	}
	hasFailover, hasZeroMinVRAM := false, false
	for _, lg := range task.Logs {
		if lg.Type == "region_failover" && strings.Contains(lg.Message, "美国备胎节点") {
			hasFailover = true
		}
		if strings.Contains(lg.Message, "最低显存：0GB") {
			hasZeroMinVRAM = true
		}
	}
	if !hasFailover {
		t.Fatalf("单路超时未触发同国代理熔断热切备胎: logs=%+v", task.Logs)
	}
	if hasZeroMinVRAM {
		t.Fatalf("MinVRAMGB=0 时不应再输出“最低显存：0GB”: logs=%+v", task.Logs)
	}

	// 3. 验证单条任务重试与删除（正向 + 删运行中任务返回 409 负向）。
	confirmFixtureWinnerStopped(t, env, task)
	retried, err := env.svc.RetryTask(ctx, task.ID, "admin")
	if err != nil || !strings.HasSuffix(retried.Name, "（重试）") {
		t.Fatalf("任务重试失败: retried=%+v err=%v", retried, err)
	}
	if err := env.svc.DeleteTask(ctx, task.ID, "admin"); err != nil {
		t.Fatalf("删除已结束任务失败: %v", err)
	}
	if _, err := env.svc.GetTask(ctx, task.ID); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("已删任务应返 ErrTaskNotFound: %v", err)
	}
	// 反向校验：插入一条 running 任务并尝试删除，必须返回 ErrTaskConflict。
	_, _ = env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks (id, name, status, created_at) VALUES ('race-running-guard', '运行中保护', 'running', '2026-01-01T00:00:00Z')`)
	if err := env.svc.DeleteTask(ctx, "race-running-guard", "admin"); !errors.Is(err, ErrTaskConflict) {
		t.Fatalf("删除运行中任务必须返回 ErrTaskConflict，实际 %v", err)
	}

	// 4. 验证常见英文网络报错中文化。
	if cn := FormatProbeErrorCN("Post https://example.com: context deadline exceeded"); !strings.Contains(cn, "超时") {
		t.Fatalf("超时错误未中文化: %s", cn)
	}
	if cn := FormatProbeErrorCN("dial tcp 1.2.3.4:443: connection refused"); !strings.Contains(cn, "中断或拒绝") {
		t.Fatalf("连接拒绝错误未中文化: %s", cn)
	}
	_ = http.StatusConflict
}
