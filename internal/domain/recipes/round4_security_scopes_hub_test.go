package recipes

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestHubRequestsBlockRedirectAgainstSSRF 验证模型社区检索与详情拉取严格禁止 HTTP 重定向，杜绝跳转云元数据或内网。
func TestHubRequestsBlockRedirectAgainstSSRF(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()

	var trapHits atomic.Int32
	internalTrap := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		trapHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[{"id":"internal/secret-leak","downloads":999}]`))
	}))
	defer internalTrap.Close()

	maliciousHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalTrap.URL+"/latest/meta-data/", http.StatusTemporaryRedirect)
	}))
	defer maliciousHub.Close()

	svc.SetHubEndpointsForTest(maliciousHub.URL, maliciousHub.URL, maliciousHub.Client())

	// 1. SearchHubModels 遇到 307 重定向必须直接阻断且绝不请求内网陷阱
	if _, err := svc.SearchHubModels(ctx, "qwen", "llm", "downloads", 5, false); err == nil {
		t.Fatal("SearchHubModels 遇到 307 重定向必须被 CheckRedirect 拦截报错")
	}
	if trapHits.Load() != 0 {
		t.Fatalf("SearchHubModels 非法跟随重定向访问了内网陷阱 %d 次", trapHits.Load())
	}

	// 2. fetchSingleHubModel 同样必须阻断重定向
	if _, err := svc.fetchSingleHubModel(ctx, maliciousHub.URL, "org/test-model"); err == nil {
		t.Fatal("fetchSingleHubModel 遇到 307 重定向必须被拦截报错")
	}
	if trapHits.Load() != 0 {
		t.Fatalf("fetchSingleHubModel 非法跟随重定向访问了内网陷阱 %d 次", trapHits.Load())
	}
}

// TestDedicatedDeploymentKeyScopesLeastPrivilege 验证非对话模态一键部署与重签专属密钥绝不越权附赠 chat 作用域。
func TestDedicatedDeploymentKeyScopesLeastPrivilege(t *testing.T) {
	// 1. 直接断言全部协议的最小权限矩阵
	cases := []struct {
		proto string
		want  []string
	}{
		{string(catalog.ProtocolImage), []string{"images"}},
		{string(catalog.ProtocolVideo), []string{"videos"}},
		{string(catalog.ProtocolAudio), []string{"audio"}},
		{string(catalog.ProtocolAudioSpeech), []string{"audio"}},
		{string(catalog.ProtocolAudioTranscriptions), []string{"audio"}},
		{string(catalog.ProtocolChat), []string{"chat", "messages", "embeddings"}},
	}
	for _, tc := range cases {
		got := scopesForProtocol(tc.proto)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("协议 %s 专属密钥作用域不符最小权限原则: got=%v want=%v", tc.proto, got, tc.want)
		}
		if tc.proto != string(catalog.ProtocolChat) && slices.Contains(got, "chat") {
			t.Fatalf("非对话协议 %s 专属密钥禁止越权附赠 chat 作用域: %v", tc.proto, got)
		}
	}

	// 2. 端到端部署图像、视频与语音转写模型，验证落库 gateway_keys.scopes_json 严格不含 chat
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	insertTestNode(t, store, "node-r4-scope", "作用域校验 G4 卡", "G4-Blackwell-96GB", 96.0, 195.0, "simulation", core.UTCNowISO())

	deployChecks := []struct {
		recipeID  string
		wantScope string
		port      int
	}{
		{"model-qwen-image-21-turbo", "images", 8188},
		{"model-minimax-h3", "videos", 8200},
		{"model-whisper-large-v3-turbo", "audio", 8091},
	}
	for _, dc := range deployChecks {
		nodeID := "node-r4-scope"
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:        dc.recipeID,
			NodeID:          &nodeID,
			Params:          map[string]any{"port": dc.port},
			ReplaceExisting: true,
		}, "https://panel.test", "admin")
		if err != nil {
			t.Fatalf("部署 %s 失败: %v", dc.recipeID, err)
		}
		if dep.GatewayAccess == nil || dep.GatewayAccess.APIKeyID == nil {
			t.Fatalf("部署 %s 未签发专属密钥", dc.recipeID)
		}
		var scopesRaw string
		if err := store.SQL.QueryRowContext(ctx, `SELECT scopes_json FROM gateway_keys WHERE id = ?`, *dep.GatewayAccess.APIKeyID).Scan(&scopesRaw); err != nil {
			t.Fatalf("读取专属密钥作用域失败: %v", err)
		}
		var scopes []string
		_ = json.Unmarshal([]byte(scopesRaw), &scopes)
		if !slices.Equal(scopes, []string{dc.wantScope}) {
			t.Fatalf("部署 %s 落库专属密钥作用域越权或异常: got=%v want=[%s]", dc.recipeID, scopes, dc.wantScope)
		}
	}
}
