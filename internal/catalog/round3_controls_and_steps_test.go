package catalog

import (
	"strings"
	"testing"
)

// TestValidateInferenceStepsAndBuiltinAudioControls 完整覆盖内置音频控制项、音色校验、参数拦截与推理步数下限守卫。
func TestValidateInferenceStepsAndBuiltinAudioControls(t *testing.T) {
	// 1. ValidateInferenceSteps 正反向校验
	if err := ValidateInferenceSteps("MiniMaxAI/MiniMax-H3", 1); err == nil || !strings.Contains(err.Error(), "至少需要 2") {
		t.Fatalf("MiniMax-H3 steps=1 必须被拦截，实际 err=%v", err)
	}
	if err := ValidateInferenceSteps(" minimaxai/minimax-h3 ", 0); err == nil {
		t.Fatal("忽略大小写与空格后 MiniMax-H3 steps=0 必须被拦截")
	}
	if err := ValidateInferenceSteps("MiniMaxAI/MiniMax-H3", 2); err != nil {
		t.Fatalf("MiniMax-H3 steps=2 应放行，实际 err=%v", err)
	}
	if err := ValidateInferenceSteps("Wan-AI/Wan2.2-T2V-A14B", 1); err != nil {
		t.Fatalf("非 MiniMax-H3 模型不应受 steps>=2 硬限制，实际 err=%v", err)
	}

	// 2. BuiltinAudioControls 各内置音频模型能力矩阵
	cases := []struct {
		model     string
		wantSpeed bool
		wantSteps bool
		wantSeed  bool
		okVoice   string
		badVoice  string
	}{
		{"hexgrad/Kokoro-82M", true, false, false, "zf_xiaoxiao,zm_yunjian", "invalid_voice"},
		{"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", false, false, false, "vivian", "unknown_speaker"},
		{"Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign", false, false, false, "温暖低沉的旁白女声", ""},
		{"k2-fsa/OmniVoice", true, false, false, "欢快俏皮的动漫少女音", ""},
		{"MiniMaxAI/MiniMax-Music3", false, true, true, "City Pop 复古电子合成器", ""},
		{"SWivid/F5-TTS", true, false, false, "alloy", "custom_unlisted"},
		{"openbmb/VoxCPM2", false, true, false, "default", "custom_unlisted"},
		{"unknown/fallback-model", false, false, false, "", "custom_unlisted"},
	}
	for _, tc := range cases {
		ctrl := BuiltinAudioControls(tc.model)
		if ctrl.Speed != tc.wantSpeed || ctrl.Steps != tc.wantSteps || ctrl.Seed != tc.wantSeed {
			t.Fatalf("模型 %s 控制能力不匹配: got=%+v want=(speed=%v steps=%v seed=%v)",
				tc.model, ctrl, tc.wantSpeed, tc.wantSteps, tc.wantSeed)
		}
		if !ctrl.AcceptsVoice(tc.okVoice) {
			t.Fatalf("模型 %s 应允许音色 %q", tc.model, tc.okVoice)
		}
		if tc.badVoice != "" && ctrl.AcceptsVoice(tc.badVoice) {
			t.Fatalf("模型 %s 不应放行非法音色 %q", tc.model, tc.badVoice)
		}
	}

	// 3. AudioControls.Validate 五类拒绝分支与正常放行
	kokoro := BuiltinAudioControls("kokoro-82m")
	if err := kokoro.Validate("zf_xiaoxiao", "wav", 1.2, false, false); err != nil {
		t.Fatalf("Kokoro 合法参数应放行，实际 err=%v", err)
	}
	if err := kokoro.Validate("zf_xiaoxiao", "mp3", 1.0, false, false); err == nil || !strings.Contains(err.Error(), "WAV") {
		t.Fatalf("非 wav 格式必须拦截，实际 err=%v", err)
	}
	if err := kokoro.Validate("bad-voice", "wav", 1.0, false, false); err == nil || !strings.Contains(err.Error(), "音色") {
		t.Fatalf("非法音色必须拦截，实际 err=%v", err)
	}
	if err := kokoro.Validate("zf_xiaoxiao", "wav", 1.0, true, false); err == nil || !strings.Contains(err.Error(), "推理步数") {
		t.Fatalf("不支持 steps 的模型必须拦截，实际 err=%v", err)
	}
	if err := kokoro.Validate("zf_xiaoxiao", "wav", 1.0, false, true); err == nil || !strings.Contains(err.Error(), "随机种子") {
		t.Fatalf("不支持 seed 的模型必须拦截，实际 err=%v", err)
	}

	qwenTTS := BuiltinAudioControls("qwen3-tts-12hz-1.7b-customvoice")
	if err := qwenTTS.Validate("serena", "", 1.5, false, false); err == nil || !strings.Contains(err.Error(), "语速") {
		t.Fatalf("不支持调整语速的模型传入 speed=1.5 必须拦截，实际 err=%v", err)
	}
	music := BuiltinAudioControls("minimax-music3")
	if err := music.Validate("Lo-fi jazz piano", "WAV", 1.0, true, true); err != nil {
		t.Fatalf("MiniMax-Music3 携带 steps 与 seed 应放行，实际 err=%v", err)
	}
}
