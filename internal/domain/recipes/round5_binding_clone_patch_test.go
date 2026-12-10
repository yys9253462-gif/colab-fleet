package recipes

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestDedicatedKeyAllowedModelsBindingRotateAndReconfigure 验证部署专属密钥自动绑定模型、重配智能同步、尊重手工放开与重签继承。
func TestDedicatedKeyAllowedModelsBindingRotateAndReconfigure(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	insertTestNode(t, store, "node-r5-bind", "白名单联动卡", "G4-Blackwell-96GB", 96.0, 195.0, "simulation", core.UTCNowISO())

	readKeyPolicy := func(keyID string) ([]string, string) {
		var rawAllowed, exp string
		if err := store.SQL.QueryRowContext(
			ctx,
			`SELECT COALESCE(allowed_models_json, '[]'), COALESCE(expires_at, '') FROM gateway_keys WHERE id = ?`,
			keyID,
		).Scan(&rawAllowed, &exp); err != nil {
			t.Fatalf("读取密钥 %s 策略失败: %v", keyID, err)
		}
		var list []string
		_ = json.Unmarshal([]byte(rawAllowed), &list)
		return list, exp
	}

	// 1. 一键部署默认自动绑定 allowed_models=[dep.ModelName]
	nodeID := "node-r5-bind"
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-fp8",
		NodeID:   &nodeID,
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("部署模型失败: %v", err)
	}
	keyID := *dep.GatewayAccess.APIKeyID
	allowed1, _ := readKeyPolicy(keyID)
	if !slices.Equal(allowed1, []string{dep.ModelName}) {
		t.Fatalf("一键部署专属密钥应自动绑定 [%s]，实际 %v", dep.ModelName, allowed1)
	}

	// 2. 重配切换模型名（A -> B）：原密钥单绑定旧模型，必须自动同步更新为新模型 B
	reconf1, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"model_id": "Qwen/Qwen3-8B-Instruct-V2"},
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("重配切换模型失败: %v", err)
	}
	allowed2, _ := readKeyPolicy(keyID)
	if !slices.Equal(allowed2, []string{"Qwen/Qwen3-8B-Instruct-V2"}) {
		t.Fatalf("原单绑定专属密钥在重配切模型后应同步更新为 [Qwen/Qwen3-8B-Instruct-V2]，实际 %v", allowed2)
	}

	// 3. 重签专属密钥（旧密钥当前单绑定 B 并设过期时间）→ 新密钥必须原封继承 B 与过期时间
	const testExp = "2099-09-09T00:00:00Z"
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET expires_at = ? WHERE id = ?`, testExp, keyID); err != nil {
		t.Fatalf("写入测试过期时间失败: %v", err)
	}
	rot1, err := svc.RotateDeploymentKey(ctx, reconf1.Deployment.ID, true, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("第 1 次重签密钥失败: %v", err)
	}
	rotKeyID := *rot1.GatewayAccess.APIKeyID
	allowedRot1, expRot1 := readKeyPolicy(rotKeyID)
	if !slices.Equal(allowedRot1, []string{"Qwen/Qwen3-8B-Instruct-V2"}) || expRot1 != testExp {
		t.Fatalf("重签密钥未原封继承白名单或过期时间: allowed=%v exp=%q", allowedRot1, expRot1)
	}

	// 4. 模拟用户手工放开白名单为空 [] → 再次重配切换模型 B -> C 必须尊重空 [] 绝不回写，且再次重签依然继承空 []
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET allowed_models_json = '[]' WHERE id = ?`, rotKeyID); err != nil {
		t.Fatalf("清空密钥白名单失败: %v", err)
	}
	reconf2, err := svc.ReconfigureDeployment(ctx, rot1.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"model_id": "Qwen/Qwen3-8B-Instruct-V3"},
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("用户放开白名单后重配失败: %v", err)
	}
	allowedAfterOpen, _ := readKeyPolicy(rotKeyID)
	if len(allowedAfterOpen) != 0 {
		t.Fatalf("用户手工放开为空 [] 后重配切模型不得回写白名单，实际 %v", allowedAfterOpen)
	}
	rot2, err := svc.RotateDeploymentKey(ctx, reconf2.Deployment.ID, true, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("第 2 次重签失败: %v", err)
	}
	allowedRot2, expRot2 := readKeyPolicy(*rot2.GatewayAccess.APIKeyID)
	if len(allowedRot2) != 0 || expRot2 != testExp {
		t.Fatalf("用户放开为空 [] 后重签应忠实继承空 [] 与过期时间: allowed=%v exp=%q", allowedRot2, expRot2)
	}
}

// TestCloneCustomNameAndPatchWorkflowJSON 验证克隆支持空体与自定义名，PATCH 支持校验并编辑自定义配方 workflow_json 且严护内置配方。
func TestCloneCustomNameAndPatchWorkflowJSON(t *testing.T) {
	_, _, _, token, _, router := setupTestEnv(t, core.ModeSimulation)

	doReq := func(method, path string, rawBody []byte) *httptest.ResponseRecorder {
		var bodyReader *bytes.Reader
		if rawBody != nil {
			bodyReader = bytes.NewReader(rawBody)
		} else {
			bodyReader = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, bodyReader)
		req.Header.Set("Authorization", "Bearer "+token)
		if rawBody != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 克隆兼容无请求体（沿用默认「（自定义副本）」后缀）
	recEmptyClone := doReq(http.MethodPost, "/api/recipes/model-qwen4-35b-a3b-fp8/clone", nil)
	if recEmptyClone.Code != http.StatusCreated {
		t.Fatalf("空体克隆应向下兼容返回 201，实际 %d body=%s", recEmptyClone.Code, recEmptyClone.Body.String())
	}
	var emptyRes RecipeCloneResponse
	_ = json.Unmarshal(recEmptyClone.Body.Bytes(), &emptyRes)
	if !strings.Contains(emptyRes.Recipe.Name, "（自定义副本）") {
		t.Fatalf("空体克隆应保留默认后缀「（自定义副本）」，实际 %q", emptyRes.Recipe.Name)
	}

	// 2. 克隆传入自定义 name：优先精确采用自定义名称，重名时自动递增 #2
	recNamed1 := doReq(http.MethodPost, "/api/recipes/model-qwen4-35b-a3b-fp8/clone", []byte(`{"name":"我的低延迟微调版"}`))
	if recNamed1.Code != http.StatusCreated {
		t.Fatalf("自定义名称克隆应返 201，实际 %d body=%s", recNamed1.Code, recNamed1.Body.String())
	}
	var namedRes1 RecipeCloneResponse
	_ = json.Unmarshal(recNamed1.Body.Bytes(), &namedRes1)
	if namedRes1.Recipe.Name != "我的低延迟微调版" {
		t.Fatalf("传入非空 name 必须优先采用原名，实际 %q", namedRes1.Recipe.Name)
	}

	recNamed2 := doReq(http.MethodPost, "/api/recipes/model-qwen4-35b-a3b-fp8/clone", []byte(`{"name":"我的低延迟微调版"}`))
	if recNamed2.Code != http.StatusCreated {
		t.Fatalf("同名二次克隆应自动去重返 201，实际 %d body=%s", recNamed2.Code, recNamed2.Body.String())
	}
	var namedRes2 RecipeCloneResponse
	_ = json.Unmarshal(recNamed2.Body.Bytes(), &namedRes2)
	if namedRes2.Recipe.Name != "我的低延迟微调版 #2" {
		t.Fatalf("同名克隆应安全递增 #2，实际 %q", namedRes2.Recipe.Name)
	}

	// 3. PATCH workflow_json 对官方内置配方铁血拒绝 400
	recBuiltinWF := doReq(http.MethodPatch, "/api/recipes/model-qwen4-35b-a3b-fp8", []byte(`{"workflow_json":{"engine":"vllm","port":8088}}`))
	if recBuiltinWF.Code != http.StatusBadRequest {
		t.Fatalf("修改官方内置配方 workflow_json 应返 400，实际 %d body=%s", recBuiltinWF.Code, recBuiltinWF.Body.String())
	}

	// 4. PATCH workflow_json 对自定义副本校验合法性并完整更新 workflow_json 与 extracted_params
	customID := namedRes1.Recipe.ID
	recBadEmptyWF := doReq(http.MethodPatch, "/api/recipes/"+customID, []byte(`{"workflow_json":{}}`))
	if recBadEmptyWF.Code != http.StatusBadRequest {
		t.Fatalf("空对象 workflow_json 应返 400，实际 %d", recBadEmptyWF.Code)
	}
	recBadPortWF := doReq(http.MethodPatch, "/api/recipes/"+customID, []byte(`{"workflow_json":{"engine":"vllm","port":70000}}`))
	if recBadPortWF.Code != http.StatusBadRequest {
		t.Fatalf("越界端口 workflow_json 应返 400，实际 %d", recBadPortWF.Code)
	}
	recGoodWF := doReq(http.MethodPatch, "/api/recipes/"+customID, []byte(`{
		"workflow_json": {
			"engine": "vllm",
			"model_id": "Qwen/Qwen3-8B-Custom",
			"port": 8089,
			"max_model_len": 65536,
			"quantization": "fp8",
			"start_command": "vllm serve {model_id} --port {port}"
		}
	}`))
	if recGoodWF.Code != http.StatusOK {
		t.Fatalf("合法更新自定义配方 workflow_json 应返 200，实际 %d body=%s", recGoodWF.Code, recGoodWF.Body.String())
	}
	var patched RecipeOut
	_ = json.Unmarshal(recGoodWF.Body.Bytes(), &patched)
	if toString(patched.WorkflowJSON["model_id"]) != "Qwen/Qwen3-8B-Custom" || extractIntParam(nil, patched.WorkflowJSON, "port", 0) != 8089 {
		t.Fatalf("workflow_json 未成功落库回读: %+v", patched.WorkflowJSON)
	}
	if len(patched.ExtractedParams) == 0 {
		t.Fatal("更新 workflow_json 后应同步重新抽取 extracted_params")
	}
}
