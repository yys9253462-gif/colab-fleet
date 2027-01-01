package gateway_test

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestHTTPMediaAndEmbeddingResponses(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	key := createTestAPIKey(t, h)
	type reply struct{ mediaType, body string }
	replies := make(chan reply, 1)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		value := <-replies
		w.Header().Set("Content-Type", value.mediaType)
		io.WriteString(w, value.body)
	}))
	defer up.Close()
	api := httptest.NewServer(h.router)
	defer api.Close()
	for _, m := range []struct{ id, protocol string }{{"image", "openai-image"}, {"video", "openai-video"}, {"audio", "openai-audio"}, {"chat", "openai-chat"}} {
		h.seedDeployment(t, "node-"+m.id, "GPU", up.URL, "test/"+m.id, m.protocol, "live", "{}", 1, 1)
	}
	png := readSimulationSample(t, "simulation.png")
	mp4 := readSimulationSample(t, "simulation.mp4")
	wav := readSimulationSample(t, "simulation.wav")
	dataHeader := bytes.Index(wav, []byte("data"))
	if dataHeader < 0 {
		t.Fatal("test sample missing data chunk")
	}
	streamWAV := bytes.Clone(wav)
	binary.LittleEndian.PutUint32(streamWAV[4:], 0xffffffff)
	binary.LittleEndian.PutUint32(streamWAV[dataHeader+4:], 0xffffffff)
	emptyWAV := bytes.Clone(wav[:dataHeader+8])
	binary.LittleEndian.PutUint32(emptyWAV[4:], uint32(len(emptyWAV)-8))
	binary.LittleEndian.PutUint32(emptyWAV[dataHeader+4:], 0)
	type endpoint struct {
		path, model string
		valid       []reply
	}
	for _, ep := range []endpoint{
		{"images/generations", "image", []reply{{"application/json", `{"data":[{"b64_json":"` + base64.StdEncoding.EncodeToString(png) + `"}]}`}, {"image/png", string(png)}}},
		{"videos/generations", "video", []reply{{"application/json", `{"data":[{"url":"https://media.example.test/video.mp4"}]}`}, {"video/mp4", string(mp4)}}},
		{"audio/speech", "audio", []reply{{"audio/wav", string(wav)}, {"application/octet-stream", string(wav)}, {"audio/wav", string(streamWAV)}}},
		{"audio/transcriptions", "audio", []reply{{"application/json", `{"text":""}`}, {"text/plain", "recognized speech"}, {"text/vtt", "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\nhello"}}},
		{"embeddings", "chat", []reply{{"application/json", `{"data":[{"index":0,"embedding":[0.25,-0.75]}]}`}, {"application/json", `{"data":[{"index":0,"embedding":"AACAPw=="}]}`}}},
	} {
		valid := len(ep.valid)
		all := append(ep.valid, reply{"application/json", ""}, reply{"text/html", "<html><h1>Sign in</h1></html>"}, reply{"application/json", `{"error":{"message":"failed"}}`}, reply{"application/json", `{}`})
		if ep.path == "audio/speech" {
			all = append(all, reply{"audio/wav", string(emptyWAV)}, reply{"application/octet-stream", string(wav[:len(wav)-8])},
				reply{"audio/mpeg", "ID3-test"}, reply{"text/event-stream", "data: {}\n\n"})
		}
		for n, sample := range all {
			// 502 脏响应现已正确计入节点熔断，连续测试多个坏样本前复位熔断态以隔离单个用例。
			h.gwSvc.ResetCircuitBreakers("")
			replies <- sample
			body := bytes.NewBufferString(`{"model":"` + ep.model + `","input":"hello","prompt":"hello"}`)
			if ep.path == "audio/speech" {
				body = bytes.NewBufferString(`{"model":"audio","input":"hello","response_format":"wav"}`)
			}
			ct := "application/json"
			if ep.path == "audio/transcriptions" {
				body.Reset()
				mw := multipart.NewWriter(body)
				mw.WriteField("model", ep.model)
				part, err := mw.CreateFormFile("file", "sample.wav")
				if err != nil {
					t.Fatal(err)
				}
				part.Write(wav)
				mw.Close()
				ct = mw.FormDataContentType()
			}
			req, _ := http.NewRequest(http.MethodPost, api.URL+"/v1/"+ep.path, body)
			req.Header.Set("Authorization", "Bearer "+key)
			req.Header.Set("Content-Type", ct)
			resp, err := api.Client().Do(req)
			if err != nil {
				t.Fatal(err)
			}
			content, err := io.ReadAll(resp.Body)
			resp.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			want := http.StatusOK
			if n >= valid {
				want = http.StatusBadGateway
			}
			if resp.StatusCode != want {
				t.Fatalf("%s sample %d status=%d want=%d", ep.path, n, resp.StatusCode, want)
			}
			if want == 200 && !bytes.Equal(content, []byte(sample.body)) {
				t.Fatalf("%s changed a valid response", ep.path)
			}
			if want == 502 && (!strings.Contains(string(content), "error") || strings.Contains(string(content), "<html>")) {
				t.Fatalf("%s missing clean error", ep.path)
			}
			var recorded int
			if err := h.store.SQL.QueryRow("SELECT status_code FROM gateway_requests ORDER BY rowid DESC LIMIT 1").Scan(&recorded); err != nil || recorded != want {
				t.Fatalf("%s logged status=%d err=%v", ep.path, recorded, err)
			}
		}
	}
}

func readSimulationSample(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("samples", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestSimulationMediaAPIAssets(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	key := createTestAPIKey(t, h)
	api := httptest.NewServer(h.router)
	defer api.Close()
	for _, tc := range []struct{ model, protocol, path, file string }{
		{"image", "openai-image", "images/generations", "simulation.png"},
		{"video", "openai-video", "videos/generations", "simulation.mp4"},
		{"audio", "openai-audio", "audio/speech", "simulation.wav"},
	} {
		h.seedDeployment(t, "node-"+tc.model, "test", "http://127.0.0.1:1", tc.model, tc.protocol, "simulation", "{}", 1, 1)
		req, _ := http.NewRequest(http.MethodPost, api.URL+"/v1/"+tc.path, strings.NewReader(`{"model":"`+tc.model+`","input":"test","prompt":"test"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := api.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(resp.Body)
		resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != 200 || resp.Header.Get("X-Nexus-Mode") != "simulation" {
			t.Fatalf("%s not marked simulated, status=%d", tc.path, resp.StatusCode)
		}
		if tc.model != "audio" {
			var out struct {
				Data []struct {
					Base64 string `json:"b64_json"`
				}
				Meta struct{ Mode string } `json:"x_nexus_meta"`
			}
			if err := json.Unmarshal(body, &out); err != nil || len(out.Data) != 1 || out.Meta.Mode != "simulation" {
				t.Fatal("missing simulation metadata")
			}
			body, err = base64.StdEncoding.DecodeString(out.Data[0].Base64)
			if err != nil {
				t.Fatal(err)
			}
		}
		if !bytes.Equal(body, readSimulationSample(t, tc.file)) {
			t.Fatalf("incorrect sample returned at %s", tc.path)
		}
	}
}
