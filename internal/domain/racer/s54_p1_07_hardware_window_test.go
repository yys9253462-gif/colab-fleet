package racer

import (
	"slices"
	"testing"
	"time"
)

// TestS54P107QueueMeasurementsSkipsAnonymousCLIA100 验证 P1-07（配合 hardware_window.go）：
// 无会话名官方命令行 A100 既不得进入延期测量队列，也不得累计延期次数或满限进入 expired 触发硬件惩罚，
// 同时不影响同批具名 A100 与公开接口 A100 的正常延期排程。
func TestS54P107QueueMeasurementsSkipsAnonymousCLIA100(t *testing.T) {
	e, c := reviewFixture(t, nil)
	now := time.Now().UTC()
	e.svc.nowFunc = func() time.Time { return now }
	const id = "acc-r1"

	anonCard := &AllocateResult{
		AccountID:           id,
		ColabEndpoint:       "ep-anon-a100",
		ManagedCLI:          true,
		PublicV1Beta:        false,
		CLISessionName:      "",
		GPUType:             "A100",
		MeasurementDeferred: true,
	}
	namedCard := &AllocateResult{
		AccountID:           id,
		ColabEndpoint:       "ep-named-a100",
		ManagedCLI:          true,
		PublicV1Beta:        false,
		CLISessionName:      "nexus-named-1",
		GPUType:             "A100",
		MeasurementDeferred: true,
	}

	// 模拟升级前检查点可能遗留的无名卡旧等待记录，验证会被一并清退。
	c.mu.Lock()
	rec := c.record(id)
	rec.A100Wait = map[string]measurementWait{
		anonCard.ColabEndpoint: {FirstSeen: now.Add(-11 * time.Minute), Deferrals: 4},
	}
	rec.Deferred = []string{anonCard.ColabEndpoint}
	c.mu.Unlock()

	for round := 1; round <= 6; round++ {
		expired := c.queueMeasurements(id, []*AllocateResult{anonCard, namedCard})
		if expired[anonCard.ColabEndpoint] {
			t.Fatalf("第 %d 轮：无会话名官方命令行 A100 不得进入 expired 触发满限惩罚", round)
		}
		if slices.Contains(c.request(id).MeasureFirst, anonCard.ColabEndpoint) {
			t.Fatalf("第 %d 轮：无会话名官方命令行 A100 不得进入 MeasureFirst 延期队列：%v", round, c.request(id).MeasureFirst)
		}
		c.mu.Lock()
		_, hasWait := c.record(id).A100Wait[anonCard.ColabEndpoint]
		c.mu.Unlock()
		if hasWait {
			t.Fatalf("第 %d 轮：无会话名官方命令行 A100 不得写入或残留 A100Wait 记录", round)
		}
		if round < 5 {
			if expired[namedCard.ColabEndpoint] {
				t.Fatalf("第 %d 轮：具名 A100 未满 5 次不应提前过期", round)
			}
			if !slices.Equal(c.request(id).MeasureFirst, []string{namedCard.ColabEndpoint}) {
				t.Fatalf("第 %d 轮：具名 A100 应正常排在 MeasureFirst，实际 %v", round, c.request(id).MeasureFirst)
			}
		} else if !expired[namedCard.ColabEndpoint] {
			t.Fatalf("第 %d 轮：具名 A100 满 5 次应正常进入 expired", round)
		}
		now = now.Add(3 * time.Minute)
	}

	// 阳性对照：公开接口（PublicV1Beta=true）无 CLISessionName 属于正常网页/公开通道，仍应正常延期排程。
	pubCard := &AllocateResult{
		AccountID:           id,
		ColabEndpoint:       "ep-public-a100",
		ManagedCLI:          true,
		PublicV1Beta:        true,
		CLISessionName:      "",
		GPUType:             "A100",
		MeasurementDeferred: true,
	}
	expired := c.queueMeasurements(id, []*AllocateResult{pubCard})
	if expired[pubCard.ColabEndpoint] || !slices.Equal(c.request(id).MeasureFirst, []string{pubCard.ColabEndpoint}) {
		t.Fatalf("公开接口 A100 应保持正常延期排程：expired=%v queue=%v", expired, c.request(id).MeasureFirst)
	}
}

// TestS54P107CoolUnknownSkipsAnonymousCLICard 验证 P1-07：
// 即使误对无会话名官方命令行卡调用 coolUnknown，也绝不惩罚出口或账号。
func TestS54P107CoolUnknownSkipsAnonymousCLICard(t *testing.T) {
	e, c := reviewFixture(t, nil)
	now := time.Now().UTC()
	e.svc.nowFunc = func() time.Time { return now }
	b := newProxyCircuitBreaker()
	const id = "acc-r1"
	slots := []RegionExitSlot{{Candidates: []RegionCandidate{{NodeID: "us-1"}, {NodeID: "jp-1"}}}}
	target := &DispatchTarget{Candidate: &RegionCandidate{NodeID: "us-1"}}

	anonCard := &AllocateResult{
		AccountID:      id,
		ColabEndpoint:  "ep-anon-a100",
		ManagedCLI:     true,
		PublicV1Beta:   false,
		CLISessionName: "",
		GPUType:        "A100",
	}
	res := c.coolUnknown(anonCard, target, b, slots, false, 1)
	if res.count != 0 || res.delay != 0 || res.account {
		t.Fatalf("无会话名官方命令行卡不应产生任何硬件惩罚：%+v", res)
	}
	if b.isTripped("us-1", now) || c.blocked(id) {
		t.Fatalf("无会话名官方命令行卡误触发出口熔断或账号冷却：tripped=%v blocked=%v", b.isTripped("us-1", now), c.blocked(id))
	}

	// 阳性对照：具名官方命令行卡无法测得型号时仍应正常施加单出口冷却。
	namedCard := &AllocateResult{
		AccountID:      id,
		ColabEndpoint:  "ep-named-a100",
		ManagedCLI:     true,
		PublicV1Beta:   false,
		CLISessionName: "nexus-named-1",
		GPUType:        "A100",
	}
	namedRes := c.coolUnknown(namedCard, target, b, slots, false, 1)
	if namedRes.delay <= 0 || !b.isTripped("us-1", now) {
		t.Fatalf("具名官方命令行卡未测得型号时应正常触发单出口硬件冷却：res=%+v tripped=%v", namedRes, b.isTripped("us-1", now))
	}
}
