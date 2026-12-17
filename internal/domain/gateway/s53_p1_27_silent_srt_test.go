package gateway_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS53SilentSubtitleTranscriptionIsNotFailure 验证 P1-27：静音录音按 srt 转写时内置引擎合法返回单换行，
// 网关须原样返回 200，反复出现也不能把健康节点熔断；空 vtt 头与空 text 同样放行。
func TestS53SilentSubtitleTranscriptionIsNotFailure(t *testing.T) {
	for _, tc := range []struct{ format, mediaType, body string }{
		{"srt", "application/x-subrip", "\n"},
		{"srt", "text/plain; charset=utf-8", "\n"},
		{"vtt", "text/vtt", "WEBVTT\n\n\n"},
		{"text", "text/plain; charset=utf-8", ""},
	} {
		t.Run(tc.format+"/"+tc.mediaType, func(t *testing.T) {
			h := newGatewayHarness(t, core.ModeLive)
			key := createTestAPIKey(t, h)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.mediaType)
				io.WriteString(w, tc.body)
			}))
			defer up.Close()
			h.seedDeployment(t, "asr-silent", "CPU", up.URL, "qa/whisper", "openai-audio", "live", "{}", 1, 1)
			for i := 0; i < 4; i++ {
				rec := httptest.NewRecorder()
				h.router.ServeHTTP(rec, transcriptionUpload(t, key, 8, tc.format))
				if rec.Code != http.StatusOK {
					t.Fatalf("第 %d 次静音转写返回 %d：%s", i+1, rec.Code, rec.Body.String())
				}
			}
			if h.gwSvc.IsCircuitOpen("asr-silent") {
				t.Fatal("合法空转写被计入节点熔断")
			}
		})
	}
}

// TestS53EmptySubtitleWithUnsafeTypeStillRejected 验证放行只限字幕安全类型：空 HTML 等仍判为无效响应。
func TestS53EmptySubtitleWithUnsafeTypeStillRejected(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	key := createTestAPIKey(t, h)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "\n")
	}))
	defer up.Close()
	h.seedDeployment(t, "asr-bad", "CPU", up.URL, "qa/whisper", "openai-audio", "live", "{}", 1, 1)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, transcriptionUpload(t, key, 8, "srt"))
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("空 HTML 字幕应拒绝，实际 %d", rec.Code)
	}
}
