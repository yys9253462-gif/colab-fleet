package runtimes

import (
	"strings"
	"testing"
)

// TestS71L4MediaRuntimeAndUncensoredLoRA 验证 L4 生图/语音启动脚本渲染、黑图守卫、faster-whisper 分支、
// 以及 LLM 通用无审查 LoRA 严格同底座白名单（禁止跨底座通用）。
func TestS71L4MediaRuntimeAndUncensoredLoRA(t *testing.T) {
	// 1. 渲染 Qwen-Image-2.1 Turbo：固定 8 步 sigma、SageAttention=off 防黑图、VAE tiling 与编码器卸载
	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:       "image",
		ModelID:        "Qwen/Qwen-Image-2.1-Turbo",
		Port:           8188,
		Steps:          8,
		Resolution:     "1024x1024",
		QuantTag:       "comfy_int8_w4a8",
		SageAttention:  "off",
		FastFP8Matmul:  "on",
		TorchCompile:   "off",
		TeaCache:       "off",
		VAETiling:      "on",
		EncoderOffload: "on",
		FixedSigmas:    "1.0,0.978453,0.95418,0.926626,0.89508,0.845148,0.704534,0.414568",
	})
	if err != nil {
		t.Fatalf("渲染 Qwen-Image-2.1 Turbo 启动脚本失败: %v", err)
	}
	for _, want := range []string{
		`export NEXUS_MM_SAGE_ATTENTION="off"`,
		`export NEXUS_MM_FAST_FP8_MATMUL="on"`,
		`export NEXUS_MM_TORCH_COMPILE="off"`,
		`export NEXUS_MM_TEACACHE="off"`,
		`export NEXUS_MM_VAE_TILING="on"`,
		`export NEXUS_MM_ENCODER_OFFLOAD="on"`,
		`export NEXUS_MM_FIXED_SIGMAS="1.0,0.978453,0.95418,0.926626,0.89508,0.845148,0.704534,0.414568"`,
		"blocked_qwen_black_image_guard",
	} {
		if !strings.Contains(script, want) {
			t.Errorf("渲染脚本缺少关键 L4 片段: %s", want)
		}
	}

	// 2. 非法 fixed_sigmas 注入必须被消毒拦截
	if _, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:    "image",
		ModelID:     "Qwen/Qwen-Image-2.1-Turbo",
		FixedSigmas: "1.0,$(id)",
	}); err == nil {
		t.Fatal("非法 fixed_sigmas 命令注入未被拦截")
	}

	// 3. faster-whisper 分支已正确拼装进托管语音转写服务源码
	asrSrc := TranscriptionServer()
	for _, want := range []string{"load_faster_whisper_engine", "run_faster_whisper_infer", `mode == "faster_whisper"`} {
		if !strings.Contains(asrSrc, want) {
			t.Errorf("TranscriptionServer 缺少 faster-whisper 分支关键字: %s", want)
		}
	}

	// 4. LLM 通用无审查 LoRA：已实核 4 组同底座放行，跨底座/未核实仓库一律拒绝
	for _, okRepo := range []string{
		"meta-models/Muse-Glimmer-1.5-30B-GGUF",
		"unsloth/Muse-Glimmer-1.5-30B-GGUF",
		"unsloth/Qwen4-35B-A3B-GGUF",
		"unsloth/Qwen3.8-27B-GGUF",
		"unsloth/gemma-4-26B-A4B-it-GGUF",
	} {
		out, err := RenderLlamaLauncher(LlamaParams{
			ModelID:        okRepo,
			QuantTag:       "Q4_K_M",
			CtxSize:        16384,
			Port:           8000,
			UncensoredLoRA: "on",
		})
		if err != nil {
			t.Fatalf("已实核同底座 %s 开启 uncensored_lora 应成功，实际 err=%v", okRepo, err)
		}
		spec, _ := LookupUncensoredLoRA(okRepo)
		if !strings.Contains(out, spec.Repo) || !strings.Contains(out, spec.File) {
			t.Errorf("模型 %s 渲染脚本未写入同底座 LoRA %s/%s", okRepo, spec.Repo, spec.File)
		}
	}
	for _, badRepo := range []string{
		"google/gemma-4-31B-it",
		"unsloth/Nemotron-3-Nano-30B-A3B-GGUF",
		"openbmb/MiniCPM-V-4.7-35B-A3B-gguf",
	} {
		if _, err := RenderLlamaLauncher(LlamaParams{
			ModelID:        badRepo,
			QuantTag:       "Q4_K_M",
			CtxSize:        16384,
			Port:           8000,
			UncensoredLoRA: "on",
		}); err == nil {
			t.Fatalf("无可用同底座 LoRA 的模型 %s 开启 uncensored_lora 必须拒绝", badRepo)
		}
	}
}
