package recipes

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestListDeploymentsBatchSQLConstantAndOutputParity(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()

	insertTestNode(t, store, "node-batch", "批量测试 G4 卡", "G4-Blackwell-96GB", 96.0, 195.0, "simulation", core.UTCNowISO())

	// 批量构造 25 条涵盖不同配方（对话/视频/音频内置、自定义导入、以及 1 条已删配方孤儿记录）的部署数据
	recipeCycle := []string{
		"model-qwen4-35b-a3b-uncensored",
		"model-minimax-h3",
		"model-kokoro-82m",
		"model-deepseek-v41-flash-abliterated-gguf",
	}
	customRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "批量自定义测试模型", Category: "llm", EstimatedVRAMGB: 8, EstimatedDiskGB: 14,
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/custom-batch", "port": 8010},
	}, "admin")
	if err != nil {
		t.Fatalf("导入自定义测试模型失败: %v", err)
	}
	recipeCycle = append(recipeCycle, customRec.ID)

	const totalDeps = 25
	for i := 0; i < totalDeps; i++ {
		rid := recipeCycle[i%len(recipeCycle)]
		proto := "openai-chat"
		if rid == "model-minimax-h3" {
			proto = "openai-video"
		} else if rid == "model-kokoro-82m" {
			// 刻意写入历史通用协议 openai-audio，验证批量装配同样精准兼容升级为 audio-speech
			proto = "openai-audio"
		}
		depID := fmt.Sprintf("dep-batch-%02d", i)
		createdAt := fmt.Sprintf("2026-12-09T10:%02d:00Z", i)
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES (?, ?, ?, 'node-batch', '批量测试 G4 卡', 'stopped', '{"port":8000}', 'http://127.0.0.1:8000', '["ok"]', ?, 'https://old.test/v1', 'https://old.test/v1/chat/completions', ?, ?, 'sk-nexus-bat...', '{}', 'simulation', ?)`,
			depID, rid, "模型-"+depID, "model-"+depID, proto, "gwk-"+depID, createdAt); err != nil {
			t.Fatalf("插入第 %d 条批量部署失败: %v", i, err)
		}
	}
	// 再插入 1 条关联配方已被删的历史部署，验证批量装配健壮不漏项
	_, _ = store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES ('dep-orphan-rec', 'recipe-deleted-999', '已删配方模型', 'node-batch', '批量测试 G4 卡', 'stopped', '{}', NULL, '[]', 'deleted/model', 'https://old.test/v1', 'https://old.test/v1/chat/completions', 'openai-chat', NULL, '', '{}', 'simulation', '2026-12-09T11:00:00Z')`)

	items, err := svc.ListDeployments(ctx, 50, false, "https://prod.example.test")
	if err != nil {
		t.Fatalf("批量 ListDeployments 失败: %v", err)
	}
	if len(items) != totalDeps+1 {
		t.Fatalf("预期返回 %d 条部署，实际 %d 条", totalDeps+1, len(items))
	}

	// 核心性能硬门禁：26 条部署（旧版 1+2*26=53 条 SQL）优化后必须恒定 <= 3 条 SQL
	if sqlCount := svc.LastListDeploymentsSQLCountForTest(); sqlCount > 3 || sqlCount < 2 {
		t.Fatalf("ListDeployments SQL 次数必须恒定在 2~3 条，实际 %d", sqlCount)
	}

	// 核心兼容性硬门禁：逐条比对批量装配结果与单条 getDeploymentOut 100% 字段级完全一致
	for _, got := range items {
		want, err := svc.getDeploymentOut(ctx, got.ID, "https://prod.example.test", nil)
		if err != nil {
			t.Fatalf("单条查询 %s 失败: %v", got.ID, err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("部署 %s 批量装配与单条查询存在字段差异:\ngot:  %+v\nwant: %+v", got.ID, got, want)
		}
	}

	// 单独核验内置音频历史协议兼容与公网地址刷新
	foundAudio := false
	for _, it := range items {
		if it.RecipeID == "model-kokoro-82m" {
			foundAudio = true
			if it.TuningProtocol != "audio-speech" || it.RuntimeTuning.ThinkingMode != "" {
				t.Fatalf("内置音频批量装配协议或热调异常: proto=%s tuning=%+v", it.TuningProtocol, it.RuntimeTuning)
			}
			if it.GatewayAccess == nil || it.GatewayAccess.BaseURL != "https://prod.example.test/v1" {
				t.Fatalf("批量装配公网地址未按请求源刷新: %+v", it.GatewayAccess)
			}
		}
	}
	if !foundAudio {
		t.Fatal("未找到内置音频测试部署记录")
	}
}
