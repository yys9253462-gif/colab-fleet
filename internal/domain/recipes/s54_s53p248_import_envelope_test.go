package recipes

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P248ImportEnvelopePreservesNestedFiveFields 验证通过 HTTP 接口提交嵌套 recipe 信封时，
// 顶层结构体标签不再提前填充默认值，完整保留嵌套信封中的分类、显卡、显存、磁盘与精度五项配置，
// 且纯顶层省略时仍正确回退默认兜底值。
func TestS54S53P248ImportEnvelopePreservesNestedFiveFields(t *testing.T) {
	_, _, _, tok, _, router := setupTestEnv(t, core.ModeSimulation)

	envelopeBody := map[string]any{
		"recipe": map[string]any{
			"name":              "嵌套信封导入配方",
			"category":          "llm",
			"default_gpu":       "A100-40GB",
			"estimated_vram_gb": 32.5,
			"estimated_disk_gb": 68.0,
			"default_quant":     "fp8",
			"model_repo":        "Qwen/Qwen3-32B-FP8",
			"workflow_json": map[string]any{
				"engine":       "vllm",
				"model_id":     "Qwen/Qwen3-32B-FP8",
				"quantization": "fp8",
				"port":         8000,
			},
		},
	}
	raw, _ := json.Marshal(envelopeBody)
	req := httptest.NewRequest(http.MethodPost, "/api/recipes/import", bytes.NewReader(raw))
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("HTTP 导入失败 status=%d body=%s", rec.Code, rec.Body.String())
	}

	var got RecipeOut
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("解析导入响应失败: %v", err)
	}
	if got.Category != "llm" {
		t.Errorf("category 期望 llm，实际 %q", got.Category)
	}
	if got.DefaultGPU != "A100-40GB" {
		t.Errorf("default_gpu 期望 A100-40GB，实际 %q", got.DefaultGPU)
	}
	if got.EstimatedVRAMGB != 32.5 {
		t.Errorf("estimated_vram_gb 期望 32.5，实际 %v", got.EstimatedVRAMGB)
	}
	if got.EstimatedDiskGB != 68.0 {
		t.Errorf("estimated_disk_gb 期望 68.0，实际 %v", got.EstimatedDiskGB)
	}
	if got.DefaultQuant != "fp8" {
		t.Errorf("default_quant 期望 fp8，实际 %q", got.DefaultQuant)
	}

	// 验证非信封请求省略这 5 项时仍沿用服务层默认值（custom / L4 / 14 / 28 / bf16）
	minimalBody := map[string]any{
		"name": "最小字段导入配方",
		"workflow_json": map[string]any{
			"engine":   "vllm",
			"model_id": "Qwen/Qwen3-8B",
			"port":     8000,
		},
	}
	rawMin, _ := json.Marshal(minimalBody)
	reqMin := httptest.NewRequest(http.MethodPost, "/api/recipes/import", bytes.NewReader(rawMin))
	reqMin.Header.Set("Authorization", "Bearer "+tok)
	reqMin.Header.Set("Content-Type", "application/json")
	recMin := httptest.NewRecorder()
	router.ServeHTTP(recMin, reqMin)
	if recMin.Code != http.StatusCreated {
		t.Fatalf("最小导入失败 status=%d body=%s", recMin.Code, recMin.Body.String())
	}
	var gotMin RecipeOut
	if err := json.Unmarshal(recMin.Body.Bytes(), &gotMin); err != nil {
		t.Fatalf("解析最小导入响应失败: %v", err)
	}
	if gotMin.Category != "custom" || gotMin.DefaultGPU != "L4" || gotMin.EstimatedVRAMGB != 14 || gotMin.EstimatedDiskGB != 28 || gotMin.DefaultQuant != "bf16" {
		t.Errorf("省略 5 项时默认兜底异常: cat=%q gpu=%q vram=%v disk=%v quant=%q",
			gotMin.Category, gotMin.DefaultGPU, gotMin.EstimatedVRAMGB, gotMin.EstimatedDiskGB, gotMin.DefaultQuant)
	}
}
