package catalog

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestCL64B0609AndLiveBug10CatalogFixes(t *testing.T) {
	cat := MustLoad()
	if got := cat.Len(); got != ExpectedBuiltinCount {
		t.Fatalf("内置模型总数漂移：得到 %d，期望 %d", got, ExpectedBuiltinCount)
	}

	// B06-09：ValidateInferenceFrames 校验 MiniMax-H3 最小 124 帧下限（支持带组织前缀镜像仓）。
	for _, name := range []string{"MiniMax-H3", "MiniMaxAI/MiniMax-H3", "mirror-org/MiniMax-H3"} {
		if err := ValidateInferenceFrames(name, 49); err == nil || !strings.Contains(err.Error(), "124") {
			t.Errorf("模型 %s 传入 49 帧应被拦截并提示 124 帧，实际 err=%v", name, err)
		}
		if err := ValidateInferenceFrames(name, 123); err == nil {
			t.Errorf("模型 %s 传入 123 帧应被拦截", name)
		}
		if err := ValidateInferenceFrames(name, 124); err != nil {
			t.Errorf("模型 %s 传入 124 帧应放行，实际 err=%v", name, err)
		}
	}
	if err := ValidateInferenceFrames("Wan-AI/Wan2.2-T2V-A14B", 49); err != nil {
		t.Errorf("其他视频模型 49 帧不应被误拦截：%v", err)
	}

	// B06-09：两款 Qwen3-ASR 必须声明 transformers>=5.13.0，与运行期版本门禁一致。
	for _, id := range []string{"model-qwen3-asr-1.7b", "model-qwen3-asr-0.6b"} {
		m, ok := cat.Get(id)
		if !ok {
			t.Fatalf("缺少内置模型 %s", id)
		}
		if !slices.Contains(m.Workflow.Packages, "transformers>=5.13.0") {
			t.Errorf("模型 %s 依赖包缺少 transformers>=5.13.0，实际：%v", id, m.Workflow.Packages)
		}
	}

	// LIVE-BUG-10：全部内置 vLLM 模型默认量化、依赖包及下拉选项彻底清除已从 vLLM 0.36 移除的 bitsandbytes。
	for _, m := range cat.All() {
		if m.Workflow.Engine != string(EngineVLLM) {
			continue
		}
		if strings.EqualFold(m.Workflow.Quantization, "bitsandbytes") {
			t.Errorf("内置 vLLM 模型 %s 仍默认使用 vLLM 0.36 已移除的 bitsandbytes", m.ID)
		}
		if slices.Contains(m.Workflow.Packages, "bitsandbytes") {
			t.Errorf("内置 vLLM 模型 %s 依赖包仍含冗余 bitsandbytes", m.ID)
		}
		for _, p := range m.ExtractedParams {
			if p.Key == "quantization" {
				if strings.EqualFold(fmt.Sprint(p.Default), "bitsandbytes") {
					t.Errorf("内置 vLLM 模型 %s 参数 quantization 默认值仍为 bitsandbytes", m.ID)
				}
				for _, opt := range p.Options {
					if strings.EqualFold(opt, "bitsandbytes") {
						t.Errorf("内置 vLLM 模型 %s 参数 quantization 选项仍包含 bitsandbytes：%v", m.ID, p.Options)
					}
				}
			}
		}
	}
}
