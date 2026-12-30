package catalog

import (
	"slices"
	"strings"
	"testing"
)

// TestBuiltinVideoControlsAll11CatalogRecipes 全量核验 11 款内置视频配方的精确能力矩阵与非视频分类隔离。
func TestBuiltinVideoControlsAll11CatalogRecipes(t *testing.T) {
	cat := MustLoad()
	videos := cat.ByCategory(string(CategoryVideo))
	if len(videos) != 11 {
		t.Fatalf("内置视频模型总数应为 11，实际 %d", len(videos))
	}

	type wantCap struct {
		firstFrame   bool
		lastFrame    bool
		nativeCN     bool
		rewrite      bool
		rewriteMode  string
		hintContains []string
	}
	expected := map[string]wantCap{
		"model-minimax-h3": {
			firstFrame:   true,
			lastFrame:    true,
			nativeCN:     true,
			rewrite:      true,
			rewriteMode:  "builtin_h3_qwen3vl",
			hintContains: []string{"Qwen3-VL", "H3-Context-IR", "零额外显卡", "首帧", "尾帧"},
		},
		"model-ltx25-diffusers": {
			firstFrame:   true,
			lastFrame:    false,
			nativeCN:     false,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"首帧", "零额外下载", "英文提示词"},
		},
		"model-wan22-ti2v-5b": {
			firstFrame:   true,
			lastFrame:    false,
			nativeCN:     true,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"首帧", "UMT5", "中英文"},
		},
		"model-ltx-video-2b": {
			firstFrame:   true,
			lastFrame:    false,
			nativeCN:     false,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"首帧", "T5", "英文提示词"},
		},
		"model-ltx-video-13b-distilled": {
			firstFrame:   true,
			lastFrame:    false,
			nativeCN:     false,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"首帧", "T5", "英文提示词"},
		},
		"model-wan22-t2v-a14b": {
			firstFrame:   false,
			lastFrame:    false,
			nativeCN:     true,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"纯文生", "中英文"},
		},
		"model-wan22-t2v-a14b-l4-4step": {
			firstFrame:   false,
			lastFrame:    false,
			nativeCN:     true,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"纯文生", "中英文"},
		},
		"model-wan21-t2v-13b": {
			firstFrame:   false,
			lastFrame:    false,
			nativeCN:     true,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"纯文生", "中英文"},
		},
		"model-hunyuan-video-15-l4": {
			firstFrame:   false,
			lastFrame:    false,
			nativeCN:     true,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"纯文生", "中英文"},
		},
		"model-kandinsky5-t2v-lite": {
			firstFrame:   false,
			lastFrame:    false,
			nativeCN:     true,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"纯文生", "中英文"},
		},
		"model-helios-distilled": {
			firstFrame:   false,
			lastFrame:    false,
			nativeCN:     true,
			rewrite:      false,
			rewriteMode:  "",
			hintContains: []string{"纯文生", "中英文"},
		},
	}

	if len(expected) != len(videos) {
		t.Fatalf("期望能力矩阵条目数 %d 与目录视频数 %d 不一致", len(expected), len(videos))
	}

	i2vCount, lastFrameCount, rewriteCount := 0, 0, 0
	for _, spec := range videos {
		want, ok := expected[spec.ID]
		if !ok {
			t.Fatalf("测试矩阵缺少内置视频配方 %s", spec.ID)
		}
		got := BuiltinVideoControlsForSpec(spec)
		if !got.Known {
			t.Errorf("内置视频配方 %s 必须返回 Known=true", spec.ID)
		}
		if got.SupportsFirstFrame != want.firstFrame ||
			got.SupportsLastFrame != want.lastFrame ||
			got.NativeChinese != want.nativeCN ||
			got.BuiltinPromptRewrite != want.rewrite ||
			got.RewriteMode != want.rewriteMode {
			t.Errorf("配方 %s 能力矩阵偏差：实际 %+v，预期 first=%v last=%v cn=%v rewrite=%v mode=%q",
				spec.ID, got, want.firstFrame, want.lastFrame, want.nativeCN, want.rewrite, want.rewriteMode)
		}
		for _, sub := range want.hintContains {
			if !strings.Contains(got.RewriteHint, sub) {
				t.Errorf("配方 %s RewriteHint 缺少关键词 %q，实际 %q", spec.ID, sub, got.RewriteHint)
			}
		}
		if got.SupportsFirstFrame {
			i2vCount++
		}
		if got.SupportsLastFrame {
			lastFrameCount++
		}
		if got.BuiltinPromptRewrite {
			rewriteCount++
		}
	}

	if i2vCount != 5 || lastFrameCount != 1 || rewriteCount != 1 {
		t.Fatalf("能力汇总分布异常：预期 首帧=5 尾帧=1 内置改写=1，实际 首帧=%d 尾帧=%d 内置改写=%d",
			i2vCount, lastFrameCount, rewriteCount)
	}

	// 非视频分类（对话、生图、语音）调用 BuiltinVideoControlsForSpec 必须返回未登记零值。
	for _, nonVideoID := range []string{"model-qwen4-35b-a3b-fp8", "model-minimax-h3-image", "model-voxcpm2"} {
		spec, ok := cat.Get(nonVideoID)
		if !ok {
			t.Fatalf("内置目录缺少对照模型 %s", nonVideoID)
		}
		if ctrl := BuiltinVideoControlsForSpec(spec); ctrl.Known {
			t.Errorf("非视频模型 %s 不应命中 BuiltinVideoControlsForSpec: %+v", nonVideoID, ctrl)
		}
	}
}

// TestBuiltinVideoControlsWan22DisambiguationAndFallbacks 验证 Comfy-Org/Wan-2.2 同仓多配方消歧与 Diffusers 回退仓。
func TestBuiltinVideoControlsWan22DisambiguationAndFallbacks(t *testing.T) {
	// 1. 单参无消歧的 Comfy-Org/Wan-2.2 必须保守按纯文生处理，严防 A14B 纯文生误放行首帧图。
	for _, raw := range []string{"Comfy-Org/Wan-2.2", " comfy-org/wan-2.2 ", "Wan-2.2"} {
		ctrl := BuiltinVideoControls(raw)
		if !ctrl.Known || ctrl.SupportsFirstFrame || ctrl.SupportsLastFrame || !ctrl.NativeChinese || ctrl.BuiltinPromptRewrite {
			t.Errorf("无消歧入参 %q 必须保守返回 Known=true 且禁止首尾帧，实际 %+v", raw, ctrl)
		}
	}
	ambig := BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "", "")
	if !ambig.Known || ambig.SupportsFirstFrame || ambig.SupportsLastFrame {
		t.Fatalf("三参无消歧的 Comfy-Org/Wan-2.2 必须保守拒收参考图，实际 %+v", ambig)
	}

	// 2. 同仓显式消歧：按 recipeID 或 pipelineKind 精准区分 5B（支持首帧）与 A14B（纯文生）。
	by5BRecipe := BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "", "model-wan22-ti2v-5b")
	if !by5BRecipe.Known || !by5BRecipe.SupportsFirstFrame || by5BRecipe.SupportsLastFrame || !by5BRecipe.NativeChinese {
		t.Errorf("按 recipeID 消歧 Wan2.2 5B 失败: %+v", by5BRecipe)
	}
	by5BPipeline := BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "comfy_wan22_5b", "")
	if !by5BPipeline.Known || !by5BPipeline.SupportsFirstFrame || by5BPipeline.SupportsLastFrame {
		t.Errorf("按 pipelineKind 消歧 Wan2.2 5B 失败: %+v", by5BPipeline)
	}

	byA14BRecipe := BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "", "model-wan22-t2v-a14b-l4-4step")
	if !byA14BRecipe.Known || byA14BRecipe.SupportsFirstFrame || byA14BRecipe.SupportsLastFrame {
		t.Errorf("按 recipeID 消歧 Wan2.2 A14B L4 失败: %+v", byA14BRecipe)
	}
	byA14BPipeline := BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "comfy_wan22_a14b_4step", "")
	if !byA14BPipeline.Known || byA14BPipeline.SupportsFirstFrame || byA14BPipeline.SupportsLastFrame {
		t.Errorf("按 pipelineKind 消歧 Wan2.2 A14B L4 失败: %+v", byA14BPipeline)
	}

	// 3. 验证消歧优先级严格为 recipeID > pipelineKind > model。
	prioRecipe := BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "comfy_wan22_a14b_4step", "model-wan22-ti2v-5b")
	if !prioRecipe.SupportsFirstFrame {
		t.Errorf("recipeID 优先级必须高于 pipelineKind，实际 %+v", prioRecipe)
	}
	prioPipeline := BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "comfy_wan22_5b", "custom-user-recipe")
	if !prioPipeline.SupportsFirstFrame {
		t.Errorf("未知 recipeID 时必须回退到 pipelineKind 消歧，实际 %+v", prioPipeline)
	}

	// 4. Wan2.2 TI2V-5B 的 Diffusers bf16 回退仓库也必须支持首帧。
	for _, repo := range []string{"Wan-AI/Wan2.2-TI2V-5B-Diffusers", " wan-ai/wan2.2-ti2v-5b-diffusers "} {
		fb := BuiltinVideoControlsForBackend(repo, "", "")
		if !fb.Known || !fb.SupportsFirstFrame || fb.SupportsLastFrame || !fb.NativeChinese || fb.BuiltinPromptRewrite {
			t.Errorf("Wan2.2 TI2V-5B Diffusers 回退仓 %q 能力异常: %+v", repo, fb)
		}
	}

	// 5. 纯文生 Diffusers 回退仓库（Kandinsky-5.0 SFT / Wan2.1 1.3B）必须保持纯文生。
	for _, pureRepo := range []string{
		"kandinskylab/Kandinsky-5.0-T2V-Lite-sft-5s-Diffusers",
		"Wan-AI/Wan2.1-T2V-1.3B-Diffusers",
	} {
		fb := BuiltinVideoControls(pureRepo)
		if !fb.Known || fb.SupportsFirstFrame || fb.SupportsLastFrame || !fb.NativeChinese {
			t.Errorf("纯文生回退仓 %q 不应误开图生能力: %+v", pureRepo, fb)
		}
	}
}

// TestBuiltinVideoControlsLTXVideoDualTiersAndDiffusersFallback 验证 Lightricks/LTX-Video 双档（2B/13B）与 diffusers_bf16 回退档。
func TestBuiltinVideoControlsLTXVideoDualTiersAndDiffusersFallback(t *testing.T) {
	cases := []struct {
		name     string
		model    string
		pipeline string
		recipeID string
	}{
		{"2B_ComfyUI档", "Lightricks/LTX-Video", "comfy_ltx_video_2b", "model-ltx-video-2b"},
		{"2B_diffusers_bf16回退档", "Lightricks/LTX-Video", "", ""},
		{"13B_ComfyUI档", "Lightricks/LTX-Video", "comfy_ltx_video_13b", "model-ltx-video-13b-distilled"},
		{"短名兼容", "LTX-Video", "", ""},
	}
	for _, tc := range cases {
		ctrl := BuiltinVideoControlsForBackend(tc.model, tc.pipeline, tc.recipeID)
		if !ctrl.Known || !ctrl.SupportsFirstFrame || ctrl.SupportsLastFrame || ctrl.NativeChinese || ctrl.BuiltinPromptRewrite || ctrl.RewriteMode != "" {
			t.Errorf("用例[%s] LTX-Video 能力矩阵偏差: %+v", tc.name, ctrl)
		}
		if !strings.Contains(ctrl.RewriteHint, "首帧") || !strings.Contains(ctrl.RewriteHint, "英文") {
			t.Errorf("用例[%s] RewriteHint 应标明首帧图生与推荐英文提示词: %q", tc.name, ctrl.RewriteHint)
		}
	}
}

// TestVideoControlsValidateMediaRefsAllBranches 全分支覆盖 ValidateMediaRefs 校验与中文报错。
func TestVideoControlsValidateMediaRefsAllBranches(t *testing.T) {
	// 1. 未知自定义模型（Known=false）对任意首尾帧组合全部放行透传。
	custom := BuiltinVideoControlsForBackend("my-org/custom-video-v1", "", "custom-recipe-1")
	if custom.Known {
		t.Fatalf("未知自定义模型不应命中内置矩阵: %+v", custom)
	}
	for _, pair := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
		if err := custom.ValidateMediaRefs(pair[0], pair[1]); err != nil {
			t.Errorf("未知自定义模型 (%v,%v) 必须透传放行，实际 err=%v", pair[0], pair[1], err)
		}
	}

	// 2. MiniMax-H3 支持纯文生、仅首帧、仅尾帧、首尾双帧全部 4 种组合。
	h3 := BuiltinVideoControls("MiniMaxAI/MiniMax-H3")
	for _, pair := range [][2]bool{{false, false}, {true, false}, {false, true}, {true, true}} {
		if err := h3.ValidateMediaRefs(pair[0], pair[1]); err != nil {
			t.Errorf("MiniMax-H3 应支持 (%v,%v)，实际 err=%v", pair[0], pair[1], err)
		}
	}

	// 3. 仅支持首帧的模型（LTX-2.5 / Wan2.2 5B / LTX-Video）：放行无图与仅首帧，拒收尾帧。
	for _, ctrl := range []VideoControls{
		BuiltinVideoControls("unsloth/LTX-2.5-FP8"),
		BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "comfy_wan22_5b", ""),
		BuiltinVideoControls("Lightricks/LTX-Video"),
	} {
		if err := ctrl.ValidateMediaRefs(false, false); err != nil {
			t.Errorf("仅首帧模型无图请求应放行，实际 err=%v", err)
		}
		if err := ctrl.ValidateMediaRefs(true, false); err != nil {
			t.Errorf("仅首帧模型传首帧应放行，实际 err=%v", err)
		}
		if err := ctrl.ValidateMediaRefs(false, true); err == nil || !strings.Contains(err.Error(), "尾帧") {
			t.Errorf("仅首帧模型仅传尾帧必须拦截并说明不支持尾帧，实际 err=%v", err)
		}
		if err := ctrl.ValidateMediaRefs(true, true); err == nil || !strings.Contains(err.Error(), "尾帧") {
			t.Errorf("仅首帧模型同传首尾帧必须拦截并说明不支持尾帧，实际 err=%v", err)
		}
	}

	// 4. 纯文生模型与无消歧 Comfy-Org/Wan-2.2：仅放行无图，拒收任意首帧/尾帧组合。
	for _, ctrl := range []VideoControls{
		BuiltinVideoControls("Comfy-Org/Wan-2.2"),
		BuiltinVideoControlsForBackend("Comfy-Org/Wan-2.2", "comfy_wan22_a14b_4step", ""),
		BuiltinVideoControls("Comfy-Org/Hunyuan-Video-1.5"),
		BuiltinVideoControls("kandinskylab/Kandinsky-5.0-T2V-Lite-distilled16steps-5s"),
		BuiltinVideoControls("BestWishYsh/Helios-Distilled"),
	} {
		if err := ctrl.ValidateMediaRefs(false, false); err != nil {
			t.Errorf("纯文生模型无图请求应放行，实际 err=%v", err)
		}
		if err := ctrl.ValidateMediaRefs(true, false); err == nil || !strings.Contains(err.Error(), "首帧") {
			t.Errorf("纯文生模型传首帧必须拦截并说明不支持首帧，实际 err=%v", err)
		}
		if err := ctrl.ValidateMediaRefs(false, true); err == nil || !strings.Contains(err.Error(), "尾帧") {
			t.Errorf("纯文生模型传尾帧必须拦截并说明不支持尾帧，实际 err=%v", err)
		}
		if err := ctrl.ValidateMediaRefs(true, true); err == nil || !strings.Contains(err.Error(), "首帧") || !strings.Contains(err.Error(), "尾帧") {
			t.Errorf("纯文生模型同传首尾帧必须拦截并说明不支持首尾帧，实际 err=%v", err)
		}
	}
}

// TestVideoManifestAndGuidanceCapabilitiesAligned 验证 video.yaml 与 guidance/video.yaml 已与实证图生/改写能力同步，且保留 MiniMax-H3 冗余裁剪策略。
func TestVideoManifestAndGuidanceCapabilitiesAligned(t *testing.T) {
	cat := MustLoad()

	// MiniMax-H3 必须保持 ignore_patterns 裁剪不变（零额外下载），并同步首尾帧与内置改写文案。
	h3, ok := cat.Get("model-minimax-h3")
	if !ok || h3.Guide == nil {
		t.Fatal("缺少 model-minimax-h3 或其选型导购")
	}
	for _, pat := range []string{"FL2VA/*", "Ref2VA/*", "transformer_ref/*"} {
		if !slices.Contains(h3.Workflow.IgnorePatterns, pat) {
			t.Errorf("model-minimax-h3 必须保持 ignore_patterns 包含 %q，实际 %v", pat, h3.Workflow.IgnorePatterns)
		}
	}
	if strings.Contains(h3.Description, "暂不支持") || !strings.Contains(h3.Description, "Qwen3-VL") {
		t.Errorf("model-minimax-h3 描述应同步首尾帧与 Qwen3-VL 同卡改写能力: %s", h3.Description)
	}
	if strings.Contains(h3.Guide.AvoidWhen, "不支持图生") || !strings.Contains(h3.Guide.WhyChoose, "Qwen3-VL") {
		t.Errorf("model-minimax-h3 选型导购应去除旧限制并注明同卡改写: why=%q avoid=%q", h3.Guide.WhyChoose, h3.Guide.AvoidWhen)
	}

	// 其余 4 款支持首帧参考图的视频配方在清单描述与导购中不得残留「暂不支持参考图」。
	for _, id := range []string{"model-ltx25-diffusers", "model-wan22-ti2v-5b", "model-ltx-video-2b", "model-ltx-video-13b-distilled"} {
		spec, ok := cat.Get(id)
		if !ok || spec.Guide == nil {
			t.Fatalf("缺少视频模型 %s 或其选型导购", id)
		}
		if strings.Contains(spec.Description, "暂不支持") || !strings.Contains(spec.Description, "首帧") {
			t.Errorf("视频配方 %s 描述应如实注明支持首帧图生视频: %s", id, spec.Description)
		}
		if strings.Contains(spec.Guide.AvoidWhen, "暂不支持参考图") || strings.Contains(spec.Guide.AvoidWhen, "暂不支持传参考图") {
			t.Errorf("视频配方 %s 导购避坑文案仍残留过时图生限制: %s", id, spec.Guide.AvoidWhen)
		}
	}
}
