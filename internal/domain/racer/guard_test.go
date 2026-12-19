// 本文件验证代理切换、按分配回执补释、节点落库失败、终态日志与动态运行模式。
package racer

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestMultiBackupFailoverAndZeroDialerLeak(t *testing.T) {
	var openUS1, openUS2, openUS3, closeCount atomic.Int32

	dummyDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return nil, errors.New("FAKE-DUMMY-DIAL-TEST-ONLY")
	}

	regProv := &fakeMultiRegionProvider{
		slots: []RegionExitSlot{
			{
				RegionCode:  "US",
				RegionLabel: "美国",
				RegionFlag:  "🇺🇸",
				Candidates: []RegionCandidate{
					{
						NodeID: "us-backup-1", NodeName: "美国节点1", RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸",
						OpenDialer: func(_ context.Context) (DialFunc, func() error, error) {
							openUS1.Add(1)
							return dummyDial, func() error { closeCount.Add(1); return nil }, nil
						},
					},
					{
						NodeID: "us-backup-2", NodeName: "美国节点2", RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸",
						OpenDialer: func(_ context.Context) (DialFunc, func() error, error) {
							openUS2.Add(1)
							return dummyDial, func() error { closeCount.Add(1); return nil }, nil
						},
					},
					{
						NodeID: "us-backup-3-unused", NodeName: "美国节点3", RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸",
						OpenDialer: func(_ context.Context) (DialFunc, func() error, error) {
							openUS3.Add(1)
							return dummyDial, func() error { closeCount.Add(1); return nil }, nil
						},
					},
				},
			},
		},
	}

	alloc := &scriptedAllocator{
		fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			if req.CandidateID == "us-backup-1" {
				return nil, &ProxyRouteError{Message: "出口节点1断流触发热切"}
			}
			return &AllocateResult{
				RuntimeID:       "rt-us-2",
				AccountID:       req.AccountID,
				GPUType:         "L4-24GB",
				VRAMTotalGB:     24,
				VerifiedVRAMGB:  24,
				CUPerHour:       4.82,
				ColabEndpoint:   "m-s-us-2",
				AllocatedRegion: req.RegionLabel,
				Mode:            string(core.ModeLive),
			}, nil
		},
	}

	env := newRacerTestEnv(t, alloc, regProv)
	noDirect := false
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		Name:                   "同国多备胎热切零泄漏",
		GPUPriority:            []string{"L4-24GB"},
		MinVRAMGB:              16,
		MaxAttempts:            1,
		IntervalSeconds:        0.05,
		MultiRegionEnabled:     true,
		RegionCodes:            []string{"US"},
		IncludeDirectRegion:    &noDirect,
		RegionProbeConcurrency: 1,
		ExecuteSync:            true,
	}, "admin")
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}
	if task.Status != "succeeded" {
		t.Fatalf("同国备胎 2 应无缝热切并胜出，实际状态=%s logs=%+v", task.Status, task.Logs)
	}
	if openUS1.Load() != 1 || openUS2.Load() != 1 {
		t.Fatalf("期望备胎 1 与备胎 2 各按需打开 1 次，实际 us1=%d us2=%d", openUS1.Load(), openUS2.Load())
	}
	if openUS3.Load() != 0 {
		t.Fatalf("未用到的第 3 备胎绝不可提前拉起（懒建连失效），实际 openUS3=%d", openUS3.Load())
	}
	if closeCount.Load() != openUS1.Load()+openUS2.Load() {
		t.Fatalf("任务结束后全部已打开拨号器必须 100%% Close 零泄漏（BUG-V2-01），open=%d close=%d",
			openUS1.Load()+openUS2.Load(), closeCount.Load())
	}
}

// An account inventory can include workloads created concurrently by other tools.
// The allocator's successful result is the task's only ownership receipt.
type inventoryFixture struct {
	scriptedAllocator
	listCalls atomic.Int32
}

func (f *inventoryFixture) ListRemoteEndpoints(_ context.Context, account string) ([]string, error) {
	if f.listCalls.Add(1) <= 2 {
		return []string{"prior-" + account}, nil
	}
	return []string{"prior-" + account, "external-or-previously-omitted-g4-" + account, "owned-t4"}, nil
}

func TestRaceReleasesOnlyAcknowledgedOwnerAndEndpoint(t *testing.T) {
	alloc := &inventoryFixture{}
	secondStarted := make(chan struct{})
	alloc.fn = func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		if req.AccountID == "acc-r2" {
			close(secondStarted)
			<-ctx.Done() // Provider acknowledged a second T4 at the cancellation boundary.
		} else {
			// 保证第二个账号确实已经提交。首胜前尚未启动的出口不会产生待释放的卡。
			select {
			case <-secondStarted:
			case <-time.After(3 * time.Second):
				return nil, context.DeadlineExceeded
			}
		}
		return &AllocateResult{
			AccountID: req.AccountID, ColabEndpoint: "owned-t4", RuntimeID: "task-" + req.AccountID,
			GPUType: "T4-16GB", VerifiedVRAMGB: 16, VRAMTotalGB: 16, Mode: "live",
		}, nil
	}
	env := newRacerTestEnv(t, alloc, nil)
	_, err := env.store.SQL.Exec(`INSERT INTO accounts(id,alias,email,tier,role,status,cu_balance,cu_total_granted,created_at,updated_at)
		VALUES ('acc-r2','B','b@example.invalid','pro','compute','active',30,30,'2026-01-01','2026-01-01')`)
	if err != nil {
		t.Fatal(err)
	}
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		Name: "two-owner allocation", AccountIDs: []string{"acc-r1", "acc-r2"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, ExecuteSync: true,
	}, "admin")
	if err != nil || task.Status != "succeeded" || task.ReleasedDuplicatesCount != 1 {
		t.Fatalf("task status=%s releases=%d err=%v", task.Status, task.ReleasedDuplicatesCount, err)
	}
	rels := alloc.releasedSnapshot()
	if alloc.listCalls.Load() != 0 || len(rels) != 1 || rels[0].AccountID != "acc-r2" || rels[0].ColabEndpoint != "owned-t4" || !rels[0].EnforceDoubleCheck {
		t.Fatalf("unexpected cleanup: inventory requests=%d releases=%+v", alloc.listCalls.Load(), rels)
	}
}

func TestRaceDuplicateHandleCannotStopWinner(t *testing.T) {
	secondStarted := make(chan struct{})
	alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		if req.RegionCode == "JP" {
			close(secondStarted)
			<-ctx.Done()
		} else {
			select {
			case <-secondStarted:
			case <-time.After(3 * time.Second):
				return nil, context.DeadlineExceeded
			}
		}
		return &AllocateResult{AccountID: req.AccountID, ColabEndpoint: "same-t4", RuntimeID: "winner", GPUType: "T4-16GB", Mode: "live", VerifiedVRAMGB: 16}, nil
	}}
	regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
		{RegionCode: "US", Candidates: []RegionCandidate{{NodeID: "us"}}},
		{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp"}}},
	}}
	env := newRacerTestEnv(t, alloc, regions)
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		Name: "same runtime", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, ExecuteSync: true,
		MultiRegionEnabled: true, RegionCodes: []string{"US", "JP"}, RegionProbeConcurrency: 2,
	}, "admin")
	if err != nil || task.Status != "succeeded" || task.ReleasedDuplicatesCount != 0 || len(alloc.releasedSnapshot()) != 0 {
		t.Fatalf("winner affected by repeated handle: status=%s releases=%+v err=%v", task.Status, alloc.releasedSnapshot(), err)
	}
}

func TestPersistFailureReleasesCardLogRingCapCancelledEventAndDynamicMode(t *testing.T) {
	ctx := context.Background()

	// 1. 模拟 persistWinnerNode 落库失败 → 必须立即反向释放刚抢到的云卡防烧钱（BUG-V2-12）
	alloc1 := &scriptedAllocator{
		fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			return &AllocateResult{
				RuntimeID:      "rt-persist-fail",
				AccountID:      req.AccountID,
				GPUType:        "L4-24GB",
				VRAMTotalGB:    24,
				VerifiedVRAMGB: 24,
				CUPerHour:      4.82,
				ColabEndpoint:  "m-s-must-release",
				Mode:           string(core.ModeLive),
			}, nil
		},
	}
	env1 := newRacerTestEnv(t, alloc1, nil)
	_, err := env1.store.SQL.ExecContext(ctx, `
		CREATE TRIGGER trg_fail_pool_insert BEFORE INSERT ON pool_nodes
		BEGIN SELECT RAISE(ABORT, '模拟磁盘写满故障'); END;`)
	if err != nil {
		t.Fatalf("注入模拟落库故障触发器失败: %v", err)
	}
	t1, err := env1.svc.StartTask(ctx, StartRacerRequest{
		Name: "落库失败立刻补释云卡", GPUPriority: []string{"L4-24GB"}, MinVRAMGB: 16, MaxAttempts: 1, ExecuteSync: true,
	}, "admin")
	if err != nil || t1.Status != "failed" {
		t.Fatalf("落库失败任务应标记 failed，实际 status=%s err=%v", t1.Status, err)
	}
	rels := alloc1.releasedSnapshot()
	if len(rels) != 1 || rels[0].ColabEndpoint != "m-s-must-release" || !rels[0].EnforceDoubleCheck {
		t.Fatalf("胜出落库失败必须立即二次复核释放云卡（BUG-V2-12），实际=%+v", rels)
	}

	// 2. 环形日志截断上限 500 条验证（BUG-V2-12）：5 账号 × 6 并发 = 每轮 30+ 条日志，20 轮轻松超过 600 条且耗时 < 2 秒
	alloc2 := &scriptedAllocator{
		fn: func(_ context.Context, _ AllocateRequest) (*AllocateResult, error) {
			return nil, errors.New("HTTP 503 Service Unavailable: cannot connect to GPU backend")
		},
	}
	multiSlots := make([]RegionExitSlot, 0, 6)
	for _, rc := range []string{"US", "JP", "SG", "TW", "GB", "DE"} {
		multiSlots = append(multiSlots, RegionExitSlot{
			RegionCode: rc, RegionLabel: rc, RegionFlag: "🌐",
			Candidates: []RegionCandidate{{NodeID: "n-" + rc, NodeName: rc, RegionCode: rc, RegionLabel: rc}},
		})
	}
	env2 := newRacerTestEnv(t, alloc2, &fakeMultiRegionProvider{slots: multiSlots})
	nowISO := core.UTCNowISO()
	for i := 2; i <= 5; i++ {
		_, _ = env2.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES (?, ?, 'extra@example.test', 'pro_plus', 'compute', 'active', 200.0, 200.0, ?, ?)`,
			fmt.Sprintf("acc-r%d", i), fmt.Sprintf("测试号%d", i), nowISO, nowISO)
	}
	noDirect2 := false
	t2, err := env2.svc.StartTask(ctx, StartRacerRequest{
		Name: "500条日志上限截断", GPUPriority: []string{"G4-Blackwell-96GB"}, MinVRAMGB: 24,
		MaxAttempts: 20, IntervalSeconds: 0.05, MultiRegionEnabled: true,
		RegionCodes: []string{"US", "JP", "SG", "TW", "GB", "DE"}, IncludeDirectRegion: &noDirect2,
		RegionProbeConcurrency: 6, ExecuteSync: true,
	}, "admin")
	if err != nil {
		t.Fatalf("多轮重试测试失败: %v", err)
	}
	if len(t2.Logs) != MaxTaskLogEntries {
		t.Fatalf("超过 %d 条日志时必须精确环形截断，实际 len=%d", MaxTaskLogEntries, len(t2.Logs))
	}
	// 同时验证 503 原始英文报错已被清洗为简洁中文
	foundCN503 := false
	for _, entry := range t2.Logs {
		if strings.Contains(entry.Message, "无空闲显卡库存（503）") {
			foundCN503 = true
			break
		}
	}
	if !foundCN503 {
		t.Fatalf("503 报错未清洗为简体中文提示")
	}

	// 3. 取消任务后终态 task_cancelled 事件不因 taskCtx 已取消而丢失（BUG-V2-12）
	allocStarted := make(chan struct{})
	blockAlloc := &scriptedAllocator{
		fn: func(allocCtx context.Context, _ AllocateRequest) (*AllocateResult, error) {
			select {
			case <-allocStarted:
			default:
				close(allocStarted)
			}
			<-allocCtx.Done()
			return nil, allocCtx.Err()
		},
	}
	env3 := newRacerTestEnv(t, blockAlloc, nil)
	subCh, unsub := env3.memBus.Subscribe(ctx, TopicRacerEvents)
	defer unsub()

	t3, err := env3.svc.StartTask(ctx, StartRacerRequest{
		Name: "取消终态不丢事件", GPUPriority: []string{"L4-24GB"}, MinVRAMGB: 16, MaxAttempts: 0, IntervalSeconds: 0.1,
	}, "admin")
	if err != nil {
		t.Fatalf("启动异步任务失败: %v", err)
	}
	select {
	case <-allocStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("异步抢卡任务未按预期进入 Allocate")
	}
	if _, err := env3.svc.StopTask(ctx, t3.ID, "admin"); err != nil {
		t.Fatalf("停止任务失败: %v", err)
	}
	gotCancelledEv := false
	deadline := time.After(2 * time.Second)
	for !gotCancelledEv {
		select {
		case msg := <-subCh:
			if strings.Contains(string(msg.Payload), `"type":"task_cancelled"`) {
				gotCancelledEv = true
			}
		case <-deadline:
			t.Fatalf("取消任务后未收到 task_cancelled 终态事件（BUG-V2-12）")
		}
	}

	// 4. 动态运行模式读取 system_settings（BUG-V2-02）与报错清洗边界测试
	env4 := newRacerTestEnv(t, nil, nil)
	_, _ = env4.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"simulation"', ?)`, core.UTCNowISO())
	t4, err := env4.svc.StartTask(ctx, StartRacerRequest{
		Name: "动态模式切换检查", GPUPriority: []string{"L4-24GB"}, MinVRAMGB: 16, MaxAttempts: 1, ExecuteSync: true,
	}, "admin")
	if err != nil || t4.Mode != "simulation" {
		t.Fatalf("racer 应跟随 system_settings 动态切换至 simulation，实际 mode=%s err=%v", t4.Mode, err)
	}
	foundDirectRegion := false
	for _, entry := range t4.Logs {
		if strings.Contains(entry.Message, "区域：）") || strings.Contains(entry.Message, "区域：)") {
			t.Fatalf("胜出日志不得出现空区域括号: %s", entry.Message)
		}
		if entry.Type == "winner_locked" && strings.Contains(entry.Message, "区域：本机直连）") {
			foundDirectRegion = true
		}
	}
	if !foundDirectRegion {
		t.Fatalf("空区域胜出日志应兜底显示「区域：本机直连）」，实际日志=%+v", t4.Logs)
	}

	if got := FormatProbeErrorCN("HTTP 400 Bad Request: invalid accelerator G99"); !strings.Contains(got, "暂不支持所选显卡档位") {
		t.Fatalf("400 报错清洗不符预期: %s", got)
	}
	if got := FormatProbeErrorCN("HTTP 403 not available in your country with token=FAKE-SECRET-TOKEN-123"); !strings.Contains(got, "地区受限") && !strings.Contains(got, "国家/地区受谷歌服务限制") {
		t.Fatalf("403 地区报错清洗不符预期: %s", got)
	} else if strings.Contains(got, "FAKE-SECRET-TOKEN-123") {
		t.Fatalf("报错清洗严禁泄露 token: %s", got)
	}
	_ = fmt.Sprintf("验证完成")
}
