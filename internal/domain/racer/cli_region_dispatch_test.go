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

func TestNativeCLIUnconfirmedStopsQueuedRegions(t *testing.T) {
	regions, req := cliRegionFixture()
	var calls atomic.Int32
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, colab.ErrRuntimeCleanupUnconfirmed
	}}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	var unknown int
	for _, log := range task.Logs {
		if log.Type == "release_unconfirmed" {
			unknown++
		}
	}
	if calls.Load() != 1 || unknown != 1 || task.Status != "failed" {
		t.Fatalf("同一个 CLI 环境首路待核对后发起了 %d 个申请，待核对 %d 条，任务 %s", calls.Load(), unknown, task.Status)
	}
}

func TestNativeCLINoCapacityAdvancesRegionsWithParallelAccounts(t *testing.T) {
	regions, req := cliRegionFixture()
	deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var mu sync.Mutex
	pending := make(map[string]bool)
	seen := make(map[string][]string)
	bothStarted := make(chan struct{})
	var overlap bool
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		mu.Lock()
		if pending[r.AccountID] {
			overlap = true
		}
		pending[r.AccountID] = true
		first := len(seen[r.AccountID]) == 0
		seen[r.AccountID] = append(seen[r.AccountID], r.RegionCode)
		if first && len(seen) == 2 {
			close(bothStarted)
		}
		mu.Unlock()
		select {
		case <-bothStarted:
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.Done():
			return nil, deadline.Err()
		}
		mu.Lock()
		delete(pending, r.AccountID)
		mu.Unlock()
		return nil, colab.ErrNoCapacity
	}}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	registerTestCLIAccount(t, env, "acc-r2")
	if _, err := env.svc.StartTask(deadline, req, "test"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if overlap || len(seen) != 2 || deadline.Err() != nil {
		t.Fatalf("不同账号应并行、同号逐路申请：账号 %v，同号重叠 %v，超时 %v", seen, overlap, deadline.Err())
	}
	for account, routes := range seen {
		unique := map[string]bool{}
		for _, code := range routes {
			unique[code] = true
		}
		if len(routes) != 6 || len(unique) != 6 || routes[5] != "DIRECT" {
			t.Errorf("账号 %s 应按计划尝试全部六个出口并最后尝试直连，实际 %v", account, routes)
		}
	}
}

func TestNativeCLIWinnerDrainsActivePeerAndSkipsQueuedRegions(t *testing.T) {
	regions, req := cliRegionFixture()
	deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req.GPUPriority = []string{"T4-16GB"}
	peerStarted := make(chan struct{})
	var peerOnce sync.Once
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		if r.AccountID == "acc-r1" {
			select {
			case <-peerStarted:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-deadline.Done():
				return nil, deadline.Err()
			}
		} else {
			peerOnce.Do(func() { close(peerStarted) })
			select {
			case <-ctx.Done():
			case <-deadline.Done():
				return nil, deadline.Err()
			}
		}
		return &AllocateResult{AccountID: r.AccountID, RuntimeID: "node-" + r.AccountID,
			ColabEndpoint: "endpoint-" + r.AccountID, Mode: "live", ManagedCLI: true,
			GPUType: "T4-16GB", VerifiedVRAMGB: 16, VRAMTotalGB: 16}, nil
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	registerTestCLIAccount(t, env, "acc-r2")
	task, err := env.svc.StartTask(deadline, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	releases := alloc.releasedSnapshot()
	if calls.Load() != 2 || task.Status != "succeeded" || len(releases) != 1 ||
		releases[0].ColabEndpoint != "endpoint-acc-r2" || !releases[0].EnforceDoubleCheck {
		t.Fatalf("首胜后申请 %d 次，任务 %s，释放 %v", calls.Load(), task.Status, releases)
	}
}

func TestNativeCLIAdvancesAfterVerifiedDowngradeRelease(t *testing.T) {
	regions, req := cliRegionFixture()
	req.GPUPriority = []string{"L4-24GB"}
	req.MinVRAMGB = 24
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		gpu, memory := "L4-24GB", 24.0
		if calls.Add(1) == 1 {
			gpu, memory = "T4-16GB", 16
		}
		return &AllocateResult{AccountID: r.AccountID, RuntimeID: "node-" + r.RegionCode, ColabEndpoint: "ep-" + r.RegionCode,
			Mode: "live", ManagedCLI: true, GPUType: gpu, VerifiedVRAMGB: memory, VRAMTotalGB: memory}, nil
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	releases := alloc.releasedSnapshot()
	if calls.Load() != 2 || task.Status != "succeeded" || len(releases) != 1 || !releases[0].EnforceDoubleCheck {
		t.Fatalf("低配卡已释放后应继续下一出口，申请 %d 次，状态 %s，释放 %v", calls.Load(), task.Status, releases)
	}
}
