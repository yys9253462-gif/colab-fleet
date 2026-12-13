package bus

import (
	"strings"
	"testing"
	"time"
)

func TestAuditRenewalOwnership(t *testing.T) {
	b := NewMemoryBus()
	done, ok, err := b.TryLockRenewing(t.Context(), "task", time.Millisecond, 0)
	if err != nil || !ok {
		t.Fatal("无法测试锁")
	}
	defer done()
	b.lockMu.Lock()
	before := b.locks["task"].expiresAt
	b.lockMu.Unlock()
	time.Sleep(150 * time.Millisecond)
	b.lockMu.Lock()
	defer b.lockMu.Unlock()
	if b.locks["task"].expiresAt.After(before) {
		t.Fatal("已经过期的锁被重新续租")
	}
}
func TestAuditUnixSocketMask(t *testing.T) {
	if got := MaskRedisURL("unix:///run/example.sock"); !strings.HasPrefix(got, "unix://") {
		t.Errorf("合法套接字被误判：%s", got)
	}
}
