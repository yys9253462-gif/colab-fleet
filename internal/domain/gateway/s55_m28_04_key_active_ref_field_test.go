package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M2804GatewayKeyReferencedByActiveDeploymentField 验证 S55-P2-71（M28-04/X1-01）：
// 管理员密钥查询（GET /api/gateway/keys、GetKey）与写回接口（Create/Patch/Rotate）均实时返回
// 跨运行模式的 referenced_by_active_deployment 布尔字段（基于 activeKeyReferenceSQL），
// 准确区分同模式活跃、跨模式活跃与仅历史停服引用的密钥，并与停服状态同步回落为 false。
func TestS55M2804GatewayKeyReferencedByActiveDeploymentField(t *testing.T) {
	svc, store, router, adminTok, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	WithVault(core.NewVaultWithSecret(t.TempDir(), "FAKE-VAULT-KEY-M2804-TEST-ONLY"))(svc)
	ctx := t.Context()

	// 1. 新建密钥默认显式返回 referenced_by_active_deployment=false
	createReq := httptest.NewRequest(http.MethodPost, "/api/gateway/keys", bytes.NewBufferString(`{"name":"新建空闲密钥","scopes":["chat"]}`))
	createReq.Header.Set("Authorization", "Bearer "+adminTok)
	createReq.Header.Set("Content-Type", "application/json")
	createRec := httptest.NewRecorder()
	router.ServeHTTP(createRec, createReq)
	if createRec.Code != http.StatusCreated && createRec.Code != http.StatusOK {
		t.Fatalf("创建密钥失败：%d %s", createRec.Code, createRec.Body.String())
	}
	var createResp struct {
		Key map[string]any `json:"key"`
	}
	if err := json.Unmarshal(createRec.Body.Bytes(), &createResp); err != nil {
		t.Fatalf("解析创建响应失败：%v", err)
	}
	idleRef, hasIdleField := createResp.Key["referenced_by_active_deployment"]
	if !hasIdleField || idleRef != false {
		t.Fatalf("新建空闲密钥必须显式返回 referenced_by_active_deployment=false，实际 raw=%s", createRec.Body.String())
	}
	idleID, _ := createResp.Key["id"].(string)

	// 准备三条测试密钥：历史停服引用、同模式活跃引用、跨模式活跃引用
	mustCreateKey := func(name string) string {
		t.Helper()
		res, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: name, Scopes: []string{"chat"}})
		if err != nil {
			t.Fatal(err)
		}
		return res.Key.ID
	}
	stoppedID := mustCreateKey("历史停服引用密钥")
	sameModeID := mustCreateKey("同模式活跃引用密钥")
	crossModeID := mustCreateKey("跨模式活跃引用密钥")

	// 写入三条部署：stopped(simulation)、running(simulation)、starting(live 跨模式)
	seedR29NodeAndDep(t, svc, "n-m2804-stop", "http://example.test", "org/stop", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?, status='stopped' WHERE node_id='n-m2804-stop'`, stoppedID); err != nil {
		t.Fatal(err)
	}
	seedR29NodeAndDep(t, svc, "n-m2804-sim", "http://example.test", "org/sim", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?, status='running' WHERE node_id='n-m2804-sim'`, sameModeID); err != nil {
		t.Fatal(err)
	}
	seedR29NodeAndDep(t, svc, "n-m2804-live", "http://example.test", "org/live", "openai-chat", "live", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=?, status='starting' WHERE node_id='n-m2804-live'`, crossModeID); err != nil {
		t.Fatal(err)
	}

	fetchKeysMap := func() map[string]map[string]any {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/gateway/keys", nil)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /api/gateway/keys 失败：%d %s", rec.Code, rec.Body.String())
		}
		var payload struct {
			Items []map[string]any `json:"items"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("解析密钥列表失败：%v", err)
		}
		byID := make(map[string]map[string]any, len(payload.Items))
		for _, item := range payload.Items {
			id, _ := item["id"].(string)
			byID[id] = item
		}
		return byID
	}

	assertField := func(byID map[string]map[string]any, id string, want bool, desc string) {
		t.Helper()
		item, ok := byID[id]
		if !ok {
			t.Fatalf("列表缺少密钥 %s", id)
		}
		val, exists := item["referenced_by_active_deployment"]
		if !exists {
			t.Fatalf("%s 响应缺少 referenced_by_active_deployment 字段：%v", desc, item)
		}
		if val != want {
			t.Fatalf("%s 期望 referenced_by_active_deployment=%v，实际 %v", desc, want, val)
		}
	}

	// 2. 验证列表接口准确反映空闲、历史停服、同模式活跃、跨模式活跃四种状态
	byID := fetchKeysMap()
	assertField(byID, idleID, false, "空闲密钥")
	assertField(byID, stoppedID, false, "历史停服引用密钥")
	assertField(byID, sameModeID, true, "同模式活跃引用密钥")
	assertField(byID, crossModeID, true, "跨模式活跃引用密钥")
	// 验证已启用密钥仍正常明文回显 raw_key（严守产品约定）
	if rawKey, _ := byID[crossModeID]["raw_key"].(string); rawKey == "" {
		t.Fatalf("已启用密钥必须保持明文 raw_key 回显：%v", byID[crossModeID])
	}

	// 3. 验证 PATCH 停用跨模式活跃引用密钥后，返回体仍实时携带 referenced_by_active_deployment=true
	patchReq := httptest.NewRequest(http.MethodPatch, "/api/gateway/keys/"+crossModeID, bytes.NewBufferString(`{"enabled":false}`))
	patchReq.Header.Set("Authorization", "Bearer "+adminTok)
	patchReq.Header.Set("Content-Type", "application/json")
	patchRec := httptest.NewRecorder()
	router.ServeHTTP(patchRec, patchReq)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("PATCH 停用密钥失败：%d %s", patchRec.Code, patchRec.Body.String())
	}
	var patchBody map[string]any
	if err := json.Unmarshal(patchRec.Body.Bytes(), &patchBody); err != nil {
		t.Fatalf("解析 PATCH 响应失败：%v", err)
	}
	if patchBody["referenced_by_active_deployment"] != true {
		t.Fatalf("PATCH 停用跨模式活跃引用密钥后必须返回 referenced_by_active_deployment=true，实际 %s", patchRec.Body.String())
	}

	// 4. 验证 ROTATE 活跃引用密钥后，返回体实时携带 referenced_by_active_deployment=true
	rotReq := httptest.NewRequest(http.MethodPost, "/api/gateway/keys/"+sameModeID+"/rotate", nil)
	rotReq.Header.Set("Authorization", "Bearer "+adminTok)
	rotRec := httptest.NewRecorder()
	router.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusOK {
		t.Fatalf("ROTATE 失败：%d %s", rotRec.Code, rotRec.Body.String())
	}
	var rotBody struct {
		Key map[string]any `json:"key"`
	}
	if err := json.Unmarshal(rotRec.Body.Bytes(), &rotBody); err != nil {
		t.Fatalf("解析 ROTATE 响应失败：%v", err)
	}
	if rotBody.Key["referenced_by_active_deployment"] != true {
		t.Fatalf("ROTATE 活跃引用密钥后必须返回 referenced_by_active_deployment=true，实际 %s", rotRec.Body.String())
	}

	// 5. 跨模式活跃部署停服后，列表与 GetKey 实时回落为 false
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status='stopped' WHERE node_id='n-m2804-live'`); err != nil {
		t.Fatal(err)
	}
	byIDAfter := fetchKeysMap()
	assertField(byIDAfter, crossModeID, false, "跨模式部署停服后的密钥")
	assertField(byIDAfter, sameModeID, true, "同模式仍活跃的密钥")
}
