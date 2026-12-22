package recipes

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS72bSGLangOmniProbeContract 验证全部 7 款 SGLang Omni 音频引擎在探活阶段统一识别为
// /v1/models 契约且支持 /health HTTP 200 就绪确认，彻底杜绝 VoxCPM2/Ming3/ZONOS3/Fish S2 Pro 卡在「等待模型确认」；
// 同时确认非 SGLang Omni 普通音频与 Drama 3 专属 82% 显存预留池边界不受误伤。
func TestS72bSGLangOmniProbeContract(t *testing.T) {
	sglCases := []struct {
		name   string
		model  string
		params map[string]any
	}{
		{"Drama3", "fishaudio/drama-3-int4", map[string]any{"pipeline_kind": "drama3_sglang_omni"}},
		{"VoxCPM2_L4", "openbmb/VoxCPM2", map[string]any{"pipeline_kind": "voxcpm2_sglang_omni", "audio_backend": "sglang-omni"}},
		{"ZONOS3_Mini", "Zyphra/ZONOS3-Mini", map[string]any{"pipeline_kind": "zonos3_mini", "audio_backend": "sglang-omni"}},
		{"Ming3_TTS", "inclusionAI/Ming-3.0-tts-0.5B", map[string]any{"pipeline_kind": "ming3_tts", "audio_backend": "sglang-omni"}},
		{"Fish_S2_Pro", "fishaudio/s2-pro", map[string]any{"pipeline_kind": "fish_s2_pro", "audio_backend": "sglang-omni"}},
		{"Qwen3_TTS_L4", "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", map[string]any{"pipeline_kind": "qwen3_tts_sglang_omni", "audio_backend": "sglang-omni"}},
		{"CosyVoice3_L4", "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", map[string]any{"pipeline_kind": "cosyvoice3_sglang_omni", "audio_backend": "sglang-omni"}},
		{"仅凭pipeline_kind_zonos3", "my-mirror/custom-z", map[string]any{"pipeline_kind": "zonos3_mini"}},
		{"仅凭audio_backend兜底", "org/custom-tts", map[string]any{"audio_backend": "sglang-omni"}},
	}
	for _, tc := range sglCases {
		t.Run(tc.name, func(t *testing.T) {
			if !isSGLangOmniPipelineOrModel(tc.model, tc.params, nil) {
				t.Fatalf("%s 必须被识别为 SGLang Omni 探活契约", tc.name)
			}
			// 1. /v1/models 正常报告 --model-name 时直接就绪
			pModels := LiveProbeParsed{
				hasHTTPStatus:   true,
				hasProcessState: true,
				HTTPCode:        200,
				ProcessAlive:    true,
				ServedModels:    []string{tc.model},
			}
			stage, _, ready, _ := classifyLiveStage(pModels, tc.model, true)
			if stage != "ready" || !ready {
				t.Fatalf("%s 报告目标模型后应立即就绪，实际 stage=%s ready=%v", tc.name, stage, ready)
			}
			// 2. 回退到 /health 仅返回 {"status":"healthy"}（无 ServedModels）时也不应卡死「等待模型确认」
			pHealth := LiveProbeParsed{
				hasHTTPStatus:   true,
				hasProcessState: true,
				HTTPCode:        200,
				ProcessAlive:    true,
			}
			stageH, labelH, readyH, _ := classifyLiveStage(pHealth, tc.model, isSGLangOmniPipelineOrModel(tc.model, tc.params, nil))
			if stageH != "ready" || !readyH {
				t.Fatalf("%s 回退 /health 200 时不应卡死在 %q，实际 stage=%s ready=%v", tc.name, labelH, stageH, readyH)
			}
			// 3. 非 Drama 3 的 SGLang Omni 绝不误判为 Drama 3（防止被按 82% 预留池误算或误标）
			if tc.name != "Drama3" && isDrama3PipelineOrModel(tc.model, tc.params, nil) {
				t.Errorf("%s 不应被误判为 isDrama3PipelineOrModel", tc.name)
			}
		})
	}

	// 4. 非 SGLang Omni 普通托管语音/生图（如原生 VoxCPM2 T4、ACE-Step、Z-Image）绝不被误放行
	for _, tc := range []struct {
		model  string
		params map[string]any
	}{
		{"openbmb/VoxCPM2", map[string]any{"pipeline_kind": "voxcpm2", "audio_backend": "native"}},
		{"ACE-Music/acestep-v15-xl-turbo", map[string]any{"pipeline_kind": "acestep15_xl_turbo"}},
		{"Tongyi-MAI/Z-Image-Turbo", map[string]any{"quant_tag": "fp8"}},
	} {
		if isSGLangOmniPipelineOrModel(tc.model, tc.params, nil) {
			t.Errorf("普通模型 %s 不应被误识别为 SGLang Omni", tc.model)
		}
	}

	// 5. 验证空 params={} 默认一键部署 model-voxcpm2-l4 / model-qwen3-tts-l4 / model-cosyvoice3-l4 时，
	//    经由 recipeWorkflowForProbe 补全配方工作流后必须准确识别为 SGLang Omni，杜绝探活卡死「等待模型确认」。
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	for _, tc := range []struct {
		recipeID string
		model    string
		wantSGL  bool
	}{
		{"model-voxcpm2-l4", "openbmb/VoxCPM2", true},
		{"model-qwen3-tts-l4", "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", true},
		{"model-cosyvoice3-l4", "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", true},
		{"model-voxcpm2", "openbmb/VoxCPM2", false},
	} {
		wf := svc.recipeWorkflowForProbe(context.Background(), tc.recipeID)
		got := isSGLangOmniPipelineOrModel(tc.model, map[string]any{}, wf)
		if got != tc.wantSGL {
			t.Errorf("空 params 探活识别错误 recipe=%s model=%s: got=%v want=%v wf=%v", tc.recipeID, tc.model, got, tc.wantSGL, wf)
		}
	}
}
