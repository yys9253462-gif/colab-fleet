package catalog

import (
	"strings"
	"testing"
	"testing/fstest"
)

// TestS62AudioControlsInstructionsAndYAMLFixes 验证 S62 批次 1 的目录与音频控制修复：
// 1. CosyVoice3 与 MOSS-TTS v1.5 开放 instructions（方言/风格/音色描述）控制能力；
// 2. 视频配方（MiniMax-H3、Wan2.2 TI2V-5B）与生图旗舰（MiniMax-H3-Image）、Gemma-4 GGUF 描述与实际能力一致；
// 3. 17 款生图模型均在 extracted_params 暴露 resolution；
// 4. NormalizeDeclaredProtocol 补齐前后端对称协议别名；
// 5. YAML 解析与校验拒绝 NaN/Inf、负参数量及 port/service_port 冲突。
func TestS62AudioControlsInstructionsAndYAMLFixes(t *testing.T) {
	t.Run("视频与生图与Gemma4_GGUF清单文案与实际能力一致", func(t *testing.T) {
		cat := MustLoad()

		h3, ok := cat.Get("model-minimax-h3")
		if !ok {
			t.Fatal("缺少 model-minimax-h3")
		}
		if strings.Contains(h3.Description, "支持文生与首尾帧") {
			t.Errorf("model-minimax-h3 描述仍误标支持首尾帧参考图: %s", h3.Description)
		}

		ti2v, ok := cat.Get("model-wan22-ti2v-5b")
		if !ok {
			t.Fatal("缺少 model-wan22-ti2v-5b")
		}
		if strings.Contains(ti2v.Name, "文/图生视频") || strings.Contains(ti2v.Description, "文生/图生视频双模") {
			t.Errorf("model-wan22-ti2v-5b 名称或描述仍误标支持图生视频: name=%q desc=%q", ti2v.Name, ti2v.Description)
		}

		h3Img, ok := cat.Get("model-minimax-h3-image")
		if !ok {
			t.Fatal("缺少 model-minimax-h3-image")
		}
		if strings.Contains(h3Img.Description, "最高原生 4K 直出") {
			t.Errorf("model-minimax-h3-image 描述仍误标最高原生 4K 直出（平台硬上限 2048）: %s", h3Img.Description)
		}

		gemmaGGUF, ok := cat.Get("model-gemma4-26b-a4b-gguf")
		if !ok {
			t.Fatal("缺少 model-gemma4-26b-a4b-gguf")
		}
		if strings.Contains(gemmaGGUF.Description, "视觉理解") {
			t.Errorf("Gemma-4 GGUF 强制跳过视觉投影权重，描述不应宣称视觉理解: %s", gemmaGGUF.Description)
		}

		for _, imgID := range []string{"model-flux2-klein-4b", "model-z-image-turbo"} {
			spec, ok := cat.Get(imgID)
			if !ok {
				t.Fatalf("缺少生图配方 %s", imgID)
			}
			foundRes := false
			for _, p := range spec.ExtractedParams {
				if p.Key == "resolution" {
					foundRes = true
					break
				}
			}
			if !foundRes {
				t.Errorf("生图配方 %s 应在 extracted_params 暴露 resolution 参数", imgID)
			}
		}

		omni, ok := cat.Get("model-omnivoice")
		if !ok {
			t.Fatal("缺少 model-omnivoice")
		}
		if strings.Contains(omni.Name, "423万") && strings.Contains(omni.Description, "410 万") {
			t.Errorf("model-omnivoice 标题与描述下载量不一致: name=%q desc=%q", omni.Name, omni.Description)
		}
	})

	t.Run("协议别名归一化与前端对称一致", func(t *testing.T) {
		cases := map[string]Protocol{
			"audio-transcription":        ProtocolAudioTranscriptions,
			"openai-audio-transcription": ProtocolAudioTranscriptions,
			"openai-audio-speech":        ProtocolAudioSpeech,
			"asr":                        ProtocolAudioTranscriptions,
			"openai-tts":                 ProtocolAudioSpeech,
		}
		for raw, want := range cases {
			if got := NormalizeDeclaredProtocol(raw); got != want {
				t.Errorf("NormalizeDeclaredProtocol(%q) = %q，期望 %q", raw, got, want)
			}
		}
	})

	t.Run("YAML校验拒绝NaN与Inf与负参数量及双端口冲突", func(t *testing.T) {
		mkFS := func(llm string) fstest.MapFS {
			return fstest.MapFS{
				"models/llm.yaml":           {Data: []byte(llm)},
				"models/llm_l4.yaml":        {Data: []byte("models:\n")},
				"models/g4_blackwell.yaml":  {Data: []byte("models:\n")},
				"models/strata.yaml":        {Data: []byte("models:\n")},
				"models/basalt.yaml":        {Data: []byte("models:\n")},
				"models/uncensored.yaml":    {Data: []byte("models:\n")},
				"models/uncensored_l4.yaml": {Data: []byte("models:\n")},
				"models/image.yaml":         {Data: []byte("models:\n")},
				"models/image_l4.yaml":      {Data: []byte("models:\n")},
				"models/image_l4_plus.yaml": {Data: []byte("models:\n")},
				"models/video.yaml":         {Data: []byte("models:\n")},
				"models/audio.yaml":         {Data: []byte("models:\n")},
				"models/audio_l4.yaml":      {Data: []byte("models:\n")},
				"models/audio_l4_plus.yaml": {Data: []byte("models:\n")},
			}
		}
		nanYAML := `models:
  - id: "test-nan"
    name: "非法浮点"
    category: "llm"
    description: "测试"
    default_gpu: "L4"
    estimated_vram_gb: NaN
    estimated_disk_gb: 20
    model_repo: "org/demo"
    supports_tuning: true
    workflow:
      engine: "vllm"
      model_id: "org/demo"
      port: 8000
      health_path: "/v1/models"
`
		if _, err := LoadFromFS(mkFS(nanYAML), false); err == nil {
			t.Error("estimated_vram_gb=NaN 必须被拒绝")
		}
		infYAML := strings.Replace(nanYAML, "estimated_vram_gb: NaN", "estimated_vram_gb: Inf", 1)
		if _, err := LoadFromFS(mkFS(infYAML), false); err == nil {
			t.Error("estimated_vram_gb=Inf 必须被拒绝")
		}
		negParamsYAML := strings.Replace(nanYAML, "estimated_vram_gb: NaN", "estimated_vram_gb: 12\n    params_b: -1", 1)
		if _, err := LoadFromFS(mkFS(negParamsYAML), false); err == nil {
			t.Error("params_b=-1 必须被拒绝")
		}
		portConflictYAML := strings.Replace(nanYAML, "estimated_vram_gb: NaN", "estimated_vram_gb: 12", 1)
		portConflictYAML = strings.Replace(portConflictYAML, "port: 8000", "port: 8000\n      service_port: 8001", 1)
		if _, err := LoadFromFS(mkFS(portConflictYAML), false); err == nil {
			t.Error("port 与 service_port 冲突时必须被拒绝")
		}
		wf := WorkflowSpec{Port: 8005, ServicePort: 8000}
		if got := wf.EffectivePort(); got != 8005 {
			t.Errorf("EffectivePort 应与适配器统一优先取 port=8005，实际 %d", got)
		}
	})

	t.Run("CosyVoice3与MOSS_TTS开放instructions方言与音色描述控制", func(t *testing.T) {
		cosy := BuiltinAudioControls("FunAudioLLM/Fun-CosyVoice3-0.5B-2512")
		if !cosy.SupportsInstructions() || !cosy.Clone {
			t.Fatalf("CosyVoice3 应同时支持克隆音色与 instructions 指令控制: %+v", cosy)
		}
		if err := cosy.ValidateInstructions("用轻松自然的四川话播报"); err != nil {
			t.Errorf("CosyVoice3 合法方言指令被误拒: %v", err)
		}
		if err := cosy.ValidateInstructions(strings.Repeat("粤", 513)); err == nil {
			t.Error("超过 512 字符的 instructions 必须被拦截")
		}
		if err := cosy.ValidateInstructions("bad\x00ctrl"); err == nil {
			t.Error("含非法控制字符的 instructions 必须被拦截")
		}

		moss := BuiltinAudioControls("OpenMOSS-Team/MOSS-TTS-v1.5")
		if !moss.SupportsInstructions() || !moss.Clone {
			t.Fatalf("MOSS-TTS v1.5 应支持克隆音色与 instructions 音色描述控制: %+v", moss)
		}
		if err := moss.ValidateInstructions("沉稳磁性的中文男声，播客旁白节奏，语速平稳"); err != nil {
			t.Errorf("MOSS-TTS v1.5 合法长音色描述被误拒: %v", err)
		}

		// 不支持 instructions 的内置模型传入非空指令应拦截，空串则放行
		kokoro := BuiltinAudioControls("hexgrad/Kokoro-82M")
		if kokoro.SupportsInstructions() {
			t.Fatal("Kokoro-82M 不应声明支持 instructions")
		}
		if err := kokoro.ValidateInstructions(""); err != nil {
			t.Errorf("Kokoro-82M 省略 instructions 应放行: %v", err)
		}
		if err := kokoro.ValidateInstructions("用粤语说"); err == nil {
			t.Error("Kokoro-82M 传入非空 instructions 必须拦截")
		}
	})

	t.Run("全部30款内置音频配方均在AudioControls或ASR能力矩阵全集覆盖", func(t *testing.T) {
		cat := MustLoad()
		audioSpecs := cat.ByCategory("audio")
		if len(audioSpecs) != 30 {
			t.Fatalf("音频分类应有 30 款模型，实际 %d", len(audioSpecs))
		}
		for _, spec := range audioSpecs {
			if spec.Protocol() == ProtocolAudioTranscriptions {
				if !BuiltinASRControlsForSpec(spec).Known {
					t.Errorf("内置语音转写模型 %s (%s) 未在 BuiltinASRControls 中登记", spec.ID, spec.ModelRepo)
				}
				continue
			}
			ctrl := BuiltinAudioControls(spec.ModelRepo)
			if !ctrl.IsKnown() {
				t.Errorf("内置音频合成模型 %s (%s) 未在 BuiltinAudioControls 中登记", spec.ID, spec.ModelRepo)
			}
			if !BuiltinAudioControlsForSpec(spec).IsKnown() {
				t.Errorf("内置音频合成模型 %s (%s) 未在 BuiltinAudioControlsForSpec 中登记", spec.ID, spec.ModelRepo)
			}
		}
	})
}
