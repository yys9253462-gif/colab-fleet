package runtimes

import (
	"strings"
	"testing"
)

// S53 P1-31：配方层判定为原生预量化（NVFP4、前缀 FP8-）的仓库，渲染 vLLM 脚本时不能再注入动态 --quantization fp8。
func TestS53NativePrequantRepoSkipsDynamicFP8Flag(t *testing.T) {
	for _, repo := range []string{"nvidia/Qwen3-32B-NVFP4", "RedHatAI/FP8-Qwen3-14B", "org/Model.FP8", "Qwen/Qwen3-8B-FP8"} {
		script, err := RenderVLLMLauncher(VLLMParams{ModelID: repo, Port: 8000, MaxModelLen: 8192, SelectedQuant: "fp8"})
		if err != nil {
			t.Fatalf("%s 渲染失败：%v", repo, err)
		}
		if strings.Contains(script, "--quantization fp8") {
			t.Errorf("%s 是原生预量化仓库，不应注入 --quantization fp8", repo)
		}
	}
	script, err := RenderVLLMLauncher(VLLMParams{ModelID: "Qwen/Qwen3-8B", Port: 8000, MaxModelLen: 8192, SelectedQuant: "fp8"})
	if err != nil || !strings.Contains(script, "--quantization fp8") {
		t.Errorf("普通仓库选择 fp8 时仍应注入动态量化参数，err=%v", err)
	}
	for repo, want := range map[string]bool{
		"nvidia/Qwen3-32B-NVFP4": true, "RedHatAI/FP8-Qwen3-14B": true, "Qwen/Qwen3-8B-fp8-dynamic": true,
		"Qwen/Qwen3-8B": false, "org/fp8x-model": false,
	} {
		if got := IsNativeFP8ModelRepo(repo); got != want {
			t.Errorf("IsNativeFP8ModelRepo(%q)=%v，预期 %v", repo, got, want)
		}
	}
}
