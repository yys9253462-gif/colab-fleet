package recipes

import (
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P136ManagedAudioTuningGuardConsistency 验证控制面 lifecycle.go 的托管语音合成音频护栏与网关侧口径一致：
// 1) 克隆/社区导入的平台托管 tts-server 配方命中已知内置音频家族时，启用「我的音色」校验与格式/语速护栏；
// 2) 克隆配方填写自定义 start_command 后脱离托管适配器，豁免内置护栏；
// 3) 内置音频配方覆盖 model_id 为非已知内置模型时，不再以空 AudioControls 误拦合法自定义参数。
func TestS54P136ManagedAudioTuningGuardConsistency(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	insertTestNode(t, store, "node-p136", "音频卡", "L4", 24, 195, "simulation", core.UTCNowISO())

	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO voice_profiles (id, name, name_key, kind, ref_text, ref_audio, train_model, created_at, updated_at)
VALUES ('vp-clone', '我的克隆声', '我的克隆声', 'clone', '测试', X'52494646', '', ?, ?),
       ('vp-qwen', '专属Qwen音色', '专属qwen音色', 'lora', '', NULL, 'qwen3tts', ?, ?)`, now, now, now, now); err != nil {
		t.Fatalf("写入测试音色失败: %v", err)
	}

	nodeID := "node-p136"

	// 1. 克隆 VoxCPM2 部署：应认可兼容克隆音色，拦截跨系列训练音色与非法 mp3 / speed=2.5
	cloned, err := svc.CloneRecipe(ctx, "model-voxcpm2", "admin")
	if err != nil {
		t.Fatalf("克隆 VoxCPM2 失败: %v", err)
	}
	clonedDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: cloned.Recipe.ID,
		NodeID:   &nodeID,
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("部署克隆 VoxCPM2 失败: %v", err)
	}
	cloneVoice := "我的克隆声"
	if _, err := svc.UpdateDeploymentTuning(ctx, clonedDep.ID, RuntimeTuningConfig{Voice: &cloneVoice}, "https://panel.test", "admin"); err != nil {
		t.Fatalf("克隆 VoxCPM2 应允许绑定兼容克隆音色，实际报错: %v", err)
	}
	qwenVoice := "专属Qwen音色"
	if _, err := svc.UpdateDeploymentTuning(ctx, clonedDep.ID, RuntimeTuningConfig{Voice: &qwenVoice}, "https://panel.test", "admin"); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "Qwen3-TTS") {
		t.Fatalf("克隆 VoxCPM2 应拦截跨系列训练音色，实际: %v", err)
	}
	badFmt := "mp3"
	badSpeed := 2.5
	if _, err := svc.UpdateDeploymentTuning(ctx, clonedDep.ID, RuntimeTuningConfig{ResponseFormat: &badFmt, Speed: &badSpeed}, "https://panel.test", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("克隆 VoxCPM2 应拦截非法 mp3/语速，实际: %v", err)
	}

	// 2. 克隆配方填写自定义 start_command 后脱离托管适配器，豁免内置护栏（允许 mp3 / 任意语速 / 自定义音色与跨系列音色）
	customCloned, err := svc.CloneRecipe(ctx, "model-voxcpm2", "admin")
	if err != nil {
		t.Fatalf("二次克隆 VoxCPM2 失败: %v", err)
	}
	customCmd := "python3 custom_tts_server.py --model {model_id} --port {port}"
	customUpdated, err := svc.UpdateCustomRecipe(ctx, customCloned.Recipe.ID, RecipePatchRequest{
		StartCommand: &customCmd,
	}, "admin")
	if err != nil {
		t.Fatalf("为克隆音频配方设置自定义 start_command 失败: %v", err)
	}
	customCmdDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        customUpdated.ID,
		NodeID:          &nodeID,
		ReplaceExisting: true,
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("部署带自定义 start_command 的克隆音频配方失败: %v", err)
	}
	if customCmdDep.EngineType != "custom" {
		t.Fatalf("带自定义 start_command 的克隆音频配方引擎期望 custom，实际 %q", customCmdDep.EngineType)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, customCmdDep.ID, RuntimeTuningConfig{
		Voice:          &qwenVoice,
		ResponseFormat: &badFmt,
		Speed:          &badSpeed,
	}, "https://panel.test", "admin"); err != nil {
		t.Fatalf("克隆配方填写自定义 start_command 后应脱离托管适配器豁免内置护栏，实际报错: %v", err)
	}

	// 3. 社区导入（无 builtin 标记、省略 engine 走 AudioAdapter）同系列模型同样启用护栏
	imported, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "导入VoxCPM2",
		Category:        "audio",
		DefaultGPU:      "T4",
		EstimatedVRAMGB: 7.5,
		EstimatedDiskGB: 8,
		ModelRepo:       "openbmb/VoxCPM2",
		WorkflowJSON:    map[string]any{"model_id": "openbmb/VoxCPM2", "port": 8091},
	}, "admin")
	if err != nil {
		t.Fatalf("导入 VoxCPM2 失败: %v", err)
	}
	importedDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        imported.ID,
		NodeID:          &nodeID,
		ReplaceExisting: true,
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("部署导入 VoxCPM2 失败: %v", err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, importedDep.ID, RuntimeTuningConfig{ResponseFormat: &badFmt}, "https://panel.test", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("社区导入托管 VoxCPM2 应拦截非法 mp3 格式，实际: %v", err)
	}

	// 4. 内置音频配方覆写 model_id 为非已知内置模型时，不应按空 AudioControls 误拦自定义音色或 mp3
	builtinDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        "model-voxcpm2",
		NodeID:          &nodeID,
		ReplaceExisting: true,
		Params:          map[string]any{"model_id": "org/custom-audio-v1"},
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("部署覆写模型名的内置音频配方失败: %v", err)
	}
	customVoice := "speaker_custom_01"
	if _, err := svc.UpdateDeploymentTuning(ctx, builtinDep.ID, RuntimeTuningConfig{Voice: &customVoice, ResponseFormat: &badFmt}, "https://panel.test", "admin"); err != nil {
		t.Fatalf("内置音频配方覆写为未知自定义模型后不应被空 AudioControls 误拦，实际报错: %v", err)
	}
}

// TestS55M1901ClonedAudioCustomStartCommandExemptsGuard 作为 M19-01/M21-02 控制面配合单测，
// 独立验证克隆内置音频配方后填写自定义 start_command 脱离托管语音合成适配器时，
// 热调参数（音色、格式、语速、步数、种子）均豁免内置护栏，而保持托管适配器时仍严格受控。
func TestS55M1901ClonedAudioCustomStartCommandExemptsGuard(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	nodeID := "node-m1901"
	insertTestNode(t, store, nodeID, "音频验证卡", "L4", 24, 195, "simulation", core.UTCNowISO())

	cloned, err := svc.CloneRecipe(ctx, "model-voxcpm2", "admin")
	if err != nil {
		t.Fatalf("克隆内置音频配方失败: %v", err)
	}
	customCmd := "python3 my_custom_tts.py --model {model_id} --port {port}"
	updated, err := svc.UpdateCustomRecipe(ctx, cloned.Recipe.ID, RecipePatchRequest{
		StartCommand: &customCmd,
	}, "admin")
	if err != nil {
		t.Fatalf("设置自定义 start_command 失败: %v", err)
	}
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: updated.ID,
		NodeID:   &nodeID,
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("部署自定义启动命令音频配方失败: %v", err)
	}
	voice := "custom_narrator"
	format := "mp3"
	speed := 1.8
	steps := 32
	seed := 42
	got, err := svc.UpdateDeploymentTuning(ctx, dep.ID, RuntimeTuningConfig{
		Voice:          &voice,
		ResponseFormat: &format,
		Speed:          &speed,
		Steps:          &steps,
		Seed:           &seed,
	}, "https://panel.test", "admin")
	if err != nil {
		t.Fatalf("自定义 start_command 克隆音频配方应豁免内置护栏，实际报错: %v", err)
	}
	if got.RuntimeTuning.ResponseFormat == nil || *got.RuntimeTuning.ResponseFormat != "mp3" ||
		got.RuntimeTuning.Voice == nil || *got.RuntimeTuning.Voice != "custom_narrator" ||
		got.RuntimeTuning.Speed == nil || *got.RuntimeTuning.Speed != 1.8 {
		t.Fatalf("自定义音频配方热调参数未完整落库回显: %+v", got.RuntimeTuning)
	}
}
