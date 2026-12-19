package racer

import (
	"context"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS60BlockedPeerDoesNotEmitProbeInterruptedContextCanceled 复现瑞典线上日志噪音：
// 同轮一路因 ErrAllocationPreflight 将账号置入 30 秒冷却后，尚未进入 Allocate 的同账号兄弟路
// 撞上 continuous.blocked(id) 时，绝不得误报「探测被提前中断：context canceled」。
func TestS60BlockedPeerDoesNotEmitProbeInterruptedContextCanceled(t *testing.T) {
	var (
		calls       atomic.Int32
		peerDialed  atomic.Bool
		waitCooling = make(chan struct{})
		peerDone    = make(chan struct{})
	)
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{Kind: "cli", Owner: "owner-b2", Endpoints: nil, Rate: 0}, nil
	}
	a.fn = func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, colab.ErrAllocationPreflight
	}
	dummyDial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
	regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
		{
			RegionCode: "US", RegionLabel: "美国",
			Candidates: []RegionCandidate{{
				NodeID: "p-s60-us", NodeName: "美国测试节点", RegionCode: "US",
				OpenDialer: func(context.Context) (DialFunc, func() error, error) {
					return dummyDial, func() error { return nil }, nil
				},
			}},
		},
		{
			RegionCode: "JP", RegionLabel: "日本",
			Candidates: []RegionCandidate{{
				NodeID: "p-s60-jp", NodeName: "日本测试节点", RegionCode: "JP",
				OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
					// 等首路触发 ErrAllocationPreflight 并完成账号 30 秒冷却后，兄弟路再通过拨号进入 continuous.blocked(id)。
					select {
					case <-waitCooling:
					case <-ctx.Done():
						return nil, nil, ctx.Err()
					}
					peerDialed.Store(true)
					select {
					case <-peerDone:
					default:
						close(peerDone)
					}
					return dummyDial, func() error { return nil }, nil
				},
			}},
		},
	}}
	env := newRacerTestEnv(t, a, regions)
	registerTestCLIAccount(t, env, "acc-b2")

	evCh, unsub := env.memBus.Subscribe(t.Context(), TopicRacerEvents)
	defer unsub()
	go func() {
		for ev := range evCh {
			if strings.Contains(string(ev.Payload), `"type":"round_waiting"`) {
				select {
				case <-waitCooling:
				default:
					close(waitCooling)
				}
				return
			}
		}
	}()

	direct := false
	row, err := env.svc.StartTask(t.Context(), StartRacerRequest{
		Name:                   "s60-blocked-skip",
		AccountIDs:             []string{"acc-b2"},
		GPUPriority:            []string{"G4-Blackwell-96GB"},
		MaxAttempts:            0,
		IntervalSeconds:        1,
		MultiRegionEnabled:     true,
		RegionCodes:            []string{"US", "JP"},
		RegionProbeConcurrency: 2,
		IncludeDirectRegion:    &direct,
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-waitCooling:
	case <-time.After(3 * time.Second):
		t.Fatal("首路未按预期触发 ErrAllocationPreflight 冷却事件 round_waiting")
	}
	select {
	case <-peerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("同账号兄弟路未按预期进入建连并接受 blocked 拦截检查")
	}
	// 留短窗让兄弟路在 continuous.blocked 路径收尾回写 outcomeCh。
	time.Sleep(50 * time.Millisecond)

	if _, err := env.svc.StopTask(t.Context(), row.ID, "admin"); err != nil {
		t.Fatalf("停止任务失败：%v", err)
	}
	var got RacerTaskOut
	var lastErr error
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, gErr := env.svc.GetTask(t.Context(), row.ID)
		lastErr = gErr
		if gErr == nil {
			got = cur
			if cur.Status != "running" && cur.FinishedAt != nil {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if lastErr != nil {
		t.Fatalf("读取终态任务失败：%v", lastErr)
	}
	if calls.Load() != 1 || !peerDialed.Load() {
		t.Fatalf("应仅首路进入 Allocate（1 次）且兄弟路被 continuous.blocked 拦在 Allocate 前，实际 calls=%d peerDialed=%v", calls.Load(), peerDialed.Load())
	}
	sawCooling := false
	for _, ev := range got.Logs {
		if ev.Type == "round_waiting" && strings.Contains(ev.Message, "30 秒后重新核对") {
			sawCooling = true
		}
		if strings.Contains(ev.Message, "探测被提前中断") {
			t.Fatalf("账号冷却跳过路径误报了探测被提前中断：%s", ev.Message)
		}
	}
	if !sawCooling {
		t.Fatalf("日志中缺少正向冷却跳过记录（round_waiting），logs=%+v", got.Logs)
	}
}
