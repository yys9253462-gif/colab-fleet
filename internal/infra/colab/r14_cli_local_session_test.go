// 本文件验证：多区域并发时同一 CLI 环境的锁被其他探测路占用，分配成功的那一路仍能立即确认并返回已抢到的卡。
package colab

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"
)

func TestR14WonAllocationConfirmedFromLocalStateWhileLockBusy(t *testing.T) {
	p := fixtureCLIProfile(t)
	// 模拟其他探测路正长时间持有同一环境的操作锁（旧逻辑会在 20 秒内等不到锁而判为"无法确认"）。
	unlock, err := p.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()

	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, addr)
	}
	started := time.Now()
	sess, err := p.AllocateViaProxy(context.Background(), "won-local", "G4", false, dial)
	if err != nil {
		t.Fatalf("分配成功的探测路应直接确认，实际错误: %v", err)
	}
	if sess.Endpoint != "gpu-g4-s-fixture-won" || sess.Accelerator != "G4" || sess.Name != "won-local" {
		t.Fatalf("会话信息异常: %+v", sess)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatalf("不应排队等待其他探测路释放锁，耗时 %s", time.Since(started))
	}
}

func TestR14DefiniteRejectionSkipsLockedReconcile(t *testing.T) {
	p := fixtureCLIProfile(t)
	unlock, err := p.lock(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Second}).DialContext(ctx, network, addr)
	}
	started := time.Now()
	_, err = p.AllocateViaProxy(context.Background(), "capacity", "G4", false, dial)
	if !errors.Is(err, ErrNoCapacity) {
		t.Fatalf("503 应直接返回无库存，实际: %v", err)
	}
	if time.Since(started) > 10*time.Second {
		t.Fatalf("确定性拒绝不应排队远程核对，耗时 %s", time.Since(started))
	}
}
