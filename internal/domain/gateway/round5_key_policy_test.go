package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func seedSimNodeAndDep(t *testing.T, store *db.Store, nodeID, modelName, protocol string) {
	t.Helper()
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(`INSERT INTO pool_nodes (
		id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
		gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at
	) VALUES (?, ?, 'colab', 'G4-Blackwell-96GB', 96, 10, 195, 20, 10, 12.35, 'running', 'simulation', 0, 'http://127.0.0.1:8000', ?, ?, ?)`,
		nodeID, "节点-"+nodeID, now, now, now); err != nil {
		t.Fatalf("插入演练节点失败: %v", err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status, access_url, model_name,
		gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at
	) VALUES (?, 'r-sim', '演练模型', ?, ?, 'running', 'http://127.0.0.1:8000', ?, 'http://127.0.0.1/v1', 'http://127.0.0.1/v1', ?, 'simulation', ?)`,
		"dep-"+nodeID, nodeID, "节点-"+nodeID, modelName, protocol, now); err != nil {
		t.Fatalf("插入演练部署失败: %v", err)
	}
}

// TestGatewayKeyPolicyCRUDRotateAndMCPReadScope 验证 mcp_read 作用域、allowed_models 与 expires_at 全生命周期及 RotateKey 继承。
func TestGatewayKeyPolicyCRUDRotateAndMCPReadScope(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r5_policy_crud.db")
	authSvc := auth.NewService(store, 24)
	adminTok, _, err := authSvc.SetupAdmin(ctx, "FAKE-GW-R5-CRUD-PASS-2026-TEST")
	if err != nil {
		t.Fatalf("初始化管理员失败: %v", err)
	}

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("网关第5轮策略测试", "test"))
	gateway.RegisterRoutes(api, svc, authSvc)

	doAdmin := func(method, path string, body any) *httptest.ResponseRecorder {
		var buf bytes.Buffer
		if body != nil {
			_ = json.NewEncoder(&buf).Encode(body)
		}
		req := httptest.NewRequest(method, path, &buf)
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. 创建仅含 mcp_read 作用域 + 去重白名单 + 带时区偏移 RFC3339 过期时间的密钥
	recCreate := doAdmin(http.MethodPost, "/api/gateway/keys", map[string]any{
		"name":           "只读监控代理密钥",
		"scopes":         []string{"mcp_read"},
		"allowed_models": []string{"Qwen/Qwen3-32B", "qwen/qwen3-32b", "  "},
		"expires_at":     "2099-12-31T23:59:59+08:00",
		"rate_limit_rpm": 30,
	})
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("创建 mcp_read 密钥应返 201，实际 %d body=%s", recCreate.Code, recCreate.Body.String())
	}
	var created gateway.GatewayKeyCreateResult
	if err := json.Unmarshal(recCreate.Body.Bytes(), &created); err != nil {
		t.Fatalf("反序列化创建响应失败: %v", err)
	}
	if !slices.Equal(created.Key.Scopes, []string{"mcp_read"}) {
		t.Fatalf("mcp_read 作用域保存异常: %+v", created.Key.Scopes)
	}
	if !slices.Equal(created.Key.AllowedModels, []string{"Qwen/Qwen3-32B"}) {
		t.Fatalf("allowed_models 未正确去重清洗: %+v", created.Key.AllowedModels)
	}
	if created.Key.ExpiresAt != "2099-12-31T15:59:59Z" || created.Key.IsExpired {
		t.Fatalf("expires_at 未归一化为 UTC 或过期判定异常: exp=%q is_expired=%v", created.Key.ExpiresAt, created.Key.IsExpired)
	}

	// 2. VerifyGatewayKeyAnyScope 对 ["mcp", "mcp_read"] 必须放行只读密钥，且不放行 ["mcp"] 完整写鉴权
	verified, err := svc.VerifyGatewayKeyAnyScope(ctx, created.RawKey, []string{"mcp", "mcp_read"})
	if err != nil || !slices.Equal(verified.Scopes, []string{"mcp_read"}) {
		t.Fatalf("mcp_read 密钥应通过 [mcp, mcp_read] 鉴权，实际 err=%v scopes=%v", err, verified.Scopes)
	}
	if _, err := svc.VerifyGatewayKey(ctx, created.RawKey, "mcp"); !errors.Is(err, gateway.ErrKeyScopeDenied) {
		t.Fatalf("仅 mcp_read 密钥申请完整 mcp 作用域应报 ErrKeyScopeDenied，实际 %v", err)
	}

	// 3. PATCH 指针语义：不传 allowed_models/expires_at 保持原值；传非法日期拒 400；传 [] 与 "" 清空放开
	recKeep := doAdmin(http.MethodPatch, "/api/gateway/keys/"+created.Key.ID, map[string]any{
		"name": "只读监控密钥-改名",
	})
	if recKeep.Code != http.StatusOK {
		t.Fatalf("PATCH 仅改名应返 200，实际 %d body=%s", recKeep.Code, recKeep.Body.String())
	}
	var kept gateway.GatewayKey
	_ = json.Unmarshal(recKeep.Body.Bytes(), &kept)
	if !slices.Equal(kept.AllowedModels, []string{"Qwen/Qwen3-32B"}) || kept.ExpiresAt != "2099-12-31T15:59:59Z" {
		t.Fatalf("PATCH 未传白名单与过期时间时不得覆盖原值: %+v", kept)
	}

	recBadExp := doAdmin(http.MethodPatch, "/api/gateway/keys/"+created.Key.ID, map[string]any{
		"expires_at": "2099/12/31 10:00",
	})
	if recBadExp.Code != http.StatusBadRequest {
		t.Fatalf("非法 expires_at 格式应返 400，实际 %d body=%s", recBadExp.Code, recBadExp.Body.String())
	}

	// 4. RotateKey 轮换验证原封继承 allowed_models 与 expires_at
	recRot := doAdmin(http.MethodPost, "/api/gateway/keys/"+created.Key.ID+"/rotate", nil)
	if recRot.Code != http.StatusOK {
		t.Fatalf("轮换密钥应返 200，实际 %d body=%s", recRot.Code, recRot.Body.String())
	}
	var rotated gateway.GatewayKeyCreateResult
	_ = json.Unmarshal(recRot.Body.Bytes(), &rotated)
	if !slices.Equal(rotated.Key.AllowedModels, []string{"Qwen/Qwen3-32B"}) || rotated.Key.ExpiresAt != "2099-12-31T15:59:59Z" {
		t.Fatalf("RotateKey 未继承原白名单或过期时间: %+v", rotated.Key)
	}
	if _, err := svc.VerifyGatewayKeyAnyScope(ctx, created.RawKey, []string{"mcp", "mcp_read"}); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Fatalf("轮换后旧密钥应立刻失效，实际 %v", err)
	}
	if _, err := svc.VerifyGatewayKeyAnyScope(ctx, rotated.RawKey, []string{"mcp", "mcp_read"}); err != nil {
		t.Fatalf("轮换后新密钥应可正常鉴权: %v", err)
	}

	// 5. PATCH 显式传空数组 [] 与空串 "" 清空放开模型限制与过期时间
	recClear := doAdmin(http.MethodPatch, "/api/gateway/keys/"+created.Key.ID, map[string]any{
		"allowed_models": []string{},
		"expires_at":     "",
	})
	if recClear.Code != http.StatusOK {
		t.Fatalf("PATCH 清空白名单与过期时间应返 200，实际 %d body=%s", recClear.Code, recClear.Body.String())
	}
	var cleared gateway.GatewayKey
	_ = json.Unmarshal(recClear.Body.Bytes(), &cleared)
	if len(cleared.AllowedModels) != 0 || cleared.ExpiresAt != "" || cleared.IsExpired {
		t.Fatalf("清空后应为不限模型且永不过期: %+v", cleared)
	}
	// 确认 ListKeys 序列化 allowed_models 为 [] 而非 null
	recList := doAdmin(http.MethodGet, "/api/gateway/keys", nil)
	if recList.Code != http.StatusOK || strings.Contains(recList.Body.String(), `"allowed_models":null`) {
		t.Fatalf("ListKeys 返回异常或 allowed_models 序列化成了 null: code=%d body=%s", recList.Code, recList.Body.String())
	}
}

// TestExpiredKey401KeyExpiredAndZeroRPMConsume 验证过期密钥严返 401 + code=key_expired 且绝不消耗 RPM 配额。
func TestExpiredKey401KeyExpiredAndZeroRPMConsume(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r5_expired.db")
	seedSimNodeAndDep(t, store, "n-exp-chat", "Qwen/Qwen3-32B", "openai-chat")

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	expKey, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:         "已过期单次限流密钥",
		Scopes:       []string{"chat", "messages"},
		ExpiresAt:    "2020-01-01T00:00:00Z",
		RateLimitRPM: 1,
	})
	if err != nil {
		t.Fatalf("创建过期密钥失败: %v", err)
	}
	if !expKey.Key.IsExpired {
		t.Fatal("2020 年过期密钥创建响应中 is_expired 应为 true")
	}

	router := chi.NewRouter()
	gateway.MountV1Routes(router, svc)

	// 1. 连续攻击 OpenAI chat、Anthropic messages、/v1/models、/v1/models/*，全部严返 401 + key_expired
	checks := []struct {
		method, path, body string
		anthropic          bool
	}{
		{http.MethodPost, "/v1/chat/completions", `{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"hi"}]}`, false},
		{http.MethodPost, "/v1/messages", `{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"hi"}]}`, true},
		{http.MethodGet, "/v1/models", "", false},
		{http.MethodGet, "/v1/models/Qwen/Qwen3-32B", "", false},
	}
	for _, tc := range checks {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
		if tc.anthropic {
			req.Header.Set("x-api-key", expKey.RawKey)
		} else {
			req.Header.Set("Authorization", "Bearer "+expKey.RawKey)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("过期密钥调 %s %s 应返 401，实际 %d body=%s", tc.method, tc.path, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), `"key_expired"`) {
			t.Fatalf("过期密钥调 %s %s 响应体缺少 code=key_expired: %s", tc.method, tc.path, rec.Body.String())
		}
	}

	// 2. 过期拦截必须在 RPM 之前执行：限流桶计数必须严格保持 0
	if svc.RPMWindowCountForTest() != 0 {
		t.Fatalf("已过期密钥严禁消耗 RPM 配额，实际限流桶数 %d", svc.RPMWindowCountForTest())
	}

	// 3. 续期为未来时间后，唯一的 1 次 RPM 额度必须完好无损并成功返回 200
	futureExp := "2099-06-01T00:00:00Z"
	if _, err := svc.UpdateKey(ctx, expKey.Key.ID, gateway.GatewayKeyPatchInput{ExpiresAt: &futureExp}); err != nil {
		t.Fatalf("续期密钥失败: %v", err)
	}
	reqOK := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"renewed"}]}`))
	reqOK.Header.Set("Authorization", "Bearer "+expKey.RawKey)
	recOK := httptest.NewRecorder()
	router.ServeHTTP(recOK, reqOK)
	if recOK.Code != http.StatusOK {
		t.Fatalf("续期后首次推理应满额放行 200，实际 %d body=%s", recOK.Code, recOK.Body.String())
	}
}

// TestAllowedModelsWhitelistAll9DataPlanesAndModelsFilter 覆盖全部 9 个数据面与跨组织防冒名白名单拦截及审计归因。
func TestAllowedModelsWhitelistAll9DataPlanesAndModelsFilter(t *testing.T) {
	ctx := context.Background()
	store := openRound4GatewayStore(t, "gw_r5_whitelist.db")

	seedSimNodeAndDep(t, store, "n-wl-qwen", "Qwen/Qwen3-32B", "openai-chat")
	seedSimNodeAndDep(t, store, "n-wl-ds", "deepseek-ai/DeepSeek-R1", "openai-chat")
	seedSimNodeAndDep(t, store, "n-wl-evil", "evil/Qwen3-32B", "openai-chat")
	seedSimNodeAndDep(t, store, "n-wl-img", "Qwen/Qwen-Image-2.1-Turbo", "openai-image")
	seedSimNodeAndDep(t, store, "n-wl-vid", "MiniMaxAI/MiniMax-H3", "openai-video")
	seedSimNodeAndDep(t, store, "n-wl-tts", "hexgrad/Kokoro-82M", "audio-speech")
	seedSimNodeAndDep(t, store, "n-wl-asr", "openai/whisper-large-v3-turbo", "audio-transcriptions")

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	wlKey, err := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:          "模型白名单受限密钥",
		Scopes:        []string{"chat", "messages", "embeddings", "images", "videos", "audio"},
		AllowedModels: []string{"Qwen/Qwen3-32B", "Qwen/Qwen-Image-2.1-Turbo"},
		RateLimitRPM:  100,
	})
	if err != nil {
		t.Fatalf("创建白名单密钥失败: %v", err)
	}

	router := chi.NewRouter()
	gateway.MountV1Routes(router, svc)

	// 1. GET /v1/models 仅露出白名单内 2 款模型；单查越权模型与跨组织冒名模型严返 404
	reqList := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqList.Header.Set("Authorization", "Bearer "+wlKey.RawKey)
	recList := httptest.NewRecorder()
	router.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("GET /v1/models 应返 200，实际 %d", recList.Code)
	}
	var listBody struct {
		Data []gateway.OpenAIModelObject `json:"data"`
	}
	_ = json.Unmarshal(recList.Body.Bytes(), &listBody)
	if len(listBody.Data) != 2 {
		t.Fatalf("白名单过滤后应精确露出 2 款模型，实际 %d: %+v", len(listBody.Data), listBody.Data)
	}
	for _, hidden := range []string{"/v1/models/deepseek-ai/DeepSeek-R1", "/v1/models/evil/Qwen3-32B", "/v1/models/MiniMaxAI/MiniMax-H3"} {
		req := httptest.NewRequest(http.MethodGet, hidden, nil)
		req.Header.Set("Authorization", "Bearer "+wlKey.RawKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("单查白名单外模型 %s 应返 404，实际 %d body=%s", hidden, rec.Code, rec.Body.String())
		}
	}
	reqAllowedOne := httptest.NewRequest(http.MethodGet, "/v1/models/Qwen/Qwen3-32B", nil)
	reqAllowedOne.Header.Set("Authorization", "Bearer "+wlKey.RawKey)
	recAllowedOne := httptest.NewRecorder()
	router.ServeHTTP(recAllowedOne, reqAllowedOne)
	if recAllowedOne.Code != http.StatusOK {
		t.Fatalf("单查白名单内模型应返 200，实际 %d", recAllowedOne.Code)
	}

	// 2. 全数据面越权调用全部严返 403 + code=model_not_allowed
	forbiddenJSONCases := []struct {
		path, body string
		anthropic  bool
	}{
		{"/v1/chat/completions", `{"model":"deepseek-ai/DeepSeek-R1","messages":[{"role":"user","content":"x"}]}`, false},
		{"/v1/chat/completions", `{"model":"evil/Qwen3-32B","messages":[{"role":"user","content":"spoof"}]}`, false},
		{"/v1/messages", `{"model":"deepseek-ai/DeepSeek-R1","messages":[{"role":"user","content":"x"}]}`, true},
		{"/v1/embeddings", `{"model":"deepseek-ai/DeepSeek-R1","input":"hello"}`, false},
		{"/v1/images/generations", `{"model":"black-forest-labs/FLUX.1-schnell","prompt":"cat"}`, false},
		{"/v1/videos/generations", `{"model":"MiniMaxAI/MiniMax-H3","prompt":"sea"}`, false},
		{"/v1/audio/speech", `{"model":"hexgrad/Kokoro-82M","input":"hello"}`, false},
	}
	for _, fc := range forbiddenJSONCases {
		req := httptest.NewRequest(http.MethodPost, fc.path, strings.NewReader(fc.body))
		if fc.anthropic {
			req.Header.Set("x-api-key", wlKey.RawKey)
		} else {
			req.Header.Set("Authorization", "Bearer "+wlKey.RawKey)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), `"model_not_allowed"`) {
			t.Fatalf("越权调用 %s (%s) 应返 403 model_not_allowed，实际 %d body=%s", fc.path, fc.body, rec.Code, rec.Body.String())
		}
	}

	// multipart /v1/audio/transcriptions 越权调用同样严返 403 model_not_allowed
	var mpBuf bytes.Buffer
	mw := multipart.NewWriter(&mpBuf)
	_ = mw.WriteField("model", "openai/whisper-large-v3-turbo")
	fw, _ := mw.CreateFormFile("file", "clip.wav")
	_, _ = fw.Write([]byte("RIFF0000WAVEfmt "))
	_ = mw.Close()
	reqASR := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mpBuf)
	reqASR.Header.Set("Authorization", "Bearer "+wlKey.RawKey)
	reqASR.Header.Set("Content-Type", mw.FormDataContentType())
	recASR := httptest.NewRecorder()
	router.ServeHTTP(recASR, reqASR)
	if recASR.Code != http.StatusForbidden || !strings.Contains(recASR.Body.String(), `"model_not_allowed"`) {
		t.Fatalf("越权调用 /v1/audio/transcriptions 应返 403 model_not_allowed，实际 %d body=%s", recASR.Code, recASR.Body.String())
	}

	// 3. 白名单内模型在 chat / messages / embeddings / images 均正常放行 200
	allowedCases := []struct {
		path, body string
		anthropic  bool
	}{
		{"/v1/chat/completions", `{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"ok"}]}`, false},
		{"/v1/messages", `{"model":"Qwen/Qwen3-32B","messages":[{"role":"user","content":"ok"}]}`, true},
		{"/v1/embeddings", `{"model":"Qwen/Qwen3-32B","input":"ok"}`, false},
		{"/v1/images/generations", `{"model":"Qwen/Qwen-Image-2.1-Turbo","prompt":"ok"}`, false},
	}
	for _, ac := range allowedCases {
		req := httptest.NewRequest(http.MethodPost, ac.path, strings.NewReader(ac.body))
		if ac.anthropic {
			req.Header.Set("x-api-key", wlKey.RawKey)
		} else {
			req.Header.Set("Authorization", "Bearer "+wlKey.RawKey)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("白名单内调用 %s 应返 200，实际 %d body=%s", ac.path, rec.Code, rec.Body.String())
		}
	}

	// 4. 核验全部 8 次 403 白名单拦截均准确记录了真实 key_id
	logs, err := svc.ListRequests(ctx, 50)
	if err != nil {
		t.Fatalf("查询请求流水失败: %v", err)
	}
	cnt403 := 0
	for _, lg := range logs {
		if lg.StatusCode == http.StatusForbidden {
			if lg.KeyID != wlKey.Key.ID {
				t.Fatalf("403 白名单拒绝流水缺少真实 key_id: got=%q want=%q", lg.KeyID, wlKey.Key.ID)
			}
			cnt403++
		}
	}
	if cnt403 != 8 {
		t.Fatalf("预期记录 8 条带真实 key_id 的 403 白名单拒绝流水，实际 %d 条", cnt403)
	}
}
