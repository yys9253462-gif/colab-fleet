package racer

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestRacerUnavailableSelectedRegionsDoNotUseDirect(t *testing.T) {
	var calls atomic.Int32
	alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, colab.ErrNoCapacity
	}}
	env := newRacerTestEnv(t, alloc, &fakeMultiRegionProvider{})
	direct := false
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		AccountIDs: []string{"acc-r1"}, MultiRegionEnabled: true, RegionCodes: []string{"JP"},
		IncludeDirectRegion: &direct, MaxAttempts: 1, ExecuteSync: true,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	last := task.Logs[len(task.Logs)-1]
	if calls.Load() != 0 || task.Status != "failed" || last.Type != "task_failed" || !strings.Contains(last.Message, "代理") {
		t.Fatalf("可用代理为零时分配 %d 次，状态 %s，末条事件 %s", calls.Load(), task.Status, last.Message)
	}
}

func TestRacerUnconfirmedAllocationBlocksNewRegionalFailovers(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
	}{
		{"代理失败", &ProxyRouteError{Message: "连接失败"}},
		{"代理超时", context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			allowSecond := make(chan struct{})
			var backupCalls atomic.Int32
			alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
				switch req.CandidateID {
				case "first":
					return nil, fmt.Errorf("%w；请核对本次 CLI 会话 fixture-first", colab.ErrRuntimeCleanupUnconfirmed)
				case "second":
					select {
					case <-allowSecond:
					case <-ctx.Done():
					}
					return nil, tc.failure
				default:
					backupCalls.Add(1)
					return nil, colab.ErrNoCapacity
				}
			}}
			regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "first"}}},
				{RegionCode: "KR", Candidates: []RegionCandidate{{NodeID: "second"}, {NodeID: "backup"}}},
			}}
			env := newRacerTestEnv(t, alloc, regions)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			events, unsub := env.memBus.Subscribe(ctx, TopicRacerEvents)
			defer unsub()
			go func() {
				defer close(allowSecond)
				for ev := range events {
					var log RacerLogEntry
					if json.Unmarshal(ev.Payload, &log) == nil && log.Type == "release_unconfirmed" {
						return
					}
				}
			}()
			direct := false
			task, err := env.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{"acc-r1"}, MultiRegionEnabled: true, RegionCodes: []string{"JP", "KR"}, IncludeDirectRegion: &direct, RegionProbeConcurrency: 2, MaxAttempts: 2, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatal(err)
			}
			last := task.Logs[len(task.Logs)-1]
			if backupCalls.Load() != 0 || task.Status != "failed" || !strings.Contains(last.Message, "核对") || !strings.Contains(last.Message, "账号") || strings.Contains(last.Message, "fixture-first") {
				t.Fatalf("已有待核对申请后又发起 %d 次替补申请；末条事件 %s", backupCalls.Load(), last.Message)
			}
		})
	}
}

func TestRacerSummariesKeepUnconfirmedAllocationBesideWinner(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := context.Background()
	for _, id := range []string{"earlier", "later"} {
		_, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES (?,?, 'running', ?,?,?)", id, id, env.svc.effectiveMode(ctx), env.svc.eventSource, id)
		if err != nil {
			t.Fatal(err)
		}
		logs := make([]RacerLogEntry, 90)
		for i := range logs {
			logs[i] = RacerLogEntry{Seq: int64(i + 1), Type: "probe", TaskID: id}
		}
		logs[1].Type = "release_unconfirmed"
		logs[len(logs)-1].Type = "winner_locked"
		env.svc.persistTaskState(ctx, id, "succeeded", logs, nil, 0, 0, 0, 0, "2026-01-01")
	}
	got, err := env.svc.ListTasks(ctx, 10)
	if err != nil || len(got) != 2 {
		t.Fatalf("读任务摘要：%v", err)
	}
	for _, task := range got {
		limit := listHistoryTaskMaxLogs
		if task.ID == "later" {
			limit = listRecentTaskMaxLogs
		}
		if len(task.Logs) != limit || task.Logs[0].Seq != 2 || task.Logs[len(task.Logs)-1].Type != "winner_locked" {
			t.Errorf("%s 摘要丢掉了仍需核对的申请；首条=%d，共 %d 条", task.ID, task.Logs[0].Seq, len(task.Logs))
		}
	}
}

func TestRegionRotationCoversEverySelectedRegionForEachAccount(t *testing.T) {
	accounts := []candidateAccount{{id: "a"}, {id: "b"}}
	var slots []RegionExitSlot
	for _, code := range []string{"US", "JP", "KR", "SG"} {
		slots = append(slots, RegionExitSlot{RegionCode: code, Candidates: []RegionCandidate{{NodeID: code}}})
	}
	seen := map[string]map[string]bool{"a": {}, "b": {}}
	cursor := 0
	for range 2 {
		targets, next := PlanRegionDispatch(accounts, slots, 2, cursor, map[string]struct{}{})
		cursor = next
		if len(targets) != 4 {
			t.Fatalf("每轮总并发=%d", len(targets))
		}
		for _, tg := range targets {
			seen[tg.Account.id][tg.Slot.RegionCode] = true
		}
	}
	for _, acc := range accounts {
		if len(seen[acc.id]) != len(slots) {
			t.Errorf("账号 %s 在两次轮询仅覆盖 %v", acc.id, seen[acc.id])
		}
	}
}

func TestRacerFinalProbeReportsOutcomeWithoutPromisingRetry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result error
	}{
		{"明确无货", colab.ErrNoCapacity}, {"单路超时", context.DeadlineExceeded}, {"线路服务不可用", &ProxyRouteError{Message: "HTTP 503 Service Unavailable"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) { return nil, tc.result }}
			regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp"}}}}}
			env := newRacerTestEnv(t, alloc, regions)
			direct := false
			task, err := env.svc.StartTask(context.Background(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, MultiRegionEnabled: true, RegionCodes: []string{"JP"}, IncludeDirectRegion: &direct, MaxAttempts: 1, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatal(err)
			}
			found := false
			for _, log := range task.Logs {
				if log.Type != "probe_error" && log.Type != "region_node_tripped" {
					continue
				}
				found = true
				if strings.Contains(log.Message, "将重试") || strings.Contains(log.Message, "将自动") || strings.Contains(log.Message, "继续重试") || tc.name == "线路服务不可用" && strings.Contains(log.Message, "库存") {
					t.Errorf("最后一次申请的提示不准确：%s", log.Message)
				}
			}
			if !found {
				t.Error("缺少探测原因")
			}
			if tc.name == "线路服务不可用" && isNoCapacityErr(tc.result) {
				t.Error("代理出口 503 被计入机房无货轮次")
			}
		})
	}
}
