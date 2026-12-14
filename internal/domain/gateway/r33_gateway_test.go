package gateway

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func r33Post(r http.Handler, k, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+k)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	return rec
}
func TestR33KeyBeforeRanking(t *testing.T) {
	s, _, r, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	key, err := s.CreateKey(t.Context(), GatewayKeyCreateInput{Name: "范围", Scopes: []string{"chat"}, AllowedModels: []string{"org/demo"}})
	if err != nil {
		t.Fatal(err)
	}
	seedR29NodeAndDep(t, s, "short", "http://example.test", "demo", "openai-chat", "simulation", "", "", false)
	body := `{"model":"demo","messages":[{"role":"user","content":"hi"}]}`
	if got := r33Post(r, key.RawKey, "/v1/chat/completions", body); got.Code != 403 {
		t.Error("短名部署被放行", got.Code)
	}
	seedR29NodeAndDep(t, s, "allowed", "http://example.test", "org/demo", "openai-chat", "simulation", "", "", false)
	if got := r33Post(r, key.RawKey, "/v1/chat/completions", body); got.Code != 200 || got.Header().Get("X-Nexus-Node-Id") != "allowed" {
		t.Error("错误节点", got.Code, got.Header())
	}
	for range 10 {
		s.RecordNodeFailure(t.Context(), "allowed", "模拟异常")
	}
	if got := r33Post(r, key.RawKey, "/v1/chat/completions", body); got.Code != 503 {
		t.Error("熔断错误", got.Code)
	}
}
func TestR33MediaURLs(t *testing.T) {
	s, _, r, _, k := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, s, "a", "http://example.test", "demo", "openai-chat", "simulation", "", "", false)
	for _, block := range []string{`{"image_url":{"url":"https://example.test/i"}}`, `{"audio_url":"https://example.test/a"}`, `{"video_url":{"url":"https://example.test/v"}}`, `{"type":"image","source":{"type":"url","url":"https://example.test/i"}}`} {
		for _, p := range []string{"/v1/messages", "/v1/chat/completions"} {
			if got := r33Post(r, k, p, `{"model":"demo","messages":[{"role":"user","content":[`+block+`]}]}`); got.Code != 400 {
				t.Error("未拦截", p, block, got.Code)
			}
		}
	}
}
func TestR33EmptyEndpointAndPing(t *testing.T) {
	s, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, s, "other", "http://example.test", "org/demo", "openai-chat", "simulation", "", "", false)
	for _, tc := range [][2]string{{"other/demo", "auto"}, {"org/demo", "openai-image"}} {
		if p, err := s.PingGateway(t.Context(), tc[0], tc[1]); err != nil || p.OK {
			t.Error(tc, p, err)
		}
	}
	seedR29NodeAndDep(t, s, "empty", "", "org/empty", "openai-chat", "simulation", "", "", false)
	if models, err := s.ListAvailableModels(t.Context()); err != nil || len(models) < 1 {
		t.Error(models, err)
	}
}
func TestR33KeyPatchColumns(t *testing.T) {
	svc, store, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	ks, err := svc.ListKeys(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, err = store.SQL.Exec(`CREATE TRIGGER deny_enable BEFORE UPDATE OF enabled ON gateway_keys BEGIN SELECT RAISE(ABORT,'touch enabled'); END`)
	if err != nil {
		t.Fatal(err)
	}
	name := "只改备注"
	if _, err = svc.UpdateKey(t.Context(), ks[0].ID, GatewayKeyPatchInput{Name: &name}); err != nil {
		t.Error(err)
	}
}
func TestR33Speech(t *testing.T) {
	svc, store, r, _, k := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, svc, "music", "http://example.test", "minimax-music3", "audio-speech", "simulation", "", "", true)
	_, err := store.SQL.Exec(`INSERT INTO voice_profiles(id,name,name_key,ref_audio,kind,created_at,updated_at) VALUES ('test','演练','演练',?,'clone','','')`, []byte("test"))
	if err != nil {
		t.Fatal(err)
	}
	if got := r33Post(r, k, "/v1/audio/speech", `{"model":"minimax-music3","voice":"演练","input":"hi"}`); got.Code != 200 {
		t.Error(got.Code, got.Body.String())
	}
	for _, field := range []string{"response_format", "speed", "seed", "steps", "num_inference_steps"} {
		if got := r33Post(r, k, "/v1/audio/speech", `{"model":"minimax-music3","input":"hi","`+field+`":{}}`); got.Code != 422 {
			t.Error(field, got.Code)
		}
	}
}
func TestR33EndpointGuard(t *testing.T) {
	svc := NewService(openGatewayInternalTestStore(t, "guard.db"), WithHTTPClient(&http.Client{}))
	if svc.httpClient.CheckRedirect == nil {
		t.Error("注入客户端未限制重定向")
	}
	for _, url := range []string{"http://metadata.google.internal", "http://169.254.169.254", "http://192.0.0.192"} {
		if _, err := svc.resolveEndpoint(t.Context(), RouteTarget{EndpointURL: url}); err == nil {
			t.Error("未拒绝保留地址", url)
		}
	}
}

type r33DeadlineWriter struct {
	*httptest.ResponseRecorder
	set int
}

func (w *r33DeadlineWriter) SetWriteDeadline(d time.Time) error {
	if !d.IsZero() {
		w.set++
	}
	return nil
}
