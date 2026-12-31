package catalog

import (
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// TestS88L4ImageUpgrade25RecipesAndInvariants 全面验证第二阶段 L4 生图升级后的 25 款生图配方、
// 新增 5 款 2026 T1 L4 生图配方、3 款下放 L4 配方、存量纠偏与全部强守卫不变量。
func TestS88L4ImageUpgrade25RecipesAndInvariants(t *testing.T) {
	if ExpectedBuiltinCount != 141 {
		t.Fatalf("ExpectedBuiltinCount 应为 141，实际=%d", ExpectedBuiltinCount)
	}
	cat, err := Load()
	if err != nil {
		t.Fatalf("加载 141 款内置模型清单失败: %v", err)
	}
	images := cat.ByCategory(string(CategoryImage))
	if len(images) != 25 {
		t.Fatalf("生图配方总数应为 25 款，实际=%d 款", len(images))
	}

	// 1. 验证全部 25 款生图配方均遵守 Qwen 防黑图红线、L4 禁 NVFP4、非空引导系数与合法 aux_repos 格式。
	qwenImageCount := 0
	for _, m := range images {
		if strings.Contains(strings.ToLower(m.ID), "qwen-image") {
			qwenImageCount++
			if !strings.EqualFold(m.Workflow.SageAttention, "off") {
				t.Errorf("Qwen-Image 配方 %s 必须默认关闭 SageAttention 防黑图，实际=%q", m.ID, m.Workflow.SageAttention)
			}
		}
		if m.DefaultGPU == "L4-24GB" {
			joined := strings.ToLower(strings.Join([]string{
				m.DefaultQuant, m.Workflow.QuantTag, m.ModelRepo,
				strings.Join(m.Workflow.AllowPatterns, " "),
				strings.Join(m.Workflow.AuxRepos, " "),
			}, " "))
			if strings.Contains(joined, "nvfp4") {
				t.Errorf("L4 生图配方 %s 严禁包含 Blackwell 专有 nvfp4，实际=%q", m.ID, joined)
			}
			if m.EstimatedVRAMGB > 20.69 {
				t.Errorf("L4 生图配方 %s 显存 %.2f GiB 超出 L4 真机安全红线 20.69 GiB", m.ID, m.EstimatedVRAMGB)
			}
		}
		if strings.TrimSpace(m.Workflow.GuidanceScale) == "" {
			t.Errorf("生图配方 %s 应显式声明 workflow.guidance_scale", m.ID)
		}
		for _, aux := range m.Workflow.AuxRepos {
			parts := strings.Split(aux, "::")
			if len(parts) != 2 || !strings.Contains(parts[0], "/") || strings.TrimSpace(parts[1]) == "" {
				t.Errorf("生图配方 %s 的 aux_repos 条目格式非法: %q", m.ID, aux)
			}
		}
	}
	if qwenImageCount != 4 {
		t.Fatalf("预期命中 4 款 Qwen-Image 系列生图配方，实际=%d", qwenImageCount)
	}

	// 2. 验证新增 5 款 2026 T1 L4 生图扩展配方（image_l4_plus.yaml）。
	type wantNewL4 struct {
		repo         string
		pipelineKind string
		quant        string
		steps        int
		guidance     string
		vram         float64
		disk         float64
		gated        bool
		needWarn     bool
		auxCount     int
	}
	newFive := map[string]wantNewL4{
		"model-krea2-turbo":        {"Comfy-Org/Krea-2", "comfy_krea2_turbo", "int8_convrot", 8, "1.0", 17.5, 20, false, true, 0},
		"model-ernie-image-turbo":  {"baidu/ERNIE-Image-Turbo", "", "fp8", 8, "1.0", 15.5, 34, false, false, 0},
		"model-flux2-klein-9b-kv":  {"black-forest-labs/FLUX.2-klein-9b-kv-fp8", "comfy_flux2_klein_9b", "fp8", 4, "1.0", 18.0, 20, false, true, 2},
		"model-p-image-oss":        {"PrunaAI/P-Image-OSS-Comfy", "comfy_p_image_oss", "w4a8_int8", 8, "1.0", 19.0, 22, false, true, 0},
		"model-moss-image-kromoss": {"Comfy-Org/MOSS-Image", "comfy_moss_image", "int8_dmd_8step", 8, "1.0", 15.5, 16, false, false, 1},
	}
	for id, w := range newFive {
		m, ok := cat.Get(id)
		if !ok {
			t.Fatalf("缺少新增 L4 生图配方 %s", id)
		}
		if m.DefaultGPU != "L4-24GB" || m.Workflow.L4TierStatus != "ready" {
			t.Errorf("%s 应为 L4-24GB ready，实际 gpu=%q status=%q", id, m.DefaultGPU, m.Workflow.L4TierStatus)
		}
		if m.ModelRepo != w.repo || m.Workflow.PipelineKind != w.pipelineKind || m.DefaultQuant != w.quant ||
			m.Workflow.Steps != w.steps || m.Workflow.GuidanceScale != w.guidance ||
			m.EstimatedVRAMGB != w.vram || m.EstimatedDiskGB != w.disk || m.Workflow.GatedAccess != w.gated {
			t.Errorf("%s 核心配置偏差: repo=%q kind=%q quant=%q steps=%d gs=%q vram=%.1f disk=%.1f gated=%v",
				id, m.ModelRepo, m.Workflow.PipelineKind, m.DefaultQuant, m.Workflow.Steps,
				m.Workflow.GuidanceScale, m.EstimatedVRAMGB, m.EstimatedDiskGB, m.Workflow.GatedAccess)
		}
		if w.needWarn && strings.TrimSpace(m.Workflow.LicenseWarning) == "" {
			t.Errorf("%s 必须声明非空 license_warning", id)
		}
		if len(m.Workflow.AuxRepos) != w.auxCount {
			t.Errorf("%s 预期 %d 条 aux_repos，实际 %v", id, w.auxCount, m.Workflow.AuxRepos)
		}
	}

	// 核验 P-Image-OSS 固化 9 点 sigma 与不拉可选扩写器
	pImg, _ := cat.Get("model-p-image-oss")
	if pImg.Workflow.FixedSigmas != "1.0,0.984753,0.967905,0.951688,0.925372,0.881923,0.810083,0.528718,0.0" {
		t.Errorf("model-p-image-oss 固化 sigma 表不符: %q", pImg.Workflow.FixedSigmas)
	}
	for _, pat := range pImg.Workflow.AllowPatterns {
		if strings.Contains(pat, "prompt_upsampler") {
			t.Errorf("model-p-image-oss 默认 allow_patterns 不应拉取可选扩写器: %v", pImg.Workflow.AllowPatterns)
		}
	}

	// 3. 验证 3 款下放 L4 的既有旗舰与 5 款坚持大卡专属模型。
	for _, l4Promoted := range []struct {
		id, repo, kind, lic string
		gated               bool
		steps               int
	}{
		{"model-krea2-raw", "Comfy-Org/Krea-2", "comfy_krea2_raw", "krea-2-community-license", false, 28},
		{"model-ideogram-46-dev", "ideogram-ai/Ideogram-4.6-dev-Comfy", "comfy_ideogram_46", "ideogram-4-6-non-commercial", true, 12},
		{"model-qwen-image-21", "Comfy-Org/Qwen-Image-2.1", "comfy_qwen_image_21", "Qwen-Research", false, 25},
	} {
		m, ok := cat.Get(l4Promoted.id)
		if !ok {
			t.Fatalf("缺少模型 %s", l4Promoted.id)
		}
		if m.DefaultGPU != "L4-24GB" || m.Workflow.L4TierStatus != "ready" ||
			m.ModelRepo != l4Promoted.repo || m.Workflow.PipelineKind != l4Promoted.kind ||
			m.LicenseName != l4Promoted.lic || m.Workflow.GatedAccess != l4Promoted.gated ||
			m.Workflow.Steps != l4Promoted.steps {
			t.Errorf("下放 L4 模型 %s 升级字段不符: gpu=%q tier=%q repo=%q kind=%q lic=%q gated=%v steps=%d",
				l4Promoted.id, m.DefaultGPU, m.Workflow.L4TierStatus, m.ModelRepo,
				m.Workflow.PipelineKind, m.LicenseName, m.Workflow.GatedAccess, m.Workflow.Steps)
		}
	}
	ideo, _ := cat.Get("model-ideogram-46-dev")
	if slices.Contains(ideo.Workflow.IgnorePatterns, "assets/*") || len(ideo.Workflow.AllowPatterns) != 4 {
		t.Errorf("model-ideogram-46-dev 应删除无效 assets/* 并精确锁定 4 件套: allow=%v ignore=%v",
			ideo.Workflow.AllowPatterns, ideo.Workflow.IgnorePatterns)
	}

	// 4. 验证存量重点纠偏与提速升级点。
	h3, _ := cat.Get("model-minimax-h3-image")
	if h3.Workflow.L4TierStatus != "large_gpu_only" || !strings.Contains(h3.Description, "model-p-image-oss") || !strings.Contains(h3.Workflow.LicenseWarning, "100 万美元") {
		t.Errorf("model-minimax-h3-image 应坚持大卡专属、指引 L4 改选 P-Image-OSS 并标注营收许可警示")
	}

	flux3, _ := cat.Get("model-flux3-image-klein")
	if !strings.Contains(flux3.Workflow.VRAMLedger, "16.52 GiB") || !strings.Contains(flux3.Workflow.VRAMLedger, "17.75 GB") || flux3.Workflow.FastFP8Matmul != "off" {
		t.Errorf("model-flux3-image-klein 显存账须统一 GiB 并保留 17.75 GB 字样且关闭 fast_fp8_matmul: ledger=%q fp8=%q",
			flux3.Workflow.VRAMLedger, flux3.Workflow.FastFP8Matmul)
	}

	flux3BF16, _ := cat.Get("model-flux3-image-klein-bf16")
	if flux3BF16.Workflow.PromptUpsampler != "auto" || flux3BF16.Workflow.FastFP8Matmul != "off" {
		t.Errorf("model-flux3-image-klein-bf16 必须将 prompt_upsampler 改为 auto 且关闭 fast_fp8_matmul: %+v", flux3BF16.Workflow)
	}

	flux24b, _ := cat.Get("model-flux2-dev-4bit")
	if flux24b.EstimatedVRAMGB != 24.0 || flux24b.Workflow.L4TierStatus != "large_gpu_only" || !strings.Contains(flux24b.Workflow.VRAMLedger, "20.0 GiB") {
		t.Errorf("model-flux2-dev-4bit 显存应为 24.0 GiB 并在显存账注明 1MP 分时卸载 20.0 GiB: vram=%.1f ledger=%q",
			flux24b.EstimatedVRAMGB, flux24b.Workflow.VRAMLedger)
	}

	qwen21t, _ := cat.Get("model-qwen-image-21-turbo")
	if qwen21t.ModelRepo != "Comfy-Org/Qwen-Image-2.1" || qwen21t.Workflow.PipelineKind != "comfy_qwen_image_21_turbo" ||
		qwen21t.Workflow.EncoderOffload != "off" || !strings.Contains(qwen21t.Workflow.VRAMLedger, "0.63 GiB") ||
		qwen21t.Workflow.L4SpeedSource != "measured" {
		t.Errorf("model-qwen-image-21-turbo 核心提速升级与实测回写字段不符: %+v", qwen21t.Workflow)
	}

	qwen2512L4, _ := cat.Get("model-qwen-image-2512-l4-gguf")
	if qwen2512L4.DefaultQuant != "Q4_K_M_4step" || qwen2512L4.Workflow.Steps != 4 ||
		qwen2512L4.Workflow.BaseRepo != "Qwen/Qwen-Image-2512" ||
		qwen2512L4.Workflow.LoRAWeightName != "Qwen-Image-2512-Lightning-4steps-V1.0-bf16.safetensors" ||
		strings.Contains(qwen2512L4.Workflow.L4SpeedLabel, "直驻") {
		t.Errorf("model-qwen-image-2512-l4-gguf 4步闪电升级与过时文案清理不符: %+v", qwen2512L4.Workflow)
	}

	zTurbo, _ := cat.Get("model-z-image-turbo")
	if zTurbo.ModelRepo != "Comfy-Org/Z-Image-Turbo" || zTurbo.Workflow.PipelineKind != "comfy_z_image_turbo" ||
		zTurbo.Workflow.Steps != 8 || zTurbo.Workflow.EncoderOffload != "off" || zTurbo.Workflow.FastFP8Matmul != "on" ||
		zTurbo.Workflow.SageAttention != "on" {
		t.Errorf("model-z-image-turbo 官方 Comfy INT8 纠偏不符: %+v", zTurbo.Workflow)
	}

	zBase, _ := cat.Get("model-z-image-base")
	if zBase.Workflow.PipelineKind != "comfy_z_image" || zBase.Workflow.SageAttention != "off" ||
		zBase.Workflow.FastFP8Matmul != "on" || zBase.Workflow.L4SpeedSource != "measured" {
		t.Errorf("model-z-image-base 必须默认关闭 SageAttention 防黑图且保留 fast_fp8_matmul=on 并标记 measured: %+v", zBase.Workflow)
	}

	for _, mid := range []string{
		"model-p-image-oss", "model-moss-image-kromoss", "model-flux2-klein-9b-kv",
		"model-z-image-turbo", "model-qwen-image-21-turbo", "model-krea2-turbo",
		"model-qwen-image-21", "model-z-image-base", "model-qwen-image-2512-l4-gguf",
		"model-chroma1-hd", "model-krea2-raw",
		"model-ernie-image-turbo", "model-flux2-klein-4b", "model-ming-image-02-design",
		"model-sdxl-turbo", "model-longcat-image",
	} {
		mm, ok := cat.Get(mid)
		if !ok || mm.Workflow.L4SpeedSource != "measured" || !strings.Contains(mm.Workflow.L4SpeedLabel, "Colab L4 实测") {
			t.Errorf("真机已实测模型 %s 必须标记 measured 并包含 Colab L4 实测文案: ok=%v src=%q label=%q", mid, ok, mm.Workflow.L4SpeedSource, mm.Workflow.L4SpeedLabel)
		}
	}

	flux2k4, _ := cat.Get("model-flux2-klein-4b")
	if flux2k4.DefaultGPU != "T4-16GB" || flux2k4.Workflow.SageAttention != "auto" || flux2k4.Workflow.FastFP8Matmul != "off" {
		t.Errorf("model-flux2-klein-4b T4/L4 自适应开关修复不符: %+v", flux2k4.Workflow)
	}

	chroma, _ := cat.Get("model-chroma1-hd")
	if chroma.ModelRepo != "Comfy-Org/Chroma1-HD" || chroma.Workflow.PipelineKind != "comfy_chroma1_hd" ||
		chroma.Workflow.Steps != 26 || len(chroma.Workflow.AuxRepos) != 2 {
		t.Errorf("model-chroma1-hd 三仓 FP8 升级不符: %+v", chroma.Workflow)
	}

	sdxl, _ := cat.Get("model-sdxl-turbo")
	if sdxl.Workflow.GuidanceScale != "0.0" || sdxl.Workflow.SageAttention != "off" ||
		sdxl.Workflow.EncoderOffload != "off" || len(sdxl.Workflow.AllowPatterns) == 0 {
		t.Errorf("model-sdxl-turbo 零引导/关Sage/精准锁定 FP16 修复不符: %+v", sdxl.Workflow)
	}
	if got, ok := sdxl.Workflow.ToMap()["guidance_scale"].(string); !ok || got != "0.0" {
		t.Fatalf("WorkflowSpec.ToMap 必须原样保留合法零值 guidance_scale=\"0.0\"，实际=%#v", sdxl.Workflow.ToMap()["guidance_scale"])
	}

	ming, _ := cat.Get("model-ming-image-02-design")
	if ming.Workflow.L4SpeedSource != "measured" || !strings.Contains(ming.Workflow.L4SpeedLabel, "50~55s") ||
		!strings.Contains(ming.Workflow.VRAMLedger, "21.8 GB") || ming.Workflow.FastFP8Matmul != "off" {
		t.Errorf("model-ming-image-02-design 实测口径保护不符: %+v", ming.Workflow)
	}
}

// TestS88WorkflowExtFieldsParsingAndNegativeRejections 验证 guidance_scale、base_repo、aux_repos 的
// YAML 解析、ToMap 导出及非法格式反向拦截能力。
func TestS88WorkflowExtFieldsParsingAndNegativeRejections(t *testing.T) {
	mkFS := func(imgYAML string) fstest.MapFS {
		return fstest.MapFS{
			"models/llm.yaml":           {Data: []byte("models:\n")},
			"models/llm_l4.yaml":        {Data: []byte("models:\n")},
			"models/g4_blackwell.yaml":  {Data: []byte("models:\n")},
			"models/strata.yaml":        {Data: []byte("models:\n")},
			"models/basalt.yaml":        {Data: []byte("models:\n")},
			"models/uncensored.yaml":    {Data: []byte("models:\n")},
			"models/uncensored_l4.yaml": {Data: []byte("models:\n")},
			"models/image.yaml":         {Data: []byte(imgYAML)},
			"models/image_l4.yaml":      {Data: []byte("models:\n")},
			"models/image_l4_plus.yaml": {Data: []byte("models:\n")},
			"models/video.yaml":         {Data: []byte("models:\n")},
			"models/audio.yaml":         {Data: []byte("models:\n")},
			"models/audio_l4.yaml":      {Data: []byte("models:\n")},
			"models/audio_l4_plus.yaml": {Data: []byte("models:\n")},
		}
	}

	goodYAML := `models:
  - id: "test-img-ext"
    name: "测试扩展字段"
    category: "image"
    description: "测试"
    default_gpu: "L4-24GB"
    estimated_vram_gb: 16.0
    estimated_disk_gb: 20
    model_repo: "org/main-repo"
    supports_tuning: true
    workflow:
      engine: "diffusers-image"
      model_id: "org/main-repo"
      port: 8188
      health_path: "/health"
      guidance_scale: "0"
      base_repo: "org/base-repo"
      aux_repos: ["Comfy-Org/Flux-2-Klein-9B::split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors"]
`
	cat, err := LoadFromFS(mkFS(goodYAML), false)
	if err != nil {
		t.Fatalf("合法扩展字段 YAML 应通过校验，实际 err=%v", err)
	}
	m, ok := cat.Get("test-img-ext")
	if !ok {
		t.Fatal("未解析到 test-img-ext")
	}
	if m.Workflow.GuidanceScale != "0" || m.Workflow.BaseRepo != "org/base-repo" || len(m.Workflow.AuxRepos) != 1 {
		t.Fatalf("扩展字段解析偏差: %+v", m.Workflow)
	}
	wfMap := m.Workflow.ToMap()
	if wfMap["guidance_scale"] != "0" || wfMap["base_repo"] != "org/base-repo" {
		t.Fatalf("ToMap 未正确导出 guidance_scale/base_repo: %+v", wfMap)
	}
	if auxSlice, ok := wfMap["aux_repos"].([]string); !ok || len(auxSlice) != 1 {
		t.Fatalf("ToMap 未正确导出 aux_repos: %#v", wfMap["aux_repos"])
	}

	badCases := []struct {
		name    string
		oldStr  string
		newStr  string
		wantErr string
	}{
		{"非法非数值引导系数", `guidance_scale: "0"`, `guidance_scale: "abc"`, "guidance_scale"},
		{"负数引导系数拦截", `guidance_scale: "0"`, `guidance_scale: "-1.0"`, "guidance_scale"},
		{"超界引导系数拦截", `guidance_scale: "0"`, `guidance_scale: "99.0"`, "guidance_scale"},
		{"非法base_repo缺斜杠", `base_repo: "org/base-repo"`, `base_repo: "invalidrepo"`, "base_repo"},
		{"非法aux_repos缺双冒号", `Comfy-Org/Flux-2-Klein-9B::split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors`, `Comfy-Org/Flux-2-Klein-9B/file.safetensors`, "aux_repos"},
		{"非法aux_repos含路径穿越", `split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors`, `../secret.safetensors`, "aux_repos"},
		{"非法aux_repos绝对路径", `split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors`, `/etc/passwd`, "aux_repos"},
	}
	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			badYAML := strings.Replace(goodYAML, tc.oldStr, tc.newStr, 1)
			if _, err := LoadFromFS(mkFS(badYAML), false); err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("预期拦截包含 %q，实际 err=%v", tc.wantErr, err)
			}
		})
	}
}
