package mcp

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestS65_P2_070_A28_03_ListNodesAppliesActiveDeploymentVRAMOverlay(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s65_mcp.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败：%v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	svc := NewService(store, WithDefaultMode(core.ModeSimulation))
	now := core.UTCNowISO()

	// 写入两台在线 24GB 显卡节点：
	// 1) node-unobs：尚未完成首次遥测观测（vram_used_observed=0, vram_used_gb=0），其上有 1 个 16GB 活跃部署；
	// 2) node-obs：已完成遥测观测（vram_used_observed=1, vram_used_gb=0），其上有 1 个 16GB 活跃部署，应原样保留观测零值。
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb, vram_used_observed,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES
			('node-unobs', '未观测卡', '', 'colab', 'L4-24GB', 24, 0, 0, 100, 10, 0, 0.5, 'running', 'https://a.invalid', 'simulation', 0, ?, ?, ?),
			('node-obs', '已观测卡', '', 'colab', 'L4-24GB', 24, 0, 1, 100, 10, 0, 0.5, 'running', 'https://b.invalid', 'simulation', 0, ?, ?, ?)`,
		now, now, now, now, now, now)
	if err != nil {
		t.Fatalf("写入测试节点失败：%v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, estimated_vram_gb, estimated_disk_gb, workflow_json, builtin, created_at, updated_at)
		VALUES ('rec-s65-vram', '测试大模型', 'llm', '', 16.0, 20.0, '{}', 0, ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("写入测试配方失败：%v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, gateway_protocol, params_json, logs_json, mode, created_at)
		VALUES
			('dep-unobs', 'rec-s65-vram', '测试大模型', 'node-unobs', '未观测卡', 'running', 'openai-chat', '{}', '[]', 'simulation', ?),
			('dep-obs', 'rec-s65-vram', '测试大模型', 'node-obs', '已观测卡', 'running', 'openai-chat', '{}', '[]', 'simulation', ?)`,
		now, now)
	if err != nil {
		t.Fatalf("写入测试部署失败：%v", err)
	}

	overview, err := svc.toolPoolOverview(ctx)
	if err != nil {
		t.Fatalf("调用 pool_overview 失败：%v", err)
	}
	nodesOut, err := svc.toolListNodes(ctx, map[string]any{})
	if err != nil {
		t.Fatalf("调用 list_nodes 失败：%v", err)
	}
	items, _ := nodesOut["items"].([]map[string]any)
	var unobsUsed, obsUsed float64
	var gotUnobs, gotObs bool
	for _, it := range items {
		switch it["id"] {
		case "node-unobs":
			unobsUsed, _ = it["vram_used_gb"].(float64)
			gotUnobs = true
		case "node-obs":
			obsUsed, _ = it["vram_used_gb"].(float64)
			gotObs = true
		}
	}
	if !gotUnobs || !gotObs {
		t.Fatalf("list_nodes 返回缺少目标节点：items=%+v", items)
	}
	if unobsUsed != 16.0 {
		t.Fatalf("未观测活跃节点应与 pool_overview 一致叠加 16.0GB 活跃部署显存估算，实际 list_nodes=%v (overview used_vram_gb=%v)", unobsUsed, overview["used_vram_gb"])
	}
	if obsUsed != 0.0 {
		t.Fatalf("已观测零值节点应保留真实观测 0.0GB，实际=%v", obsUsed)
	}
}

func TestS65_P2_072_A28_05_ExecCodeEnforcesUTF8ByteLimit(t *testing.T) {
	// 50,000 个中文字符仅占 50,000 runes（远小于 131,072 字符），但 UTF-8 编码占 150,000 字节（> 128 KiB）。
	overBytesCN := strings.Repeat("测", 50000)
	if err := validateToolArguments("exec_code", map[string]any{
		"node_id": "node-1",
		"code":    overBytesCN,
	}); err == nil {
		t.Fatalf("exec_code.code 传入 %d UTF-8 字节（超出 128 KiB 上限）应被前置校验拒绝，实际放行", len(overBytesCN))
	}

	// 128 KiB 以内的合法中文代码（40,000 个中文字符 = 120,000 字节 <= 131,072 字节）应正常放行。
	withinBytesCN := strings.Repeat("测", 40000)
	if err := validateToolArguments("exec_code", map[string]any{
		"node_id": "node-1",
		"code":    withinBytesCN,
	}); err != nil {
		t.Fatalf("exec_code.code 传入 %d UTF-8 字节（未超 128 KiB 上限）应正常放行，实际报错：%v", len(withinBytesCN), err)
	}
}
