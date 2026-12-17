package gateway

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func seedS54RecipeDeployment(
	t *testing.T,
	svc *Service,
	nodeID, endpointURL, recipeID, category string,
	builtin int,
	workflowJSON, modelName, protocol, tuningJSON string,
) {
	t.Helper()
	now := core.UTCNowISO()
	if tuningJSON == "" {
		tuningJSON = "{}"
	}
	if workflowJSON == "" {
		workflowJSON = "{}"
	}
	if _, err := svc.store.SQL.Exec(`INSERT INTO pool_nodes (
		id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
		gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at
	) VALUES (?, ?, 'colab', 'L4-24GB', 24, 6, 195, 20, 10, 1.9, 'running', 'live', 0, ?, ?, ?, ?)`,
		nodeID, "节点-"+nodeID, endpointURL, now, now, now); err != nil {
		t.Fatalf("写入测试节点 %s 失败: %v", nodeID, err)
	}
	if _, err := svc.store.SQL.Exec(`INSERT OR REPLACE INTO recipes (
		id, name, category, description, builtin, workflow_json, extracted_params_json, created_at, updated_at
	) VALUES (?, ?, ?, '', ?, ?, '[]', ?, ?)`,
		recipeID, modelName, category, builtin, workflowJSON, now, now); err != nil {
		t.Fatalf("写入测试配方 %s 失败: %v", recipeID, err)
	}
	if _, err := svc.store.SQL.Exec(`INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, node_name, status, params_json, access_url, logs_json,
		model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol, runtime_tuning_json, mode, created_at
	) VALUES (?, ?, ?, ?, ?, 'running', '{}', ?, '[]', ?, ?, ?, ?, ?, 'live', ?)`,
		"dep-"+nodeID, recipeID, modelName, nodeID, "节点-"+nodeID, endpointURL,
		modelName, endpointURL, endpointURL, protocol, tuningJSON, now); err != nil {
		t.Fatalf("写入测试部署 %s 失败: %v", nodeID, err)
	}
}

// TestS54P136ClonedAndImportedTTSVoicesAndGuardrails 验证 P1-36：
// 克隆或社区导入的平台托管语音合成配方部署后，同样启用「我的音色」查表与前置音频参数护栏；
// 自定义启动命令、转写协议或非内置家族模型不受误伤。
func TestS54P136ClonedAndImportedTTSVoicesAndGuardrails(t *testing.T) {
	wavBytes := makeR29TestWAV(6, 24000)
	respWAV := makeR29TestWAV(1, 16000)
	var mu sync.Mutex
	var lastPayload map[string]any
	var upstreamCalls atomic.Int32

	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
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

	// 创建一条「我的音色」（克隆参考录音）与一条 Qwen3-TTS 训练音色
	if _, err := svc.CreateVoice(ctx, VoiceCreateInput{
		Name:     "克隆专属音色",
		RefText:  "这是一段参考文字",
		AudioB64: base64.StdEncoding.EncodeToString(wavBytes),
	}); err != nil {
		t.Fatalf("创建克隆音色失败: %v", err)
	}
	loraID := NewVoiceID()
	if _, err := svc.RegisterTrainedVoice(ctx, loraID, "千问专属训练音", "", "qwen3tts", nil); err != nil {
		t.Fatalf("注册训练音色失败: %v", err)
	}

	// 1. 克隆 VoxCPM2（builtin=0, tts-server），并配置热调默认音色为「克隆专属音色」及过时非法参数
	seedS54RecipeDeployment(
		t, svc, "node-clone-vox", up.URL, "rcp-clone-vox", "audio", 0,
		`{"engine":"tts-server","pipeline_kind":"voxcpm"}`,
		"openbmb/VoxCPM2", "audio-speech",
		`{"voice":"克隆专属音色","response_format":"mp3","speed":2.5}`,
	)
	// 2. 社区导入 OmniVoice（builtin=0, tts-server）
	seedS54RecipeDeployment(
		t, svc, "node-import-omni", up.URL, "rcp-import-omni", "audio", 0,
		`{"engine":"tts-server"}`,
		"k2-fsa/OmniVoice", "audio-speech", "{}",
	)
	// 3. 克隆 Qwen3-TTS-CustomVoice（builtin=0, tts-server）
	seedS54RecipeDeployment(
		t, svc, "node-clone-qwen", up.URL, "rcp-clone-qwen", "audio", 0,
		`{"engine":"tts-server"}`,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "audio-speech", "{}",
	)
	// 4. 反向保护：勾选 use_custom_start_command 的自定义命令部署（不归平台 tts-server 托管）
	seedS54RecipeDeployment(
		t, svc, "node-custom-cmd", up.URL, "rcp-custom-cmd", "audio", 0,
		`{"engine":"tts-server","use_custom_start_command":true,"start_command":"python my_tts.py"}`,
		"resembleai/chatterbox", "audio-speech", "{}",
	)
	// 5. 反向保护：非内置家族名的非内置 tts-server 配方
	seedS54RecipeDeployment(
		t, svc, "node-unknown-tts", up.URL, "rcp-unknown-tts", "audio", 0,
		`{"engine":"tts-server"}`,
		"custom/my-unknown-tts", "audio-speech", "{}",
	)
	// 6. 反向保护：语音转写协议部署不应误标为托管语音合成
	seedS54RecipeDeployment(
		t, svc, "node-asr-clone", up.URL, "rcp-asr-clone", "audio", 0,
		`{"engine":"transformers-audio","pipeline_kind":"whisper_asr"}`,
		"openbmb/VoxCPM2", "audio-transcriptions", "{}",
	)

	// 验证 loadActiveDeployments 的 builtinAudio 判定结果
	targets, err := svc.loadActiveDeployments(ctx)
	if err != nil {
		t.Fatalf("加载在线部署失败: %v", err)
	}
	byNode := make(map[string]RouteTarget, len(targets))
	for _, tgt := range targets {
		byNode[tgt.NodeID] = tgt
	}
	for _, nid := range []string{"node-clone-vox", "node-import-omni", "node-clone-qwen"} {
		if !byNode[nid].builtinAudio {
			t.Fatalf("克隆/社区导入的平台托管语音合成节点 %s 应启用 builtinAudio 标记，实际 false", nid)
		}
	}
	for _, nid := range []string{"node-custom-cmd", "node-unknown-tts", "node-asr-clone"} {
		if byNode[nid].builtinAudio {
			t.Fatalf("非托管/未知家族/转写节点 %s 不应误置 builtinAudio=true", nid)
		}
	}

	postSpeech := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 校验 1：克隆 VoxCPM2 省略 voice 时，自动解析热调默认「我的音色」并裁剪过时的 mp3/speed 热调
	rec := postSpeech(`{"model":"openbmb/VoxCPM2","input":"欢迎来到星穹算力台"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("克隆 VoxCPM2 走热调默认自定义音色应返 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	mu.Lock()
	got := lastPayload
	mu.Unlock()
	if got["voice"] != "default" || got["reference_text"] != "这是一段参考文字" || got["reference_audio_b64"] != base64.StdEncoding.EncodeToString(wavBytes) {
		t.Fatalf("克隆 VoxCPM2 未正确下发参考录音与默认音色: voice=%v refText=%v hasAudio=%v", got["voice"], got["reference_text"], got["reference_audio_b64"] != nil)
	}
	if got["response_format"] == "mp3" || got["speed"] != nil {
		t.Fatalf("克隆 VoxCPM2 未裁剪过时热调参数: response_format=%v speed=%v", got["response_format"], got["speed"])
	}

	// 校验 2：克隆 VoxCPM2 前置音频参数护栏（显式 mp3 与 speed=2.5 必须前置 422 且零上游调用）
	callsBefore := upstreamCalls.Load()
	for _, badBody := range []string{
		`{"model":"openbmb/VoxCPM2","input":"测试","response_format":"mp3"}`,
		`{"model":"openbmb/VoxCPM2","input":"测试","speed":2.5}`,
	} {
		recBad := postSpeech(badBody)
		if recBad.Code != http.StatusUnprocessableEntity {
			t.Fatalf("克隆 VoxCPM2 非法参数 %s 应前置返 422，实际 %d body=%s", badBody, recBad.Code, recBad.Body.String())
		}
	}
	if upstreamCalls.Load() != callsBefore {
		t.Fatalf("前置参数护栏拦截的非法请求不应打到上游，多发了 %d 次", upstreamCalls.Load()-callsBefore)
	}

	// 校验 3：社区导入 OmniVoice 显式传「克隆专属音色」，必须查表下发参考录音而非把名字当自由描述透传
	recOmni := postSpeech(`{"model":"k2-fsa/OmniVoice","input":"你好","voice":"克隆专属音色"}`)
	if recOmni.Code != http.StatusOK {
		t.Fatalf("社区导入 OmniVoice 使用克隆音色应返 200，实际 %d body=%s", recOmni.Code, recOmni.Body.String())
	}
	mu.Lock()
	gotOmni := lastPayload
	mu.Unlock()
	if gotOmni["voice"] != "default" || gotOmni["reference_audio_b64"] != base64.StdEncoding.EncodeToString(wavBytes) {
		t.Fatalf("社区导入 OmniVoice 未下发克隆参考录音（误将音色名当描述透传）: payload=%v", gotOmni)
	}

	// 校验 4：克隆 Qwen3-TTS-CustomVoice 使用训练音色应下发 lora_id，使用不支持的克隆音色前置 422
	recQwen := postSpeech(`{"model":"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice","input":"你好","voice":"千问专属训练音"}`)
	if recQwen.Code != http.StatusOK {
		t.Fatalf("克隆 Qwen3-TTS 使用训练音色应返 200，实际 %d body=%s", recQwen.Code, recQwen.Body.String())
	}
	mu.Lock()
	gotQwen := lastPayload
	mu.Unlock()
	if gotQwen["lora_id"] != loraID || gotQwen["voice"] != "default" {
		t.Fatalf("克隆 Qwen3-TTS 未正确下发 lora_id: payload=%v", gotQwen)
	}
	recQwenClone := postSpeech(`{"model":"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice","input":"你好","voice":"克隆专属音色"}`)
	if recQwenClone.Code != http.StatusUnprocessableEntity || !strings.Contains(recQwenClone.Body.String(), "voice_clone_unsupported") {
		t.Fatalf("克隆 Qwen3-TTS 不支持参考录音克隆应返 422 voice_clone_unsupported，实际 %d body=%s", recQwenClone.Code, recQwenClone.Body.String())
	}

	// 校验 5：反向保护：自定义启动命令与未知模型家族允许透传原生音色名（不被误拦）
	recCustom := postSpeech(`{"model":"custom/my-unknown-tts","input":"你好","voice":"克隆专属音色","response_format":"wav"}`)
	if recCustom.Code != http.StatusOK {
		t.Fatalf("非内置未知家族音频部署应直接透传原生音色名，实际 %d body=%s", recCustom.Code, recCustom.Body.String())
	}
	mu.Lock()
	gotCustom := lastPayload
	mu.Unlock()
	if gotCustom["voice"] != "克隆专属音色" || gotCustom["reference_audio_b64"] != nil {
		t.Fatalf("非内置未知家族音频部署不应走本地音色查表替换: payload=%v", gotCustom)
	}
}
