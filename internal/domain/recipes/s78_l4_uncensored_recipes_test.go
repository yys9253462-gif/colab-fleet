package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS78L4UncensoredCatalogVRAMBudgetAndScriptGuards 逐一校验 uncensored_l4.yaml 新增 11 款 L4 无审查专精配方：
// 1. 全员默认动态显存严格 <= 20.69 GiB、避开 T4 (13.80, 14.72] 与 L4 (20.69, 22.08] 悬崖死锁区；
// 2. 9 款中大显存款推荐显卡锁定 L4-24GB，2 款轻量高精多模态款安全低于 T4 悬崖；
// 3. 速度来源一律标注 estimated、显存账含 KV(32K/64K/128K)、LFM 1.0 必带许可警示；
// 4. 渲染部署脚本准确透传混合 KV、单槽、MoE 自动卸载与视觉投影开关。
func TestS78L4UncensoredCatalogVRAMBudgetAndScriptGuards(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	cat := catalog.MustLoad()
	if cat.Len() != 106 {
		t.Fatalf("内置配方总数应为 106，实际 %d", cat.Len())
	}
	if uncCount := len(cat.ByCategory("uncensored")); uncCount != 25 {
		t.Fatalf("无审查分类总数应为 25，实际 %d", uncCount)
	}

	type wantSpec struct {
		quant      string
		maxVRAM    float64
		wantRecGPU string
		expectMoE  bool
		mmprojDef  string
	}
	wantRecipes := map[string]wantSpec{
		"model-nemotron-cascade3-30b-a3b-heretic-gguf": {"IQ4_NL", 18.2, "L4-24GB", true, ""},
		"model-minicpm5-15b-a25b-abliterated-gguf":     {"Q8_0", 16.5, "L4-24GB", true, ""},
		"model-lfm25-24b-a2b-uncensored-gguf":          {"Q4_K_M", 15.8, "L4-24GB", true, ""},
		"model-qwen36-35b-a3b-uncensored-gguf":         {"Q4_K_S", 20.1, "L4-24GB", true, "off"},
		"model-minicpm-v47-35b-a3b-uncensored-gguf":    {"IQ4_XS", 20.2, "L4-24GB", true, "off"},
		"model-qwen3-coder-30b-a3b-abliterated-gguf":   {"Q4_K_M", 19.5, "L4-24GB", true, ""},
		"model-gemma4-31b-ara-heretic-gguf":            {"IQ4_XS", 20.2, "L4-24GB", false, "on"},
		"model-artemis-31b-v12-gguf":                   {"IQ4_XS", 19.5, "L4-24GB", false, "off"},
		"model-devstral-small2-24b-abliterated-gguf":   {"Q4_K_M", 19.2, "L4-24GB", false, "on"},
		"model-gemma4-12b-heretic-gguf":                {"Q6_K", 11.2, "T4-16GB", false, "on"},
		"model-ornith-15-9b-uncensored-gguf":           {"Q8_0", 11.6, "T4-16GB", false, "on"},
		// 同期补齐 L4 混合 KV + 单槽 + 64K + 视觉/MoE 参数的 4 款既有 L4 无审查配方
		"model-qwen38-27b-abliterated-gguf":            {"Q4_K_M", 19.4, "L4-24GB", false, ""},
		"model-inkling2-mini-uncensored-gguf":          {"IQ4_XS", 16.0, "L4-24GB", true, "off"},
		"model-gemma4-26b-a4b-heretic-gguf":            {"Q4_K_M", 17.3, "L4-24GB", true, "off"},
		"model-glm47-flash-abliterated-gguf":           {"Q4_K_M", 19.2, "L4-24GB", true, ""},
	}

	for id, want := range wantRecipes {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("获取 L4 无审查配方 %s 失败: %v", id, err)
		}
		if rec.Category != "uncensored" || rec.DefaultGPU != "L4-24GB" {
			t.Errorf("%s 分类与默认显卡不符: cat=%q gpu=%q", id, rec.Category, rec.DefaultGPU)
		}
		if rec.DefaultQuant != want.quant {
			t.Errorf("%s 默认量化不符: got=%q want=%q", id, rec.DefaultQuant, want.quant)
		}
		if rec.DefaultVRAMGB <= 0 || rec.DefaultVRAMGB > 20.69 || rec.DefaultVRAMGB > want.maxVRAM {
			t.Errorf("%s 动态显存 %.2f GiB 超出预期上限 %.2f GiB（硬红线 20.69）", id, rec.DefaultVRAMGB, want.maxVRAM)
		}
		if rec.DefaultVRAMGB > 13.80 && rec.DefaultVRAMGB <= 14.72 {
			t.Errorf("%s 动态显存 %.2f GiB 落入 T4 悬崖死锁区间 (13.80, 14.72]", id, rec.DefaultVRAMGB)
		}
		if src, _ := rec.WorkflowJSON["l4_speed_source"].(string); src != "estimated" {
			t.Errorf("%s 速度来源必须为 estimated，实际 %q", id, src)
		}
		if ps, _ := rec.WorkflowJSON["parallel_slots"].(string); ps != "1" {
			t.Errorf("%s 工作流 parallel_slots 必须固定为 \"1\"，实际 %q", id, ps)
		}
		if kv, _ := rec.WorkflowJSON["kv_cache_type"].(string); kv != "q8_0_q4_0" && kv != "auto_128k_q4" {
			t.Errorf("%s 工作流必须配置混合 KV 量化（q8_0_q4_0 或 auto_128k_q4），实际 %q", id, kv)
		}
		if ledger, _ := rec.WorkflowJSON["vram_ledger"].(string); !strings.Contains(ledger, "KV(") {
			t.Errorf("%s 显存账缺少 KV(...) 明细，实际 %q", id, ledger)
		}
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, BatchSize: 1, ExtraOverheadGB: 2})
		if err != nil {
			t.Fatalf("核算 %s 矩阵失败: %v", id, err)
		}
		if mat.RecommendedGPU == nil || *mat.RecommendedGPU != want.wantRecGPU {
			t.Errorf("%s 矩阵推荐显卡异常: req=%.2f got=%v want=%s", id, mat.RequiredVRAMGB, mat.RecommendedGPU, want.wantRecGPU)
		}

		script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "")
		if err != nil {
			t.Fatalf("渲染 %s 部署脚本失败: %v", id, err)
		}
		if !strings.Contains(script, `_NEXUS_CFG_PARALLEL="1"`) {
			t.Errorf("%s 部署脚本未固定单槽 _NEXUS_CFG_PARALLEL=\"1\"", id)
		}
		if want.expectMoE && !strings.Contains(script, `_NEXUS_CFG_N_CPU_MOE="auto"`) {
			t.Errorf("%s 作为 MoE 配方必须透传 _NEXUS_CFG_N_CPU_MOE=\"auto\"", id)
		}
		if want.mmprojDef != "" {
			wantMM := `_NEXUS_CFG_MMPROJ="` + want.mmprojDef + `"`
			if !strings.Contains(script, wantMM) {
				t.Errorf("%s 部署脚本缺少预期视觉开关 %s", id, wantMM)
			}
			// 验证切换视觉投影开关时显存账真实变化
			vOff := EstimateDynamicVRAMGB(rec, map[string]any{"mmproj": "off"})
			vOn := EstimateDynamicVRAMGB(rec, map[string]any{"mmproj": "on"})
			if vOn <= vOff+0.30 {
				t.Errorf("%s 开启视觉投影 mmproj 后动态显存应明显上升，实际 off=%.2f on=%.2f", id, vOff, vOn)
			}
		}
	}

	// LFM 1.0 商业门槛警示校验
	lfm, err := svc.GetRecipe(ctx, "model-lfm25-24b-a2b-uncensored-gguf")
	if err != nil {
		t.Fatal(err)
	}
	if warn, _ := lfm.WorkflowJSON["license_warning"].(string); !strings.Contains(warn, "LFM") {
		t.Errorf("LFM2.5 无审查配方必须携带 LFM 1.0 商业条款警示，实际 %q", warn)
	}
}
