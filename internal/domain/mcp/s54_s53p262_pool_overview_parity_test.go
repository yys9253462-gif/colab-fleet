package mcp_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS54S53P262PoolOverviewExcludesRetainedStoppedAndOverlaysVRAM 验证 S53-P2-62：
// MCP pool_overview 必须与显卡池 PoolStats 保持完全一致口径：
// 1. 排除 72 小时对账留痕的已确认停机云卡（source_type='colab', status='stopped', verified_stopped=1）不计入 total_nodes，并单独输出 retained_stopped_nodes；
// 2. 保留自有 SSH 停机节点与未确认停机云卡在 total_nodes 内；
// 3. 对尚未完成首次显存观测（vram_used_observed=FALSE, vram_used_gb=0）且承载活跃部署的运行/温备卡叠加活跃部署显存估算（上限 92%）；
// 4. 对已完成显存观测的运行卡（含观测为 0）保持实测值不覆写。
func TestS54S53P262PoolOverviewExcludesRetainedStoppedAndOverlaysVRAM(t *testing.T) {
	store, router, _, mcpKey, _ := setupMCPTest(t)
	ctx := t.Context()
	now := core.UTCNowISO()

	// 清空默认夹具节点与部署，构造精确对照矩阵。
	for _, stmt := range []string{
		`DELETE FROM recipe_deployments`,
		`DELETE FROM pool_nodes`,
	} {
		if _, err := store.SQL.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	// 插入测试配方（estimated_vram_gb = 22.0 与 30.0 触发 92% 上限校验）。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, estimated_vram_gb, model_repo, created_at, updated_at)
		VALUES
		  ('rec-s54-22g', '测试22G配方', 'llm', '测试配方22G', 22.0, 'org/m22', ?, ?),
		  ('rec-s54-30g', '测试30G配方', 'llm', '测试配方30G', 30.0, 'org/m30', ?, ?)
	`, now, now, now, now); err != nil {
		t.Fatal(err)
	}

	// 节点矩阵（均为 live 模式）：
	// 1. n-obs-run: 已观测运行卡，total=40, used=12.0, observed=1（保留 12.0，不叠加）
	// 2. n-unobs-run: 未观测运行卡，total=40, used=0, observed=0，挂 rec-s54-22g -> 估算叠加 22.0
	// 3. n-unobs-cap: 未观测温备卡，total=24, used=0, observed=0，挂 rec-s54-30g -> 24*0.92=22.1 封顶
	// 4. n-obs-zero: 已观测运行卡且观测值就是 0，total=16, used=0, observed=1，挂 rec-s54-22g -> 保留实测 0，不覆写
	// 5. n-retained-1: 72 小时对账留痕的已确认停机云卡（colab + stopped + verified_stopped=1）-> 不计入 total_nodes，计入 retained_stopped_nodes=1
	// 6. n-ssh-stop: 自有 SSH 停机节点（ssh + stopped + verified_stopped=1）-> 仍计入 total_nodes
	// 7. n-unverified-stop: 未确认停机云卡（colab + stopped + verified_stopped=0）-> 仍计入 total_nodes
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb, vram_used_observed,
			cu_per_hour, status, verified_stopped, lock_holder, mode, last_heartbeat_at, created_at, updated_at
		) VALUES
		  ('n-obs-run',         '已观测卡',   'colab', 'acc-1', 'A100-40GB', 40, 12.0, 1, 5.4, 'running', 0, '',     'live', ?, ?, ?),
		  ('n-unobs-run',       '未观测卡',   'colab', 'acc-1', 'A100-40GB', 40,  0.0, 0, 5.4, 'running', 0, 'lockA','live', ?, ?, ?),
		  ('n-unobs-cap',       '温备封顶卡', 'colab', 'acc-1', 'L4-24GB',   24,  0.0, 0, 1.9, 'warm',    0, '',     'live', ?, ?, ?),
		  ('n-obs-zero',        '观测零值卡', 'colab', 'acc-1', 'T4-16GB',   16,  0.0, 1, 1.2, 'running', 0, '',     'live', ?, ?, ?),
		  ('n-retained-1',      '留痕停机卡', 'colab', 'acc-1', 'T4-16GB',   16,  0.0, 0, 1.2, 'stopped', 1, 'oldLk','live', ?, ?, ?),
		  ('n-ssh-stop',        '自有停机卡', 'ssh',   NULL,    'RTX-4090',  24,  0.0, 0, 0.0, 'stopped', 1, '',     'live', ?, ?, ?),
		  ('n-unverified-stop', '未核实停卡', 'colab', 'acc-1', 'T4-16GB',   16,  0.0, 0, 1.2, 'stopped', 0, '',     'live', ?, ?, ?)
	`,
		now, now, now,
		now, now, now,
		now, now, now,
		now, now, now,
		now, now, now,
		now, now, now,
		now, now, now,
	); err != nil {
		t.Fatal(err)
	}

	// 活跃部署（running / deploying 均属活跃部署；stopped 不计入）。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (
			id, recipe_id, recipe_name, node_id, model_name, gateway_protocol, status, mode, created_at
		) VALUES
		  ('dep-1', 'rec-s54-22g', '测试22G配方', 'n-unobs-run', 'm22',    'openai-chat', 'running',   'live', ?),
		  ('dep-2', 'rec-s54-30g', '测试30G配方', 'n-unobs-cap', 'm30',    'openai-chat', 'deploying', 'live', ?),
		  ('dep-3', 'rec-s54-22g', '测试22G配方', 'n-obs-zero',  'm22-z',  'openai-chat', 'running',   'live', ?),
		  ('dep-4', 'rec-s54-22g', '测试22G配方', 'n-obs-run',   'm22-st', 'openai-chat', 'stopped',   'live', ?)
	`, now, now, now, now); err != nil {
		t.Fatal(err)
	}

	// 对照显卡池服务真实统计口径 PoolStats。
	poolSvc := pool.NewService(store, nil, nil, nil, core.ModeLive, nil)
	_, poolStats, err := poolSvc.ListNodes(ctx, "", "")
	if err != nil {
		t.Fatalf("pool.ListNodes 失败: %v", err)
	}
	// 期望：total_nodes=6, retained_stopped_nodes=1, used_vram=12.0+22.0+22.1+0.0=56.1
	if poolStats.TotalNodes != 6 || poolStats.RetainedStoppedNodes != 1 || poolStats.UsedVRAMGB != 56.1 {
		t.Fatalf("显卡池基准 PoolStats 异常: %+v", poolStats)
	}

	// 调用 MCP pool_overview 并逐项与 PoolStats 对齐核验。
	rec := postRPC(router, mcpKey, `{"jsonrpc":"2.0","id":62,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("pool_overview HTTP=%d body=%s", rec.Code, rec.Body.String())
	}
	var resp struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil || resp.Result.IsError {
		t.Fatalf("pool_overview 解析失败或返回错误: err=%v body=%s", err, rec.Body.String())
	}
	sc := resp.Result.StructuredContent
	if got := sc["total_nodes"]; got != float64(poolStats.TotalNodes) {
		t.Fatalf("pool_overview total_nodes 应排除已确认停机留痕云卡（期望 %d），实际 %v", poolStats.TotalNodes, got)
	}
	if got := sc["retained_stopped_nodes"]; got != float64(poolStats.RetainedStoppedNodes) {
		t.Fatalf("pool_overview retained_stopped_nodes 期望 %d，实际 %v", poolStats.RetainedStoppedNodes, got)
	}
	if got := sc["vram_used_gb"]; got != poolStats.UsedVRAMGB {
		t.Fatalf("pool_overview vram_used_gb 应叠加未观测活跃部署显存估算（期望 %.1f），实际 %v", poolStats.UsedVRAMGB, got)
	}
	if got := sc["locked_nodes"]; got != float64(1) {
		t.Fatalf("已确认停机留痕云卡的旧锁不应计入 locked_nodes（期望 1），实际 %v", got)
	}

	// 双库方言兼容核查：验证查询语句不含 SQLite 专有写法。
	for _, q := range []string{
		`SELECT d.node_id, COUNT(1), COALESCE(SUM(COALESCE(r.estimated_vram_gb, 4.0)), 0.0) FROM recipe_deployments d LEFT JOIN recipes r ON r.id = d.recipe_id WHERE d.mode = ? AND d.status IN (` + core.ActiveDeploymentStatusSQLIn + `) GROUP BY d.node_id`,
		`SELECT id, COALESCE(source_type, 'colab'), status, COALESCE(verified_stopped, 0), vram_total_gb, vram_used_gb, vram_used_observed, COALESCE(lock_holder, '') FROM pool_nodes WHERE mode = ?`,
	} {
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, q); err != nil {
			t.Fatalf("pool_overview SQL 未通过 PostgreSQL 方言守卫: %v", err)
		}
	}
}
