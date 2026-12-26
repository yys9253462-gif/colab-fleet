package runtimes

import (
	"strings"
	"testing"
)

func TestS82Qwen4VisionModeLauncherContract(t *testing.T) {
	verifiedRepos := []string{
		Qwen4NativeKVModel,
		Qwen4OfficialFP8Model,
		Qwen4NVFP4Model,
		Qwen4AbliteratedNVFP4Model,
	}

	for _, repo := range verifiedRepos {
		if !IsVerifiedQwen4VisionRepo(repo) {
			t.Fatalf("内置 Qwen4 仓库 %s 必须纳入原生视觉白名单", repo)
		}

		// 1. 默认 / vision_mode=off：继续走 SHA-256 验签兼容词表 + --language-model-only，严禁开启远端代码执行。
		offScript, err := RenderVLLMLauncher(VLLMParams{
			ModelID:    repo,
			Port:       8000,
			VisionMode: "off",
		})
		if err != nil {
			t.Fatalf("%s vision_mode=off 渲染失败: %v", repo, err)
		}
		if !strings.Contains(offScript, "--language-model-only") {
			t.Errorf("%s vision_mode=off 应保留 --language-model-only 纯文本模式", repo)
		}
		if !strings.Contains(offScript, `NEXUS_TRUST_REMOTE_CODE="0"`) || strings.Contains(offScript, `NEXUS_VLLM_TRUST_ARGS="--trust-remote-code"`) {
			t.Errorf("%s vision_mode=off 不得启用 --trust-remote-code", repo)
		}

		// 2. vision_mode=on：跳过纯文本兼容词表与 --language-model-only，开启原生 Qwen4VLProcessor 与 --trust-remote-code。
		onScript, err := RenderVLLMLauncher(VLLMParams{
			ModelID:    repo,
			Port:       8000,
			VisionMode: "on",
		})
		if err != nil {
			t.Fatalf("%s vision_mode=on 渲染失败: %v", repo, err)
		}
		if strings.Contains(onScript, "--language-model-only") {
			t.Errorf("%s vision_mode=on 严禁再注入 --language-model-only", repo)
		}
		if !strings.Contains(onScript, `NEXUS_TRUST_REMOTE_CODE="1"`) || !strings.Contains(onScript, `NEXUS_VLLM_TRUST_ARGS="--trust-remote-code"`) {
			t.Errorf("%s vision_mode=on 必须开启 NEXUS_TRUST_REMOTE_CODE=1 与 --trust-remote-code", repo)
		}
		if !strings.Contains(onScript, "已启用 Qwen4 原生视觉看图模式") {
			t.Errorf("%s vision_mode=on 缺少清晰的原生视觉启动日志", repo)
		}
		if !strings.Contains(onScript, "import tiktoken") {
			t.Errorf("%s vision_mode=on 启动脚本必须包含 tiktoken 自动补齐检查", repo)
		}
	}

	// 3. 安全守卫：未核验第三方仓库绝不允许通过 vision_mode=on 隐式开启 --trust-remote-code。
	if IsVerifiedQwen4VisionRepo("evil-org/Qwen4-35B-A3B-Custom") {
		t.Fatal("未核验第三方仓库不得命中 Qwen4 视觉白名单")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{
		ModelID:    "evil-org/Qwen4-35B-A3B-Custom",
		Port:       8000,
		VisionMode: "on",
	}); err == nil {
		t.Fatal("未核验第三方仓库开启 vision_mode=on 必须被安全拒绝")
	}

	// 4. 非法枚举值必须拦截。
	if _, err := RenderVLLMLauncher(VLLMParams{
		ModelID:    Qwen4NativeKVModel,
		Port:       8000,
		VisionMode: "yes;rm -rf /",
	}); err == nil {
		t.Fatal("非法 vision_mode 值必须被拒绝")
	}
}
