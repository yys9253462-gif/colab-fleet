// 本文件为波次 2B 网关媒体、路由、密钥治理、熔断、异步日志与脱敏收口的红变绿行为回归测试。
package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// makeF45MultipartTranscription 构造语音转写多段表单请求，支持传入多个 response_format 字段用于重复字段测试。
func makeF45MultipartTranscription(t *testing.T, apiKey, model string, formats []string) *http.Request {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if err := mw.WriteField("model", model); err != nil {
		t.Fatal(err)
	}
	for _, f := range formats {
		if err := mw.WriteField("response_format", f); err != nil {
			t.Fatal(err)
		}
	}
	part, err := mw.CreateFormFile("file", "sample.wav")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(makeR29TestWAV(1, 16000)); err != nil {
		t.Fatal(err)
	}
	if err := mw.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &buf)
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return req
}

// TestF45P1AudioResponseFormatNormalizationAndDedup 验证缺陷 1：
// 1) 语音合成带空白与大写的 response_format（如 " WAV "）归一化后再转发与校验，不误返 502 且不熔断健康节点；
// 2) 语音转写拒绝重复或非法 response_format，对合法带空白/大写单值归一化透传与校验，不诱导误熔断健康节点。
func TestF45P1AudioResponseFormatNormalizationAndDedup(t *testing.T) {
	wavBytes := makeR29TestWAV(1, 16000)
	var speechMu sync.Mutex
	var gotSpeechFormats []string
	var asrCalls atomic.Int32
	var gotASRFormats []string

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/audio/speech":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			speechMu.Lock()
			gotSpeechFormats = append(gotSpeechFormats, fmt.Sprint(body["response_format"]))
			speechMu.Unlock()
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavBytes)
		case "/v1/audio/transcriptions":
			asrCalls.Add(1)
			_ = r.ParseMultipartForm(1 << 20)
			vals := r.MultipartForm.Value["response_format"]
			speechMu.Lock()
			gotASRFormats = append([]string(nil), vals...)
			speechMu.Unlock()
			// 若上游收到多个 response_format（例如 text + json），按最后一个值返回 JSON，模拟未修前的熔断诱导。
			last := ""
			if len(vals) > 0 {
				last = strings.ToLower(strings.TrimSpace(vals[len(vals)-1]))
			}
			if last == "json" || last == "" {
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"text":"测试转写文本"}`)
				return
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "测试转写文本")
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer up.Close()

	svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	seedR29NodeAndDep(t, svc, "node-tts-norm", up.URL, "openbmb/VoxCPM2", "openai-audio", "live", "{}", core.UTCNowISO(), true)
	seedR29NodeAndDep(t, svc, "node-asr-norm", up.URL, "openai/whisper-large", "audio-transcriptions", "live", "{}", core.UTCNowISO(), false)

	// 1. 语音合成连发 4 次带空白大写的 " WAV "：全部 200，且透传给上游的值已归一化为 "wav"，健康节点不熔断。
	for i := 0; i < 4; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"你好","response_format":" WAV "}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("第 %d 次带空白大写 WAV 合成应返 200，实际 %d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if svc.IsCircuitOpen("node-tts-norm") {
		t.Fatal("带空白大写 WAV 合成绝不应触发健康语音合成节点熔断")
	}
	speechMu.Lock()
	for idx, f := range gotSpeechFormats {
		if f != "wav" {
			t.Fatalf("第 %d 次转发上游的 response_format 未归一化为 wav，实际 %q", idx+1, f)
		}
	}
	speechMu.Unlock()

	// 2. 演练模式下传 " WAV " 也应正常通过而非误报 422。
	simSvc, _, simR, _, simKey := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, simSvc, "node-sim-tts", "http://example.test", "openbmb/VoxCPM2", "openai-audio", "simulation", "{}", core.UTCNowISO(), true)
	simReq := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"演练","response_format":" WAV "}`))
	simReq.Header.Set("Authorization", "Bearer "+simKey)
	simReq.Header.Set("Content-Type", "application/json")
	simRec := httptest.NewRecorder()
	simR.ServeHTTP(simRec, simReq)
	if simRec.Code != http.StatusOK {
		t.Fatalf("演练语音合成传入带空白大写 WAV 应返 200，实际 %d body=%s", simRec.Code, simRec.Body.String())
	}

	// 3. 语音转写传重复 response_format（text + json）：入口直接 400 拒绝，不发往上游、不触发熔断。
	for i := 0; i < 4; i++ {
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, makeF45MultipartTranscription(t, apiKey, "openai/whisper-large", []string{"text", "json"}))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("第 %d 次重复 response_format 应由入口直接返 400，实际 %d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if asrCalls.Load() != 0 {
		t.Fatalf("重复 response_format 不应穿透到上游，实际穿透 %d 次", asrCalls.Load())
	}
	if svc.IsCircuitOpen("node-asr-norm") {
		t.Fatal("重复 response_format 不应熔断健康转写节点")
	}

	// 4. 语音转写传非法 response_format（如 "xml"）：入口直接 422 拒绝，不发往上游。
	badFmtRec := httptest.NewRecorder()
	r.ServeHTTP(badFmtRec, makeF45MultipartTranscription(t, apiKey, "openai/whisper-large", []string{"xml"}))
	if badFmtRec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("非法转写格式 xml 应返 422，实际 %d body=%s", badFmtRec.Code, badFmtRec.Body.String())
	}
	if asrCalls.Load() != 0 {
		t.Fatalf("非法转写格式不应穿透到上游，实际穿透 %d 次", asrCalls.Load())
	}

	// 5. 语音转写传单值带空白大写 " TEXT "：应归一化为 "text" 透传上游，且返回 200（含空文本静默录音亦应通过）。
	textRec := httptest.NewRecorder()
	r.ServeHTTP(textRec, makeF45MultipartTranscription(t, apiKey, "openai/whisper-large", []string{" TEXT "}))
	if textRec.Code != http.StatusOK {
		t.Fatalf("带空白大写 TEXT 转写应返 200，实际 %d body=%s", textRec.Code, textRec.Body.String())
	}
	speechMu.Lock()
	if len(gotASRFormats) != 1 || gotASRFormats[0] != "text" {
		t.Fatalf("转发给上游的转写 response_format 应为单值 text，实际 %#v", gotASRFormats)
	}
	speechMu.Unlock()
	if err := validateModelResponse("/v1/audio/transcriptions", "text/plain", " TEXT ", nil); err != nil {
		t.Fatalf("validateModelResponse 未归一化 TEXT 格式导致静默空文本误判失败: %v", err)
	}
	if err := validateModelResponse("/v1/audio/speech", "audio/wav", " WAV ", wavBytes); err != nil {
		t.Fatalf("validateModelResponse 未归一化 WAV 格式导致合法音频误判失败: %v", err)
	}
}

// TestF45P1OrgQualifiedModelNoFallbackToBareModel 验证缺陷 2：
// 带组织全名 orgA/demo 不得在路由与 PingGateway 探活中退化匹配无组织部署 demo。
func TestF45P1OrgQualifiedModelNoFallbackToBareModel(t *testing.T) {
	svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, svc, "node-bare", "http://example.test", "demo", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)

	// 1. 数据面请求带组织全名 orgA/demo 必须返 404，绝不静默路由至无组织部署 demo。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"orgA/demo","messages":[{"role":"user","content":"你好"}]}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("带组织全名 orgA/demo 不得退化匹配无组织部署 demo，应返 404，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. 定向探活 PingGateway 请求 orgA/demo 必须返回 model_not_found（OK=false）。
	pingRes, err := svc.PingGateway(t.Context(), "orgA/demo", "auto")
	if err != nil {
		t.Fatalf("PingGateway 返回意外错误: %v", err)
	}
	if pingRes.OK || pingRes.Status != "model_not_found" {
		t.Fatalf("PingGateway 带组织全名 orgA/demo 不得退化匹配无组织部署 demo，实际 %+v", pingRes)
	}
}

// TestF45P1RestrictedKeyShortNameCrossModalityNoSideChannel 验证缺陷 3：
// 1) 受限密钥短名调用已授权异模态模型时优先返 404 ModalityMismatchError，不被未授权他组织同模态部署抢答 403（消除存在性侧信道）；
// 2) otherModMatch 维护最高匹配等级，精确匹配（等级 3）优先于较晚创建的短名匹配（等级 2）。
func TestF45P1RestrictedKeyShortNameCrossModalityNoSideChannel(t *testing.T) {
	svc, _, r, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, svc, "node-img-a", "http://example.test", "orgA/ModelX", "openai-image", "simulation", "{}", "2026-12-10T00:00:00Z", false)
	seedR29NodeAndDep(t, svc, "node-chat-b", "http://example.test", "orgB/ModelX", "openai-chat", "simulation", "{}", "2026-12-10T01:00:00Z", false)

	restrictedKey, err := svc.CreateKey(t.Context(), GatewayKeyCreateInput{
		Name:          "受限密钥-仅orgA",
		Scopes:        []string{"chat", "images"},
		AllowedModels: []string{"orgA/ModelX"},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 用短名 ModelX 调用对话接口：应返 404 model_modality_mismatch（与 orgB/ModelX 是否在线无关）。
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"ModelX","messages":[{"role":"user","content":"测试"}]}`))
	req.Header.Set("Authorization", "Bearer "+restrictedKey.RawKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Body.String(), "model_modality_mismatch") {
		t.Fatalf("受限密钥短名命中已授权异模态应返 404 model_modality_mismatch，严禁被未授权他组织节点抢答 403，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. otherModMatch 匹配等级优先：较早创建的精确匹配 demo（image，等级 3）必须胜过较晚创建的 orgA/demo（video，等级 2）。
	seedR29NodeAndDep(t, svc, "node-exact-img", "http://example.test", "demo", "openai-image", "simulation", "{}", "2026-12-10T00:00:00Z", false)
	seedR29NodeAndDep(t, svc, "node-short-vid", "http://example.test", "orgA/demo", "openai-video", "simulation", "{}", "2026-12-10T02:00:00Z", false)
	_, _, rErr := svc.ResolveModelTargets(t.Context(), "demo", "chat")
	var mmErr *ModalityMismatchError
	if !errors.As(rErr, &mmErr) {
		t.Fatalf("期望返回 ModalityMismatchError，实际 %v", rErr)
	}
	if mmErr.ActualModality != "image" {
		t.Fatalf("otherModMatch 应按最高匹配等级优先报告精确匹配模态 image，实际报告 %q", mmErr.ActualModality)
	}
}

// TestF45P1CustomAudioVoicePassthroughAndStaleOverrideFallback 验证缺陷 4：
// 1) 非内置自定义音频模型不强制受本地「我的音色」重名封杀 422，直接透传原生 voice；
// 2) 内置克隆部署残留过时 OverrideClient 热调音色时，回退使用客户端传入的合法现存克隆音色而非误拒 422。
func TestF45P1CustomAudioVoicePassthroughAndStaleOverrideFallback(t *testing.T) {
	wavBytes := makeR29TestWAV(1, 16000)
	var mu sync.Mutex
	var lastPayload map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		lastPayload = body
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(wavBytes)
	}))
	defer up.Close()

	svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	refWAV := makeR29TestWAV(6, 24000)
	if _, err := svc.CreateVoice(t.Context(), VoiceCreateInput{
		Name:     "独孤声线",
		RefText:  "参考文本内容",
		AudioB64: base64.StdEncoding.EncodeToString(refWAV),
	}); err != nil {
		t.Fatalf("创建测试克隆音色失败: %v", err)
	}

	// 1. 非内置自定义音频模型与「我的音色」重名：应直接透传原生 voice，不返 422。
	seedR29NodeAndDep(t, svc, "node-custom-tts", up.URL, "custom/my-tts", "openai-audio", "live", "{}", core.UTCNowISO(), false)
	reqCustom := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"custom/my-tts","input":"你好","voice":"独孤声线","response_format":"wav"}`))
	reqCustom.Header.Set("Authorization", "Bearer "+apiKey)
	reqCustom.Header.Set("Content-Type", "application/json")
	recCustom := httptest.NewRecorder()
	r.ServeHTTP(recCustom, reqCustom)
	if recCustom.Code != http.StatusOK {
		t.Fatalf("非内置自定义音频模型不应受本地音色重名 422 封杀，实际 %d body=%s", recCustom.Code, recCustom.Body.String())
	}
	mu.Lock()
	if lastPayload["voice"] != "独孤声线" || lastPayload["reference_audio_b64"] != nil {
		t.Fatalf("非内置自定义音频模型应原样透传 voice 且不注入克隆录音，实际 %#v", lastPayload)
	}
	mu.Unlock()

	// 2. 内置克隆模型残留过时 OverrideClient 热调音色：客户端传入合法现存克隆音色应正常回退并克隆成功。
	seedR29NodeAndDep(t, svc, "node-vox-stale", up.URL, "openbmb/VoxCPM2", "openai-audio", "live",
		`{"override_client":true,"voice":"已删除旧音色"}`, core.UTCNowISO(), true)
	reqClone := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"你好","voice":"独孤声线","response_format":"wav"}`))
	reqClone.Header.Set("Authorization", "Bearer "+apiKey)
	reqClone.Header.Set("Content-Type", "application/json")
	recClone := httptest.NewRecorder()
	r.ServeHTTP(recClone, reqClone)
	if recClone.Code != http.StatusOK {
		t.Fatalf("过时 OverrideClient 失效时应回退客户端合法克隆音色返回 200，实际 %d body=%s", recClone.Code, recClone.Body.String())
	}
	mu.Lock()
	if lastPayload["voice"] != "default" || lastPayload["reference_text"] != "参考文本内容" || lastPayload["reference_audio_b64"] != base64.StdEncoding.EncodeToString(refWAV) {
		t.Fatalf("回退克隆音色未正确注入参考录音与文本，实际 voice=%v text=%v hasAudio=%v",
			lastPayload["voice"], lastPayload["reference_text"], lastPayload["reference_audio_b64"] != nil)
	}
	mu.Unlock()
}

// TestF45P1LoraSingleflightRespectsCancelAndLargeWeightFailover 验证缺陷 5：
// 1) 训练音色同步推送（<=300 MiB）通过 singleflight 等待期间，客户端断连应毫秒级返回 499 不挂死，同时后台推送继续完成；
// 2) 大权重（>300 MiB）遇 409 lora_missing 触发后台上传返 503 voice_uploading 时，允许跳过熔断切换到已缓存权重的备节点。
func TestF45P1LoraSingleflightRespectsCancelAndLargeWeightFailover(t *testing.T) {
	wavBytes := makeR29TestWAV(1, 16000)

	// 子测试 1：客户端断连立即释放协程，不挂死等待 singleflight 推送完成。
	t.Run("同步推送响应客户端取消不挂死", func(t *testing.T) {
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"detail":"lora_missing"}`)
		}))
		defer up.Close()

		svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		seedR29NodeAndDep(t, svc, "node-lora-cancel", up.URL, "openbmb/VoxCPM2", "openai-audio", "live", "{}", core.UTCNowISO(), true)

		loraRoot := t.TempDir()
		pushStarted := make(chan struct{})
		releasePush := make(chan struct{})
		pushFinished := make(chan error, 1)
		WithVoiceLoras(loraRoot, func(pushCtx context.Context, nodeID, voiceID, dir string) error {
			close(pushStarted)
			<-releasePush
			pushFinished <- pushCtx.Err()
			return nil
		})(svc)

		voiceID := NewVoiceID()
		dir := svc.VoiceLoraDir(voiceID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "lora.safetensors"), []byte("fake-small-lora"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RegisterTrainedVoice(t.Context(), voiceID, "小权重训练音", "", "voxcpm2", nil); err != nil {
			t.Fatal(err)
		}

		reqCtx, cancelReq := context.WithCancel(t.Context())
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"你好","voice":"小权重训练音"}`)).WithContext(reqCtx)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()

		done := make(chan struct{})
		go func() {
			defer close(done)
			r.ServeHTTP(rec, req)
		}()

		select {
		case <-pushStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("等待训练音色推送启动超时")
		}

		// 客户端立刻断连：请求协程必须在短时间内返回 499，不得等 releasePush 解锁。
		cancelReq()
		select {
		case <-done:
		case <-time.After(1 * time.Second):
			close(releasePush)
			t.Fatal("客户端取消后请求处理仍阻塞在 singleflight.Do，未响应 ctx.Done()")
		}
		if rec.Code != 499 {
			close(releasePush)
			t.Fatalf("客户端取消后期望状态码 499，实际 %d", rec.Code)
		}

		// 释放后台推送并确认后台上下文并未被客户端取消连带中断。
		close(releasePush)
		select {
		case bgErr := <-pushFinished:
			if bgErr != nil {
				t.Fatalf("后台共享推送上下文应脱离客户端取消继续完成，实际 err=%v", bgErr)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("后台推送未按预期结束")
		}
	})

	// 子测试 2：大权重 503 voice_uploading 允许跨多节点故障切换至已缓存备节点，且不熔断主节点。
	t.Run("大权重上传503跨多节点故障切换", func(t *testing.T) {
		var hitsA, hitsB atomic.Int32
		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitsA.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"detail":"lora_missing"}`)
		}))
		defer srvA.Close()
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hitsB.Add(1)
			w.Header().Set("Content-Type", "audio/wav")
			_, _ = w.Write(wavBytes)
		}))
		defer srvB.Close()

		svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		failover := "failover"
		retries := 2
		if _, err := svc.UpdateConfig(t.Context(), GatewayConfigPatchInput{
			RoutingStrategy: &failover,
			MaxRetries:      &retries,
		}); err != nil {
			t.Fatal(err)
		}
		// failover 按 created_at DESC 排序，因此 node-a 创建更晚排首位，node-b 排备位。
		seedR29NodeAndDep(t, svc, "node-b", srvB.URL, "openbmb/VoxCPM2", "openai-audio", "live", "{}", "2026-12-10T00:00:00Z", true)
		seedR29NodeAndDep(t, svc, "node-a", srvA.URL, "openbmb/VoxCPM2", "openai-audio", "live", "{}", "2026-12-10T01:00:00Z", true)

		loraRoot := t.TempDir()
		bgPushDone := make(chan struct{}, 1)
		WithVoiceLoras(loraRoot, func(pushCtx context.Context, nodeID, voiceID, dir string) error {
			select {
			case bgPushDone <- struct{}{}:
			default:
			}
			return nil
		})(svc)

		voiceID := NewVoiceID()
		dir := svc.VoiceLoraDir(voiceID)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		// 构造 > 300 MiB 常规文件触发大权重后台上传分支。
		bigFile, err := os.Create(filepath.Join(dir, "model.safetensors"))
		if err != nil {
			t.Fatal(err)
		}
		if err := bigFile.Truncate((301 << 20)); err != nil {
			_ = bigFile.Close()
			t.Fatal(err)
		}
		_ = bigFile.Close()
		if _, err := svc.RegisterTrainedVoice(t.Context(), voiceID, "大权重训练音", "", "voxcpm2", nil); err != nil {
			t.Fatal(err)
		}

		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"你好","voice":"大权重训练音"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)

		if rec.Code != http.StatusOK {
			t.Fatalf("主节点返回 503 voice_uploading 时应切换到已缓存权重的备节点返 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Nexus-Node-Id") != "node-b" {
			t.Fatalf("期望切换到 node-b 出音，实际 X-Nexus-Node-Id=%q", rec.Header().Get("X-Nexus-Node-Id"))
		}
		if hitsA.Load() != 1 || hitsB.Load() != 1 {
			t.Fatalf("期望先试 node-a 再切 node-b，实际 hitsA=%d hitsB=%d", hitsA.Load(), hitsB.Load())
		}
		if svc.IsCircuitOpen("node-a") {
			t.Fatal("主节点因大权重上传切换备节点时不应触发熔断")
		}
		select {
		case <-bgPushDone:
		case <-time.After(3 * time.Second):
			t.Fatal("主节点后台大权重推送未触发")
		}

		// 若全部候选节点均缺权重返回 503 voice_uploading，则最终返回 503 且不触发任何节点熔断。
		srvAllMiss := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"detail":"lora_missing"}`)
		}))
		defer srvAllMiss.Close()
		svc2, _, r2, _, key2 := openPhase2GatewayEnv(t, core.ModeLive)
		if _, err := svc2.UpdateConfig(t.Context(), GatewayConfigPatchInput{MaxRetries: &retries}); err != nil {
			t.Fatal(err)
		}
		seedR29NodeAndDep(t, svc2, "node-miss-1", srvAllMiss.URL, "openbmb/VoxCPM2", "openai-audio", "live", "{}", "2026-12-10T01:00:00Z", true)
		seedR29NodeAndDep(t, svc2, "node-miss-2", srvAllMiss.URL, "openbmb/VoxCPM2", "openai-audio", "live", "{}", "2026-12-10T00:00:00Z", true)
		WithVoiceLoras(loraRoot, func(context.Context, string, string, string) error { return nil })(svc2)
		if _, err := svc2.RegisterTrainedVoice(t.Context(), voiceID, "大权重训练音", "", "voxcpm2", nil); err != nil {
			t.Fatal(err)
		}
		allMissReq := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"你好","voice":"大权重训练音"}`))
		allMissReq.Header.Set("Authorization", "Bearer "+key2)
		allMissReq.Header.Set("Content-Type", "application/json")
		allMissRec := httptest.NewRecorder()
		r2.ServeHTTP(allMissRec, allMissReq)
		if allMissRec.Code != http.StatusServiceUnavailable || !strings.Contains(allMissRec.Body.String(), "voice_uploading") {
			t.Fatalf("全池节点均后台上传大权重时应返 503 voice_uploading，实际 %d body=%s", allMissRec.Code, allMissRec.Body.String())
		}
		if svc2.IsCircuitOpen("node-miss-1") || svc2.IsCircuitOpen("node-miss-2") {
			t.Fatal("全池 503 voice_uploading 不应触发任意节点熔断")
		}
	})
}

// TestF45P1AsyncRequestLogShutdownAndDropAccounting 验证缺陷 6：
// 1) FlushRequestLogs 停机后新入队日志不静默丢进无人消费的通道（库开着则同步落盘，库关后则计入 dropped）；
// 2) 单条批写失败与多条降级逐条失败均必须累加 DroppedRequestLogs；
// 3) 排水超时主动取消后台上下文，不永久挂死。
func TestF45P1AsyncRequestLogShutdownAndDropAccounting(t *testing.T) {
	ctx := t.Context()
	store := openGatewayInternalTestStore(t, "gw_f45_async_log.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithAsyncRequestLog())

	// 注入数据库触发器，精确模拟特定行写入失败（类似 PG 约束/编码错误）。
	if _, err := store.SQL.ExecContext(ctx, `
		CREATE TRIGGER reject_poison_gateway_log
		BEFORE INSERT ON gateway_requests
		WHEN NEW.model = 'poison-model'
		BEGIN
			SELECT RAISE(ABORT, 'simulated insert failure');
		END
	`); err != nil {
		t.Fatalf("创建测试触发器失败: %v", err)
	}

	// 1. 单条批次失败：等待 200ms 刷盘周期触发，dropped 必须递增为 1（绝不静默吞掉）。
	svc.LogRequest(ctx, GatewayRequestLog{
		ID: "gwr-poison-single", Protocol: "openai-chat", Model: "poison-model",
		RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, Mode: string(core.ModeLive),
	})
	deadline := time.Now().Add(3 * time.Second)
	for svc.DroppedRequestLogs() < 1 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if got := svc.DroppedRequestLogs(); got != 1 {
		t.Fatalf("单条批次写库失败应计入 dropped=1，实际 %d", got)
	}

	// 2. 多条批次含 1 条正常 + 1 条坏行：正常行成功落盘，坏行降级失败计入 dropped（累计应为 2）。
	svc.LogRequest(ctx, GatewayRequestLog{
		ID: "gwr-good-batch", Protocol: "openai-chat", Model: "good-model",
		RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, Mode: string(core.ModeLive),
	})
	svc.LogRequest(ctx, GatewayRequestLog{
		ID: "gwr-poison-batch", Protocol: "openai-chat", Model: "poison-model",
		RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, Mode: string(core.ModeLive),
	})
	deadline = time.Now().Add(3 * time.Second)
	for svc.DroppedRequestLogs() < 2 && time.Now().Before(deadline) {
		time.Sleep(25 * time.Millisecond)
	}
	if got := svc.DroppedRequestLogs(); got != 2 {
		t.Fatalf("多条降级单条失败应累加 dropped=2，实际 %d", got)
	}
	var goodCnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE id = 'gwr-good-batch'`).Scan(&goodCnt); err != nil || goodCnt != 1 {
		t.Fatalf("同批正常日志应成功降级落盘，goodCnt=%d err=%v", goodCnt, err)
	}

	// 3. FlushRequestLogs 停机后再调 LogRequest：库未关闭时应回退同步落盘（不能静默丢进已死通道）。
	svc.FlushRequestLogs(2 * time.Second)
	svc.LogRequest(ctx, GatewayRequestLog{
		ID: "gwr-after-flush", Protocol: "openai-chat", Model: "after-flush-model",
		RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, Mode: string(core.ModeLive),
	})
	var afterCnt int
	if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE id = 'gwr-after-flush'`).Scan(&afterCnt); err != nil || afterCnt != 1 {
		t.Fatalf("停机后新日志不得静默丢失，应回退同步落盘，afterCnt=%d dropped=%d err=%v", afterCnt, svc.DroppedRequestLogs(), err)
	}

	// 4. 关闭数据库后再调 LogRequest：同步回退失败必须计入 dropped（累计应为 3）。
	_ = store.Close()
	svc.LogRequest(ctx, GatewayRequestLog{
		ID: "gwr-after-close", Protocol: "openai-chat", Model: "after-close-model",
		RoutingStrategy: DefaultRoutingStrategy, StatusCode: 200, Mode: string(core.ModeLive),
	})
	if got := svc.DroppedRequestLogs(); got != 3 {
		t.Fatalf("关库后同步回退失败应计入 dropped=3，实际 %d", got)
	}

	// 5. 验证 FlushRequestLogs 停机完成后会释放并取消写手上下文，防止后台协程悬挂或与关库竞态。
	if svc.logWriter.ctx.Err() == nil {
		t.Fatal("FlushRequestLogs 返回后应取消后台写手上下文")
	}
}

// TestF45P1GatewayRedactSecretTextUsesCoreRedactor 验证缺陷 10：
// gateway.RedactSecretText 复用 core.RedactSecrets，补齐 GOCSPX / github_pat / AKIA / ASIA / 带密连接串 / colab-runtime-proxy-token 等盲区。
func TestF45P1GatewayRedactSecretTextUsesCoreRedactor(t *testing.T) {
	raw := "g=GOCSPX-FAKEGOOGLECLIENTSECRET99 pat=github_pat_FAKEPAT1234567890 " +
		"aws1=AKIAFAKEACCESSKEY1234 aws2=ASIAFAKETEMPKEY56789 " +
		"dsn=postgres://admin:FAKE_DB_PASS@db.example:5432/app " +
		"rt=https://colab.example/proxy?colab-runtime-proxy-token=FAKE_PROXY_TOKEN_99 " +
		"libpq=host=db password=FAKE_LIBPQ_SECRET;sslmode=require"
	got := RedactSecretText(raw)
	for _, secret := range []string{
		"FAKEGOOGLECLIENTSECRET99",
		"FAKEPAT1234567890",
		"AKIAFAKEACCESSKEY1234",
		"ASIAFAKETEMPKEY56789",
		"FAKE_DB_PASS",
		"FAKE_PROXY_TOKEN_99",
		"FAKE_LIBPQ_SECRET",
	} {
		if strings.Contains(got, secret) {
			t.Fatalf("gateway.RedactSecretText 遗漏脱敏敏感片段 %q，结果=%q", secret, got)
		}
	}
	// 同时保留 NUL 剥离与 400 字符截断约定。
	longWithNUL := "前缀\x00" + strings.Repeat("汉", 450)
	trimmed := RedactSecretText(longWithNUL)
	if strings.ContainsRune(trimmed, 0) || len([]rune(trimmed)) != 400 {
		t.Fatalf("NUL 剥离或 400 字符截断异常: hasNUL=%v runes=%d", strings.ContainsRune(trimmed, 0), len([]rune(trimmed)))
	}
}

// TestF45P2KeyRotatePurgeAndRPMThrottle 验证缺陷 7：
// 1) RotateKey 拒绝已停用密钥，且不破坏 GET /api/gateway/keys 对启用密钥回显明文 raw_key 的产品约定；
// 2) PurgeDisabledKeys 改单条 DELETE ... RETURNING id 精准清理限流桶，不误伤启用密钥；
// 3) allowRPM 在活跃密钥 > 128 时对清理施加时间节流，避免逐请求持锁全表扫描。
func TestF45P2KeyRotatePurgeAndRPMThrottle(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "gw_f45_keys.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	vault := core.NewVaultWithSecret(filepath.Join(tmp, "vault"), "FAKE-VAULT-MASTER-KEY-F45-TEST-ONLY")
	authSvc := auth.NewService(store, 24)
	adminTok, _, err := authSvc.SetupAdmin(ctx, "FAKE-ADMIN-PASS-F45-TEST!")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithVault(vault))
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("网关测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	enabledKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "启用密钥", Scopes: []string{"chat"}, RateLimitRPM: 60})
	if err != nil {
		t.Fatal(err)
	}
	disabledKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "待停用密钥", Scopes: []string{"chat"}, RateLimitRPM: 60})
	if err != nil {
		t.Fatal(err)
	}
	// 先触发两次限流记录，便于测试 PurgeDisabledKeys 精准清理。
	if _, err := svc.VerifyGatewayKey(ctx, enabledKey.RawKey, "chat"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.VerifyGatewayKey(ctx, disabledKey.RawKey, "chat"); err != nil {
		t.Fatal(err)
	}

	off := false
	if _, err := svc.UpdateKey(ctx, disabledKey.Key.ID, GatewayKeyPatchInput{Enabled: &off}); err != nil {
		t.Fatal(err)
	}

	// 1. 校验停用密钥拒绝轮换（服务层与控制面 HTTP 层均拒绝，不回显新明文）。
	if res, err := svc.RotateKey(ctx, disabledKey.Key.ID); !errors.Is(err, ErrInvalidRequest) || res.RawKey != "" {
		t.Fatalf("已停用密钥应拒绝 RotateKey，实际 res=%+v err=%v", res, err)
	}
	rotReq := httptest.NewRequest(http.MethodPost, "/api/gateway/keys/"+disabledKey.Key.ID+"/rotate", nil)
	rotReq.Header.Set("Authorization", "Bearer "+adminTok)
	rotRec := httptest.NewRecorder()
	r.ServeHTTP(rotRec, rotReq)
	if rotRec.Code != http.StatusBadRequest {
		t.Fatalf("控制面轮换已停用密钥应返 400，实际 %d body=%s", rotRec.Code, rotRec.Body.String())
	}
	if _, err := svc.RotateKey(ctx, "gwk-non-existent-id"); !errors.Is(err, ErrKeyNotFound) {
		t.Fatalf("轮换不存在密钥应返 ErrKeyNotFound，实际 %v", err)
	}

	// 2. 确认重要产品约定：GET /api/gateway/keys 列表对启用密钥依然完整回显明文 raw_key，对停用密钥不回显。
	listReq := httptest.NewRequest(http.MethodGet, "/api/gateway/keys", nil)
	listReq.Header.Set("Authorization", "Bearer "+adminTok)
	listRec := httptest.NewRecorder()
	r.ServeHTTP(listRec, listReq)
	if listRec.Code != http.StatusOK {
		t.Fatalf("查询密钥列表失败: %d %s", listRec.Code, listRec.Body.String())
	}
	var listResp struct {
		Items []GatewayKey `json:"items"`
	}
	if err := json.Unmarshal(listRec.Body.Bytes(), &listResp); err != nil {
		t.Fatal(err)
	}
	for _, it := range listResp.Items {
		if it.ID == enabledKey.Key.ID && it.RawKey != enabledKey.RawKey {
			t.Fatalf("产品约定受损：启用密钥列表未回显明文 raw_key，实际 %q", it.RawKey)
		}
		if it.ID == disabledKey.Key.ID && it.RawKey != "" {
			t.Fatalf("停用密钥列表不应回显明文，实际 %q", it.RawKey)
		}
	}

	// 3. PurgeDisabledKeys 精准清理停用密钥限流桶，保留启用密钥限流桶。
	deleted, err := svc.PurgeDisabledKeys(ctx)
	if err != nil || deleted != 1 {
		t.Fatalf("PurgeDisabledKeys 期望删 1 条，实际 deleted=%d err=%v", deleted, err)
	}
	svc.rpmMu.Lock()
	_, hasEnabled := svc.rpmWindows[enabledKey.Key.ID]
	_, hasDisabled := svc.rpmWindows[disabledKey.Key.ID]
	svc.rpmMu.Unlock()
	if !hasEnabled || hasDisabled {
		t.Fatalf("PurgeDisabledKeys 应仅清已删停用密钥桶并保留启用密钥桶: hasEnabled=%v hasDisabled=%v", hasEnabled, hasDisabled)
	}

	// 4. allowRPM 活跃密钥 > 128 时应按时间节流清理，不得逐请求全表扫描刷新 rpmLastSweep。
	now := time.Now()
	svc.rpmMu.Lock()
	for i := 0; i < 150; i++ {
		svc.rpmWindows[fmt.Sprintf("hot-key-%03d", i)] = []time.Time{now}
	}
	svc.rpmLastSweep = now
	svc.rpmMu.Unlock()
	time.Sleep(15 * time.Millisecond)
	if ok, _ := svc.allowRPM("hot-key-001", 100); !ok {
		t.Fatal("allowRPM 应放行限额内请求")
	}
	svc.rpmMu.Lock()
	afterSweep := svc.rpmLastSweep
	svc.rpmMu.Unlock()
	if !afterSweep.Equal(now) {
		t.Fatalf("活跃密钥 > 128 时短时间内的后续请求不应立即触发全表扫描（rpmLastSweep 被改写: before=%v after=%v）", now, afterSweep)
	}
}

// TestF45P2CircuitOpenUntilNotExtendedAndWithoutCancel 验证缺陷 8：
// 1) 熔断已处于有效打开期时，后续在途超时调用 RecordNodeFailure 不得顺延 openUntil；
// 2) RecordNodeFailure 读取配置使用 context.WithoutCancel(ctx)，即便调用方 ctx 已取消也不回退默认阈值。
func TestF45P2CircuitOpenUntilNotExtendedAndWithoutCancel(t *testing.T) {
	ctx := t.Context()
	store := openGatewayInternalTestStore(t, "gw_f45_circuit.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))

	threshold := 1
	cooldown := 30
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
		CircuitBreakerThreshold:       &threshold,
		CircuitBreakerCooldownSeconds: &cooldown,
	}); err != nil {
		t.Fatal(err)
	}

	// 1. 清空配置缓存后传入已取消上下文：仍应读到阈值 1 并立即触发熔断（不静默回退默认阈值 3）。
	svc.InvalidateConfigCache()
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	svc.RecordNodeFailure(canceledCtx, "node-cb-cancel", "第一次故障")
	if !svc.IsCircuitOpen("node-cb-cancel") {
		t.Fatal("配置缓存失效且传入已取消 ctx 时，RecordNodeFailure 应通过 WithoutCancel 读到阈值 1 并触发熔断")
	}

	// 2. 记录首次熔断截止时间，冷却期内再次调用 RecordNodeFailure 绝不能推迟 openUntil。
	svc.circuitMu.RLock()
	firstOpenUntil := svc.circuits["node-cb-cancel"].openUntil
	svc.circuitMu.RUnlock()

	time.Sleep(30 * time.Millisecond)
	svc.RecordNodeFailure(ctx, "node-cb-cancel", "在途旧请求超时 sk-nexus-FAKELEAK123456")

	svc.circuitMu.RLock()
	secondOpenUntil := svc.circuits["node-cb-cancel"].openUntil
	lastErrText := svc.circuits["node-cb-cancel"].lastErrText
	svc.circuitMu.RUnlock()

	if !secondOpenUntil.Equal(firstOpenUntil) {
		t.Fatalf("有效熔断期内收到在途失败不得顺延 openUntil: first=%v second=%v", firstOpenUntil, secondOpenUntil)
	}
	if strings.Contains(lastErrText, "FAKELEAK123456") || !strings.Contains(lastErrText, "在途旧请求超时") {
		t.Fatalf("有效熔断期内应更新脱敏后的最新错误信息，实际 %q", lastErrText)
	}
}

// TestF45P2ShortNameAmbiguityPingAudioSubmodalityEndpointAndListModels 验证缺陷 9：
// 1) 短名匹配多个不同组织规范全名时拒绝歧义并提示完整模型名；
// 2) PingGateway 严格隔离 audio-speech 与 audio-transcriptions 子模态；
// 3) resolveEndpoint 拒绝尾部空 ?、空 # 与 Opaque URL；
// 4) ListAvailableModels 按 (模型名小写, 模态) 去重，不吞掉同名异模态部署。
func TestF45P2ShortNameAmbiguityPingAudioSubmodalityEndpointAndListModels(t *testing.T) {
	ctx := t.Context()
	svc, _, r, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)

	// 1. 同模态两个不同组织共享短名：无组织短名应拒绝歧义并列出候选全名；带全名或单组织受限密钥可正常路由。
	seedR29NodeAndDep(t, svc, "node-team-a", "http://example.test", "teamA/example", "openai-chat", "simulation", "{}", "2026-12-10T00:00:00Z", false)
	seedR29NodeAndDep(t, svc, "node-team-b", "http://example.test", "teamB/example", "openai-chat", "simulation", "{}", "2026-12-10T01:00:00Z", false)

	ambigReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"example","messages":[{"role":"user","content":"你好"}]}`))
	ambigReq.Header.Set("Authorization", "Bearer "+apiKey)
	ambigReq.Header.Set("Content-Type", "application/json")
	ambigRec := httptest.NewRecorder()
	r.ServeHTTP(ambigRec, ambigReq)
	if ambigRec.Code != http.StatusBadRequest || !strings.Contains(ambigRec.Body.String(), "teamA/example") || !strings.Contains(ambigRec.Body.String(), "teamB/example") {
		t.Fatalf("短名命中多组织不同全名时应返 400 拒绝歧义并提示全名，实际 %d body=%s", ambigRec.Code, ambigRec.Body.String())
	}
	if _, _, rErr := svc.ResolveModelTargets(ctx, "example", "chat"); !errors.Is(rErr, ErrModelAmbiguous) {
		t.Fatalf("ResolveModelTargets 短名歧义应满足 errors.Is(err, ErrModelAmbiguous)，实际 %v", rErr)
	}

	fullReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"teamA/example","messages":[{"role":"user","content":"你好"}]}`))
	fullReq.Header.Set("Authorization", "Bearer "+apiKey)
	fullReq.Header.Set("Content-Type", "application/json")
	fullRec := httptest.NewRecorder()
	r.ServeHTTP(fullRec, fullReq)
	if fullRec.Code != http.StatusOK || fullRec.Header().Get("X-Nexus-Node-Id") != "node-team-a" {
		t.Fatalf("带完整组织名应精确路由，实际 %d node=%q body=%s", fullRec.Code, fullRec.Header().Get("X-Nexus-Node-Id"), fullRec.Body.String())
	}

	onlyTeamAKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:          "仅teamA密钥",
		Scopes:        []string{"chat"},
		AllowedModels: []string{"teamA/example"},
	})
	if err != nil {
		t.Fatal(err)
	}
	scopedShortReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"example","messages":[{"role":"user","content":"你好"}]}`))
	scopedShortReq.Header.Set("Authorization", "Bearer "+onlyTeamAKey.RawKey)
	scopedShortReq.Header.Set("Content-Type", "application/json")
	scopedShortRec := httptest.NewRecorder()
	r.ServeHTTP(scopedShortRec, scopedShortReq)
	if scopedShortRec.Code != http.StatusOK || scopedShortRec.Header().Get("X-Nexus-Node-Id") != "node-team-a" {
		t.Fatalf("单组织受限密钥使用短名无歧义应正常路由，实际 %d body=%s", scopedShortRec.Code, scopedShortRec.Body.String())
	}

	// 2. PingGateway 严格隔离音频子模态：仅有纯合成部署时，转写探活必须返回不健康。
	seedR29NodeAndDep(t, svc, "node-speech-only", "http://example.test", "openbmb/VoxCPM2", "openai-audio", "simulation", "{}", core.UTCNowISO(), true)
	pingASRByProto, err := svc.PingGateway(ctx, "", "audio-transcriptions")
	if err != nil {
		t.Fatal(err)
	}
	if pingASRByProto.OK {
		t.Fatalf("仅有内置语音合成部署时，audio-transcriptions 探活绝不能误判健康: %+v", pingASRByProto)
	}
	pingASRByModel, err := svc.PingGateway(ctx, "openbmb/VoxCPM2", "audio-transcriptions")
	if err != nil {
		t.Fatal(err)
	}
	if pingASRByModel.OK {
		t.Fatalf("指定纯合成模型做 audio-transcriptions 探活绝不能误判健康: %+v", pingASRByModel)
	}
	pingTTS, err := svc.PingGateway(ctx, "openbmb/VoxCPM2", "audio-speech")
	if err != nil || !pingTTS.OK {
		t.Fatalf("指定纯合成模型做 audio-speech 探活应通过: res=%+v err=%v", pingTTS, err)
	}

	// 3. resolveEndpoint 拦截尾部空 ?、空 # 与 Opaque 地址。
	for _, badURL := range []string{
		"http://node.example:8000?",
		"http://node.example:8000#",
		"http:opaque.example:8000",
	} {
		if _, err := svc.resolveEndpoint(ctx, RouteTarget{NodeID: "n1", EndpointURL: badURL}); err == nil {
			t.Fatalf("resolveEndpoint 未拦截异常推理端点 %q", badURL)
		}
	}

	// 4. ListAvailableModels 按 (模型名小写, 模态) 去重，同名异模态部署均须保留。
	seedR29NodeAndDep(t, svc, "node-dup-chat", "http://example.test", "shared-omni", "openai-chat", "simulation", "{}", "2026-12-10T02:00:00Z", false)
	seedR29NodeAndDep(t, svc, "node-dup-img", "http://example.test", "Shared-Omni", "openai-image", "simulation", "{}", "2026-12-10T03:00:00Z", false)
	models, err := svc.ListAvailableModels(ctx)
	if err != nil {
		t.Fatal(err)
	}
	foundChat, foundImg := false, false
	for _, m := range models {
		if strings.EqualFold(m.ID, "shared-omni") {
			if m.Modality == "chat" {
				foundChat = true
			}
			if m.Modality == "image" {
				foundImg = true
			}
		}
	}
	if !foundChat || !foundImg {
		t.Fatalf("ListAvailableModels 应按 (模型名小写, 模态) 去重保留同名异模态部署: foundChat=%v foundImg=%v models=%+v", foundChat, foundImg, models)
	}

	imgOnlyKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:   "仅图像密钥",
		Scopes: []string{"images"},
	})
	if err != nil {
		t.Fatal(err)
	}
	mReq := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	mReq.Header.Set("Authorization", "Bearer "+imgOnlyKey.RawKey)
	mRec := httptest.NewRecorder()
	r.ServeHTTP(mRec, mReq)
	if mRec.Code != http.StatusOK || !strings.Contains(strings.ToLower(mRec.Body.String()), "shared-omni") {
		t.Fatalf("仅图像作用域密钥在 /v1/models 应能看到同名图像部署 shared-omni: code=%d body=%s", mRec.Code, mRec.Body.String())
	}
}
