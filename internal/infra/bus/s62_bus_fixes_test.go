// 本文件为 S62 事件总线（控制指令与终态事件保底防丢、Redis 断线重连补偿信号、短租续期与已取消订阅清理）的先红后绿回归测试。
package bus

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestS62MemoryBusProtectsControlAndTerminalEventsUnderSlowConsumer(t *testing.T) {
	ctx := context.Background()
	b := NewMemoryBus()
	defer b.Close()

	// 1. 集群控制频道 cluster:control 拥有独立大容量保底通道，超过 128 条（例如 256 条）慢消费绝不静默丢弃。
	ctrlCh, unsubCtrl := b.Subscribe(ctx, TopicClusterControl)
	defer unsubCtrl()
	const totalCtrl = 256
	for i := 0; i < totalCtrl; i++ {
		if err := PublishClusterControl(ctx, b, "inst-a", ControlCancelRacerTask, fmt.Sprintf("task-%d", i)); err != nil {
			t.Fatalf("发布第 %d 条控制广播失败: %v", i, err)
		}
	}
	if len(ctrlCh) != totalCtrl {
		t.Fatalf("cluster:control 应完整保留全部 %d 条控制指令，实际仅剩 %d 条（丢弃=%d）", totalCtrl, len(ctrlCh), b.DiscardedEvents())
	}
	for i := 0; i < totalCtrl; i++ {
		ev := <-ctrlCh
		msg, err := ParseClusterControl(ev.Payload)
		if err != nil || msg.Target != fmt.Sprintf("task-%d", i) {
			t.Fatalf("第 %d 条控制指令顺序或内容异常: msg=%+v err=%v", i, msg, err)
		}
	}

	// 2. 业务主题（如 racer:events）先入队的终态/高危事件绝不可被后续高频普通日志顶掉。
	evCh, unsubEv := b.Subscribe(ctx, "racer:events")
	defer unsubEv()
	protectedPayloads := []string{
		`{"type":"winner_locked","task_id":"t-1"}`,
		`{"type":"release_unconfirmed","task_id":"t-2"}`,
		`{"type":"task_failed","task_id":"t-3"}`,
	}
	for _, p := range protectedPayloads {
		if err := b.Publish(ctx, "racer:events", []byte(p)); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 300; i++ {
		normal := fmt.Sprintf(`{"type":"info","seq":%d}`, i)
		if err := b.Publish(ctx, "racer:events", []byte(normal)); err != nil {
			t.Fatal(err)
		}
	}
	found := make(map[string]bool)
	for len(evCh) > 0 {
		ev := <-evCh
		var parsed struct {
			Type   string `json:"type"`
			TaskID string `json:"task_id"`
		}
		if json.Unmarshal(ev.Payload, &parsed) == nil && parsed.TaskID != "" {
			found[parsed.Type+":"+parsed.TaskID] = true
		}
	}
	for _, want := range []string{"winner_locked:t-1", "release_unconfirmed:t-2", "task_failed:t-3"} {
		if !found[want] {
			t.Fatalf("慢消费者场景下终态/高危事件 %s 被普通日志静默顶掉！实际仅保留=%v", want, found)
		}
	}
}

func TestS62RedisBusProtectsTerminalEventsAndEmitsReconnectSignal(t *testing.T) {
	srv := startMiniRedis(t)
	ctx := context.Background()
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建 RedisBus 失败: %v", err)
	}
	rb := rawBus.(*RedisBus)
	rb.reconnectBase = 20 * time.Millisecond
	rb.reconnectMax = 80 * time.Millisecond
	defer rb.Close()

	// 1. 验证 RedisBus 在慢消费者场景下保护终态事件不被后续普通日志顶掉，且 DiscardedEvents() 可观测递增。
	evCh, cancelEv, err := rb.SubscribeReady(ctx, "racer:events")
	if err != nil {
		t.Fatalf("SubscribeReady 失败: %v", err)
	}
	defer cancelEv()

	if err := rb.Publish(ctx, "racer:events", []byte(`{"type":"release_unconfirmed","task_id":"redis-t1"}`)); err != nil {
		t.Fatal(err)
	}
	// 等待首条事件落入通道后再连发大量普通日志。
	deadline := time.Now().Add(2 * time.Second)
	for len(evCh) == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < 240; i++ {
		if err := rb.Publish(ctx, "racer:events", []byte(fmt.Sprintf(`{"type":"progress","seq":%d}`, i))); err != nil {
			t.Fatal(err)
		}
	}
	// 等待大量慢消费者淘汰发生后取消订阅，待读协程退出并关闭 evCh 后再完整排空，
	// 避免在 deliverEventPriority 正在重排满载通道的瞬间并发读取 len(evCh) 误判通道为空。
	const minExpectedDiscards = 100
	deadline = time.Now().Add(5 * time.Second)
	for rb.DiscardedEvents() < minExpectedDiscards && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if rb.DiscardedEvents() < minExpectedDiscards {
		t.Fatalf("RedisBus 慢消费者丢弃普通帧后 DiscardedEvents() 应 >= %d，实际 %d", minExpectedDiscards, rb.DiscardedEvents())
	}
	cancelEv()
	sawProtected := false
	for ev := range evCh {
		if string(ev.Payload) == `{"type":"release_unconfirmed","task_id":"redis-t1"}` {
			sawProtected = true
		}
	}
	if !sawProtected {
		t.Fatal("RedisBus 慢消费者场景下终态高危事件被普通日志顶掉")
	}

	// 2. 验证 Redis 断线重连后：触发 OnReconnect 回调、ReconnectCount 递增，并向 cluster:control 注入重连补偿信号。
	var reconnectedTopic atomic.Value
	unreg := rb.OnReconnect(func(topic string) {
		if topic == TopicClusterControl {
			reconnectedTopic.Store(topic)
		}
	})
	defer unreg()

	ctrlCh, cancelCtrl, err := rb.SubscribeReady(ctx, TopicClusterControl)
	if err != nil {
		t.Fatalf("SubscribeReady(cluster:control) 失败: %v", err)
	}
	defer cancelCtrl()

	srv.DropSubscribers()

	gotCompensate := false
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	for !gotCompensate {
		select {
		case ev := <-ctrlCh:
			msg, parseErr := ParseClusterControl(ev.Payload)
			if parseErr == nil && msg.Action == ControlClusterReconnected {
				gotCompensate = true
			}
		case <-timer.C:
			t.Fatalf("Redis 断线重连后未收到 cluster:control 重连补偿信号（ReconnectCount=%d）", rb.ReconnectCount())
		}
	}
	if rb.ReconnectCount() < 1 {
		t.Fatalf("RedisBus.ReconnectCount() 应 >= 1，实际 %d", rb.ReconnectCount())
	}
	if got, _ := reconnectedTopic.Load().(string); got != TopicClusterControl {
		t.Fatalf("OnReconnect 回调未收到 cluster:control，实际 %q", got)
	}
}

func TestS62CancelledSubscribeImmediateCloseAndShortTTLRenewal(t *testing.T) {
	b := NewMemoryBus()
	defer b.Close()

	// 1. 已取消 ctx 调用 Subscribe 必须立即返回已关闭通道且不在订阅表留下瞬态条目。
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	ch, stop := b.Subscribe(cctx, "instant.cancelled")
	defer stop()
	select {
	case _, ok := <-ch:
		if ok {
			t.Fatal("已取消上下文订阅应立即返回已关闭通道")
		}
	default:
		t.Fatal("已取消上下文订阅通道未立即关闭")
	}

	// 2. 短租期 45ms（原 50ms 硬钳位下必然提前失锁）应可稳定自动续租不提前失锁。
	lease, ok, err := b.TryLockLease(context.Background(), "short-ttl-s62", 45*time.Millisecond, time.Second)
	if err != nil || !ok {
		t.Fatalf("申请 45ms 短租锁失败: ok=%v err=%v", ok, err)
	}
	defer lease.Release()
	select {
	case <-lease.Lost():
		t.Fatal("45ms 短租锁在续租保护期内意外提前失锁（续租下限硬钳 50ms 缺陷）")
	case <-time.After(110 * time.Millisecond):
	}
}
