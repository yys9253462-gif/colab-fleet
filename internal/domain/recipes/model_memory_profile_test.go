package recipes

import (
	"math"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

func TestGPTOSS120BContextAndMixedQuantMemory(t *testing.T) {
	rec := RecipeOut{
		ID: "model-gpt-oss-120b-gguf", Category: "llm", Builtin: true,
		ModelRepo: "unsloth/gpt-oss-120b-GGUF", ParamsB: 120, EstimatedVRAMGB: 64, DefaultQuant: "gguf_q4",
		WorkflowJSON: map[string]any{"engine": "llama-server", "ctx_size": 16384, "quant_tag": "Q4_K_M"},
	}
	if got := EstimateDynamicVRAMGB(rec, map[string]any{"ctx_size": 131072}); got < 64.3 || got > 65.3 {
		t.Errorf("128K 上下文估算 %.2f GiB，解耦虚胖开销后按全局 KV 层推算应为约 64.78 GiB", got)
	}
	if got := EstimateDynamicVRAMGB(rec, map[string]any{"quant_tag": "Q8_0"}); got < 60.8 || got > 62.0 {
		t.Errorf("Q8_0 估算 %.2f GiB，实际分片相对默认权重仅大约 0.58 GiB（约 61.42 GiB）", got)
	}
}

func TestBuiltinTextCacheAndQuantCoverage(t *testing.T) {
	cat, err := catalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	for _, model := range cat.All() {
		if model.Category != "llm" && model.Category != "uncensored" {
			continue
		}
		rec := RecipeOut{ID: model.ID, Builtin: true, Category: string(model.Category), ModelRepo: model.ModelRepo, WorkflowJSON: model.Workflow.ToMap()}
		if cache, ok := modelKVCacheGiB(rec, nil, 16384, 1); !ok || cache <= 0 {
			t.Errorf("%s 缺少已核对的缓存布局", rec.ModelRepo)
		}
		for _, param := range model.ExtractedParams {
			if param.Key != "quant_tag" {
				continue
			}
			for _, tag := range param.Options {
				if size, ok := modelGGUFWeightGiB(rec, nil, tag); !ok || size <= 0 {
					t.Errorf("%s 的 %s 档位缺少分片大小或已核对的回退", rec.ModelRepo, tag)
				}
			}
		}
	}
}

func TestCacheGrowthByArchitecture(t *testing.T) {
	// 16K 以后滑窗与每序列状态已经饱和。下列数字是各原仓库配置对应的每 token 字节增量。
	for _, tt := range []struct {
		repo          string
		bytesPerToken int
	}{
		{"unsloth/gpt-oss-120b-GGUF", 36864},
		{"google/gemma-4-E4B-it", 16384},
		{"unsloth/Inkling-2-Mini-GGUF", 32768},
		{"unsloth/GLM-4.7-Flash-GGUF", 54144},
		{"unsloth/Qwen3-Coder-Next-GGUF", 24576},
		{"unsloth/Qwen4-35B-A3B-GGUF", 25600},
		{"Qwen/Qwen4-35B-A3B-FP8", 24576},
		{"nvidia/NVIDIA-Nemotron-3-Nano-30B-A3B-BF16", 6144},
		{"meta-models/Muse-Glimmer-1.5-30B", 13312},
	} {
		rec := RecipeOut{ModelRepo: tt.repo, Category: "llm"}
		short, ok := modelKVCacheGiB(rec, nil, 16384, 1)
		long, okLong := modelKVCacheGiB(rec, nil, 131072, 1)
		two, okTwo := modelKVCacheGiB(rec, nil, 131072, 2)
		if !ok || !okLong || !okTwo || two != 2*long || math.Round((long-short)*(1<<30)/(131072-16384)) != float64(tt.bytesPerToken) {
			t.Errorf("%s 单序列 16K/128K 与双序列 128K 缓存分别为 %.6f、%.6f、%.6f GiB", tt.repo, short, long, two)
		}
	}
}

func TestMemoryProfileHonorsSelectedModelAndLauncher(t *testing.T) {
	rec := RecipeOut{ModelRepo: "unsloth/gpt-oss-120b-GGUF", Category: "llm", WorkflowJSON: map[string]any{"engine": "llama-server"}}
	sample := func(params map[string]any) bool {
		t.Helper()
		_, known := modelKVCacheGiB(rec, params, 16384, 1)
		_, sized := modelGGUFWeightGiB(rec, params, "Q4_K_M")
		return known || sized
	}
	if sample(map[string]any{"model_id": "unsloth/gpt-oss-20b-GGUF"}) {
		t.Error("替换模型后复用了原模型的缓存或权重")
	}
	if sample(map[string]any{"model_name": "unknown/model"}) {
		t.Error("替换 model_name 后复用了原模型的缓存或权重")
	}
	if got, ok := modelGGUFWeightGiB(rec, nil, "IQ3_S"); !ok || got != 62768723552.0/(1<<30) {
		t.Errorf("不提供 IQ3_S 的 120B 仓库应回退默认分片，得到 %v %v", got, ok)
	}
	if _, ok := modelGGUFWeightGiB(rec, nil, "my-custom-tag"); ok {
		t.Error("未核对的自定义标签返回了已核对分片大小")
	}
	rec.WorkflowJSON["engine"] = "vllm"
	if sample(nil) {
		t.Error("替换运行器后复用了原 GGUF 配置")
	}
	rec.WorkflowJSON = map[string]any{"engine": "llama-server", "use_custom_start_command": true, "start_command": "run-custom-service"}
	if sample(nil) {
		t.Error("任意自定义启动命令复用了原生启动器配置")
	}
}
