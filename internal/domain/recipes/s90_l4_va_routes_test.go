// 本文件验证阶段 2.5 视频多路线决议器、视频/语音/转写适配器渲染、同卡共驻降池护栏、动态显存联动、架构拦截与 141 款零死锁区。
package recipes

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type captureDeployExecutor struct {
	scripts []string
}

func (c *captureDeployExecutor) ExecNodeCommand(_ context.Context, _ string, command string, _ time.Duration) (string, string, int, error) {
	c.scripts = append(c.scripts, command)
	return "", "", 0, nil
}

// TestS90VideoQuantRoutesConsistencyAndSingleRoutePassthrough 验证全部 11 款视频配方的路由决议：
// 1）5 款多路线与 2 款单路线声明 quant_tag 视频配方的全部选项均命中 ResolveVideoQuantRoute，默认档与 video.yaml 100% 对齐；
// 2）Wan2.2 5B 锁定 48ch wan2.2_vae，Hunyuan1.5 fp8_cfg_distilled 严禁叠加 LightX2V LoRA；
// 3）4 款大卡视频配方平滑透传原 spec 默认值。
func TestS90VideoQuantRoutesConsistencyAndSingleRoutePassthrough(t *testing.T) {
	cat := catalog.MustLoad()
	if cat.Len() != 141 {
		t.Fatalf("内置配方总数应为 141，实际 %d", cat.Len())
	}
	videos := cat.ByCategory(string(catalog.CategoryVideo))
	if len(videos) != 11 {
		t.Fatalf("内置视频配方数应为 11，实际 %d", len(videos))
	}
	audios := cat.ByCategory(string(catalog.CategoryAudio))
	if len(audios) != 30 {
		t.Fatalf("内置音频配方数应为 30，实际 %d", len(audios))
	}

	multiCount := 0
	for _, m := range videos {
		spec := m
		defRoute, ok := ResolveVideoQuantRoute(&spec, "")
		if !ok {
			t.Fatalf("视频配方 %s 默认路线未能命中 ResolveVideoQuantRoute", spec.ID)
		}
		if defRoute.ModelRepo != spec.ModelRepo {
			t.Errorf("%s 默认路由 ModelRepo=%q != YAML %q", spec.ID, defRoute.ModelRepo, spec.ModelRepo)
		}
		if defRoute.PipelineKind != spec.Workflow.PipelineKind {
			t.Errorf("%s 默认路由 PipelineKind=%q != YAML %q", spec.ID, defRoute.PipelineKind, spec.Workflow.PipelineKind)
		}
		if !slices.Equal(defRoute.AllowPatterns, spec.Workflow.AllowPatterns) {
			t.Errorf("%s 默认路由 AllowPatterns=%v != YAML %v", spec.ID, defRoute.AllowPatterns, spec.Workflow.AllowPatterns)
		}
		if !slices.Equal(defRoute.IgnorePatterns, spec.Workflow.IgnorePatterns) {
			t.Errorf("%s 默认路由 IgnorePatterns=%v != YAML %v", spec.ID, defRoute.IgnorePatterns, spec.Workflow.IgnorePatterns)
		}
		if !slices.Equal(defRoute.AuxRepos, spec.Workflow.AuxRepos) {
			t.Errorf("%s 默认路由 AuxRepos=%v != YAML %v", spec.ID, defRoute.AuxRepos, spec.Workflow.AuxRepos)
		}
		if defRoute.DefaultSteps != spec.Workflow.Steps {
			t.Errorf("%s 默认路由 DefaultSteps=%d != YAML %d", spec.ID, defRoute.DefaultSteps, spec.Workflow.Steps)
		}
		if defRoute.GuidanceScale != spec.Workflow.GuidanceScale {
			t.Errorf("%s 默认路由 GuidanceScale=%q != YAML %q", spec.ID, defRoute.GuidanceScale, spec.Workflow.GuidanceScale)
		}
		if defRoute.FixedSigmas != spec.Workflow.FixedSigmas {
			t.Errorf("%s 默认路由 FixedSigmas=%q != YAML %q", spec.ID, defRoute.FixedSigmas, spec.Workflow.FixedSigmas)
		}
		if math.Abs(defRoute.VRAMGB-spec.EstimatedVRAMGB) > 1e-6 {
			t.Errorf("%s 默认路由 VRAMGB=%.2f != YAML %.2f", spec.ID, defRoute.VRAMGB, spec.EstimatedVRAMGB)
		}
		if math.Abs(defRoute.DiskGB-spec.EstimatedDiskGB) > 1e-6 {
			t.Errorf("%s 默认路由 DiskGB=%.2f != YAML %.2f", spec.ID, defRoute.DiskGB, spec.EstimatedDiskGB)
		}

		var quantOpts []string
		for _, p := range spec.ExtractedParams {
			if p.Key == "quant_tag" && len(p.Options) > 0 {
				quantOpts = append(quantOpts, p.Options...)
			}
		}
		if len(quantOpts) > 1 {
			multiCount++
		}
		for _, opt := range quantOpts {
			r, rOK := ResolveVideoQuantRoute(&spec, opt)
			if !rOK {
				t.Fatalf("视频配方 %s 暴露的 quant_tag=%q 未在 ResolveVideoQuantRoute 中登记", spec.ID, opt)
			}
			if r.ModelRepo == "" || r.DefaultSteps <= 0 || r.VRAMGB <= 0 || r.DiskGB <= 0 {
				t.Fatalf("视频配方 %s 档位 %q 路由元数据不完整: %+v", spec.ID, opt, r)
			}
		}
	}
	if multiCount != 5 {
		t.Fatalf("多路线 L4 视频配方应恰好为 5 款，实际 %d", multiCount)
	}

	// 专项校验 1：Wan2.2 5B 必须使用 48ch wan2.2_vae.safetensors，绝不混用 wan_2.1_vae
	wan5b, _ := cat.Get("model-wan22-ti2v-5b")
	wan5bDef, _ := ResolveVideoQuantRoute(&wan5b, "fp16_4step")
	if !slices.Contains(wan5bDef.AllowPatterns, "split_files/vae/wan2.2_vae.safetensors") {
		t.Fatalf("Wan2.2 5B 默认路线必须锁定 48 通道 wan2.2_vae.safetensors，实际 AllowPatterns=%v", wan5bDef.AllowPatterns)
	}
	wan5bBF16, ok := ResolveVideoQuantRoute(&wan5b, "bf16")
	if !ok || wan5bBF16.ModelRepo != "Wan-AI/Wan2.2-TI2V-5B-Diffusers" || wan5bBF16.PipelineKind != "" || wan5bBF16.DefaultSteps != 30 {
		t.Fatalf("Wan2.2 5B bf16 回退路线不符: ok=%v route=%+v", ok, wan5bBF16)
	}

	// 专项校验 2：HunyuanVideo-1.5 的 fp8_cfg_distilled 严禁叠加 LightX2V LoRA
	hy15, _ := cat.Get("model-hunyuan-video-15-l4")
	hyFP8, ok := ResolveVideoQuantRoute(&hy15, "fp8_cfg_distilled")
	if !ok {
		t.Fatal("HunyuanVideo-1.5 fp8_cfg_distilled 路线未命中")
	}
	if hyFP8.PipelineKind != "comfy_hunyuan15_4step" || !hyFP8.RequiresFP8GPU || hyFP8.DefaultSteps != 16 || hyFP8.VRAMGB != 13.5 || hyFP8.DiskGB != 23 {
		t.Fatalf("HunyuanVideo-1.5 fp8_cfg_distilled 元数据异常: %+v", hyFP8)
	}
	for _, pat := range hyFP8.AllowPatterns {
		if strings.Contains(strings.ToLower(pat), "lightx2v") || strings.Contains(strings.ToLower(pat), "lora") {
			t.Fatalf("HunyuanVideo-1.5 fp8_cfg_distilled 严禁叠加 LightX2V LoRA，实际 AllowPatterns=%v", hyFP8.AllowPatterns)
		}
	}
	if len(hyFP8.AuxRepos) != 0 || hyFP8.LoRARepo != "" || hyFP8.LoRAWeightName != "" {
		t.Fatalf("HunyuanVideo-1.5 fp8_cfg_distilled 不得携带任何 LoRA/辅助仓: aux=%v lora=(%q,%q)", hyFP8.AuxRepos, hyFP8.LoRARepo, hyFP8.LoRAWeightName)
	}
	if !slices.Contains(hyFP8.AllowPatterns, "split_files/diffusion_models/hunyuanvideo1.5_480p_t2v_cfg_distilled_fp8_scaled.safetensors") {
		t.Fatalf("HunyuanVideo-1.5 fp8_cfg_distilled 缺少目标 FP8 CFG 蒸馏主权重: %v", hyFP8.AllowPatterns)
	}

	// 专项校验 3：未知多路线 quant_tag 必须返回 false；大卡单路线平滑透传
	if _, bad := ResolveVideoQuantRoute(&hy15, "nonexistent_quant"); bad {
		t.Fatal("多路线视频模型传入未知 quant_tag 应返回 false")
	}
	h3, _ := cat.Get("model-minimax-h3")
	h3Route, ok := ResolveVideoQuantRoute(&h3, "")
	if !ok || h3Route.ModelRepo != "MiniMaxAI/MiniMax-H3" || h3Route.PipelineKind != "modular_minimax_h3" || h3Route.VRAMGB != 74 {
		t.Fatalf("大卡单路线 MiniMax-H3 透传失败: ok=%v route=%+v", ok, h3Route)
	}
}

// TestS90VideoAdapterSwitchingPreservesUserOverridesAndBashSyntax 验证视频适配器切换路线时
// 精确渲染仓库、管线、过滤、辅助仓、步数、引导系数、L4 加速开关，且严格保留用户显式覆写并通过 bash -n。
func TestS90VideoAdapterSwitchingPreservesUserOverridesAndBashSyntax(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	bashBin := findLocalBashForTest(t)

	// 1. Wan2.2 TI2V-5B：默认 fp16_4step <-> bf16 Diffusers 回退 <-> 用户显式覆写
	wanRec, err := svc.GetRecipe(ctx, "model-wan22-ti2v-5b")
	if err != nil {
		t.Fatal(err)
	}
	wanDefScript, err := RenderDeployScript(wanRec, mergeRecipeParams(wanRec, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="Comfy-Org/Wan-2.2"`,
		`export NEXUS_MM_PIPELINE_KIND="comfy_wan22_5b"`,
		`export NEXUS_MM_STEPS="4"`,
		`export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="1.0"`,
		`export NEXUS_MM_VAE_TILING="on"`,
		`export NEXUS_MM_VAE_SLICING="on"`,
		`export NEXUS_REQUIRED_DISK_GB="20.0"`,
		`split_files/vae/wan2.2_vae.safetensors`,
		`Kijai/WanVideo_comfy::FastWan/Wan2_2_5B_FastWanFullAttn_lora_rank_128_bf16.safetensors`,
	} {
		if !strings.Contains(wanDefScript, want) {
			t.Errorf("Wan2.2 5B 默认脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "wan22-5b-default", wanDefScript)

	wanBF16Params := mergeRecipeParams(wanRec, map[string]any{"quant_tag": "bf16"})
	if got := resolveModelName(wanRec, wanBF16Params); got != "Wan-AI/Wan2.2-TI2V-5B-Diffusers" {
		t.Fatalf("Wan2.2 5B 切 bf16 后 resolveModelName 应为 Wan-AI/Wan2.2-TI2V-5B-Diffusers，实际 %q", got)
	}
	wanBF16Script, err := RenderDeployScript(wanRec, wanBF16Params, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="Wan-AI/Wan2.2-TI2V-5B-Diffusers"`,
		`export NEXUS_MM_PIPELINE_KIND=""`,
		`export NEXUS_MM_STEPS="30"`,
		`export NEXUS_MM_ALLOW_PATTERNS=""`,
		`export NEXUS_MM_AUX_REPOS=""`,
		`export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="5.0"`,
		`export NEXUS_MM_ENCODER_OFFLOAD="on"`,
		`export NEXUS_REQUIRED_DISK_GB="36.0"`,
	} {
		if !strings.Contains(wanBF16Script, want) {
			t.Errorf("Wan2.2 5B bf16 回退脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "wan22-5b-bf16", wanBF16Script)

	// 用户显式覆写 steps/sage_attention/vae_tiling/vae_slicing/encoder_offload/teacache/torch_compile 不得被路线覆盖
	wanCustomParams := mergeRecipeParams(wanRec, map[string]any{
		"quant_tag":       "bf16",
		"steps":           24,
		"sage_attention":  "off",
		"vae_tiling":      "off",
		"vae_slicing":     "off",
		"encoder_offload": "off",
		"teacache":        "on",
		"torch_compile":   "on",
	})
	wanCustomScript, err := RenderDeployScript(wanRec, wanCustomParams, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_STEPS="24"`,
		`export NEXUS_MM_SAGE_ATTENTION="off"`,
		`export NEXUS_MM_VAE_TILING="off"`,
		`export NEXUS_MM_VAE_SLICING="off"`,
		`export NEXUS_MM_ENCODER_OFFLOAD="off"`,
		`export NEXUS_MM_TEACACHE="on"`,
		`export NEXUS_MM_TORCH_COMPILE="on"`,
	} {
		if !strings.Contains(wanCustomScript, want) {
			t.Errorf("Wan2.2 5B 用户显式覆盖参数被路线篡改，缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "wan22-5b-custom", wanCustomScript)

	// 2. HunyuanVideo-1.5：默认 fp16_4step <-> fp8_cfg_distilled（零 LightX2V LoRA，16 步，23 GB 盘）
	hyRec, err := svc.GetRecipe(ctx, "model-hunyuan-video-15-l4")
	if err != nil {
		t.Fatal(err)
	}
	hyFP8Script, err := RenderDeployScript(hyRec, mergeRecipeParams(hyRec, map[string]any{"quant_tag": "fp8_cfg_distilled"}), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="Comfy-Org/Hunyuan-Video-1.5"`,
		`export NEXUS_MM_PIPELINE_KIND="comfy_hunyuan15_4step"`,
		`export NEXUS_MM_QUANT_TAG="fp8_cfg_distilled"`,
		`export NEXUS_MM_STEPS="16"`,
		`export NEXUS_MM_FAST_FP8_MATMUL="on"`,
		`export NEXUS_REQUIRED_DISK_GB="23.0"`,
		`hunyuanvideo1.5_480p_t2v_cfg_distilled_fp8_scaled.safetensors`,
	} {
		if !strings.Contains(hyFP8Script, want) {
			t.Errorf("HunyuanVideo-1.5 fp8_cfg_distilled 脚本缺少 %q", want)
		}
	}
	if strings.Contains(hyFP8Script, "hunyuanvideo1.5_t2v_480p_lightx2v_4step_lora") {
		t.Fatal("HunyuanVideo-1.5 fp8_cfg_distilled 脚本严禁包含 lightx2v 4 步 LoRA")
	}
	assertBashSyntaxOK(t, bashBin, "hunyuan15-fp8-cfg-distilled", hyFP8Script)

	// 3. Kandinsky-5 Lite / LTX-Video 2B / Wan2.1 1.3B 回退路线关键断言与 bash -n
	kandRec, _ := svc.GetRecipe(ctx, "model-kandinsky5-t2v-lite")
	kandSFT, err := RenderDeployScript(kandRec, mergeRecipeParams(kandRec, map[string]any{"quant_tag": "diffusers_sft"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(kandSFT, `export NEXUS_MM_REPO="kandinskylab/Kandinsky-5.0-T2V-Lite-sft-5s-Diffusers"`) ||
		!strings.Contains(kandSFT, `export NEXUS_MM_STEPS="30"`) ||
		!strings.Contains(kandSFT, `export NEXUS_MM_AUX_REPOS=""`) {
		t.Fatal("Kandinsky-5 diffusers_sft 回退路线脚本未正确切换")
	}
	assertBashSyntaxOK(t, bashBin, "kandinsky5-sft", kandSFT)

	ltxRec, _ := svc.GetRecipe(ctx, "model-ltx-video-2b")
	ltxDiff, err := RenderDeployScript(ltxRec, mergeRecipeParams(ltxRec, map[string]any{"quant_tag": "diffusers_bf16"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(ltxDiff, `export NEXUS_MM_PIPELINE_KIND=""`) ||
		!strings.Contains(ltxDiff, `export NEXUS_MM_STEPS="30"`) ||
		!strings.Contains(ltxDiff, `export NEXUS_MM_FIXED_SIGMAS=""`) ||
		!strings.Contains(ltxDiff, `ltxv-*.safetensors`) {
		t.Fatal("LTX-Video 2B diffusers_bf16 回退路线脚本未清空固定 sigma 或未设置忽略模式")
	}
	assertBashSyntaxOK(t, bashBin, "ltx2b-diffusers", ltxDiff)

	wan21Rec, _ := svc.GetRecipe(ctx, "model-wan21-t2v-13b")
	wan21Diff, err := RenderDeployScript(wan21Rec, mergeRecipeParams(wan21Rec, map[string]any{"quant_tag": "diffusers_fp32"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(wan21Diff, `export NEXUS_MM_REPO="Wan-AI/Wan2.1-T2V-1.3B-Diffusers"`) ||
		!strings.Contains(wan21Diff, `export NEXUS_MM_STEPS="30"`) ||
		!strings.Contains(wan21Diff, `export NEXUS_REQUIRED_DISK_GB="31.0"`) {
		t.Fatal("Wan2.1 1.3B diffusers_fp32 回退路线脚本未正确切换")
	}
	assertBashSyntaxOK(t, bashBin, "wan21-diffusers", wan21Diff)
}

// TestS90AudioAndTranscriptionAdaptersFunASRNanoFFmpegAndCoresident 验证音频/转写适配器全链路：
// 1）语音转写调用 RenderTranscriptionEnvBlock + 缺 ffmpeg 幂等补装 + fun_asr_nano 隔离环境（禁 trust_remote_code=True）；
// 2）acestep15_xl_turbo_diffusers / dots_tts_sglang_omni / qwen3_tts_06b_sglang_omni / yue2 适配器与隔离环境精确匹配；
// 3）同卡已有活跃 ASR/TTS 部署时自动导出 NEXUS_MM_CO_RESIDENT="1" 触发 SGLang Omni 安全降池且不污染落库 params_json。
func TestS90AudioAndTranscriptionAdaptersFunASRNanoFFmpegAndCoresident(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	execStub := &captureDeployExecutor{}
	svc.executor = execStub
	bashBin := findLocalBashForTest(t)

	// 1. faster-whisper 转写：环境变量块 + ffmpeg 幂等补装
	fwRec, err := svc.GetRecipe(ctx, "model-faster-whisper-large-v3-turbo")
	if err != nil {
		t.Fatal(err)
	}
	fwScript, err := RenderDeployScript(fwRec, mergeRecipeParams(fwRec, map[string]any{
		"compute_type":   "int8_float16",
		"vad_filter":     "on",
		"beam_size":      2,
		"batch_size":     24,
		"max_concurrent": 4,
	}), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_FW_COMPUTE_TYPE="int8_float16"`,
		`export NEXUS_FW_VAD_FILTER="on"`,
		`export NEXUS_FW_BEAM_SIZE="2"`,
		`export NEXUS_FW_BATCH_SIZE="24"`,
		`export NEXUS_ASR_MAX_CONCURRENT="4"`,
		`command -v ffmpeg >/dev/null 2>&1 || (apt-get update -qq && apt-get install -y -qq ffmpeg || true)`,
		`NEXUS_ASR=faster_whisper exec`,
	} {
		if !strings.Contains(fwScript, want) {
			t.Errorf("faster-whisper 转写脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "faster-whisper-asr", fwScript)

	// 2. Fun-ASR-Nano：隔离环境 transformers>=5.17.0 accelerate soundfile，严禁 trust_remote_code=True
	funRec, err := svc.GetRecipe(ctx, "model-fun-asr-nano-2512")
	if err != nil {
		t.Fatal(err)
	}
	if gotKind := ResolveAdapter(funRec).EngineKind(); gotKind != "custom" {
		t.Fatalf("model-fun-asr-nano-2512 应路由至托管转写适配器 custom，实际 %q", gotKind)
	}
	funScript, err := RenderDeployScript(funRec, mergeRecipeParams(funRec, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`NEXUS_ASR_ENV_ROOT="${NEXUS_ASR_ENV_BASE}/asr-fun_asr_nano"`,
		`'transformers>=5.17.0' accelerate soundfile`,
		`assert v >= (5, 17)`,
		`NEXUS_ASR=fun_asr_nano exec`,
		`command -v ffmpeg >/dev/null 2>&1 || (apt-get update -qq && apt-get install -y -qq ffmpeg || true)`,
	} {
		if !strings.Contains(funScript, want) {
			t.Errorf("Fun-ASR-Nano 脚本缺少 %q", want)
		}
	}
	if strings.Contains(funScript, "trust_remote_code=True") {
		t.Fatal("Fun-ASR-Nano 脚本严禁包含 trust_remote_code=True")
	}
	assertBashSyntaxOK(t, bashBin, "fun-asr-nano", funScript)

	// 3. 新音频/音乐配方隔离环境与 AuxRepos 精确验证
	audioEnvCases := []struct {
		id          string
		wantProfile string
		wantTokens  []string
	}{
		{
			id:          "model-acestep-1.5-xl-turbo",
			wantProfile: `export NEXUS_MM_ENV_PROFILE="diffusers"`,
			wantTokens:  []string{`export NEXUS_MM_PIPELINE_KIND="acestep15_xl_turbo_diffusers"`, `export NEXUS_MM_REPO="ACE-Music/acestep-v15-xl-turbo-diffusers"`},
		},
		{
			id:          "model-dots-tts-mf",
			wantProfile: `export NEXUS_MM_ENV_PROFILE="sglang-omni"`,
			wantTokens:  []string{`export NEXUS_MM_PIPELINE_KIND="dots_tts_sglang_omni"`, `export NEXUS_MM_MAX_NUM_SEQS="8"`, `export NEXUS_MM_STREAM_CHUNKED="on"`},
		},
		{
			id:          "model-qwen3-tts-06b-l4",
			wantProfile: `export NEXUS_MM_ENV_PROFILE="sglang-omni"`,
			wantTokens:  []string{`export NEXUS_MM_PIPELINE_KIND="qwen3_tts_06b_sglang_omni"`, `export NEXUS_MM_MAX_NUM_SEQS="12"`, `export NEXUS_MM_STREAM_CHUNKED="on"`},
		},
		{
			id:          "model-yue2-3b",
			wantProfile: `export NEXUS_MM_ENV_PROFILE="yue2"`,
			wantTokens:  []string{`export NEXUS_MM_AUX_REPOS="m-a-p/YuE2-Vae::config.json||m-a-p/YuE2-Vae::model.safetensors||m-a-p/YuE2-Vae::modeling_vae.py||m-a-p/YuE2-Vae::preprocessor_config.json||m-a-p/YuE2-Vae::weights_manifest.json"`},
		},
	}
	for _, tc := range audioEnvCases {
		rec, rErr := svc.GetRecipe(ctx, tc.id)
		if rErr != nil {
			t.Fatalf("获取配方 %s 失败: %v", tc.id, rErr)
		}
		if ResolveAdapter(rec).EngineKind() != string(catalog.EngineTTSServer) {
			t.Fatalf("配方 %s 应匹配 AudioAdapter (tts-server)", tc.id)
		}
		sc, sErr := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "")
		if sErr != nil {
			t.Fatalf("渲染 %s 失败: %v", tc.id, sErr)
		}
		if !strings.Contains(sc, tc.wantProfile) {
			t.Errorf("%s 脚本缺少预期隔离环境 %s", tc.id, tc.wantProfile)
		}
		for _, tok := range tc.wantTokens {
			if !strings.Contains(sc, tok) {
				t.Errorf("%s 脚本缺少 %q", tc.id, tok)
			}
		}
		assertBashSyntaxOK(t, bashBin, tc.id, sc)
	}

	// 4. 同卡共驻护栏端到端验证：先在 L4 节点上存在活跃 ASR，再同卡部署 SGLang Omni TTS -> 必须自动导出 NEXUS_MM_CO_RESIDENT="1"
	l4Node := "node-l4-co-resident-s90"
	now := core.UTCNowISO()
	insertTestNode(t, store, l4Node, "L4共驻护栏卡", "L4-24GB", 22.49, 200, "live", now)

	// 先独卡部署 Fun-ASR-Nano（无其他活跃 ASR/TTS，不应带 NEXUS_MM_CO_RESIDENT="1"）
	depASR, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-fun-asr-nano-2512",
		NodeID:   &l4Node,
		Params:   map[string]any{"port": 8091},
	}, "", "test")
	if err != nil {
		t.Fatalf("独卡部署 Fun-ASR-Nano 失败: %v", err)
	}
	if len(execStub.scripts) != 1 || strings.Contains(execStub.scripts[0], `NEXUS_MM_CO_RESIDENT="1"`) {
		t.Fatalf("独卡部署不应提前导出 NEXUS_MM_CO_RESIDENT=1")
	}
	_ = depASR

	// 再向同一张 L4 同卡共驻部署 Qwen3-TTS 0.6B L4（端口 8092）：必须自动导出 NEXUS_MM_CO_RESIDENT="1" 且不污染 params_json
	depTTS, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen3-tts-06b-l4",
		NodeID:   &l4Node,
		Params:   map[string]any{"port": 8092},
	}, "", "test")
	if err != nil {
		t.Fatalf("同卡共驻部署 Qwen3-TTS 0.6B L4 失败: %v", err)
	}
	if len(execStub.scripts) != 2 {
		t.Fatalf("预期捕获 2 次远端脚本执行，实际 %d", len(execStub.scripts))
	}
	if !strings.Contains(execStub.scripts[1], `export NEXUS_MM_CO_RESIDENT="1"`) {
		t.Fatalf("同卡已有活跃 ASR 时，部署 SGLang Omni TTS 必须自动导出 NEXUS_MM_CO_RESIDENT=\"1\" 触发安全降池")
	}
	if _, leaked := depTTS.Params[mmCoResidentRenderKey]; leaked {
		t.Fatalf("内部共驻标记键 %s 严禁落入数据库 params_json", mmCoResidentRenderKey)
	}
	// 验证控制面热调联动 BuiltinAudioControlsForBackend：对 SGLang Omni 并发档设 steps 必须被拦截
	stepVal := 12
	if _, err := svc.UpdateDeploymentTuning(ctx, depTTS.ID, RuntimeTuningConfig{Steps: &stepVal}, "", "test"); err == nil {
		t.Fatal("SGLang Omni 并发档热调传入不支持的 steps 必须返回 400 错误")
	}

	// 显式传 co_resident="on" 同样导出 NEXUS_MM_CO_RESIDENT="1"
	dotsRec, _ := svc.GetRecipe(ctx, "model-dots-tts-mf")
	dotsCoScript, err := RenderDeployScript(dotsRec, mergeRecipeParams(dotsRec, map[string]any{"co_resident": "on"}), "")
	if err != nil || !strings.Contains(dotsCoScript, `export NEXUS_MM_CO_RESIDENT="1"`) {
		t.Fatalf("显式传入 co_resident=on 必须导出 NEXUS_MM_CO_RESIDENT=\"1\"，err=%v", err)
	}
}

// TestS90DynamicVRAMArchitectureGuardsAndAll136NoDeadlock 验证视频/音频动态显存与磁盘联动、
// FP8/NVFP4/SGLang 硬件架构拦截，以及全部 136 款内置配方零落入 L4/T4 悬崖死锁区。
func TestS90DynamicVRAMArchitectureGuardsAndAll136NoDeadlock(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. 视频 quant_tag 动态联动显存与磁盘
	hyDef, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID: "model-hunyuan-video-15-l4", QuantTag: "fp16_4step", BatchSize: 1, ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	hyFP8, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID: "model-hunyuan-video-15-l4", QuantTag: "fp8_cfg_distilled", BatchSize: 1, ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(hyDef.RequiredVRAMGB-19.5) > 0.05 || math.Abs(hyDef.EstimatedDiskGB-31.0) > 0.1 {
		t.Fatalf("Hunyuan1.5 fp16_4step 显存/磁盘异常: vram=%.2f disk=%.1f", hyDef.RequiredVRAMGB, hyDef.EstimatedDiskGB)
	}
	if math.Abs(hyFP8.RequiredVRAMGB-13.5) > 0.05 || math.Abs(hyFP8.EstimatedDiskGB-23.0) > 0.1 {
		t.Fatalf("Hunyuan1.5 fp8_cfg_distilled 显存/磁盘未动态下调: vram=%.2f disk=%.1f", hyFP8.RequiredVRAMGB, hyFP8.EstimatedDiskGB)
	}
	// T4 上对 fp8_cfg_distilled 必须触发硬件架构拦截（即便 13.5 GiB < 13.80 GiB）
	for _, tier := range hyFP8.Tiers {
		if tier.GPUType == "T4-16GB" {
			if tier.Status != "blocked" || !strings.Contains(tier.Reason, "架构不兼容拦截") {
				t.Fatalf("Hunyuan1.5 fp8_cfg_distilled 在 T4 (<sm_80) 必须触发硬件架构拦截，实际 status=%s reason=%s", tier.Status, tier.Reason)
			}
		}
		if tier.GPUType == "L4-24GB" && tier.Status == "blocked" {
			t.Fatalf("Hunyuan1.5 fp8_cfg_distilled 在 L4-24GB 应放行，实际 blocked: %s", tier.Reason)
		}
	}

	// 2. 视频全部 FP8 档位（fp8 / fp8_4step / fp8_cfg_distilled / fp8_distilled_8step）在 T4/V100 (<sm_80) 硬拦截，NVFP4 在 <sm_100 硬拦截
	videoFP8Cases := []struct {
		id       string
		quantTag string
	}{
		{"model-wan22-t2v-a14b-l4-4step", "fp8_4step"},
		{"model-hunyuan-video-15-l4", "fp8_cfg_distilled"},
		{"model-ltx-video-13b-distilled", "fp8_distilled_8step"},
		{"model-ltx25-diffusers", "fp8"},
	}
	for _, tc := range videoFP8Cases {
		rec, rErr := svc.GetRecipe(ctx, tc.id)
		if rErr != nil {
			t.Fatal(rErr)
		}
		for _, oldGPU := range []string{"T4-16GB", "V100-16GB"} {
			if reason := checkGPUArchitectureBlock(oldGPU, &rec, map[string]any{"quant_tag": tc.quantTag}, rec.ModelRepo, false, tc.quantTag); reason == "" {
				t.Errorf("视频配方 %s (%s) 在 %s (<sm_80) 必须触发硬拦截", tc.id, tc.quantTag, oldGPU)
			}
		}
		if reason := checkGPUArchitectureBlock("L4-24GB", &rec, map[string]any{"quant_tag": tc.quantTag}, rec.ModelRepo, false, tc.quantTag); reason != "" {
			t.Errorf("视频配方 %s (%s) 在 L4-24GB (sm_89) 不应被架构拦截，实际=%s", tc.id, tc.quantTag, reason)
		}
		// 任意 NVFP4 在 L4/A100/H100 (<sm_100) 必须硬拦截，G4 Blackwell 放行
		for _, nonBW := range []string{"T4-16GB", "L4-24GB", "A100-80GB", "H100-80GB"} {
			if reason := checkGPUArchitectureBlock(nonBW, &rec, map[string]any{"quant_tag": "nvfp4"}, rec.ModelRepo, false, "nvfp4"); reason == "" {
				t.Errorf("视频 NVFP4 在 %s (<sm_100) 必须触发硬拦截", nonBW)
			}
		}
		if reason := checkGPUArchitectureBlock("G4-Blackwell-96GB", &rec, map[string]any{"quant_tag": "nvfp4"}, rec.ModelRepo, false, "nvfp4"); reason != "" {
			t.Errorf("视频 NVFP4 在 G4-Blackwell-96GB 应放行，实际=%s", reason)
		}
	}

	// 3. 音频 max_num_seqs 与 compute_type 动态显存重算，以及新 SGLang 配方 T4 硬拦截
	vox8, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID: "model-voxcpm2-l4", MaxNumSeqs: 8, BatchSize: 1, ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	vox16, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID: "model-voxcpm2-l4", MaxNumSeqs: 16, BatchSize: 1, ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if vox16.RequiredVRAMGB <= vox8.RequiredVRAMGB+1.5 {
		t.Fatalf("VoxCPM2 L4 并发路数 8 -> 16 应真实提高动态显存估算: 8路=%.2f 16路=%.2f", vox8.RequiredVRAMGB, vox16.RequiredVRAMGB)
	}

	fwFP16, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID: "model-faster-whisper-large-v3-turbo", Quantization: "float16", BatchSize: 1, ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	fwINT8, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID: "model-faster-whisper-large-v3-turbo", Quantization: "int8_float16", BatchSize: 1, ExtraOverheadGB: 2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if fwINT8.RequiredVRAMGB >= fwFP16.RequiredVRAMGB {
		t.Fatalf("faster-whisper 切 int8_float16 应降低动态显存: fp16=%.2f int8_float16=%.2f", fwFP16.RequiredVRAMGB, fwINT8.RequiredVRAMGB)
	}

	for _, sglID := range []string{"model-dots-tts-mf", "model-qwen3-tts-06b-l4"} {
		rec, _ := svc.GetRecipe(ctx, sglID)
		if reason := checkGPUArchitectureBlock("T4-16GB", &rec, nil, rec.ModelRepo, false, "bf16"); reason == "" {
			t.Errorf("新增 SGLang Omni 配方 %s 在 T4 (<sm_80) 必须触发硬件架构拦截", sglID)
		}
	}

	// 4. 全量 141 款内置配方严禁落入 L4 (20.69, 22.08] 或 T4 (13.80, 14.72] 悬崖死锁区
	allRecipes, err := svc.ListRecipes(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(allRecipes) != 141 {
		t.Fatalf("ListRecipes 应返回 141 款内置配方，实际 %d", len(allRecipes))
	}
	for _, rec := range allRecipes {
		v := rec.DefaultVRAMGB
		if v > 20.69 && v <= 22.08 {
			t.Errorf("配方 %s 默认动态显存 %.2f GiB 落入 L4 悬崖死锁区 (20.69, 22.08]", rec.ID, v)
		}
		if v > 13.80 && v <= 14.72 {
			t.Errorf("配方 %s 默认动态显存 %.2f GiB 落入 T4 悬崖死锁区 (13.80, 14.72]", rec.ID, v)
		}
	}
}
