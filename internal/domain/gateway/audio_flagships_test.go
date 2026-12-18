package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestDrama3ReferencesBridgeAndQwen3ASRRouting(t *testing.T) {
	wavBytes := makeR29TestWAV(4, 24000)
	respWAV := makeR29TestWAV(1, 24000)
	var mu sync.Mutex
	var lastPayload map[string]any

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastPayload = body
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(respWAV)
	}))
	defer up.Close()

	svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := t.Context()

	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{
		Name:     "广播剧男主",
		RefText:  "这里是戏剧参考对白",
		AudioB64: base64.StdEncoding.EncodeToString(wavBytes),
	}); err != nil {
		t.Fatalf("创建克隆音色失败: %v", err)
	}

	seedS54RecipeDeployment(
		t, svc, "node-drama3", up.URL, "model-drama-3-int4", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"drama3_sglang_omni"}`,
		"fishaudio/drama-3-int4", "audio-speech", "{}",
	)

	req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(
		`{"model":"fishaudio/drama-3-int4","input":"<|speaker:0|>你好世界","voice":"广播剧男主"}`,
	))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("Drama 3 克隆音色请求应返回 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	got := lastPayload
	mu.Unlock()
	if _, leaked := got["reference_audio_b64"]; leaked {
		t.Fatalf("Drama 3（SGLang Omni）不应收到 reference_audio_b64 字段: %v", got)
	}
	refs, ok := got["references"].([]any)
	if !ok || len(refs) != 1 {
		t.Fatalf("Drama 3 必须将克隆录音桥接为 references 数组，实际: %#v", got["references"])
	}
	firstRef, _ := refs[0].(map[string]any)
	audioPath, _ := firstRef["audio_path"].(string)
	wantPrefix := "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(wavBytes)
	if audioPath != wantPrefix || firstRef["text"] != "这里是戏剧参考对白" {
		t.Fatalf("Drama 3 references 字段不符: %#v", firstRef)
	}

	// 反向验证：Drama 3 不支持 seed，必须在网关前置拦截返回 422
	badReq := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(
		`{"model":"fishaudio/drama-3-int4","input":"测试","seed":42}`,
	))
	badReq.Header.Set("Authorization", "Bearer "+apiKey)
	badReq.Header.Set("Content-Type", "application/json")
	badRec := httptest.NewRecorder()
	r.ServeHTTP(badRec, badReq)
	if badRec.Code != http.StatusUnprocessableEntity || !strings.Contains(badRec.Body.String(), "种子") {
		t.Fatalf("Drama 3 传 seed 应前置返回 422，实际 %d body=%s", badRec.Code, badRec.Body.String())
	}
}
