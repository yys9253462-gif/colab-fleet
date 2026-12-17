package catalog

import (
	"strings"
	"testing"
)

// TestS54P250KokoroBuiltInVoiceNotBlockedByCustomVoiceCollision 验证不支持自定义音色的内置模型（如 Kokoro-82M）
// 命中自身合法内置发音人时不会被同名「我的音色」记录误拦，与网关合成路由口径保持一致。
func TestS54P250KokoroBuiltInVoiceNotBlockedByCustomVoiceCollision(t *testing.T) {
	resolverCalls := 0
	resolver := func(voice string) (CustomVoiceSpec, bool, error) {
		resolverCalls++
		switch strings.ToLower(strings.TrimSpace(voice)) {
		case "zf_xiaoxiao":
			return CustomVoiceSpec{Name: "zf_xiaoxiao", Kind: "clone"}, true, nil
		case "zf_xiaoxiao,zm_yunjian":
			return CustomVoiceSpec{Name: "zf_xiaoxiao,zm_yunjian", Kind: "lora", TrainModel: "voxcpm2"}, true, nil
		case "我的克隆声":
			return CustomVoiceSpec{Name: "我的克隆声", Kind: "clone"}, true, nil
		case "流行摇滚":
			return CustomVoiceSpec{Name: "流行摇滚", Kind: "lora", TrainModel: "voxcpm2"}, true, nil
		default:
			return CustomVoiceSpec{}, false, nil
		}
	}

	kokoro := BuiltinAudioControls("hexgrad/Kokoro-82M")
	if kokoro.SupportsCustomVoice() {
		t.Fatalf("Kokoro-82M 不应支持自定义音色")
	}

	// 1. Kokoro 合法内置发音人即使与「我的音色」重名也必须放行
	if err := kokoro.ValidateWithCustomVoice("zf_xiaoxiao", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("Kokoro 内置发音人 zf_xiaoxiao 与自定义音色重名时不应被拦截，实际报错: %v", err)
	}
	if err := kokoro.ValidateWithCustomVoice("zf_xiaoxiao,zm_yunjian", "wav", 1.2, false, false, resolver); err != nil {
		t.Fatalf("Kokoro 混合内置发音人与自定义音色重名时不应被拦截，实际报错: %v", err)
	}
	if resolverCalls != 0 {
		t.Fatalf("不支持自定义音色且已命中内置发音人时不应查询自定义音色库，实际调用 %d 次", resolverCalls)
	}

	// 2. 非内置发音人命中本地自定义音色时仍须返回明确的不支持提示
	if err := kokoro.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持克隆音色") {
		t.Fatalf("Kokoro 传入非内置克隆音色应明确拦截，实际: %v", err)
	}
	// 3. 既非内置也非本地音色时应报不支持此音色
	if err := kokoro.ValidateWithCustomVoice("not_a_kokoro_speaker", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持此音色") {
		t.Fatalf("Kokoro 传入非法音色应报不支持此音色，实际: %v", err)
	}

	// 4. MiniMax-Music3 自由描述词撞名本地训练音色仍应直接放行
	music := BuiltinAudioControls("MiniMaxAI/MiniMax-Music3")
	beforeCalls := resolverCalls
	if err := music.ValidateWithCustomVoice("流行摇滚", "wav", 1.0, true, true, resolver); err != nil {
		t.Fatalf("MiniMax-Music3 自由描述词不应被同名自定义音色拦截，实际: %v", err)
	}
	if resolverCalls != beforeCalls {
		t.Fatalf("MiniMax-Music3 自由描述词不应查询自定义音色库")
	}

	// 5. 支持自定义音色的模型（如 Qwen3-TTS-CustomVoice）仍优先查本地音色库，不被短路绕过
	qwenCV := BuiltinAudioControls("Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice")
	if err := qwenCV.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持克隆音色") {
		t.Fatalf("支持训练音色的 Qwen3-TTS-CustomVoice 仍应按自定义音色库拦截克隆音色，实际: %v", err)
	}
}
