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
	totalCap := channelBufSizeForTopic("control")
	var wg sync.WaitGroup
	for range 2 * totalCap {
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
	if b.DiscardedEvents() != uint64(totalCap+1) {
		t.Fatalf("淘汰数量错误：got=%d want=%d", b.DiscardedEvents(), totalCap+1)
	}
	var last Event
	for range totalCap {
		last = <-ch
	}
	if string(last.Payload) != "末条" {
		t.Fatalf("最新事件丢失：last=%q", string(last.Payload))
	}
}
