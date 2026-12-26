package recipes

import (
	"context"
	"math"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS82Qwen4VisionModeCatalogVRAMAndSecurity(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	qwen4IDs := []string{
		"model-qwen4-35b-a3b-uncensored",
		"model-qwen4-35b-a3b-fp8",
		"model-qwen4-35b-a3b-nvfp4",
		"model-qwen4-35b-a3b-abliterated-nvfp4",
	}

	for _, id := range qwen4IDs {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("加载内置配方 %s 失败: %v", id, err)
		}
		if got := strings.ToLower(strings.TrimSpace(toString(rec.WorkflowJSON["vision_mode"]))); got != "off" {
			t.Errorf("%s 默认 workflow.vision_mode 应为 off（向下兼容），实际 %q", id, got)
		}
		hasExtracted := false
		for _, item := range rec.ExtractedParams {
			if strings.EqualFold(toString(item["key"]), "vision_mode") {
				hasExtracted = true
				break
			}
		}
		if !hasExtracted {
			t.Errorf("%s 缺少 extracted_params.vision_mode 可视化开关声明", id)
		}

		// 显存账核验：开启视觉必须精确增加 0.84 GiB 实测视觉权重 + 1.80 GiB 视觉缓冲 = +2.64 GiB。
		vOff := EstimateDynamicVRAMGB(rec, map[string]any{"vision_mode": "off"})
		vOn := EstimateDynamicVRAMGB(rec, map[string]any{"vision_mode": "on"})
		delta := vOn - vOff
		if math.Abs(delta-2.64) > 0.02 {
			t.Errorf("%s 开启视觉模式显存增量应为 +2.64 GiB，实际 off=%.2f on=%.2f delta=%.2f", id, vOff, vOn, delta)
		}

		// 矩阵接口透传核验。
		matOff, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, VisionMode: "off"})
		if err != nil {
			t.Fatalf("%s 矩阵 vision_mode=off 失败: %v", id, err)
		}
		matOn, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: id, VisionMode: "on"})
		if err != nil {
			t.Fatalf("%s 矩阵 vision_mode=on 失败: %v", id, err)
		}
		if math.Abs((matOn.RequiredVRAMGB-matOff.RequiredVRAMGB)-2.64) > 0.02 {
			t.Errorf("%s 矩阵接口未联动 vision_mode 显存增量：off=%.2f on=%.2f", id, matOff.RequiredVRAMGB, matOn.RequiredVRAMGB)
		}
		if math.Abs((matOn.Breakdown.WeightsGB-matOff.Breakdown.WeightsGB)-0.84) > 0.02 {
			t.Errorf("%s 矩阵权重增量应为 +0.84 GiB，实际 off=%.2f on=%.2f", id, matOff.Breakdown.WeightsGB, matOn.Breakdown.WeightsGB)
		}

		// 渲染脚本核验：off 保持 --language-model-only，on 切换原生视觉与 --trust-remote-code。
		offScript, err := RenderDeployScript(rec, map[string]any{"vision_mode": "off"}, "")
		if err != nil {
			t.Fatalf("%s off 渲染失败: %v", id, err)
		}
		if !strings.Contains(offScript, "--language-model-only") {
			t.Errorf("%s off 渲染脚本应含 --language-model-only", id)
		}
		onScript, err := RenderDeployScript(rec, map[string]any{"vision_mode": "on"}, "")
		if err != nil {
			t.Fatalf("%s on 渲染失败: %v", id, err)
		}
		if strings.Contains(onScript, "--language-model-only") || !strings.Contains(onScript, "--trust-remote-code") {
			t.Errorf("%s on 渲染脚本应移除 --language-model-only 并启用 --trust-remote-code", id)
		}
	}

	// 参数校验与换仓安全拦截核验。
	if err := validateMediaNumericParams(map[string]any{"vision_mode": "invalid"}); err == nil {
		t.Fatal("非法 vision_mode 枚举必须被参数校验拦截")
	}
	uncRec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-uncensored")
	if err != nil {
		t.Fatalf("加载 Qwen4 无审查配方失败: %v", err)
	}
	if _, err := RenderDeployScript(uncRec, map[string]any{"model_id": "untrusted-user/custom-qwen4", "vision_mode": "on"}, ""); err == nil {
		t.Fatal("换仓为未核验第三方仓库时开启 vision_mode=on 必须被安全拒绝")
	}
}
