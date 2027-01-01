package catalog

import (
	"strings"
	"testing"
)

// TestS65CatalogFixesAndModelAudit12 回归验证 S65 目录与音频控制层修复：
// 1. P1-058 / A23-01 & P2-046 / A19-04：ValidateRequest 统一纳入 instructions 校验，阻断不支持指令模型静默吞参数；
// 2. P2-053 / A23-05：CosyVoice3 移除了 voice="description"，拒绝无参考录音的任意描述文本；
// 3. P2-054 / A23-06：ValidateInferenceSteps 兼容 MiniMax-H3 短名与组织前缀镜像仓；
// 4. M-AUD-12：ACE-Music/Ace-Step1.5 规范仓名（含新旧兼容）、Kandinsky-5.0 忽略冗余权重、SDXL-Turbo 去除无效 *.bin、WorkflowSpec.TrustRemoteCode 解析与导出、ExpectedBuiltinCount==74（v2.2.67 扩容 3 款 Muse Glimmer 1.5）。
func TestS65CatalogFixesAndModelAudit12(t *testing.T) {
	if ExpectedBuiltinCount != 144 {
		t.Fatalf("ExpectedBuiltinCount 应为 144，实际=%d", ExpectedBuiltinCount)
	}
	cat := MustLoad()
	if got := cat.Len(); got != ExpectedBuiltinCount {
		t.Fatalf("内置模型总数必须与 ExpectedBuiltinCount(%d) 严格一致，实际=%d", ExpectedBuiltinCount, got)
	}

	// 1. P1-058 & P2-046：ValidateRequest 统一拦截不支持指令的模型携带 instructions
	kokoro := BuiltinAudioControls("hexgrad/Kokoro-82M")
	if err := kokoro.ValidateRequest("af_heart", "wav", 1.0, false, false, "请用四川话温柔朗读", nil); err == nil || !strings.Contains(err.Error(), "instructions") {
		t.Fatalf("Kokoro-82M 不支持 instructions，ValidateRequest 必须报错拒绝，实际 err=%v", err)
	}
	if err := kokoro.ValidateRequest("af_heart", "wav", 1.0, false, false, "", nil); err != nil {
		t.Fatalf("Kokoro-82M 省略 instructions 应放行，实际 err=%v", err)
	}

	// 2. P2-053：CosyVoice3 必须拒收无参考录音的自由描述文本，仅允许默认占位或克隆音色 + 合法 instructions
	cosy := BuiltinAudioControls("FunAudioLLM/Fun-CosyVoice3-0.5B-2512")
	if err := cosy.ValidateRequest("温柔女声四川话", "wav", 1.0, false, false, "用四川话读", nil); err == nil {
		t.Fatal("CosyVoice3 不得再把任意自由描述文本作为合法 voice 放行")
	}
	if err := cosy.ValidateRequest("alloy", "wav", 1.0, false, false, "用四川话读", nil); err != nil {
		t.Fatalf("CosyVoice3 合法默认占位 + instructions 应放行，实际 err=%v", err)
	}

	// 3. P2-054：ValidateInferenceSteps 剥离组织前缀校验 MiniMax-H3
	for _, name := range []string{"MiniMax-H3", "MiniMaxAI/MiniMax-H3", "my-mirror/MiniMax-H3"} {
		if err := ValidateInferenceSteps(name, 1); err == nil {
			t.Errorf("模型 %s steps=1 应被拦截", name)
		}
		if err := ValidateInferenceSteps(name, 2); err != nil {
			t.Errorf("模型 %s steps=2 应放行，实际 err=%v", name, err)
		}
	}

	// 4. M-AUD-12：目录规范仓名、ignore_patterns 与 TrustRemoteCode
	ace, ok := cat.Get("model-acestep-1.5")
	if !ok {
		t.Fatal("内置目录缺少 model-acestep-1.5")
	}
	if ace.ModelRepo != "ACE-Music/Ace-Step1.5" || ace.Workflow.ModelID != "ACE-Music/Ace-Step1.5" {
		t.Fatalf("ACE-Step 1.5 应更新为规范仓名 ACE-Music/Ace-Step1.5，实际 repo=%q wf=%q", ace.ModelRepo, ace.Workflow.ModelID)
	}
	if !BuiltinAudioControls("ACE-Music/Ace-Step1.5").Steps || !BuiltinAudioControls("ACE-Step/Ace-Step1.5").Steps {
		t.Fatal("AudioControls 应同时兼容新旧 ACE-Step1.5 仓库名")
	}

	kand, ok := cat.Get("model-kandinsky5-t2v-lite")
	if !ok {
		t.Fatal("内置目录缺少 model-kandinsky5-t2v-lite")
	}
	joinedKandAllow := strings.Join(kand.Workflow.AllowPatterns, ",")
	if !strings.Contains(joinedKandAllow, "model/kandinsky5lite_t2v_distilled16steps_5s.safetensors") {
		t.Errorf("Kandinsky-5.0 升级 ComfyUI 后应通过 allow_patterns 精确锁定 16 步蒸馏权重，实际 %v", kand.Workflow.AllowPatterns)
	}

	sdxl, ok := cat.Get("model-sdxl-turbo")
	if !ok {
		t.Fatal("内置目录缺少 model-sdxl-turbo")
	}
	for _, pat := range sdxl.Workflow.IgnorePatterns {
		if pat == "*.bin" {
			t.Fatalf("SDXL-Turbo 应清理无效的 *.bin 忽略规则，实际 %v", sdxl.Workflow.IgnorePatterns)
		}
	}

	chatter, ok := cat.Get("model-chatterbox-mtl")
	if !ok {
		t.Fatal("内置目录缺少 model-chatterbox-mtl")
	}
	for _, pkg := range chatter.Workflow.Packages {
		if pkg == "chatterbox-tts" {
			t.Fatalf("Chatterbox 初始 packages 不得再裸列 chatterbox-tts（需交由 AUDIO_ENV_SETUP 先装 Blackwell CUDA torch），实际 %v", chatter.Workflow.Packages)
		}
	}
	// LIVE-BUG-05（S90 升级裁剪）：ChatterboxMultilingualTTS v3 必需 ve.pt / s3gen.pt / t3_mtl23ls_v3.safetensors / conds.pt 绝不得被误排，冗余 v2 权重跳过省 2.0 GiB
	chatterIgn := strings.Join(chatter.Workflow.IgnorePatterns, ",")
	for _, mustKeep := range []string{"ve.pt", "s3gen.pt", "t3_mtl23ls_v3.safetensors", "conds.pt"} {
		for _, pat := range chatter.Workflow.IgnorePatterns {
			if pat == mustKeep {
				t.Fatalf("LIVE-BUG-05：Chatterbox 多语言版必需文件 %s 不得出现在 ignore_patterns 中（当前=%s）", mustKeep, chatterIgn)
			}
		}
	}
	for _, mustSkip := range []string{"s3gen.safetensors", "t3_cfg.safetensors", "ve.safetensors", "t3_23lang.safetensors", "t3_mtl23ls_v2.safetensors"} {
		if !strings.Contains(chatterIgn, mustSkip) {
			t.Errorf("LIVE-BUG-05：Chatterbox 应继续跳过英文版或冗余副本 %s（当前=%s）", mustSkip, chatterIgn)
		}
	}

	// 验证 WorkflowSpec.TrustRemoteCode 支持 YAML 解析与 ToMap 输出
	yamlSrc := "models:\n  - id: \"test-trc\"\n    name: \"TRC\"\n    category: \"llm\"\n    workflow:\n      engine: \"vllm\"\n      model_id: \"org/trc\"\n      port: 8000\n      health_path: \"/health\"\n      trust_remote_code: true\n"
	parsed, err := parseModelsYAML(yamlSrc, "test.yaml")
	if err != nil || len(parsed) != 1 || !parsed[0].Workflow.TrustRemoteCode {
		t.Fatalf("YAML 解析 trust_remote_code 失败：err=%v parsed=%+v", err, parsed)
	}
	if v, _ := parsed[0].Workflow.ToMap()["trust_remote_code"].(bool); !v {
		t.Fatalf("WorkflowSpec.ToMap 未输出 trust_remote_code=true: %+v", parsed[0].Workflow.ToMap())
	}
}
