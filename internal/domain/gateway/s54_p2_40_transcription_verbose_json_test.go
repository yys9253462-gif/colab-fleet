package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P240TranscriptionVerboseJSONContract 验证 S53-P2-40（网关侧与 rt-python 内置引擎对齐）：
// 1) 网关对带空白/大写的 " VERBOSE_JSON " 归一化透传为 "verbose_json" 并接收标准及静音 verbose_json 响应；
// 2) 当上游静默降级返回纯 {"text":"..."}（缺少 segments/words/duration 元数据）时，网关拒绝当作 verbose_json 放行；
// 3) 演练模式 verbose_json 补齐 model 字段，与内置转写引擎返回结构保持一致。
func TestS54S53P240TranscriptionVerboseJSONContract(t *testing.T) {
	var mu sync.Mutex
	var gotFormats []string
	var nextBody string

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseMultipartForm(1 << 20)
		mu.Lock()
		gotFormats = append([]string(nil), r.MultipartForm.Value["response_format"]...)
		body := nextBody
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(body))
	}))
	defer up.Close()

	svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	seedR29NodeAndDep(t, svc, "node-asr-v", up.URL, "openai/whisper-large-v3-turbo", "audio-transcriptions", "live", "{}", core.UTCNowISO(), true)

	// 1. 标准有声 verbose_json（与 rt-python transcription_server.py 契约一致）
	mu.Lock()
	nextBody = `{"task":"transcribe","language":"","duration":1.25,"text":"星穹转写测试","segments":[{"id":0,"start":0.0,"end":1.25,"text":"星穹转写测试"}],"model":"openai/whisper-large-v3-turbo"}`
	mu.Unlock()
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, makeF45MultipartTranscription(t, apiKey, "openai/whisper-large-v3-turbo", []string{" VERBOSE_JSON "}))
	if rec.Code != http.StatusOK {
		t.Fatalf("标准 verbose_json 应返 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	if len(gotFormats) != 1 || gotFormats[0] != "verbose_json" {
		mu.Unlock()
		t.Fatalf("转发上游的 response_format 应归一化为 verbose_json，实际 %#v", gotFormats)
	}
	mu.Unlock()

	// 2. 静音录音 verbose_json（text="", duration=0.0, segments=[]）必须放行 200
	mu.Lock()
	nextBody = `{"task":"transcribe","language":"","duration":0.0,"text":"","segments":[],"model":"openai/whisper-large-v3-turbo"}`
	mu.Unlock()
	recSilent := httptest.NewRecorder()
	r.ServeHTTP(recSilent, makeF45MultipartTranscription(t, apiKey, "openai/whisper-large-v3-turbo", []string{"verbose_json"}))
	if recSilent.Code != http.StatusOK {
		t.Fatalf("静音录音 verbose_json 应返 200，实际 %d body=%s", recSilent.Code, recSilent.Body.String())
	}

	// 3. 反向契约：上游忽略 verbose_json 静默降级返回纯 {"text":"only"} 时必须判 502（不得假绿透传）
	mu.Lock()
	nextBody = `{"text":"only"}`
	mu.Unlock()
	recDowngraded := httptest.NewRecorder()
	r.ServeHTTP(recDowngraded, makeF45MultipartTranscription(t, apiKey, "openai/whisper-large-v3-turbo", []string{"verbose_json"}))
	if recDowngraded.Code != http.StatusBadGateway {
		t.Fatalf("上游静默降级返回纯 text JSON 应被 verbose_json 契约校验拦为 502，实际 %d body=%s", recDowngraded.Code, recDowngraded.Body.String())
	}

	// 4. 演练模式 verbose_json 应返回与内置引擎对齐的完整字段（含 model、task、duration、text、segments）
	simSvc, _, simR, _, simKey := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, simSvc, "node-sim-asr", "http://example.test", "openai/whisper-large-v3-turbo", "audio-transcriptions", "simulation", "{}", core.UTCNowISO(), true)
	simRec := httptest.NewRecorder()
	simR.ServeHTTP(simRec, makeF45MultipartTranscription(t, simKey, "openai/whisper-large-v3-turbo", []string{"verbose_json"}))
	if simRec.Code != http.StatusOK {
		t.Fatalf("演练 verbose_json 应返 200，实际 %d body=%s", simRec.Code, simRec.Body.String())
	}
	var simOut map[string]any
	if err := json.Unmarshal(simRec.Body.Bytes(), &simOut); err != nil {
		t.Fatalf("解析演练 verbose_json 响应失败: %v", err)
	}
	if simOut["model"] != "openai/whisper-large-v3-turbo" || simOut["segments"] == nil || simOut["task"] != "transcribe" {
		t.Fatalf("演练 verbose_json 缺少对齐字段: %v", simOut)
	}
}
