package racer

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"
	"time"
)

func cliReceipt(r AllocateRequest, endpoint string) *AllocateResult {
	return &AllocateResult{AccountID: r.AccountID, RuntimeID: "node-" + r.RegionCode, ColabEndpoint: endpoint, CLISessionName: "session-" + r.RegionCode, Mode: "live", ManagedCLI: true, GPUType: "T4-16GB", VerifiedVRAMGB: 16, VRAMTotalGB: 16, CUPerHour: 1.96}
}

func TestNativeCLIParallelFirstWinnerDrainsLateReceipts(t *testing.T) {
	regions, req := cliRegionFixture()
	req.GPUPriority = []string{"T4-16GB"}
	req.AccountIDs = []string{"acc-r1"}
	var deadline context.Context
	all := make(chan struct{})
	var started, cancelled atomic.Int32
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		if started.Add(1) == 6 {
			close(all)
		}
		select {
		case <-all:
		case <-deadline.Done():
			return nil, deadline.Err()
		}
		if r.RegionCode == "JP" {
			return cliReceipt(r, "winner"), nil
		}
		select {
		case <-ctx.Done():
			cancelled.Add(1)
		case <-deadline.Done():
			return nil, deadline.Err()
		}
		switch r.RegionCode {
		case "US":
			return cliReceipt(r, "winner"), nil // 同一端点的迟到回执
		case "KR", "DIRECT":
			return cliReceipt(r, "late"), nil // 仅可释放一次
		case "SE":
			return cliReceipt(r, "late-two"), nil
		default:
			return nil, ctx.Err()
		}
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	// 只约束并发申请和迟到回执的收敛，创建临时库与注册测试账号不计入两秒。
	deadline, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	task, err := env.svc.StartTask(deadline, req, "test")
	if err != nil || started.Load() != 6 || cancelled.Load() != 5 || task.Status != "succeeded" {
		t.Fatalf("同号应同时进入6路、首胜取消5路，实际启动 %d，取消 %d，任务 %s，错误 %v", started.Load(), cancelled.Load(), task.Status, err)
	}
	seen := map[string]bool{}
	for _, rel := range alloc.releasedSnapshot() {
		if !rel.EnforceDoubleCheck || rel.AccountID != "acc-r1" || rel.CLISessionName == "" || seen[rel.ColabEndpoint] || rel.ColabEndpoint == "winner" {
			t.Fatalf("错误释放：%+v", rel)
		}
		seen[rel.ColabEndpoint] = true
	}
	if !seen["late"] || !seen["late-two"] || len(seen) != 2 || task.ReleasedDuplicatesCount != 2 {
		t.Fatalf("重复卡补释不完整：%v", seen)
	}
	if task.CancelledPeersCount != int(cancelled.Load()) {
		t.Fatalf("实际收到取消信号 %d 路，统计 %d 路", cancelled.Load(), task.CancelledPeersCount)
	}
	var ep string
	if err := env.store.Reader().QueryRow("SELECT colab_endpoint FROM pool_nodes WHERE account_id='acc-r1'").Scan(&ep); err != nil || ep != "winner" {
		t.Fatalf("错误的入池显卡 %s：%v", ep, err)
	}
	requireConcurrency(t, task, 0, 6)
}

func requireConcurrency(t *testing.T, v any, flight, peak int) {
	t.Helper()
	var c struct {
		InFlight *int `json:"in_flight"`
		Peak     int  `json:"peak_concurrency"`
	}
	data, err := json.Marshal(v)
	if err != nil || json.Unmarshal(data, &c) != nil || c.InFlight == nil || *c.InFlight != flight || c.Peak != peak {
		t.Fatalf("并发快照应为 %d/%d，实测 %+v", flight, peak, c)
	}
}

// 如果首张卡胜出时另一路尚在建立代理，不能再下发申请，也没有云卡需要补释。
func TestWinnerSkipsRegionStillConnecting(t *testing.T) {
	regions, req := cliRegionFixture()
	req.RegionProbeConcurrency = 2
	req.GPUPriority = []string{"T4-16GB"}
	connecting := make(chan struct{})
	regions.slots[1].Candidates[0].OpenDialer = func(ctx context.Context) (DialFunc, func() error, error) {
		close(connecting)
		select {
		case <-ctx.Done():
			return nil, nil, nil
		case <-time.After(3 * time.Second):
			return nil, nil, context.DeadlineExceeded
		}
	}
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		select {
		case <-connecting:
			return cliReceipt(r, "ep-"+r.RegionCode), nil
		case <-time.After(3 * time.Second):
			return nil, context.DeadlineExceeded
		}
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil || task.Status != "succeeded" || calls.Load() != 1 || len(alloc.releasedSnapshot()) != 0 {
		t.Fatalf("申请 %d 次，任务 %s，错误 %v", calls.Load(), task.Status, err)
	}
	requireConcurrency(t, task, 0, 1)
}

func TestLiveConcurrencyCountsAllocatorCallsNotRegions(t *testing.T) {
	regions, req := cliRegionFixture()
	req.ExecuteSync = false
	req.AccountIDs = []string{"acc-r1"}
	req.RegionProbeConcurrency = 3
	req.GPUPriority = []string{"T4-16GB"}
	started := make(chan string, 6)
	hold := make(chan struct{})
	finish := make(chan struct{})
	var deadline context.Context
	env := newRacerTestEnv(t, &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		started <- r.RegionCode
		wait := hold
		if r.RegionCode == "JP" {
			wait = finish
		}
		select {
		case <-wait:
			return nil, context.DeadlineExceeded
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.Done():
			return nil, deadline.Err()
		}
	}}, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	deadline, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	task, err := env.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); env.svc.StopTask(context.Background(), task.ID, "test") }()
	for i := 0; i < 3; i++ {
		select {
		case <-started:
		case <-deadline.Done():
			t.Fatalf("选择5区，上限3路，实际只启动 %d 路", i)
		}
	}
	snapshot := func(n int) {
		t.Helper()
		for {
			events := env.svc.RecentEvents(40)
			if len(events) > 0 {
				ev := events[len(events)-1]
				data, _ := json.Marshal(ev)
				var c struct {
					Count *int `json:"in_flight"`
				}
				json.Unmarshal(data, &c)
				if c.Count != nil && *c.Count == n {
					requireConcurrency(t, ev, n, 3)
					item, err := env.svc.GetTask(t.Context(), task.ID)
					if err != nil {
						t.Fatal(err)
					}
					requireConcurrency(t, item, n, 3)
					items, _, err := env.svc.taskPage(t.Context(), 10)
					if err != nil || len(items) != 1 {
						t.Fatalf("列表 %d, %v", len(items), err)
					}
					requireConcurrency(t, items[0], n, 3)
					return
				}
			}
			select {
			case <-deadline.Done():
				t.Fatalf("未收到 %d 路并发的实时快照", n)
			case <-time.After(5 * time.Millisecond):
			}
		}
	}
	snapshot(3)
	close(hold)
	snapshot(1)
	close(finish)
	snapshot(0)
}
