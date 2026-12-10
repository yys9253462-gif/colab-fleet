package recipes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestDeployAudioRecipeCapabilityAndHistoricalMetadata(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	noCommand := RecipeImportRequest{Name: "ASR", WorkflowJSON: map[string]any{"gateway_protocol": "audio-transcriptions"}}
	if _, err := svc.ImportCustomRecipe(ctx, noCommand, "test"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("import ASR with no upstream command: %v", err)
	}
	for _, tc := range []struct{ protocol, endpoint, example string }{
		{"audio-transcriptions", "/v1/audio/transcriptions", "client.audio.transcriptions.create"},
		{"audio-speech", "/v1/audio/speech", "httpx.post"},
		{"openai-audio", "/v1/audio/speech", "httpx.post"},
	} {
		t.Run(tc.protocol, func(t *testing.T) {
			node := "node-" + tc.protocol
			insertTestNode(t, store, node, node, "test", 80, 195, "simulation", core.UTCNowISO())
			rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
				Name: tc.protocol, ModelRepo: "local/" + tc.protocol, WorkflowJSON: map[string]any{
					"engine": "custom", "gateway_protocol": tc.protocol, "start_command": "python3 serve.py --port {port}",
				}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: rec.ID, NodeID: &node}, "http://127.0.0.1", "test")
			if err != nil {
				t.Fatal(err)
			}
			var stored, scopes string
			if err := store.SQL.QueryRowContext(ctx, `SELECT d.gateway_protocol,k.scopes_json FROM recipe_deployments d
				JOIN gateway_keys k ON k.id=d.api_key_id WHERE d.id=?`, dep.ID).Scan(&stored, &scopes); err != nil {
				t.Fatal(err)
			}
			if stored != tc.protocol || !strings.Contains(scopes, "\"audio\"") {
				t.Fatalf("stored=%s scopes=%s", stored, scopes)
			}
			items, err := svc.ListDeployments(ctx, 100, false, "http://127.0.0.1")
			if err != nil {
				t.Fatal(err)
			}
			for _, item := range items {
				if item.ID != dep.ID {
					continue
				}
				if item.GatewayAccess.Protocol != tc.protocol || item.TuningProtocol != tc.protocol ||
					!strings.HasSuffix(item.GatewayAccess.EndpointURL, tc.endpoint) || !strings.Contains(item.GatewayAccess.PythonExample, tc.example) {
					t.Fatalf("unexpected deployment metadata: %+v", item.GatewayAccess)
				}
				return
			}
			t.Fatal("missing deployment from list")
		})
	}
	node := "historical-builtin"
	insertTestNode(t, store, node, node, "T4-16GB", 16, 195, "simulation", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-kokoro-82m", NodeID: &node}, "http://127.0.0.1", "test")
	if err != nil {
		t.Fatal(err)
	}
	if dep.GatewayAccess.Protocol != "audio-speech" {
		t.Fatal(dep.GatewayAccess.Protocol)
	}
	if _, err := store.SQL.ExecContext(ctx, "UPDATE recipe_deployments SET gateway_protocol='openai-audio' WHERE id=?", dep.ID); err != nil {
		t.Fatal(err)
	}
	reloaded, err := svc.getDeploymentOut(ctx, dep.ID, "http://127.0.0.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.GatewayAccess.Protocol != "audio-speech" || reloaded.TuningProtocol != "audio-speech" || !reloaded.SupportsTuning {
		t.Fatalf("unexpected historical builtin metadata: %+v", reloaded.GatewayAccess)
	}
}
