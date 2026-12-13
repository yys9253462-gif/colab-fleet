package recipes

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"strings"
	"testing"
)

func TestAuditTranscriptionFormats(t *testing.T) {
	cat, e := catalog.Load()
	if e != nil {
		t.Fatal(e)
	}
	for _, id := range []string{"model-whisper-large-v3-turbo", "model-funasr-sensevoice-small"} {
		spec, _ := cat.Get(id)
		rec := RecipeOut{Builtin: true, ID: id, ModelRepo: spec.ModelRepo, WorkflowJSON: map[string]any{"gateway_protocol": "audio-transcriptions", "start_command": spec.Workflow.StartCommand, "model_id": spec.ModelRepo}}
		src, e := ResolveAdapter(rec).RenderScript(rec, nil, "")
		if e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(src, "WEBVTT") || !strings.Contains(src, "srt") {
			t.Errorf("%s 未提供字幕", id)
		}
	}
}
