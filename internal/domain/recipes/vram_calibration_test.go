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

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestVRAMMatrixExplicitZeroOverheadThroughHTTP(t *testing.T) {
	_, _, _, session, _, router := setupTestEnv(t, core.ModeSimulation)
	const route = "/api/recipes/vram-matrix"
	for _, overhead := range []string{"", "0", "2"} {
		for _, method := range []string{http.MethodGet, http.MethodPost} {
			path, body := route, `{"recipe_id":"model-gpt-oss-120b-gguf"`
			if method == http.MethodGet {
				path += "?recipe_id=model-gpt-oss-120b-gguf"
				if overhead != "" {
					path += "&extra_overhead_gb=" + overhead
				}
				body = ""
			} else {
				if overhead != "" {
					body += `,"extra_overhead_gb":` + overhead
				}
				body += "}"
			}
			req := httptest.NewRequest(method, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+session)
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			var result VRAMMatrixResponse
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatalf("%s 返回异常，状态 %d", method, w.Code)
			}
			want := 60.85
			if overhead == "0" {
				want = 59.45
			}
			if result.RequiredVRAMGB != want {
				t.Errorf("%s 额外开销 %q 得到 %.2f GiB，期望 %.2f GiB", method, overhead, result.RequiredVRAMGB, want)
			}
		}
	}
}

func TestRecipeVRAMMatrixMatchesDeployment(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	rec, err := svc.GetRecipe(ctx, "model-gpt-oss-120b-gguf")
	if err != nil {
		t.Fatal(err)
	}
	estimate := func(window, batch int, extra, disk float64, quant string) VRAMMatrixResponse {
		t.Helper()
		m, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: rec.ID, ContextLength: window, BatchSize: batch, ExtraOverheadGB: extra, EstimatedDiskGB: disk, Quantization: quant})
		if err != nil {
			t.Fatal(err)
		}
		b := m.Breakdown
		total := roundTo(b.WeightsGB+b.KVCacheGB+b.RuntimeOverheadGB, 2)
		if total != m.RequiredVRAMGB || b.WeightsGB <= 0 || b.KVCacheGB <= 0 || b.RuntimeOverheadGB <= 0 {
			t.Errorf("分项无法解释总显存：%+v，总计 %v", b, m.RequiredVRAMGB)
		}
		if batch == 1 && extra == 2 {
			params := map[string]any{"ctx_size": m.Input.ContextLength, "quant_tag": m.Input.Quantization}
			if deployed := EstimateDynamicVRAMGB(rec, params); deployed != m.RequiredVRAMGB {
				t.Errorf("上下文 %d、量化 %s：矩阵 %.2f GiB，部署 %.2f GiB", m.Input.ContextLength, m.Input.Quantization, m.RequiredVRAMGB, deployed)
			}
		}
		return m
	}
	base := estimate(0, 1, 2, 0, "")
	if base.Input.ContextLength != 16384 || base.Input.Quantization != "Q4_K_M" || base.RequiredVRAMGB != 60.85 || base.EstimateBasis != "architecture" {
		t.Errorf("默认上下文、工作流量化或实测基线不符：%+v，总量 %.2f", base.Input, base.RequiredVRAMGB)
	}
	long := estimate(131072, 1, 2, 0, "Q4_K_M")
	// 36 个注意力层中 18 层完整缓存。另 18 层使用滑动窗口，两档均已超过该窗口。
	// 18 × (131072-16384) × 8 KV 头 × 64 头维度 × 2(K/V) × 2(FP16) / 2³⁰ = 3.9375 GiB。
	if math.Abs(long.RequiredVRAMGB-base.RequiredVRAMGB-3.9375) > 0.03 || long.Breakdown.WeightsGB != base.Breakdown.WeightsGB {
		t.Errorf("只拉长上下文后应仅增加约 3.94 GiB KV，16K=%+v，128K=%+v", base.Breakdown, long.Breakdown)
	}
	batch := estimate(131072, 2, 3, 0, "Q4_K_M")
	if math.Abs(batch.Breakdown.KVCacheGB-2*long.Breakdown.KVCacheGB) > 0.02 || batch.Breakdown.WeightsGB != long.Breakdown.WeightsGB ||
		math.Abs(batch.Breakdown.RuntimeOverheadGB-long.Breakdown.RuntimeOverheadGB-1) > 0.011 {
		t.Errorf("并发和额外运行开销未独立计算：单槽 %+v，两槽 %+v", long.Breakdown, batch.Breakdown)
	}
	q8 := estimate(131072, 1, 2, 0, "Q8_0")
	if q8.Breakdown.WeightsGB <= long.Breakdown.WeightsGB || q8.Breakdown.KVCacheGB != long.Breakdown.KVCacheGB {
		t.Errorf("不同权重量化不应改变 FP16 KV：Q4=%+v，Q8=%+v", long.Breakdown, q8.Breakdown)
	}
	if disk := estimate(131072, 1, 2, DiskLimitGB+1, "Q4_K_M"); !disk.DiskExceeded || len(disk.SafeAlternatives) != 0 {
		t.Errorf("大磁盘需求必须单独拦截")
	}
	t.Logf("GPT-OSS 120B：Q4 16K %.2f GiB，128K %.2f GiB（权重 %.2f / KV %.2f / 运行 %.2f），Q8 128K %.2f GiB。", base.RequiredVRAMGB, long.RequiredVRAMGB, long.Breakdown.WeightsGB, long.Breakdown.KVCacheGB, long.Breakdown.RuntimeOverheadGB, q8.RequiredVRAMGB)
	for _, window := range []int{16384, 131072} {
		req := VRAMMatrixRequest{RecipeID: rec.ID, ModelID: "example/another-model", ContextLength: window, BatchSize: 1, ExtraOverheadGB: 2}
		changed, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		deployed := EstimateDynamicVRAMGB(rec, map[string]any{"model_id": req.ModelID, "ctx_size": window})
		if changed.EstimateBasis != "generic" || changed.RequiredVRAMGB < 70 || changed.RequiredVRAMGB != deployed {
			t.Errorf("替换仓库后 %d 上下文沿用了原模型的架构或基线：%s / %.2f，门禁 %.2f", window, changed.EstimateBasis, changed.RequiredVRAMGB, deployed)
		}
	}
}

func TestUnknownRecipeMemoryRemainsConservative(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "未知架构 120B", Category: "llm", ParamsB: 120, ModelRepo: "example/unknown",
		EstimatedVRAMGB: 64, EstimatedDiskGB: 65, DefaultQuant: "gguf_q4",
		WorkflowJSON: map[string]any{"engine": "llama-server", "model_id": "example/unknown", "quant_tag": "Q4_K_M", "ctx_size": 16384},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	matrix, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: rec.ID, ContextLength: 131072, BatchSize: 1, ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	deployed := EstimateDynamicVRAMGB(rec, map[string]any{"ctx_size": 131072})
	if deployed < 100 || matrix.RequiredVRAMGB != deployed || matrix.RecommendedGPU != nil || matrix.EstimateBasis != "recipe_baseline" {
		t.Errorf("未知架构不应套用同参数量模型的 KV，部署 %.2f，矩阵 %.2f", deployed, matrix.RequiredVRAMGB)
	}
}

func TestCustomRecipeMemoryUsesLaunchPlaceholders(t *testing.T) {
	for _, contextKey := range []string{"ctx_size", "context_length"} {
		rec := RecipeOut{
			Category: "llm", ModelRepo: "example/custom", ParamsB: 120, EstimatedVRAMGB: 64, DefaultQuant: "gguf_q4",
			WorkflowJSON: map[string]any{
				"engine": "custom", "start_command": "run --ctx {" + contextKey + "} --quant {quant_tag}",
				contextKey: 16384, "quant_tag": "Q4_K_M",
			},
		}
		for _, quant := range []string{"Q4_K_M", "Q8_0"} {
			params := map[string]any{contextKey: 131072, "quant_tag": quant}
			guard := EstimateDynamicVRAMGB(rec, params)
			result := evaluateMemoryMatrix(VRAMMatrixRequest{ContextLength: 131072, Quantization: quant, ExtraOverheadGB: 2}, &rec)
			if guard < 100 || guard != result.RequiredVRAMGB {
				t.Errorf("自定义启动命令的 %s 与 %s 未被门禁读取：%.2f，矩阵 %.2f", contextKey, quant, guard, result.RequiredVRAMGB)
			}
		}
	}
}

func TestGptOSSLongContextDeploymentGuard(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	small, normal, reload := "node-t4", "node-g4-deploy", "node-g4-reload"
	insertTestNode(t, store, small, "小显卡", "T4", 16, 195, "simulation", "2026-12-09T00:00:00Z")
	for _, id := range []string{normal, reload} {
		insertTestNode(t, store, id, "G4", "G4-Blackwell-96GB", 95.59, 236, "simulation", "2026-12-09T00:00:00Z")
	}
	request := RecipeDeployRequest{RecipeID: "model-gpt-oss-120b-gguf", NodeID: &small, Params: map[string]any{"ctx_size": 131072, "quant_tag": "Q4_K_M"}}
	if _, err := svc.DeployRecipe(ctx, request, "", "test"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("16GiB 显卡应拦截，实际 %v", err)
	}
	request.NodeID = &normal
	if _, err := svc.DeployRecipe(ctx, request, "", "test"); err != nil {
		t.Errorf("G4 直接部署 128K 失败：%v", err)
	}
	request.NodeID = &reload
	request.Params = map[string]any{"ctx_size": 16384}
	first, err := svc.DeployRecipe(ctx, request, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	updated, err := svc.ReconfigureDeployment(ctx, first.ID, DeploymentReconfigureRequest{Params: map[string]any{"ctx_size": 131072}}, "", "test")
	if err != nil {
		t.Fatalf("G4 原位扩窗失败：%v", err)
	}
	if !updated.Restarted || !updated.PreservedAPIKey || updated.Deployment.NodeID != reload || first.GatewayAccess.APIKeyID == nil || updated.Deployment.GatewayAccess.APIKeyID == nil || *updated.Deployment.GatewayAccess.APIKeyID != *first.GatewayAccess.APIKeyID {
		t.Fatal("原位扩窗没有沿用显卡、网关密钥")
	}
}
