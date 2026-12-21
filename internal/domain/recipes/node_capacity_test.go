package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestNodeVRAMPreviewMatchesDeploymentAndReload(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	node := "capacity-test-card"
	insertTestNode(t, store, node, node, "A100-40GB", 40, 200, "simulation", core.UTCNowISO())
	rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "单模型占用测试",
		EstimatedVRAMGB: 16,
		Category:        "audio",
		WorkflowJSON:    map[string]any{"engine": "custom", "model_id": "example/audio", "start_command": "python3 serve.py --port {port}"},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}

	queryCap := func(t *testing.T, recipeID, exclude string) (occupied, replace float64, active int) {
		t.Helper()
		body := map[string]any{
			"recipe_id":                 recipeID,
			"include_node_capacity":     true,
			"reconfigure_deployment_id": exclude,
		}
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", strings.NewReader(string(b)))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		resp := httptest.NewRecorder()
		router.ServeHTTP(resp, req)
		var result struct {
			Nodes []struct {
				ID       string  `json:"node_id"`
				Occupied float64 `json:"occupied_vram_gb"`
				Replace  float64 `json:"replace_occupied_vram_gb"`
				Active   int     `json:"active_deployments"`
			} `json:"node_capacities"`
		}
		if resp.Code != 200 || json.Unmarshal(resp.Body.Bytes(), &result) != nil {
			t.Fatalf("预检接口返回异常：HTTP %d，正文=%s", resp.Code, resp.Body.String())
		}
		for _, n := range result.Nodes {
			if n.ID == node {
				return n.Occupied, n.Replace, n.Active
			}
		}
		t.Fatalf("预检结果中未找到目标节点 %s", node)
		return 0, 0, 0
	}

	t.Run("无活跃本站部署时严格保留未归属外部占用", func(t *testing.T) {
		if _, err := store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=14 WHERE id=?", node); err != nil {
			t.Fatal(err)
		}
		occ, rep, active := queryCap(t, rec.ID, "")
		if occ != 14 || rep != 14 || active != 0 {
			t.Fatalf("无本站部署时应完整保留 14 GB 外部占用，实际 occupied=%.1f replace=%.1f active=%d", occ, rep, active)
		}
		if _, err := svc.selectTargetNode(ctx, rec, nil, &node, "simulation", false, true, 30, 8050); !errors.Is(err, ErrVRAMBlocked) {
			t.Fatalf("30 GB 部署不能与 14 GB 无归属外部占用共存于 40 GB 卡，实际返回 %v", err)
		}
	})

	t.Run("本站多模态单部署实测高于理论值时共存严检且全量替换与原地重配可完整回收", func(t *testing.T) {
		if _, err := store.SQL.Exec("INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, created_at) VALUES ('existing',?,?,?,'running','simulation',?)", rec.ID, rec.Name, node, core.UTCNowISO()); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=30 WHERE id=?", node); err != nil {
			t.Fatal(err)
		}
		occCoexist, repCoexist, activeCoexist := queryCap(t, rec.ID, "")
		if occCoexist != 30 || repCoexist != 0 || activeCoexist != 1 {
			t.Fatalf("共存态应按实测 30 GB 严格预检且全量替换可回收为 0，实际 occ=%.1f rep=%.1f active=%d", occCoexist, repCoexist, activeCoexist)
		}
		occReload, repReload, activeReload := queryCap(t, rec.ID, "existing")
		if occReload != 0 || repReload != 0 || activeReload != 0 {
			t.Fatalf("原地重配唯一活跃部署应完整回收本站显存，实际 occ=%.1f rep=%.1f active=%d", occReload, repReload, activeReload)
		}
		if _, err := svc.selectTargetNode(ctx, rec, nil, &node, "simulation", false, true, 30, 8050); err != nil {
			t.Fatalf("勾选替换已有部署清理唯一本站部署后，30 GB 模型在 40 GB 卡应放行，实际失败：%v", err)
		}
		n, err := svc.loadNodeForReconfigureGuard(ctx, node, "simulation", "existing")
		if err != nil {
			t.Fatal(err)
		}
		if n.OccupiedVRAMGB != 0 {
			t.Errorf("原地重配唯一活跃部署期望保留占用 0 GB，实际 %.2f GB", n.OccupiedVRAMGB)
		}
		if _, err := store.SQL.Exec("DELETE FROM recipe_deployments WHERE id='existing'"); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("缺失配方的历史旧部署禁止混部但勾选替换计入可回收量", func(t *testing.T) {
		if _, err := store.SQL.Exec("INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, mode, created_at) VALUES ('legacy-orphan','deleted-recipe','历史旧模型',?,'running','simulation',?)", node, core.UTCNowISO()); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=35 WHERE id=?", node); err != nil {
			t.Fatal(err)
		}
		occ, rep, active := queryCap(t, rec.ID, "")
		if occ < 40 || rep != 0 || active != 1 {
			t.Fatalf("缺失配方旧部署共存应禁止混部（>=40 GB）且替换应可完整回收（0 GB），实际 occ=%.1f rep=%.1f active=%d", occ, rep, active)
		}
		if _, err := svc.selectTargetNode(ctx, rec, nil, &node, "simulation", false, false, 16, 8051); !errors.Is(err, ErrVRAMBlocked) {
			t.Fatalf("不替换时不应允许与缺失配方的历史旧部署混部，实际 %v", err)
		}
		if _, err := svc.selectTargetNode(ctx, rec, nil, &node, "simulation", false, true, 30, 8051); err != nil {
			t.Fatalf("勾选替换已有部署时应可回收缺失配方旧部署显存放行，实际 %v", err)
		}
		if _, err := store.SQL.Exec("DELETE FROM recipe_deployments WHERE id='legacy-orphan'"); err != nil {
			t.Fatal(err)
		}
	})
}

func TestVLLMReservedPoolDoesNotBlockReconfigureOrReplaceAndChecksOfflineNode(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	g4 := "node-g4-vllm"
	insertTestNode(t, store, g4, "G4 旗舰卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

	// 1. 部署轻量 vLLM 模型（理论单序列估算约 16.5 GB），模拟遥测写回 vLLM 默认 90% 预留缓存池 86.4 GB
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-gemma4-e4b-it",
		NodeID:   &g4,
	}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("部署内置 vLLM 模型失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET vram_used_gb = 86.4 WHERE id = ?", g4); err != nil {
		t.Fatal(err)
	}

	// 2. 共存（不替换）时必须按实测 86.4 GB 严格拦截第二个大模型，防止爆显存
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-fp8",
		NodeID:   &g4,
		Params:   map[string]any{"port": 8005},
	}, "https://gw.example.test", "admin"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("不勾选替换时，vLLM 实占 86.4 GB 的卡共存部署 35B 应被拦截 ErrVRAMBlocked，实际 %v", err)
	}

	// 3. 原地重配该唯一 vLLM 部署（扩窗）不能因 90% 预留缓存池被误判为外部占用而拦截
	reconf, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"max_model_len": 32768},
	}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("单卡唯一 vLLM 原地重配扩窗不应被 90%% 预留显存误拦，实际失败: %v", err)
	}
	if !reconf.Restarted || !reconf.PreservedAPIKey {
		t.Fatalf("原地重配应触发重启并保留原专属密钥: %+v", reconf)
	}

	// 4. 勾选「替换已有部署」将 96 GB 卡替换为 35B 大模型，必须放行
	if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET vram_used_gb = 86.4 WHERE id = ?", g4); err != nil {
		t.Fatal(err)
	}
	replaced, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        "model-qwen4-35b-a3b-fp8",
		NodeID:          &g4,
		ReplaceExisting: true,
	}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("勾选替换已有部署时，vLLM 90%% 预留显存应可完整回收并放行 35B，实际失败: %v", err)
	}

	// 5. 同卡多部署共存下的原地重配：区分被重配的是 vLLM 还是共存小模型
	audioDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:      "model-kokoro-82m",
		NodeID:        &g4,
		ForceOverride: true,
	}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("共存部署轻量音频失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET vram_used_gb = 88.0 WHERE id = ?", g4); err != nil {
		t.Fatal(err)
	}
	// 重配 vLLM：释放 vLLM 预留池，仅保留 Kokoro 估值 2.5 GB
	nReloadVLLM, err := svc.loadNodeForReconfigureGuard(ctx, g4, "live", replaced.ID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(nReloadVLLM.OccupiedVRAMGB-2.5) > 0.05 {
		t.Fatalf("共存卡重配 vLLM 应仅保留音频模型估算 2.5 GB，实际 %.2f GB", nReloadVLLM.OccupiedVRAMGB)
	}
	// 重配音频：vLLM 未重启其 90% 预留池（95.59 * 0.90 = 86.03 GiB）仍在，高于 measured - 2.5 = 85.5 GiB
	nReloadAudio, err := svc.loadNodeForReconfigureGuard(ctx, g4, "live", audioDep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(nReloadAudio.OccupiedVRAMGB-86.03) > 0.05 {
		t.Fatalf("共存卡重配音频时不得抹掉未重启 vLLM 的预留池，期望 86.03 GB，实际 %.2f GB", nReloadAudio.OccupiedVRAMGB)
	}

	// 6. [P2] 目标节点已离线（stopped）时，原地重配引擎参数必须立即返回 ErrConflict 且绝不下发远端命令
	if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET status = 'stopped' WHERE id = ?", g4); err != nil {
		t.Fatal(err)
	}
	executor.mu.Lock()
	callsBefore := len(executor.calls)
	executor.mu.Unlock()
	if _, err := svc.ReconfigureDeployment(ctx, replaced.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"max_model_len": 32768},
	}, "https://gw.example.test", "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("已离线节点发起原地重配必须立即拦截 ErrConflict，实际 %v", err)
	}
	executor.mu.Lock()
	callsAfter := len(executor.calls)
	executor.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("离线节点原地重配被拦截后不得调用远端执行器：调用次数 %d -> %d", callsBefore, callsAfter)
	}
}

func TestBuiltinCatalogDefaultsMatchDeploymentMatrix(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	all, err := svc.ListRecipes(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	var checked int
	for _, rec := range all {
		if !rec.Builtin {
			continue
		}
		checked++
		result, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: rec.ID, BatchSize: 1, ExtraOverheadGB: 2})
		if err != nil {
			t.Fatal(err)
		}
		expected := EstimateDynamicVRAMGB(rec, mergeRecipeParams(rec, nil))
		if expected <= 0 || rec.DefaultVRAMGB != expected || result.RequiredVRAMGB != expected || len(result.Tiers) != 6 {
			t.Errorf("%s 广场 %.2f GiB / 矩阵 %.2f GiB / 部署 %.2f GiB，显卡档 %d", rec.ID, rec.DefaultVRAMGB, result.RequiredVRAMGB, expected, len(result.Tiers))
		}
	}
	if checked != catalog.ExpectedBuiltinCount {
		t.Errorf("校验了 %d 款内置模型，期望 %d", checked, catalog.ExpectedBuiltinCount)
	}
}
