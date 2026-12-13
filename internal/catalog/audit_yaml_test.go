package catalog

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func TestAuditYAMLIndent(t *testing.T) {
	if _, err := parseModelsYAML("\tmodels:\n", "fixture"); err == nil || !strings.Contains(err.Error(), "制表符") {
		t.Errorf("未报告制表符缩进：%v", err)
	}
}

// TestAuditAudioYAMLSecurityBaseline 验证音频模型清单无硬编码 trust_remote_code=True 与全网卡 0.0.0.0 暴露。
func TestAuditAudioYAMLSecurityBaseline(t *testing.T) {
	files, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌模型清单失败: %v", err)
	}
	raw, ok := files["models/audio.yaml"]
	if !ok {
		t.Fatal("缺少 models/audio.yaml")
	}
	text := string(raw)
	trustRe := regexp.MustCompile(`(?i)trust_remote_code\s*=\s*(?:true|1)\b`)
	wildcardRe := regexp.MustCompile(`\b0\.0\.0\.0\b`)
	if loc := trustRe.FindString(text); loc != "" {
		t.Errorf("models/audio.yaml 残留硬编码远端代码执行参数: %q", loc)
	}
	if loc := wildcardRe.FindString(text); loc != "" {
		t.Errorf("models/audio.yaml 残留全网卡 0.0.0.0 绑定: %q", loc)
	}

	cat := MustLoad()
	whisper, ok := cat.Get("model-whisper-large-v3-turbo")
	if !ok {
		t.Fatal("内置清单缺少 model-whisper-large-v3-turbo")
	}
	if !strings.Contains(whisper.Workflow.StartCommand, "host='127.0.0.1'") {
		t.Errorf("Whisper 回退命令必须绑定 127.0.0.1，实际: %s", whisper.Workflow.StartCommand)
	}

	sv, ok := cat.Get("model-funasr-sensevoice-small")
	if !ok {
		t.Fatal("内置清单缺少 model-funasr-sensevoice-small")
	}
	if !strings.Contains(sv.Workflow.StartCommand, "host='127.0.0.1'") || !strings.Contains(sv.Workflow.StartCommand, "trust_remote_code=False") {
		t.Errorf("SenseVoice 回退命令未对齐 127.0.0.1 与 trust_remote_code=False，实际: %s", sv.Workflow.StartCommand)
	}
	if !slices.Contains(sv.Workflow.Packages, "modelscope") || !slices.Contains(sv.Workflow.Packages, "huggingface_hub") {
		t.Errorf("SenseVoice 依赖列表应包含 modelscope 与 huggingface_hub，实际: %v", sv.Workflow.Packages)
	}
}

// TestAudioControlsCustomVoiceValidation 验证自定义克隆与训练音色校验矩阵及边界行为。
func TestAudioControlsCustomVoiceValidation(t *testing.T) {
	// 1. SupportsCustomVoice 能力声明核验
	wantCustom := map[string]bool{
		"openbmb/VoxCPM2":                       true,
		"ResembleAI/chatterbox":                 true,
		"Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice":  true,
		"Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign":  true,
		"k2-fsa/OmniVoice":                      true,
		"hexgrad/Kokoro-82M":                    false,
		"MiniMaxAI/MiniMax-Music3":              false,
		"SWivid/F5-TTS":                         false,
		"unknown/custom-model":                  false,
	}
	for model, want := range wantCustom {
		if got := BuiltinAudioControls(model).SupportsCustomVoice(); got != want {
			t.Errorf("模型 %s SupportsCustomVoice()=%v，预期 %v", model, got, want)
		}
	}

	profiles := map[string]CustomVoiceSpec{
		"我的克隆声":  {Name: "我的克隆声", Kind: "clone"},
		"专属Vox":  {Name: "专属Vox", Kind: "lora", TrainModel: "voxcpm2"},
		"专属Qwen": {Name: "专属Qwen", Kind: "lora", TrainModel: "qwen3tts"},
		"专属Omni": {Name: "专属Omni", Kind: "lora", TrainModel: "omnivoice"},
	}
	resolver := func(voice string) (CustomVoiceSpec, bool, error) {
		spec, ok := profiles[strings.TrimSpace(voice)]
		return spec, ok, nil
	}

	// 2. VoxCPM2：放行克隆与 voxcpm2 训练音色；拒绝其他系列训练音色与未知名称
	vox := BuiltinAudioControls("openbmb/VoxCPM2")
	if err := vox.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, true, false, resolver); err != nil {
		t.Fatalf("VoxCPM2 应放行克隆音色，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("专属Vox", "wav", 1.0, true, false, resolver); err != nil {
		t.Fatalf("VoxCPM2 应放行 voxcpm2 训练音色，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("专属Qwen", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "Qwen3-TTS") {
		t.Fatalf("VoxCPM2 必须拒绝 qwen3tts 训练音色并说明归属系列，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("不存在的音色", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持此音色") {
		t.Fatalf("VoxCPM2 必须拒绝未登记的未知音色，实际 err=%v", err)
	}

	// 3. Chatterbox：仅放行克隆音色，拒绝训练音色与未知名称
	chatterbox := BuiltinAudioControls("ResembleAI/chatterbox")
	if err := chatterbox.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("Chatterbox 应放行克隆音色，实际 err=%v", err)
	}
	if chatterbox.AcceptsCustomVoice(profiles["专属Vox"]) {
		t.Fatal("Chatterbox 不应放行 LoRA 训练音色")
	}
	if err := chatterbox.ValidateWithCustomVoice("专属Vox", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "VoxCPM2") {
		t.Fatalf("Chatterbox 必须拒绝训练音色，实际 err=%v", err)
	}

	// 4. Qwen3-TTS CustomVoice：放行内置说话人及 qwen3tts 训练音色；拒绝克隆音色与其他系列训练音色
	qwenCV := BuiltinAudioControls("Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice")
	if err := qwenCV.ValidateWithCustomVoice("vivian", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("Qwen3-TTS CustomVoice 应继续放行内置说话人 vivian，实际 err=%v", err)
	}
	if err := qwenCV.ValidateWithCustomVoice("专属Qwen", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("Qwen3-TTS CustomVoice 应放行 qwen3tts 训练音色，实际 err=%v", err)
	}
	if err := qwenCV.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持克隆音色") {
		t.Fatalf("Qwen3-TTS CustomVoice 必须拒绝克隆音色，实际 err=%v", err)
	}
	if err := qwenCV.ValidateWithCustomVoice("专属Vox", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "VoxCPM2") {
		t.Fatalf("Qwen3-TTS CustomVoice 必须拒绝跨系列训练音色，实际 err=%v", err)
	}

	// 5. OmniVoice / Qwen3-TTS VoiceDesign：自由描述仍放行，但若命中不匹配的训练音色必须拦截
	omni := BuiltinAudioControls("k2-fsa/OmniVoice")
	if err := omni.ValidateWithCustomVoice("清脆的播音腔", "wav", 1.2, false, false, resolver); err != nil {
		t.Fatalf("OmniVoice 应放行自由描述，实际 err=%v", err)
	}
	if err := omni.ValidateWithCustomVoice("专属Omni", "wav", 1.0, false, false, resolver); err != nil {
		t.Fatalf("OmniVoice 应放行 omnivoice 训练音色，实际 err=%v", err)
	}
	if err := omni.ValidateWithCustomVoice("专属Vox", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "VoxCPM2") {
		t.Fatalf("OmniVoice 必须拦截错绑的 voxcpm2 训练音色，实际 err=%v", err)
	}

	// 6. Kokoro 不支持自定义音色，即便命中 voice_profiles 也必须拒绝；但默认别名直接放行不查库
	kokoro := BuiltinAudioControls("hexgrad/Kokoro-82M")
	if err := kokoro.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "不支持克隆音色") {
		t.Fatalf("Kokoro 必须拒绝克隆音色，实际 err=%v", err)
	}
	called := 0
	countingResolver := func(voice string) (CustomVoiceSpec, bool, error) {
		called++
		return resolver(voice)
	}
	for _, alias := range []string{"", "default", "alloy"} {
		if err := vox.ValidateWithCustomVoice(alias, "wav", 1.0, false, false, countingResolver); err != nil {
			t.Fatalf("默认音色别名 %q 应直接放行，实际 err=%v", alias, err)
		}
	}
	if called != 0 {
		t.Fatalf("默认音色别名不应触发自定义音色查询，实际调用 %d 次", called)
	}

	// 7. 查库错误原样透传；其他参数校验（如非 WAV、超界语速）在有效自定义音色下仍生效
	dbErr := errors.New("模拟查询 voice_profiles 失败")
	if err := vox.ValidateWithCustomVoice("我的克隆声", "wav", 1.0, false, false, func(string) (CustomVoiceSpec, bool, error) {
		return CustomVoiceSpec{}, false, dbErr
	}); !errors.Is(err, dbErr) {
		t.Fatalf("自定义音色查询错误必须原样透传，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("我的克隆声", "mp3", 1.0, false, false, resolver); err == nil || !strings.Contains(err.Error(), "WAV") {
		t.Fatalf("有效自定义音色搭配非 WAV 格式仍应拦截，实际 err=%v", err)
	}
	if err := vox.ValidateWithCustomVoice("我的克隆声", "wav", 1.5, false, false, resolver); err == nil || !strings.Contains(err.Error(), "语速") {
		t.Fatalf("VoxCPM2 有效自定义音色搭配不支持语速仍应拦截，实际 err=%v", err)
	}
}
