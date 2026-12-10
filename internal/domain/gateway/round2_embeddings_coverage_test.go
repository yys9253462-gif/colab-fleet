package gateway_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestBuiltinASRGatewayRoutingAndProtocolAlias(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_asr_builtin.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	cat := catalog.MustLoad()
	if err := cat.SyncToDB(ctx, store); err != nil {
		t.Fatalf("同步内置目录失败: %v", err)
	}

	seedGatewayTestNodeAndDeployment(t, store, "n-whisper", "http://127.0.0.1:8090", "openai/whisper-large-v3-turbo", "audio-transcriptions")
	_, _ = store.SQL.Exec(`UPDATE recipe_deployments SET recipe_id = 'model-whisper-large-v3-turbo' WHERE node_id = 'n-whisper'`)
	// 验证兼容别名 openai-transcription 同样精准归入语音转写路由
	seedGatewayTestNodeAndDeployment(t, store, "n-sensevoice", "http://127.0.0.1:8091", "FunAudioLLM/SenseVoiceSmall", "openai-transcription")
	_, _ = store.SQL.Exec(`UPDATE recipe_deployments SET recipe_id = 'model-funasr-sensevoice-small' WHERE node_id = 'n-sensevoice'`)

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))

	// 正向：转写操作精准命中内置 Whisper 与别名协议的 SenseVoice
	targets, _, err := svc.ResolveModelTargets(ctx, "openai/whisper-large-v3-turbo", "audio-transcriptions")
	if err != nil || len(targets) != 1 || targets[0].NodeID != "n-whisper" {
		t.Fatalf("内置 Whisper 路由至 audio-transcriptions 失败: err=%v targets=%+v", err, targets)
	}
	targetsSV, _, err := svc.ResolveModelTargets(ctx, "SenseVoiceSmall", "audio-transcriptions")
	if err != nil || len(targetsSV) != 1 || targetsSV[0].NodeID != "n-sensevoice" {
		t.Fatalf("openai-transcription 别名路由至 audio-transcriptions 失败: err=%v targets=%+v", err, targetsSV)
	}

	// 反向：内置 ASR 严禁跨模态误路由至 audio-speech
	if _, _, err := svc.ResolveModelTargets(ctx, "openai/whisper-large-v3-turbo", "audio-speech"); !errors.Is(err, gateway.ErrModelModalityMismatch) {
		t.Fatalf("内置 Whisper 路由至 audio-speech 应报 ErrModelModalityMismatch，实际 %v", err)
	}
}

func TestEmbeddingsIntegerTokenArraysAndSimulationUsage(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_embed_tokens.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	now := core.UTCNowISO()
	_, _ = store.SQL.Exec(`INSERT INTO pool_nodes (
		id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
		gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at
	) VALUES ('n-emb', '嵌入卡', 'colab', 'L4', 24, 6, 195, 20, 10, 4.82, 'running', 'simulation', 0, 'http://127.0.0.1:8000', ?, ?, ?)`, now, now, now)
	_, _ = store.SQL.Exec(`INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status, access_url, model_name,
		gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at
	) VALUES ('dep-emb', 'r-emb', '嵌入模型', 'n-emb', '嵌入卡', 'running', 'http://127.0.0.1:8000', 'BAAI/bge-m3',
	  'http://127.0.0.1:8000/v1', 'http://127.0.0.1:8000/v1/embeddings', 'openai-chat', 'simulation', ?)`, now)

	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	keyRes, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "嵌入令牌测试钥匙", Scopes: []string{"embeddings"}})
	r := chi.NewRouter()
	gateway.MountV1Routes(r, svc)

	cases := []struct {
		name           string
		inputJSON      string
		wantVecCount   int
		wantMinTokens  int
		wantExactToken int
	}{
		{"单文本", `"星穹算力台"`, 1, 1, 0},
		{"字符串数组", `["第一句","第二句","第三句"]`, 3, 3, 0},
		{"一维整数令牌数组", `[15496, 995, 42, 7]`, 1, 4, 4},
		{"二维整数令牌数组", `[[101, 202], [303, 404, 505]]`, 2, 5, 5},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := `{"model":"BAAI/bge-m3","input":` + tc.inputJSON + `}`
			req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewBufferString(reqBody))
			req.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("嵌入输入 %s 应返 200，实际 %d body=%s", tc.name, rec.Code, rec.Body.String())
			}
			var out struct {
				Data  []map[string]any `json:"data"`
				Usage struct {
					PromptTokens int `json:"prompt_tokens"`
				} `json:"usage"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("解析嵌入响应失败: %v", err)
			}
			if len(out.Data) != tc.wantVecCount {
				t.Fatalf("输入 %s 预期返回 %d 条向量，实际 %d 条", tc.name, tc.wantVecCount, len(out.Data))
			}
			if tc.wantExactToken > 0 && out.Usage.PromptTokens != tc.wantExactToken {
				t.Fatalf("输入 %s 预期精确 prompt_tokens=%d，实际 %d", tc.name, tc.wantExactToken, out.Usage.PromptTokens)
			} else if out.Usage.PromptTokens < tc.wantMinTokens {
				t.Fatalf("输入 %s prompt_tokens=%d 低于最小预期 %d", tc.name, out.Usage.PromptTokens, tc.wantMinTokens)
			}
		})
	}
}

func TestZeroCoverageDeleteKeyRetrieveModelAndOffsetBound(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_cov.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	authSvc := auth.NewService(store, 24)
	adminToken, _, _ := authSvc.SetupAdmin(ctx, "FAKE-GW-COV-PASS-2026-TEST-ONLY")
	svc := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
	seedGatewayTestNodeAndDeployment(t, store, "n-mod", "http://127.0.0.1:8000", "Qwen/Qwen3-32B", "openai-chat")

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("网关覆盖冲刺测试", "test"))
	gateway.RegisterRoutes(api, svc, authSvc)
	gateway.MountV1Routes(r, svc)

	keyRes, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "待删除测试钥匙", Scopes: []string{"chat", "videos"}})
	mcpOnly, _ := svc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "仅MCP钥匙", Scopes: []string{"mcp"}})

	// 1. handleRetrieveModel（GET /v1/models/*）全路径覆盖：全名 200、短名 200、不存在 404、无推理作用域 403
	for _, tc := range []struct {
		path, key string
		wantCode  int
	}{
		{"/v1/models/Qwen/Qwen3-32B", keyRes.RawKey, http.StatusOK},
		{"/v1/models/Qwen3-32B", keyRes.RawKey, http.StatusOK},
		{"/v1/models/nonexistent-model", keyRes.RawKey, http.StatusNotFound},
		{"/v1/models/Qwen3-32B", mcpOnly.RawKey, http.StatusForbidden},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Authorization", "Bearer "+tc.key)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != tc.wantCode {
			t.Fatalf("GET %s 预期 %d，实际 %d body=%s", tc.path, tc.wantCode, rec.Code, rec.Body.String())
		}
	}

	// 2. 元数据接口不扣减推理 RPM 配额；随后调用推理鉴权入桶，验证 DeleteKey 清理限流桶、立即 401、重复删 404
	if svc.RPMWindowCountForTest() != 0 {
		t.Fatalf("只读 /v1/models/* 不应消耗推理限流桶，实际桶数 %d", svc.RPMWindowCountForTest())
	}
	if _, err := svc.VerifyGatewayKey(ctx, keyRes.RawKey, "chat"); err != nil {
		t.Fatalf("推理鉴权应成功: %v", err)
	}
	if svc.RPMWindowCountForTest() < 1 {
		t.Fatal("推理鉴权后限流桶计数应 >= 1")
	}
	reqDel := httptest.NewRequest(http.MethodDelete, "/api/gateway/keys/"+keyRes.Key.ID, nil)
	reqDel.Header.Set("Authorization", "Bearer "+adminToken)
	recDel := httptest.NewRecorder()
	r.ServeHTTP(recDel, reqDel)
	if recDel.Code != http.StatusOK {
		t.Fatalf("DELETE 网关密钥应返 200，实际 %d body=%s", recDel.Code, recDel.Body.String())
	}
	// 删除后旧密钥立即 401
	reqAfterDel := httptest.NewRequest(http.MethodGet, "/v1/models/Qwen3-32B", nil)
	reqAfterDel.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	recAfterDel := httptest.NewRecorder()
	r.ServeHTTP(recAfterDel, reqAfterDel)
	if recAfterDel.Code != http.StatusUnauthorized {
		t.Fatalf("已删除密钥调 /v1/models/* 应返 401，实际 %d", recAfterDel.Code)
	}
	// 重复删除同一 ID 返 404
	reqDelAgain := httptest.NewRequest(http.MethodDelete, "/api/gateway/keys/"+keyRes.Key.ID, nil)
	reqDelAgain.Header.Set("Authorization", "Bearer "+adminToken)
	recDelAgain := httptest.NewRecorder()
	r.ServeHTTP(recDelAgain, reqDelAgain)
	if recDelAgain.Code != http.StatusNotFound {
		t.Fatalf("删除不存在密钥应返 404，实际 %d", recDelAgain.Code)
	}

	// 3. 分页深翻边界保护：GET /api/gateway/requests?offset=100001 严拦 422
	reqBadOff := httptest.NewRequest(http.MethodGet, "/api/gateway/requests?offset=100001", nil)
	reqBadOff.Header.Set("Authorization", "Bearer "+adminToken)
	recBadOff := httptest.NewRecorder()
	r.ServeHTTP(recBadOff, reqBadOff)
	if recBadOff.Code != http.StatusUnprocessableEntity {
		t.Fatalf("offset=100001 应被深分页上限拦截 422，实际 %d body=%s", recBadOff.Code, recBadOff.Body.String())
	}
}
