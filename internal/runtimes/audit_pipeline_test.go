package runtimes

import "testing"

func TestAuditPipelineKind(t *testing.T) {
	p := MultimodalParams{Modality: "image", ModelID: "example/test", PipelineKind: "invalid kind"}
	if _, err := RenderMultimodalLauncher(p); err == nil {
		t.Error("只能使用合法工作流标识符")
	}
	p.PipelineKind = "modular_minimax_h3"
	if _, err := RenderMultimodalLauncher(p); err != nil {
		t.Fatal(err)
	}
}
