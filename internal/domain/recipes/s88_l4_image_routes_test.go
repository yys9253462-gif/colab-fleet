package recipes

import (
	"context"
	"math"
	"os/exec"
	"slices"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func findLocalBashForTest(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	t.Skip("本机未找到 bash 可执行文件，跳过 bash -n 校验")
	return ""
}

func assertBashSyntaxOK(t *testing.T, bashBin, name, script string) {
	t.Helper()
	if strings.ContainsRune(script, '\r') {
		t.Fatalf("%s 渲染脚本含 CR 回车符", name)
	}
	cmd := exec.Command(bashBin, "-n")
	cmd.Stdin = strings.NewReader(script)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s 渲染脚本未通过 bash -n 语法校验: %v\n%s", name, err, string(out))
	}
}

// TestS88ImageQuantRoutesConsistencyWithCatalog 验证全部 25 款生图配方中，
// 凡暴露 quant_tag 选项的每一档位均能被 ResolveImageQuantRoute 精确解析，且默认档与 YAML 清单 100% 一致。
func TestS88ImageQuantRoutesConsistencyWithCatalog(t *testing.T) {
	cat := catalog.MustLoad()
	if cat.Len() != 141 {
		t.Fatalf("内置配方总数应为 141，实际 %d", cat.Len())
	}
	images := cat.ByCategory(string(catalog.CategoryImage))
	if len(images) != 25 {
		t.Fatalf("内置图像配方数应为 25，实际 %d", len(images))
	}

	multiCount := 0
	for _, m := range images {
		spec := m
		var quantOpts []string
		for _, p := range spec.ExtractedParams {
			if p.Key == "quant_tag" && len(p.Options) > 0 {
				quantOpts = append(quantOpts, p.Options...)
			}
		}
		if len(quantOpts) == 0 {
			continue
		}
		if len(quantOpts) > 1 {
			multiCount++
		}
		for _, opt := range quantOpts {
			route, ok := ResolveImageQuantRoute(&spec, opt)
			if !ok {
				t.Fatalf("配方 %s 暴露的 quant_tag=%q 未在 ResolveImageQuantRoute 中登记", spec.ID, opt)
			}
			if route.ModelRepo == "" || route.DefaultSteps <= 0 || route.VRAMGB <= 0 || route.DiskGB <= 0 {
				t.Fatalf("配方 %s 档位 %q 路由元数据不完整: %+v", spec.ID, opt, route)
			}
		}

		// 默认档位（传入空 quantTag）必须与 YAML 声明 100% 对齐
		defRoute, ok := ResolveImageQuantRoute(&spec, "")
		if !ok {
			t.Fatalf("配方 %s 默认量化档位未命中 ResolveImageQuantRoute", spec.ID)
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
		if defRoute.BaseRepo != spec.Workflow.BaseRepo {
			t.Errorf("%s 默认路由 BaseRepo=%q != YAML %q", spec.ID, defRoute.BaseRepo, spec.Workflow.BaseRepo)
		}
		if !slices.Equal(defRoute.AuxRepos, spec.Workflow.AuxRepos) {
			t.Errorf("%s 默认路由 AuxRepos=%v != YAML %v", spec.ID, defRoute.AuxRepos, spec.Workflow.AuxRepos)
		}
		if defRoute.LoRARepo != spec.Workflow.LoRARepo || defRoute.LoRAWeightName != spec.Workflow.LoRAWeightName {
			t.Errorf("%s 默认路由 LoRA=(%q,%q) != YAML (%q,%q)", spec.ID, defRoute.LoRARepo, defRoute.LoRAWeightName, spec.Workflow.LoRARepo, spec.Workflow.LoRAWeightName)
		}
		if defRoute.DefaultSteps != spec.Workflow.Steps {
			t.Errorf("%s 默认路由 DefaultSteps=%d != YAML %d", spec.ID, defRoute.DefaultSteps, spec.Workflow.Steps)
		}
		if defRoute.GuidanceScale != spec.Workflow.GuidanceScale {
			t.Errorf("%s 默认路由 GuidanceScale=%q != YAML %q", spec.ID, defRoute.GuidanceScale, spec.Workflow.GuidanceScale)
		}
		if math.Abs(defRoute.VRAMGB-spec.EstimatedVRAMGB) > 1e-6 {
			t.Errorf("%s 默认路由 VRAMGB=%.2f != YAML %.2f", spec.ID, defRoute.VRAMGB, spec.EstimatedVRAMGB)
		}
		if math.Abs(defRoute.DiskGB-spec.EstimatedDiskGB) > 1e-6 {
			t.Errorf("%s 默认路由 DiskGB=%.2f != YAML %.2f", spec.ID, defRoute.DiskGB, spec.EstimatedDiskGB)
		}
		if defRoute.SageAttention != spec.Workflow.SageAttention ||
			defRoute.FastFP8Matmul != spec.Workflow.FastFP8Matmul ||
			defRoute.EncoderOffload != spec.Workflow.EncoderOffload ||
			defRoute.TeaCache != spec.Workflow.TeaCache {
			t.Errorf("%s 默认路由加速开关与 YAML 不一致: route=(%q,%q,%q,%q) yaml=(%q,%q,%q,%q)",
				spec.ID,
				defRoute.SageAttention, defRoute.FastFP8Matmul, defRoute.EncoderOffload, defRoute.TeaCache,
				spec.Workflow.SageAttention, spec.Workflow.FastFP8Matmul, spec.Workflow.EncoderOffload, spec.Workflow.TeaCache,
			)
		}
	}
	if multiCount != 13 {
		t.Fatalf("多档位生图配方应恰好为 13 款，实际 %d", multiCount)
	}
}

// TestS88ImageRouteSwitchingRendersDistinctScriptsAndPreservesUserOverrides 验证切换 quant_tag 真实改变渲染脚本中的
// 模型仓库、管线类型、下载过滤、辅助仓、LoRA、默认步数与引导系数，同时尊重用户显式自定义步数与加速开关。
func TestS88ImageRouteSwitchingRendersDistinctScriptsAndPreservesUserOverrides(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	bashBin := findLocalBashForTest(t)

	// 1. Z-Image-Turbo：默认 Comfy INT8 (8步 CFG=1.0) <-> Diffusers FP8 (9步 CFG=0.0) <-> Diffusers BF16 (9步 CFG=0.0)
	ztRec, err := svc.GetRecipe(ctx, "model-z-image-turbo")
	if err != nil {
		t.Fatal(err)
	}
	ztDefaultScript, err := RenderDeployScript(ztRec, mergeRecipeParams(ztRec, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="Comfy-Org/Z-Image-Turbo"`,
		`export NEXUS_MM_PIPELINE_KIND="comfy_z_image_turbo"`,
		`export NEXUS_MM_STEPS="8"`,
		`export NEXUS_REQUIRED_DISK_GB="14.0"`,
		`export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="1.0"`,
		`export NEXUS_MM_ENCODER_OFFLOAD="off"`,
		`export NEXUS_MM_FAST_FP8_MATMUL="on"`,
		`split_files/diffusion_models/z_image_turbo_int8_convrot.safetensors`,
	} {
		if !strings.Contains(ztDefaultScript, want) {
			t.Errorf("Z-Image-Turbo 默认脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "z-image-turbo-default", ztDefaultScript)

	// 切到 bf16（通过 mergeRecipeParams 模拟真实部署弹窗传参，steps 未手改仍为默认 8 → 自动切为 9）
	ztBF16Params := mergeRecipeParams(ztRec, map[string]any{"quant_tag": "bf16"})
	if gotModel := resolveModelName(ztRec, ztBF16Params); gotModel != "Tongyi-MAI/Z-Image-Turbo" {
		t.Fatalf("Z-Image-Turbo 切 bf16 后 resolveModelName 应为 Tongyi-MAI/Z-Image-Turbo，实际 %q", gotModel)
	}
	ztBF16Script, err := RenderDeployScript(ztRec, ztBF16Params, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="Tongyi-MAI/Z-Image-Turbo"`,
		`export NEXUS_MM_PIPELINE_KIND=""`,
		`export NEXUS_MM_STEPS="9"`,
		`export NEXUS_MM_ALLOW_PATTERNS=""`,
		`export NEXUS_REQUIRED_DISK_GB="34.0"`,
		`export NEXUS_MM_QUANT_TAG="bf16"`,
		`export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="0.0"`,
		`export NEXUS_MM_ENCODER_OFFLOAD="on"`,
		`export NEXUS_MM_FAST_FP8_MATMUL="off"`,
	} {
		if !strings.Contains(ztBF16Script, want) {
			t.Errorf("Z-Image-Turbo bf16 脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "z-image-turbo-bf16", ztBF16Script)

	// 切到 fp8 且用户显式指定自定义步数 12 与关 sage_attention → 必须保留用户显式值
	ztFP8CustomParams := mergeRecipeParams(ztRec, map[string]any{
		"quant_tag":      "fp8",
		"steps":          12,
		"sage_attention": "off",
	})
	ztFP8CustomScript, err := RenderDeployScript(ztRec, ztFP8CustomParams, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="Tongyi-MAI/Z-Image-Turbo"`,
		`export NEXUS_MM_PIPELINE_KIND=""`,
		`export NEXUS_MM_STEPS="12"`,
		`export NEXUS_MM_QUANT_TAG="fp8"`,
		`export NEXUS_MM_SAGE_ATTENTION="off"`,
		`export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="0.0"`,
	} {
		if !strings.Contains(ztFP8CustomScript, want) {
			t.Errorf("Z-Image-Turbo fp8 用户自定义覆写脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "z-image-turbo-fp8-custom", ztFP8CustomScript)

	// 2. Qwen-Image-2.1-Turbo：默认 comfy_int8_w4a8 (关卸载) <-> bf16 (开卸载 + 切 Diffusers 仓)
	q21tRec, err := svc.GetRecipe(ctx, "model-qwen-image-21-turbo")
	if err != nil {
		t.Fatal(err)
	}
	q21tBF16Script, err := RenderDeployScript(q21tRec, mergeRecipeParams(q21tRec, map[string]any{"quant_tag": "bf16"}), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="Qwen/Qwen-Image-2.1-Turbo"`,
		`export NEXUS_MM_PIPELINE_KIND=""`,
		`export NEXUS_MM_ALLOW_PATTERNS=""`,
		`export NEXUS_MM_STEPS="8"`,
		`export NEXUS_REQUIRED_DISK_GB="34.0"`,
		`export NEXUS_MM_ENCODER_OFFLOAD="on"`,
		`export NEXUS_MM_SAGE_ATTENTION="off"`,
	} {
		if !strings.Contains(q21tBF16Script, want) {
			t.Errorf("Qwen-Image-2.1-Turbo bf16 脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "qwen-image-21-turbo-bf16", q21tBF16Script)

	// 3. Qwen-Image-2512 L4 GGUF：4步闪电 LoRA <-> 8步闪电 LoRA + base_repo 透传
	q2512Rec, err := svc.GetRecipe(ctx, "model-qwen-image-2512-l4-gguf")
	if err != nil {
		t.Fatal(err)
	}
	q2512S4, err := RenderDeployScript(q2512Rec, mergeRecipeParams(q2512Rec, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q2512S4, `export NEXUS_MM_BASE_REPO="Qwen/Qwen-Image-2512"`) ||
		!strings.Contains(q2512S4, `export NEXUS_MM_LORA_WEIGHT="Qwen-Image-2512-Lightning-4steps-V1.0-bf16.safetensors"`) ||
		!strings.Contains(q2512S4, `export NEXUS_MM_STEPS="4"`) {
		t.Fatalf("Qwen-Image-2512 默认 4 步脚本未正确注入 base_repo 与 4 步闪电 LoRA")
	}
	q2512S8, err := RenderDeployScript(q2512Rec, mergeRecipeParams(q2512Rec, map[string]any{"quant_tag": "Q4_K_M_8step"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(q2512S8, `export NEXUS_MM_LORA_WEIGHT="Qwen-Image-2512-Lightning-8steps-V1.0-bf16.safetensors"`) ||
		!strings.Contains(q2512S8, `export NEXUS_MM_STEPS="8"`) {
		t.Fatalf("Qwen-Image-2512 切 Q4_K_M_8step 后未切换 8 步闪电 LoRA 与步数")
	}
	assertBashSyntaxOK(t, bashBin, "qwen-image-2512-8step", q2512S8)

	// 4. Chroma1-HD：默认 fp8_mixed 三仓拼装 <-> bf16 原仓清 aux_repos
	chromaRec, err := svc.GetRecipe(ctx, "model-chroma1-hd")
	if err != nil {
		t.Fatal(err)
	}
	chromaFP8, err := RenderDeployScript(chromaRec, mergeRecipeParams(chromaRec, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(chromaFP8, `export NEXUS_MM_PIPELINE_KIND="comfy_chroma1_hd"`) ||
		!strings.Contains(chromaFP8, `comfyanonymous/flux_text_encoders::t5xxl_fp8_e4m3fn_scaled.safetensors||Comfy-Org/Z-Image-Turbo::split_files/vae/ae.safetensors`) {
		t.Fatalf("Chroma1-HD 默认 fp8_mixed 脚本未透传双辅助仓")
	}
	chromaBF16, err := RenderDeployScript(chromaRec, mergeRecipeParams(chromaRec, map[string]any{"quant_tag": "bf16"}), "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`export NEXUS_MM_REPO="lodestones/Chroma1-HD"`,
		`export NEXUS_MM_PIPELINE_KIND=""`,
		`export NEXUS_MM_STEPS="28"`,
		`export NEXUS_REQUIRED_DISK_GB="32.0"`,
		`export NEXUS_MM_AUX_REPOS=""`,
		`export NEXUS_MM_ENCODER_OFFLOAD="on"`,
	} {
		if !strings.Contains(chromaBF16, want) {
			t.Errorf("Chroma1-HD bf16 脚本缺少 %q", want)
		}
	}
	assertBashSyntaxOK(t, bashBin, "chroma1-hd-bf16", chromaBF16)

	// 5. MOSS-Image：默认 8步 DMD (带 aux_repos, CFG=1.0) <-> 25步 SFT (清 aux_repos, CFG=2.5)
	mossRec, err := svc.GetRecipe(ctx, "model-moss-image-kromoss")
	if err != nil {
		t.Fatal(err)
	}
	mossDMD, err := RenderDeployScript(mossRec, mergeRecipeParams(mossRec, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mossDMD, `export NEXUS_MM_AUX_REPOS="lodestones/MOSS-Image-SFT-8-steps-dmd::lora.safetensors"`) ||
		!strings.Contains(mossDMD, `export NEXUS_MM_STEPS="8"`) ||
		!strings.Contains(mossDMD, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="1.0"`) {
		t.Fatalf("MOSS-Image 默认 8 步 DMD 脚本异常")
	}
	mossSFT, err := RenderDeployScript(mossRec, mergeRecipeParams(mossRec, map[string]any{"quant_tag": "int8_sft_25step"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(mossSFT, `export NEXUS_MM_AUX_REPOS=""`) ||
		!strings.Contains(mossSFT, `export NEXUS_MM_STEPS="25"`) ||
		!strings.Contains(mossSFT, `export NEXUS_REQUIRED_DISK_GB="15.0"`) ||
		!strings.Contains(mossSFT, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="2.5"`) {
		t.Fatalf("MOSS-Image 切 25 步 SFT 后未清空 DMD 辅助仓或未更新步数与引导系数")
	}
	assertBashSyntaxOK(t, bashBin, "moss-image-sft-25step", mossSFT)

	// 6. 全部 5 款新增 L4 生图配方：逐一验证渲染脚本、关键元数据透传与真实 bash -n 语法通过
	newFive := []struct {
		id           string
		wantContains []string
	}{
		{"model-krea2-turbo", []string{`export NEXUS_MM_REPO="Comfy-Org/Krea-2"`, `export NEXUS_MM_PIPELINE_KIND="comfy_krea2_turbo"`, `export NEXUS_MM_STEPS="8"`, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="1.0"`}},
		{"model-ernie-image-turbo", []string{`export NEXUS_MM_REPO="baidu/ERNIE-Image-Turbo"`, `export NEXUS_MM_QUANT_TAG="fp8"`, `export NEXUS_MM_PROMPT_UPSAMPLER="off"`, `export NEXUS_MM_STEPS="8"`, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="1.0"`}},
		{"model-flux2-klein-9b-kv", []string{`export NEXUS_MM_REPO="black-forest-labs/FLUX.2-klein-9b-kv-fp8"`, `export NEXUS_MM_PIPELINE_KIND="comfy_flux2_klein_9b"`, `Comfy-Org/Flux-2-Klein-9B::split_files/text_encoders/qwen_3_8b_fp8mixed.safetensors||Comfy-Org/Flux-2-Klein-9B::split_files/vae/flux2-vae.safetensors`, `export NEXUS_MM_STEPS="4"`}},
		{"model-p-image-oss", []string{`export NEXUS_MM_REPO="PrunaAI/P-Image-OSS-Comfy"`, `export NEXUS_MM_PIPELINE_KIND="comfy_p_image_oss"`, `export NEXUS_MM_STEPS="8"`, `export NEXUS_MM_FIXED_SIGMAS="1.0,0.984753,0.967905,0.951688,0.925372,0.881923,0.810083,0.528718,0.0"`}},
		{"model-moss-image-kromoss", []string{`export NEXUS_MM_REPO="Comfy-Org/MOSS-Image"`, `export NEXUS_MM_PIPELINE_KIND="comfy_moss_image"`, `lodestones/MOSS-Image-SFT-8-steps-dmd::lora.safetensors`}},
	}
	for _, item := range newFive {
		rec, err := svc.GetRecipe(ctx, item.id)
		if err != nil {
			t.Fatalf("读取新增生图配方 %s 失败: %v", item.id, err)
		}
		sc, err := RenderDeployScript(rec, mergeRecipeParams(rec, nil), "")
		if err != nil {
			t.Fatalf("渲染新增生图配方 %s 失败: %v", item.id, err)
		}
		for _, tok := range item.wantContains {
			if !strings.Contains(sc, tok) {
				t.Errorf("新增生图配方 %s 渲染脚本缺少 %q", item.id, tok)
			}
		}
		assertBashSyntaxOK(t, bashBin, item.id, sc)
	}

	// 7. 单档位配方（不在路由表中的模型如 model-flux3-image-klein）同样完整透传 GuidanceScale
	flux3Rec, err := svc.GetRecipe(ctx, "model-flux3-image-klein")
	if err != nil {
		t.Fatal(err)
	}
	flux3Script, err := RenderDeployScript(flux3Rec, mergeRecipeParams(flux3Rec, nil), "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(flux3Script, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="1.0"`) {
		t.Fatalf("单档位生图配方 model-flux3-image-klein 未透传 default_guidance_scale")
	}
	assertBashSyntaxOK(t, bashBin, "flux3-image-klein", flux3Script)
}

// TestS88ImageDynamicVRAMDiskAndT4FP8ArchitectureGuards 验证：
// 1）显存与磁盘预算随 quant_tag 切换即时联动（含大卡直驻阶跃）；
// 2）T4 (sm_75) 严格硬拦截 RequiresFP8GPU 路线与 quant_tag 含 fp8/fp8_mixed 的生图配置（不再依赖仓名含 -fp8），
//    同时放行 T4 兼容的 bf16 档位，且 force_override 不可绕过；
// 3）L4 继续硬拦截生图 NVFP4。
func TestS88ImageDynamicVRAMDiskAndT4FP8ArchitectureGuards(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. 显存与磁盘随 quant_tag 动态联动
	dynamicCases := []struct {
		id       string
		quantA   string
		vramA    float64
		diskA    float64
		quantB   string
		vramB    float64
		diskB    float64
	}{
		{"model-z-image-turbo", "int8_convrot", 15.0, 14.0, "bf16", 18.5, 34.0},
		{"model-qwen-image-21", "comfy_int8_w4a8", 16.5, 16.0, "bf16", 23.5, 35.0},
		{"model-krea2-raw", "int8_convrot", 17.5, 20.0, "bf16", 26.0, 36.0},
		{"model-ideogram-46-dev", "int8_convrot", 15.0, 22.0, "bf16", 26.0, 40.0},
		{"model-ernie-image", "bf16", 19.0, 34.0, "fp8", 15.5, 34.0},
		{"model-ernie-image-turbo", "fp8", 15.5, 34.0, "bf16", 19.0, 34.0},
		{"model-flux2-klein-4b", "bf16", 12.0, 18.0, "fp8", 10.5, 18.0},
		{"model-longcat-image", "bf16", 18.5, 32.0, "fp8", 15.0, 32.0},
		{"model-chroma1-hd", "fp8_mixed", 16.5, 16.0, "bf16", 20.0, 32.0},
		{"model-moss-image-kromoss", "int8_dmd_8step", 15.5, 16.0, "int8_sft_25step", 14.5, 15.0},
	}
	for _, tc := range dynamicCases {
		matA, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID: tc.id, Quantization: tc.quantA, ExtraOverheadGB: 2,
		})
		if err != nil {
			t.Fatalf("%s(%s) 显存矩阵核算失败: %v", tc.id, tc.quantA, err)
		}
		matB, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID: tc.id, Quantization: tc.quantB, ExtraOverheadGB: 2,
		})
		if err != nil {
			t.Fatalf("%s(%s) 显存矩阵核算失败: %v", tc.id, tc.quantB, err)
		}
		if math.Abs(matA.RequiredVRAMGB-tc.vramA) > 0.05 || math.Abs(matA.EstimatedDiskGB-tc.diskA) > 0.1 {
			t.Errorf("%s(%s) 预期显存=%.2f/磁盘=%.1f，实际显存=%.2f/磁盘=%.1f",
				tc.id, tc.quantA, tc.vramA, tc.diskA, matA.RequiredVRAMGB, matA.EstimatedDiskGB)
		}
		if math.Abs(matB.RequiredVRAMGB-tc.vramB) > 0.05 || math.Abs(matB.EstimatedDiskGB-tc.diskB) > 0.1 {
			t.Errorf("%s(%s) 预期显存=%.2f/磁盘=%.1f，实际显存=%.2f/磁盘=%.1f",
				tc.id, tc.quantB, tc.vramB, tc.diskB, matB.RequiredVRAMGB, matB.EstimatedDiskGB)
		}
	}

	// 验证 model-qwen-image-21 默认 comfy_int8_w4a8 在 L4 为 safe，切 bf16 在 L4 为 blocked 并推荐 A100-40GB
	q21Comfy, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: "model-qwen-image-21", Quantization: "comfy_int8_w4a8", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if q21Comfy.RecommendedGPU == nil || *q21Comfy.RecommendedGPU != "L4-24GB" {
		t.Fatalf("model-qwen-image-21 默认 comfy_int8_w4a8 应推荐 L4-24GB，实际 %v", q21Comfy.RecommendedGPU)
	}
	q21BF16, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: "model-qwen-image-21", Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if q21BF16.RecommendedGPU == nil || *q21BF16.RecommendedGPU != "A100-40GB" {
		t.Fatalf("model-qwen-image-21 切 bf16 应跳过 L4 推荐 A100-40GB，实际 %v", q21BF16.RecommendedGPU)
	}

	// 2. T4 (< sm_80) 硬件架构硬拦截校验：仓名不含 -fp8 的在线 FP8 / fp8_mixed / RequiresFP8GPU 路线均须拦截
	t4BlockedCases := []struct {
		id    string
		quant string
	}{
		{"model-flux2-klein-4b", "fp8"},
		{"model-ernie-image", "fp8"},
		{"model-ernie-image-turbo", "fp8"},
		{"model-longcat-image", "fp8"},
		{"model-z-image-turbo", "int8_convrot"},
		{"model-z-image-turbo", "fp8"},
		{"model-z-image-base", "int8_convrot"},
		{"model-chroma1-hd", "fp8_mixed"},
		{"model-flux2-klein-9b-kv", "fp8"},
	}
	for _, tc := range t4BlockedCases {
		rec, err := svc.GetRecipe(ctx, tc.id)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", tc.id, err)
		}
		mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID: tc.id, Quantization: tc.quant, ExtraOverheadGB: 2,
		})
		if err != nil {
			t.Fatalf("核算 %s(%s) 失败: %v", tc.id, tc.quant, err)
		}
		foundT4 := false
		for _, tier := range mat.Tiers {
			if tier.GPUType == "T4-16GB" {
				foundT4 = true
				if tier.Status != "blocked" || !strings.Contains(tier.Reason, "显卡架构不兼容拦截") {
					t.Errorf("%s(%s) 在 T4-16GB 上必须触发 FP8 硬件架构硬拦截，实际 status=%s reason=%s",
						tc.id, tc.quant, tier.Status, tier.Reason)
				}
			}
		}
		if !foundT4 {
			t.Fatalf("矩阵缺少 T4-16GB 档位")
		}
		// 部署期 adaptGPUArchitecture 同样不可被 force_override 绕过
		if _, err := adaptGPUArchitecture("T4-16GB", rec, map[string]any{"quant_tag": tc.quant}, true); err == nil {
			t.Errorf("%s(%s) 在 T4-16GB 上部署门禁未拦截（force_override 不得绕过硬件架构限制）", tc.id, tc.quant)
		}
	}

	// 3. T4 放行 model-flux2-klein-4b 默认 bf16（12.0 GiB <= 13.80 GiB），且切换 fp8 后推荐显卡自动由 T4 升至 L4
	kleinBF16, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: "model-flux2-klein-4b", Quantization: "bf16", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if kleinBF16.RecommendedGPU == nil || *kleinBF16.RecommendedGPU != "T4-16GB" {
		t.Fatalf("model-flux2-klein-4b 默认 bf16 应兼容并推荐 T4-16GB，实际 %v", kleinBF16.RecommendedGPU)
	}
	kleinFP8, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: "model-flux2-klein-4b", Quantization: "fp8", ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if kleinFP8.RecommendedGPU == nil || *kleinFP8.RecommendedGPU != "L4-24GB" {
		t.Fatalf("model-flux2-klein-4b 切 fp8 后 T4 拦截应推荐 L4-24GB，实际 %v", kleinFP8.RecommendedGPU)
	}

	// 4. L4 仍对生图 nvfp4 执行硬件架构硬拦截
	kleinRec, err := svc.GetRecipe(ctx, "model-flux2-klein-4b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adaptGPUArchitecture("L4-24GB", kleinRec, map[string]any{"quant_tag": "nvfp4"}, true); err == nil {
		t.Fatal("L4-24GB 必须继续硬拦截生图 nvfp4")
	}
}
