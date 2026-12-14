// 包 recipes 阶段二修复正反向单元测试：gpu_layers 兼容、自定义 start_command、视频/音频预设、
// HF 环境变量透传、同卡已占显存扣除护栏、原地重建护栏与换端口停旧进程、重签密钥真实作用域、
// 精确日志隔离、温度写回、进程退出自动标 failed、启动态后台巡检器及 VRAM 矩阵 recipe_id 联动。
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
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestPhase2GGUFLayersCustomStartCommandHFEnvAndClientPresets(t *testing.T) {
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	// 1. GGUFAdapter 同时兼容 gpu_layers 与 ngl（ngl 优先）
	ggufRec := RecipeOut{
		ID: "rec-gguf-layers", Name: "GGUF 兼容测试", Category: "llm", Builtin: false,
		ModelRepo: "org/test-gguf",
		WorkflowJSON: map[string]any{
			"engine": "llama-server", "model_id": "org/test-gguf", "gpu_layers": 42, "port": 8001,
		},
	}
	s1, err := RenderDeployScript(ggufRec, nil, "")
	if err != nil || !strings.Contains(s1, `NEXUS_GGUF_NGL="42"`) {
		t.Fatalf("GGUFAdapter 未识别 workflow_json.gpu_layers=42: err=%v", err)
	}
	s2, err := RenderDeployScript(ggufRec, map[string]any{"ngl": 64}, "")
	if err != nil || !strings.Contains(s2, `NEXUS_GGUF_NGL="64"`) {
		t.Fatalf("GGUFAdapter 未优先采用显式参数 ngl=64: err=%v", err)
	}

	// 2. 自定义配方 start_command 安全渲染 + HF_ENDPOINT/HF_TOKEN 透传
	t.Setenv("HF_ENDPOINT", "https://hf-mirror.example.test")
	t.Setenv("HF_TOKEN", "FAKE-HF-ENV-TEST-ONLY")
	insertTestNode(t, store, "node-g4-c", "G4测试卡", "G4-Blackwell-96GB", 96.0, 236.0, "live", "2026-12-09T00:00:00Z")

	customRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "自定义 SGLang 服务",
		Category:        "custom",
		EstimatedVRAMGB: 12.0,
		EstimatedDiskGB: 20.0,
		WorkflowJSON: map[string]any{
			"start_command": "python3 -m sglang.launch_server --model-path {model_id} --port {port}",
			"model_id":      "org/custom-sglang",
			"port":          8015,
		},
	}, "admin")
	if err != nil {
		t.Fatalf("导入自定义 start_command 配方失败: %v", err)
	}
	if ResolveAdapter(customRec).EngineKind() != "custom" {
		t.Fatalf("含自定义 start_command 配方应匹配 CustomAdapter，实际 %s", ResolveAdapter(customRec).EngineKind())
	}

	depCustom, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: customRec.ID}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("部署自定义 start_command 配方失败: %v", err)
	}
	if depCustom.EngineType != "custom" {
		t.Fatalf("自定义部署 EngineType 应为 custom，实际 %s", depCustom.EngineType)
	}
	lastCmd := execStub.calls[len(execStub.calls)-1]
	if strings.Contains(lastCmd, "FAKE-HF-ENV-TEST-ONLY") {
		t.Fatal("第三方镜像不应附带令牌")
	}
	for _, needle := range []string{"${NEXUS_RUN_DIR}/nexus_custom_runner_8015.sh", "${NEXUS_RUN_DIR}/nexus_custom_8015.log", "sglang.launch_server", "https://hf-mirror.example.test"} {
		if !strings.Contains(lastCmd, needle) {
			t.Fatalf("自定义部署下发脚本缺少 %s", needle)
		}
	}

	// 3. 验证视频与音频部署返回非空实用 client_presets
	insertTestNode(t, store, "node-g4-vid", "G4视频卡", "G4-Blackwell-96GB", 96.0, 236.0, "live", "2026-12-09T00:01:00Z")
	insertTestNode(t, store, "node-g4-aud", "G4音频卡", "G4-Blackwell-96GB", 96.0, 236.0, "live", "2026-12-09T00:02:00Z")
	depVid, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("部署视频模型失败: %v", err)
	}
	if depVid.GatewayAccess == nil || len(depVid.GatewayAccess.ClientPresets) == 0 {
		t.Fatal("视频部署 GatewayAccess.ClientPresets 不应为空")
	}
	depAud, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-music3"}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("部署音频模型失败: %v", err)
	}
	if depAud.GatewayAccess == nil || len(depAud.GatewayAccess.ClientPresets) == 0 {
		t.Fatal("音频部署 GatewayAccess.ClientPresets 不应为空")
	}
}

func TestPhase2OccupiedVRAMGuardReconfigurePortSwitchAndRotateScopes(t *testing.T) {
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	// 单张 24GB L4（92% 安全上限 = 22.08 GB）
	insertTestNode(t, store, "node-l4", "L4 单卡", "L4", 24.0, 195.0, "live", "2026-12-09T00:00:00Z")

	rec14, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "14GB 轻量模型", Category: "video", EstimatedVRAMGB: 14.0, EstimatedDiskGB: 20.0,
		WorkflowJSON: map[string]any{"engine": "diffusers-video", "model_id": "org/vid-14g", "port": 8200},
	}, "admin")
	if err != nil {
		t.Fatalf("导入 14GB 模型失败: %v", err)
	}
	rec12, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "12GB 轻量模型", Category: "llm", EstimatedVRAMGB: 12.0, EstimatedDiskGB: 20.0,
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/llm-12g", "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatalf("导入 12GB 模型失败: %v", err)
	}

	// 第一次部署 14GB → 成功（剩余安全显存 22.08 - 14 = 8.08 GB）
	dep14, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec14.ID}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("首次部署 14GB 失败: %v", err)
	}

	// 反向校验 1：同卡再部署 12GB 模型不带 force_override 必须触发 ErrVRAMBlocked（12 > 8.08）
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec12.ID}, "https://gw.example.test", "admin"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("扣除同卡已占显存后超限必须返回 ErrVRAMBlocked，实际 %v", err)
	}

	// 强行覆盖 force_override=true 可放行（同时制造双活跃部署场景）
	dep12, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec12.ID, ForceOverride: true}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("带 force_override=true 强行部署失败: %v", err)
	}

	// 反向校验 2：此时原地重配 dep12（不带 force_override），因同卡另一活跃部署 dep14 占 14GB，必须拦截 ErrVRAMBlocked
	if _, err := svc.ReconfigureDeployment(ctx, dep12.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"port": 8008},
	}, "https://gw.example.test", "admin"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("原地重配在同卡剩余显存不足时必须返回 ErrVRAMBlocked，实际 %v", err)
	}

	// 停掉 dep14 后，dep12 原地重配并更换端口 8000 -> 8008：验证先清理旧端口 8000 再启动新端口 8008
	if _, err := svc.StopDeployment(ctx, dep14.ID, "admin"); err != nil {
		t.Fatalf("停服 dep14 失败: %v", err)
	}
	beforeCalls := len(execStub.calls)
	reconf, err := svc.ReconfigureDeployment(ctx, dep12.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"port": 8008},
	}, "https://gw.example.test", "admin")
	if err != nil || !reconf.Restarted {
		t.Fatalf("换端口原地重建失败: err=%v res=%+v", err, reconf)
	}
	newCalls := execStub.calls[beforeCalls:]
	if len(newCalls) < 2 || !strings.Contains(newCalls[0], "8000") || !strings.Contains(newCalls[1], `NEXUS_VLLM_PORT="8008"`) {
		t.Fatalf("换端口重建未先停旧端口 8000 再启新端口 8008，实际调用序列长度=%d", len(newCalls))
	}

	// 3. RotateDeploymentKey 校验真实视频协议作用域（即便自定义配方记录后来缺失也不退化为 chat）
	_, _ = store.SQL.Exec(`UPDATE recipe_deployments SET status = 'running' WHERE id = ?`, dep14.ID)
	_, _ = store.SQL.Exec(`DELETE FROM recipes WHERE id = ?`, rec14.ID)
	rotated, err := svc.RotateDeploymentKey(ctx, dep14.ID, true, "https://gw.example.test", "admin")
	if err != nil || rotated.GatewayAccess == nil || rotated.GatewayAccess.APIKeyID == nil {
		t.Fatalf("重签视频部署密钥失败: err=%v", err)
	}
	var scopesJSON string
	if err := store.SQL.QueryRow(`SELECT scopes_json FROM gateway_keys WHERE id = ?`, *rotated.GatewayAccess.APIKeyID).Scan(&scopesJSON); err != nil {
		t.Fatalf("读取重签密钥作用域失败: %v", err)
	}
	if !strings.Contains(scopesJSON, `"videos"`) {
		t.Fatalf("视频部署重签密钥必须保留 videos 作用域，实际 %s", scopesJSON)
	}
}

func TestPhase2TelemetryLogIsolationTempCallbackAutoFailAndStartingWatcher(t *testing.T) {
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	insertTestNode(t, store, "node-watch", "巡检旗舰卡", "G4-Blackwell-96GB", 96.0, 236.0, "live", "2026-12-09T00:00:00Z")
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "https://gw.example.test", "admin")
	if err != nil {
		t.Fatalf("部署视频模型失败: %v", err)
	}
	if dep.Status != "starting" {
		t.Fatalf("live 模式刚部署状态应为 starting，实际 %s", dep.Status)
	}

	// 1. 进程退出时探针必须传精确 ExpectedLogFile 并自动回写 status='failed'
	execStub.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0\n__NEXUS_LOG_START__\nCUDA error: OOM\n__NEXUS_LOG_END__\n__NEXUS_GPU__:97887, 1024, 0, 39\n"
	liveFail, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil || liveFail.Stage != "failed" {
		t.Fatalf("进程退出应判 stage=failed: res=%+v err=%v", liveFail, err)
	}
	probeCmd := execStub.calls[len(execStub.calls)-1]
	if !strings.Contains(probeCmd, "EXPECTED_LOG='nexus_mm_8200.log'") {
		t.Fatalf("探针未传入精确 ExpectedLogFile=nexus_mm_8200.log")
	}
	var gotTemp float64
	if err := store.Reader().QueryRow("SELECT gpu_temperature_c FROM pool_nodes WHERE id=?", dep.NodeID).Scan(&gotTemp); err != nil || gotTemp != 39 {
		t.Fatalf("探针温度写入异常：%v %v", gotTemp, err)
	}
	var dbStatus string
	_ = store.SQL.QueryRow(`SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&dbStatus)
	if dbStatus != "failed" {
		t.Fatalf("探针检出进程退出后未自动回写 status=failed，实际 %s", dbStatus)
	}
	var keyEnabled int
	_ = store.SQL.QueryRow(`SELECT k.enabled FROM gateway_keys k JOIN recipe_deployments d ON d.api_key_id = k.id WHERE d.id = ?`, dep.ID).Scan(&keyEnabled)
	if keyEnabled != 0 {
		t.Fatalf("部署判为失败后专属密钥仍启用")
	}

	// 2. 重置为 starting 后，验证 StartStartingWatcher 定时自动翻转成 running 并优雅退出
	_, _ = store.SQL.Exec(`UPDATE recipe_deployments SET status = 'starting' WHERE id = ?`, dep.ID)
	execStub.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + dep.ModelName + "\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nready\n__NEXUS_LOG_END__\n__NEXUS_GPU__:97887, 73000, 55, 44\n"

	watchCtx, cancel := context.WithCancel(ctx)
	svc.StartStartingWatcher(watchCtx, 25*time.Millisecond)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = store.SQL.QueryRow(`SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&dbStatus)
		if dbStatus == "running" {
			if err := store.Reader().QueryRow("SELECT gpu_temperature_c FROM pool_nodes WHERE id=?", dep.NodeID).Scan(&gotTemp); err != nil {
				t.Fatal(err)
			}
			if gotTemp == 44 {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	if dbStatus != "running" {
		t.Fatalf("StartStartingWatcher 未能自动将 starting 翻转为 running，当前状态 %s", dbStatus)
	}
	if gotTemp != 44.0 {
		t.Fatalf("巡检期间未更新最新显卡温度 44.0，实际 %.1f", gotTemp)
	}
}

func TestPhase2VRAMMatrixOptionalFieldsRecipeIDAndOriginHeaders(t *testing.T) {
	_, _, _, tok, _, router := setupTestEnv(t, core.ModeSimulation)

	doJSON := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		req.Header.Set("Content-Type", "application/json")
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. POST 空体 {} 不得吃 422，应使用默认值正常返回 200
	wEmpty := doJSON(http.MethodPost, "/api/recipes/vram-matrix", `{}`, nil)
	if wEmpty.Code != http.StatusOK {
		t.Fatalf("POST /api/recipes/vram-matrix 空体预期 200，实际 %d: %s", wEmpty.Code, wEmpty.Body.String())
	}

	// 2. POST 传 recipe_id 自动回填 35B 配方参数与 116GB 磁盘需求
	wRec := doJSON(http.MethodPost, "/api/recipes/vram-matrix", `{"recipe_id":"model-qwen4-35b-a3b-uncensored"}`, nil)
	if wRec.Code != http.StatusOK {
		t.Fatalf("带 recipe_id 核算显存矩阵失败: code=%d body=%s", wRec.Code, wRec.Body.String())
	}
	var mat VRAMMatrixResponse
	_ = json.Unmarshal(wRec.Body.Bytes(), &mat)
	if mat.Input.ModelParamsB < 30 || mat.EstimatedDiskGB < 100 {
		t.Fatalf("recipe_id 未自动回填模型参数与磁盘需求: %+v", mat.Input)
	}

	// 3. 反向校验：不存在的 recipe_id 必须返回 404
	if w404 := doJSON(http.MethodGet, "/api/recipes/vram-matrix?recipe_id=non-existent-recipe", "", nil); w404.Code != http.StatusNotFound {
		t.Fatalf("不存在 recipe_id 预期返 404，实际 %d", w404.Code)
	}

	// 4. 多级反代 X-Forwarded-Proto 逗号头解析测试
	if got := deriveOrigin("colab.example.test", "https, http"); got != "https://colab.example.test" {
		t.Fatalf("多级反代协议头未按 core.ResolveOriginFromHeaders 取首段: got=%q", got)
	}
}
