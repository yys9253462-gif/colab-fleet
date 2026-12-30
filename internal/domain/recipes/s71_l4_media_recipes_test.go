package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestS71L4MediaRecipesAndCorrections 校验 L4 生图/语音新配方、审查更正口径、NVFP4 全引擎拦截、
// LLM 无审查 LoRA 显存账增量以及 ASR+TTS 同卡常驻显存护栏。
func TestS71L4MediaRecipesAndCorrections(t *testing.T) {
	cat := catalog.MustLoad()
	if cat.Len() != 136 {
		t.Fatalf("内置配方总数应为 136，实际 %d", cat.Len())
	}

	// 1. FLUX 3 Image Klein 默认官方 int8-convrot + 必填 W4A8 upsampler + 官方固定 16 步
	flux3, ok := cat.Get("model-flux3-image-klein")
	if !ok {
		t.Fatal("缺少 model-flux3-image-klein")
	}
	if flux3.ModelRepo != "black-forest-labs/flux-3-image-klein-comfy" || flux3.Workflow.Steps != 16 || flux3.Workflow.PromptUpsampler != "w4a8_required" || !flux3.Workflow.GatedAccess {
		t.Fatalf("FLUX 3 Klein 更正口径不符: repo=%q steps=%d upsampler=%q gated=%v",
			flux3.ModelRepo, flux3.Workflow.Steps, flux3.Workflow.PromptUpsampler, flux3.Workflow.GatedAccess)
	}
	if !strings.Contains(flux3.Workflow.VRAMLedger, "17.75 GB") {
		t.Fatalf("FLUX 3 Klein 显存账应标明总账约 17.75 GB，实际=%q", flux3.Workflow.VRAMLedger)
	}

	// 2. Ming-Image-0.2-Design：官方 12 步 + Colab L4 实测峰值 21.8 GB / 2K 50~55s
	ming, ok := cat.Get("model-ming-image-02-design")
	if !ok {
		t.Fatal("缺少 model-ming-image-02-design")
	}
	if ming.Workflow.Steps != 12 || ming.Workflow.L4SpeedSource != "measured" || !strings.Contains(ming.Workflow.L4SpeedLabel, "50~55s") || !strings.Contains(ming.Workflow.VRAMLedger, "21.8 GB") {
		t.Fatalf("Ming-Image-0.2-Design 实测口径不符: steps=%d source=%q label=%q ledger=%q",
			ming.Workflow.Steps, ming.Workflow.L4SpeedSource, ming.Workflow.L4SpeedLabel, ming.Workflow.VRAMLedger)
	}

	// 3. Z-Image Turbo 升级为默认 Comfy INT8 8 步（并经量化路由保留 Diffusers BF16 9 步）；Qwen-Image-2.1 Turbo 默认 Comfy INT8+W4A8 + 固定 8 步 sigma + 防黑图 + 非商用
	zTurbo, _ := cat.Get("model-z-image-turbo")
	if zTurbo.ModelRepo != "Comfy-Org/Z-Image-Turbo" || zTurbo.Workflow.PipelineKind != "comfy_z_image_turbo" || zTurbo.Workflow.Steps != 8 || !strings.Contains(zTurbo.Description, "ComfyUI") || !strings.Contains(zTurbo.Description, "Diffusers") {
		t.Fatalf("Z-Image Turbo 升级后 Comfy 默认 8 步与双引擎口径不符: repo=%q pk=%q steps=%d desc=%q", zTurbo.ModelRepo, zTurbo.Workflow.PipelineKind, zTurbo.Workflow.Steps, zTurbo.Description)
	}
	if zBF16, okRoute := ResolveImageQuantRoute(&zTurbo, "bf16"); !okRoute || zBF16.ModelRepo != "Tongyi-MAI/Z-Image-Turbo" || zBF16.DefaultSteps != 9 || zBF16.GuidanceScale != "0.0" {
		t.Fatalf("Z-Image Turbo 的 bf16 路由应映射至 Tongyi-MAI/Z-Image-Turbo 9 步 guidance=0.0，实际 ok=%v route=%+v", okRoute, zBF16)
	}
	qwen21t, _ := cat.Get("model-qwen-image-21-turbo")
	const wantSigmas = "1.0,0.978453,0.95418,0.926626,0.89508,0.845148,0.704534,0.414568"
	if qwen21t.ModelRepo != "Comfy-Org/Qwen-Image-2.1" || qwen21t.Workflow.PipelineKind != "comfy_qwen_image_21_turbo" || qwen21t.Workflow.QuantTag != "comfy_int8_w4a8" || qwen21t.Workflow.FixedSigmas != wantSigmas || qwen21t.Workflow.SageAttention != "off" || qwen21t.Workflow.LicenseWarning == "" {
		t.Fatalf("Qwen-Image-2.1 Turbo Comfy INT8+W4A8 / 固定 sigma / SageAttention 防黑图 / 非商用警示异常: repo=%q wf=%+v", qwen21t.ModelRepo, qwen21t.Workflow)
	}

	// 4. MiniMax-H3-Image 大卡专属不下放；SenseVoice FunASR v1.1；Qwen3-ASR 2.35B；faster-whisper mobiuslabsgmbh；Fish S2 24GB 级
	h3, _ := cat.Get("model-minimax-h3-image")
	if h3.DefaultGPU != "G4-Blackwell-96GB" || h3.Workflow.L4TierStatus != "large_gpu_only" {
		t.Fatalf("MiniMax-H3-Image 不得下放 L4: gpu=%q tier=%q", h3.DefaultGPU, h3.Workflow.L4TierStatus)
	}
	sv, _ := cat.Get("model-funasr-sensevoice-small")
	if !strings.Contains(sv.LicenseName, "FunASR") || !strings.Contains(sv.Workflow.LicenseWarning, "FunASR v1.1") {
		t.Fatalf("SenseVoice-Small 许可证须标明 FunASR v1.1 有条件商用，实际 lic=%q warn=%q", sv.LicenseName, sv.Workflow.LicenseWarning)
	}
	qasr, _ := cat.Get("model-qwen3-asr-1.7b")
	if qasr.ParamsB < 2.0 || qasr.EstimatedVRAMGB < 7.0 {
		t.Fatalf("Qwen3-ASR 1.7B 须按 HF 实测 2.04B 重算显存账，实际 params=%.2f vram=%.2f", qasr.ParamsB, qasr.EstimatedVRAMGB)
	}
	fw, _ := cat.Get("model-faster-whisper-large-v3-turbo")
	if fw.ModelRepo != "mobiuslabsgmbh/faster-whisper-large-v3-turbo" || fw.Workflow.PipelineKind != "faster_whisper_asr" {
		t.Fatalf("faster-whisper 仓名或流水线异常: repo=%q pk=%q", fw.ModelRepo, fw.Workflow.PipelineKind)
	}
	fishS2, _ := cat.Get("model-fish-s2-pro")
	if fishS2.EstimatedVRAMGB < 19.0 || fishS2.Workflow.LicenseWarning == "" {
		t.Fatalf("Fish S2 Pro 须按 24GB 级显存标注并带非商用警告: vram=%.1f warn=%q", fishS2.EstimatedVRAMGB, fishS2.Workflow.LicenseWarning)
	}

	// 5. NVFP4 在 L4 上全引擎硬拦截（包括 diffusers-image，不再局限于 vLLM）
	imgRec := RecipeOut{
		ID:           "custom-nvfp4-img",
		Category:     "image",
		ModelRepo:    "black-forest-labs/flux-3-image-klein-comfy",
		DefaultQuant: "nvfp4",
		WorkflowJSON: map[string]any{"engine": "diffusers-image", "quant_tag": "nvfp4"},
	}
	if reason := checkGPUArchitectureBlock("L4-24GB", &imgRec, map[string]any{"quant_tag": "nvfp4"}, imgRec.ModelRepo, false, "nvfp4"); reason == "" {
		t.Fatal("L4 24GB 必须硬拦截生图 NVFP4 量化格式")
	}
	if reason := checkGPUArchitectureBlock("G4-Blackwell-96GB", &imgRec, map[string]any{"quant_tag": "nvfp4"}, imgRec.ModelRepo, false, "nvfp4"); reason != "" {
		t.Fatalf("G4 Blackwell 应放行生图 NVFP4，实际被拦截: %s", reason)
	}

	// 6. T4 硬拦截 vLLM-Omni L4 FP8 音频并发档
	voxL4Spec, _ := cat.Get("model-voxcpm2-l4")
	voxL4Rec := RecipeOut{
		ID:           voxL4Spec.ID,
		Category:     string(voxL4Spec.Category),
		ModelRepo:    voxL4Spec.ModelRepo,
		DefaultQuant: voxL4Spec.DefaultQuant,
		WorkflowJSON: voxL4Spec.Workflow.ToMap(),
	}
	if reason := checkGPUArchitectureBlock("T4-16GB", &voxL4Rec, nil, voxL4Rec.ModelRepo, false, "fp8"); reason == "" {
		t.Fatal("T4 (sm_75) 必须硬拦截 vLLM-Omni FP8 音频并发档")
	}

	// 7. LLM 通用无审查 LoRA 开启时显存账必须真实增加，关闭时为 0
	qwen4L4Spec, _ := cat.Get("model-qwen4-35b-a3b-l4-gguf")
	qwen4Rec := RecipeOut{
		ID:              qwen4L4Spec.ID,
		Category:        string(qwen4L4Spec.Category),
		ModelRepo:       qwen4L4Spec.ModelRepo,
		DefaultQuant:    qwen4L4Spec.DefaultQuant,
		ParamsB:         qwen4L4Spec.ParamsB,
		EstimatedVRAMGB: qwen4L4Spec.EstimatedVRAMGB,
		EstimatedDiskGB: qwen4L4Spec.EstimatedDiskGB,
		WorkflowJSON:    qwen4L4Spec.Workflow.ToMap(),
	}
	vramOff := EstimateDynamicVRAMGB(qwen4Rec, map[string]any{"uncensored_lora": "off"})
	vramOn := EstimateDynamicVRAMGB(qwen4Rec, map[string]any{"uncensored_lora": "on"})
	specLoRA, okLoRA := runtimes.LookupUncensoredLoRA(qwen4Rec.ModelRepo)
	if !okLoRA || specLoRA.VRAMDeltaGB <= 0 {
		t.Fatalf("unsloth/Qwen4-35B-A3B-GGUF 应命中已核实的同底座无审查 LoRA，实际 ok=%v spec=%+v", okLoRA, specLoRA)
	}
	if vramOn-vramOff < specLoRA.VRAMDeltaGB-0.02 {
		t.Fatalf("开启无审查 LoRA 后显存账必须计入 LoRA 占用（预期至少 +%.2f GiB），实际 off=%.2f on=%.2f", specLoRA.VRAMDeltaGB, vramOff, vramOn)
	}
	// 验证跨底座 LoRA 绝不误放行
	if _, bad := runtimes.LookupUncensoredLoRA("google/gemma-4-31B-it"); bad {
		t.Fatal("google/gemma-4-31B-it 不得跨底座匹配社区衍生底座 LoRA")
	}
}

// TestS71CoresidentASRTTSVRAMGuardrail 验证同卡同时部署 ASR 与 TTS 时，后端节点容量自动叠加 +1.5 GiB 共卡缓冲护栏。
func TestS71CoresidentASRTTSVRAMGuardrail(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()
	insertTestNode(t, store, "node-l4-co", "L4-共卡测试", "L4-24GB", 22.49, 200, "live", now)
	_, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 3.0 WHERE id = 'node-l4-co'`)
	if err != nil {
		t.Fatalf("更新测试节点已用显存失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	model_name, gateway_base_url, gateway_endpoint_url, gateway_protocol,
	runtime_tuning_json, mode, created_at
) VALUES (
	'dep-asr-1', 'model-faster-whisper-large-v3-turbo', 'faster-whisper large-v3-turbo',
	'node-l4-co', 'L4-共卡测试', 'running',
	'mobiuslabsgmbh/faster-whisper-large-v3-turbo', 'http://127.0.0.1:8000', 'http://127.0.0.1:8000',
	'audio-transcriptions', '{}', 'live', ?
)`, now)
	if err != nil {
		t.Fatalf("插入 ASR 活跃部署失败: %v", err)
	}

	// 新部署 TTS（Kokoro）至已有 ASR 的 L4 节点：必须检出 CoresidentAudioReserveGB == 1.5
	respTTS, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:            "model-kokoro-82m",
		IncludeNodeCapacity: true,
	})
	if err != nil {
		t.Fatalf("评估共卡 TTS 矩阵失败: %v", err)
	}
	if len(respTTS.NodeCapacities) != 1 {
		t.Fatalf("预期返回 1 个在线节点容量，实际 %d", len(respTTS.NodeCapacities))
	}
	capTTS := respTTS.NodeCapacities[0]
	if capTTS.CoresidentAudioReserveGB != 1.5 {
		t.Fatalf("ASR+TTS 共卡必须预留 1.5 GiB 缓冲护栏，实际=%v occupied=%v", capTTS.CoresidentAudioReserveGB, capTTS.OccupiedVRAMGB)
	}
	if capTTS.OccupiedVRAMGB < 4.49 {
		t.Fatalf("共卡已占显存应包含 ASR(3.0) + 共卡缓冲(1.5) = 4.5 GiB，实际=%.2f", capTTS.OccupiedVRAMGB)
	}

	// 再测同为 ASR（不触发 ASR+TTS 共卡）
	respASR, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:            "model-funasr-sensevoice-small",
		IncludeNodeCapacity: true,
	})
	if err != nil {
		t.Fatalf("评估同模态 ASR 矩阵失败: %v", err)
	}
	if respASR.NodeCapacities[0].CoresidentAudioReserveGB != 0 {
		t.Fatalf("同模态 ASR+ASR 不应误触发 ASR+TTS 跨模态缓冲，实际=%v", respASR.NodeCapacities[0].CoresidentAudioReserveGB)
	}
}
