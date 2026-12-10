package recipes

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestRecipesListETag304AndMutationInvalidation(t *testing.T) {
	_, _, _, token, _, router := setupTestEnv(t, core.ModeSimulation)

	// 1. 首次请求 GET /api/recipes 应返回 200、弱 ETag 与 Cache-Control，且数量等于 ExpectedBuiltinCount（55）
	req1 := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	req1.Header.Set("Authorization", "Bearer "+token)
	rec1 := httptest.NewRecorder()
	router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("首次 GET /api/recipes 应返 200，实际 %d body=%s", rec1.Code, rec1.Body.String())
	}
	etag1 := rec1.Header().Get("ETag")
	cc1 := rec1.Header().Get("Cache-Control")
	if !strings.HasPrefix(etag1, `W/"recipes-`) || !strings.Contains(cc1, "no-cache") {
		t.Fatalf("缺少规范弱 ETag 或 Cache-Control 响应头: ETag=%q Cache-Control=%q", etag1, cc1)
	}
	var body1 struct {
		Total int `json:"total"`
	}
	_ = json.Unmarshal(rec1.Body.Bytes(), &body1)
	if body1.Total != catalog.ExpectedBuiltinCount {
		t.Fatalf("预期返回 %d 款内置配方，实际 %d", catalog.ExpectedBuiltinCount, body1.Total)
	}

	// 2. 携带 If-None-Match 命中弱 ETag 严返 304 Not Modified 且响应体严格为 0 字节
	req2 := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	req2.Header.Set("Authorization", "Bearer "+token)
	req2.Header.Set("If-None-Match", etag1)
	rec2 := httptest.NewRecorder()
	router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusNotModified {
		t.Fatalf("命中 ETag 应返 304，实际 %d body=%s", rec2.Code, rec2.Body.String())
	}
	if rec2.Body.Len() != 0 {
		t.Fatalf("304 响应体必须严格为空（0 字节），实际 %d 字节", rec2.Body.Len())
	}

	// 3. 按分类筛选（?category=audio）拥有独立 ETag，不得误命中全量 ETag
	reqCat := httptest.NewRequest(http.MethodGet, "/api/recipes?category=audio", nil)
	reqCat.Header.Set("Authorization", "Bearer "+token)
	reqCat.Header.Set("If-None-Match", etag1)
	recCat := httptest.NewRecorder()
	router.ServeHTTP(recCat, reqCat)
	if recCat.Code != http.StatusOK || recCat.Header().Get("ETag") == etag1 {
		t.Fatalf("不同分类查询不应误命中全量 ETag: code=%d etag=%q", recCat.Code, recCat.Header().Get("ETag"))
	}

	// 4. 变更配方（导入新自定义配方）后版本递增，旧 ETag 立即失效返回 200 与全新 ETag
	impBody := `{"name":"ETag失效验证模型","category":"custom","workflow_json":{"engine":"vllm","model_id":"org/etag-test","port":8000}}`
	reqImp := httptest.NewRequest(http.MethodPost, "/api/recipes/import", bytes.NewBufferString(impBody))
	reqImp.Header.Set("Authorization", "Bearer "+token)
	reqImp.Header.Set("Content-Type", "application/json")
	recImp := httptest.NewRecorder()
	router.ServeHTTP(recImp, reqImp)
	if recImp.Code != http.StatusCreated {
		t.Fatalf("导入配方失败: code=%d body=%s", recImp.Code, recImp.Body.String())
	}

	req3 := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	req3.Header.Set("Authorization", "Bearer "+token)
	req3.Header.Set("If-None-Match", etag1)
	rec3 := httptest.NewRecorder()
	router.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK {
		t.Fatalf("导入新配方后旧 ETag 必须失效并返 200，实际 %d", rec3.Code)
	}
	etag3 := rec3.Header().Get("ETag")
	if etag3 == "" || etag3 == etag1 {
		t.Fatalf("导入新配方后必须生成新 ETag，old=%q new=%q", etag1, etag3)
	}
}

func TestRecipesHandler500RedactsRawSQLErrorAndQueryBounds(t *testing.T) {
	// 1. 500 脱敏与常见底层约束映射验证：严禁泄露原始 SQL / 凭据 / 堆栈
	rawSQLErr := errors.New("sqlite3: SELECT * FROM recipes WHERE token='sk-secret1234567890' failed: syntax error")
	mapped500 := mapServiceError(rawSQLErr)
	var statusErr huma.StatusError
	if !errors.As(mapped500, &statusErr) || statusErr.GetStatus() != http.StatusInternalServerError {
		t.Fatalf("未知错误应映射为 500，实际 %v", mapped500)
	}
	msg500 := mapped500.Error()
	if strings.Contains(msg500, "SELECT") || strings.Contains(msg500, "sqlite3") || strings.Contains(msg500, "sk-secret") {
		t.Fatalf("500 响应泄露了底层原始错误或敏感凭据: %q", msg500)
	}

	if mappedBusy := mapServiceError(errors.New("database is locked (SQLITE_BUSY)")); !errors.As(mappedBusy, &statusErr) || statusErr.GetStatus() != http.StatusServiceUnavailable {
		t.Fatalf("SQLITE_BUSY 应映射为 503 中文提示，实际 %v", mappedBusy)
	}
	if mappedUniq := mapServiceError(errors.New("UNIQUE constraint failed: recipes.name")); !errors.As(mappedUniq, &statusErr) || statusErr.GetStatus() != http.StatusConflict {
		t.Fatalf("唯一约束错应映射为 409 中文提示，实际 %v", mappedUniq)
	}
	if mappedNoRows := mapServiceError(fmt.Errorf("wrap: %w", sql.ErrNoRows)); !errors.As(mappedNoRows, &statusErr) || statusErr.GetStatus() != http.StatusNotFound {
		t.Fatalf("sql.ErrNoRows 应映射为 404 中文提示，实际 %v", mappedNoRows)
	}

	// 2. HTTP 查询参数上下界校验（Limit 1~200、OlderThanDays 1~3650）
	_, _, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	reqBadLimit := httptest.NewRequest(http.MethodGet, "/api/recipes/deployments?limit=201", nil)
	reqBadLimit.Header.Set("Authorization", "Bearer "+token)
	recBadLimit := httptest.NewRecorder()
	router.ServeHTTP(recBadLimit, reqBadLimit)
	if recBadLimit.Code != http.StatusUnprocessableEntity {
		t.Fatalf("deployments limit=201 应被契约校验拦截 422，实际 %d", recBadLimit.Code)
	}

	reqBadPrune := httptest.NewRequest(http.MethodDelete, "/api/recipes/deployments/prune?older_than_days=4000", nil)
	reqBadPrune.Header.Set("Authorization", "Bearer "+token)
	recBadPrune := httptest.NewRecorder()
	router.ServeHTTP(recBadPrune, reqBadPrune)
	if recBadPrune.Code != http.StatusUnprocessableEntity {
		t.Fatalf("prune older_than_days=4000 应被契约校验拦截 422，实际 %d", recBadPrune.Code)
	}
}

func TestBuiltinASRRecipesDeployAndSimulationTelemetryWriteBack(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()

	// 插入 T4 16GB 演练卡，初始显存和算力利用率为 0
	insertTestNode(t, store, "node-t4-asr", "T4 语音转写卡", "T4-16GB", 16.0, 195.0, "simulation", core.UTCNowISO())

	for idx, recipeID := range []string{"model-whisper-large-v3-turbo", "model-funasr-sensevoice-small"} {
		nodeID := "node-t4-asr"
		port := 8090 + idx
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: recipeID,
			NodeID:   &nodeID,
			Params:   map[string]any{"port": port},
		}, "https://gw.example.test", "admin")
		if err != nil {
			t.Fatalf("部署内置语音转写配方 %s 失败: %v", recipeID, err)
		}
		if dep.TuningProtocol != string(catalog.ProtocolAudioTranscriptions) {
			t.Fatalf("内置 ASR %s 协议应为 audio-transcriptions，实际 %q", recipeID, dep.TuningProtocol)
		}
		if dep.GatewayAccess == nil || !strings.HasSuffix(dep.GatewayAccess.EndpointURL, "/v1/audio/transcriptions") || !strings.Contains(dep.GatewayAccess.PythonExample, "client.audio.transcriptions.create") {
			t.Fatalf("内置 ASR %s 网关接入信息异常: %+v", recipeID, dep.GatewayAccess)
		}
		if dep.RuntimeTuning.ThinkingMode != "" {
			t.Fatalf("内置 ASR %s 热调不应被 thinking_mode 污染: %+v", recipeID, dep.RuntimeTuning)
		}

		// 验证演练态探活同步回填 pool_nodes.vram_used_gb 与 gpu_util_percent，消除总览与在线模型口径割裂
		live, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
		if err != nil || !live.Ready || live.VRAMUsedGB == nil || live.GPUUtilPercent == nil {
			t.Fatalf("ASR %s 演练探活失败: err=%v live=%+v", recipeID, err, live)
		}
		var dbUsed, dbUtil float64
		if err := store.SQL.QueryRowContext(ctx, `SELECT vram_used_gb, gpu_util_percent FROM pool_nodes WHERE id = ?`, nodeID).Scan(&dbUsed, &dbUtil); err != nil {
			t.Fatalf("查询回写后的 pool_nodes 失败: %v", err)
		}
		if dbUsed != *live.VRAMUsedGB || dbUtil != *live.GPUUtilPercent || dbUsed <= 0 || dbUtil <= 0 {
			t.Fatalf("探活显存/利用率未强一致回填 pool_nodes: db=(%.2f, %.1f) live=(%.2f, %.1f)", dbUsed, dbUtil, *live.VRAMUsedGB, *live.GPUUtilPercent)
		}
	}
}

func TestZeroCoverageFunctionsPruneCloneAndCheckDeploymentHealth(t *testing.T) {
	ctx := context.Background()

	// 1. CloneRecipe 正反覆盖（含防重名递增与 ETag 版本号递增）
	svcSim, storeSim, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	revBefore := svcSim.CatalogRevision()
	c1, err := svcSim.CloneRecipe(ctx, "model-whisper-large-v3-turbo", "admin")
	if err != nil || !c1.OK || c1.Recipe.Builtin || c1.Recipe.ID == "model-whisper-large-v3-turbo" {
		t.Fatalf("首次克隆内置 ASR 失败: err=%v res=%+v", err, c1)
	}
	if svcSim.CatalogRevision() <= revBefore {
		t.Fatal("CloneRecipe 成功后必须递增目录版本号以刷新 ETag")
	}
	c2, err := svcSim.CloneRecipe(ctx, "model-whisper-large-v3-turbo", "admin")
	if err != nil || c2.Recipe.Name == c1.Recipe.Name {
		t.Fatalf("连续克隆未生成唯一防重名名称: name1=%q name2=%q err=%v", c1.Recipe.Name, c2.Recipe.Name, err)
	}
	if _, err := svcSim.CloneRecipe(ctx, "recipe-not-exists", "admin"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("克隆不存在配方应返 ErrNotFound，实际 %v", err)
	}

	// 2. PruneDeployments 正反覆盖（仅删超期 stopped/failed，铁血保护 running 与近 30 天记录）
	insertTestNode(t, storeSim, "node-prune", "清理测试卡", "T4-16GB", 16.0, 195.0, "simulation", core.UTCNowISO())
	oldTime := time.Now().UTC().Add(-45 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	recentTime := time.Now().UTC().Add(-2 * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	for _, row := range []struct{ id, status, ts string }{
		{"dep-old-stopped", "stopped", oldTime},
		{"dep-old-failed", "failed", oldTime},
		{"dep-old-running", "running", oldTime},
		{"dep-recent-stopped", "stopped", recentTime},
	} {
		_, err := storeSim.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, params_json, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol, runtime_tuning_json, mode, created_at
) VALUES (?, 'model-kokoro-82m', 'Kokoro', 'node-prune', '清理测试卡', ?, '{}', '[]', 'hexgrad/Kokoro-82M',
  'https://gw.test/v1', 'https://gw.test/v1/audio/speech', 'audio-speech', '{}', 'simulation', ?)`,
			row.id, row.status, row.ts)
		if err != nil {
			t.Fatalf("插入清理夹具 %s 失败: %v", row.id, err)
		}
	}
	if _, err := svcSim.PruneDeployments(ctx, 0, "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("older_than_days=0 应拒 ErrBadRequest，实际 %v", err)
	}
	if _, err := svcSim.PruneDeployments(ctx, 3651, "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("older_than_days=3651 应拒 ErrBadRequest，实际 %v", err)
	}
	pruneRes, err := svcSim.PruneDeployments(ctx, 30, "admin")
	if err != nil || !pruneRes.OK || pruneRes.DeletedCount != 2 || pruneRes.ProtectedActiveCount != 1 || pruneRes.RemainingCount != 2 {
		t.Fatalf("PruneDeployments 清理计数不符预期: err=%v res=%+v", err, pruneRes)
	}

	// 3. CheckDeploymentHealth 全状态分支覆盖（演练态 healthy、停服 node_offline、实盘 healthy 与 unreachable、404）
	hSim, err := svcSim.CheckDeploymentHealth(ctx, "dep-old-running")
	if err != nil || !hSim.Healthy || hSim.Status != "healthy" || hSim.HTTPStatus == nil || *hSim.HTTPStatus != 200 {
		t.Fatalf("演练态活跃部署 CheckDeploymentHealth 异常: err=%v res=%+v", err, hSim)
	}
	hStopped, err := svcSim.CheckDeploymentHealth(ctx, "dep-recent-stopped")
	if err != nil || hStopped.Healthy || hStopped.Status != "node_offline" {
		t.Fatalf("停服部署 CheckDeploymentHealth 应返 node_offline: err=%v res=%+v", err, hStopped)
	}
	if _, err := svcSim.CheckDeploymentHealth(ctx, "dep-ghost-404"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("不存在部署 CheckDeploymentHealth 应返 ErrNotFound，实际 %v", err)
	}

	svcLive, storeLive, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	insertTestNode(t, storeLive, "node-live-h", "实盘健康卡", "G4-Blackwell-96GB", 96.0, 195.0, "live", core.UTCNowISO())
	depLive, err := svcLive.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "admin")
	if err != nil {
		t.Fatalf("实盘部署失败: %v", err)
	}
	execStub.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + depLive.ModelName + "\n"
	hLiveOK, err := svcLive.CheckDeploymentHealth(ctx, depLive.ID)
	if err != nil || !hLiveOK.Healthy || hLiveOK.Status != "healthy" {
		t.Fatalf("实盘就绪部署 CheckDeploymentHealth 应返 healthy: err=%v res=%+v", err, hLiveOK)
	}
	execStub.failNext = true
	hLiveFail, err := svcLive.CheckDeploymentHealth(ctx, depLive.ID)
	if err != nil || hLiveFail.Healthy || hLiveFail.Status != "unreachable" {
		t.Fatalf("实盘探针异常时 CheckDeploymentHealth 应返 unreachable: err=%v res=%+v", err, hLiveFail)
	}
}
