package racer

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func registerTestCLIAccount(t *testing.T, env *racerTestEnv, id string) {
	t.Helper()
	if _, err := env.store.SQL.Exec(`INSERT INTO accounts(id,alias,email,created_at,updated_at,cu_balance)
		VALUES (?,?,?,'2026-01-01','2026-01-01',100) ON CONFLICT(id) DO NOTHING`, id, id, id+"@example.invalid"); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`INSERT INTO cli_account_environments(id,alias,expires_at,result_status,account_id)
		VALUES (?,?, '2026-01-01','registered',?)`, "cli-"+id, id, id); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`UPDATE accounts SET cli_profile_dir=? WHERE id=?`, "cli-"+id, id); err != nil {
		t.Fatal(err)
	}
}

func cliRegionFixture() (*fakeMultiRegionProvider, StartRacerRequest) {
	codes := []string{"US", "JP", "SE", "SG", "KR", "DIRECT"}
	regions := &fakeMultiRegionProvider{}
	for _, code := range codes {
		regions.slots = append(regions.slots, RegionExitSlot{RegionCode: code, IsDirect: code == "DIRECT",
			Candidates: []RegionCandidate{{NodeID: code, RegionCode: code, IsDirect: code == "DIRECT"}},
		})
	}
	return regions, StartRacerRequest{MultiRegionEnabled: true, RegionCodes: codes[:5], RegionProbeConcurrency: 6, MaxAttempts: 1, ExecuteSync: true}
}

// 一路无法确认时，停止追加申请，等待已发出的其他出口回报；不能再开下一轮。
func TestNativeCLIUnconfirmedCancelsInFlightRegions(t *testing.T) {
	regions, req := cliRegionFixture()
	req.MaxAttempts = 3
	var calls atomic.Int32
	all := make(chan struct{})
	var deadline context.Context
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		if calls.Add(1) == 6 {
			close(all)
		}
		if r.RegionCode == "US" {
			select {
			case <-all:
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			case <-deadline.Done():
				return nil, deadline.Err()
			}
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.Done():
			return nil, deadline.Err()
		}
	}}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	// 从调度请求开始计时，临时数据库的迁移不占用抢卡时限。
	deadline, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	task, err := env.svc.StartTask(deadline, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	var unknown int
	for _, log := range task.Logs {
		if log.Type == "release_unconfirmed" {
			unknown++
		}
	}
	if calls.Load() != 6 || unknown != 1 || task.Status != "failed" || deadline.Err() != nil {
		t.Fatalf("申请 %d 次，待核对 %d 条，任务 %s", calls.Load(), unknown, task.Status)
	}
}

func TestNativeCLINoCapacityWithParallelAccounts(t *testing.T) {
	regions, req := cliRegionFixture()
	var deadline context.Context
	var mu sync.Mutex
	seen := map[string]map[string]bool{}
	all := make(chan struct{})
	var calls int
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		mu.Lock()
		if seen[r.AccountID] == nil {
			seen[r.AccountID] = map[string]bool{}
		}
		seen[r.AccountID][r.RegionCode] = true
		calls++
		if calls == 12 {
			close(all)
		}
		mu.Unlock()
		if !r.ConcurrentCLI {
			t.Error("未启用同账号并发路径")
		}
		select {
		case <-all:
			return nil, colab.ErrNoCapacity
		case <-deadline.Done():
			return nil, deadline.Err()
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	registerTestCLIAccount(t, env, "acc-r2")
	// 从调度请求开始计时，临时数据库的迁移不占用抢卡时限。
	deadline, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	task, err := env.svc.StartTask(deadline, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 12 || len(seen) != 2 || task.Status != "failed" || deadline.Err() != nil {
		t.Fatalf("两账号各六路应同时申请，实际 %v，任务 %s", seen, task.Status)
	}
	for id, set := range seen {
		if len(set) != 6 || !set["DIRECT"] {
			t.Fatalf("账号 %s 应覆盖全部出口：%v", id, set)
		}
	}
	requireConcurrency(t, task, 0, 12)
}

func TestNativeCLIWinnerDrainsActivePeerAcrossAccounts(t *testing.T) {
	regions, req := cliRegionFixture()
	req.RegionProbeConcurrency = 1
	var deadline context.Context
	req.GPUPriority = []string{"T4-16GB"}
	peerStarted := make(chan struct{})
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		if r.ConcurrentCLI {
			t.Error("单路不应进入多路 CLI 分配")
		}
		if r.AccountID == "acc-r1" {
			select {
			case <-peerStarted:
			case <-deadline.Done():
				return nil, deadline.Err()
			}
		} else {
			close(peerStarted)
			select {
			case <-ctx.Done():
			case <-deadline.Done():
				return nil, deadline.Err()
			}
		}
		return cliReceipt(r, "endpoint-"+r.AccountID), nil
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	registerTestCLIAccount(t, env, "acc-r2")
	// 从调度请求开始计时，临时数据库的迁移不占用抢卡时限。
	deadline, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	task, err := env.svc.StartTask(deadline, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	releases := alloc.releasedSnapshot()
	if calls.Load() != 2 || task.Status != "succeeded" || len(releases) != 1 || releases[0].ColabEndpoint != "endpoint-acc-r2" || !releases[0].EnforceDoubleCheck {
		t.Fatalf("首胜后申请 %d 次，任务 %s，释放 %v", calls.Load(), task.Status, releases)
	}
}

func TestNativeCLIParallelRejectsDowngradeBeforeWin(t *testing.T) {
	regions, req := cliRegionFixture()
	req.RegionProbeConcurrency = 2
	req.GPUPriority = []string{"L4-24GB"}
	req.MinVRAMGB = 24
	var calls atomic.Int32
	releaseStarted := make(chan struct{})
	var deadline context.Context
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		card := cliReceipt(r, "ep-"+r.RegionCode)
		if r.RegionCode == "US" {
			return card, nil
		}
		select {
		case <-releaseStarted:
		case <-deadline.Done():
			return nil, deadline.Err()
		}
		card.GPUType, card.VerifiedVRAMGB, card.VRAMTotalGB = "L4-24GB", 24, 24
		return card, nil
	}}
	// 只有主循环已开始处理低配卡释放，才能保证此处测的是首胜前拦截。
	// 在 Allocate 返回前发信号会让另一路先入队，变成首胜后的重复卡。
	var once sync.Once
	env := newRacerTestEnv(t, &blockingReleaseAllocator{
		allocFn: alloc.Allocate,
		releaseFn: func(ctx context.Context, r ReleaseRequest) (bool, error) {
			once.Do(func() { close(releaseStarted) })
			return alloc.Release(ctx, r)
		},
	}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	// 从调度请求开始计时，临时数据库的迁移不占用抢卡时限。
	deadline, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	task, err := env.svc.StartTask(deadline, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	releases := alloc.releasedSnapshot()
	if calls.Load() != 2 || task.Status != "succeeded" || len(releases) != 1 || releases[0].ColabEndpoint != "ep-US" || !releases[0].EnforceDoubleCheck || task.DowngradeRejections != 1 {
		t.Fatalf("低配卡只释放该路，不得取消达标卡，申请 %d 次，状态 %s，释放 %v", calls.Load(), task.Status, releases)
	}
}

// 与一条真正待核对就停止全组的用例配对。只有已经查清的线路错误才允许正常轮询。
func TestR34VerifiedIdleContinuesOtherRegions(t *testing.T) {
	regions, req := cliRegionFixture()
	req.MaxAttempts = 2
	req.GPUPriority = []string{"G4-Blackwell-96GB"}
	req.IntervalSeconds = 0.1
	var kr, second atomic.Int32
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		step := AllocationAttempt{Accelerator: "G4", Position: 1, Total: 1}
		if r.RegionCode == "KR" {
			kr.Add(1)
			step.Outcome = "checked_idle"
			step.Detail = "代理中断，复核未发现额外实例"
			r.OnAttempt(step)
			return nil, &ProxyRouteError{Message: "模拟代理断开"}
		}
		if r.AttemptIndex == 2 {
			second.Add(1)
		}
		step.Outcome = "no_capacity"
		step.HTTPStatus = 503
		r.OnAttempt(step)
		return nil, colab.ErrNoCapacity
	}}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	checked, noStock := 0, 0
	for _, log := range task.Logs {
		switch log.Type {
		case "gpu_no_capacity":
			noStock++
		case "gpu_checked_idle":
			checked++
		case "release_unconfirmed":
			t.Fatal("已核对出口不应暂停整组")
		}
	}
	if kr.Load() != 1 || second.Load() != 5 || checked != 1 || noStock != 10 {
		t.Fatalf("韩国 %d 次，其他出口第二轮 %d 次，核对 %d 条，无库存 %d 条", kr.Load(), second.Load(), checked, noStock)
	}
}

func TestR35KeepWinnerAndUnknownRuntimeWarning(t *testing.T) {
	regions, req := cliRegionFixture()
	req.AccountIDs = []string{"acc-r1"}
	req.GPUPriority = []string{"T4-16GB"}
	req.MaxAttempts = 3
	var invalid atomic.Bool
	alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		if r.Shutdown == nil || r.Shutdown.Err() != nil || r.AttemptIndex > 1 {
			invalid.Store(true)
		}
		if r.RegionCode != "KR" {
			return nil, colab.ErrNoCapacity
		}
		card := cliReceipt(r, "confirmed-ep")
		card.CleanupWarning = "云端新增无法归属的实例，请核对账号"
		return card, nil
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	warnings := 0
	for _, entry := range task.Logs {
		if entry.Type == "release_unconfirmed" && entry.AccountID == "acc-r1" && entry.NodeID == "" {
			warnings++
		}
	}
	if invalid.Load() || task.Status != "succeeded" || warnings != 1 || len(alloc.released) != 0 {
		t.Fatalf("首胜和额外告警应共存且不得误释放，状态=%s，告警=%d，释放=%d，停机上下文或轮次异常=%v", task.Status, warnings, len(alloc.released), invalid.Load())
	}
}
