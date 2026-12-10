package gateway_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// 训练音色：节点缺权重返回 409 lora_missing 时，网关推送服务器上的 LoRA 后重试一次。
func TestR19LoraVoicePushedOnDemand(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)
	var calls, pushes int32
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		if atomic.AddInt32(&calls, 1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = w.Write([]byte(`{"detail":"lora_missing"}`))
			return
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testWAV(1, 16000))
	}))
	defer srv.Close()
	loraRoot := t.TempDir()
	gateway.WithVoiceLoras(loraRoot, func(_ context.Context, nodeID, voiceID, dir string) error {
		atomic.AddInt32(&pushes, 1)
		if nodeID != "node-vox" {
			t.Errorf("推送到了错误的节点 %s", nodeID)
		}
		return nil
	})(h.gwSvc)
	h.seedDeployment(t, "node-vox", "G4", srv.URL, "openbmb/VoxCPM2", "openai-audio", "live", "", 12, 800)
	h.seedDeployment(t, "node-omni", "G4", srv.URL, "k2-fsa/OmniVoice", "openai-audio", "live", "", 12, 800)
	now := core.UTCNowISO()
	if _, err := h.store.SQL.Exec(`INSERT INTO recipes (id,name,category,description,builtin,workflow_json,extracted_params_json,created_at,updated_at) VALUES ('rcp-b','b','audio','',1,'{}','[]',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	_, _ = h.store.SQL.Exec(`UPDATE recipe_deployments SET recipe_id='rcp-b'`)
	id := gateway.NewVoiceID()
	dir := h.gwSvc.VoiceLoraDir(id)
	_ = os.MkdirAll(dir, 0o700)
	_ = os.WriteFile(filepath.Join(dir, "lora_weights.safetensors"), []byte("x"), 0o600)
	if _, err := h.gwSvc.RegisterTrainedVoice(context.Background(), id, "训练音色甲", "", "voxcpm2", nil); err != nil {
		t.Fatal(err)
	}
	call := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"`+model+`","input":"你好","voice":"训练音色甲"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("openbmb/VoxCPM2"); rec.Code != http.StatusOK {
		t.Fatalf("训练音色合成失败: %d %s", rec.Code, rec.Body.String())
	}
	if pushes != 1 || calls != 2 || got["lora_id"] != id || got["reference_audio_b64"] != nil {
		t.Fatalf("推送重试异常: pushes=%d calls=%d payload=%v", pushes, calls, got)
	}
	if rec := call("k2-fsa/OmniVoice"); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "只能用 VoxCPM2") {
		t.Fatalf("训练音色用于非 VoxCPM2 应拒绝: %d %s", rec.Code, rec.Body.String())
	}
	if _, err := h.gwSvc.ValidateVoiceName(context.Background(), "训练音色甲"); err == nil {
		t.Fatal("重名应被拒绝")
	}
	t.Run("推送结束前客户端已取消", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		gateway.WithVoiceLoras(loraRoot, func(context.Context, string, string, string) error {
			cancel()
			return nil
		})(h.gwSvc)
		var attempts int
		gateway.WithEndpointResolver(func(_ context.Context, _, endpoint, _ string) (string, error) {
			attempts++
			return endpoint, nil
		})(h.gwSvc)
		atomic.StoreInt32(&calls, 0)
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"你好","voice":"训练音色甲"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req.WithContext(ctx))
		if attempts != 1 || rec.Code != 499 {
			t.Errorf("取消后不应再次请求推理，实际尝试 %d 次、状态码 %d", attempts, rec.Code)
		}
	})
}

// 训练音色按训练模型系列路由：Qwen3-TTS 训练音色可用于 CustomVoice/VoiceDesign，不能用于 VoxCPM2。
func TestR19TrainedVoiceRoutesByFamily(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testWAV(1, 16000))
	}))
	defer srv.Close()
	gateway.WithVoiceLoras(t.TempDir(), func(context.Context, string, string, string) error { return nil })(h.gwSvc)
	h.seedDeployment(t, "node-q", "G4", srv.URL, "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "openai-audio", "live", "", 12, 800)
	h.seedDeployment(t, "node-v", "G4", srv.URL, "openbmb/VoxCPM2", "openai-audio", "live", "", 12, 800)
	now := core.UTCNowISO()
	_, _ = h.store.SQL.Exec(`INSERT INTO recipes (id,name,category,description,builtin,workflow_json,extracted_params_json,created_at,updated_at) VALUES ('rcp-b','b','audio','',1,'{}','[]',?,?)`, now, now)
	_, _ = h.store.SQL.Exec(`UPDATE recipe_deployments SET recipe_id='rcp-b'`)
	id := gateway.NewVoiceID()
	if _, err := h.gwSvc.RegisterTrainedVoice(context.Background(), id, "千问训练音", "", "qwen3tts", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := h.gwSvc.RegisterTrainedVoice(context.Background(), gateway.NewVoiceID(), "坏模型", "", "kokoro", nil); err == nil {
		t.Fatal("未知训练模型应拒绝")
	}
	call := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"`+model+`","input":"你好","voice":"千问训练音"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice"); rec.Code != http.StatusOK || got["lora_id"] != id {
		t.Fatalf("Qwen 训练音色应路由到 CustomVoice: %d %s %v", rec.Code, rec.Body.String(), got)
	}
	if rec := call("openbmb/VoxCPM2"); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "Qwen3-TTS") {
		t.Fatalf("Qwen 训练音色用于 VoxCPM2 应拒绝: %d %s", rec.Code, rec.Body.String())
	}
}
