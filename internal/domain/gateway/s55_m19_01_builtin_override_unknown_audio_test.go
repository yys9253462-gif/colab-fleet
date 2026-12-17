package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M1901BuiltinAudioRecipeUnknownModelOverride 验证 S55-P1-31（M19-01/M20-02/M21-02）：
// 当内置音频配方（builtin=1）覆写未知模型标识（不在内置音频模型目录中）时：
// 1）网关 isManagedSpeechTarget 与控制面保持同源，先检 IsKnown() 令 builtinAudio=false；
// 2）不误用空 AudioControls{} 清空管理员已保存的非 WAV/自定义音色/语速/步数/种子热调，也不前置 422 拒绝；
// 3）不联查本地「我的音色」库，避免同名音色误触发 422 voice_clone_unsupported；
// 4）以旧协议 openai-audio 登记的内置合成部署仍保持语音转写子模态隔离；已知内置模型护栏保持不变。
func TestS55M1901BuiltinAudioRecipeUnknownModelOverride(t *testing.T) {
	wavBytes := makeR29TestWAV(6, 24000)
	respMP3 := []byte("ID3\x03\x00\x00\x00\x00\x00\x00mock-mp3-audio")

	var mu sync.Mutex
	var gotPayloads []map[string]any
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		gotPayloads = append(gotPayloads, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "audio/mpeg")
		_, _ = w.Write(respMP3)
	}))
	defer up.Close()

	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := t.Context()

	// 在本地「我的音色」库放入与自定义音色同名的记录，验证未知模型覆写不会误联查报 voice_clone_unsupported。
	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{
		Name:     "speaker_custom_01",
		RefText:  "参考录音文本",
		AudioB64: base64.StdEncoding.EncodeToString(wavBytes),
	}); err != nil {
		t.Fatalf("创建本地同名音色失败: %v", err)
	}

	// 1. 内置音频配方（builtin=1）覆写未知模型名 org/custom-audio-v1，并挂满热调参数（旧协议 openai-audio）
	seedS54RecipeDeployment(
		t, svc, "node-builtin-override", up.URL, "model-voxcpm2", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"voxcpm"}`,
		"org/custom-audio-v1", "openai-audio",
		`{"voice":"speaker_custom_01","response_format":"mp3","speed":1.2,"steps":16,"seed":42}`,
	)
	// 2. 对照：标准内置模型 openbmb/VoxCPM2 仍必须启用 builtinAudio 护栏
	seedS54RecipeDeployment(
		t, svc, "node-builtin-known", up.URL, "model-voxcpm2-known", "audio", 1,
		`{"engine":"tts-server","pipeline_kind":"voxcpm"}`,
		"openbmb/VoxCPM2", "audio-speech", "{}",
	)

	targets, err := svc.loadActiveDeployments(ctx)
	if err != nil {
		t.Fatalf("loadActiveDeployments 失败: %v", err)
	}
	byNode := make(map[string]RouteTarget, len(targets))
	for _, tgt := range targets {
		byNode[tgt.NodeID] = tgt
	}
	if byNode["node-builtin-override"].builtinAudio {
		t.Fatal("内置音频配方覆写未知模型名时 builtinAudio 必须为 false，不得误用空 AudioControls{}")
	}
	if !byNode["node-builtin-known"].builtinAudio {
		t.Fatal("已知内置音频模型 openbmb/VoxCPM2 的 builtinAudio 必须保持 true")
	}

	// 验证请求未知模型名时：完整保留已保存的非 WAV/音色/语速/步数/种子热调，不被 422 拒绝也不撞本地音色库
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(`{"model":"org/custom-audio-v1","input":"你好星穹"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("内置配方覆写未知模型合成请求期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	mu.Lock()
	if len(gotPayloads) != 1 {
		mu.Unlock()
		t.Fatalf("期望上游收到 1 次请求，实际 %d", len(gotPayloads))
	}
	fwd := gotPayloads[0]
	mu.Unlock()
	if fwd["voice"] != "speaker_custom_01" || fwd["response_format"] != "mp3" ||
		fwd["speed"] != 1.2 || fwd["steps"] != float64(16) || fwd["seed"] != float64(42) {
		t.Fatalf("已保存热调被误清空或篡改：fwd=%+v", fwd)
	}
	if _, leakedRef := fwd["reference_audio_b64"]; leakedRef {
		t.Fatalf("未知模型覆写不应联查并注入本地参考录音：fwd=%+v", fwd)
	}

	// 验证历史 openai-audio 协议的内置合成部署在覆写未知模型名后仍隔离语音转写子模态
	if _, _, rErr := svc.ResolveModelTargets(ctx, "org/custom-audio-v1", "audio-transcriptions"); !errors.Is(rErr, ErrModelModalityMismatch) {
		t.Fatalf("内置合成配方覆写未知模型名走旧协议 openai-audio 时应继续隔离转写子模态，实际 err=%v", rErr)
	}

	// 验证已知内置模型 openbmb/VoxCPM2 依然拦截非法 mp3 格式报 422
	reqKnown := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(`{"model":"openbmb/VoxCPM2","input":"测试","response_format":"mp3"}`))
	reqKnown.Header.Set("Authorization", "Bearer "+apiKey)
	reqKnown.Header.Set("Content-Type", "application/json")
	recKnown := httptest.NewRecorder()
	router.ServeHTTP(recKnown, reqKnown)
	if recKnown.Code != http.StatusUnprocessableEntity {
		t.Fatalf("已知内置模型请求 mp3 应继续受护栏拦截返回 422，实际 %d body=%s", recKnown.Code, recKnown.Body.String())
	}
}
