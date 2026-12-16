// 本文件验证：连续多轮全部 503 时，抢卡日志会给出一次明确的原因提示（新号未接受服务条款或确实无库存）。
package racer

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestR13ConsecutiveNoCapacityEmitsHintOnce(t *testing.T) {
	alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		return nil, colab.ErrNoCapacity
	}}
	env := newRacerTestEnv(t, alloc, nil)
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		Name: "503 hint", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"G4-Blackwell-96GB"},
		MaxAttempts: 5, IntervalSeconds: 0.05, ExecuteSync: true,
	}, "admin")
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}
	hints := 0
	for _, l := range task.Logs {
		if l.Type == "no_capacity_hint" {
			hints++
			if !strings.Contains(l.Message, "接受服务条款") || !strings.Contains(l.Message, "连续 3 轮") {
				t.Fatalf("提示内容不完整: %s", l.Message)
			}
		}
	}
	if hints != 1 {
		t.Fatalf("连续 5 轮 503 应恰好提示 1 次，实际 %d 次", hints)
	}
}

func TestR13MixedErrorsDoNotTriggerHint(t *testing.T) {
	round := 0
	alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		round++
		if round%2 == 0 {
			return nil, colab.ErrAuth
		}
		return nil, colab.ErrNoCapacity
	}}
	env := newRacerTestEnv(t, alloc, nil)
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{
		Name: "mixed", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"G4-Blackwell-96GB"},
		MaxAttempts: 6, IntervalSeconds: 0.05, ExecuteSync: true,
	}, "admin")
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}
	for _, l := range task.Logs {
		if l.Type == "no_capacity_hint" {
			t.Fatalf("503 与其他错误交替出现时不应提示: %s", l.Message)
		}
	}
}

func TestR48GPUCapacitySkippedRoundKeepsStreak(t *testing.T) {
	eligible := []candidateAccount{{id: "A", gpuPriority: []string{"H100"}}, {id: "B", gpuPriority: []string{"T4"}}}
	capacity := newCapacityHistory()
	var hints []string
	for _, receipts := range []map[string]bool{
		{"A": true, "B": true},
		{"A": true, "B": true},
		{"B": false}, // A 本轮未派发，B 有其他回执。
		{"A": true, "B": true},
	} {
		capacity.update(eligible, receipts, func(a candidateAccount, rounds int) {
			hints = append(hints, a.id)
		})
	}
	if capacity.streak["A"] != 3 || capacity.streak["B"] != 1 || len(hints) != 1 || hints[0] != "A" {
		t.Fatalf("仅实际收到其他回执的账号应清零。连续无货 %v，提示 %v", capacity.streak, hints)
	}
}

func TestR48GPUCapacityHintOrderAndUnknownAccounts(t *testing.T) {
	eligible := []candidateAccount{{id: "B", gpuPriority: []string{"T4"}}, {id: "A", gpuPriority: []string{"H100"}}, {id: "empty"}}
	history := newCapacityHistory()
	var hints []string
	for range noCapacityHintRounds + 1 {
		history.update(eligible, map[string]bool{"A": true, "B": true, "missing": true, "empty": true}, func(a candidateAccount, _ int) { hints = append(hints, a.id) })
	}
	if strings.Join(hints, ",") != "B,A" || len(history.streak) != 2 {
		t.Fatalf("只能按原派发顺序提示已知账号一次。连续无货 %v，提示 %v", history.streak, hints)
	}
}
