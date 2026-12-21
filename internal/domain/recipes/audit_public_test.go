package recipes

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"testing"
)

func TestAuditPublicLongContext(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, e := svc.GetRecipe(t.Context(), "model-gpt-oss-120b-gguf")
	if e != nil {
		t.Fatal(e)
	}
	n := EstimateDynamicVRAMGB(rec, map[string]any{"ctx_size": 131072, "quant_tag": "Q4_K_M"})
	if n < 64.5 || n > 65.2 {
		t.Errorf("128K 预检显存=%v GiB，解耦虚胖开销后预期约 64.78 GiB", n)
	} else {
		t.Logf("128K 预检显存 %v GiB", n)
	}
}
