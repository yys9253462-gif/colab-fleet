// 本文件验证第 7 轮 MemoryBus.TryLock 令牌防误释、过期锁键惰性回收、双总线 Ping 健康验活与 cluster:control 集群控制频道。
package bus

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestMemoryBusTryLockTokenGuardAndExpiredKeyReclaim(t *testing.T) {
	ctx := context.Background()
	b := NewMemoryBus()
	defer b.Close()

	if _, _, err := b.TryLock(ctx, "   ", time.Second); err == nil {
		t.Fatal("空锁键应返回明确错误")
	}
	if _, _, err := b.TryLock(ctx, "k", 0); err == nil {
		t.Fatal("非正 TTL 应返回明确错误")
	}

	// 1. 令牌防误释实测：A 持短租锁 -> 过期后被 B 续拿 -> A 迟到调用 releaseA() 绝不可误删 B 的锁！
	releaseA, okA, err := b.TryLock(ctx, "worker:reconcile", 55*time.Millisecond)
	if err != nil || !okA {
		t.Fatalf("协程 A 加锁失败: ok=%v err=%v", okA, err)
	}
	time.Sleep(85 * time.Millisecond)

	releaseB, okB, err := b.TryLock(ctx, "worker:reconcile", 5*time.Second)
	if err != nil || !okB {
		t.Fatalf("锁过期后协程 B 应成功获取锁: ok=%v err=%v", okB, err)
	}
	releaseA() // 迟到释放：令牌不匹配，严禁删掉 B 的锁！

	if _, okC, err := b.TryLock(ctx, "worker:reconcile", 5*time.Second); err != nil || okC {
		t.Fatalf("安全断言失败：过期协程 A 的 releaseA() 误删了协程 B 的有效锁！(okC=%v err=%v)", okC, err)
	}
	releaseB()

	relC, okC2, err := b.TryLock(ctx, "worker:reconcile", time.Second)
	if err != nil || !okC2 {
		t.Fatalf("B 正常释放后 C 应能重新拿锁: ok=%v err=%v", okC2, err)
	}
	relC()

	// 2. 过期锁键惰性回收实测：动态生成 20 个短租键且不主动 release，过期后再申请 1 个新键，锁表仅剩 1 条！
	for i := 0; i < 20; i++ {
		_, ok, lockErr := b.TryLock(ctx, "ephemeral:key:"+string(rune('a'+i)), 30*time.Millisecond)
		if lockErr != nil || !ok {
			t.Fatalf("申请临时锁 %d 失败: ok=%v err=%v", i, ok, lockErr)
		}
	}
	time.Sleep(55 * time.Millisecond)
	relFresh, okFresh, err := b.TryLock(ctx, "ephemeral:fresh", 2*time.Second)
	if err != nil || !okFresh {
		t.Fatalf("申请新锁失败: ok=%v err=%v", okFresh, err)
	}
	defer relFresh()
	if got := b.ActiveLockCountForTest(); got != 1 {
		t.Fatalf("过期动态锁键未惰性回收，存在内存慢漏: got=%d want=1", got)
	}
}

func TestBusPingAndRedisOutageDetection(t *testing.T) {
	ctx := context.Background()

	mem := NewMemoryBus()
	defer mem.Close()
	if err := mem.Ping(ctx); err != nil {
		t.Fatalf("MemoryBus.Ping 应恒返回 nil，实际: %v", err)
	}

	srv := startMiniRedis(t)
	rawBus, err := NewBusFromURL(ctx, "redis://"+srv.Addr()+"/0")
	if err != nil {
		t.Fatalf("创建 RedisBus 失败: %v", err)
	}
	defer rawBus.Close()

	if err := rawBus.Ping(ctx); err != nil {
		t.Fatalf("Redis 正常在线时 Ping 应成功: %v", err)
	}

	// 模拟 Redis 服务宕机失联，Ping 必须诚实报错供 /api/ready 返 503。
	srv.Close()
	pingCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	if err := rawBus.Ping(pingCtx); err == nil {
		t.Fatal("Redis 失联后 Ping 必须返回非空错误")
	}

	// 关闭总线后 Ping 也应报错。
	_ = rawBus.Close()
	if err := rawBus.Ping(ctx); err == nil || !strings.Contains(err.Error(), "已关闭") {
		t.Fatalf("已关闭的 RedisBus.Ping 应返回关闭提示，实际: %v", err)
	}
}

func TestClusterControlPublishAndParse(t *testing.T) {
	ctx := context.Background()
	b := NewMemoryBus()
	defer b.Close()

	if err := PublishClusterControl(ctx, nil, "inst-a", ControlInvalidateGatewayConfig, ""); err != nil {
		t.Fatalf("空总线发布控制广播应安全降级: %v", err)
	}
	if err := PublishClusterControl(ctx, b, "inst-a", "   ", ""); err == nil {
		t.Fatal("空动作名应返回错误")
	}
	if _, err := ParseClusterControl([]byte(`{"origin_id":"a"}`)); err == nil {
		t.Fatal("缺少 action 字段的控制广播应被拒绝")
	}

	ch, unsub := b.Subscribe(ctx, TopicClusterControl)
	defer unsub()

	if err := PublishClusterControl(ctx, b, "inst-a", ControlResetGatewayCircuit, "node-42"); err != nil {
		t.Fatalf("发布集群控制广播失败: %v", err)
	}
	select {
	case ev := <-ch:
		msg, err := ParseClusterControl(ev.Payload)
		if err != nil {
			t.Fatalf("解析控制广播失败: %v", err)
		}
		if msg.OriginID != "inst-a" || msg.Action != ControlResetGatewayCircuit || msg.Target != "node-42" || msg.SentAt == "" {
			t.Fatalf("解析出的控制广播字段不符: %+v", msg)
		}
	case <-time.After(time.Second):
		t.Fatal("超时未收到 cluster:control 广播")
	}
}
