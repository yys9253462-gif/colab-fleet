package gateway_test

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func TestFixedKeyRetrieveUsesInferenceIdentity(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/Demo")
	seedSimNodeAndDep(t, h.store, "ours", "org/Demo", "openai-chat")
	seedSimNodeAndDep(t, h.store, "other", "other/Demo", "openai-chat")
	ordinary, err := h.gwSvc.CreateKey(t.Context(), gateway.GatewayKeyCreateInput{
		Name: "普通密钥", Scopes: []string{"chat"}, AllowedModels: []string{"org/Demo"},
	})
	if err != nil {
		t.Fatal(err)
	}
	check := func(key, model string, want int) {
		t.Helper()
		rec := fixedKeyHTTP(h, key, "GET", "/v1/models/"+model, "")
		var result gateway.OpenAIModelObject
		if rec.Code != want || want == 200 && (json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.ID != "org/Demo") {
			t.Errorf("请求模型详情 %s 返回 %d，预期 %d 且成功时只可返回授权模型", model, rec.Code, want)
		}
	}
	for _, unpin := range []bool{false, true} {
		if unpin {
			unpinGatewayKeyForTest(t, h, k.Key.ID)
		}
		check(k.RawKey, "org/Demo", 200)
		check(k.RawKey, "Demo", 200)
		check(k.RawKey, "org/demo", 404)
		check(k.RawKey, "demo", 404)
		check(k.RawKey, "other/Demo", 404)
	}
	check(ordinary.RawKey, "org/demo", 200)
	check(ordinary.RawKey, "demo", 200)
}

func TestFixedKeyRotateKeepsSharedRPM(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-gateway-rate"))(h.gwSvc)
	k := createFixedModelKey(t, h, "org/Demo")
	rpm := 1
	if _, err := h.gwSvc.UpdateKey(t.Context(), k.Key.ID, gateway.GatewayKeyPatchInput{RateLimitRPM: &rpm}); err != nil {
		t.Fatal(err)
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); err != nil {
		t.Fatal(err)
	}
	next, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Fatal("旧凭据应在轮换后立即失效")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), next.RawKey, "chat"); !errors.Is(err, gateway.ErrRateLimited) {
		t.Error("同一固定密钥轮换时不能重置已消耗的共享限额")
	}
	if rec := fixedKeyHTTP(h, next.RawKey, "GET", "/v1/models", ""); rec.Code != http.StatusOK {
		t.Errorf("只读模型发现不应消耗限额，得到 %d", rec.Code)
	}
}

func TestFixedKeyExpiredAfterUnpin(t *testing.T) {
	for _, binding := range []string{"fixed", "independent"} {
		t.Run(binding, func(t *testing.T) {
			h := newGatewayHarness(t, core.ModeSimulation)
			gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-gateway-expiry"))(h.gwSvc)
			k := createFixedModelKey(t, h, "org/Demo")
			if binding == "independent" {
				unpinGatewayKeyForTest(t, h, k.Key.ID)
			}
			path := "/api/gateway/keys/" + k.Key.ID
			for _, enabled := range []bool{true, false, true} {
				check := func(source string, item gateway.GatewayKey) {
					t.Helper()
					wantKey := ""
					if enabled {
						wantKey = k.RawKey
					}
					if item.ID != k.Key.ID || !item.IsExpired || item.Enabled != enabled || item.RawKey != wantKey {
						t.Errorf("%s 应按启停状态回显管理员密钥并标记已过期，enabled=%t", source, enabled)
					}
				}
				body := `{"expires_at":"2020-01-01T00:00:00Z","enabled":` + strconv.FormatBool(enabled) + `}`
				rec := fixedKeyHTTP(h, h.adminToken, "PATCH", path, body)
				var patched gateway.GatewayKey
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &patched) != nil {
					t.Fatalf("更新密钥失败，HTTP %d", rec.Code)
				}
				check("PATCH", patched)
				got, err := h.gwSvc.GetKey(t.Context(), k.Key.ID)
				if err != nil {
					t.Fatal(err)
				}
				check("GetKey", got)
				rec = fixedKeyHTTP(h, h.adminToken, "GET", "/api/gateway/keys", "")
				var list struct{ Items []gateway.GatewayKey }
				if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &list) != nil || len(list.Items) != 1 {
					t.Fatalf("获取密钥列表失败，HTTP %d", rec.Code)
				}
				check("GET", list.Items[0])
				rec = fixedKeyHTTP(h, k.RawKey, "GET", "/v1/models", "")
				if rec.Code != 401 || enabled && !strings.Contains(rec.Body.String(), "key_expired") || strings.Contains(rec.Body.String(), k.RawKey) {
					t.Errorf("过期或停用的密钥应拒绝鉴权且不得泄露，HTTP %d", rec.Code)
				}
			}
			if next, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID); !errors.Is(err, gateway.ErrInvalidRequest) || next.RawKey != "" {
				t.Error("仍保留模式限制的过期密钥须先续期再轮换")
			}
			if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyExpired) {
				t.Error("轮换被拒后应保留原到期状态")
			}
			future := ""
			current, err := h.gwSvc.UpdateKey(t.Context(), k.Key.ID, gateway.GatewayKeyPatchInput{ExpiresAt: &future})
			if err != nil || current.FixedMode != "simulation" || current.RawKey != k.RawKey || current.IsExpired {
				t.Error("续期应保留密钥和原模式限制")
			}
		})
	}
}

// 在鉴权结束后、请求体被读取前切换模式，不依赖异步写盘周期或调度时序。
type modeSwitchBody struct {
	io.Reader
	switchMode func()
}

func (b *modeSwitchBody) Read(p []byte) (int, error) {
	if b.switchMode != nil {
		b.switchMode()
		b.switchMode = nil
	}
	return b.Reader.Read(p)
}

func TestFixedKeyAsyncAuditKeepsAuthenticatedMode(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/Demo")
	gateway.WithAsyncRequestLog()(h.gwSvc)
	t.Cleanup(func() { h.gwSvc.FlushRequestLogs(5 * time.Second) })
	body := &modeSwitchBody{
		Reader: strings.NewReader(`{"model":"other/Demo","messages":[{"role":"user","content":"hi"}]}`),
		switchMode: func() {
			if _, err := h.store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES ('runtime_mode','"live"',?)`, core.UTCNowISO()); err != nil {
				t.Fatal(err)
			}
		},
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", body)
	req.Header.Set("Authorization", "Bearer "+k.RawKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != 403 || h.gwSvc.RuntimeMode(t.Context()) != core.ModeLive {
		t.Fatalf("请求中途切换模式后仍需按原密钥拒绝跨模型调用，实际 %d", rec.Code)
	}
	h.gwSvc.FlushRequestLogs(5 * time.Second)
	var mode string
	if err := h.store.Reader().QueryRow(`SELECT mode FROM gateway_requests WHERE key_id=? AND status_code=403`, k.Key.ID).Scan(&mode); err != nil || mode != "simulation" {
		t.Errorf("拒绝日志应保留鉴权时模式 simulation，实际 %q，错误 %v", mode, err)
	}
}

func TestFixedKeyStaleAdminConfirmation(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-confirm-key"))(h.gwSvc)
	for _, method := range []string{"POST", "PATCH", "DELETE"} {
		t.Run(method, func(t *testing.T) {
			k := createFixedModelKey(t, h, "org/"+method)
			previousVersion := core.GatewayKeyVersion(k.Key.ID, core.HashToken(k.RawKey))
			next, err := h.gwSvc.RotateKey(t.Context(), k.Key.ID)
			if err != nil {
				t.Fatal(err)
			}
			version := core.GatewayKeyVersion(k.Key.ID, core.HashToken(next.RawKey))
			if previousVersion == version || k.Key.KeyVersion != previousVersion || next.Key.KeyVersion != version {
				t.Fatal("签发和轮换回执应携带各自的版本标识")
			}
			path := "/api/gateway/keys/" + k.Key.ID
			body := ""
			switch method {
			case "POST":
				path += "/rotate"
			case "PATCH":
				body = `{"rate_limit_rpm":18}`
			case "DELETE":
				off := false
				if _, err = h.gwSvc.UpdateKey(t.Context(), k.Key.ID, gateway.GatewayKeyPatchInput{Enabled: &off}); err != nil {
					t.Fatal(err)
				}
			}
			check := func(binding, expected string, want int) {
				t.Helper()
				rec := fixedKeyHTTP(h, h.adminToken, method, path+"?expected_binding="+binding+"&expected_key_version="+expected, body)
				if rec.Code != want {
					t.Fatalf("过期确认或重试响应 %d，预期 %d", rec.Code, want)
				}
				if want == 409 {
					if !strings.Contains(rec.Body.String(), "刷新") || strings.Contains(rec.Body.String(), next.RawKey) {
						t.Fatal("过期确认应提示刷新且不回显密钥")
					}
					got, err := h.gwSvc.GetKey(t.Context(), k.Key.ID)
					if err != nil || got.KeyVersion != version || got.RateLimitRPM != k.Key.RateLimitRPM || method != "DELETE" && got.RawKey != next.RawKey {
						t.Fatal("过期确认不得修改最新密钥或策略")
					}
				}
			}
			check("fixed", previousVersion, 409)
			check("independent", version, 409)
			check("fixed", version, 200)
		})
	}
}

func TestFixedKeyConcurrentRotationWithOneConfirmation(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	gateway.WithVault(core.NewVaultWithSecret(t.TempDir(), "fake-key-rotation-race"))(h.gwSvc)
	k := createFixedModelKey(t, h, "org/Demo")
	keys, err := h.gwSvc.ListKeys(t.Context())
	if err != nil || len(keys) != 1 || keys[0].KeyVersion == "" {
		t.Fatal("管理员列表缺少凭据版本")
	}
	path := "/api/gateway/keys/" + k.Key.ID + "/rotate?expected_binding=fixed&expected_key_version=" + keys[0].KeyVersion
	start := make(chan struct{})
	receipts := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() {
			<-start
			receipts <- fixedKeyHTTP(h, h.adminToken, "POST", path, "")
		}()
	}
	close(start)
	a, b := <-receipts, <-receipts
	if a.Code == http.StatusConflict {
		a, b = b, a
	}
	if a.Code != http.StatusOK || b.Code != http.StatusConflict {
		t.Fatalf("同一版本并发轮换只应提交一次，实际 %d 和 %d", a.Code, b.Code)
	}
	var next gateway.GatewayKeyCreateResult
	if json.Unmarshal(a.Body.Bytes(), &next) != nil || next.RawKey == "" || next.Key.KeyVersion == keys[0].KeyVersion {
		t.Fatal("成功回执未提供新版凭据")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), next.RawKey, "chat"); err != nil {
		t.Error("并发请求覆盖了成功返回的凭据")
	}
	if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
		t.Error("原凭据未失效")
	}
}

func TestFixedKeyMalformedPolicy(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/Demo")
	for _, unpin := range []bool{false, true} {
		if unpin {
			unpinGatewayKeyForTest(t, h, k.Key.ID)
		}
		for _, tc := range []struct{ allowed, scopes string }{
			{`["org/Demo","org/demo"]`, `["chat"]`},
			{`["org/Demo",null]`, `["chat"]`},
			{`["org/Demo "]`, `["chat"]`},
			{`["org/Demo"]`, `["chat",42]`},
			{`["org/Demo"]`, `["chat","unknown"]`},
			{`["org/Demo"]`, `["chat","mcp"]`},
		} {
			if _, err := h.store.SQL.Exec(`UPDATE gateway_keys SET allowed_models_json=?, scopes_json=? WHERE id=?`, tc.allowed, tc.scopes, k.Key.ID); err != nil {
				t.Fatal(err)
			}
			if _, err := h.gwSvc.VerifyGatewayKey(t.Context(), k.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyUnauthorized) {
				t.Errorf("策略异常时不能按普通密钥规则清洗后放行，解绑=%t，模型=%s，权限=%s", unpin, tc.allowed, tc.scopes)
			}
		}
	}
}

func TestFixedKeyExactRoutingAcrossProtocols(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	k := createFixedModelKey(t, h, "org/whisper")
	if _, err := h.gwSvc.UpdateKey(t.Context(), k.Key.ID, gateway.GatewayKeyPatchInput{
		Scopes: []string{"chat", "messages", "embeddings", "images", "videos", "audio"},
	}); err != nil {
		t.Fatal(err)
	}
	for _, proto := range []string{"openai-chat", "openai-image", "openai-video", "audio-speech", "audio-transcriptions"} {
		seedSimNodeAndDep(t, h.store, "other-"+proto, "other/whisper", proto)
		seedSimNodeAndDep(t, h.store, "case-"+proto, "org/Whisper", proto)
		seedSimNodeAndDep(t, h.store, "space-"+proto, "org/whisper ", proto)
	}
	var listing struct {
		Data []gateway.OpenAIModelObject `json:"data"`
	}
	rec := fixedKeyHTTP(h, k.RawKey, "GET", "/v1/models", "")
	if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &listing) != nil || len(listing.Data) != 0 {
		t.Error("精确模型未上线时不应列出同名、大小写不同或尾随空格的存量部署")
	}
	const chat = `{"model":"whisper","messages":[{"role":"user","content":"hi"}],"max_tokens":8}`
	cases := []struct{ path, body, proto string }{
		{"/v1/chat/completions", chat, "openai-chat"},
		{"/v1/messages", chat, "openai-chat"},
		{"/v1/embeddings", `{"model":"whisper","input":"test"}`, "openai-chat"},
		{"/v1/images/generations", `{"model":"whisper","prompt":"test"}`, "openai-image"},
		{"/v1/videos/generations", `{"model":"whisper","prompt":"test"}`, "openai-video"},
		{"/v1/audio/speech", `{"model":"whisper","input":"test"}`, "audio-speech"},
		{"/v1/audio/transcriptions", "", "audio-transcriptions"},
	}
	checkRoutes := func(want int) {
		t.Helper()
		for _, tc := range cases {
			var rec *httptest.ResponseRecorder
			if tc.body == "" {
				rec = httptest.NewRecorder()
				h.router.ServeHTTP(rec, transcriptionUpload(t, k.RawKey, 8, "json"))
			} else {
				rec = fixedKeyHTTP(h, k.RawKey, "POST", tc.path, tc.body)
			}
			node := rec.Header().Get("X-Nexus-Node-Id")
			if rec.Code != want || want == 200 && node != "ours-"+tc.proto {
				t.Errorf("短名请求 %s 返回 %d，节点 %q，预期 %d 且仅允许精确模型", tc.path, rec.Code, node, want)
			}
		}
	}
	checkRoutes(404)
	for _, proto := range []string{"openai-chat", "openai-image", "openai-video", "audio-speech", "audio-transcriptions"} {
		seedSimNodeAndDep(t, h.store, "ours-"+proto, "org/whisper", proto)
	}
	checkRoutes(200)
	unpinGatewayKeyForTest(t, h, k.Key.ID)
	checkRoutes(200)
}
