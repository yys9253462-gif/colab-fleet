package runtimes

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPhase2ParityRuntimeScriptsHardening(t *testing.T) {
	// 1. 探针脚本超时放宽至 5s（防重负载偶发抖动误判）
	probe, err := RenderHealthProbe(HealthProbeParams{Port: 8000, HealthPath: "/v1/models"})
	if err != nil {
		t.Fatalf("渲染健康探针失败: %v", err)
	}
	if !strings.Contains(probe, "--max-time 5") {
		t.Fatalf("health_probe.sh 主探测超时未放宽至 --max-time 5")
	}

	// 2. 端口清理脚本覆盖 nexus_custom_runner_
	cleanup, err := RenderPortCleanup(8000)
	if err != nil {
		t.Fatalf("渲染端口清理脚本失败: %v", err)
	}
	if !strings.Contains(cleanup, "nexus_custom_runner_") {
		t.Fatalf("port_cleanup.sh 缺少 nexus_custom_runner_ 进程清理匹配")
	}

	// 3. 视频生成响应不再重复编码两份 Base64（仅保留单份 b64_json）
	mmSrc := MultimodalServerSource()
	if strings.Contains(mmSrc, `data:video/mp4;base64,{b64}`) {
		t.Fatal("multimodal_video_image.py 仍包含冗余双倍体积的 data:video/mp4;base64,{b64} 字段")
	}

	// 4. vLLM 阶段 E 具备反射注册表探测、前缀匹配与 kimi 家族支持
	vllmScript, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "moonshotai/Kimi-K2.5",
		Port:          8000,
		MaxModelLen:   32768,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 Kimi vLLM 启动脚本失败: %v", err)
	}
	for _, needle := range []string{"ReasoningParserManager", "ToolParserManager", "kimi_k3", "kimi_k2", "rl.startswith(cl + \"_\")"} {
		if !strings.Contains(vllmScript, needle) {
			t.Fatalf("vllm_launcher.sh 缺少关键解析器探测能力锚点: %s", needle)
		}
	}

	// 5. 若本机装有 python，实跑验证解析器反射匹配与前缀匹配逻辑
	if py, err := exec.LookPath("python"); err == nil {
		check := `
import types, sys
# 构造假 vllm 注册表模块，校验反射探测能拿到 kimi_k3 与前缀匹配 qwen4_custom
vllm_mod = types.ModuleType("vllm")
vllm_r = types.ModuleType("vllm.reasoning")
class RM:
    @staticmethod
    def list_registered():
        return ["kimi_k3_thinking", "other_parser"]
vllm_r.ReasoningParserManager = RM
vllm_t = types.ModuleType("vllm.tool_parsers")
class TM:
    tool_parsers = {"kimi_k3": object(), "hermes": object()}
vllm_t.ToolParserManager = TM
sys.modules["vllm"] = vllm_mod
sys.modules["vllm.reasoning"] = vllm_r
sys.modules["vllm.tool_parsers"] = vllm_t

script = sys.stdin.read()
start = script.index("<<'__NEXUS_VLLM_PARSER_PROBE__'")
body = script[script.index("\n", start)+1:script.index("__NEXUS_VLLM_PARSER_PROBE__", start+32)]
import os, subprocess
os.environ["NEXUS_CHECK_MODEL_ID"] = "moonshotai/Kimi-K2.5"
os.environ["NEXUS_VLLM_EXTRA_ARGS"] = ""
class FakeProc:
    stdout = "--reasoning-parser --enable-auto-tool-choice --tool-call-parser --enable-prefix-caching"
    stderr = ""
subprocess.run = lambda *a, **kw: FakeProc()
ns = {}
exec(compile(body, "vllm_parser_probe.py", "exec"), ns)
`
		cmd := exec.Command(py, "-X", "utf8", "-c", check)
		cmd.Stdin = strings.NewReader(vllmScript)
		out, runErr := cmd.CombinedOutput()
		if runErr != nil {
			t.Fatalf("执行 vLLM 阶段 E 解析器探测逻辑失败: %v\n%s", runErr, string(out))
		}
		got := strings.TrimSpace(string(out))
		if !strings.Contains(got, "--reasoning-parser kimi_k3_thinking") || !strings.Contains(got, "--tool-call-parser kimi_k3") || !strings.Contains(got, "--enable-prefix-caching") {
			t.Fatalf("vLLM 阶段 E 反射探测结果不符合预期，实际输出: %q", got)
		}
	}
}
