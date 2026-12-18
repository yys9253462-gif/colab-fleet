package racer

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWinnerRetainsBillingWarningAndClassifiesLateA100(t *testing.T) {
	for _, warning := range []bool{true, false} {
		regions, req := cliRegionFixture()
		req.RegionProbeConcurrency = 2
		req.GPUPriority = []string{"T4-16GB", "A100-80GB"}
		ready := make(chan struct{})
		alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			card := cliReceipt(r, "ep-"+r.RegionCode)
			if r.RegionCode == "US" {
				select {
				case <-ready:
				case <-time.After(time.Second):
					return nil, context.DeadlineExceeded
				}
				if warning {
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				return card, nil
			}
			close(ready)
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
				return nil, context.DeadlineExceeded
			}
			if !warning {
				card.GPUType = "A100"
				card.VerifiedVRAMGB = 0
				card.VRAMTotalGB = 0
			}
			return card, nil
		}}
		env := newRacerTestEnv(t, alloc, regions)
		registerTestCLIAccount(t, env, "acc-r1")
		task, err := env.svc.StartTask(t.Context(), req, "test")
		if err != nil || task.Status != "succeeded" {
			t.Fatalf("应保留已确认的胜卡：%v %v", task.Status, err)
		}
		if warning && !strings.Contains(task.Logs[len(task.Logs)-1].Message, "尚待核对") {
			t.Error("成功摘要漏掉未确认计费提示")
		}
		if !warning && (task.DowngradeRejections != 0 || task.ReleasedDuplicatesCount != 1) {
			t.Errorf("迟到的未知 A100 误计为降级：%d/%d", task.DowngradeRejections, task.ReleasedDuplicatesCount)
		}
	}
}

func TestRoundCancelsDiallingPeer(t *testing.T) {
	regions, req := cliRegionFixture()
	req.RegionProbeConcurrency = 2
	started := make(chan struct{})
	regions.slots[0].Candidates[0].OpenDialer = func(ctx context.Context) (DialFunc, func() error, error) {
		close(started)
		select {
		case <-ctx.Done():
			return nil, nil, ctx.Err()
		case <-time.After(time.Second):
			return nil, nil, context.DeadlineExceeded
		}
	}
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		select {
		case <-started:
		case <-time.After(time.Second):
			return nil, context.DeadlineExceeded
		}
		return cliReceipt(r, "winner"), nil
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil || task.Status != "succeeded" || task.CancelledPeersCount != 1 {
		t.Errorf("未统计拨号中的路：%v %s %d", err, task.Status, task.CancelledPeersCount)
	}
	_, err = newDialerPool().acquireDial(t.Context(), &RegionCandidate{OpenDialer: func(context.Context) (DialFunc, func() error, error) { return nil, nil, context.Canceled }})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("取消误归类：%v", err)
	}
}

// 公开授权账号放行多区域代理并发后，验证 live 与 simulation 均允许走多区域并发，
// 且未同步余额的公开授权账号严格按任务运行模式匹配 google_account_bindings，不跨模式串用。
func TestRegionalBindingAdmissionUsesTaskMode(t *testing.T) {
	for _, mode := range []string{"simulation", "live"} {
		regions, req := cliRegionFixture()
		var proxyRegionCalls atomic.Int32
		env := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			if !r.IsDirect && r.RegionCode != "" {
				proxyRegionCalls.Add(1)
			}
			return nil, colab.ErrNoCapacity
		}}, regions)
		if _, err := env.store.SQL.Exec("UPDATE accounts SET cu_balance=0 WHERE id='acc-r1'"); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.Exec("INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES('acc-r1','live','fixture')"); err != nil {
			t.Fatal(err)
		}
		req.AccountIDs = []string{"acc-r1", " acc-r1 "}
		if mode == "simulation" {
			env.svc.mode = "simulation"
		}
		_, err := env.svc.StartTask(t.Context(), req, "test")
		if mode == "live" {
			if err != nil {
				t.Errorf("真实模式公开授权账号应允许开启多区域并发：%v", err)
			}
			if proxyRegionCalls.Load() < 2 {
				t.Errorf("真实模式公开授权账号未向多个代理区域并发派发，实得=%d", proxyRegionCalls.Load())
			}
		} else if !errors.Is(err, ErrInvalidRacerInput) {
			t.Errorf("演练模式不应复用真实模式的公开绑定跳过余额校验：%v", err)
		}
	}
}
func TestRetrySuffixCannotBypassAdmission(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	env.svc.recentAccountStarts = map[string]time.Time{"live|acc-r1": time.Now()}
	_, err := env.svc.StartTask(t.Context(), StartRacerRequest{Name: "创建（重试）", AccountIDs: []string{"acc-r1"}, MaxAttempts: 1}, "test")
	if !errors.Is(err, ErrTaskConflict) {
		t.Fatalf("任务名称绕过了防重：%v", err)
	}
}
func TestShutdownWhileWaitingToRegister(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	tx, err := env.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	before := env.store.SQL.Stats().WaitCount
	done := make(chan error, 1)
	go func() {
		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{Name: "等待写池", MaxAttempts: 1}, "test")
		done <- err
	}()
	end := time.Now().Add(2 * time.Second)
	for env.store.SQL.Stats().WaitCount <= before {
		if time.Now().After(end) {
			t.Fatal("未进入落库等待")
		}
		time.Sleep(time.Millisecond)
	}
	env.svc.CloseStreams()
	tx.Rollback()
	if err := <-done; !errors.Is(err, ErrInvalidRacerInput) {
		t.Fatalf("已开始停机却允许新任务：%v", err)
	}
}
func TestReconcilePublicReleasedPeer(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	now := time.Now()
	for _, session := range []string{"", "original"} {
		insertPeerNode(t, env, "node-colab-test"+session, "acc-r1", "live", "ep-"+session, session, now.UTC().Format(time.RFC3339))
	}
	for _, ep := range []string{"ep-", "ep-original"} {
		if err := env.svc.reconcileReleasedPeer(t.Context(), now.Add(-time.Second), &AllocateResult{PublicV1Beta: true, Mode: "live", AccountID: "acc-r1", ColabEndpoint: ep}); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := env.store.Reader().QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE cli_session_name='original' OR id='node-colab-test'").Scan(&count); err != nil || count != 1 {
		t.Fatalf("副卡清理范围错误：%d %v", count, err)
	}
}
