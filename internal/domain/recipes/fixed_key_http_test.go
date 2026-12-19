package recipes

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const fixedKeyModel = "MiniMaxAI/MiniMax-H3"

type fixedKeyHTTP struct {
	router http.Handler
	token  string
}

func mountFixedKeyGateway(svc *Service, r chi.Router, token string) fixedKeyHTTP {
	gw := gateway.NewService(svc.store, gateway.WithVault(svc.vault), gateway.WithDefaultMode(svc.settings.Mode))
	gateway.MountV1Routes(r, gw)
	return fixedKeyHTTP{router: r, token: token}
}

// 只输出请求路径和状态码，避免响应中的密钥或接入示例出现在测试日志里。
func (c fixedKeyHTTP) call(t *testing.T, method, path string, body any, want int, out any) {
	t.Helper()
	var buf bytes.Buffer
	if body != nil {
		if err := json.NewEncoder(&buf).Encode(body); err != nil {
			t.Fatal(err)
		}
	}
	req := httptest.NewRequest(method, path, &buf)
	req.Header.Set("Content-Type", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	w := httptest.NewRecorder()
	c.router.ServeHTTP(w, req)
	if w.Code != want {
		t.Fatalf("%s %s 返回 HTTP %d，预期 %d", method, path, w.Code, want)
	}
	if out != nil && json.Unmarshal(w.Body.Bytes(), out) != nil {
		t.Fatalf("%s %s 响应结构错误", method, path)
	}
}

type fixedKeyCard struct {
	ID            string             `json:"id"`
	NodeID        string             `json:"node_id"`
	Status        string             `json:"status"`
	ModelName     string             `json:"model_name"`
	GatewayAccess *GatewayAccessInfo `json:"gateway_access"`
	Fixed         *bool              `json:"fixed_model_key"`
}

func (d fixedKeyCard) key(t *testing.T) string {
	t.Helper()
	if d.GatewayAccess == nil || d.GatewayAccess.APIKey == nil || *d.GatewayAccess.APIKey == "" {
		t.Fatalf("节点 %s 未返回可用的专属密钥", d.NodeID)
	}
	return *d.GatewayAccess.APIKey
}

func (d fixedKeyCard) check(t *testing.T, wantID, wantKey string, fixed bool) {
	t.Helper()
	if d.ID != wantID || d.Fixed == nil || *d.Fixed != fixed || d.key(t) != wantKey {
		t.Fatalf("部署 %s 的编号、密钥或固定状态不符，期望固定状态 %t", wantID, fixed)
	}
}

func (c fixedKeyHTTP) deploy(t *testing.T, node, model string, fixed bool) fixedKeyCard {
	t.Helper()
	body := map[string]any{"recipe_id": "model-minimax-h3", "node_id": node, "params": map[string]any{"model_id": model}}
	if fixed {
		body["fixed_model_key"] = true
	}
	var d fixedKeyCard
	c.call(t, "POST", "/api/recipes/deploy", body, http.StatusCreated, &d)
	if d.ID == "" || d.ModelName != model || d.NodeID != node {
		t.Fatalf("节点 %s 部署信息不完整", node)
	}
	return d
}

func (c fixedKeyHTTP) enabled(t *testing.T, model string, want bool) {
	t.Helper()
	var state struct {
		Enabled *bool `json:"enabled"`
	}
	c.call(t, "GET", "/api/recipes/fixed-key?model_name="+url.QueryEscape(model), nil, 200, &state)
	if state.Enabled == nil || *state.Enabled != want {
		t.Fatalf("模型 %s 期望固定状态 %t", model, want)
	}
}

func (c fixedKeyHTTP) cards(t *testing.T) map[string]fixedKeyCard {
	t.Helper()
	var list struct {
		Items []fixedKeyCard `json:"items"`
	}
	c.call(t, "GET", "/api/recipes/deployments?status=active", nil, 200, &list)
	byNode := make(map[string]fixedKeyCard)
	for _, d := range list.Items {
		byNode[d.NodeID] = d
	}
	return byNode
}

func (c fixedKeyHTTP) verify(t *testing.T, key string, want int) {
	t.Helper()
	fixedKeyHTTP{router: c.router, token: key}.call(t, "GET", "/v1/models", nil, want, nil)
}

func TestFixedModelKeyHTTPMultiGPU(t *testing.T) {
	svc, store, _, tok, _, r := setupTestEnv(t, core.ModeSimulation)
	svc.SetVault(core.NewVaultWithSecret(t.TempDir(), "FAKE-FIXED-KEY-TEST-ONLY"))
	for _, node := range []string{"a", "b", "c", "other"} {
		insertTestNode(t, store, node, node, "G4-Blackwell-96GB", 96, 236, "simulation", core.UTCNowISO())
	}
	c := mountFixedKeyGateway(svc, r, tok)
	// 明确选较晚创建的 b，防止实现总是保留最早部署的密钥。
	svc.SetNowFuncForTest(func() time.Time { return time.Now().Add(-time.Hour) })
	a := c.deploy(t, "a", fixedKeyModel, false)
	svc.SetNowFuncForTest(nil)
	b := c.deploy(t, "b", fixedKeyModel, false)
	// 相同配方和模型短名，只有完整仓库名不同。
	other := c.deploy(t, "other", "other/MiniMax-H3", false)
	if a.key(t) == b.key(t) {
		t.Fatal("未开启时同模型应分卡签发密钥")
	}
	c.verify(t, a.key(t), 200)
	var selected fixedKeyCard
	path := "/api/recipes/deployments/" + b.ID + "/fixed-key"
	c.call(t, "PUT", path, map[string]bool{"enabled": true}, 200, &selected)
	selected.check(t, b.ID, b.key(t), true)
	c.enabled(t, b.ModelName, true)
	c.enabled(t, other.ModelName, false)
	c.verify(t, a.key(t), 401)
	c.verify(t, b.key(t), 200)
	// 即使请求体有误或没有登录，也不能隐式关闭固定密钥。
	guest := fixedKeyHTTP{router: r}
	guest.call(t, "GET", "/api/recipes/fixed-key?model_name="+url.QueryEscape(b.ModelName), nil, 401, nil)
	guest.call(t, "PUT", path, map[string]bool{"enabled": false}, 401, nil)
	c.call(t, "GET", "/api/recipes/fixed-key", nil, 422, nil)
	c.call(t, "GET", "/api/recipes/fixed-key?model_name=%20", nil, 400, nil)
	c.call(t, "PUT", path, map[string]any{}, 422, nil)
	c.call(t, "PUT", path, map[string]any{"enabled": "false"}, 422, nil)
	c.call(t, "PUT", path, map[string]any{"enabled": nil}, 422, nil)
	third := c.deploy(t, "c", fixedKeyModel, false)
	third.check(t, third.ID, b.key(t), true)
	cards := c.cards(t)
	for _, d := range []fixedKeyCard{a, b, third} {
		cards[d.NodeID].check(t, d.ID, b.key(t), true)
	}
	cards["other"].check(t, other.ID, other.key(t), false)

	var rotated fixedKeyCard
	rotatePath := "/api/recipes/deployments/" + a.ID + "/rotate-key"
	c.call(t, "POST", rotatePath, map[string]any{"revoke_previous": "false"}, 422, nil)
	c.verify(t, b.key(t), 200)
	c.call(t, "POST", rotatePath, map[string]any{}, 200, &rotated)
	if rotated.key(t) == b.key(t) {
		t.Fatal("重签未更换密钥")
	}
	rotated.check(t, a.ID, rotated.key(t), true)
	c.verify(t, b.key(t), 401)
	c.verify(t, rotated.key(t), 200)
	cards = c.cards(t)
	for _, d := range []fixedKeyCard{a, b, third} {
		cards[d.NodeID].check(t, d.ID, rotated.key(t), true)
	}
	cards["other"].check(t, other.ID, other.key(t), false)

	var disabled fixedKeyCard
	c.call(t, "PUT", path, map[string]bool{"enabled": false}, 200, &disabled)
	disabled.check(t, b.ID, rotated.key(t), false)
	c.enabled(t, b.ModelName, false)
	cards = c.cards(t)
	cards["b"].check(t, b.ID, rotated.key(t), false)
	cards["other"].check(t, other.ID, other.key(t), false)
	seen := make(map[string]bool)
	for _, node := range []string{"a", "b", "c"} {
		d := cards[node]
		if d.Fixed == nil || *d.Fixed || seen[d.key(t)] {
			t.Fatalf("节点 %s 关闭固定后未恢复独立密钥", node)
		}
		seen[d.key(t)] = true
		c.verify(t, d.key(t), 200)
	}
	c.verify(t, a.key(t), 401)
	c.verify(t, b.key(t), 401)
}

func TestFixedModelKeyHTTPRestartAndModes(t *testing.T) {
	svc, store, _, tok, _, r := setupTestEnv(t, core.ModeSimulation)
	vaultDir := t.TempDir()
	const secret = "FAKE-FIXED-KEY-TEST-ONLY"
	svc.SetVault(core.NewVaultWithSecret(vaultDir, secret))
	// 清理接口最短要求一天。通过部署时钟生成可清理的记录。
	svc.SetNowFuncForTest(func() time.Time { return time.Now().Add(-48 * time.Hour) })
	for _, node := range []string{"first", "second", "new"} {
		insertTestNode(t, store, node, node, "G4-Blackwell-96GB", 96, 236, "simulation", core.UTCNowISO())
	}
	insertTestNode(t, store, "stub", "stub", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
	c := mountFixedKeyGateway(svc, r, tok)
	first := c.deploy(t, "first", fixedKeyModel, true)
	first.check(t, first.ID, first.key(t), true)
	second := c.deploy(t, "second", fixedKeyModel, false)
	second.check(t, second.ID, first.key(t), true)
	if first.Status != "running" || second.Status != "running" {
		t.Fatal("演练部署应直接进入运行状态")
	}
	// 固定密钥即使传入 revoke_previous=false，重签也不能让旧值继续有效。
	var rotated fixedKeyCard
	c.call(t, "POST", "/api/recipes/deployments/"+second.ID+"/rotate-key", map[string]bool{"revoke_previous": false}, 200, &rotated)
	c.verify(t, first.key(t), 401)
	c.verify(t, rotated.key(t), 200)
	c.call(t, "POST", "/api/recipes/deployments/"+second.ID+"/stop", nil, 200, nil)
	c.call(t, "PUT", "/api/recipes/deployments/"+second.ID+"/fixed-key", map[string]bool{"enabled": false}, 409, nil)
	c.call(t, "POST", "/api/recipes/deployments/"+second.ID+"/rotate-key", map[string]bool{"revoke_previous": true}, 409, nil)
	c.cards(t)["first"].check(t, first.ID, rotated.key(t), true)
	c.call(t, "POST", "/api/recipes/deployments/"+first.ID+"/stop", nil, 200, nil)
	c.enabled(t, first.ModelName, true)
	c.verify(t, rotated.key(t), 200)
	var history json.RawMessage
	c.call(t, "GET", "/api/recipes/deployments?status=stopped", nil, 200, &history)
	var stopped DeploymentListResponse
	if json.Unmarshal(history, &stopped) != nil || len(stopped.Items) != 2 || bytes.Contains(history, []byte(rotated.key(t))) {
		t.Fatal("停服历史不完整或仍回显固定密钥")
	}
	svc.SetNowFuncForTest(nil)
	var pruned DeploymentsPruneResponse
	c.call(t, "DELETE", "/api/recipes/deployments/prune?older_than_days=1", nil, 200, &pruned)
	if pruned.DeletedCount != 2 || pruned.RemainingCount != 0 {
		t.Fatal("未清空演练部署历史")
	}

	// 关闭 SQLite，重建服务和保险库，确保复用不依赖进程缓存或旧部署行。
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := db.Open(t.Context(), store.DSN, "")
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	routerFor := func(mode core.RuntimeMode) fixedKeyHTTP {
		settings := svc.settings
		settings.Mode = mode
		fresh := NewService(reopened, settings, nil, nil, &stubExecutor{})
		fresh.SetVault(core.NewVaultWithSecret(vaultDir, secret))
		router := chi.NewRouter()
		RegisterRoutes(humachi.New(router, huma.DefaultConfig("重启测试", "1")), fresh, auth.NewService(reopened, 24))
		return mountFixedKeyGateway(fresh, router, tok)
	}
	sim := routerFor(core.ModeSimulation)
	sim.enabled(t, first.ModelName, true)
	sim.verify(t, rotated.key(t), 200)
	// 另一模式也用本地临时库和模拟执行器，不能取到演练密钥或改掉演练绑定。
	live := routerFor(core.ModeLive)
	live.enabled(t, first.ModelName, false)
	other := live.deploy(t, "stub", fixedKeyModel, true)
	if other.Status != "starting" || other.key(t) == rotated.key(t) {
		t.Fatal("模拟真实模式部署应处于启动中并使用独立于演练模式的密钥")
	}
	live.enabled(t, first.ModelName, true)
	after := sim.deploy(t, "new", fixedKeyModel, false)
	after.check(t, after.ID, rotated.key(t), true)
	sim.call(t, "PUT", "/api/recipes/deployments/"+other.ID+"/fixed-key", map[string]bool{"enabled": false}, 404, nil)
	sim.verify(t, first.key(t), 401)
	sim.verify(t, after.key(t), 200)
	sim.verify(t, other.key(t), 401)
	live.verify(t, after.key(t), 401)
	live.cards(t)["stub"].check(t, other.ID, other.key(t), true)
}
