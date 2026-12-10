// 本文件验证第 2 轮算力池总览显存/负载与在线模型口径一致补全，以及 markKeepAliveFailed 失败退避机制。
package pool

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type failingKeepAliveOperator struct {
	calls atomic.Int32
}

func (f *failingKeepAliveOperator) ReleaseRuntime(context.Context, ReleaseRuntimeRequest) (bool, error) {
	return true, nil
}
func (f *failingKeepAliveOperator) PingKeepAlive(context.Context, KeepAliveRequest) (KeepAliveResult, error) {
	f.calls.Add(1)
	return KeepAliveResult{}, errors.New("模拟远端心跳临时超时")
}
func (f *failingKeepAliveOperator) ScanRemoteAssignments(context.Context, string) ([]RemoteAssignment, error) {
	return nil, nil
}

func TestR2DeploymentTelemetryOverlayAndKeepAliveFailureBackoff(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "pool_r2.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	evBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = evBus.Close() })

	failOp := &failingKeepAliveOperator{}
	svc := NewService(store, core.NewVaultWithSecret(tmp, "FAKE-POOL-R2-KEY-TEST-ONLY"), evBus, evBus, core.ModeSimulation, failOp)

	nowISO := core.UTCNowISO()
	oldISO := time.Now().UTC().Add(-20 * time.Minute).Format("2006-01-02T15:04:05Z")

	// 1. 造 2 台在线卡：node-est 库内显存/负载为 0 但挂了 1 个 18GB 活跃部署；node-real 已有真实显存 42.5GB。
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, gpu_util_percent, status, keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, mode, last_heartbeat_at, created_at, updated_at) VALUES
		('node-est', '演练待补卡', 'colab', 'G4-Blackwell-96GB', 96.0, 0.0, 0.0, 'running', 1, 120, ?, 'simulation', ?, ?, ?),
		('node-real', '已有遥测卡', 'colab', 'G4-Blackwell-96GB', 96.0, 42.5, 58.0, 'running', 0, 300, ?, 'simulation', ?, ?, ?)`,
		oldISO, oldISO, oldISO, oldISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试节点失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, estimated_vram_gb, estimated_disk_gb, created_at, updated_at)
		VALUES ('rec-18g', '测试18G模型', 'llm', '用于第2轮显存回填验证的测试配方', 18.0, 30.0, ?, ?)`, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试配方失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, logs_json, mode, created_at) VALUES
		('dep-est-1', 'rec-18g', '测试18G模型', 'node-est', '演练待补卡', 'running', '[]', 'simulation', ?),
		('dep-real-1', 'rec-18g', '测试18G模型', 'node-real', '已有遥测卡', 'running', '[]', 'simulation', ?)`,
		nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入活跃部署失败: %v", err)
	}

	nodes, stats, err := svc.ListNodes(ctx, "", "")
	if err != nil || len(nodes) != 2 {
		t.Fatalf("ListNodes 失败: nodes=%+v err=%v", nodes, err)
	}
	byID := map[string]NodeOut{}
	for _, n := range nodes {
		byID[n.ID] = n
	}
	// node-est 应自动补齐 18.0GB 显存与非零活跃负载，不再显示 0% 与线上模型自相矛盾。
	if byID["node-est"].VRAMUsedGB != 18.0 || byID["node-est"].GPUUtilPercent <= 0 || byID["node-est"].VRAMPercent <= 0 {
		t.Fatalf("node-est 未按活跃部署补齐显存与负载: %+v", byID["node-est"])
	}
	// node-real 已有真实遥测 42.5GB / 58.0%，绝不可被估算覆盖！
	if byID["node-real"].VRAMUsedGB != 42.5 || byID["node-real"].GPUUtilPercent != 58.0 {
		t.Fatalf("已有真实遥测的节点被错误覆盖: %+v", byID["node-real"])
	}
	// 汇总 stats.UsedVRAMGB 应精确等于 18.0 + 42.5 = 60.5 GB。
	if stats.UsedVRAMGB != 60.5 {
		t.Fatalf("汇总总显存占用异常，预期 60.5 实际 %.2f", stats.UsedVRAMGB)
	}

	// 2. 验证 markKeepAliveFailed 失败退避：第 1 次保活失败后立刻再跑 Tick 应自动退避跳过（不重复狂打）。
	p1, err := svc.RunKeepAliveTick(ctx)
	if err != nil || p1 != 1 || failOp.calls.Load() != 1 {
		t.Fatalf("首次失败保活执行异常: p1=%d calls=%d err=%v", p1, failOp.calls.Load(), err)
	}
	p2, err := svc.RunKeepAliveTick(ctx)
	if err != nil || p2 != 0 || failOp.calls.Load() != 1 {
		t.Fatalf("失败退避期内不应重复探活，实际 p2=%d calls=%d err=%v", p2, failOp.calls.Load(), err)
	}
}
