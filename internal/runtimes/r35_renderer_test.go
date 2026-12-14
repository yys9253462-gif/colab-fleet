package runtimes

import (
	"strings"
	"testing"
)

func TestR35RuntimePrelude(t *testing.T) {
	for _, endpoint := range []string{"https://HuggingFace.co", "https://huggingface.co///", "https://huggingface.co.evil.test/"} {
		for _, engine := range []string{"vllm", "llama", "mm", "custom"} {
			t.Run(engine+"-"+endpoint, func(t *testing.T) {
				const token = "dummy-test-value"
				var out string
				var err error
				switch engine {
				case "vllm":
					out, err = RenderVLLMLauncher(VLLMParams{ModelID: "org/demo", HFEndpoint: endpoint, HFToken: token})
				case "llama":
					out, err = RenderLlamaLauncher(LlamaParams{ModelID: "org/demo", HFEndpoint: endpoint, HFToken: token})
				case "mm":
					out, err = RenderMultimodalLauncher(MultimodalParams{Modality: "audio", ModelID: "org/demo", HFEndpoint: endpoint, HFToken: token})
				case "custom":
					out = CustomLauncherPrelude(endpoint, token)
				}
				if err != nil {
					t.Fatal(err)
				}
				if strings.Count(out, "_nexus_safe_path()") != 1 {
					t.Error("路径函数未唯一注入")
				}
				official := !strings.Contains(endpoint, ".evil.test")
				if strings.Contains(out, token) != official {
					t.Error("渲染脚本令牌范围错误")
				}
				if official && !strings.Contains(out, `NEXUS_HF_ENDPOINT="https://huggingface.co"`) {
					t.Error("官方地址未规范化")
				}
			})
		}
	}
}
