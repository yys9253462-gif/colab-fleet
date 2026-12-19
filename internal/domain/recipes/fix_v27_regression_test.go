// 本文件覆盖 v2.2.27 审计修复项的真实行为单测：
// 1. [P1-07 适配侧] 克隆语音转写配方稳定注入、SenseVoice 补装依赖、禁止对嵌入 Python 源码执行盲目占位符替换；
// 2. [P1-34] 音频部署热调默认音色联查 voice_profiles 自定义音色库（克隆与训练家族强校验）；
// 3. [P1-35] 自动选卡前置过滤 T4 原生 FP8 硬件冲突与 T4 动态量化降级前置试算；
// 4. [P2] 节点重置与自动选卡接入活跃训练检查钩子，及本地目录变更回调防跨副本回环。
package recipes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestP107ASRCloneSenseVoiceDepsAndPythonSourceIntegrity(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. 克隆两个内置语音转写配方后，渲染脚本必须持续注入平台转写服务端而非退化为废弃内联脚本
	for _, tc := range []struct {
		builtinID  string
		wantEngine string
		wantDeps   []string
	}{
		{
			builtinID:  "model-whisper-large-v3-turbo",
			wantEngine: "NEXUS_ASR=whisper",
			wantDeps:   []string{"transformers", "accelerate", "huggingface_hub"},
		},
		{
			builtinID:  "model-funasr-sensevoice-small",
			wantEngine: "NEXUS_ASR=sensevoice",
			wantDeps:   []string{"funasr", "modelscope", "huggingface_hub"},
		},
	} {
		t.Run(tc.builtinID, func(t *testing.T) {
			cloned, err := svc.CloneRecipe(ctx, tc.builtinID, "admin")
			if err != nil {
				t.Fatalf("克隆内置语音转写配方 %s 失败: %v", tc.builtinID, err)
			}
			if cloned.Recipe.Builtin {
				t.Fatalf("克隆副本不应标记为 builtin=true")
			}

			// 刻意传入与 transcription_server.py 源码中花括号片段（如 {mid}、{device}）撞名的参数，验证不会破坏嵌入 Python 代码
			params := mergeRecipeParams(cloned.Recipe, map[string]any{
				"mid":    "BROKEN_BRACE_INJECTION",
				"device": "BROKEN_DEVICE_INJECTION",
				"sep":    "BROKEN_SEP_INJECTION",
				"status": "BROKEN_STATUS",
				"model":  "BROKEN_MODEL",
				"text":   "BROKEN_TEXT",
			})
			script, err := RenderDeployScript(cloned.Recipe, params, "")
			if err != nil {
				t.Fatalf("渲染克隆转写配方脚本失败: %v", err)
			}
			if !strings.Contains(script, tc.wantEngine) {
				t.Fatalf("克隆转写配方退化，未注入 %s；脚本片段：%s", tc.wantEngine, trimSnippet(script, 300))
			}
			if !strings.Contains(script, "WEBVTT") || !strings.Contains(script, "application/x-subrip") {
				t.Fatalf("克隆转写配方丢失字幕导出能力（未注入 transcription_server.py）")
			}
			for _, dep := range tc.wantDeps {
				if !strings.Contains(script, dep) {
					t.Fatalf("转写配方 %s 缺少必需依赖包 %q", tc.builtinID, dep)
				}
			}
			if strings.Contains(script, "BROKEN_BRACE_INJECTION") || strings.Contains(script, "BROKEN_DEVICE_INJECTION") || strings.Contains(script, "BROKEN_SEP_INJECTION") || !strings.Contains(script, "{mid}") || !strings.Contains(script, "{device}") {
				t.Fatalf("嵌入 Python 源码被盲目 {key} 模板替换破坏")
			}
			if strings.Contains(script, "trust_remote_code=True") {
				t.Fatalf("克隆转写配方不得退化回含 trust_remote_code=True 的废弃脚本")
			}
		})
	}

	// 2. 兼容按协议与引擎特征（无 pipeline_kind）声明的自定义转写配方
	legacyASR := RecipeOut{
		ID:        "recipe-legacy-sv",
		Name:      "历史克隆 SenseVoice",
		Category:  "audio",
		Builtin:   false,
		ModelRepo: "FunAudioLLM/SenseVoiceSmall",
		WorkflowJSON: map[string]any{
			"engine":           "transformers-audio",
			"gateway_protocol": "openai-audio",
			"model_id":         "FunAudioLLM/SenseVoiceSmall",
			"port":             8095,
		},
	}
	if proto, _ := resolveProtocolAndScopes(legacyASR); proto != string(catalog.ProtocolAudioTranscriptions) {
		t.Fatalf("按引擎特征识别的转写配方协议应归正为 audio-transcriptions，实际 %q", proto)
	}
	legacyScript, err := RenderDeployScript(legacyASR, nil, "")
	if err != nil {
		t.Fatalf("渲染特征匹配的转写配方失败: %v", err)
	}
	if !strings.Contains(legacyScript, "NEXUS_ASR=sensevoice") || !strings.Contains(legacyScript, "modelscope") || !strings.Contains(legacyScript, "huggingface_hub") {
		t.Fatalf("特征匹配转写配方未正确注入 SenseVoice 服务端及依赖")
	}

	// 3. 反向验证：克隆后若用户显式修改自定义启动命令（use_custom_start_command=true），必须尊重用户命令不强行覆盖
	clonedWhisper, err := svc.CloneRecipe(ctx, "model-whisper-large-v3-turbo", "admin")
	if err != nil {
		t.Fatal(err)
	}
	customCmd := "python3 my_custom_asr.py --port {port} --model {model_id}"
	patched, err := svc.UpdateCustomRecipe(ctx, clonedWhisper.Recipe.ID, RecipePatchRequest{StartCommand: &customCmd}, "admin")
	if err != nil {
		t.Fatalf("更新克隆配方自定义命令失败: %v", err)
	}
	patchedScript, err := RenderDeployScript(patched, mergeRecipeParams(patched, nil), "")
	if err != nil {
		t.Fatalf("渲染用户自定义启动命令失败: %v", err)
	}
	if !strings.Contains(patchedScript, "my_custom_asr.py --port 8090") || strings.Contains(patchedScript, "NEXUS_ASR=whisper") {
		t.Fatalf("用户显式覆盖 start_command 后不应再强行注入内置转写脚本")
	}
}

func TestP134AudioTuningSupportsCustomVoiceProfiles(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	node := "node-audio-voices"
	insertTestNode(t, store, node, "语音测试卡", "A100-40GB", 40, 200, "simulation", core.UTCNowISO())

	// 写入「我的音色」夹具：1 个有效克隆音色、1 个 VoxCPM2 训练音色、1 个 Qwen3-TTS 训练音色、1 个缺录音的坏克隆记录
	now := core.UTCNowISO()
	for _, row := range []struct {
		id, name, key, kind, trainModel string
		audio                           []byte
	}{
		{"voice-clone-01", "我的女声克隆", "我的女声克隆", "clone", "", []byte("RIFFxxxxWAVEfmt ")},
		{"voice-lora-vox", "小美Vox", "小美vox", "lora", "voxcpm2", nil},
		{"voice-lora-qwen", "大壮Qwen", "大壮qwen", "lora", "qwen3tts", nil},
		{"voice-empty-clone", "空录音克隆", "空录音克隆", "clone", "", nil},
	} {
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO voice_profiles (id, name, name_key, kind, train_model, ref_audio, created_at, updated_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			row.id, row.name, row.key, row.kind, row.trainModel, row.audio, now, now); err != nil {
			t.Fatalf("插入自定义音色夹具 %s 失败: %v", row.id, err)
		}
	}

	deployAudio := func(recipeID string, port int) RecipeDeploymentOut {
		t.Helper()
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:      recipeID,
			NodeID:        &node,
			Params:        map[string]any{"port": port},
			ForceOverride: true,
		}, "https://gw.example.test", "admin")
		if err != nil {
			t.Fatalf("部署内置音频模型 %s 失败: %v", recipeID, err)
		}
		return dep
	}

	voxDep := deployAudio("model-voxcpm2", 8090)
	chatDep := deployAudio("model-chatterbox-mtl", 8091)
	qwenDep := deployAudio("model-qwen3-tts-customvoice", 8092)
	kokoroDep := deployAudio("model-kokoro-82m", 8093)

	strPtr := func(s string) *string { return &s }
	f64Ptr := func(v float64) *float64 { return &v }

	// 1. VoxCPM2：放行克隆音色与 voxcpm2 训练音色（不区分大小写），拦截错家族、未知音色、空录音及非法语速
	if out, err := svc.UpdateDeploymentTuning(ctx, voxDep.ID, RuntimeTuningConfig{Voice: strPtr("我的女声克隆")}, "", "admin"); err != nil || out.RuntimeTuning.Voice == nil || *out.RuntimeTuning.Voice != "我的女声克隆" {
		t.Fatalf("VoxCPM2 应允许绑定我的克隆音色为默认音色，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, voxDep.ID, RuntimeTuningConfig{Voice: strPtr("小美VOX")}, "", "admin"); err != nil {
		t.Fatalf("VoxCPM2 应允许绑定 voxcpm2 训练音色（忽略大小写），实际 err=%v", err)
	}
	if _, err := svc.ReconfigureDeployment(ctx, voxDep.ID, DeploymentReconfigureRequest{
		RuntimeTuning: &RuntimeTuningConfig{Voice: strPtr("小美Vox")},
	}, "", "admin"); err != nil {
		t.Fatalf("ReconfigureDeployment 仅改 VoxCPM2 默认训练音色应放行，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, voxDep.ID, RuntimeTuningConfig{Voice: strPtr("大壮Qwen")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("VoxCPM2 必须拦截 qwen3tts 训练音色，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, voxDep.ID, RuntimeTuningConfig{Voice: strPtr("空录音克隆")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("VoxCPM2 必须拦截缺少参考录音的坏克隆音色，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, voxDep.ID, RuntimeTuningConfig{Voice: strPtr("未登记的陌生音色")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("VoxCPM2 必须拦截未登记的自定义音色名，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, voxDep.ID, RuntimeTuningConfig{Voice: strPtr("小美Vox"), Speed: f64Ptr(2.0)}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("VoxCPM2 放行合法自定义音色时仍必须校验语速等其他约束，实际 err=%v", err)
	}

	// 2. Chatterbox：放行克隆音色，拦截训练音色
	if _, err := svc.UpdateDeploymentTuning(ctx, chatDep.ID, RuntimeTuningConfig{Voice: strPtr("我的女声克隆")}, "", "admin"); err != nil {
		t.Fatalf("Chatterbox 应允许绑定克隆音色，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, chatDep.ID, RuntimeTuningConfig{Voice: strPtr("小美Vox")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("Chatterbox 不支持训练音色应拦截，实际 err=%v", err)
	}

	// 3. Qwen3-TTS CustomVoice：放行 qwen3tts 训练音色与内置说话人 vivian，拦截零样本克隆与错家族训练音色
	if _, err := svc.UpdateDeploymentTuning(ctx, qwenDep.ID, RuntimeTuningConfig{Voice: strPtr("大壮Qwen")}, "", "admin"); err != nil {
		t.Fatalf("Qwen3-TTS CustomVoice 应允许绑定 qwen3tts 训练音色，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, qwenDep.ID, RuntimeTuningConfig{Voice: strPtr("vivian")}, "", "admin"); err != nil {
		t.Fatalf("Qwen3-TTS CustomVoice 应继续支持内置说话人 vivian，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, qwenDep.ID, RuntimeTuningConfig{Voice: strPtr("我的女声克隆")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("Qwen3-TTS CustomVoice 不支持零样本克隆音色应拦截，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, qwenDep.ID, RuntimeTuningConfig{Voice: strPtr("小美Vox")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("Qwen3-TTS CustomVoice 不应放行 voxcpm2 训练音色，实际 err=%v", err)
	}

	// 4. Kokoro-82M：既不支持克隆也不支持训练，拦截我的音色但放行内置说话人
	if _, err := svc.UpdateDeploymentTuning(ctx, kokoroDep.ID, RuntimeTuningConfig{Voice: strPtr("我的女声克隆")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("Kokoro-82M 不支持克隆音色应拦截，实际 err=%v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, kokoroDep.ID, RuntimeTuningConfig{Voice: strPtr("zf_xiaobei")}, "", "admin"); err != nil {
		t.Fatalf("Kokoro-82M 应放行内置说话人 zf_xiaobei，实际 err=%v", err)
	}
}

func TestP135AutoSelectionSkipsT4FP8AndPreAdaptsT4Quant(t *testing.T) {
	ctx := context.Background()

	t.Run("自动选卡跳过不兼容原生FP8的T4并选中L4或A100", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-t4-free", "空闲 T4", "T4-16GB", 16, 195, "simulation", "2026-12-10T00:00:00Z")
		insertTestNode(t, store, "node-l4-free", "空闲 L4", "L4-24GB", 24, 195, "simulation", "2026-12-09T00:00:00Z")

		recNativeFP8, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "轻量原生 FP8 模型",
			Category:        "llm",
			ParamsB:         8,
			DefaultQuant:    "fp8",
			EstimatedVRAMGB: 9.5,
			EstimatedDiskGB: 14,
			ModelRepo:       "org/Mini-8B-FP8",
			WorkflowJSON:    map[string]any{"engine": "vllm", "model_id": "org/Mini-8B-FP8", "port": 8000},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		// 不指定 NodeID 自动选卡：显存上 T4 放得下 9.5 GB，但 T4 硬件不支持原生 FP8，必须自动跳过 T4 改选 L4
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recNativeFP8.ID}, "", "admin")
		if err != nil {
			t.Fatalf("自动选卡应跳过不兼容原生 FP8 的 T4 并选中 L4，实际失败: %v", err)
		}
		if dep.NodeID != "node-l4-free" {
			t.Fatalf("期望自动跳过 T4 并选中 node-l4-free，实际选中 %s", dep.NodeID)
		}
	})

	t.Run("全池仅剩T4部署原生FP8时返回明确架构冲突错", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-t4-only", "唯一 T4", "T4-16GB", 16, 195, "simulation", core.UTCNowISO())
		recNativeFP8, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "轻量原生 FP8 模型",
			Category:        "llm",
			ParamsB:         8,
			DefaultQuant:    "fp8",
			EstimatedVRAMGB: 9.5,
			EstimatedDiskGB: 14,
			ModelRepo:       "org/Mini-8B-FP8",
			WorkflowJSON:    map[string]any{"engine": "vllm", "model_id": "org/Mini-8B-FP8", "port": 8000},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recNativeFP8.ID}, "", "admin"); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("全池仅 T4 部署原生 FP8 应返回架构不兼容 ErrBadRequest，实际 %v", err)
		}
	})

	t.Run("T4动态FP8降级试算前置到显存预检之前", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-t4-border", "边界 T4", "T4-16GB", 16, 195, "simulation", core.UTCNowISO())

		// 12B 非预量化模型：按 fp8 估算超过 14.72 GB（约 17.5 GB），但降级为 bitsandbytes 4-bit 后约 11.9 GB 可安全放入 T4
		recDyn12B, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "12B 动态量化模型",
			Category:        "llm",
			ParamsB:         12,
			DefaultQuant:    "fp8",
			EstimatedVRAMGB: 17.5,
			EstimatedDiskGB: 24,
			ModelRepo:       "org/Border-12B",
			WorkflowJSON:    map[string]any{"engine": "vllm", "model_id": "org/Border-12B", "quantization": "fp8", "max_model_len": 8192, "port": 8000},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		fp8Need := EstimateDynamicVRAMGB(recDyn12B, mergeRecipeParams(recDyn12B, nil))
		bnbNeed := EstimateDynamicVRAMGB(recDyn12B, mergeRecipeParams(recDyn12B, map[string]any{"quantization": "bitsandbytes"}))
		if fp8Need <= 16*VRAMHardLimitRatio || bnbNeed > 16*VRAMHardLimitRatio {
			t.Fatalf("测试夹具不满足边界条件：fp8=%.2f bnb=%.2f limit=%.2f", fp8Need, bnbNeed, 16*VRAMHardLimitRatio)
		}

		// 自动选卡与指定 T4 均应先降级 bitsandbytes 再检显存并成功部署
		depAuto, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: recDyn12B.ID}, "", "admin")
		if err != nil {
			t.Fatalf("T4 自动选卡应先执行动态 FP8 降级再检显存并放行，实际失败: %v", err)
		}
		if toString(depAuto.Params["quantization"]) != "bitsandbytes" {
			t.Fatalf("T4 自动降级后部署参数应为 bitsandbytes，实际 %q", toString(depAuto.Params["quantization"]))
		}
		if !strings.Contains(strings.Join(depAuto.Logs, "\n"), "已降级为 bitsandbytes") {
			t.Fatalf("部署日志应记录 T4 自动降级提示: %v", depAuto.Logs)
		}

		t4ID := "node-t4-border"
		depExplicit, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:        recDyn12B.ID,
			NodeID:          &t4ID,
			ReplaceExisting: true,
		}, "", "admin")
		if err != nil {
			t.Fatalf("显式指定 T4 部署可降级动态 FP8 模型应放行，实际失败: %v", err)
		}
		if toString(depExplicit.Params["quantization"]) != "bitsandbytes" {
			t.Fatalf("显式指定 T4 降级后参数应为 bitsandbytes，实际 %q", toString(depExplicit.Params["quantization"]))
		}
	})

	t.Run("试算T4降级浅拷贝隔离不得污染后续A100的FP8参数", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-a-t4", "先遍历 T4", "T4-16GB", 16, 195, "simulation", "2026-12-10T00:00:00Z")
		insertTestNode(t, store, "node-b-a100", "后遍历 A100", "A100-40GB", 40, 195, "simulation", "2026-12-09T00:00:00Z")

		// 27B 非预量化模型：即便 T4 降级 4-bit 仍约 19 GB 超出 T4 14.72 GB 安全线，但 A100 40GB 以 fp8 约 32 GB 可安全承载
		rec27B, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "27B 动态 FP8 模型",
			Category:        "llm",
			ParamsB:         27,
			DefaultQuant:    "fp8",
			EstimatedVRAMGB: 32.0,
			EstimatedDiskGB: 50,
			ModelRepo:       "org/Mid-27B",
			WorkflowJSON:    map[string]any{"engine": "vllm", "model_id": "org/Mid-27B", "quantization": "fp8", "max_model_len": 4096, "port": 8000},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		bnbNeed := EstimateDynamicVRAMGB(rec27B, mergeRecipeParams(rec27B, map[string]any{"quantization": "bitsandbytes"}))
		fp8Need := EstimateDynamicVRAMGB(rec27B, mergeRecipeParams(rec27B, nil))
		if bnbNeed <= 16*VRAMHardLimitRatio || fp8Need > 40*VRAMHardLimitRatio {
			t.Fatalf("测试夹具不满足边界条件：bnb=%.2f fp8=%.2f", bnbNeed, fp8Need)
		}
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec27B.ID}, "", "admin")
		if err != nil {
			t.Fatalf("混池自动选卡应跳过放不下的 T4 并选中 A100，实际失败: %v", err)
		}
		if dep.NodeID != "node-b-a100" {
			t.Fatalf("期望选中 A100，实际选中 %s", dep.NodeID)
		}
		if got := toString(dep.Params["quantization"]); got != "fp8" {
			t.Fatalf("T4 候选试算绝不能污染选中 A100 的量化参数，期望 fp8，实际 %q", got)
		}
	})
}

func TestP2NodeResetTrainingHookAndCatalogChangedCallback(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)

	// 1. 活跃训练检查钩子：保护 ResetNode 防误重置，以及自动选卡跳过正在训练的卡
	trainNode := "node-training-busy"
	freeNode := "node-training-free"
	insertTestNode(t, store, trainNode, "训练中 G4", "G4-Blackwell-96GB", 96, 236, "live", "2026-12-10T00:00:00Z")
	insertTestNode(t, store, freeNode, "空闲 G4", "G4-Blackwell-96GB", 96, 236, "live", "2026-12-09T00:00:00Z")

	trainingBusy := map[string]bool{trainNode: true}
	var hookErr error
	svc.SetHasActiveTraining(func(_ context.Context, nodeID string) (bool, error) {
		if hookErr != nil {
			return false, hookErr
		}
		return trainingBusy[nodeID], nil
	})
	var resetNotified []string
	svc.SetOnNodeReset(func(nodeID string) {
		resetNotified = append(resetNotified, nodeID)
	})

	// 自动部署必须跳过正在训练的 trainNode，落到空闲的 freeNode
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-kokoro-82m"}, "", "admin")
	if err != nil {
		t.Fatalf("双卡场景下自动选卡应跳过训练中节点选中空闲卡，实际失败: %v", err)
	}
	if dep.NodeID != freeNode {
		t.Fatalf("自动部署误选了正在训练的节点 %s，期望 %s", dep.NodeID, freeNode)
	}

	// 显式部署到正在训练的节点（未开启 ForceOverride）必须被拦截 ErrConflict
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-kokoro-82m", NodeID: &trainNode}, "", "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("向正在训练节点部署模型应拦截 ErrConflict，实际 %v", err)
	}

	// 非强制重置正在训练的节点必须被拦截 ErrConflict，且不得执行远端重置脚本
	executor.mu.Lock()
	callsBefore := len(executor.calls)
	executor.mu.Unlock()
	if _, err := svc.ResetNode(ctx, trainNode, NodeResetRequest{}, "admin"); !errors.Is(err, ErrConflict) {
		t.Fatalf("节点存在活跃训练时非强制重置应返回 ErrConflict，实际 %v", err)
	}
	executor.mu.Lock()
	callsAfter := len(executor.calls)
	executor.mu.Unlock()
	if callsAfter != callsBefore {
		t.Fatalf("训练互斥拦截后不得向远端下发重置脚本：调用次数 %d -> %d", callsBefore, callsAfter)
	}

	// 检查钩子报错时绝不静默放行
	hookErr = errors.New("模拟训练状态查询故障")
	if _, err := svc.ResetNode(ctx, freeNode, NodeResetRequest{}, "admin"); err == nil {
		t.Fatal("训练检查钩子返回错误时不得静默放行重置")
	}
	hookErr = nil

	// 显式传入 force=true 确认强制重置后放行并触发 onNodeReset 回调
	res, err := svc.ResetNode(ctx, trainNode, NodeResetRequest{Force: true}, "admin")
	if err != nil || !res.OK {
		t.Fatalf("显式传 force=true 应允许强制重置节点，实际 err=%v res=%+v", err, res)
	}
	if len(resetNotified) != 1 || resetNotified[0] != trainNode {
		t.Fatalf("重置成功后应触发 onNodeReset 回调，实际 %v", resetNotified)
	}

	// 2. SetOnCatalogChanged 仅本地变更触发，直接调 InvalidateCatalog 不触发（防跨副本回环）
	changedCount := 0
	svc.SetOnCatalogChanged(func() { changedCount++ })

	revBefore := svc.CatalogRevision()
	svc.InvalidateCatalog()
	if svc.CatalogRevision() <= revBefore {
		t.Fatal("InvalidateCatalog 必须递增目录版本号")
	}
	if changedCount != 0 {
		t.Fatalf("外部调用 InvalidateCatalog 不得触发 onCatalogChanged 回调，实际触发 %d 次", changedCount)
	}

	rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "目录广播测试配方", Category: "llm",
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/cat-test", "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	newName := "目录广播测试配方改名"
	if _, err := svc.UpdateCustomRecipe(ctx, rec.ID, RecipePatchRequest{Name: &newName}, "admin"); err != nil {
		t.Fatal(err)
	}
	cloned, err := svc.CloneRecipe(ctx, rec.ID, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteCustomRecipe(ctx, cloned.Recipe.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeleteCustomRecipe(ctx, rec.ID, "admin"); err != nil {
		t.Fatal(err)
	}
	if err := svc.EnsureCatalogSynced(ctx); err != nil {
		t.Fatal(err)
	}
	if changedCount != 6 {
		t.Fatalf("本地导入/更新/克隆/删2次/同步共 6 次变更应全部触发 onCatalogChanged，实际 %d 次", changedCount)
	}
}
