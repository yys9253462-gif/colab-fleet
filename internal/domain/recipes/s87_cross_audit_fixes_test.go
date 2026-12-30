package recipes

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS87CrossAuditParamWhitelistsAndVideoDefaultSteps 验证 v2.2.84 审计补齐的跨路修复：
// 1）strata_family 白名单放行全五大家族（nemochonk/qwen38/hy4/ling32/dsv41），仍拦截非法值；
// 2）max_num_seqs 放宽至 1..1024 与 vLLM 渲染器对齐，仍拦截超界值；
// 3）model-qwen4-35b-a3b-fp8 暴露 max_num_seqs=64；
// 4）四款非蒸馏视频配方均显式声明默认 steps>=20，避免跌入 adapters 默认 8 步噪点糊片。
func TestS87CrossAuditParamWhitelistsAndVideoDefaultSteps(t *testing.T) {
	for _, fam := range []string{"nemochonk", "qwen38", "hy4", "ling32", "dsv41"} {
		if err := validateMediaNumericParams(map[string]any{"strata_family": fam}); err != nil {
			t.Fatalf("合法 Strata 家族 %q 不应被拦截: %v", fam, err)
		}
	}
	if err := validateMediaNumericParams(map[string]any{"strata_family": "unknown_family"}); err == nil {
		t.Fatal("非法 strata_family 必须被拦截")
	}
	if err := validateMediaNumericParams(map[string]any{"max_num_seqs": 128}); err != nil {
		t.Fatalf("合法 vLLM 并发上限 max_num_seqs=128 不应被拦截: %v", err)
	}
	if err := validateMediaNumericParams(map[string]any{"max_num_seqs": 2048}); err == nil {
		t.Fatal("超出 1024 上限的 max_num_seqs 必须被拦截")
	}

	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()

	fp8Rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-fp8")
	if err != nil {
		t.Fatalf("读取 model-qwen4-35b-a3b-fp8 失败: %v", err)
	}
	if got := extractIntParam(nil, fp8Rec.WorkflowJSON, "max_num_seqs", 0); got != 64 {
		t.Fatalf("model-qwen4-35b-a3b-fp8 默认 max_num_seqs 应为 64，实际=%d", got)
	}

	// 4 款 L4 视频配方默认已升级为 ComfyUI 蒸馏加速档（4/8/16 步），切回原版非蒸馏 Diffusers 路线时仍须保持 steps >= 20 防糊片。
	for vid, fallbackTag := range map[string]string{
		"model-wan22-ti2v-5b":       "bf16",
		"model-kandinsky5-t2v-lite": "diffusers_sft",
		"model-ltx-video-2b":        "diffusers_bf16",
		"model-wan21-t2v-13b":       "diffusers_fp32",
	} {
		rec, err := svc.GetRecipe(ctx, vid)
		if err != nil {
			t.Fatalf("读取视频配方 %s 失败: %v", vid, err)
		}
		route, ok := resolveVideoQuantRouteForRecipe(rec, map[string]any{"quant_tag": fallbackTag})
		if !ok || route.DefaultSteps < 20 {
			t.Fatalf("视频配方 %s 的非蒸馏 Diffusers 回退路线 %s 默认 steps 应 >=20 防糊片，实际 ok=%v steps=%d", vid, fallbackTag, ok, route.DefaultSteps)
		}
	}
}
