package gateway_test

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func transcriptionUpload(t *testing.T, key string, size int64, format string) *http.Request {
	t.Helper()
	body, err := os.CreateTemp(t.TempDir(), "upload-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { body.Close() })
	mw := multipart.NewWriter(body)
	for _, f := range [][2]string{{"model", "whisper"}, {"language", "en"}, {"response_format", format}, {"timestamp_granularities[]", "word"}, {"timestamp_granularities[]", "segment"}} {
		if err := mw.WriteField(f[0], f[1]); err != nil {
			t.Fatal(err)
		}
	}
	part, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {multipart.FileContentDisposition("file", "my recording.wav")},
		"Content-Type":        {"audio/wav"},
	})
	if err != nil {
		t.Fatal(err)
	}
	block := make([]byte, 32<<10)
	for size > 0 {
		n := min(int64(len(block)), size)
		if _, err := part.Write(block[:n]); err != nil {
			t.Fatal(err)
		}
		size -= n
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := body.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", body)
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

func TestTranscriptionUploadBoundaryAndMultipart(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	key := createTestAPIKey(t, h)
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Error(err)
			return
		}
		defer r.MultipartForm.RemoveAll()
		f, header, err := r.FormFile("file")
		if err != nil {
			t.Error(err)
			return
		}
		defer f.Close()
		n, err := io.Copy(io.Discard, f)
		if err != nil || n != 32<<20 || header.Filename != "my recording.wav" || header.Header.Get("Content-Type") != "audio/wav" {
			t.Errorf("upstream bytes=%d file=%q type=%q err=%v", n, header.Filename, header.Header.Get("Content-Type"), err)
		}
		if r.FormValue("model") != "qa/whisper" || r.FormValue("language") != "en" || strings.Join(r.MultipartForm.Value["timestamp_granularities[]"], ",") != "word,segment" {
			t.Error("multipart fields changed")
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"text":"received"}`)
	}))
	defer up.Close()
	h.seedDeployment(t, "asr", "CPU", up.URL, "qa/whisper", "openai-audio", "live", "{}", 1, 1)
	for _, tc := range []struct {
		name          string
		size          int64
		want          int
		upstreamCalls int32
	}{
		{"exactly_32_MiB", 32 << 20, http.StatusOK, 1},
		{"one_byte_over", (32 << 20) + 1, http.StatusRequestEntityTooLarge, 0},
		{"oversized_request", 42 << 20, http.StatusRequestEntityTooLarge, 0},
		{"empty_file", 0, http.StatusBadRequest, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := calls.Load()
			rec := httptest.NewRecorder()
			h.router.ServeHTTP(rec, transcriptionUpload(t, key, tc.size, "json"))
			if rec.Code != tc.want || calls.Load()-before != tc.upstreamCalls {
				t.Fatalf("status=%d upstream calls=%d body=%s", rec.Code, calls.Load()-before, rec.Body.String())
			}
		})
	}
}

func TestAudioResponseFormatMismatch(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	key := createTestAPIKey(t, h)
	wav := readSimulationSample(t, "simulation.wav")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/audio/speech" {
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write(wav)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"text":"received"}`)
	}))
	defer up.Close()
	h.seedDeployment(t, "audio", "CPU", up.URL, "qa/whisper", "openai-audio", "live", "{}", 1, 1)
	speech := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"whisper","input":"test","response_format":"mp3"}`))
	speech.Header.Set("Authorization", "Bearer "+key)
	speech.Header.Set("Content-Type", "application/json")
	for _, req := range []*http.Request{speech, transcriptionUpload(t, key, 8, "text")} {
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("%s accepted mismatched format, status=%d", req.URL.Path, rec.Code)
		}
	}
}

func TestSimulatedTranscriptionResponseFormats(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	key := createTestAPIKey(t, h)
	h.seedDeployment(t, "asr", "CPU", "http://127.0.0.1:1", "qa/whisper", "openai-audio", "simulation", "{}", 1, 1)
	for _, tc := range []struct{ format, ct, prefix string }{
		{"json", "application/json", "{"}, {"verbose_json", "application/json", "{"},
		{"text", "text/plain", ""}, {"srt", "application/x-subrip", "1\n"},
		{"vtt", "text/vtt", "WEBVTT\n"},
	} {
		t.Run(tc.format, func(t *testing.T) {
			rec := httptest.NewRecorder()
			h.router.ServeHTTP(rec, transcriptionUpload(t, key, 1, tc.format))
			if rec.Code != 200 || rec.Header().Get("X-Nexus-Mode") != "simulation" || !strings.HasPrefix(rec.Header().Get("Content-Type"), tc.ct) ||
				!strings.HasPrefix(rec.Body.String(), tc.prefix) || !bytes.Contains(rec.Body.Bytes(), []byte("演练")) {
				t.Fatalf("%s status=%d headers=%v body=%s", tc.format, rec.Code, rec.Header(), rec.Body.String())
			}
			if tc.format == "verbose_json" {
				var out map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || out["segments"] == nil {
					t.Fatal("missing verbose segments")
				}
			}
		})
	}
}
