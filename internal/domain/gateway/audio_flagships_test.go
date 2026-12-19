package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"mime/multipart"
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
	var lastASRPath, lastASRModel, lastASRLang string

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/audio/transcriptions" {
			_ = r.ParseMultipartForm(1 << 20)
			defer r.MultipartForm.RemoveAll()
			mu.Lock()
			lastASRPath = r.URL.Path
			lastASRModel = r.FormValue("model")
			lastASRLang = r.FormValue("language")
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"text":"Qwen3-ASR 转写成功"}`)
			return
		}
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
	seedS54RecipeDeployment(
		t, svc, "node-qwen3-asr", up.URL, "model-qwen3-asr-1.7b", "audio", 1,
		`{"engine":"transformers-audio","pipeline_kind":"qwen3_asr","gateway_protocol":"audio-transcriptions"}`,
		"Qwen/Qwen3-ASR-1.7B", "audio-transcriptions", "{}",
	)

	// 1. 正向：Drama 3 指定已登记克隆音色时正确桥接 references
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

	// 2. 安全防线：无克隆音色时客户端直传 references / ref_audio / spk_audio_prompt 绝不可透传上游
	mu.Lock()
	lastPayload = nil
	mu.Unlock()
	spoofReq := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(
		`{"model":"fishaudio/drama-3-int4","input":"安全防线测试","references":[{"audio_path":"http://169.254.169.254/latest/meta-data/"}],"ref_audio":"/etc/passwd","spk_audio_prompt":"file:///etc/shadow"}`,
	))
	spoofReq.Header.Set("Authorization", "Bearer "+apiKey)
	spoofReq.Header.Set("Content-Type", "application/json")
	spoofRec := httptest.NewRecorder()
	r.ServeHTTP(spoofRec, spoofReq)
	mu.Lock()
	gotSpoof := lastPayload
	mu.Unlock()
	if spoofRec.Code == http.StatusOK {
		for _, forbidden := range []string{"references", "ref_audio", "spk_audio_prompt"} {
			if _, exists := gotSpoof[forbidden]; exists {
				t.Fatalf("Drama 3 无克隆音色时泄漏客户端私有字段 %s: %#v", forbidden, gotSpoof)
			}
		}
	} else if gotSpoof != nil {
		t.Fatalf("Drama 3 拦截恶意请求后不应触发上游调用: code=%d payload=%#v", spoofRec.Code, gotSpoof)
	}

	// 3. 反向验证：Drama 3 不支持 seed，必须在网关前置拦截返回 422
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

	// 4. Qwen3-ASR 语音转写端到端路由与跨模态隔离验证
	var asrBuf bytes.Buffer
	mw := multipart.NewWriter(&asrBuf)
	_ = mw.WriteField("model", "Qwen3-ASR-1.7B")
	_ = mw.WriteField("language", "zh")
	part, err := mw.CreateFormFile("file", "speech.wav")
	if err != nil {
		t.Fatal(err)
	}
	_, _ = part.Write(respWAV)
	_ = mw.Close()

	asrReq := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &asrBuf)
	asrReq.Header.Set("Authorization", "Bearer "+apiKey)
	asrReq.Header.Set("Content-Type", mw.FormDataContentType())
	asrRec := httptest.NewRecorder()
	r.ServeHTTP(asrRec, asrReq)
	if asrRec.Code != http.StatusOK || !strings.Contains(asrRec.Body.String(), "Qwen3-ASR 转写成功") {
		t.Fatalf("Qwen3-ASR 语音转写路由失败: code=%d body=%s", asrRec.Code, asrRec.Body.String())
	}
	mu.Lock()
	if lastASRPath != "/v1/audio/transcriptions" || lastASRModel != "Qwen/Qwen3-ASR-1.7B" || lastASRLang != "zh" {
		mu.Unlock()
		t.Fatalf("Qwen3-ASR 上游转发参数不符: path=%q model=%q lang=%q", lastASRPath, lastASRModel, lastASRLang)
	}
	mu.Unlock()

	// Qwen3-ASR 严禁跨模态误路由至 /v1/audio/speech
	crossReq := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(
		`{"model":"Qwen/Qwen3-ASR-1.7B","input":"跨模态拦截测试"}`,
	))
	crossReq.Header.Set("Authorization", "Bearer "+apiKey)
	crossReq.Header.Set("Content-Type", "application/json")
	crossRec := httptest.NewRecorder()
	r.ServeHTTP(crossRec, crossReq)
	if crossRec.Code != http.StatusNotFound || !strings.Contains(crossRec.Body.String(), "model_modality_mismatch") {
		t.Fatalf("Qwen3-ASR 调 /v1/audio/speech 应报 404 model_modality_mismatch，实际 code=%d body=%s", crossRec.Code, crossRec.Body.String())
	}
}
