// 本文件验证第 1 轮算力池受控并发保活：6 台到期节点并发执行，并发峰值严格处于 2..4 之间且显著快于串行。
package pool

import (
	"context"
	"fmt"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type concurrentPingOperator struct {
	delay     time.Duration
	inFlight  atomic.Int32
	peak      atomic.Int32
	totalPing atomic.Int32
}

func (o *concurrentPingOperator) ReleaseRuntime(context.Context, ReleaseRuntimeRequest) (bool, error) {
	return true, nil
}

func (o *concurrentPingOperator) PingKeepAlive(ctx context.Context, _ KeepAliveRequest) (KeepAliveResult, error) {
	cur := o.inFlight.Add(1)
	for {
		prev := o.peak.Load()
		if cur <= prev || o.peak.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer o.inFlight.Add(-1)
	o.totalPing.Add(1)

	select {
	case <-time.After(o.delay):
	case <-ctx.Done():
		return KeepAliveResult{}, ctx.Err()
	}
	return KeepAliveResult{Alive: true}, nil
}

func (o *concurrentPingOperator) ScanRemoteAssignments(context.Context, string) ([]RemoteAssignment, error) {
	return nil, nil
}

func TestR1KeepAliveRunsWithBoundedConcurrency4(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "pool_conc_ka.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	evBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = evBus.Close() })

	op := &concurrentPingOperator{delay: 80 * time.Millisecond}
	svc := NewService(store, core.NewVaultWithSecret(tmp, "FAKE-CONC-KA-KEY-TEST-ONLY"), evBus, evBus, core.ModeLive, op)

	oldTime := time.Now().UTC().Add(-15 * time.Minute).Format("2006-01-02T15:04:05Z")
	for i := 1; i <= 6; i++ {
		_, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'ssh', 'RTX-4090-24GB', 24, 'running', 1, 60, ?, 'live', ?, ?, ?)`,
			fmt.Sprintf("node-ka-%d", i), fmt.Sprintf("并发保活机-%d", i), oldTime, oldTime, oldTime, oldTime,
		)
		if err != nil {
			t.Fatalf("造并发保活测试节点失败: %v", err)
		}
	}

	start := time.Now()
	processed, err := svc.RunKeepAliveTick(ctx)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatalf("RunKeepAliveTick 失败: %v", err)
	}
	if processed != 6 || op.totalPing.Load() != 6 {
		t.Fatalf("应完成 6 台节点保活，实际 processed=%d ping=%d", processed, op.totalPing.Load())
	}
	peak := op.peak.Load()
	if peak < 2 || peak > keepAliveMaxConcurrency {
		t.Fatalf("并发保活峰值异常，期望 2..%d 实际 %d（耗时 %v）", keepAliveMaxConcurrency, peak, elapsed)
	}
	// 串行 6*80ms=480ms，并发度 4 应仅需约 160ms（留充足余量 <380ms 防偶发抖动）。
	if elapsed >= 380*time.Millisecond {
		t.Fatalf("多卡保活未体现并发加速: 耗时 %v（串行基准 480ms）", elapsed)
	}
}
