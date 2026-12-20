package recipes

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS55X202WatcherUsesModeStatusIndexAndSortsTop20InMemory 验证 X2-02（兼容 0047 四态覆盖索引升级）：
//  1. 在包含全部迁移索引及 2,000 条已停止历史部署（0 条启动中）的 SQLite 库中，
//     startingDeploymentsQuerySQL 必须精准命中 0047 零回表覆盖索引 idx_recipe_deployments_starting_cover，
//     绝不退化走 0044 的 idx_deployments_mode_created_id(mode, created_at DESC, id DESC) 回表全扫，且无临时排序树；
//  2. 当存在超过 20 条启动态部署时，ProbeStartingDeploymentsOnce 在 Go 内存严格按
//     最久未探测优先（同序按 created_at DESC, id DESC）排序并全量探测，取消 20 条硬截断彻底消除尾部饿死。
func TestS55X202WatcherUsesModeStatusIndexAndSortsTop20InMemory(t *testing.T) {
	ctx := t.Context()

	t.Run("2000条已停止历史行常态下EXPLAIN命中mode_status索引且不回表全扫0044索引", func(t *testing.T) {
		_, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-x202-hist", "历史卡", "G4-Blackwell-96GB", 96, 200, "live", now)

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatalf("开启批量写入事务失败: %v", err)
		}
		stmt, err := tx.PrepareContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, params_json,
	model_name, gateway_protocol, mode, created_at
) VALUES (?, 'model-minimax-h3', 'MiniMax-H3', 'node-x202-hist', '历史卡', 'stopped', '{"port":8200}', 'MiniMaxAI/MiniMax-H3', 'openai-video', 'live', ?)`)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("准备写入语句失败: %v", err)
		}
		base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		for i := 0; i < 2000; i++ {
			id := fmt.Sprintf("dep-hist-%04d", i)
			ts := base.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
			if _, err := stmt.ExecContext(ctx, id, ts); err != nil {
				_ = stmt.Close()
				_ = tx.Rollback()
				t.Fatalf("写入第 %d 条历史部署失败: %v", i, err)
			}
		}
		_ = stmt.Close()
		if err := tx.Commit(); err != nil {
			t.Fatalf("提交历史部署失败: %v", err)
		}
		if _, err := store.SQL.ExecContext(ctx, `ANALYZE recipe_deployments`); err != nil {
			t.Fatalf("执行 ANALYZE 失败: %v", err)
		}

		rows, err := store.Reader().QueryContext(ctx, "EXPLAIN QUERY PLAN "+startingDeploymentsQuerySQL, "live")
		if err != nil {
			t.Fatalf("执行 EXPLAIN QUERY PLAN 失败: %v", err)
		}
		defer rows.Close()
		var lines []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				t.Fatalf("读取查询计划失败: %v", err)
			}
			lines = append(lines, detail)
		}
		plan := strings.Join(lines, " | ")
		upperPlan := strings.ToUpper(plan)
		t.Logf("2000 条已停止历史行下巡检查询计划: %s", plan)

		if !strings.Contains(upperPlan, "USING COVERING INDEX") || !strings.Contains(upperPlan, "IDX_RECIPE_DEPLOYMENTS_STARTING_COVER") {
			t.Errorf("启动巡检 SQL 应命中 0047 四态零回表覆盖索引 idx_recipe_deployments_starting_cover，实际查询计划: %s", plan)
		}
		if strings.Contains(upperPlan, "IDX_DEPLOYMENTS_MODE_CREATED_ID") {
			t.Errorf("启动巡检 SQL 不得退化选用 0044 复合索引回表全扫历史行，实际查询计划: %s", plan)
		}
		if strings.Contains(upperPlan, "USE TEMP B-TREE") {
			t.Errorf("启动巡检 SQL 不得产生临时排序树，实际查询计划: %s", plan)
		}
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, startingDeploymentsQuerySQL); err != nil {
			t.Errorf("启动巡检 SQL 未通过 PostgreSQL 方言兼容检查: %v", err)
		}
	})

	t.Run("超过20条启动态部署时在Go内存按created_at倒序id倒序精准截断前20条", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-x202-sort", "排序卡", "G4-Blackwell-96GB", 96, 200, "live", now)

		type depSpec struct {
			id        string
			status    string
			mode      string
			port      int
			createdAt string
		}
		// 刻意乱序插入 25 条启动态部署（含同 created_at 不同 id 平手排序验证），加 2 条干扰行（stopped 与 simulation）
		specs := make([]depSpec, 0, 27)
		base := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
		statuses := []string{"starting", "loading", "downloading"}
		// 前 22 条时间戳互异（乱序构造），后 3 条共享最新时间戳测 id DESC 决胜
		for i := 0; i < 22; i++ {
			offset := (i * 7) % 22 // 伪乱序
			specs = append(specs, depSpec{
				id:        fmt.Sprintf("dep-x202-%02d", offset),
				status:    statuses[i%len(statuses)],
				mode:      "live",
				port:      8300 + offset,
				createdAt: base.Add(time.Duration(offset) * time.Minute).Format(time.RFC3339),
			})
		}
		tieTS := base.Add(30 * time.Minute).Format(time.RFC3339)
		for idx, suffix := range []string{"dep-x202-tie-b", "dep-x202-tie-a", "dep-x202-tie-c"} {
			specs = append(specs, depSpec{
				id:        suffix,
				status:    statuses[idx],
				mode:      "live",
				port:      8400 + idx,
				createdAt: tieTS,
			})
		}
		// 干扰行：已停止 + 演练模式（绝不能进入探测列表）
		specs = append(specs,
			depSpec{id: "dep-x202-stopped", status: "stopped", mode: "live", port: 8498, createdAt: base.Add(60 * time.Minute).Format(time.RFC3339)},
			depSpec{id: "dep-x202-sim", status: "starting", mode: "simulation", port: 8499, createdAt: base.Add(60 * time.Minute).Format(time.RFC3339)},
		)

		portToID := make(map[int]string, len(specs))
		for _, sp := range specs {
			portToID[sp.port] = sp.id
			if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, params_json,
	model_name, gateway_protocol, mode, created_at
) VALUES (?, 'model-minimax-h3', 'MiniMax-H3', 'node-x202-sort', '排序卡', ?, ?, 'MiniMaxAI/MiniMax-H3', 'openai-video', ?, ?)`,
				sp.id, sp.status, fmt.Sprintf(`{"port":%d}`, sp.port), sp.mode, sp.createdAt); err != nil {
				t.Fatalf("写入测试部署 %s 失败: %v", sp.id, err)
			}
		}

		// 计算期望探测的前 20 条 ID（按 created_at DESC, id DESC）
		activeSpecs := make([]depSpec, 0, 25)
		for _, sp := range specs {
			if sp.mode == "live" && (sp.status == "starting" || sp.status == "loading" || sp.status == "downloading") {
				activeSpecs = append(activeSpecs, sp)
			}
		}
		slices.SortFunc(activeSpecs, func(a, b depSpec) int {
			if a.createdAt != b.createdAt {
				if a.createdAt > b.createdAt {
					return -1
				}
				return 1
			}
			if a.id > b.id {
				return -1
			}
			if a.id < b.id {
				return 1
			}
			return 0
		})
		wantOrder := make([]string, 0, len(activeSpecs))
		for _, sp := range activeSpecs {
			wantOrder = append(wantOrder, sp.id)
		}

		portRe := regexp.MustCompile(`nexus_mm_(\d+)\.log`)
		var probedOrder []string
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if m := portRe.FindStringSubmatch(cmd); len(m) == 2 {
				if p, err := strconv.Atoi(m[1]); err == nil {
					probedOrder = append(probedOrder, portToID[p])
				}
			}
			return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1", "", 0, nil
		})

		probed := svc.ProbeStartingDeploymentsOnce(ctx)
		if probed != 25 {
			t.Fatalf("S62 已取消 20 条硬截断，25 条启动中部署应全部探测防止尾部饿死，实际探测=%d", probed)
		}
		if !slices.Equal(probedOrder, wantOrder) {
			t.Fatalf("内存排序与全量探测顺序不符：\n期望: %v\n实际: %v", wantOrder, probedOrder)
		}
	})
}
