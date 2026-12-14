package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestImportedASRPreservesStartCommand(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	for _, tc := range []struct {
		name, protocol, model string
		override              bool
	}{
		{"显式指定自定义命令", "audio-transcriptions", "example/custom-asr", true},
		{"未指定托管模式", "audio-transcriptions", "example/custom-asr", false},
		{"上游仓库与内置相同", "audio-transcriptions", "FunAudioLLM/SenseVoiceSmall", false},
		{"历史通用音频协议", "openai-audio", "example/custom-asr", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			workflow := map[string]any{
				"engine":           "transformers-audio",
				"model_id":         tc.model,
				"gateway_protocol": tc.protocol,
				"start_command":    "echo EXPLICIT_ASR_COMMAND {model_id} {port}",
			}
			if tc.override {
				workflow["use_custom_start_command"] = true
			}
			rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
				Name: tc.name, Category: "audio", WorkflowJSON: workflow,
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			clone, err := svc.CloneRecipe(ctx, rec.ID, "test")
			if err != nil {
				t.Fatal(err)
			}
			for _, r := range []RecipeOut{rec, clone.Recipe} {
				script, err := RenderDeployScript(r, map[string]any{"port": 8098}, "")
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(script, "echo EXPLICIT_ASR_COMMAND "+tc.model+" 8098") || strings.Contains(script, "NEXUS_ASR=") {
					t.Errorf("%s 未保留自定义转写命令及其参数", r.Name)
				}
				if protocol, _ := resolveProtocolAndScopes(r); protocol != tc.protocol {
					t.Errorf("%s 协议发生变化，得到 %s", r.Name, protocol)
				}
			}
		})
	}
}

func TestASRCloneCustomCommandCanReturnToManaged(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "有明确来源的历史副本", Category: "audio",
		WorkflowJSON: map[string]any{
			"source_recipe_id": "model-funasr-sensevoice-small",
			"gateway_protocol": "audio-transcriptions",
			"start_command":    "echo LEGACY_COMMAND",
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	check := func(wantManaged bool) {
		t.Helper()
		script, err := RenderDeployScript(rec, nil, "")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(script, "echo LEGACY_COMMAND") || strings.Contains(script, "NEXUS_ASR=sensevoice") != wantManaged ||
			strings.Contains(script, "echo CUSTOM_COMMAND") == wantManaged {
			t.Fatalf("明确来源的副本托管状态不符，预期托管 %t", wantManaged)
		}
	}
	check(true)
	for _, cmd := range []string{"echo CUSTOM_COMMAND", ""} {
		rec, err = svc.UpdateCustomRecipe(ctx, rec.ID, RecipePatchRequest{StartCommand: &cmd}, "test")
		if err != nil {
			t.Fatal(err)
		}
		check(cmd == "")
	}
}
