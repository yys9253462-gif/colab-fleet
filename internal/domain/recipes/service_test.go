package recipes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type stubExecutor struct {
	mu          sync.Mutex
	calls       []string
	probeStdout string
	failNext    bool
	// failIfContains 非空时，命令包含该片段即返回失败（用于模拟端口清理成功、部署脚本下发失败）。
	failIfContains string
}

func (e *stubExecutor) ExecNodeCommand(_ context.Context, nodeID, command string, _ time.Duration) (string, string, int, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, nodeID+":"+command)
	if e.failNext {
		e.failNext = false
		return "", "模拟远端命令失败", 1, errors.New("模拟执行失败")
	}
	if e.failIfContains != "" && strings.Contains(command, e.failIfContains) {
		return "", "模拟部署脚本失败", 1, nil
	}
	if strings.Contains(command, "__NEXUS_RESET_DONE__") {
		return "[重置] 正在结束 3 个推理相关进程...\n__NEXUS_RESET_GPU__:512, 97887\n__NEXUS_RESET_REMAINING__:0\n__NEXUS_RESET_KILLED__:3\n__NEXUS_RESET_DONE__\n", "", 0, nil
	}
	if strings.Contains(command, "__NEXUS_GPU__") && e.probeStdout != "" {
		return e.probeStdout, "", 0, nil
	}
	return "ok", "", 0, nil
}

var (
	recipesTestTemplateOnce  sync.Once
	recipesTestTemplateBytes []byte
	recipesTestTemplateErr   error
)

func getRecipesTestTemplateDB() ([]byte, error) {
	recipesTestTemplateOnce.Do(func() {
		dir, err := os.MkdirTemp("", "recipes-test-tpl-*")
		if err != nil {
			recipesTestTemplateErr = err
			return
		}
		defer func() { _ = os.RemoveAll(dir) }()
		tplPath := filepath.Join(dir, "template.db")
		ctx := context.Background()
		store, err := db.Open(ctx, tplPath, "")
		if err != nil {
			recipesTestTemplateErr = err
			return
		}
		settings := core.Settings{Mode: core.ModeSimulation, Port: 8765, PublicBaseURL: "https://example.test"}
		svc := NewService(store, settings, catalog.MustLoad(), bus.NewMemoryBus(), nil)
		if err := svc.EnsureCatalogSynced(ctx); err != nil {
			_ = store.Close()
			recipesTestTemplateErr = err
			return
		}
		// 强制刷盘合并 WAL，确保单文件模板完整一致。
		_, _ = store.SQL.ExecContext(ctx, `PRAGMA wal_checkpoint(TRUNCATE)`)
		if err := store.Close(); err != nil {
			recipesTestTemplateErr = err
			return
		}
		recipesTestTemplateBytes, recipesTestTemplateErr = os.ReadFile(tplPath)
	})
	return recipesTestTemplateBytes, recipesTestTemplateErr
}

func setupTestEnv(t *testing.T, mode core.RuntimeMode) (*Service, *db.Store, *auth.Service, string, *stubExecutor, chi.Router) {
	t.Helper()
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "recipes_test.db")
	tplBytes, tplErr := getRecipesTestTemplateDB()
	if tplErr != nil {
		t.Fatalf("准备模板测试库失败: %v", tplErr)
	}
	if err := os.WriteFile(dbPath, tplBytes, 0o600); err != nil {
		t.Fatalf("拷贝模板测试库失败: %v", err)
	}
	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化测试管理员失败: %v", err)
	}

	execStub := &stubExecutor{
		probeStdout: "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:MiniMaxAI/MiniMax-H3\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n[星穹多模态] 就绪\n__NEXUS_LOG_END__\n__NEXUS_GPU__:97887, 73210, 64, 41\n",
	}
	settings := core.Settings{Mode: mode, Port: 8765, PublicBaseURL: "https://example.test"}
	svc := NewService(store, settings, catalog.MustLoad(), bus.NewMemoryBus(), execStub)

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("测试接口", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)
	return svc, store, authSvc, tok, execStub, r
}

func insertTestNode(t *testing.T, store *db.Store, id, name, gpu string, vramGB, diskGB float64, mode, createdAt string) {
	t.Helper()
	_, err := store.SQL.Exec(`
INSERT INTO pool_nodes (
	id, name, gpu_type, vram_total_gb, disk_total_gb, status, mode, last_heartbeat_at, created_at, updated_at
) VALUES (?, ?, ?, ?, ?, 'running', ?, ?, ?, ?)`,
		id, name, gpu, vramGB, diskGB, mode, createdAt, createdAt, createdAt)
	if err != nil {
		t.Fatalf("写入测试显卡节点失败: %v", err)
	}
}

func TestVRAMMatrixAndAllFourEngineAdapters(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	// 1. 六档显存防爆矩阵与 G4-Blackwell-96GB 官方基准 12.35 核验
	mat := EvaluateVRAMMatrix(VRAMMatrixRequest{
		ModelParamsB: 35.0, Quantization: "bf16", ContextLength: 16384, BatchSize: 1, ExtraOverheadGB: 2.0, EstimatedDiskGB: 116.0,
	})
	if mat.DiskExceeded {
		t.Fatalf("116 GB 磁盘不应超 195 GB 上限")
	}
	var foundG4 bool
	for _, tier := range mat.Tiers {
		if tier.GPUType == "G4-Blackwell-96GB" {
			foundG4 = true
			if tier.CUPerHour != 12.35 {
				t.Fatalf("G4-Blackwell-96GB 官方费率应为 12.35，实际 %.2f", tier.CUPerHour)
			}
			if tier.Status == "blocked" {
				t.Fatalf("35B bf16 在 96GB G4 上不应拦截: %s", tier.Reason)
			}
		}
		if tier.GPUType == "T4" && tier.Status != "blocked" {
			t.Fatalf("35B bf16 在 16GB T4 上必须硬拦截")
		}
	}
	if !foundG4 {
		t.Fatal("显存矩阵未包含 G4-Blackwell-96GB 档位")
	}

	// 反向验证：超 195GB 磁盘全档位硬拦截
	diskMat := EvaluateVRAMMatrix(VRAMMatrixRequest{ModelParamsB: 7.0, Quantization: "int4", EstimatedDiskGB: 210.0})
	if !diskMat.DiskExceeded || len(diskMat.SafeAlternatives) != 0 {
		t.Fatalf("超过 195GB 磁盘上限应全档硬拦截: %+v", diskMat)
	}

	// 2. 四大引擎适配器覆盖全部内置模型并验证纯 LF 与关键指令完整性
	all, err := svc.ListRecipes(ctx, "")
	if err != nil || len(all) != catalog.ExpectedBuiltinCount {
		t.Fatalf("预期列出 %d 款内置模型，实际 %d err=%v", catalog.ExpectedBuiltinCount, len(all), err)
	}
	adapterSeen := map[string]int{}
	for _, rec := range all {
		script, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "")
		if err != nil {
			t.Fatalf("渲染模型 %s 脚本失败: %v", rec.ID, err)
		}
		if strings.ContainsRune(script, '\r') {
			t.Fatalf("模型 %s 生成脚本含非法 CR 字符", rec.ID)
		}
		if len(script) < 200 {
			t.Fatalf("模型 %s 生成脚本过短", rec.ID)
		}
		adapterSeen[ResolveAdapter(rec).EngineKind()]++
	}
	for _, eng := range []string{"vllm", "llama-server", "diffusers-image", "diffusers-video", "tts-server"} {
		if adapterSeen[eng] == 0 {
			t.Errorf("引擎适配器 %s 未命中任何内置模型", eng)
		}
	}
}

func TestIdleGPUFirstDeploymentTuningReconfigureAndTelemetry(t *testing.T) {
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	// 准备双卡：A2（先创建，已运行千问四代，忙碌）与 A3（后创建，完全空闲）
	insertTestNode(t, store, "node-a2", "A2 旗舰卡", "G4-Blackwell-96GB", 96.0, 236.0, "live", "2026-12-08T00:00:00Z")
	insertTestNode(t, store, "node-a3", "A3 新卡", "G4-Blackwell-96GB", 96.0, 236.0, "live", "2026-12-09T00:00:00Z")

	// 先在 A2 上部署千问四代（指定 A2）
	a2ID := "node-a2"
	depA2, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-uncensored",
		NodeID:   &a2ID,
	}, "https://panel.example.com", "admin")
	if err != nil {
		t.Fatalf("部署至 A2 失败: %v", err)
	}
	if depA2.GatewayAccess == nil || depA2.GatewayAccess.APIKey == nil || !strings.HasPrefix(*depA2.GatewayAccess.APIKey, "sk-nexus-") {
		t.Fatal("首次部署必须一次性返回 sk-nexus- 专属密钥")
	}

	// 不指定 node_id 自动部署 MiniMax-H3 → 必须优先选中空闲 A3，绝不顶杀忙碌 A2！
	depH3, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-minimax-h3",
	}, "https://panel.example.com", "admin")
	if err != nil {
		t.Fatalf("自动部署 MiniMax-H3 失败: %v", err)
	}
	if depH3.NodeID != "node-a3" {
		t.Fatalf("空闲卡优先失效：预期自动选中空闲 node-a3，实际选中 %s", depH3.NodeID)
	}
	if !depH3.SupportsTuning || depH3.TuningProtocol != "openai-video" {
		t.Fatalf("视频模型必须支持全模态调优: supports=%v proto=%s", depH3.SupportsTuning, depH3.TuningProtocol)
	}

	// 全模态免重启热调优（PATCH /tuning，验证视频帧数/步数与 512 字符内 voice）
	frames, steps := 124, 24
	tuned, err := svc.UpdateDeploymentTuning(ctx, depH3.ID, RuntimeTuningConfig{
		Frames: &frames, Steps: &steps, OverrideClient: true,
	}, "https://panel.example.com", "admin")
	if err != nil {
		t.Fatalf("视频热调失败: %v", err)
	}
	if tuned.RuntimeTuning.Frames == nil || *tuned.RuntimeTuning.Frames != 124 || !tuned.RuntimeTuning.OverrideClient {
		t.Fatalf("热调参数未正确落库回读: %+v", tuned.RuntimeTuning)
	}

	// 实时单卡遥测探针：验证解析 __NEXUS_GPU__ 并秒回写 pool_nodes
	live, err := svc.GetDeploymentLiveStatus(ctx, depH3.ID)
	if err != nil {
		t.Fatalf("获取实时单卡遥测失败: %v", err)
	}
	if !live.Ready || live.VRAMUsedGB == nil || *live.VRAMUsedGB < 70.0 || live.GPUUtilPercent == nil || *live.GPUUtilPercent != 64.0 || live.GPUTemperatureC == nil || *live.GPUTemperatureC != 41.0 {
		t.Fatalf("实时显卡遥测解析异常: %+v", live)
	}
	var dbVRAMUsed, dbGPUUtil float64
	if err := store.SQL.QueryRow(`SELECT vram_used_gb, gpu_util_percent FROM pool_nodes WHERE id = 'node-a3'`).Scan(&dbVRAMUsed, &dbGPUUtil); err != nil {
		t.Fatalf("读取回写后的 pool_nodes 失败: %v", err)
	}
	if dbVRAMUsed < 70.0 || dbGPUUtil != 64.0 {
		t.Fatalf("显卡遥测未实时回写 pool_nodes: used=%.2f util=%.1f", dbVRAMUsed, dbGPUUtil)
	}

	// 原位重建保密钥（POST /reconfigure）：变更 max_model_len 触发重载且 100% 保留原 api_key_id 与前缀
	origKeyID := *depA2.GatewayAccess.APIKeyID
	origPrefix := depA2.GatewayAccess.APIKeyPrefix
	reconf, err := svc.ReconfigureDeployment(ctx, depA2.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"max_model_len": 32768},
	}, "https://panel.example.com", "admin")
	if err != nil {
		t.Fatalf("保密钥原位重建失败: %v", err)
	}
	if !reconf.Restarted || !reconf.PreservedAPIKey {
		t.Fatalf("预期 restarted=true 且 preserved_api_key=true: %+v", reconf)
	}
	if reconf.Deployment.GatewayAccess.APIKeyID == nil || *reconf.Deployment.GatewayAccess.APIKeyID != origKeyID || reconf.Deployment.GatewayAccess.APIKeyPrefix != origPrefix {
		t.Fatalf("原位重建未保留原专属密钥: old=%s/%s new=%+v", origKeyID, origPrefix, reconf.Deployment.GatewayAccess)
	}

	// 重签密钥与幂等停服
	rotated, err := svc.RotateDeploymentKey(ctx, reconf.Deployment.ID, true, "https://panel.example.com", "admin")
	if err != nil || rotated.GatewayAccess.APIKey == nil || *rotated.GatewayAccess.APIKeyID == origKeyID {
		t.Fatalf("重签密钥失败: err=%v out=%+v", err, rotated)
	}
	stop1, err := svc.StopDeployment(ctx, depH3.ID, "admin")
	if err != nil || stop1.CurrentStatus != "stopped" || stop1.AlreadyStopped {
		t.Fatalf("首次停服异常: err=%v res=%+v", err, stop1)
	}
	stop2, err := svc.StopDeployment(ctx, depH3.ID, "admin")
	if err != nil || !stop2.AlreadyStopped {
		t.Fatalf("二次幂等停服异常: err=%v res=%+v", err, stop2)
	}
	if len(execStub.calls) == 0 {
		t.Fatal("预期远端执行器已接收部署与探针指令")
	}
}

func TestCustomImportCRUDAndNegativeInterceptionsHTTP(t *testing.T) {
	_, store, _, tok, _, router := setupTestEnv(t, core.ModeSimulation)
	insertTestNode(t, store, "node-t4", "T4 入门卡", "T4", 16.0, 195.0, "simulation", "2026-12-09T00:00:00Z")

	doReq := func(method, path string, body any, withAuth bool) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Content-Type", "application/json")
		if withAuth {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 反向 1：未携带认证令牌必须拦截 401
	if w := doReq(http.MethodGet, "/api/recipes", nil, false); w.Code != http.StatusUnauthorized {
		t.Fatalf("未授权访问预期 401，实际 %d", w.Code)
	}

	// 正向：列出 55 款模型返回 200
	if w := doReq(http.MethodGet, "/api/recipes", nil, true); w.Code != http.StatusOK {
		t.Fatalf("GET /api/recipes 预期 200，实际 %d: %s", w.Code, w.Body.String())
	}

	// 反向 2：禁止编辑或删除官方内置配方（返回 400）
	if w := doReq(http.MethodDelete, "/api/recipes/model-minimax-h3", nil, true); w.Code != http.StatusBadRequest {
		t.Fatalf("删除官方内置配方预期 400，实际 %d", w.Code)
	}
	if w := doReq(http.MethodPatch, "/api/recipes/model-minimax-h3", map[string]any{"name": "篡改名称"}, true); w.Code != http.StatusBadRequest {
		t.Fatalf("编辑官方内置配方预期 400，实际 %d", w.Code)
	}

	// 反向 3：T4 16GB 部署 72GB 大模型不带 force_override 必须 400 硬拦截
	if w := doReq(http.MethodPost, "/api/recipes/deploy", map[string]any{"recipe_id": "model-qwen4-35b-a3b-uncensored"}, true); w.Code != http.StatusBadRequest {
		t.Fatalf("爆显存部署预期 400 硬拦截，实际 %d: %s", w.Code, w.Body.String())
	}

	// 正向导入自定义配方 → 导出脱敏校验 → 部署 → 引用期间删除拒 409 → 停服后删除成功
	impW := doReq(http.MethodPost, "/api/recipes/import", map[string]any{
		"name":              "自定义轻量测试模型",
		"category":          "llm",
		"estimated_vram_gb": 8.0,
		"estimated_disk_gb": 12.0,
		"workflow_json": map[string]any{
			"engine":   "vllm",
			"model_id": "org/tiny-test",
			"port":     8000,
			"api_key":  "FAKE-SECRET-TEST-ONLY",
		},
	}, true)
	if impW.Code != http.StatusCreated {
		t.Fatalf("导入自定义配方预期 201，实际 %d: %s", impW.Code, impW.Body.String())
	}
	var created RecipeOut
	_ = json.Unmarshal(impW.Body.Bytes(), &created)

	expW := doReq(http.MethodGet, "/api/recipes/"+created.ID+"/export", nil, true)
	if expW.Code != http.StatusOK || strings.Contains(expW.Body.String(), "FAKE-SECRET-TEST-ONLY") {
		t.Fatalf("导出配方必须成功且脱敏敏感键: code=%d body=%s", expW.Code, expW.Body.String())
	}

	depW := doReq(http.MethodPost, "/api/recipes/deploy", map[string]any{"recipe_id": created.ID}, true)
	if depW.Code != http.StatusCreated {
		t.Fatalf("部署自定义配方预期 201，实际 %d: %s", depW.Code, depW.Body.String())
	}
	var dep RecipeDeploymentOut
	_ = json.Unmarshal(depW.Body.Bytes(), &dep)

	// 反向 4：存在活跃部署时删除自定义配方必须 409 拦截
	if delBusy := doReq(http.MethodDelete, "/api/recipes/"+created.ID, nil, true); delBusy.Code != http.StatusConflict {
		t.Fatalf("存在活跃部署时删除配方预期 409，实际 %d", delBusy.Code)
	}

	// 反向 5：超 512 字符 voice 热调必须 400 拦截
	if goodTune := doReq(http.MethodPatch, "/api/recipes/deployments/"+dep.ID+"/tuning", map[string]any{"voice": strings.Repeat("弦", 512)}, true); goodTune.Code != http.StatusOK {
		t.Fatalf("512 个中文字符的音色描述预期 200，实际 %d", goodTune.Code)
	}
	if badTune := doReq(http.MethodPatch, "/api/recipes/deployments/"+dep.ID+"/tuning", map[string]any{"voice": strings.Repeat("弦", 513)}, true); badTune.Code != http.StatusBadRequest {
		t.Fatalf("超 512 字符 voice 预期 400，实际 %d", badTune.Code)
	}

	// 停服后再删除自定义配方成功 200
	if stopW := doReq(http.MethodPost, "/api/recipes/deployments/"+dep.ID+"/stop", nil, true); stopW.Code != http.StatusOK {
		t.Fatalf("停服预期 200，实际 %d", stopW.Code)
	}
	if delOK := doReq(http.MethodDelete, "/api/recipes/"+created.ID, nil, true); delOK.Code != http.StatusOK {
		t.Fatalf("停服后删除自定义配方预期 200，实际 %d: %s", delOK.Code, delOK.Body.String())
	}
}
