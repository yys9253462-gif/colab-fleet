// 包 recipes S87 回归测试：覆盖 dsv41 MLA 压缩 KV 显存校准（32K/400K/400K×2/1M 不虚爆）、
// batch 与 parallel_slots KV 倍率一致性、763B 去审查版真机实测元数据，以及 StrataAdapter 并发槽位白名单透传。
package recipes

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS87DSV41MLAKVCalibrationAnd1MNoFalseBlock 验证：
// 1）两款 dsv41（标准版 + 去审查版）在 int8（0.55）下 32K ≈ 0.03 GiB、400K ≈ 0.39 GiB、400K×2 ≈ 0.78 GiB、1M ≈ 0.99 GiB；
// 2）选 400K 或 1M（1048576）上下文时绝不再按旧 78000 B/tok 虚爆成 41.9 GiB 误拦截 G4-Blackwell-96GB；
// 3）batch=2 与 params["parallel_slots"]="2" 核算的 KV 显存完全一致；
// 4）去审查版开启默认 dspark 后默认显存落在 G4 安全线内，且实测速度/盘账/parallel_slots 参数完整。
func TestS87DSV41MLAKVCalibrationAnd1MNoFalseBlock(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	for _, id := range []string{
		"model-deepseek-v41-flash-763b-strata",
		"model-deepseek-v41-flash-763b-uncensored-strata",
	} {
		t.Run(id, func(t *testing.T) {
			rec, err := svc.GetRecipe(ctx, id)
			if err != nil {
				t.Fatalf("获取配方 %s 失败: %v", id, err)
			}
			// 默认态（32K int8 + DSpark）必须在 G4 92% 红线（87.94 GiB）之内
			if rec.DefaultVRAMGB <= 0 || rec.DefaultVRAMGB > 87.94 {
				t.Fatalf("%s 默认显存 %.2f GiB 越出 G4 92%% 安全线 87.94 GiB", id, rec.DefaultVRAMGB)
			}

			// 32K KV ≈ 0.03 GiB
			mat32K, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
				RecipeID: id, ContextLength: 32768, BatchSize: 1, ExtraOverheadGB: 2,
			})
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(mat32K.Breakdown.KVCacheGB-0.03) > 0.02 {
				t.Fatalf("%s 32K MLA KV 应约 0.03 GiB，实际=%.2f GiB", id, mat32K.Breakdown.KVCacheGB)
			}

			// 400K（409600）单并发 ≈ 0.39 GiB，双并发（batch=2）≈ 0.78 GiB
			mat400K1, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
				RecipeID: id, ContextLength: 409600, BatchSize: 1, ExtraOverheadGB: 2,
			})
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(mat400K1.Breakdown.KVCacheGB-0.39) > 0.03 {
				t.Fatalf("%s 400K 单槽 MLA KV 应约 0.39 GiB，实际=%.2f GiB", id, mat400K1.Breakdown.KVCacheGB)
			}

			mat400K2, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
				RecipeID: id, ContextLength: 409600, BatchSize: 2, ExtraOverheadGB: 2,
			})
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(mat400K2.Breakdown.KVCacheGB-0.78) > 0.04 {
				t.Fatalf("%s 400K×2 MLA KV 应约 0.78 GiB，实际=%.2f GiB", id, mat400K2.Breakdown.KVCacheGB)
			}

			// 校验 strataRecipeMemory 对 batch=2 与 params["parallel_slots"]="2" 的 KV 倍率完全一致
			bkBatch2, _ := strataRecipeMemory(rec, map[string]any{"ctx_size": 409600, "kv_cache_type": "int8"}, 2, 0, 95.59)
			bkSlot2, _ := strataRecipeMemory(rec, map[string]any{"ctx_size": 409600, "kv_cache_type": "int8", "parallel_slots": "2"}, 1, 0, 95.59)
			bkBoth2, _ := strataRecipeMemory(rec, map[string]any{"ctx_size": 409600, "kv_cache_type": "int8", "parallel_slots": "2"}, 2, 0, 95.59)
			if bkBatch2.KVCacheGB != bkSlot2.KVCacheGB || bkSlot2.KVCacheGB != bkBoth2.KVCacheGB {
				t.Fatalf("%s batch=2 与 parallel_slots=2 的 KV 倍率不一致: batch2=%.2f slot2=%.2f both2=%.2f",
					id, bkBatch2.KVCacheGB, bkSlot2.KVCacheGB, bkBoth2.KVCacheGB)
			}

			// 1M（1048576）满上下文：KV 约 0.99 GiB（绝不虚爆 41.9 GiB），G4-Blackwell-96GB 不应被误拦截！
			mat1M, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
				RecipeID: id, ContextLength: 1048576, BatchSize: 1, ExtraOverheadGB: 2,
			})
			if err != nil {
				t.Fatal(err)
			}
			if math.Abs(mat1M.Breakdown.KVCacheGB-0.99) > 0.04 {
				t.Fatalf("%s 1M MLA KV 应约 0.99 GiB（绝不能虚爆成 41.9 GiB），实际=%.2f GiB", id, mat1M.Breakdown.KVCacheGB)
			}
			if mat1M.RecommendedGPU == nil || *mat1M.RecommendedGPU != "G4-Blackwell-96GB" {
				t.Fatalf("%s 1M 上下文在 G4-Blackwell-96GB 应可推荐放行，实际推荐=%v", id, mat1M.RecommendedGPU)
			}
			for _, tier := range mat1M.Tiers {
				if tier.GPUType == "G4-Blackwell-96GB" && tier.Status == "blocked" {
					t.Fatalf("%s 1M 上下文在 G4-Blackwell-96GB 被误拦截：%s", id, tier.Reason)
				}
			}

			// extracted_params 必须暴露 parallel_slots 控件（选项 1/2，默认 1）
			hasParallelParam := false
			for _, p := range rec.ExtractedParams {
				if toString(p["key"]) == "parallel_slots" {
					hasParallelParam = true
					if toString(p["default"]) != "1" {
						t.Errorf("%s parallel_slots 默认值应为 1，实际=%v", id, p["default"])
					}
					if !strings.Contains(toString(p["label"]), "0.38 GiB") {
						t.Errorf("%s parallel_slots 说明应注明 400K×2 显存增量，实际=%v", id, p["label"])
					}
				}
			}
			if !hasParallelParam {
				t.Errorf("%s extracted_params 缺少 parallel_slots 控件", id)
			}
		})
	}
}

// TestS87StrataAdapterParallelSlotsSanitization 验证 StrataAdapter 透传合法 parallel_slots 并将非法/注入值强收敛为 1。
func TestS87StrataAdapterParallelSlotsSanitization(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, err := svc.GetRecipe(ctx, "model-deepseek-v41-flash-763b-uncensored-strata")
	if err != nil {
		t.Fatal(err)
	}

	// 验证去审查版默认参数为 dspark + measured
	if got := extractStringParam(nil, rec.WorkflowJSON, "spec_mode", ""); got != "dspark" {
		t.Fatalf("763B 去审查版默认 spec_mode 应为 dspark，实际=%q", got)
	}
	if got := extractStringParam(nil, rec.WorkflowJSON, "l4_speed_source", ""); got != "measured" {
		t.Fatalf("763B 去审查版 l4_speed_source 应为 measured，实际=%q", got)
	}

	cases := []struct {
		name string
		raw  any
		want string
	}{
		{"缺省默认", nil, "1"},
		{"合法字符串2", "2", "2"},
		{"合法整数2", 2, "2"},
		{"合法上限4", "4", "4"},
		{"超界整数5收敛", 5, "1"},
		{"零值收敛", 0, "1"},
		{"auto收敛", "auto", "1"},
		{"命令注入收敛", "2; rm -rf /", "1"},
		{"命令替换注入收敛", "$(id)", "1"},
	}
	for _, tc := range cases {
		params := map[string]any{}
		if tc.raw != nil {
			params["parallel_slots"] = tc.raw
		}
		sc, err := RenderDeployScript(rec, params, "")
		if err != nil {
			t.Fatalf("[%s] 渲染 Strata 脚本失败: %v", tc.name, err)
		}
		if !strings.Contains(sc, `export NEXUS_STRATA_PARALLEL="`+tc.want+`"`) {
			t.Errorf("[%s] 预期 NEXUS_STRATA_PARALLEL=%q，脚本未命中", tc.name, tc.want)
		}
		if strings.Contains(sc, "2; rm -rf /") || strings.Contains(sc, "$(id)") {
			t.Errorf("[%s] 脚本中泄露了注入载荷！", tc.name)
		}
	}
}
