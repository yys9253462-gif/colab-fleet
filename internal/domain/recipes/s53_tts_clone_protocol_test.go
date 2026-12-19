package recipes

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// S53 P1-30：克隆内置或社区导入的 tts-server 配方，部署协议仍应为语音合成，不能退化为可承接转写的通用音频。
func TestS53ClonedAndHubTTSRecipesDeployAsAudioSpeech(t *testing.T) {
	s, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	cloned, err := s.CloneRecipe(t.Context(), "model-voxcpm2", "test")
	if err != nil {
		t.Fatal(err)
	}
	if p, _ := resolveProtocolAndScopes(cloned.Recipe); p != string(catalog.ProtocolAudioSpeech) {
		t.Errorf("克隆内置语音合成配方协议应为 audio-speech，实际 %s", p)
	}
	hub := RecipeOut{Category: "audio", WorkflowJSON: buildHubWorkflowWithMeta("org/tts-demo", "audio", "", false, "", nil)}
	if p, _ := resolveProtocolAndScopes(hub); p != string(catalog.ProtocolAudioSpeech) {
		t.Errorf("社区导入语音合成配方协议应为 audio-speech，实际 %s", p)
	}
	// 显式声明通用音频协议的自定义配方保持原样。
	declared := RecipeOut{Category: "audio", WorkflowJSON: map[string]any{"engine": "tts-server", "gateway_protocol": "openai-audio"}}
	if p, _ := resolveProtocolAndScopes(declared); p != string(catalog.ProtocolAudio) {
		t.Errorf("显式声明 openai-audio 应保留，实际 %s", p)
	}
	// 已在线的历史部署仍落盘为 openai-audio，卡片视图按引擎兼容显示为语音合成。
	raw := deploymentRawRecord{protocol: string(catalog.ProtocolAudio), logsRaw: "[]", tuningRaw: "{}"}
	rec := cloned.Recipe
	if out := s.assembleDeploymentOut(raw, &rec, "", nil); out.TuningProtocol != string(catalog.ProtocolAudioSpeech) {
		t.Errorf("历史克隆语音合成部署卡片协议应兼容为 audio-speech，实际 %s", out.TuningProtocol)
	}
}
