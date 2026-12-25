package catalog

import (
	"slices"
	"testing"
)

// TestS67MuseGlimmer15CatalogInvariants 验证 v2.2.67 新增的 3 款 Muse Glimmer 1.5 模型（正版 vLLM 无损、正版 GGUF、无审查 GGUF）
// 规格、分类、仓库标识、解析器与内置总数 ExpectedBuiltinCount==74 严格对齐。
func TestS67MuseGlimmer15CatalogInvariants(t *testing.T) {
	if ExpectedBuiltinCount != 116 {
		t.Fatalf("ExpectedBuiltinCount 应为 116，实际=%d", ExpectedBuiltinCount)
	}
	cat := MustLoad()
	if got := cat.Len(); got != 116 {
		t.Fatalf("内置模型总数应为 116，实际=%d", got)
	}

	vllmSpec, ok := cat.Get("model-muse-glimmer-15-30b")
	if !ok {
		t.Fatal("缺少内置模型 model-muse-glimmer-15-30b")
	}
	if vllmSpec.Category != CategoryLLM || vllmSpec.ModelRepo != "meta-models/Muse-Glimmer-1.5-30B" {
		t.Fatalf("model-muse-glimmer-15-30b 分类或仓库不符: cat=%s repo=%s", vllmSpec.Category, vllmSpec.ModelRepo)
	}
	if vllmSpec.Workflow.Engine != string(EngineVLLM) || vllmSpec.Workflow.ToolCallParser != "muse_glimmer" || vllmSpec.Workflow.ReasoningParser != "muse_glimmer" {
		t.Fatalf("model-muse-glimmer-15-30b 引擎或解析器配置异常: %+v", vllmSpec.Workflow)
	}
	if vllmSpec.DefaultQuant != "bf16" || vllmSpec.Workflow.Quantization != "bf16" {
		t.Fatalf("model-muse-glimmer-15-30b 应默认无损 bf16: default_quant=%q wf=%q", vllmSpec.DefaultQuant, vllmSpec.Workflow.Quantization)
	}

	ggufSpec, ok := cat.Get("model-muse-glimmer-15-30b-gguf")
	if !ok {
		t.Fatal("缺少内置模型 model-muse-glimmer-15-30b-gguf")
	}
	if ggufSpec.Category != CategoryLLM || ggufSpec.ModelRepo != "unsloth/Muse-Glimmer-1.5-30B-GGUF" {
		t.Fatalf("model-muse-glimmer-15-30b-gguf 分类或仓库不符: cat=%s repo=%s", ggufSpec.Category, ggufSpec.ModelRepo)
	}
	if ggufSpec.Workflow.Engine != string(EngineLlamaServer) || ggufSpec.Workflow.QuantTag != "UD-Q4_K_XL" {
		t.Fatalf("model-muse-glimmer-15-30b-gguf 引擎或默认量化档位异常: %+v", ggufSpec.Workflow)
	}

	uncSpec, ok := cat.Get("model-muse-glimmer-15-30b-uncensored-gguf")
	if !ok {
		t.Fatal("缺少内置模型 model-muse-glimmer-15-30b-uncensored-gguf")
	}
	if uncSpec.Category != CategoryUncensored || uncSpec.ModelRepo != "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF" {
		t.Fatalf("model-muse-glimmer-15-30b-uncensored-gguf 分类或仓库不符: cat=%s repo=%s", uncSpec.Category, uncSpec.ModelRepo)
	}
	if uncSpec.Workflow.Engine != string(EngineLlamaServer) || uncSpec.Workflow.QuantTag != "Q4_K_M" {
		t.Fatalf("model-muse-glimmer-15-30b-uncensored-gguf 引擎或默认量化档位异常: %+v", uncSpec.Workflow)
	}

	var llmCount, uncCount int
	for _, m := range cat.All() {
		switch m.Category {
		case CategoryLLM:
			llmCount++
		case CategoryUncensored:
			uncCount++
		}
	}
	if llmCount != 32 || uncCount != 29 {
		t.Fatalf("分类计数异常：期望 llm=32、uncensored=29，实际 llm=%d、uncensored=%d", llmCount, uncCount)
	}
	if !slices.Contains(vllmSpec.Workflow.Packages, "vllm") {
		t.Fatalf("model-muse-glimmer-15-30b 缺少 vllm 依赖声明: %v", vllmSpec.Workflow.Packages)
	}
}
