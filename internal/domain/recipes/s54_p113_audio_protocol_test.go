package recipes

import (
	"slices"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P113AudioProtocolAndExplicitChatResolution 覆盖 P1-13 全部三类协议识别缺陷：
// 1) 自定义 audio 配方省略 engine 或写 audio（实际走 AudioAdapter）未声明协议时漏判为 openai-audio；
// 2) 克隆 tts-server 配方填写自定义 start_command 切到 CustomAdapter 时误锁死为 audio-speech；
// 3) 自定义配方显式声明 gateway_protocol=openai-chat 被忽略，错落为 openai-audio。
func TestS54P113AudioProtocolAndExplicitChatResolution(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. 方向一：省略 engine 与 engine=audio 均走 AudioAdapter，未声明协议时必须登记为 audio-speech
	for _, tc := range []struct {
		name string
		wf   map[string]any
	}{
		{"省略engine的audio配方", map[string]any{"model_id": "org/custom-tts", "port": 8090}},
		{"engine为audio的配方", map[string]any{"engine": "audio", "model_id": "org/custom-tts", "port": 8090}},
		{"无命令的transformers-audio配方", map[string]any{"engine": "transformers-audio", "model_id": "org/custom-tts", "port": 8090}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := RecipeOut{Category: "audio", WorkflowJSON: tc.wf}
			// 若实际走了 AudioAdapter (tts-server)，则未声明协议应为 audio-speech
			if ResolveAdapter(rec).EngineKind() == string(catalog.EngineTTSServer) {
				proto, _ := resolveProtocolAndScopes(rec)
				if proto != string(catalog.ProtocolAudioSpeech) {
					t.Errorf("%s 实际引擎为 tts-server，协议期望 audio-speech，实际 %q", tc.name, proto)
				}
				raw := deploymentRawRecord{protocol: string(catalog.ProtocolAudio), logsRaw: "[]", tuningRaw: "{}"}
				if out := svc.assembleDeploymentOut(raw, &rec, "", nil); out.TuningProtocol != string(catalog.ProtocolAudioSpeech) {
					t.Errorf("%s 历史部署视图协议期望 audio-speech，实际 %q", tc.name, out.TuningProtocol)
				}
			}
		})
	}

	// 2. 方向二：克隆内置 tts-server 后通过编辑填写自定义 start_command，切至 CustomAdapter，不得强锁 audio-speech
	cloned, err := svc.CloneRecipe(t.Context(), "model-voxcpm2", "admin")
	if err != nil {
		t.Fatalf("克隆 VoxCPM2 失败: %v", err)
	}
	cmd := "python3 my_custom_audio_server.py --port {port}"
	edited, err := svc.UpdateCustomRecipe(t.Context(), cloned.Recipe.ID, RecipePatchRequest{
		StartCommand: &cmd,
	}, "admin")
	if err != nil {
		t.Fatalf("填写自定义启动命令失败: %v", err)
	}
	if eng := ResolveAdapter(edited).EngineKind(); eng != "custom" {
		t.Fatalf("填写自定义 start_command 后适配器引擎期望 custom，实际 %q", eng)
	}
	if proto, _ := resolveProtocolAndScopes(edited); proto != string(catalog.ProtocolAudio) {
		t.Errorf("克隆 tts-server 改为自定义启动命令后不应锁死为 audio-speech，期望 openai-audio，实际 %q", proto)
	}
	rawCustom := deploymentRawRecord{protocol: string(catalog.ProtocolAudio), logsRaw: "[]", tuningRaw: "{}"}
	if out := svc.assembleDeploymentOut(rawCustom, &edited, "", nil); out.TuningProtocol != string(catalog.ProtocolAudio) {
		t.Errorf("自定义启动命令部署视图不应被强改回 audio-speech，实际 %q", out.TuningProtocol)
	}

	// 3. 显式声明 gateway_protocol=openai-chat 必须生效且签发 chat/messages 作用域
	explicitChat := RecipeOut{
		Category: "audio",
		WorkflowJSON: map[string]any{
			"engine":                   "tts-server",
			"gateway_protocol":         "openai-chat",
			"start_command":            "python3 omni_chat.py --port {port}",
			"use_custom_start_command": true,
			"port":                     8000,
		},
	}
	proto, scopes := resolveProtocolAndScopes(explicitChat)
	if proto != string(catalog.ProtocolChat) {
		t.Errorf("显式声明 openai-chat 协议期望 openai-chat，实际 %q", proto)
	}
	if !slices.Contains(scopes, "chat") || !slices.Contains(scopes, "messages") {
		t.Errorf("显式声明 openai-chat 作用域期望含 chat/messages，实际 %v", scopes)
	}
}
