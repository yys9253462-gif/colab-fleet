package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P239SpeechEmptyResponseFormatDroppedAndAllowsTuning 验证 S53-P2-39：
// 1) 语音合成请求显式传入空串 "response_format":"" 时删除空串键，既不阻断热调默认格式注入，也不再将空串透传内置引擎触发 422；
// 2) 非空纯空白 "response_format":"   " 仍被前置 422 拦截，不误删放行。
func TestS54S53P239SpeechEmptyResponseFormatDroppedAndAllowsTuning(t *testing.T) {
	respWAV := makeR29TestWAV(1, 16000)
	var mu sync.Mutex
	var gotBody map[string]any

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotBody = body
		mu.Unlock()
		// 复刻 multimodal_server.py:130 行为：显式收到空串 response_format 时返 422
		if raw, exists := body["response_format"]; exists {
			s, _ := raw.(string)
			if strings.ToLower(strings.TrimSpace(s)) == "" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"detail":"该内置音频运行时仅支持 response_format=wav"}`))
				return
			}
			if strings.EqualFold(strings.TrimSpace(s), "mp3") {
				w.Header().Set("Content-Type", "audio/mpeg")
				_, _ = w.Write([]byte("ID3-mock-mp3-data"))
				return
			}
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(respWAV)
	}))
	defer up.Close()

	svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	// 无热调内置音频部署
	seedR29NodeAndDep(t, svc, "node-vox-plain", up.URL, "openbmb/VoxCPM2", "audio-speech", "live", "{}", core.UTCNowISO(), true)
	// 带热调默认 response_format=wav（override_client=false）的内置音频部署
	seedR29NodeAndDep(t, svc, "node-kok-tuned", up.URL, "hexgrad/Kokoro-82M", "audio-speech", "live", `{"response_format":"wav","override_client":false}`, core.UTCNowISO(), true)
	// 带热调默认 response_format=mp3（override_client=false）的自定义非内置音频部署
	seedR29NodeAndDep(t, svc, "node-custom-tuned", up.URL, "custom/my-tts", "audio-speech", "live", `{"response_format":"mp3","override_client":false}`, core.UTCNowISO(), false)

	postSpeech := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. 无热调内置模型传 "response_format":""：必须删键转发，上游返 200 且载荷无 response_format 键
	rec1 := postSpeech(`{"model":"openbmb/VoxCPM2","input":"你好","response_format":""}`)
	if rec1.Code != http.StatusOK {
		t.Fatalf("内置模型显式空串 response_format 应删键并返 200，实际 %d body=%s", rec1.Code, rec1.Body.String())
	}
	mu.Lock()
	_, hasKey1 := gotBody["response_format"]
	mu.Unlock()
	if hasKey1 {
		t.Fatalf("无热调时显式空串 response_format 应被删除而不透传给上游，实际 payload=%v", gotBody)
	}

	// 2. 带热调默认 wav 的内置模型传 "response_format":""：应注入热调默认值 wav
	rec2 := postSpeech(`{"model":"hexgrad/Kokoro-82M","input":"你好","response_format":""}`)
	if rec2.Code != http.StatusOK {
		t.Fatalf("带热调内置模型显式空串 response_format 应注入 wav 并返 200，实际 %d body=%s", rec2.Code, rec2.Body.String())
	}
	mu.Lock()
	fmt2 := gotBody["response_format"]
	mu.Unlock()
	if fmt2 != "wav" {
		t.Fatalf("带热调内置模型显式空串应被热调默认值 wav 填充，实际 %#v", fmt2)
	}

	// 3. 带热调默认 mp3 的自定义模型传 "response_format":""：应注入热调默认值 mp3
	rec3 := postSpeech(`{"model":"custom/my-tts","input":"你好","response_format":""}`)
	if rec3.Code != http.StatusOK {
		t.Fatalf("带热调自定义模型显式空串 response_format 应注入 mp3 并返 200，实际 %d body=%s", rec3.Code, rec3.Body.String())
	}
	mu.Lock()
	fmt3 := gotBody["response_format"]
	mu.Unlock()
	if fmt3 != "mp3" {
		t.Fatalf("带热调自定义模型显式空串应被热调默认值 mp3 填充，实际 %#v", fmt3)
	}

	// 4. 非空纯空白 "   " 依然必须在前置护栏被 422 拒绝
	recBlank := postSpeech(`{"model":"openbmb/VoxCPM2","input":"你好","response_format":"   "}`)
	if recBlank.Code != http.StatusUnprocessableEntity {
		t.Fatalf("纯空白 response_format 仍应前置返 422，实际 %d body=%s", recBlank.Code, recBlank.Body.String())
	}
}
