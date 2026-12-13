package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestQwen4G4NativeKVProfile(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatal(err)
	}
	const profile = "bf16_nvfp4_kv"
	params := map[string]any{"quantization": profile, "max_model_len": 1048576}
	node := "g4"
	other := "h100"
	insertTestNode(t, store, node, node, "G4-Blackwell-96GB", 96, 195, "simulation", core.UTCNowISO())
	insertTestNode(t, store, other, other, "H100-80GB", 80, 195, "simulation", core.UTCNowISO())
	t.Run("保留权重并按真实缓存估算整窗", func(t *testing.T) {
		matrix := func(q string) VRAMMatrixResponse {
			m, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: rec.ID, Quantization: q, ContextLength: 1048576, BatchSize: 1, ExtraOverheadGB: 2})
			if err != nil {
				t.Fatal(err)
			}
			return m
		}
		base, compact := matrix("bf16"), matrix(profile)
		if compact.Breakdown.WeightsGB != base.Breakdown.WeightsGB || compact.Breakdown.KVCacheGB < 5 || compact.Breakdown.KVCacheGB > 8 || compact.RequiredVRAMGB != EstimateDynamicVRAMGB(rec, params) {
			t.Errorf("BF16 权重和 1M 单序列缓存核算错误，默认 %+v，新档 %+v", base.Breakdown, compact.Breakdown)
		}
		for _, tier := range compact.Tiers {
			if (tier.GPUType == "G4-Blackwell-96GB") == (tier.Status == "blocked") {
				t.Errorf("不正确的硬件适配状态 %s %s", tier.GPUType, tier.Status)
			}
		}
	})
	t.Run("脚本只在显式选择时开启原生缓存", func(t *testing.T) {
		script, err := RenderDeployScriptWithEnv(rec, params, "", "")
		if err != nil || !strings.Contains(script, "--kv-cache-dtype nvfp4 --attention-config.indexer_kv_dtype fp8") || !strings.Contains(script, `NEXUS_VLLM_MAX_LEN="1048576"`) {
			t.Errorf("启动脚本缺少请求的原生缓存或精确上下文，err=%v", err)
		}
		otherParams := map[string]any{"quantization": profile, "model_id": "example/other"}
		if _, err := RenderDeployScriptWithEnv(rec, otherParams, "", ""); err == nil {
			t.Error("更换模型后仍接受专属 KV 配置")
		}
		gguf := rec
		gguf.WorkflowJSON = map[string]any{"engine": "llama-server", "model_id": rec.ModelRepo}
		if _, err := RenderDeployScriptWithEnv(gguf, params, "", ""); err == nil {
			t.Error("自建 GGUF 配方复用模型名后仍可选择 vLLM 的缓存档")
		}
		plain, err := RenderDeployScriptWithEnv(rec, nil, "", "")
		if err != nil || strings.Contains(plain, "--kv-cache-dtype nvfp4") {
			t.Error("默认部署不应启用原生量化缓存")
		}
	})
	t.Run("显卡限制不随强行覆盖而失效", func(t *testing.T) {
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID, NodeID: &other, Params: params, ForceOverride: true}, "", "test"); err == nil {
			t.Fatal("H100 错误地接受了 G4 专属缓存")
		}
	})
	t.Run("G4按正常门禁部署一百万上下文", func(t *testing.T) {
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID, NodeID: &node, Params: params}, "", "test")
		if err != nil || dep.NodeID != node {
			t.Errorf("通过显存核算的 G4 无法部署：%v", err)
		}
	})
}
