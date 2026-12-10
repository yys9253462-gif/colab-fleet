package catalog

import "testing"

func TestDeepSeekV41AbliteratedGGUFHasGPULayers(t *testing.T) {
	cat := MustLoad()
	spec, ok := cat.Get("model-deepseek-v41-flash-abliterated-gguf")
	if !ok {
		t.Fatal("内置目录缺少 model-deepseek-v41-flash-abliterated-gguf")
	}
	if spec.Workflow.GPULayers != 99 {
		t.Fatalf("预期 workflow.gpu_layers=99，实际 %d", spec.Workflow.GPULayers)
	}
	wfMap := spec.Workflow.ToMap()
	if got, ok := wfMap["gpu_layers"].(int); !ok || got != 99 {
		t.Fatalf("WorkflowSpec.ToMap() 缺少 gpu_layers=99，实际 %#v", wfMap["gpu_layers"])
	}
}
