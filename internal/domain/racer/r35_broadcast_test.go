package racer

import (
	"context"
	"encoding/json"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"testing"
	"time"
)

type r35Publisher struct {
	bus.EventBus
	seen chan string
}

func (p r35Publisher) Publish(ctx context.Context, _ string, raw []byte) error {
	var ev RacerLogEntry
	if err := json.Unmarshal(raw, &ev); err != nil {
		return err
	}
	select {
	case p.seen <- ev.Type:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
func TestR35TerminalDeliveryOnDrain(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	p := r35Publisher{e.memBus, make(chan string, 8)}
	s := e.svc
	s.bus = p
	s.CloseStreams()
	want := []string{"winner_locked", "task_cancelled", "release_unconfirmed"}
	for _, kind := range want {
		s.publishEvent(t.Context(), RacerLogEntry{Type: kind, Mode: "live"})
	}
	s.Shutdown()
	for _, kind := range want {
		select {
		case got := <-p.seen:
			if got != kind {
				t.Fatal("停机告警乱序", got)
			}
		case <-time.After(200 * time.Millisecond):
			t.Fatal("停机退出前没有送达", kind)
		}
	}
}
func TestR35PreserveWinnerDuringOverload(t *testing.T) {
	s := Service{broadcasting: true}
	s.enqueueBroadcastLocked(RacerLogEntry{Type: "winner_locked"})
	for range broadcastCapacity {
		s.enqueueBroadcastLocked(RacerLogEntry{Type: "gpu_attempt"})
	}
	if s.broadcastPending[0].Type != "winner_locked" {
		t.Error("真正的胜出事件被入队通知淘汰")
	}
}
func TestR35RejectInfiniteSyncRoute(t *testing.T) {
	e := newRacerTestEnv(t, &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		return &AllocateResult{AccountID: r.AccountID, RuntimeID: "fake", GPUType: "T4-16GB", VRAMTotalGB: 16, VerifiedVRAMGB: 16, ColabEndpoint: "test-abc", Mode: "live"}, nil
	}}, nil)
	rec := e.doJSON(t, "POST", "/api/racer/start", map[string]any{"gpu_priority": []string{"T4-16GB"}, "max_attempts": 0, "execute_sync": true}, true)
	if rec.Code != 400 {
		t.Fatalf("同步请求不应接受无限轮次，状态 %d", rec.Code)
	}
	var count int
	if err := e.store.Reader().QueryRow("select count(*) from racer_tasks").Scan(&count); err != nil || count != 0 {
		t.Error("拒绝前写入了任务", err)
	}
}
