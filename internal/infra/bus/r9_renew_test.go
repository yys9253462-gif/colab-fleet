// 本文件验证自动续租锁在持有期间不过期、释放后可再获取，以及达到最长持有上限后停止续租。
package bus

import (
	"context"
	"testing"
	"time"
)

func TestR9MemoryLockRenewsWhileHeld(t *testing.T) {
	b := NewMemoryBus()
	ctx := context.Background()
	release, ok, err := TryLockRenewing(ctx, b, "r9:job", 120*time.Millisecond, time.Minute)
	if err != nil || !ok {
		t.Fatalf("首次加锁失败: ok=%v err=%v", ok, err)
	}
	time.Sleep(450 * time.Millisecond)
	if _, again, _ := b.TryLock(ctx, "r9:job", time.Second); again {
		t.Fatal("持有期间锁已过期被他人获取，续租未生效")
	}
	release()
	rel2, again, _ := b.TryLock(ctx, "r9:job", time.Second)
	if !again {
		t.Fatal("释放后应可再次获取")
	}
	rel2()
}

func TestR9MemoryLockStopsRenewingAfterMaxHold(t *testing.T) {
	b := NewMemoryBus()
	ctx := context.Background()
	release, ok, _ := TryLockRenewing(ctx, b, "r9:stuck", 100*time.Millisecond, 150*time.Millisecond)
	if !ok {
		t.Fatal("加锁失败")
	}
	defer release()
	time.Sleep(500 * time.Millisecond)
	rel2, again, _ := b.TryLock(ctx, "r9:stuck", time.Second)
	if !again {
		t.Fatal("超过最长持有上限后锁应自然过期，防止卡死持有者永久占锁")
	}
	rel2()
}
