package recipes

import (
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func TestLaunchersPublishOnlyActiveModelMetadata(t *testing.T) {
	for _, engine := range []string{"vllm", "llama-server", "diffusers-video", "diffusers-image", "tts-server", "custom"} {
		t.Run(engine, func(t *testing.T) {
			rec := RecipeOut{ModelRepo: "Example/Default", WorkflowJSON: map[string]any{"engine": engine, "port": 18090}}
			if engine == "custom" {
				rec.WorkflowJSON["start_command"] = "python3 -m test_service --port {port}"
			}
			script, err := RenderDeployScriptWithEnv(rec, map[string]any{"model_id": "Example/Selected"}, "", "TEST_ONLY_PLACEHOLDER")
			if err != nil {
				t.Fatal(err)
			}
			_, after, ok := strings.Cut(script, runtimes.PortGuardDoneMarker)
			before, _, launched := strings.Cut(after, "nohup bash")
			if !ok || !launched || !strings.Contains(before, "/tmp/nexus_model_18090.json") || !strings.Contains(before, `{"model":"Example/Selected"}`) || strings.Contains(before, "TEST_ONLY_PLACEHOLDER") {
				t.Fatal("启动器未在端口清理后发布仅含当前模型标识的元数据")
			}
			start := time.Date(2026, 1, 2, 11, 26, 1, 0, time.FixedZone("UTC+8", 8*3600))
			script, err = RenderDeployScriptWithEnv(rec, map[string]any{"runtime_started_at": "invalid"}, "", "", start)
			if err != nil || !strings.Contains(script, `{"model":"Example/Default","runtime_started_at":"2026-01-02T03:26:01Z"}`) {
				t.Fatal("未单独传递可信开卡记录", err)
			}
		})
	}
}
