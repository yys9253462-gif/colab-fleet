package bus

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestR33ZeroBusConcurrentFirstUse(t *testing.T) {
	var b MemoryBus
	defer b.Close()
	var wg sync.WaitGroup
	for i := range 32 {
		wg.Go(func() {
			_ = b.Ping(t.Context())
			l, ok, e := b.TryLockLease(t.Context(), fmt.Sprint(i), time.Second, 2*time.Second)
			if e != nil || !ok {
				t.Error("初次租约错误")
				return
			}
			l.Release()
		})
	}
	wg.Wait()
}

func TestR33FullChannelKeepsNewest(t *testing.T) {
	b := NewMemoryBus()
	defer b.Close()
	ch, stop := b.Subscribe(t.Context(), "control")
	defer stop()
	var wg sync.WaitGroup
	for range 2 * cap(ch) {
		wg.Go(func() {
			if err := b.Publish(t.Context(), "control", nil); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if err := b.Publish(t.Context(), "control", []byte("末条")); err != nil {
		t.Fatal(err)
	}
	if len(ch) != cap(ch) || b.DiscardedEvents() != uint64(cap(ch)+1) {
		t.Fatal("队列长度或淘汰数量错误")
	}
	var last Event
	for range cap(ch) {
		last = <-ch
	}
	if string(last.Payload) != "末条" {
		t.Fatal("最新事件丢失")
	}
}
