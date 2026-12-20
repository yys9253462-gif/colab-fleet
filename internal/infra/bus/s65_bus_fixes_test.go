// 本文件为 S65 事件总线并发严格 FIFO 零乱序与高危算力池告警/抢卡控制主题保护的先红后绿回归测试（F-01、F-03）。
package bus

import (
	"context"
	"encoding/binary"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestS65F01MemoryBusConcurrentPublishConsumeZeroOutOfOrder(t *testing.T) {
	ctx := context.Background()
	b := NewMemoryBus()
	defer b.Close()

	ch, unsub := b.Subscribe(ctx, "racer:flood")
	var inversions atomic.Int64
	var maxBack atomic.Int64
	var received atomic.Int64

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var last uint64
		for ev := range ch {
			if len(ev.Payload) != 8 {
				continue
			}
			seq := binary.BigEndian.Uint64(ev.Payload)
			received.Add(1)
			if seq < last {
				inversions.Add(1)
				if diff := int64(last - seq); diff > maxBack.Load() {
					maxBack.Store(diff)
				}
			}
			last = seq
		}
	}()

	const total = 40000
	var buf [8]byte
	for i := uint64(1); i <= total; i++ {
		binary.BigEndian.PutUint64(buf[:], i)
		if err := b.Publish(ctx, "racer:flood", buf[:]); err != nil {
			t.Fatalf("发布第 %d 条事件失败: %v", i, err)
		}
	}
	unsub()
	wg.Wait()

	if inversions.Load() > 0 {
		t.Fatalf("F-01 并发满通道发生 FIFO 顺序倒置：乱序次数=%d 最大序号倒退=%d 实收=%d",
			inversions.Load(), maxBack.Load(), received.Load())
	}
	if received.Load() == 0 {
		t.Fatal("消费者未收到任何事件")
	}
}

func TestS65F03ProtectsPoolBillingAlertsAndRacerControlTopics(t *testing.T) {
	// 1. 直接验证 IsProtectedEvent / isHighPriorityAlertEvent 覆盖算力池高危扣费告警与抢卡控制主题。
	mustProtect := []struct {
		topic   string
		payload string
	}{
		{"pool.events", `{"type":"unlocated_assignment","account_id":"acc-1"}`},
		{"pool.events", `{"type":"keep_alive_session_gone","node_id":"n-1"}`},
		{"racer.history.cleared", `{"mode":"live","at":"2026-12-20T00:00:00Z"}`},
		{"racer.winner.settled", `{"task_id":"rt-1","node_id":"n-1"}`},
	}
	for _, tc := range mustProtect {
		if !IsProtectedEvent(tc.topic, []byte(tc.payload)) {
			t.Fatalf("F-03 IsProtectedEvent 漏保护 topic=%q payload=%s", tc.topic, tc.payload)
		}
		if !isHighPriorityAlertEvent(tc.topic, []byte(tc.payload)) {
			t.Fatalf("F-03 isHighPriorityAlertEvent 漏保护 topic=%q payload=%s", tc.topic, tc.payload)
		}
	}

	// 2. 端到端慢消费者压测：先用 70 条普通事件灌满直出槽，再发布高危扣费告警与 300 条普通事件，
	//    高危告警绝不可被后续普通事件淘汰。
	ctx := context.Background()
	b := NewMemoryBus()
	defer b.Close()

	poolCh, stopPool := b.Subscribe(ctx, "pool.events")
	defer stopPool()

	for i := 0; i < 70; i++ {
		_ = b.Publish(ctx, "pool.events", []byte(fmt.Sprintf(`{"type":"heartbeat","seq":%d}`, i)))
	}
	alert1 := `{"type":"unlocated_assignment","account_id":"acc-crit-1"}`
	alert2 := `{"type":"keep_alive_session_gone","node_id":"node-crit-2"}`
	_ = b.Publish(ctx, "pool.events", []byte(alert1))
	_ = b.Publish(ctx, "pool.events", []byte(alert2))
	for i := 0; i < 300; i++ {
		_ = b.Publish(ctx, "pool.events", []byte(fmt.Sprintf(`{"type":"heartbeat_tail","seq":%d}`, i)))
	}

	got1, got2 := false, false
	deadline := time.After(3 * time.Second)
	for !(got1 && got2) {
		select {
		case ev, ok := <-poolCh:
			if !ok {
				t.Fatalf("通道提前关闭: got1=%v got2=%v", got1, got2)
			}
			switch string(ev.Payload) {
			case alert1:
				got1 = true
			case alert2:
				got2 = true
			}
		case <-deadline:
			t.Fatalf("F-03 慢消费者积压下高危扣费/失联告警被普通事件淘汰: got1=%v got2=%v", got1, got2)
		}
	}
}
