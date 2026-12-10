package recipes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestReplaceExistingDeployDisablesOldKeyAndPreservesManualAndReconfiguredKeys(t *testing.T) {
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	// 插入一张 24GB L4 卡（92% 上限 = 22.08 GB）
	insertTestNode(t, store, "node-l4-rep", "L4 替换测试卡", "L4", 24.0, 195.0, "live", "2026-12-09T00:00:00Z")

	// 插入一把手工通用密钥（无任何部署关联），验证全过程绝不被误停用
	now := core.UTCNowISO()
	_, err := store.SQL.ExecContext(ctx, `
INSERT INTO gateway_keys (id, name, key_hash, key_prefix, scopes_json, rate_limit_rpm, enabled, created_at)
VALUES ('gwk-manual-keep', '人工通用密钥', 'fake-hash-manual-keep', 'sk-nexus-man...', '["chat","images","videos","audio"]', 120, 1, ?)`, now)
	if err != nil {
		t.Fatalf("插入人工通用密钥失败: %v", err)
	}

	recOld, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "16GB 旧对话模型", Category: "llm", EstimatedVRAMGB: 16.0, EstimatedDiskGB: 24.0,
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/old-llm-16g", "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatalf("导入旧模型失败: %v", err)
	}
	recNew, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "16GB 新对话模型", Category: "llm", EstimatedVRAMGB: 16.0, EstimatedDiskGB: 24.0,
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/new-llm-16g", "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatalf("导入新模型失败: %v", err)
	}

	nodeID := "node-l4-rep"
	depOld, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recOld.ID, NodeID: &nodeID}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("首次部署旧模型失败: %v", err)
	}
	oldKeyID := *depOld.GatewayAccess.APIKeyID

	// 反向验证：不带 replace_existing 直接部署新 16GB 模型，因扣除旧占 16GB 后剩余 6.08GB 不足必须拦截 ErrVRAMBlocked
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recNew.ID, NodeID: &nodeID}, "https://gw.example.test", "admin"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("未开启 replace_existing 时同卡显存不足应拦截 ErrVRAMBlocked，实际: %v", err)
	}

	// 正向验证：开启 replace_existing=true 后，扣除旧部署显存放行、先清理旧端口 8000、旧部署停服且旧专属密钥禁用
	callsBefore := len(execStub.calls)
	depNew, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        recNew.ID,
		NodeID:          &nodeID,
		ReplaceExisting: true,
	}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("开启 replace_existing 替换部署失败: %v", err)
	}
	if len(execStub.calls)-callsBefore < 2 {
		t.Fatalf("实时替换部署必须先清理旧端口再下发新启动脚本，实际执行次数 %d", len(execStub.calls)-callsBefore)
	}

	var oldDepStatus string
	var oldKeyEnabled, newKeyEnabled, manualKeyEnabled int
	_ = store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, depOld.ID).Scan(&oldDepStatus)
	_ = store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = ?`, oldKeyID).Scan(&oldKeyEnabled)
	_ = store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = ?`, *depNew.GatewayAccess.APIKeyID).Scan(&newKeyEnabled)
	_ = store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = 'gwk-manual-keep'`).Scan(&manualKeyEnabled)

	if oldDepStatus != "stopped" {
		t.Fatalf("替换后旧部署应置为 stopped，实际 %s", oldDepStatus)
	}
	if oldKeyEnabled != 0 {
		t.Fatalf("替换后孤立旧专属密钥应自动停用（enabled=0），实际 %d", oldKeyEnabled)
	}
	if newKeyEnabled != 1 {
		t.Fatalf("新部署专属密钥应处于启用态，实际 %d", newKeyEnabled)
	}
	if manualKeyEnabled != 1 {
		t.Fatalf("人工通用密钥绝不能被替换部署误停用，实际 %d", manualKeyEnabled)
	}

	// 原地重配保留原密钥：重配后新旧部署共用同一 api_key_id，停服旧记录不能误杀；再停服新记录后该密钥才应被停用
	reconf, err := svc.ReconfigureDeployment(ctx, depNew.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"port": 8008},
	}, "https://gw.example.test", "admin")
	if err != nil || !reconf.PreservedAPIKey {
		t.Fatalf("原地重配保留密钥失败: err=%v res=%+v", err, reconf)
	}
	sharedKeyID := *reconf.Deployment.GatewayAccess.APIKeyID
	var sharedAfterReconf int
	_ = store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = ?`, sharedKeyID).Scan(&sharedAfterReconf)
	if sharedAfterReconf != 1 {
		t.Fatalf("原地重配后保留的原专属密钥必须继续启用，实际 %d", sharedAfterReconf)
	}

	// 正式停服重配后的活跃部署 -> 该专属密钥现在无活跃部署引用，应自动停用；人工通用密钥仍启用
	if _, err := svc.StopDeployment(ctx, reconf.Deployment.ID, "admin"); err != nil {
		t.Fatalf("停服最终活跃部署失败: %v", err)
	}
	var sharedAfterStop int
	_ = store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = ?`, sharedKeyID).Scan(&sharedAfterStop)
	_ = store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = 'gwk-manual-keep'`).Scan(&manualKeyEnabled)
	if sharedAfterStop != 0 {
		t.Fatalf("停服唯一活跃部署后其专属密钥必须自动停用，实际 %d", sharedAfterStop)
	}
	if manualKeyEnabled != 1 {
		t.Fatalf("停服部署后人工通用密钥仍必须保持启用，实际 %d", manualKeyEnabled)
	}
}

func TestDynamicVRAMGuardT4PreflightAndNonChatTuningCleanliness(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()

	insertTestNode(t, store, "node-a100-40", "A100 40G 卡", "A100-40GB", 40.0, 195.0, "simulation", "2026-12-09T00:00:00Z")
	insertTestNode(t, store, "node-t4", "入门 T4 卡", "T4", 16.0, 195.0, "simulation", "2026-12-09T00:00:01Z")

	// 1. 32B 默认 bf16 模型（预估 68GB）：在 40GB A100 上直接部署必拦 ErrVRAMBlocked
	rec32B, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "32B 全精度测试模型", Category: "llm", ParamsB: 32, DefaultQuant: "bf16",
		EstimatedVRAMGB: 68.0, EstimatedDiskGB: 40.0,
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/test-32b", "quantization": "bf16", "max_model_len": 8192, "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatalf("导入 32B 模型失败: %v", err)
	}
	a100ID := "node-a100-40"
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec32B.ID, NodeID: &a100ID}, "", "admin"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("32B bf16 在 40GB 卡部署应拦截 ErrVRAMBlocked，实际 %v", err)
	}

	// 动态切 bitsandbytes（4-bit 约 ~24GB）后在 40GB 卡（92%=36.8GB）应动态放行
	depBNB, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: rec32B.ID,
		NodeID:   &a100ID,
		Params:   map[string]any{"quantization": "bitsandbytes", "max_model_len": 8192},
	}, "", "admin")
	if err != nil {
		t.Fatalf("32B 降量化至 bitsandbytes 后在 40GB 卡应动态放行，实际失败: %v", err)
	}
	// 但将上下文拉大至 262144（256K）后 KV 暴涨应再次触发动态显存拦截
	if _, err := svc.ReconfigureDeployment(ctx, depBNB.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"max_model_len": 262144},
	}, "", "admin"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("将上下文猛增至 262144 应触发动态显存拦截 ErrVRAMBlocked，实际 %v", err)
	}

	// 2. T4（sm_75）旧卡预检：拦截原生 FP8 仓；动态 fp8 自动无感降级为 bitsandbytes
	t4ID := "node-t4"
	recFP8Native, _ := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "原生 FP8 轻量测试", Category: "llm", ParamsB: 8, DefaultQuant: "fp8",
		EstimatedVRAMGB: 9.0, EstimatedDiskGB: 14.0, ModelRepo: "org/Mini-8B-FP8",
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/Mini-8B-FP8", "port": 8001},
	}, "admin")
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recFP8Native.ID, NodeID: &t4ID}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("T4 部署原生 FP8 模型应被架构预检拦截 ErrBadRequest，实际 %v", err)
	}
	// 原生 FP8 仓在 A100 部署后，deriveTuningParamMeta 绝不硬塞非法量化档位
	depFP8A100, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recFP8Native.ID, NodeID: &a100ID, Params: map[string]any{"port": 8002}}, "", "admin")
	if err != nil {
		t.Fatalf("原生 FP8 在 A100 部署失败: %v", err)
	}
	if len(depFP8A100.AvailableQuantOptions) != 0 {
		t.Fatalf("原生预量化 FP8 仓不应硬塞动态量化选项，实际 %v", depFP8A100.AvailableQuantOptions)
	}

	recDynFP8, _ := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "动态 FP8 7B 模型", Category: "llm", ParamsB: 7, DefaultQuant: "fp8",
		EstimatedVRAMGB: 9.0, EstimatedDiskGB: 14.0, ModelRepo: "org/Normal-7B",
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/Normal-7B", "quantization": "fp8", "port": 8003},
	}, "admin")
	depT4Fallback, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recDynFP8.ID, NodeID: &t4ID}, "", "admin")
	if err != nil {
		t.Fatalf("T4 部署动态 fp8 模型应自动降级 bitsandbytes 成功，实际失败: %v", err)
	}
	if gotQ := toString(depT4Fallback.Params["quantization"]); gotQ != "bitsandbytes" {
		t.Fatalf("T4 动态 fp8 未自动降级为 bitsandbytes，实际 %q", gotQ)
	}

	// 3. 非对话模态（视频）部署与热调全链路不得被 thinking_mode="auto" 污染
	depVid, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:      "model-minimax-h3",
		NodeID:        &a100ID,
		ForceOverride: true,
	}, "", "admin")
	if err != nil {
		t.Fatalf("部署视频模型失败: %v", err)
	}
	if depVid.RuntimeTuning.ThinkingMode != "" {
		t.Fatalf("视频部署初始 runtime_tuning 被污染填入 thinking_mode=%q", depVid.RuntimeTuning.ThinkingMode)
	}
	steps := 20
	depVidTuned, err := svc.UpdateDeploymentTuning(ctx, depVid.ID, RuntimeTuningConfig{Steps: &steps}, "", "admin")
	if err != nil {
		t.Fatalf("热调视频步数失败: %v", err)
	}
	if depVidTuned.RuntimeTuning.ThinkingMode != "" || depVidTuned.RuntimeTuning.Steps == nil || *depVidTuned.RuntimeTuning.Steps != 20 {
		t.Fatalf("视频热调后被污染或步数未生效: %+v", depVidTuned.RuntimeTuning)
	}
	if len(depVidTuned.AvailableQuantOptions) != 0 || depVidTuned.QuantParamKey != nil {
		t.Fatalf("视频模态不应暴露文本量化元信息: opts=%v key=%v", depVidTuned.AvailableQuantOptions, depVidTuned.QuantParamKey)
	}
}

func TestLiveProbeSingleTimeoutPreservesRunningAndSimulationRealVRAM(t *testing.T) {
	// 1. 实盘满载偶发探针超时（ProcessAlive=1 且 HTTP=000）连续 1~2 次不降级，满 3 次才降级
	svcLive, storeLive, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	insertTestNode(t, storeLive, "node-g4", "G4 满载卡", "G4-Blackwell-96GB", 96.0, 195.0, "live", core.UTCNowISO())
	dep, err := svcLive.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "admin")
	if err != nil {
		t.Fatalf("部署失败: %v", err)
	}
	_, _ = storeLive.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'running' WHERE id = ?`, dep.ID)

	execStub.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\ngenerating frames...\n__NEXUS_LOG_END__\n"
	for attempt := 1; attempt <= 2; attempt++ {
		live, err := svcLive.GetDeploymentLiveStatus(ctx, dep.ID)
		if err != nil {
			t.Fatalf("第 %d 次探活失败: %v", attempt, err)
		}
		var dbStatus string
		_ = storeLive.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&dbStatus)
		if dbStatus != "running" {
			t.Fatalf("满载进程存活时第 %d 次单次超时绝不应降级 running，实际 DB=%s hint=%s", attempt, dbStatus, live.Hint)
		}
	}
	// 中途恢复一次 HTTP 200（带模型名）应立即清零失败计数
	execStub.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName + "\n"
	if _, err := svcLive.GetDeploymentLiveStatus(ctx, dep.ID); err != nil {
		t.Fatalf("恢复 200 探活失败: %v", err)
	}
	// 再连续超时 3 次才降级为 starting
	execStub.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n"
	for attempt := 1; attempt <= 3; attempt++ {
		if _, err := svcLive.GetDeploymentLiveStatus(ctx, dep.ID); err != nil {
			t.Fatalf("连续超时第 %d 次探活失败: %v", attempt, err)
		}
	}
	var afterThree string
	_ = storeLive.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&afterThree)
	if afterThree != "starting" {
		t.Fatalf("连续 3 次探针未响应后应降级为 starting，实际 %s", afterThree)
	}

	// 2. 演练模式下 GetDeploymentLiveStatus 读取真实 pool_nodes.vram_total_gb（不再硬编码 96.0）
	svcSim, storeSim, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	insertTestNode(t, storeSim, "node-t4-sim", "T4 演练卡", "T4", 16.0, 195.0, "simulation", core.UTCNowISO())
	recSmall, _ := svcSim.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "6GB 小模型", Category: "audio", EstimatedVRAMGB: 6.0, EstimatedDiskGB: 10.0,
		WorkflowJSON: map[string]any{"engine": "tts-server", "model_id": "org/tts-small", "port": 8090},
	}, "admin")
	depSim, err := svcSim.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recSmall.ID}, "", "admin")
	if err != nil {
		t.Fatalf("演练部署失败: %v", err)
	}
	simStatus, err := svcSim.GetDeploymentLiveStatus(ctx, depSim.ID)
	if err != nil {
		t.Fatalf("演练实时状态查询失败: %v", err)
	}
	if simStatus.VRAMTotalGB == nil || *simStatus.VRAMTotalGB != 16.0 {
		t.Fatalf("16GB T4 演练态应返回真实总量 16.0 GB 而非硬编码 96.0，实际 %v", simStatus.VRAMTotalGB)
	}
}

func TestHubSearchImportAndExportEnvelopeRoundtrip(t *testing.T) {
	svc, _, _, token, _, router := setupTestEnv(t, core.ModeSimulation)

	// 启动模拟 HuggingFace 社区 API
	fakeHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/models":
			_ = json.NewEncoder(w).Encode([]map[string]any{
				{
					"id":           "mlx-community/Noise-MLX-4bit",
					"downloads":    99999,
					"likes":        10,
					"pipeline_tag": "text-generation",
					"library_name": "mlx",
					"tags":         []string{"mlx"},
				},
				{
					"id":           "Qwen/Qwen3-14B-GGUF",
					"author":       "Qwen",
					"downloads":    88000,
					"likes":        520,
					"pipeline_tag": "text-generation",
					"tags":         []string{"gguf", "license:apache-2.0"},
					"lastModified": "2026-12-01T00:00:00Z",
				},
			})
		case "/api/models/Qwen/Qwen3-14B-GGUF":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":           "Qwen/Qwen3-14B-GGUF",
				"pipeline_tag": "text-generation",
				"tags":         []string{"gguf", "license:apache-2.0"},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer fakeHub.Close()
	svc.SetHubEndpointsForTest(fakeHub.URL, fakeHub.URL, fakeHub.Client())

	// 1. GET /api/recipes/hub/search 应过滤 MLX 噪声仓并识别 GGUF 与参数量 14B
	reqSearch := httptest.NewRequest(http.MethodGet, "/api/recipes/hub/search?query=Qwen3&category=llm&limit=10", nil)
	reqSearch.Header.Set("Authorization", "Bearer "+token)
	recSearch := httptest.NewRecorder()
	router.ServeHTTP(recSearch, reqSearch)
	if recSearch.Code != http.StatusOK {
		t.Fatalf("Hub 搜索应返 200，实际 %d body=%s", recSearch.Code, recSearch.Body.String())
	}
	var searchResp HubSearchResponse
	_ = json.Unmarshal(recSearch.Body.Bytes(), &searchResp)
	if searchResp.Total != 1 || searchResp.Items[0].RepoID != "Qwen/Qwen3-14B-GGUF" || !searchResp.Items[0].IsGGUF || searchResp.Items[0].ParamsBGuess != 14 {
		t.Fatalf("Hub 搜索解析或去噪不符预期: %+v", searchResp)
	}

	// 2. 反向拦截含命令注入/路径穿越的非法 repo_id（应返 400）
	badReq := httptest.NewRequest(http.MethodPost, "/api/recipes/hub/import", bytes.NewBufferString(`{"repo_id":"../etc/passwd;rm -rf /"}`))
	badReq.Header.Set("Authorization", "Bearer "+token)
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	router.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("非法 repo_id 导入应拒 400，实际 %d body=%s", badRec.Code, badRec.Body.String())
	}

	// 3. 正向一键导入社区 GGUF 模型
	impReq := httptest.NewRequest(http.MethodPost, "/api/recipes/hub/import", bytes.NewBufferString(`{"repo_id":"Qwen/Qwen3-14B-GGUF","category":"llm"}`))
	impReq.Header.Set("Authorization", "Bearer "+token)
	impReq.Header.Set("Content-Type", "application/json")
	impRec := httptest.NewRecorder()
	router.ServeHTTP(impRec, impReq)
	if impRec.Code != http.StatusCreated {
		t.Fatalf("社区模型导入应返 201，实际 %d body=%s", impRec.Code, impRec.Body.String())
	}
	var imported RecipeOut
	_ = json.Unmarshal(impRec.Body.Bytes(), &imported)
	if imported.Builtin || toString(imported.WorkflowJSON["engine"]) != "llama-server" {
		t.Fatalf("社区 GGUF 导入产物不符预期: %+v", imported)
	}

	// 4. 导出信封完整 JSON 直接粘贴回 POST /api/recipes/import 应无报错 201 闭环
	expReq := httptest.NewRequest(http.MethodGet, "/api/recipes/"+imported.ID+"/export", nil)
	expReq.Header.Set("Authorization", "Bearer "+token)
	expRec := httptest.NewRecorder()
	router.ServeHTTP(expRec, expReq)
	if expRec.Code != http.StatusOK {
		t.Fatalf("导出配方信封失败: %d", expRec.Code)
	}
	reImpReq := httptest.NewRequest(http.MethodPost, "/api/recipes/import", bytes.NewReader(expRec.Body.Bytes()))
	reImpReq.Header.Set("Authorization", "Bearer "+token)
	reImpReq.Header.Set("Content-Type", "application/json")
	reImpRec := httptest.NewRecorder()
	router.ServeHTTP(reImpRec, reImpReq)
	if reImpRec.Code != http.StatusCreated || !strings.Contains(reImpRec.Body.String(), "Qwen3-14B-GGUF") {
		t.Fatalf("直接粘贴导出信封 JSON 重导入失败: code=%d body=%s", reImpRec.Code, reImpRec.Body.String())
	}
}
