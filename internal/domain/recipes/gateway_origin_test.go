package recipes

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestGatewayOriginFromPublicTLS(t *testing.T) {
	svc, store, _, session, _, router := setupTestEnv(t, core.ModeSimulation)
	svc.settings.PublicBaseURL = ""
	svc.settings.Port = 8766
	svc.settings.TrustProxyHeaders = true
	insertTestNode(t, store, "node-g4", "测试卡", "G4-Blackwell-96GB", 96, 236, "simulation", core.UTCNowISO())
	// 请求始终发给本地随机端口，只替换 HTTP authority。Host 不写入普通 Header 映射。
	server := httptest.NewTLSServer(router)
	defer server.Close()
	const host = "203.0.113.42:8443"
	const origin = "https://" + host
	call := func(method, path, payload string, dst any) {
		t.Helper()
		req, err := http.NewRequest(method, server.URL+path, strings.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+session)
		req.Header.Set("X-Forwarded-Host", "other.invalid")
		req.Header.Set("X-Forwarded-Proto", "http")
		res, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		if res.StatusCode/100 != 2 || json.NewDecoder(res.Body).Decode(dst) != nil {
			t.Fatalf("%s 结果异常，HTTP %d", path, res.StatusCode)
		}
	}
	check := func(stage string, dep RecipeDeploymentOut) {
		t.Helper()
		a := dep.GatewayAccess
		if a == nil {
			t.Fatalf("%s 没有接入信息", stage)
		}
		if a.BaseURL != origin+"/v1" || a.EndpointURL != origin+"/v1/chat/completions" {
			t.Errorf("%s 接口地址 %q，期望 %s/v1", stage, a.BaseURL, origin)
		}
		if !strings.Contains(a.CurlExample, origin+"/v1/chat/completions") || !strings.Contains(a.PythonExample, origin+"/v1") {
			t.Errorf("%s 接入示例未使用公网 HTTPS", stage)
		}
		if len(a.ClientPresets) == 0 {
			t.Errorf("%s 缺少客户端配置", stage)
		}
		for _, preset := range a.ClientPresets {
			if preset["base_url"] != origin+"/v1" {
				t.Errorf("%s 客户端配置的接口地址不正确", stage)
			}
		}
	}
	var dep RecipeDeploymentOut
	call("POST", "/api/recipes/deploy", `{"recipe_id":"model-qwen4-35b-a3b-uncensored","node_id":"node-g4"}`, &dep)
	check("部署", dep)
	id := dep.ID
	// 模拟升级前已保存的回环地址，刷新列表时应能直接使用当前入口。
	if _, err := store.SQL.Exec(`UPDATE recipe_deployments SET gateway_base_url='http://127.0.0.1:8766/v1',gateway_endpoint_url='http://127.0.0.1:8766/v1/chat/completions' WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	var list DeploymentListResponse
	call("GET", "/api/recipes/deployments", "", &list)
	if len(list.Items) != 1 {
		t.Fatalf("已部署模型数量 %d", len(list.Items))
	}
	check("历史列表", list.Items[0])
	prefix := "/api/recipes/deployments/" + id
	var tuned RecipeDeploymentOut
	call("PATCH", prefix+"/tuning", "{}", &tuned)
	check("热调", tuned)
	var changed DeploymentReconfigureResponse
	call("POST", prefix+"/reconfigure", "{}", &changed)
	check("重配", changed.Deployment)
	var rotated RecipeDeploymentOut
	call("POST", prefix+"/rotate-key", "{}", &rotated)
	check("重签", rotated)
}

func TestGatewayOriginRejectsMalformedHost(t *testing.T) {
	for _, host := range []string{"", "host:0", "host:65536", "host:port", "[::1", "::1]", "host/path", "user@host", "a,b", "ab$cd", "bad\nname"} {
		in := DeploymentOriginInput{Host: host}
		if in.origin(core.Settings{}) != "" {
			t.Errorf("未拒绝异常主机 %q", host)
		}
	}
}

func TestGatewayOriginProxyAndConfiguredAddress(t *testing.T) {
	svc, store, _, session, _, router := setupTestEnv(t, core.ModeSimulation)
	insertTestNode(t, store, "node-g4", "测试卡", "G4-Blackwell-96GB", 96, 236, "simulation", core.UTCNowISO())
	if _, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-qwen4-35b-a3b-uncensored"}, "http://127.0.0.1:8766", "test"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, host, peer, configured, want string
		trust                              bool
	}{
		{"可信反代", "panel.example.test:9443", "127.0.0.1:3030", "", "https://panel.example.test:9443/v1", true},
		{"非可信来源", "panel.example.test:8080", "192.0.2.4:3030", "", "http://panel.example.test:8080/v1", true},
		{"本机直连", "127.0.0.1:8765", "127.0.0.1:3030", "", "http://127.0.0.1:8765/v1", false},
		{"IPv6 端口", "[2001:db8::1]:9000", "[::1]:3030", "", "https://[2001:db8::1]:9000/v1", true},
		{"显式网关地址", "panel.example.test", "127.0.0.1:3030", "https://gateway.example.test/prefix/", "https://gateway.example.test/prefix/v1", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc.settings.TrustProxyHeaders = tc.trust
			svc.settings.PublicBaseURL = tc.configured
			r := httptest.NewRequest("GET", "/api/recipes/deployments", nil)
			r.Host = tc.host
			r.RemoteAddr = tc.peer
			r.Header.Set("Authorization", "Bearer "+session)
			r.Header.Set("X-Forwarded-Proto", "https, http")
			r.Header.Set("X-Forwarded-Host", "other.invalid")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, r)
			var list DeploymentListResponse
			if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &list) != nil || len(list.Items) != 1 || list.Items[0].GatewayAccess == nil {
				t.Fatalf("列表返回异常 HTTP %d", w.Code)
			}
			if got := list.Items[0].GatewayAccess.BaseURL; got != tc.want {
				t.Errorf("得到 %q，期望 %q", got, tc.want)
			}
		})
	}
}
