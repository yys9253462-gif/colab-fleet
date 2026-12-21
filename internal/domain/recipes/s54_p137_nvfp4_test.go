package recipes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestS54P137NVFP4MemoryAndHubImport 验证 NVFP4 原生预量化仓库在配方显存矩阵、
// 通用显存矩阵与社区一键导入全链路均按 4-bit（0.55 B/param）准确识别，同时不误伤 bf16_nvfp4_kv。
func TestS54P137NVFP4MemoryAndHubImport(t *testing.T) {
	t.Run("配方显存矩阵与通用矩阵识别nvfp4且不误伤bf16_nvfp4_kv", func(t *testing.T) {
		rec := RecipeOut{
			ID:              "rec-nvfp4-70b",
			Name:            "Llama-3.3-70B-NVFP4",
			Category:        "llm",
			ModelRepo:       "nvidia/Llama-3.3-70B-Instruct-NVFP4",
			ParamsB:         70,
			DefaultQuant:    "nvfp4",
			EstimatedVRAMGB: 44,
			EstimatedDiskGB: 50,
			WorkflowJSON: map[string]any{
				"engine":        "vllm",
				"model_id":      "nvidia/Llama-3.3-70B-Instruct-NVFP4",
				"quantization":  "nvfp4",
				"max_model_len": 8192,
				"port":          8000,
			},
		}
		resp := evaluateMemoryMatrix(VRAMMatrixRequest{
			ModelParamsB:    70,
			Quantization:    "nvfp4",
			ContextLength:   8192,
			EstimatedDiskGB: 50,
			ModelID:         rec.ModelRepo,
		}, &rec)
		if resp.RequiredVRAMGB > 60 {
			t.Errorf("70B NVFP4 配方估算显存不应按 BF16 膨胀，实际 %.2f GB (weights=%.2f)", resp.RequiredVRAMGB, resp.Breakdown.WeightsGB)
		}
		var g4Status string
		for _, tier := range resp.Tiers {
			if tier.GPUType == "G4-Blackwell-96GB" {
				g4Status = tier.Status
			}
		}
		if g4Status == "blocked" {
			t.Errorf("70B NVFP4 在 G4-Blackwell-96GB 上不应被硬拦截，实际 status=%q req=%.2f GB", g4Status, resp.RequiredVRAMGB)
		}

		// 通用矩阵传入 nvfp4 必须保留 quantization="nvfp4" 并按 0.55 B/param 估算，不得篡改为 int8
		genericResp := EvaluateVRAMMatrix(VRAMMatrixRequest{
			ModelParamsB:  70,
			Quantization:  "nvfp4",
			ContextLength: 8192,
		})
		if genericResp.Input.Quantization != "nvfp4" {
			t.Errorf("通用显存矩阵 input.quantization 期望 nvfp4，实际 %q", genericResp.Input.Quantization)
		}
		if genericResp.Breakdown.WeightsGB > 45 {
			t.Errorf("通用矩阵 70B NVFP4 权重显存期望约 38.5 GB，实际 %.2f GB", genericResp.Breakdown.WeightsGB)
		}

		// 防回归：bf16_nvfp4_kv（BF16 权重 + NVFP4 KV Cache）必须保持二进制 1.8626 GiB/B，绝不能被误降为 0.54
		factor, norm := resolveQuantBytesFactor(runtimes.Qwen4NativeKVProfile)
		if factor < 1.85 || factor > 1.88 || norm != "bf16" {
			t.Errorf("bf16_nvfp4_kv 权重系数期望 (~1.8626, bf16)，实际 (%.4f, %q)", factor, norm)
		}
	})

	t.Run("社区一键导入原生NVFP4省略精度时默认设nvfp4而非fp8", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"nvidia/Llama-3.3-70B-Instruct-NVFP4","pipeline_tag":"text-generation","tags":["license:llama3.3"]}`))
		}))
		defer srv.Close()
		svc.hubBaseURL = srv.URL
		svc.hubMirrorURL = srv.URL
		svc.hubClient = srv.Client()

		rec, err := svc.ImportHubModel(t.Context(), HubImportRequest{
			RepoID: "nvidia/Llama-3.3-70B-Instruct-NVFP4",
		}, "admin")
		if err != nil {
			t.Fatalf("社区导入 NVFP4 模型失败: %v", err)
		}
		if rec.DefaultQuant != "nvfp4" {
			t.Errorf("原生 NVFP4 仓默认精度期望 nvfp4，实际 %q", rec.DefaultQuant)
		}
		if got := toString(rec.WorkflowJSON["quantization"]); got != "nvfp4" {
			t.Errorf("workflow_json.quantization 期望 nvfp4，实际 %q", got)
		}
		if rec.EstimatedVRAMGB > 55 {
			t.Errorf("70B NVFP4 估算显存期望约 42.5 GB，实际 %.2f GB", rec.EstimatedVRAMGB)
		}
	})
}
