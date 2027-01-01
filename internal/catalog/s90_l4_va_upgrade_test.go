package catalog

import (
	"bytes"
	"math"
	"slices"
	"strings"
	"testing"
)

// TestS90L4VideoAndAudioCatalogUpgrade 全面验证第二阶段视频与语音目录全量升级：
// 1. 136 款总量、13 份纯 LF 零 BOM 清单（均 <= 495 行）、video=11 / audio=30 精确分布；
// 2. 11 款视频配方（4 款大卡专属修正 + 4 款 L4 ComfyUI 极速就地升级 + 3 款 T1 L4 视频旗舰）；
// 3. 30 款音频配方（实证参数/显存/冗余裁剪/换仓/许可纠偏 + audio_l4_plus.yaml 3 款 Apache-2.0 旗舰）；
// 4. audio_controls.go 全 30 款音频能力矩阵（含 9 款 SGLang Omni 禁用 lora_id/steps 与 6 款 ASR 转写矩阵）；
// 5. 启动期强守卫对缺失许可警示、SGLang 虚标 fp8 与 L4 悬崖区/NVFP4 的反向拦截。
func TestS90L4VideoAndAudioCatalogUpgrade(t *testing.T) {
	if ExpectedBuiltinCount != 144 {
		t.Fatalf("ExpectedBuiltinCount 应为 144，实际=%d", ExpectedBuiltinCount)
	}
	cat, err := Load()
	if err != nil {
		t.Fatalf("加载 144 款内置模型清单失败: %v", err)
	}
	if cat.Len() != 144 {
		t.Fatalf("内置模型总数应为 144，实际=%d", cat.Len())
	}

	// 1. 核验全部 14 份内嵌 YAML 文件：纯 LF、零 BOM、<= 495 行
	files, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌 YAML 失败: %v", err)
	}
	if len(files) != 14 {
		t.Fatalf("预期 14 份内嵌 YAML 清单，实际 %d 份", len(files))
	}
	for name, raw := range files {
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("清单 %s 包含非法 UTF-8 BOM", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("清单 %s 包含非法 CR 回车符", name)
		}
		lines := bytes.Count(raw, []byte("\n"))
		if lines > 495 {
			t.Errorf("清单 %s 行数 %d 超出 495 行预算红线", name, lines)
		}
	}

	videos := cat.ByCategory(string(CategoryVideo))
	audios := cat.ByCategory(string(CategoryAudio))
	if len(videos) != 11 || len(audios) != 30 {
		t.Fatalf("视频与音频分类数量不符：期望 video=11 audio=30，实际 video=%d audio=%d", len(videos), len(audios))
	}

	// 2. 核验 4 款大卡专属视频模型修正
	h3, _ := cat.Get("model-minimax-h3")
	if h3.DefaultGPU != "G4-Blackwell-96GB" || h3.Workflow.L4TierStatus != "large_gpu_only" ||
		h3.MinFrames < 124 || h3.Workflow.Frames < 124 || !h3.HasAudio ||
		strings.TrimSpace(h3.Workflow.LicenseWarning) == "" {
		t.Errorf("model-minimax-h3 大卡专属/帧数/音轨/许可警示不符: %+v", h3)
	}
	ltx25, _ := cat.Get("model-ltx25-diffusers")
	if ltx25.DefaultGPU != "A100-80GB" || ltx25.Workflow.L4TierStatus != "large_gpu_only" ||
		ltx25.ParamsB != 22 || ltx25.Workflow.Steps != 8 ||
		!strings.Contains(ltx25.Workflow.LicenseWarning, "1000 万美元") {
		t.Errorf("model-ltx25-diffusers 22B/8步/大卡专属/许可警示不符: params=%.1f steps=%d warn=%q",
			ltx25.ParamsB, ltx25.Workflow.Steps, ltx25.Workflow.LicenseWarning)
	}
	for _, bigVid := range []string{"model-wan22-t2v-a14b", "model-helios-distilled"} {
		m, _ := cat.Get(bigVid)
		if m.DefaultGPU != "A100-80GB" || m.Workflow.L4TierStatus != "large_gpu_only" || m.LicenseName != "Apache-2.0" {
			t.Errorf("大卡视频 %s 配置异常: gpu=%q tier=%q lic=%q", bigVid, m.DefaultGPU, m.Workflow.L4TierStatus, m.LicenseName)
		}
	}

	// 3. 核验 7 款 L4 视频配方（4 款 ComfyUI 就地升级 + 3 款新增 T1 旗舰）
	type wantL4Video struct {
		repo         string
		pipelineKind string
		quant        string
		vram         float64
		disk         float64
		steps        int
		resolution   string
		fps          int
		allowCount   int
		auxCount     int
		fixedSigmas  string
		needWarn     bool
		fastFP8      string
	}
	const ltxSigmas = "1.0,0.9937,0.9875,0.9812,0.975,0.9094,0.725,0.4219,0.0"
	l4Videos := map[string]wantL4Video{
		"model-wan22-ti2v-5b": {
			"Comfy-Org/Wan-2.2", "comfy_wan22_5b", "fp16_4step",
			16.0, 20, 4, "832x480", 24, 3, 1, "", false, "",
		},
		"model-kandinsky5-t2v-lite": {
			"kandinskylab/Kandinsky-5.0-T2V-Lite-distilled16steps-5s", "comfy_kandinsky5_lite", "bf16_16step",
			15.5, 16, 16, "768x512", 24, 1, 3, "", false, "",
		},
		"model-ltx-video-2b": {
			"Lightricks/LTX-Video", "comfy_ltx_video_2b", "bf16_distilled_8step",
			12.0, 13, 8, "768x512", 24, 1, 1, ltxSigmas, true, "",
		},
		"model-wan21-t2v-13b": {
			"Comfy-Org/Wan-2.1", "comfy_wan21_13b", "bf16_4step",
			11.5, 11, 4, "832x480", 16, 3, 1, "", false, "",
		},
		"model-wan22-t2v-a14b-l4-4step": {
			"Comfy-Org/Wan-2.2", "comfy_wan22_a14b_4step", "fp8_4step",
			19.0, 38, 4, "832x480", 16, 6, 0, "", false, "on",
		},
		"model-hunyuan-video-15-l4": {
			"Comfy-Org/Hunyuan-Video-1.5", "comfy_hunyuan15_4step", "fp16_4step",
			19.5, 31, 4, "848x480", 24, 5, 0, "", true, "",
		},
		"model-ltx-video-13b-distilled": {
			"Lightricks/LTX-Video", "comfy_ltx_video_13b", "fp8_distilled_8step",
			18.5, 23, 8, "768x512", 24, 1, 1, ltxSigmas, true, "on",
		},
	}
	for id, w := range l4Videos {
		m, ok := cat.Get(id)
		if !ok {
			t.Fatalf("缺少 L4 视频配方 %s", id)
		}
		if m.DefaultGPU != "L4-24GB" || m.ModelRepo != w.repo || m.Workflow.PipelineKind != w.pipelineKind ||
			m.DefaultQuant != w.quant || m.Workflow.QuantTag != w.quant ||
			math.Abs(m.EstimatedVRAMGB-w.vram) > 1e-6 || math.Abs(m.EstimatedDiskGB-w.disk) > 1e-6 ||
			m.Workflow.Steps != w.steps || m.Workflow.GuidanceScale != "1.0" ||
			m.Workflow.Resolution != w.resolution || m.Workflow.Frames != 49 || m.Workflow.FPS != w.fps ||
			m.Workflow.SageAttention != "on" || m.Workflow.VAETiling != "on" || m.Workflow.TeaCache != "off" ||
			m.Workflow.L4SpeedSource != "measured" || !strings.Contains(m.Workflow.L4SpeedLabel, "Colab L4 实测") || m.Workflow.GatedAccess {
			t.Errorf("L4 视频配方 %s 核心配置偏差: repo=%q kind=%q quant=%q vram=%.1f disk=%.1f steps=%d gs=%q res=%q frames=%d fps=%d sage=%q vae=%q tea=%q src=%q gated=%v",
				id, m.ModelRepo, m.Workflow.PipelineKind, m.DefaultQuant, m.EstimatedVRAMGB, m.EstimatedDiskGB,
				m.Workflow.Steps, m.Workflow.GuidanceScale, m.Workflow.Resolution, m.Workflow.Frames, m.Workflow.FPS,
				m.Workflow.SageAttention, m.Workflow.VAETiling, m.Workflow.TeaCache, m.Workflow.L4SpeedSource, m.Workflow.GatedAccess)
		}
		if len(m.Workflow.AllowPatterns) != w.allowCount || len(m.Workflow.AuxRepos) != w.auxCount {
			t.Errorf("L4 视频配方 %s 文件集合条目数不符: allow=%v aux=%v", id, m.Workflow.AllowPatterns, m.Workflow.AuxRepos)
		}
		if m.Workflow.FixedSigmas != w.fixedSigmas {
			t.Errorf("L4 视频配方 %s fixed_sigmas 不符: got=%q want=%q", id, m.Workflow.FixedSigmas, w.fixedSigmas)
		}
		if w.fastFP8 != "" && m.Workflow.FastFP8Matmul != w.fastFP8 {
			t.Errorf("L4 视频配方 %s fast_fp8_matmul 不符: got=%q want=%q", id, m.Workflow.FastFP8Matmul, w.fastFP8)
		}
		if w.needWarn && strings.TrimSpace(m.Workflow.LicenseWarning) == "" {
			t.Errorf("L4 视频配方 %s 必须声明非空 license_warning", id)
		}
	}

	// 核验 Wan2.2 5B 严禁混用 Wan2.1 VAE，且挂 FastWan LoRA
	wan5b, _ := cat.Get("model-wan22-ti2v-5b")
	if !slices.Contains(wan5b.Workflow.AllowPatterns, "split_files/vae/wan2.2_vae.safetensors") ||
		slices.Contains(wan5b.Workflow.AllowPatterns, "split_files/vae/wan_2.1_vae.safetensors") {
		t.Errorf("model-wan22-ti2v-5b 必须绑定 48 通道 wan2.2_vae.safetensors，实际 %v", wan5b.Workflow.AllowPatterns)
	}

	// 4. 核验音频实证校准与 3 款 audio_l4_plus.yaml 新旗舰（15 款已实测标 measured，其余 15 款未测严禁虚标）
	measuredAudios := map[string]bool{
		"model-faster-whisper-large-v3-turbo": true,
		"model-zonos3-mini":                   true,
		"model-ming-30-tts":                   true,
		"model-voxcpm2-l4":                    true,
		"model-fish-s2-pro":                   true,
		"model-qwen3-tts-l4":                  true,
		"model-qwen3-tts-06b-l4":              true,
		"model-dots-tts-mf":                   true,
		"model-cosyvoice3-l4":                 true,
		"model-kokoro-82m":                    true,
		"model-acestep-1.5-xl-turbo":          true,
		"model-yue2-3b":                       true,
		"model-fun-asr-nano-2512":             true,
		"model-funasr-sensevoice-small":       true,
		"model-qwen3-asr-1.7b":                true,
	}
	for _, a := range audios {
		wantSrc := "estimated"
		if measuredAudios[a.ID] {
			wantSrc = "measured"
		}
		if a.Workflow.L4SpeedSource != wantSrc {
			t.Errorf("音频配方 %s 速度来源不符: got=%q want=%q", a.ID, a.Workflow.L4SpeedSource, wantSrc)
		}
		if wantSrc == "measured" && !strings.Contains(a.Workflow.L4SpeedLabel, "Colab L4 实测") {
			t.Errorf("已实测音频配方 %s 速度标签应包含 Colab L4 实测口径，实际=%q", a.ID, a.Workflow.L4SpeedLabel)
		}
	}

	// 假 FP8 清零与显存/默认并发校准（与 multimodal_sglang_launch.sh L4 默认值严格一致）
	for _, sgl := range []struct {
		id      string
		vram    float64
		maxSeqs int
	}{
		{"model-voxcpm2-l4", 13.0, 8},
		{"model-qwen3-tts-l4", 12.0, 8},
		{"model-cosyvoice3-l4", 12.0, 8},
	} {
		m, _ := cat.Get(sgl.id)
		if m.DefaultQuant != "bf16" || m.Workflow.Quantization != "bf16" ||
			m.EstimatedVRAMGB != sgl.vram || m.Workflow.MaxNumSeqs != sgl.maxSeqs {
			t.Errorf("SGLang 配方 %s 实证校准不符: quant=%q/%q vram=%.1f seqs=%d",
				sgl.id, m.DefaultQuant, m.Workflow.Quantization, m.EstimatedVRAMGB, m.Workflow.MaxNumSeqs)
		}
		for _, p := range m.ExtractedParams {
			if p.Key == "max_num_seqs" && p.Default != sgl.maxSeqs {
				t.Errorf("SGLang 配方 %s extracted_params.max_num_seqs 默认值应与 workflow 一致(%d)，实际=%v", sgl.id, sgl.maxSeqs, p.Default)
			}
		}
	}
	cosyL4, _ := cat.Get("model-cosyvoice3-l4")
	if !strings.Contains(cosyL4.Description, "整句声码") {
		t.Errorf("model-cosyvoice3-l4 描述应诚实注明流匹配整句声码特性: %s", cosyL4.Description)
	}

	// 许可纠偏与警示
	drama, _ := cat.Get("model-drama-3-int4")
	if !strings.Contains(drama.Workflow.LicenseWarning, "50万美元") || !strings.Contains(drama.Workflow.LicenseWarning, "托管") {
		t.Errorf("model-drama-3-int4 缺少社区商用与禁托管 API 许可警示: %q", drama.Workflow.LicenseWarning)
	}
	idx25, _ := cat.Get("model-indextts-2.5")
	if idx25.LicenseName != "Bilibili-Model-License" || strings.TrimSpace(idx25.Workflow.LicenseWarning) == "" {
		t.Errorf("model-indextts-2.5 许可证更正或警示缺失: lic=%q warn=%q", idx25.LicenseName, idx25.Workflow.LicenseWarning)
	}
	sv, _ := cat.Get("model-funasr-sensevoice-small")
	if !strings.Contains(sv.Description, "fsmn-vad") || !strings.Contains(sv.Workflow.LicenseWarning, "2026-12-28") {
		t.Errorf("model-funasr-sensevoice-small 应同步 2026-12-28 商用放行条款与 fsmn-vad 切分: desc=%q warn=%q",
			sv.Description, sv.Workflow.LicenseWarning)
	}

	// 冗余裁剪、换仓与参数量纠偏
	zonos, _ := cat.Get("model-zonos3-mini")
	for _, mustSkip := range []string{"lm/zonos3_mini/*", "autoencoder/heads/keep2_plain/*"} {
		if !slices.Contains(zonos.Workflow.IgnorePatterns, mustSkip) {
			t.Errorf("model-zonos3-mini 缺少冗余忽略模式 %s: %v", mustSkip, zonos.Workflow.IgnorePatterns)
		}
	}
	for _, mustKeep := range []string{"autoencoder/generator.pt", "autoencoder/heads/full_mr/*", "autoencoder/teacher/*"} {
		if slices.Contains(zonos.Workflow.IgnorePatterns, mustKeep) {
			t.Errorf("model-zonos3-mini 严禁误删真实加载权重 %s", mustKeep)
		}
	}

	aceXL, _ := cat.Get("model-acestep-1.5-xl-turbo")
	if aceXL.ModelRepo != "ACE-Music/acestep-v15-xl-turbo-diffusers" ||
		aceXL.Workflow.PipelineKind != "acestep15_xl_turbo_diffusers" ||
		aceXL.DefaultQuant != "bf16" || aceXL.EstimatedVRAMGB != 15.0 || aceXL.EstimatedDiskGB != 13 ||
		aceXL.Workflow.L4SpeedSource != "measured" {
		t.Errorf("model-acestep-1.5-xl-turbo 换仓 Diffusers BF16 全家桶配置偏差: %+v", aceXL)
	}

	yue2, _ := cat.Get("model-yue2-3b")
	if yue2.ParamsB != 3.63 || yue2.EstimatedVRAMGB != 15.5 || len(yue2.Workflow.AuxRepos) != 5 ||
		!slices.Contains(yue2.Workflow.AuxRepos, "m-a-p/YuE2-Vae::model.safetensors") {
		t.Errorf("model-yue2-3b 参数/显存/YuE2-Vae aux_repos 配置偏差: params=%.2f vram=%.1f aux=%v",
			yue2.ParamsB, yue2.EstimatedVRAMGB, yue2.Workflow.AuxRepos)
	}

	for id, wantParams := range map[string]float64{
		"model-minimax-music3":    11.2,
		"model-minimax-music3-l4": 11.2,
		"model-qwen3-asr-1.7b":    2.04,
		"model-qwen3-asr-0.6b":    0.78,
		"model-ming-30-tts":       1.48,
		"model-moss-tts-v1.5":     8.49,
	} {
		m, _ := cat.Get(id)
		if math.Abs(m.ParamsB-wantParams) > 1e-6 {
			t.Errorf("模型 %s params_b 纠偏不符: got=%.2f want=%.2f", id, m.ParamsB, wantParams)
		}
	}
	mmL4, _ := cat.Get("model-minimax-music3-l4")
	if mmL4.DefaultQuant != "bf16_offload" || mmL4.Workflow.QuantTag != "bf16_offload" {
		t.Errorf("model-minimax-music3-l4 必须更正为 bf16_offload（删假 int8），实际 %q / %q", mmL4.DefaultQuant, mmL4.Workflow.QuantTag)
	}
	omni, _ := cat.Get("model-omnivoice")
	if strings.Contains(omni.Name, "423万") || !strings.Contains(omni.Workflow.VRAMLedger, "3.04 GiB") {
		t.Errorf("model-omnivoice 应去除过时下载量并校准 3.04 GiB 口径: name=%q ledger=%q", omni.Name, omni.Workflow.VRAMLedger)
	}
	fw, _ := cat.Get("model-faster-whisper-large-v3-turbo")
	foundComputeType := false
	for _, p := range fw.ExtractedParams {
		if p.Key == "compute_type" && p.Default == "float16" && slices.Contains(p.Options, "float16") && slices.Contains(p.Options, "int8_float16") {
			foundComputeType = true
		}
	}
	if !foundComputeType {
		t.Errorf("model-faster-whisper-large-v3-turbo 应暴露 compute_type (float16/int8_float16) 参数: %+v", fw.ExtractedParams)
	}

	// 核验 audio_l4_plus.yaml 新增 3 款 Apache-2.0 免门禁旗舰
	funASR, ok := cat.Get("model-fun-asr-nano-2512")
	if !ok || funASR.ModelRepo != "FunAudioLLM/Fun-ASR-Nano-2512-hf" || funASR.ParamsB != 0.83 ||
		funASR.EstimatedVRAMGB != 3.5 || funASR.EstimatedDiskGB != 4 || funASR.LicenseName != "Apache-2.0" ||
		funASR.Workflow.Engine != string(EngineAudioServer) || funASR.Workflow.PipelineKind != "fun_asr_nano" ||
		funASR.Protocol() != ProtocolAudioTranscriptions || funASR.Workflow.CoResidentGroup != "asr" {
		t.Errorf("model-fun-asr-nano-2512 声明偏差: ok=%v spec=%+v", ok, funASR)
	}
	dots, ok := cat.Get("model-dots-tts-mf")
	if !ok || dots.ModelRepo != "dots-studio/dots.tts-mf" || dots.ParamsB != 2.2 ||
		dots.EstimatedVRAMGB != 16.0 || dots.EstimatedDiskGB != 8 || dots.LicenseName != "Apache-2.0" ||
		dots.Workflow.PipelineKind != "dots_tts_sglang_omni" || dots.Workflow.AudioBackend != "sglang-omni" ||
		dots.Workflow.MaxNumSeqs != 8 || dots.DefaultQuant != "bf16" || dots.Workflow.CoResidentGroup != "tts" ||
		!strings.Contains(dots.Description, "0.30") || !strings.Contains(dots.Description, "0.26") {
		t.Errorf("model-dots-tts-mf 声明偏差: ok=%v spec=%+v", ok, dots)
	}
	q06, ok := cat.Get("model-qwen3-tts-06b-l4")
	if !ok || q06.ModelRepo != "Qwen/Qwen3-TTS-12Hz-0.6B-Base" || q06.ParamsB != 0.92 ||
		q06.EstimatedVRAMGB != 10.5 || q06.EstimatedDiskGB != 5 || q06.LicenseName != "Apache-2.0" ||
		q06.Workflow.PipelineKind != "qwen3_tts_06b_sglang_omni" || q06.Workflow.AudioBackend != "sglang-omni" ||
		q06.Workflow.MaxNumSeqs != 12 || q06.DefaultQuant != "bf16" || q06.Workflow.CoResidentGroup != "tts" {
		t.Errorf("model-qwen3-tts-06b-l4 声明偏差: ok=%v spec=%+v", ok, q06)
	}
	for _, p := range q06.ExtractedParams {
		if p.Key == "max_num_seqs" && p.Default != 12 {
			t.Errorf("model-qwen3-tts-06b-l4 extracted_params.max_num_seqs 应为 12，实际=%v", p.Default)
		}
	}
}

// TestS90AudioControls30ModelsAndSGLangOmniMatrix 全面验证全部 30 款音频模型能力矩阵，
// 特别确认 9 款 SGLang Omni 模型强制禁用 lora_id 与 steps、保留真实参考音克隆能力，且不影响原生 T4 单路档。
func TestS90AudioControls30ModelsAndSGLangOmniMatrix(t *testing.T) {
	cat := MustLoad()
	audios := cat.ByCategory(string(CategoryAudio))
	if len(audios) != 30 {
		t.Fatalf("音频总数应为 30，实际 %d", len(audios))
	}

	asrCount, synthCount, sglCount := 0, 0, 0
	loraVoice := CustomVoiceSpec{Name: "我的训练声", Kind: "lora", TrainModel: "voxcpm2"}
	cloneVoice := CustomVoiceSpec{Name: "我的参考声", Kind: "clone"}

	for _, spec := range audios {
		if spec.Protocol() == ProtocolAudioTranscriptions {
			asrCount++
			asrCtrl := BuiltinASRControlsForSpec(spec)
			if !asrCtrl.Known || asrCtrl.Engine == "" {
				t.Errorf("ASR 配方 %s 未命中 BuiltinASRControlsForSpec: %+v", spec.ID, asrCtrl)
			}
			continue
		}
		synthCount++
		ctrl := BuiltinAudioControlsForSpec(spec)
		if !ctrl.IsKnown() {
			t.Errorf("合成/音乐配方 %s 未命中 BuiltinAudioControlsForSpec", spec.ID)
		}
		if IsSGLangOmniAudioBackend(spec.Workflow.AudioBackend, spec.Workflow.PipelineKind) {
			sglCount++
			if !ctrl.SGLangOmni || ctrl.TrainFamily != "" || ctrl.Steps {
				t.Errorf("SGLang Omni 配方 %s 必须禁用 TrainFamily 与 Steps，实际 %+v", spec.ID, ctrl)
			}
			if err := ctrl.ValidateCustomVoice(loraVoice); err == nil || !strings.Contains(err.Error(), "SGLang Omni") {
				t.Errorf("SGLang Omni 配方 %s 必须拒绝 lora 训练音色并给出中文指引，实际 err=%v", spec.ID, err)
			}
		}
	}
	if asrCount != 6 || synthCount != 24 || sglCount != 9 {
		t.Fatalf("音频矩阵分布异常：期望 asr=6 synth=24 sglang=9，实际 asr=%d synth=%d sglang=%d", asrCount, synthCount, sglCount)
	}

	// 同仓双轨区分：原生 T4 VoxCPM2 保留 lora_id/steps，L4 SGLang 档禁用 lora_id/steps 但保留克隆
	voxT4, _ := cat.Get("model-voxcpm2")
	voxL4, _ := cat.Get("model-voxcpm2-l4")
	ctrlT4 := BuiltinAudioControlsForSpec(voxT4)
	ctrlL4 := BuiltinAudioControlsForSpec(voxL4)
	if ctrlT4.TrainFamily != "voxcpm2" || !ctrlT4.Steps || !ctrlT4.Clone {
		t.Errorf("原生 T4 VoxCPM2 应保留 lora_id/steps/clone: %+v", ctrlT4)
	}
	if ctrlL4.TrainFamily != "" || ctrlL4.Steps || !ctrlL4.Clone || !ctrlL4.NativeStream {
		t.Errorf("L4 SGLang VoxCPM2 应禁用 lora_id/steps 且支持克隆与原生流式: %+v", ctrlL4)
	}
	if err := ctrlL4.ValidateCustomVoice(cloneVoice); err != nil {
		t.Errorf("L4 SGLang VoxCPM2 应允许参考音克隆: %v", err)
	}

	// Qwen3-TTS 1.7B CustomVoice L4 不支持克隆也不支持 lora_id；0.6B Base L4 支持克隆且不支持 lora_id
	q17L4, _ := cat.Get("model-qwen3-tts-l4")
	q06L4, _ := cat.Get("model-qwen3-tts-06b-l4")
	c17 := BuiltinAudioControlsForSpec(q17L4)
	c06 := BuiltinAudioControlsForSpec(q06L4)
	if c17.Clone || c17.TrainFamily != "" || !c17.AcceptsVoice("vivian") {
		t.Errorf("model-qwen3-tts-l4 能力异常: %+v", c17)
	}
	if !c06.Clone || c06.TrainFamily != "" || !c06.NativeStream {
		t.Errorf("model-qwen3-tts-06b-l4 能力异常: %+v", c06)
	}

	// dots.tts-mf 要求参考文本且原生流式；cosyvoice3-l4 整句声码 NativeStream=false
	dotsSpec, _ := cat.Get("model-dots-tts-mf")
	cDots := BuiltinAudioControlsForSpec(dotsSpec)
	if !cDots.Clone || !cDots.RequiresRefText || !cDots.NativeStream {
		t.Errorf("model-dots-tts-mf 能力异常: %+v", cDots)
	}
	cosyL4Spec, _ := cat.Get("model-cosyvoice3-l4")
	cCosyL4 := BuiltinAudioControlsForSpec(cosyL4Spec)
	if !cCosyL4.Clone || !cCosyL4.Instructions || cCosyL4.NativeStream {
		t.Errorf("model-cosyvoice3-l4 应诚实标 NativeStream=false 且保留克隆/方言指令: %+v", cCosyL4)
	}

	// 新换仓 ACE-Step Diffusers 全家桶与 Fun-ASR-Nano-2512
	if !BuiltinAudioControls("ACE-Music/acestep-v15-xl-turbo-diffusers").Steps {
		t.Fatal("ACE-Music/acestep-v15-xl-turbo-diffusers 必须在 BuiltinAudioControls 中登记")
	}
	funCtrl := BuiltinASRControls("FunAudioLLM/Fun-ASR-Nano-2512-hf")
	if !funCtrl.Known || funCtrl.Engine != "fun_asr_nano" || !funCtrl.SupportsHotwords || !funCtrl.SupportsSGLangOmni {
		t.Fatalf("Fun-ASR-Nano-2512-hf ASR 能力矩阵异常: %+v", funCtrl)
	}
}

// TestS90InvariantsNegativeRejections 反向验证 S90 新增启动期强守卫（缺失许可警示、SGLang 虚标 fp8、L4 出现 nvfp4）均可真实拦截。
func TestS90InvariantsNegativeRejections(t *testing.T) {
	cloneCatalog := func() *Catalog {
		src := MustLoad()
		models := src.All()
		byID := make(map[string]int, len(models))
		for i, m := range models {
			byID[m.ID] = i
		}
		return &Catalog{models: models, byID: byID}
	}

	// 1. 删去 model-drama-3-int4 许可警示必拦截
	c1 := cloneCatalog()
	c1.models[c1.byID["model-drama-3-int4"]].Workflow.LicenseWarning = ""
	if err := validateBuiltinInvariants(c1); err == nil || !strings.Contains(err.Error(), "model-drama-3-int4") {
		t.Fatalf("缺失 model-drama-3-int4 license_warning 必须被拦截，实际 err=%v", err)
	}

	// 2. 删去 model-hunyuan-video-15-l4 许可警示必拦截
	c2 := cloneCatalog()
	c2.models[c2.byID["model-hunyuan-video-15-l4"]].Workflow.LicenseWarning = ""
	if err := validateBuiltinInvariants(c2); err == nil || !strings.Contains(err.Error(), "model-hunyuan-video-15-l4") {
		t.Fatalf("缺失 model-hunyuan-video-15-l4 license_warning 必须被拦截，实际 err=%v", err)
	}

	// 3. model-voxcpm2-l4 虚标 fp8 必拦截
	c3 := cloneCatalog()
	c3.models[c3.byID["model-voxcpm2-l4"]].DefaultQuant = "fp8"
	if err := validateBuiltinInvariants(c3); err == nil || !strings.Contains(err.Error(), "bf16") {
		t.Fatalf("model-voxcpm2-l4 虚标 fp8 必须被拦截，实际 err=%v", err)
	}

	// 4. L4 新视频配方混入 nvfp4 必拦截
	c4 := cloneCatalog()
	c4.models[c4.byID["model-wan22-t2v-a14b-l4-4step"]].DefaultQuant = "nvfp4"
	if err := validateBuiltinInvariants(c4); err == nil || !strings.Contains(err.Error(), "NVFP4") {
		t.Fatalf("L4 视频配方混入 nvfp4 必须被拦截，实际 err=%v", err)
	}
}
