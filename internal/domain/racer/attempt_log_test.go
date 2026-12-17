package racer

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestParallelExitsReportIndependentAttempts(t *testing.T) {
	regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
		{RegionCode: "SG", Candidates: []RegionCandidate{{NodeID: "sg"}}},
		{RegionCode: "KR", Candidates: []RegionCandidate{{NodeID: "kr"}}},
	}}
	sgExhausted := make(chan struct{})
	alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
		if req.RegionCode == "SG" {
			defer close(sgExhausted)
		} else {
			select {
			case <-sgExhausted:
			case <-time.After(3 * time.Second):
				return nil, context.DeadlineExceeded
			}
		}
		cards := []string{"G4", "L4", "T4"}
		for i, card := range cards {
			step := AllocationAttempt{Accelerator: card, Position: i + 1, Total: len(cards), Outcome: "started"}
			req.OnAttempt(step)
			if req.RegionCode == "KR" && card == "L4" {
				step.Outcome, step.HTTPStatus, step.Remaining = "allocated", 200, cards[i+1:]
				req.OnAttempt(step)
				return &AllocateResult{AccountID: req.AccountID, ColabEndpoint: "ep", GPUType: "L4-24GB", Mode: "live", ManagedCLI: true, CLISessionName: "nexus-kr", VerifiedVRAMGB: 24}, nil
			}
			step.Outcome, step.HTTPStatus = "no_capacity", 503
			if i+1 < len(cards) {
				step.NextAccelerator = cards[i+1]
			}
			req.OnAttempt(step)
		}
		return nil, colab.ErrNoCapacity
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	off := false
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, RegionCodes: []string{"SG", "KR"}, IncludeDirectRegion: &off, MultiRegionEnabled: true, RegionProbeConcurrency: 2, GPUPriority: []string{"G4", "L4", "T4"}, MaxAttempts: 1, ExecuteSync: true}, "test")
	if err != nil || task.Status != "succeeded" {
		t.Fatalf("任务 %s：%v", task.Status, err)
	}
	var count [4]int
	for _, e := range task.Logs {
		switch e.Type {
		case "gpu_attempt":
			count[0]++
		case "gpu_no_capacity":
			count[1]++
		case "gpu_receipt":
			count[2]++
		case "gpu_skipped":
			count[3]++
			if !strings.Contains(e.Region, "KR") || !strings.Contains(e.Message, "T4") {
				t.Errorf("误标未执行：%+v", e)
			}
		case "probe_error":
			t.Errorf("重复记录出口缺货：%+v", e)
		}
	}
	if count != [4]int{5, 4, 1, 1} {
		t.Fatalf("两出口的申请、无库存、成功和未执行数错误：%v", count)
	}
}

func TestUnscheduledWinnerExitsDistinguishesRotationAndUnavailable(t *testing.T) {
	var regions []string
	emit := func(kind, msg, _, _, region string, _ int) {
		if kind != "gpu_skipped" || !strings.Contains(msg, "G4") {
			t.Errorf("未调度出口明细错误：%s %s", kind, msg)
		}
		regions = append(regions, region+" "+msg)
	}
	acc := candidateAccount{id: "a", alias: "A"}
	slots := []RegionExitSlot{{RegionCode: "SG"}, {RegionCode: "KR"}}
	logUnscheduledWinnerExits(emit, 1, []candidateAccount{acc}, slots, []DispatchTarget{{Account: acc, Slot: &slots[0]}}, []string{"G4"}, []string{"SG", "KR", "JP"})
	if len(regions) != 2 || !strings.Contains(regions[0], "KR") || !strings.Contains(regions[0], "未调度") || !strings.Contains(regions[1], "JP") || !strings.Contains(regions[1], "没有可用线路") {
		t.Fatal(regions)
	}
}

func TestCancelledExitSeparatesStartedAndUnstartedCards(t *testing.T) {
	var types, messages []string
	record := func(kind, message, _, _, _ string, _ int) {
		types = append(types, kind)
		messages = append(messages, message)
	}
	target := DispatchTarget{Account: candidateAccount{id: "a", alias: "A"}}
	logAllocationAttempt(record, target, 1, AllocationAttempt{Accelerator: "G4", Position: 1, Total: 3, Outcome: "started"})
	logAllocationAttempt(record, target, 1, AllocationAttempt{Accelerator: "G4", Position: 1, Total: 3, Outcome: "cancelled", Detail: "请求已取消，未取得官方回执", Remaining: []string{"L4", "T4"}})
	if strings.Join(types, ",") != "gpu_attempt,gpu_error,gpu_skipped,gpu_skipped" || strings.Contains(messages[1], "HTTP") ||
		!strings.Contains(messages[2], "L4 未执行") || !strings.Contains(messages[3], "T4 未执行") {
		t.Fatalf("已派发与未执行混淆：%v %v", types, messages)
	}
	types, messages = nil, nil
	logAllocationAttempt(record, target, 1, AllocationAttempt{Accelerator: "G4", Position: 1, Total: 3, Outcome: "skipped", Detail: "拨号期间已取消", Remaining: []string{"L4", "T4"}})
	if strings.Join(types, ",") != "gpu_skipped,gpu_skipped,gpu_skipped" {
		t.Fatalf("尚未完成拨号的出口不应记为已请求：%v", messages)
	}
}

func TestRunningTaskLogAfterReconnect(t *testing.T) {
	release := make(chan struct{})
	alloc := &scriptedAllocator{fn: func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		r.OnAttempt(AllocationAttempt{Accelerator: "G4", Position: 1, Total: 2, Outcome: "started"})
		select {
		case <-release:
		case <-ctx.Done():
		}
		return nil, context.Canceled
	}}
	env := newRacerTestEnv(t, alloc, nil)
	defer close(release)
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"G4", "T4"}, MaxAttempts: 1}, "test")
	if err != nil {
		t.Fatal(err)
	}
	seen := false
	for until := time.Now().Add(3 * time.Second); !seen && time.Now().Before(until); {
		for _, e := range env.svc.RecentEvents(10) {
			seen = seen || e.TaskID == task.ID && e.Type == "gpu_attempt"
		}
		if !seen {
			time.Sleep(5 * time.Millisecond)
		}
	}
	if !seen {
		t.Fatal("活动任务没有推送逐卡事件")
	}
	for range DefaultReplayBufferSize {
		env.svc.publishEvent(t.Context(), RacerLogEntry{TaskID: "other", Message: "其他任务"})
	}
	record, err := env.svc.readTaskLogs(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range record.Logs {
		if e.TaskID == task.ID && e.Type == "gpu_attempt" && strings.Contains(e.Message, "G4") {
			return
		}
	}
	t.Fatalf("刷新活动任务后缺少 G4 申请，当前日志 %v", record.Logs)
}

func TestAttemptLogsExplainFallbackAndUnstartedExit(t *testing.T) {
	regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
		{RegionCode: "SG", RegionLabel: "新加坡", Candidates: []RegionCandidate{{NodeID: "sg"}}},
		{RegionCode: "KR", RegionLabel: "韩国", Candidates: []RegionCandidate{{NodeID: "kr"}}},
	}}
	alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		if r.OnAttempt != nil {
			for _, step := range []AllocationAttempt{
				{Accelerator: "G4", Position: 1, Total: 3, Outcome: "started"},
				{Accelerator: "G4", Position: 1, Total: 3, Outcome: "no_capacity", HTTPStatus: 503, NextAccelerator: "L4"},
				{Accelerator: "L4", Position: 2, Total: 3, Outcome: "started"},
				{Accelerator: "L4", Position: 2, Total: 3, Outcome: "allocated", Detail: "官方会话确认分配", Remaining: []string{"T4"}},
			} {
				r.OnAttempt(step)
			}
		}
		return &AllocateResult{AccountID: r.AccountID, RuntimeID: "node-l4", ColabEndpoint: "upstream-l4",
			Mode: "live", ManagedCLI: true, CLISessionName: "nexus-l4", GPUType: "L4-24GB", VerifiedVRAMGB: 24, VRAMTotalGB: 24}, nil
	}}
	env := newRacerTestEnv(t, alloc, regions)
	registerTestCLIAccount(t, env, "acc-r1")
	off := false
	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{Name: "逐卡日志验收", AccountIDs: []string{"acc-r1"},
		RegionCodes: []string{"SG", "KR"}, IncludeDirectRegion: &off, MultiRegionEnabled: true, RegionProbeConcurrency: 1,
		GPUPriority: []string{"G4", "L4", "T4"}, MaxAttempts: 1, ExecuteSync: true}, "test")
	if err != nil || task.Status != "succeeded" {
		t.Fatalf("任务 %s：%v", task.Status, err)
	}
	record, err := env.svc.readTaskLogs(t.Context(), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	var detail []RacerLogEntry
	for _, log := range record.Logs {
		if strings.HasPrefix(log.Type, "gpu_") {
			detail = append(detail, log)
		}
	}
	want := []struct{ event, region, gpu string }{
		{"gpu_attempt", "新加坡", "G4"}, {"gpu_no_capacity", "新加坡", "G4"},
		{"gpu_attempt", "新加坡", "L4"}, {"gpu_receipt", "新加坡", "L4"}, {"gpu_skipped", "新加坡", "T4"},
		{"gpu_skipped", "韩国", "G4"}, {"gpu_skipped", "韩国", "L4"}, {"gpu_skipped", "韩国", "T4"},
	}
	if len(detail) != len(want) {
		t.Fatalf("应有 %d 条可核对的逐卡日志，实际 %d 条：%v", len(want), len(detail), detail)
	}
	for i, w := range want {
		e := detail[i]
		if e.Type != w.event || !strings.Contains(e.Region, w.region) || !strings.Contains(e.Message, w.gpu) || e.AccountID != "acc-r1" || e.Attempt != 1 {
			t.Errorf("第 %d 项期望 %+v，实际 %+v", i+1, w, e)
		}
	}
	if !strings.Contains(detail[1].Message, "503") || !strings.Contains(detail[1].Message, "L4") || strings.Contains(detail[3].Message, "200") {
		t.Errorf("回执来源或回退原因错误：%v", detail)
	}
}
