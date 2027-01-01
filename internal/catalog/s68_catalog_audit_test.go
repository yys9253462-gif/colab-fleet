package catalog

import (
	"bytes"
	"math"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS68CatalogFull74CalibrationAndGuard 严格校验全 74 款内置模型的显存、磁盘、规范显卡档位、
// 真机物理显存安全上限（通用 92% / vLLM 90% 池）、悬崖死锁区零命中与第四章全量校准基准。
func TestS68CatalogFull74CalibrationAndGuard(t *testing.T) {
	if ExpectedBuiltinCount != 144 {
		t.Fatalf("内置模型预期总数必须保持 144，实际为 %d", ExpectedBuiltinCount)
	}
	cat, err := Load()
	if err != nil {
		t.Fatalf("加载内置模型清单失败: %v", err)
	}
	if cat.Len() != ExpectedBuiltinCount {
		t.Fatalf("内置模型总数必须为 %d，实际加载 %d", ExpectedBuiltinCount, cat.Len())
	}

	// 1. 验证五大分类精确计数，不删减既有模型 ID。
	wantCategoryCounts := map[Category]int{
		CategoryLLM:        40,
		CategoryUncensored: 38,
		CategoryImage:      25,
		CategoryVideo:      11,
		CategoryAudio:      30,
	}
	for c, want := range wantCategoryCounts {
		if got := len(cat.ByCategory(string(c))); got != want {
			t.Errorf("分类 %s 预期 %d 款，实际 %d 款", c, want, got)
		}
	}

	// 2. 收集全部云端 GPU 规范档位（来自包 A 唯一权威注册表）。
	var cloudGPUTiers []colab.GPUSpec
	canonicalCloudGPU := make(map[string]colab.GPUSpec)
	for _, spec := range colab.AllCanonicalSpecs() {
		if spec.AcceleratorKind == colab.AcceleratorKindGPU {
			cloudGPUTiers = append(cloudGPUTiers, spec)
			canonicalCloudGPU[spec.CanonicalTier] = spec
		}
	}
	if len(cloudGPUTiers) != 6 {
		t.Fatalf("预期包 A 注册表包含 6 档规范云卡，实际为 %d 档", len(cloudGPUTiers))
	}

	const eps = 1e-9

	// 3. 逐款执行物理显存、规范档位名与悬崖死锁区间强守卫。
	for _, m := range cat.All() {
		if math.IsNaN(m.EstimatedVRAMGB) || math.IsInf(m.EstimatedVRAMGB, 0) || m.EstimatedVRAMGB <= 0 {
			t.Errorf("模型 %s 预计显存必须大于 0，实际 %v", m.ID, m.EstimatedVRAMGB)
		}
		if math.IsNaN(m.EstimatedDiskGB) || math.IsInf(m.EstimatedDiskGB, 0) || m.EstimatedDiskGB <= 0 {
			t.Errorf("模型 %s 预计磁盘必须大于 0，实际 %v", m.ID, m.EstimatedDiskGB)
		}

		// 强制 default_gpu 必须为包 A LookupGPUSpec 可识别的规范云卡档位名（禁用 T4/L4 等简写）。
		spec, ok := colab.LookupGPUSpec(m.DefaultGPU)
		if !ok {
			t.Errorf("模型 %s 默认显卡 %q 未在包 A 注册表命中", m.ID, m.DefaultGPU)
			continue
		}
		if spec.AcceleratorKind != colab.AcceleratorKindGPU {
			t.Errorf("模型 %s 默认显卡 %q 非云端 GPU 档位（类别=%s）", m.ID, m.DefaultGPU, spec.AcceleratorKind)
			continue
		}
		if m.DefaultGPU != spec.CanonicalTier {
			t.Errorf("模型 %s 默认显卡 %q 未使用规范档位名 %q（禁止简写混用）", m.ID, m.DefaultGPU, spec.CanonicalTier)
		}
		if _, exists := canonicalCloudGPU[m.DefaultGPU]; !exists {
			t.Errorf("模型 %s 默认显卡 %q 不在 6 档规范云卡白名单内", m.ID, m.DefaultGPU)
		}

		// 校验物理可用显存硬红线：通用引擎 <= UsableVRAMGB * 0.92，vLLM <= UsableVRAMGB * 0.90。
		usable := colab.UsableVRAMForGPU(m.DefaultGPU)
		if usable <= 0 {
			t.Errorf("模型 %s 默认显卡 %q 真机物理可用显存无效: %v", m.ID, m.DefaultGPU, usable)
			continue
		}
		limitRatio := 0.92
		limitLabel := "通用 92% 物理红线"
		if m.Workflow.Engine == string(EngineVLLM) {
			limitRatio = 0.90
			limitLabel = "vLLM 90% 物理池上限"
		}
		maxAllowed := usable * limitRatio
		if m.EstimatedVRAMGB > maxAllowed+eps {
			t.Errorf("模型 %s（引擎 %s）预计显存 %.2f GiB 超出默认卡 %s 的%s %.2f GiB（可用 %.2f GiB）",
				m.ID, m.Workflow.Engine, m.EstimatedVRAMGB, m.DefaultGPU, limitLabel, maxAllowed, usable)
		}

		// 校验严禁任何模型落入真机 92%（或 vLLM 90%）与名义 92% 之间的悬崖死锁区间。
		for _, tier := range cloudGPUTiers {
			realLimit := tier.UsableVRAMGB * limitRatio
			nominalLimit := tier.VRAMGB * 0.92
			if m.EstimatedVRAMGB > realLimit+eps && m.EstimatedVRAMGB <= nominalLimit+eps {
				t.Errorf("模型 %s（引擎 %s，显存 %.2f GiB，默认卡 %s）落入 %s 悬崖死锁区间 (%.2f, %.2f] GiB",
					m.ID, m.Workflow.Engine, m.EstimatedVRAMGB, m.DefaultGPU, tier.CanonicalTier, realLimit, nominalLimit)
			}
		}
	}

	// 4. 校验 MASTER-SUMMARY 第四章全 74 款精准校准基准（含决策 3 全部三项与精度标签）。
	type wantEntry struct {
		vram     float64
		disk     float64
		gpu      string
		quant    string
		maxModel int // >0 时校验 vLLM workflow.max_model_len 与 extracted_params 默认值
	}
	expected := map[string]wantEntry{
		// llm.yaml + llm_l4.yaml（26 款）
		"model-qwen4-35b-a3b-fp8":                 {35.0, 61.0, "A100-40GB", "fp8", 16384},
		"model-qwen4-35b-a3b-gguf":                {25.2, 37.0, "A100-40GB", "UD-Q4_K_XL", 0},
		"model-qwen4-35b-a3b-l4-gguf":             {19.6, 33.0, "L4-24GB", "UD-Q3_K_XL", 0},
		"model-muse-glimmer-15-30b":               {56.0, 59.0, "A100-80GB", "bf16", 32768},
		"model-muse-glimmer-15-30b-official-gguf": {19.7, 20.0, "L4-24GB", "INT4-Q4_K", 0},
		"model-muse-glimmer-15-30b-gguf":          {17.4, 19.0, "L4-24GB", "UD-Q4_K_XL", 0},
		"model-nemotron-cascade3-30b-a3b-gguf":    {18.0, 19.5, "L4-24GB", "IQ4_NL", 0},
		"model-nemotron3-nano-30b-a3b-gguf":       {18.2, 20.0, "L4-24GB", "IQ4_NL", 0},
		"model-qwen38-27b-fp8":                    {33.5, 31.5, "A100-40GB", "fp8", 16384},
		"model-qwen38-27b-gguf":                   {20.4, 19.0, "L4-24GB", "Q4_K_M", 0},
		"model-qwen36-27b":                        {32.0, 56.0, "A100-40GB", "fp8", 8192},
		"model-qwen3-coder-next-gguf":             {48.0, 49.0, "A100-80GB", "gguf_q4", 0},
		"model-gemma4-31b-it":                     {64.0, 63.0, "A100-80GB", "bf16", 16384},
		"model-gemma4-26b-a4b-gguf":               {17.1, 17.5, "L4-24GB", "Q4_K_M", 0},
		"model-gemma4-26b-a4b-q5-gguf":            {20.6, 22.0, "L4-24GB", "Q5_K_M", 0},
		"model-gemma4-e4b-it":                     {18.5, 16.5, "L4-24GB", "bf16", 8192},
		"model-inkling2-mini-gguf":                {17.6, 18.5, "L4-24GB", "UD-Q4_K_XL", 0},
		"model-daisyrose-27b-gguf":                {20.2, 19.0, "L4-24GB", "Q4_K_XL", 0},
		"model-minicpm-v47-35b-a3b-gguf":          {20.2, 21.0, "L4-24GB", "IQ4_XS", 0},
		"model-minicpm5-15b-a25b-gguf":            {10.5, 10.0, "T4-16GB", "gguf_q4", 0},
		"model-glm47-flash-gguf":                  {19.5, 19.0, "L4-24GB", "gguf_q4", 0},
		"model-deepseek-r1-qwen3-8b":              {19.8, 17.0, "L4-24GB", "bf16", 8192},
		"model-gpt-oss-20b-gguf":                  {12.5, 12.5, "T4-16GB", "gguf_q4", 0},
		"model-ministral3-14b-reasoning-gguf":     {11.5, 9.5, "T4-16GB", "gguf_q4", 0},
		"model-gpt-oss-120b-gguf":                 {61.0, 63.0, "A100-80GB", "gguf_q4", 0},
		"model-nemotron3-nano-30b-a3b-bf16":       {62.5, 63.5, "A100-80GB", "bf16", 16384},
		// g4_blackwell.yaml（G4 Blackwell 96GB 原生 NVFP4 旗舰 6 款 + 无审查 4 款）
		"model-nemotron3-super-120b-nvfp4":        {79.1, 79.0, "G4-Blackwell-96GB", "nvfp4", 131072},
		"model-qwen4-35b-a3b-nvfp4":               {30.0, 47.0, "G4-Blackwell-96GB", "nvfp4", 204800},
		"model-muse-glimmer-15-30b-nvfp4":         {22.7, 19.0, "G4-Blackwell-96GB", "nvfp4", 409600},
		"model-qwen3-coder-next-nvfp4":            {49.8, 48.0, "G4-Blackwell-96GB", "nvfp4", 131072},
		"model-qwen36-35b-a3b-nvfp4":              {27.2, 25.0, "G4-Blackwell-96GB", "nvfp4", 131072},
		"model-nemotron35-lightning-30b-nvfp4":    {24.2, 23.0, "G4-Blackwell-96GB", "nvfp4", 204800},
		"model-qwen4-35b-a3b-abliterated-nvfp4":   {29.3, 46.0, "G4-Blackwell-96GB", "nvfp4", 204800},
		"model-qwen36-35b-a3b-heretic-nvfp4":      {26.8, 25.0, "G4-Blackwell-96GB", "nvfp4", 131072},
		"model-qwen38-27b-abliterated-nvfp4":      {27.5, 22.0, "G4-Blackwell-96GB", "nvfp4", 131072},
		"model-gemma4-31b-heretic-nvfp4":          {41.5, 35.0, "G4-Blackwell-96GB", "fp8", 131072},

		// strata.yaml（Strata 稀疏大专家引擎全六大家族 11 款：6 款通用 + 5 款去审查）
		"model-nemochonk-nano-95b-strata":                 {20.4, 39.0, "L4-24GB", "GSQ-RCO-IQ2_S", 0},
		"model-nemochonk-nano-95b-uncensored-strata":      {20.4, 43.0, "L4-24GB", "CHiPS-Compact", 0},
		"model-qwen38-flash-next-125b-strata":             {34.0, 78.0, "A100-40GB", "IQ2_XS", 0},
		"model-qwen38-flash-next-125b-uncensored-strata":  {34.0, 78.0, "A100-40GB", "IQ2_XS", 0},
		"model-hy41-flash-155b-strata":                    {35.0, 128.0, "A100-40GB", "IQ2_CH", 0},
		"model-hy41-flash-155b-uncensored-strata":         {35.0, 128.0, "A100-40GB", "IQ2_CH", 0},
		"model-ling-32-air-104b-strata":                   {34.5, 125.0, "A100-40GB", "SQ-96", 0},
		"model-deepseek-v41-flash-763b-strata":            {86.0, 158.0, "G4-Blackwell-96GB", "GSQ-RCO-IQ1_S", 0},
		"model-deepseek-v41-flash-763b-uncensored-strata": {86.0, 158.0, "G4-Blackwell-96GB", "GSQ-RCO-IQ1_M", 0},
		"model-qwen4-35b-a3b-strata":                      {20.4, 54.0, "L4-24GB", "UD-Q6_K", 0},
		"model-qwen4-35b-a3b-uncensored-strata":           {20.4, 54.0, "L4-24GB", "UD-Q6_K", 0},

		// basalt.yaml（Basalt v0.12.0 原生单包引擎 2 款：G4 Blackwell 专属）
		"model-qwen4-35b-a3b-basalt":            {36.0, 36.0, "G4-Blackwell-96GB", "nvfp4", 0},
		"model-qwen4-35b-a3b-uncensored-basalt": {36.0, 36.0, "G4-Blackwell-96GB", "nvfp4", 0},

		// uncensored.yaml + uncensored_l4.yaml（26 款）
		"model-qwen4-35b-a3b-uncensored-gguf":             {34.7, 36.0, "A100-40GB", "gguf_q4", 0},
		"model-qwen4-35b-a3b-uncensored":                  {71.0, 114.0, "G4-Blackwell-96GB", "bf16", 131072},
		"model-muse-glimmer-15-30b-uncensored-gguf":       {18.3, 19.0, "L4-24GB", "Q4_K_M", 0},
		"model-qwen38-27b-hletrd-uncensored-gguf":         {19.5, 18.0, "L4-24GB", "Q4_K_M", 0},
		"model-qwen38-27b-abliterated-gguf":               {19.2, 17.0, "L4-24GB", "Q4_K_M", 0},
		"model-gemma4-e4b-heretic-gguf":                   {6.5, 6.5, "T4-16GB", "gguf_q4", 0},
		"model-deepseek-v41-flash-abliterated-gguf":       {46.5, 43.0, "A100-80GB", "gguf_q4", 0},
		"model-deepseek-v4-pro-qwen35-9b-uncensored-gguf": {7.5, 7.0, "T4-16GB", "gguf_q4", 0},
		"model-inkling2-mini-uncensored-gguf":             {15.7, 16.0, "L4-24GB", "IQ4_XS", 0},
		"model-gemma4-26b-a4b-heretic-gguf":               {17.0, 17.5, "L4-24GB", "Q4_K_M", 0},
		"model-dolphin-mistral-24b-venice":                {28.0, 48.5, "A100-40GB", "fp8", 8192},
		"model-qwen3-coder-next-uncensored-gguf":          {48.5, 50.5, "A100-80GB", "gguf_q4", 0},
		"model-glm47-flash-abliterated-gguf":              {19.0, 18.5, "L4-24GB", "Q4_K_M", 0},
		"model-gpt-oss-20b-abliterated-gguf":              {12.5, 12.5, "T4-16GB", "gguf_q4", 0},
		"model-nemotron-cascade3-30b-a3b-heretic-gguf":    {18.0, 19.5, "L4-24GB", "IQ4_NL", 0},
		"model-minicpm5-15b-a25b-abliterated-gguf":        {16.3, 17.0, "L4-24GB", "Q8_0", 0},
		"model-lfm25-24b-a2b-uncensored-gguf":             {15.6, 17.0, "L4-24GB", "Q4_K_M", 0},
		"model-qwen36-35b-a3b-uncensored-gguf":            {19.9, 21.0, "L4-24GB", "Q4_K_S", 0},
		"model-minicpm-v47-35b-a3b-uncensored-gguf":       {20.1, 21.5, "L4-24GB", "IQ4_XS", 0},
		"model-qwen3-coder-30b-a3b-abliterated-gguf":      {19.3, 19.5, "L4-24GB", "Q4_K_M", 0},
		"model-gemma4-31b-ara-heretic-gguf":               {20.1, 18.5, "L4-24GB", "IQ4_XS", 0},
		"model-artemis-31b-v12-gguf":                      {19.3, 19.0, "L4-24GB", "IQ4_XS", 0},
		"model-devstral-small2-24b-abliterated-gguf":      {19.0, 16.0, "L4-24GB", "Q4_K_M", 0},
		"model-gemma4-12b-heretic-gguf":                   {10.9, 11.0, "L4-24GB", "Q6_K", 0},
		"model-ornith-15-9b-uncensored-gguf":              {11.4, 11.0, "L4-24GB", "Q8_0", 0},
		"model-qwen4-35b-a3b-uncensored-l4-ud35":          {19.6, 33.0, "L4-24GB", "UD-Q3_K_XL", 0},

		// image.yaml + image_l4.yaml + image_l4_plus.yaml（25 款）
		"model-minimax-h3-image":         {74.0, 138.0, "G4-Blackwell-96GB", "bf16", 0},
		"model-flux3-image-klein":        {15.0, 21.0, "L4-24GB", "int8-convrot", 0},
		"model-flux3-image-klein-bf16":   {18.0, 24.0, "L4-24GB", "bf16", 0},
		"model-ming-image-02-design":     {20.3, 21.0, "L4-24GB", "int8-convrot", 0},
		"model-qwen-image-2512-l4-gguf":  {18.5, 34.0, "L4-24GB", "Q4_K_M_4step", 0},
		"model-flux2-dev":                {68.0, 116.0, "A100-80GB", "bf16", 0},
		"model-flux2-dev-4bit":           {24.0, 36.0, "A100-40GB", "int4", 0},
		"model-krea2-raw":                {17.5, 20.0, "L4-24GB", "int8_convrot", 0},
		"model-ideogram-46-dev":          {15.0, 22.0, "L4-24GB", "int8_convrot", 0},
		"model-ernie-image":              {19.0, 34.0, "L4-24GB", "bf16", 0},
		"model-qwen-image-2512":          {43.0, 60.0, "A100-80GB", "bf16", 0},
		"model-qwen-image-21-turbo":      {16.5, 16.0, "L4-24GB", "comfy_int8_w4a8", 0},
		"model-qwen-image-21":            {16.5, 16.0, "L4-24GB", "comfy_int8_w4a8", 0},
		"model-flux2-klein-4b":           {12.0, 18.0, "T4-16GB", "bf16", 0},
		"model-z-image-turbo":            {15.0, 14.0, "L4-24GB", "int8_convrot", 0},
		"model-z-image-base":             {15.0, 14.0, "L4-24GB", "int8_convrot", 0},
		"model-glm-image":                {25.0, 38.0, "A100-40GB", "bf16", 0},
		"model-longcat-image":            {18.5, 32.0, "L4-24GB", "bf16", 0},
		"model-chroma1-hd":               {16.5, 16.0, "L4-24GB", "fp8_mixed", 0},
		"model-sdxl-turbo":               {9.0, 8.0, "T4-16GB", "fp16", 0},
		"model-krea2-turbo":              {17.5, 20.0, "L4-24GB", "int8_convrot", 0},
		"model-ernie-image-turbo":        {15.5, 34.0, "L4-24GB", "fp8", 0},
		"model-flux2-klein-9b-kv":        {18.0, 20.0, "L4-24GB", "fp8", 0},
		"model-p-image-oss":              {19.0, 22.0, "L4-24GB", "w4a8_int8", 0},
		"model-moss-image-kromoss":       {15.5, 16.0, "L4-24GB", "int8_dmd_8step", 0},

		// video.yaml（11 款）
		"model-minimax-h3":              {74.0, 145.0, "G4-Blackwell-96GB", "bf16", 0},
		"model-ltx25-diffusers":         {39.0, 74.0, "A100-80GB", "fp8", 0},
		"model-wan22-t2v-a14b":          {38.0, 128.0, "A100-80GB", "bf16", 0},
		"model-helios-distilled":        {38.0, 82.0, "A100-80GB", "bf16", 0},
		"model-wan22-ti2v-5b":           {16.0, 20.0, "L4-24GB", "fp16_4step", 0},
		"model-kandinsky5-t2v-lite":     {15.5, 16.0, "L4-24GB", "bf16_16step", 0},
		"model-ltx-video-2b":            {12.0, 13.0, "L4-24GB", "bf16_distilled_8step", 0},
		"model-wan21-t2v-13b":           {11.5, 11.0, "L4-24GB", "bf16_4step", 0},
		"model-wan22-t2v-a14b-l4-4step": {19.0, 38.0, "L4-24GB", "fp8_4step", 0},
		"model-hunyuan-video-15-l4":     {19.5, 31.0, "L4-24GB", "fp16_4step", 0},
		"model-ltx-video-13b-distilled": {18.5, 23.0, "L4-24GB", "fp8_distilled_8step", 0},

		// audio.yaml + audio_l4.yaml + audio_l4_plus.yaml（30 款）
		"model-voxcpm2":                       {7.5, 8.0, "T4-16GB", "bf16", 0},
		"model-voxcpm2-l4":                    {13.0, 8.0, "L4-24GB", "bf16", 0},
		"model-qwen3-tts-customvoice":         {6.5, 6.5, "T4-16GB", "bf16", 0},
		"model-qwen3-tts-l4":                  {12.0, 6.5, "L4-24GB", "bf16", 0},
		"model-omnivoice":                     {4.5, 5.0, "T4-16GB", "fp16", 0},
		"model-qwen3-tts-voicedesign":         {6.5, 6.5, "T4-16GB", "bf16", 0},
		"model-chatterbox-mtl":                {6.5, 7.0, "T4-16GB", "fp32", 0},
		"model-minimax-music3":                {28.0, 31.0, "A100-40GB", "bf16", 0},
		"model-minimax-music3-l4":             {19.5, 31.0, "L4-24GB", "bf16_offload", 0},
		"model-kokoro-82m":                    {2.5, 2.0, "T4-16GB", "fp32", 0},
		"model-whisper-large-v3-turbo":        {4.0, 3.0, "T4-16GB", "fp16", 0},
		"model-faster-whisper-large-v3-turbo": {3.0, 2.5, "L4-24GB", "faster-whisper", 0},
		"model-zonos3-mini":                   {12.5, 19.0, "L4-24GB", "bf16", 0},
		"model-ming-30-tts":                   {15.0, 4.5, "L4-24GB", "bf16", 0},
		"model-fish-s2-pro":                   {19.5, 14.0, "L4-24GB", "bf16", 0},
		"model-qwen3-tts-base":                {6.5, 6.5, "T4-16GB", "bf16", 0},
		"model-qwen3-asr-1.7b":                {7.0, 6.0, "T4-16GB", "fp16", 0},
		"model-qwen3-asr-0.6b":                {3.5, 2.5, "T4-16GB", "fp16", 0},
		"model-cosyvoice3-0.5b":               {7.0, 8.5, "T4-16GB", "fp32", 0},
		"model-cosyvoice3-l4":                 {12.0, 8.5, "L4-24GB", "bf16", 0},
		"model-indextts-2.5":                  {9.5, 10.0, "T4-16GB", "bf16", 0},
		"model-moss-tts-v1.5":                 {25.0, 22.0, "A100-40GB", "bf16", 0},
		"model-acestep-1.5":                   {15.5, 13.0, "L4-24GB", "bf16", 0},
		"model-acestep-1.5-xl-turbo":          {15.0, 13.0, "L4-24GB", "bf16", 0},
		"model-yue2-3b":                       {15.5, 11.0, "L4-24GB", "bf16", 0},
		"model-drama-3-int4":                  {64.0, 28.0, "A100-80GB", "int4", 0},
		"model-funasr-sensevoice-small":       {3.0, 2.0, "T4-16GB", "fp32", 0},
		"model-fun-asr-nano-2512":             {3.5, 4.0, "L4-24GB", "bf16", 0},
		"model-dots-tts-mf":                         {16.0, 8.0, "L4-24GB", "bf16", 0},
		"model-qwen3-tts-06b-l4":                    {10.5, 5.0, "L4-24GB", "bf16", 0},
		"model-muse-glimmer-15-30b-basalt":          {24.5, 20.0, "G4-Blackwell-96GB", "nvfp4", 0},
		"model-muse-glimmer-15-30b-uncensored-basalt": {24.5, 20.0, "G4-Blackwell-96GB", "nvfp4", 0},
		"model-muse-glimmer-15-30b-uncensored-vllm": {61.5, 65.0, "A100-80GB", "bf16", 0},
	}

	if len(expected) != ExpectedBuiltinCount {
		t.Fatalf("校准基准表条目数必须为 %d，实际 %d", ExpectedBuiltinCount, len(expected))
	}

	for id, want := range expected {
		m, ok := cat.Get(id)
		if !ok {
			t.Errorf("内置清单缺少模型 %s", id)
			continue
		}
		if math.Abs(m.EstimatedVRAMGB-want.vram) > 1e-6 {
			t.Errorf("模型 %s 显存校准偏差: 实际 %.2f，预期 %.2f", id, m.EstimatedVRAMGB, want.vram)
		}
		if math.Abs(m.EstimatedDiskGB-want.disk) > 1e-6 {
			t.Errorf("模型 %s 磁盘校准偏差: 实际 %.2f，预期 %.2f", id, m.EstimatedDiskGB, want.disk)
		}
		if m.DefaultGPU != want.gpu {
			t.Errorf("模型 %s 默认显卡校准偏差: 实际 %q，预期 %q", id, m.DefaultGPU, want.gpu)
		}
		if m.DefaultQuant != want.quant {
			t.Errorf("模型 %s 默认精度标签偏差: 实际 %q，预期 %q", id, m.DefaultQuant, want.quant)
		}
		if want.maxModel > 0 {
			if m.Workflow.MaxModelLen != want.maxModel {
				t.Errorf("模型 %s workflow.max_model_len 偏差: 实际 %d，预期 %d", id, m.Workflow.MaxModelLen, want.maxModel)
			}
			foundParam := false
			for _, p := range m.ExtractedParams {
				if p.Key == "max_model_len" {
					foundParam = true
					if got, ok := p.Default.(int); !ok || got != want.maxModel {
						t.Errorf("模型 %s extracted_params.max_model_len 默认值偏差: 实际 %#v，预期 %d", id, p.Default, want.maxModel)
					}
				}
			}
			if !foundParam {
				t.Errorf("模型 %s 缺少 extracted_params.max_model_len", id)
			}
		}
	}

	// 5. 专项文案清理与决策 3 描述核验。
	if gemmaE4B, ok := cat.Get("model-gemma4-e4b-it"); ok {
		if strings.Contains(gemmaE4B.Description, "T4") || strings.Contains(gemmaE4B.Description, "自动适配 FP16") {
			t.Errorf("model-gemma4-e4b-it 描述仍残留误导性 T4/FP16 文案: %s", gemmaE4B.Description)
		}
	}
	if qwen4FP8, ok := cat.Get("model-qwen4-35b-a3b-fp8"); ok {
		if !strings.Contains(qwen4FP8.Description, "20B") || !strings.Contains(qwen4FP8.Description, "A100") {
			t.Errorf("model-qwen4-35b-a3b-fp8 描述应注明已实测卸载 20B 词表且默认 16K 稳跑 A100-40GB: %s", qwen4FP8.Description)
		}
	}
	if kand, ok := cat.Get("model-kandinsky5-t2v-lite"); ok {
		if strings.Contains(kand.Description, "27.01") || !strings.Contains(kand.Description, "13.69") {
			t.Errorf("model-kandinsky5-t2v-lite 描述应同步 ComfyUI 16步蒸馏总重 13.69 GiB: %s", kand.Description)
		}
	}
	if wan21, ok := cat.Get("model-wan21-t2v-13b"); ok {
		if strings.Contains(wan21.Name, "免费 T4") || strings.Contains(wan21.Description, "补齐免费 T4") {
			t.Errorf("model-wan21-t2v-13b 标题或描述不得再主推易爆内存的免费 T4: name=%q desc=%q", wan21.Name, wan21.Description)
		}
	}
}

// TestS68StartupSelfConsistencyGuardRejectsInvalidCatalog 反向验证启动期自洽守卫对简写档位、
// 未知型号、非云卡加速器、超真机物理显存上限与 92%/90% 悬崖死锁区间的拦截能力。
func TestS68StartupSelfConsistencyGuardRejectsInvalidCatalog(t *testing.T) {
	badCases := []struct {
		name      string
		spec      ModelSpec
		wantInErr string
	}{
		{
			name: "简写显卡名T4禁止混用",
			spec: ModelSpec{
				ID: "bad-t4-alias", DefaultGPU: "T4", EstimatedVRAMGB: 10.0,
				Workflow: WorkflowSpec{Engine: string(EngineLlamaServer)},
			},
			wantInErr: "规范档位名",
		},
		{
			name: "简写显卡名L4禁止混用",
			spec: ModelSpec{
				ID: "bad-l4-alias", DefaultGPU: "L4", EstimatedVRAMGB: 18.0,
				Workflow: WorkflowSpec{Engine: string(EngineDiffusersImage)},
			},
			wantInErr: "规范档位名",
		},
		{
			name: "未知显卡档位拦截",
			spec: ModelSpec{
				ID: "bad-unknown-gpu", DefaultGPU: "RTX-9999-128GB", EstimatedVRAMGB: 20.0,
				Workflow: WorkflowSpec{Engine: string(EngineLlamaServer)},
			},
			wantInErr: "合法云端 GPU 档位",
		},
		{
			name: "非GPU加速器V5E1拦截",
			spec: ModelSpec{
				ID: "bad-tpu", DefaultGPU: "V5E1", EstimatedVRAMGB: 10.0,
				Workflow: WorkflowSpec{Engine: string(EngineLlamaServer)},
			},
			wantInErr: "合法云端 GPU 档位",
		},
		{
			name: "超出真机L4通用92%红线拦截",
			spec: ModelSpec{
				ID: "bad-l4-over-92", DefaultGPU: "L4-24GB", EstimatedVRAMGB: 21.0,
				Workflow: WorkflowSpec{Engine: string(EngineDiffusersImage)},
			},
			wantInErr: "超出默认卡",
		},
		{
			name: "超出真机L4_vLLM90%物理池拦截",
			spec: ModelSpec{
				ID: "bad-l4-vllm-over-90", DefaultGPU: "L4-24GB", EstimatedVRAMGB: 20.5,
				Workflow: WorkflowSpec{Engine: string(EngineVLLM)},
			},
			wantInErr: "超出默认卡",
		},
		{
			name: "落入真机T4_92%悬崖死锁区间拦截",
			spec: ModelSpec{
				ID: "bad-t4-cliff", DefaultGPU: "L4-24GB", EstimatedVRAMGB: 14.0,
				Workflow: WorkflowSpec{Engine: string(EngineTTSServer)},
			},
			wantInErr: "悬崖死锁区间",
		},
		{
			name: "落入真机L4_92%悬崖死锁区间拦截",
			spec: ModelSpec{
				ID: "bad-l4-cliff", DefaultGPU: "A100-40GB", EstimatedVRAMGB: 22.0,
				Workflow: WorkflowSpec{Engine: string(EngineDiffusersImage)},
			},
			wantInErr: "悬崖死锁区间",
		},
		{
			name: "落入真机A100-40GB_92%悬崖死锁区间拦截",
			spec: ModelSpec{
				ID: "bad-a100-40-cliff", DefaultGPU: "A100-80GB", EstimatedVRAMGB: 36.6,
				Workflow: WorkflowSpec{Engine: string(EngineDiffusersVideo)},
			},
			wantInErr: "悬崖死锁区间",
		},
		{
			name: "vLLM落入真机A100-80GB_90%悬崖死锁区间拦截",
			spec: ModelSpec{
				ID: "bad-a100-80-vllm-cliff", DefaultGPU: "G4-Blackwell-96GB", EstimatedVRAMGB: 72.0,
				Workflow: WorkflowSpec{Engine: string(EngineVLLM)},
			},
			wantInErr: "悬崖死锁区间",
		},
	}

	for _, tc := range badCases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateBuiltinModelGPUAndVRAM(tc.spec)
			if err == nil {
				t.Fatalf("预期守卫拦截非法样本 %+v，但返回 nil", tc.spec)
			}
			if !strings.Contains(err.Error(), tc.wantInErr) {
				t.Fatalf("错误信息应包含 %q，实际 err=%v", tc.wantInErr, err)
			}
		})
	}

	// 正向边界样本：确认合法值放行。
	goodCases := []ModelSpec{
		{ID: "ok-l4-vllm", DefaultGPU: "L4-24GB", EstimatedVRAMGB: 19.8, Workflow: WorkflowSpec{Engine: string(EngineVLLM)}},
		{ID: "ok-a100-40-vllm", DefaultGPU: "A100-40GB", EstimatedVRAMGB: 35.0, Workflow: WorkflowSpec{Engine: string(EngineVLLM)}},
		{ID: "ok-l4-video", DefaultGPU: "L4-24GB", EstimatedVRAMGB: 15.0, Workflow: WorkflowSpec{Engine: string(EngineDiffusersVideo)}},
	}
	for _, spec := range goodCases {
		if err := validateBuiltinModelGPUAndVRAM(spec); err != nil {
			t.Errorf("合法样本 %s 被守卫误拒: %v", spec.ID, err)
		}
	}
}

// TestS68EmbeddedYAMLFilesLineLimitAndPureLF 强校验全部 5 份内置模型清单严格 <= 500 行且零 CR 纯 LF。
func TestS68EmbeddedYAMLFilesLineLimitAndPureLF(t *testing.T) {
	files, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌 YAML 清单失败: %v", err)
	}
	if len(files) != 14 {
		t.Fatalf("预期 14 份内嵌 YAML 文件，实际 %d 份", len(files))
	}
	for name, raw := range files {
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("模型清单 %s 含有非法 CR 回车符，必须使用纯 LF", name)
		}
		trimmed := strings.TrimSuffix(string(raw), "\n")
		lineCount := 0
		if trimmed != "" {
			lineCount = strings.Count(trimmed, "\n") + 1
		}
		if lineCount > 500 {
			t.Errorf("模型清单 %s 行数 %d 超过 500 行硬上限", name, lineCount)
		}
	}
}
