package gateway_test

import (
	"context"
	"errors"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func TestAudioOperationRouting(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	ctx := context.Background()
	cat := catalog.MustLoad()
	if err := cat.SyncToDB(ctx, h.store); err != nil {
		t.Fatal(err)
	}
	now := core.UTCNowISO()
	if _, err := h.store.SQL.ExecContext(ctx, `INSERT INTO recipes (id,name,category,description,builtin,created_at,updated_at)
		VALUES ('rcp-test','Custom audio upstream','audio','User-managed',0,?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	check := func(model, operation, wantNode string, wantErr error) {
		t.Helper()
		targets, _, err := h.gwSvc.ResolveModelTargets(ctx, model, operation)
		if !errors.Is(err, wantErr) {
			t.Fatalf("resolve %s for %s: got %v, want %v", model, operation, err, wantErr)
		}
		if wantErr == nil && (len(targets) != 1 || targets[0].NodeID != wantNode) {
			t.Fatalf("resolve %s for %s: got %+v, want node %s", model, operation, targets, wantNode)
		}
	}
	seenByRepo := map[string]map[string]bool{}
	for _, recipe := range cat.ByCategory("audio") {
		if recipe.Workflow.Engine != string(catalog.EngineTTSServer) {
			continue
		}
		h.seedDeployment(t, recipe.ID, "test", "http://127.0.0.1:1", recipe.ModelRepo, "openai-audio", "live", "{}", 1, 1)
		if _, err := h.store.SQL.ExecContext(ctx, "UPDATE recipe_deployments SET recipe_id=? WHERE node_id=?", recipe.ID, recipe.ID); err != nil {
			t.Fatal(err)
		}
		if seenByRepo[recipe.ModelRepo] == nil {
			seenByRepo[recipe.ModelRepo] = map[string]bool{}
		}
		seenByRepo[recipe.ModelRepo][recipe.ID] = true
		wantNodes := seenByRepo[recipe.ModelRepo]
		targets, _, err := h.gwSvc.ResolveModelTargets(ctx, recipe.ModelRepo, "audio-speech")
		if err != nil {
			t.Fatalf("resolve %s for audio-speech: got %v, want nil", recipe.ModelRepo, err)
		}
		if len(targets) != len(wantNodes) {
			t.Fatalf("resolve %s for audio-speech: got %d targets (%+v), want %d (%v)", recipe.ModelRepo, len(targets), targets, len(wantNodes), wantNodes)
		}
		foundCurrent := false
		for _, target := range targets {
			if !wantNodes[target.NodeID] {
				t.Fatalf("resolve %s for audio-speech: unexpected node %s", recipe.ModelRepo, target.NodeID)
			}
			if target.NodeID == recipe.ID {
				foundCurrent = true
			}
		}
		if !foundCurrent {
			t.Fatalf("resolve %s for audio-speech: missing node %s in %+v", recipe.ModelRepo, recipe.ID, targets)
		}
		check(recipe.ModelRepo, "audio-transcriptions", "", gateway.ErrModelModalityMismatch)
	}
	h.seedDeployment(t, "asr", "test", "http://127.0.0.1:1", "local/Kokoro-82M", "audio-transcriptions", "live", "{}", 1, 1)
	h.seedDeployment(t, "tts", "test", "http://127.0.0.1:1", "local/speech", "audio-speech", "live", "{}", 1, 1)
	h.seedDeployment(t, "general", "test", "http://127.0.0.1:1", "local/general", "openai-audio", "live", "{}", 1, 1)
	check("local/Kokoro-82M", "audio-transcriptions", "asr", nil)
	check("local/Kokoro-82M", "audio-speech", "", gateway.ErrModelModalityMismatch)
	check("hexgrad/Kokoro-82M", "audio-transcriptions", "", gateway.ErrModelModalityMismatch)
	check("other/Kokoro-82M", "audio-transcriptions", "", gateway.ErrModelNotFound)
	check("Kokoro-82M", "audio-transcriptions", "asr", nil)
	check("Kokoro-82M", "audio-speech", "model-kokoro-82m", nil)
	check("speech", "audio-speech", "tts", nil)
	check("speech", "audio-transcriptions", "", gateway.ErrModelModalityMismatch)
	check("general", "audio-speech", "general", nil)
	check("general", "audio-transcriptions", "general", nil)
}
