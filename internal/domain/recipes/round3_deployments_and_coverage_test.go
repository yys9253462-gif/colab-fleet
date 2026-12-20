package recipes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestDeploymentsListFullStatsPaginationAndStatusFilter 验证 36+ 条部署下真实全量统计不受 limit 截断，且分页与状态筛选精准无误。
func TestDeploymentsListFullStatsPaginationAndStatusFilter(t *testing.T) {
	_, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()

	insertTestNode(t, store, "node-r3-dep", "分页测试 L4 卡", "L4-24GB", 24.0, 195.0, "simulation", core.UTCNowISO())
	insertTestNode(t, store, "node-r3-live", "实机模式对照卡", "L4-24GB", 24.0, 195.0, "live", core.UTCNowISO())

	// 在 simulation 模式灌入 36 条混合态部署：
	// 6 条运行/启动中（4 running + 1 starting + 1 deploying）+ 5 条 failed + 25 条 stopped = 36 条
	statuses := make([]string, 0, 36)
	statuses = append(statuses, "running", "running", "running", "running", "starting", "deploying")
	for i := 0; i < 5; i++ {
		statuses = append(statuses, "failed")
	}
	for i := 0; i < 25; i++ {
		statuses = append(statuses, "stopped")
	}
	for i, st := range statuses {
		depID := fmt.Sprintf("dep-r3-%02d", i)
		createdAt := fmt.Sprintf("2026-12-10T01:%02d:00Z", i)
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES (?, 'model-qwen3-8b', 'Qwen3-8B', 'node-r3-dep', '分页测试 L4 卡', ?, '{"port":8000}', 'http://127.0.0.1:8000', '[]', ?, 'https://gw.test/v1', 'https://gw.test/v1/chat/completions', 'openai-chat', NULL, '', '{}', 'simulation', ?)`,
			depID, st, "Qwen/Qwen3-8B", createdAt); err != nil {
			t.Fatalf("写入第 %d 条测试部署失败: %v", i, err)
		}
	}
	// 再在 live 模式写入 3 条部署，验证默认查询严格按模式隔离、all_modes=true 时计入总和 39
	for i := 0; i < 3; i++ {
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES (?, 'model-qwen3-8b', 'Qwen3-8B', 'node-r3-live', '实机模式对照卡', 'running', '{"port":8000}', 'http://127.0.0.1:8000', '[]', 'Qwen/Qwen3-8B', 'https://gw.test/v1', 'https://gw.test/v1/chat/completions', 'openai-chat', NULL, '', '{}', 'live', ?)`,
			fmt.Sprintf("dep-live-%02d", i), fmt.Sprintf("2026-12-10T02:%02d:00Z", i)); err != nil {
			t.Fatalf("写入 live 对照部署失败: %v", err)
		}
	}

	doGet := func(path string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 默认请求：limit 默认放宽至 50，36 条部署全部完整返回，不再锁死 30！
	recDefault := doGet("/api/recipes/deployments")
	if recDefault.Code != http.StatusOK {
		t.Fatalf("默认查询部署列表应返回 200，实际 %d: %s", recDefault.Code, recDefault.Body.String())
	}
	var bodyDefault DeploymentListResponse
	if err := json.Unmarshal(recDefault.Body.Bytes(), &bodyDefault); err != nil {
		t.Fatalf("反序列化默认部署响应失败: %v", err)
	}
	if bodyDefault.Limit != 50 || bodyDefault.Offset != 0 {
		t.Fatalf("默认分页参数应为 limit=50 offset=0，实际 limit=%d offset=%d", bodyDefault.Limit, bodyDefault.Offset)
	}
	if bodyDefault.Total != 36 || len(bodyDefault.Items) != 36 || bodyDefault.FilteredTotal != 36 {
		t.Fatalf("36 条部署默认查询不可截断: total=%d len=%d filtered=%d", bodyDefault.Total, len(bodyDefault.Items), bodyDefault.FilteredTotal)
	}
	if bodyDefault.RunningCount != 6 || bodyDefault.FailedCount != 5 || bodyDefault.StoppedCount != 25 {
		t.Fatalf("三态分组统计不准确: running=%d failed=%d stopped=%d (预期 6/5/25)",
			bodyDefault.RunningCount, bodyDefault.FailedCount, bodyDefault.StoppedCount)
	}
	if bodyDefault.RunningCount+bodyDefault.FailedCount+bodyDefault.StoppedCount != bodyDefault.Total {
		t.Fatalf("三态互斥之和必须恒等于 total: %d+%d+%d != %d",
			bodyDefault.RunningCount, bodyDefault.FailedCount, bodyDefault.StoppedCount, bodyDefault.Total)
	}

	// 2. 分页截断场景：limit=10&offset=10，items 为第 11~20 条，但 total 与三态统计依然恒为全量 36/6/5/25！
	recPage1 := doGet("/api/recipes/deployments?limit=10&offset=0")
	recPage2 := doGet("/api/recipes/deployments?limit=10&offset=10")
	var page1, page2 DeploymentListResponse
	_ = json.Unmarshal(recPage1.Body.Bytes(), &page1)
	_ = json.Unmarshal(recPage2.Body.Bytes(), &page2)
	if len(page1.Items) != 10 || len(page2.Items) != 10 {
		t.Fatalf("分页条数异常: p1=%d p2=%d", len(page1.Items), len(page2.Items))
	}
	if page2.Total != 36 || page2.RunningCount != 6 || page2.FailedCount != 5 || page2.StoppedCount != 25 {
		t.Fatalf("翻页后全量统计被 limit 截断破坏: %+v", page2)
	}
	seenIDs := make(map[string]bool, 20)
	for _, it := range page1.Items {
		seenIDs[it.ID] = true
	}
	for _, it := range page2.Items {
		if seenIDs[it.ID] {
			t.Fatalf("分页第 1 页与第 2 页出现重复部署编号 %s", it.ID)
		}
	}

	// 3. 状态筛选场景：active / running / failed / stopped / ended / exact(starting)
	filterCases := []struct {
		query        string
		wantLen      int
		wantFiltered int
	}{
		{"status=active", 6, 6},
		{"status=running", 6, 6},
		{"status=failed", 5, 5},
		{"status=stopped", 25, 25},
		{"status=ended", 30, 30},
		{"status=starting", 1, 1},
	}
	for _, fc := range filterCases {
		rec := doGet("/api/recipes/deployments?" + fc.query)
		if rec.Code != http.StatusOK {
			t.Fatalf("筛选 %s 应返回 200，实际 %d: %s", fc.query, rec.Code, rec.Body.String())
		}
		var out DeploymentListResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("解析筛选 %s 响应失败: %v", fc.query, err)
		}
		if len(out.Items) != fc.wantLen || out.FilteredTotal != fc.wantFiltered || out.Total != 36 {
			t.Fatalf("筛选 %s 结果不匹配: len=%d filtered=%d total=%d (预期 %d/%d/36)",
				fc.query, len(out.Items), out.FilteredTotal, out.Total, fc.wantLen, fc.wantFiltered)
		}
	}

	// 4. all_modes=true 跨越模式聚合 36 + 3 = 39 条（running 6 + 3 = 9）
	recAllModes := doGet("/api/recipes/deployments?all_modes=true&limit=100")
	var allModesResp DeploymentListResponse
	_ = json.Unmarshal(recAllModes.Body.Bytes(), &allModesResp)
	if allModesResp.Total != 39 || allModesResp.RunningCount != 9 || len(allModesResp.Items) != 39 {
		t.Fatalf("all_modes=true 全量汇总异常: total=%d running=%d len=%d", allModesResp.Total, allModesResp.RunningCount, len(allModesResp.Items))
	}

	// 5. 非法 status 拒 400、超界 offset 拒 422
	if recBadStatus := doGet("/api/recipes/deployments?status=invalid_state"); recBadStatus.Code != http.StatusBadRequest {
		t.Fatalf("非法 status 应返回 400，实际 %d: %s", recBadStatus.Code, recBadStatus.Body.String())
	}
	if recBadOffset := doGet("/api/recipes/deployments?offset=100001"); recBadOffset.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超界 offset 应返回 422，实际 %d: %s", recBadOffset.Code, recBadOffset.Body.String())
	}
}

// TestFiveEngineAdaptersRenderScriptDirect 直接覆盖五大引擎适配器 RenderScript 接口与自定义命令安全护栏。
func TestFiveEngineAdaptersRenderScriptDirect(t *testing.T) {
	// 1. VLLMAdapter.RenderScript
	vllmScript, err := (VLLMAdapter{}).RenderScript(RecipeOut{
		ID:           "r-vllm",
		ModelRepo:    "Qwen/Qwen3-14B",
		DefaultQuant: "fp8",
		WorkflowJSON: map[string]any{"engine": "vllm", "port": 8000, "max_model_len": 32768},
	}, map[string]any{"max_model_len": 65536}, "https://hf-mirror.com")
	if err != nil || !strings.Contains(vllmScript, "Qwen/Qwen3-14B") || !strings.Contains(vllmScript, "65536") {
		t.Fatalf("VLLMAdapter.RenderScript 输出异常: err=%v", err)
	}

	// 2. GGUFAdapter.RenderScript
	ggufScript, err := (GGUFAdapter{}).RenderScript(RecipeOut{
		ID:           "r-gguf",
		ModelRepo:    "bartowski/Qwen3-14B-GGUF",
		WorkflowJSON: map[string]any{"engine": "llama-server", "port": 8001, "gpu_layers": 99},
	}, map[string]any{"quant_tag": "Q4_K_M", "ctx_size": 32768}, "https://hf-mirror.com")
	if err != nil || !strings.Contains(ggufScript, "bartowski/Qwen3-14B-GGUF") || !strings.Contains(ggufScript, "Q4_K_M") {
		t.Fatalf("GGUFAdapter.RenderScript 输出异常: err=%v", err)
	}

	// 3. DiffusersAdapter.RenderScript（图像 + 视频双模态 + MiniMax-H3 步数拦截）
	imgScript, err := (DiffusersAdapter{Modality: "image"}).RenderScript(RecipeOut{
		ID:           "r-img",
		Category:     "image",
		ModelRepo:    "black-forest-labs/FLUX.1-schnell",
		WorkflowJSON: map[string]any{"engine": "diffusers-image", "port": 8188, "steps": 4},
	}, map[string]any{"resolution": "1024x1024"}, "")
	if err != nil || !strings.Contains(imgScript, "FLUX.1-schnell") {
		t.Fatalf("DiffusersAdapter(image).RenderScript 输出异常: err=%v", err)
	}
	vidScript, err := (DiffusersAdapter{Modality: "video"}).RenderScript(RecipeOut{
		ID:           "r-vid",
		Category:     "video",
		ModelRepo:    "MiniMaxAI/MiniMax-H3",
		WorkflowJSON: map[string]any{"engine": "diffusers-video", "port": 8200, "steps": 8, "frames": 124, "fps": 24},
	}, nil, "")
	if err != nil || !strings.Contains(vidScript, "MiniMaxAI/MiniMax-H3") {
		t.Fatalf("DiffusersAdapter(video).RenderScript 输出异常: err=%v", err)
	}
	if _, err := (DiffusersAdapter{Modality: "video"}).RenderScript(RecipeOut{
		ID:           "r-vid-bad",
		Category:     "video",
		ModelRepo:    "MiniMaxAI/MiniMax-H3",
		WorkflowJSON: map[string]any{"engine": "diffusers-video"},
	}, map[string]any{"steps": 1}, ""); err == nil {
		t.Fatal("DiffusersAdapter(video).RenderScript 必须拦截 MiniMax-H3 steps=1")
	}

	// 4. AudioAdapter.RenderScript
	audioScript, err := (AudioAdapter{}).RenderScript(RecipeOut{
		ID:           "r-audio",
		Category:     "audio",
		ModelRepo:    "hexgrad/Kokoro-82M",
		WorkflowJSON: map[string]any{"engine": "tts-server", "port": 8090},
	}, nil, "")
	if err != nil || !strings.Contains(audioScript, "Kokoro-82M") {
		t.Fatalf("AudioAdapter.RenderScript 输出异常: err=%v", err)
	}

	// 5. CustomAdapter.RenderScript（正常替换占位符 + 空命令/控制字符安全拦截）
	customScript, err := (CustomAdapter{}).RenderScript(RecipeOut{
		ID:        "r-custom",
		ModelRepo: "openai/whisper-large-v3-turbo",
		WorkflowJSON: map[string]any{
			"engine":        "transformers-audio",
			"start_command": "python -m server --model {model_id} --port {port} --lang {lang}",
		},
	}, map[string]any{"port": 8092, "lang": "zh"}, "https://hf-mirror.com")
	if err != nil || !strings.Contains(customScript, "--port 8092") || !strings.Contains(customScript, "--lang zh") {
		t.Fatalf("CustomAdapter.RenderScript 输出异常: err=%v", err)
	}
	if _, err := (CustomAdapter{}).RenderScript(RecipeOut{ID: "r-empty", WorkflowJSON: map[string]any{}}, nil, ""); err == nil {
		t.Fatal("CustomAdapter.RenderScript 缺少 start_command 必须报错")
	}
	if _, err := (CustomAdapter{}).RenderScript(RecipeOut{
		ID:           "r-ctrl",
		WorkflowJSON: map[string]any{"start_command": "echo ok\x00bad"},
	}, nil, ""); err == nil {
		t.Fatal("CustomAdapter.RenderScript 包含非法控制字符必须拦截")
	}
}

// TestVRAMSafeAlternativesAndHelpersCoverage 覆盖 SafeAlternatives、DefaultGPUTiers、Catalog、trimSnippet 与 toFloat。
func TestVRAMSafeAlternativesAndHelpersCoverage(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// Service.Catalog() 应返回包含全部 55 款内置模型的内存目录
	if cat := svc.Catalog(); cat == nil || cat.Len() != catalog.ExpectedBuiltinCount {
		t.Fatalf("Service.Catalog() 异常: %v", cat)
	}

	// DefaultGPUTiers 必须返回六档显卡且副本隔离（改返回值不污染内部表）
	tiers := DefaultGPUTiers()
	if len(tiers) != 6 {
		t.Fatalf("DefaultGPUTiers 预期 6 档显卡，实际 %d", len(tiers))
	}
	origFirst := tiers[0].GPUType
	tiers[0].GPUType = "TAMPERED"
	if DefaultGPUTiers()[0].GPUType != origFirst {
		t.Fatal("DefaultGPUTiers 返回切片未与内部全局表隔离")
	}

	// SafeAlternatives：覆盖磁盘超限空切片、轻量全档兼容、大显存仅高端卡兼容、超极限全不兼容
	if alts := SafeAlternatives(10.0, DiskLimitGB+1); len(alts) != 0 {
		t.Fatalf("磁盘超过 195GB 时 SafeAlternatives 必须返回空列表，实际 %v", alts)
	}
	if alts := SafeAlternatives(12.0, 20.0); len(alts) != 6 {
		t.Fatalf("12GB 显存应全部 6 档显卡安全兼容，实际 %v", alts)
	}
	highAlts := SafeAlternatives(70.0, 80.0)
	if len(highAlts) != 3 || highAlts[0] != "A100-80GB" || highAlts[1] != "H100-80GB" || highAlts[2] != "G4-Blackwell-96GB" {
		t.Fatalf("70GB 显存应仅兼容 A100-80GB、H100-80GB 与 G4-Blackwell-96GB（80*0.92=73.6, 96*0.92=88.32），实际 %v", highAlts)
	}
	if ultraAlts := SafeAlternatives(80.0, 80.0); len(ultraAlts) != 1 || ultraAlts[0] != "G4-Blackwell-96GB" {
		t.Fatalf("80GB 显存应仅兼容 G4-Blackwell-96GB，实际 %v", ultraAlts)
	}
	if alts := SafeAlternatives(95.0, 50.0); len(alts) != 0 {
		t.Fatalf("95GB 超过全部单卡 92%% 红线时应返回空列表，实际 %v", alts)
	}

	// trimSnippet 正常与截断分支
	if got := trimSnippet("  hello\rworld  ", 20); got != "hello world" {
		t.Fatalf("trimSnippet 未清理回车或意外截断: %q", got)
	}
	if got := trimSnippet("abcdefghij", 5); got != "abcde..." {
		t.Fatalf("trimSnippet 超长截断异常: %q", got)
	}

	// toFloat 全类型分支
	floatCases := []struct {
		in   any
		want float64
		ok   bool
	}{
		{float64(12.5), 12.5, true},
		{float32(3.5), 3.5, true},
		{int(7), 7, true},
		{int64(42), 42, true},
		{" 18.25 ", 18.25, true},
		{"not-a-number", 0, false},
		{struct{}{}, 0, false},
	}
	for _, tc := range floatCases {
		got, ok := toFloat(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Fatalf("toFloat(%#v) = (%v, %v), want (%v, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}
