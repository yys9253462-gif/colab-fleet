package runtimes

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func findBashBinary() string {
	cands := []string{"bash"}
	if runtime.GOOS == "windows" {
		cands = []string{
			filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "bash.exe"),
			filepath.Join(os.Getenv("ProgramFiles"), "Git", "usr", "bin", "bash.exe"),
			"bash",
		}
	}
	for _, cand := range cands {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	return ""
}

func findPythonBinary() string {
	for _, cand := range []string{"python", "python3"} {
		if p, err := exec.LookPath(cand); err == nil {
			if exec.Command(p, "--version").Run() == nil {
				return p
			}
		}
	}
	return ""
}

// TestR35VLLMParserProbeSurvivesStdoutImportLogsInBash 用真实 Bash 与模拟 vLLM 导入喷标准输出日志（含 Python print 与底层 fd 1 写入），
// 实证验证阶段 E 解析器参数不再被字符白名单静默清零。
func TestR35VLLMParserProbeSurvivesStdoutImportLogsInBash(t *testing.T) {
	bashBin := findBashBinary()
	if bashBin == "" {
		t.Skip("本机未找到可用的 Bash 解释器")
	}
	if findPythonBinary() == "" {
		t.Skip("本机未找到可用的 Python 解释器")
	}

	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:         "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:            8000,
		MaxModelLen:     32768,
		SelectedQuant:   "bf16",
		ToolCallParser:  "qwen4",
		ReasoningParser: "qwen4",
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 启动脚本失败: %v", err)
	}

	// 构造真实可导入的伪 vllm 包，在导入瞬间同时往 Python stdout 与底层 fd 1 喷出带冒号/括号/换行的噪声日志。
	tmpDir := t.TempDir()
	fakeSite := filepath.Join(tmpDir, "site")
	pkgDirs := []string{
		filepath.Join(fakeSite, "vllm"),
		filepath.Join(fakeSite, "vllm", "reasoning"),
		filepath.Join(fakeSite, "vllm", "tool_parsers"),
		filepath.Join(fakeSite, "vllm", "entrypoints"),
		filepath.Join(fakeSite, "vllm", "entrypoints", "openai"),
	}
	for _, d := range pkgDirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writePy := func(rel, content string) {
		if err := os.WriteFile(filepath.Join(fakeSite, rel), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writePy("vllm/__init__.py", strings.Join([]string{
		"import os, sys",
		`print("INFO 12-14 10:00:00 [__init__.py:239] Automatically detected platform cuda.")`,
		`os.write(1, b"WARNING [cuda_ext:12] noisy native stdout line!\n")`,
	}, "\n")+"\n")
	writePy("vllm/reasoning/__init__.py", strings.Join([]string{
		"class ReasoningParserManager:",
		"    @staticmethod",
		"    def list_registered():",
		`        return ["qwen4", "qwen3", "deepseek_r1"]`,
		"    @staticmethod",
		"    def get_reasoning_parser(name):",
		`        if name not in ("qwen4", "qwen3", "deepseek_r1"):`,
		"            raise KeyError(name)",
		"        return object",
	}, "\n")+"\n")
	writePy("vllm/tool_parsers/__init__.py", strings.Join([]string{
		"class ToolParserManager:",
		"    @staticmethod",
		"    def list_registered():",
		`        return ["qwen4", "qwen3_coder", "hermes"]`,
		"    @staticmethod",
		"    def get_tool_parser(name):",
		`        if name not in ("qwen4", "qwen3_coder", "hermes"):`,
		"            raise KeyError(name)",
		"        return object",
	}, "\n")+"\n")
	writePy("vllm/entrypoints/__init__.py", "\n")
	writePy("vllm/entrypoints/openai/__init__.py", "\n")
	writePy("vllm/entrypoints/openai/api_server.py", strings.Join([]string{
		"import sys",
		`if "--help" in sys.argv:`,
		`    print("--allowed-media-domains --reasoning-parser --enable-auto-tool-choice --tool-call-parser --enable-prefix-caching --disable-flashinfer-autotune")`,
	}, "\n")+"\n")

	// 从渲染后的启动脚本中切出真实阶段 E 逻辑（含文件回读与白名单过滤），在真实 Bash 中执行。
	startMarker := "# 阶段 E："
	endMarker := `NEXUS_VLLM_TRUST_ARGS=`
	sIdx := strings.Index(script, startMarker)
	eIdx := strings.Index(script, endMarker)
	if sIdx < 0 || eIdx <= sIdx {
		t.Fatalf("未在渲染脚本中定位到阶段 E 边界: start=%d end=%d", sIdx, eIdx)
	}
	stageE := script[sIdx:eIdx]

	runDir := filepath.Join(tmpDir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		t.Fatal(err)
	}
	pyBin := findPythonBinary()
	// 在 Windows Git Bash 中统一将反斜杠转为正斜杠并确保 python3 指向本机可用 Python。
	bashScript := strings.Join([]string{
		"set -e",
		`python3() { "` + filepath.ToSlash(pyBin) + `" "$@"; }`,
		`export PYTHONPATH="` + filepath.ToSlash(fakeSite) + `"`,
		`export NEXUS_RUN_DIR="` + filepath.ToSlash(runDir) + `"`,
		`export NEXUS_CHECK_MODEL_ID="OpenUncensored/Qwen4-35B-A3B-Uncensored"`,
		`export NEXUS_VLLM_PORT="8000"`,
		`export NEXUS_VLLM_TOOL_PARSER="qwen4"`,
		`export NEXUS_VLLM_REASONING_PARSER="qwen4"`,
		`export NEXUS_VLLM_EXTRA_ARGS=""`,
		`NEXUS_VLLM_PARSER_ARGS=""`,
		stageE,
		`printf 'FINAL_ARGS=<%s>\n' "$NEXUS_VLLM_PARSER_ARGS"`,
	}, "\n") + "\n"

	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Stdin = strings.NewReader(bashScript)
	outBytes, runErr := cmd.CombinedOutput()
	out := string(outBytes)
	if runErr != nil {
		t.Fatalf("Bash 执行阶段 E 失败: %v\n%s", runErr, out)
	}
	wantTokens := []string{
		"FINAL_ARGS=<",
		"--allowed-media-domains inline-only.invalid",
		"--reasoning-parser qwen4",
		"--enable-auto-tool-choice --tool-call-parser qwen4",
		"--enable-prefix-caching",
		"--disable-flashinfer-autotune",
		"[解析器探测]",
	}
	for _, token := range wantTokens {
		if !strings.Contains(out, token) {
			t.Errorf("导入日志污染标准输出后仍应保留 %q，实际输出:\n%s", token, out)
		}
	}
	if strings.Contains(out, "FINAL_ARGS=<>") {
		t.Fatalf("NEXUS_VLLM_PARSER_ARGS 被静默清空:\n%s", out)
	}
}

// TestR35VLLMParserProbeFamilyOrderAndFallback 实跑阶段 E Python 探针，覆盖全主流家族排序、模板特征推断、
// 实例化失败平滑回退与显式覆盖/关闭逻辑。
func TestR35VLLMParserProbeFamilyOrderAndFallback(t *testing.T) {
	pyBin := findPythonBinary()
	if pyBin == "" {
		t.Skip("本机未找到可用的 Python 解释器")
	}

	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID: "Qwen/Qwen3.8-27B-FP8",
		Port:    8000,
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 启动脚本失败: %v", err)
	}

	driver := `
import io, os, subprocess, sys, tempfile, types
from contextlib import redirect_stdout, redirect_stderr

script = sys.stdin.read()
marker = "__NEXUS_VLLM_PARSER_PROBE__"
start = script.index("<<'" + marker + "'")
body_start = script.index("\n", start) + 1
body_end = script.index("\n" + marker + "\n", body_start)
body = script[body_start:body_end]

class FakeHelp:
    stdout = "--allowed-media-domains --reasoning-parser --enable-auto-tool-choice --tool-call-parser --enable-prefix-caching --disable-flashinfer-autotune"
    stderr = ""

subprocess.run = lambda *a, **kw: FakeHelp()

ALL_TOOLS = ["qwen4", "qwen3_coder", "qwen3_xml", "hermes", "gemma4", "deepseek_v31", "deepseek_v3", "glm45", "glm47", "llama3_json", "llama4_pythonic", "mistral", "openai", "nemotron_json", "internlm", "granite"]
ALL_REASONS = ["qwen4", "qwen3", "gemma4", "deepseek_r1", "glm45", "mistral", "openai_gptoss"]

def install_fake_vllm(tools=ALL_TOOLS, reasons=ALL_REASONS, broken_tools=()):
    vllm_mod = types.ModuleType("vllm")
    vllm_r = types.ModuleType("vllm.reasoning")
    vllm_t = types.ModuleType("vllm.tool_parsers")
    class RM:
        @staticmethod
        def list_registered():
            print("INFO noisy stdout during reasoning list_registered!")
            return list(reasons)
        @staticmethod
        def get_reasoning_parser(name):
            if name not in reasons:
                raise KeyError(name)
            return object
    class TM:
        @staticmethod
        def list_registered():
            print("INFO noisy stdout during tool list_registered!")
            return list(tools)
        @staticmethod
        def get_tool_parser(name):
            if name in broken_tools:
                raise RuntimeError("simulated broken parser: " + name)
            if name not in tools:
                raise KeyError(name)
            return object
    vllm_r.ReasoningParserManager = RM
    vllm_t.ToolParserManager = TM
    sys.modules["vllm"] = vllm_mod
    sys.modules["vllm.reasoning"] = vllm_r
    sys.modules["vllm.tool_parsers"] = vllm_t

def run_probe(model_id, tool_override="", reason_override="", tpl_path="", extra="", tools=ALL_TOOLS, reasons=ALL_REASONS, broken_tools=()):
    install_fake_vllm(tools=tools, reasons=reasons, broken_tools=broken_tools)
    os.environ["NEXUS_CHECK_MODEL_ID"] = model_id
    os.environ["NEXUS_VLLM_EXTRA_ARGS"] = extra
    os.environ["NEXUS_VLLM_TOOL_PARSER"] = tool_override
    os.environ["NEXUS_VLLM_REASONING_PARSER"] = reason_override
    os.environ["NEXUS_VLLM_CHAT_TEMPLATE"] = tpl_path
    os.environ.pop("NEXUS_VLLM_PARSER_OUT", None)
    out_buf, err_buf = io.StringIO(), io.StringIO()
    with redirect_stdout(out_buf), redirect_stderr(err_buf):
        exec(compile(body, "vllm_parser_probe.py", "exec"), {})
    return out_buf.getvalue().strip(), err_buf.getvalue()

# 1. 非 Coder 千问 3 / 3.6 / 3.8 / QwQ 绝不误选 qwen3_coder，优先 hermes
for mid in ("Qwen/Qwen3.8-27B-FP8", "Qwen/Qwen3.6-27B", "Qwen/Qwen3-32B", "Qwen/QwQ-32B"):
    out, _ = run_probe(mid)
    assert "--enable-auto-tool-choice --tool-call-parser hermes" in out, f"{mid} 误选解析器: {out!r}"
    assert "--tool-call-parser qwen3_coder" not in out, f"{mid} 不应选 qwen3_coder: {out!r}"

# 2. Coder 型号正确选用 qwen3_coder
out_coder, _ = run_probe("Qwen/Qwen3-Coder-30B-A3B-Instruct")
assert "--enable-auto-tool-choice --tool-call-parser qwen3_coder" in out_coder, out_coder

# 3. 修复内置漏配与自定义主流家族（Nemotron / Dolphin / Llama3 / Mistral / gpt-oss / Qwen2.5 / GLM-4.7 / DeepSeek-R1-Qwen3）
cases = [
    ("nvidia/NVIDIA-Nemotron-3-Nano-30B-A3B-BF16", "--tool-call-parser qwen3_coder", "--reasoning-parser deepseek_r1"),
    ("dphn/Dolphin-Mistral-24B-Venice-Edition", "--tool-call-parser hermes", ""),
    ("meta-llama/Llama-3.1-8B-Instruct", "--tool-call-parser llama3_json", ""),
    ("mistralai/Mistral-Small-24B-Instruct-2501", "--tool-call-parser mistral", ""),
    ("openai/gpt-oss-20b", "--tool-call-parser openai", "--reasoning-parser openai_gptoss"),
    ("Qwen/Qwen2.5-7B-Instruct", "--tool-call-parser hermes", ""),
    ("THUDM/GLM-4.7-Flash", "--tool-call-parser glm47", "--reasoning-parser glm45"),
    ("deepseek-ai/DeepSeek-R1-0528-Qwen3-8B", "--tool-call-parser hermes", "--reasoning-parser deepseek_r1"),
    ("deepseek-ai/DeepSeek-V3.1", "--tool-call-parser deepseek_v31", ""),
]
for mid, want_tool, want_reason in cases:
    out, _ = run_probe(mid)
    assert "--enable-auto-tool-choice " + want_tool in out, f"{mid} 缺少 {want_tool}: {out!r}"
    if want_reason:
        assert want_reason in out, f"{mid} 缺少 {want_reason}: {out!r}"

# 4. get_tool_parser 实例化失败时自动降级到下一可用候选，全失败时安全跳过不崩
out_fb, err_fb = run_probe("nvidia/NVIDIA-Nemotron-3-Nano-30B-A3B-BF16", broken_tools=("qwen3_coder", "nemotron_json"))
assert "--enable-auto-tool-choice --tool-call-parser hermes" in out_fb, f"实例化失败未降级至 hermes: {out_fb!r}"
assert "跳过不可用解析器 qwen3_coder" in err_fb, err_fb

out_all_broken, _ = run_probe("meta-llama/Llama-3.1-8B-Instruct", broken_tools=("llama3_json", "hermes"))
assert "--tool-call-parser" not in out_all_broken and "--enable-auto-tool-choice" not in out_all_broken, out_all_broken

# 5. 未知自定义模型按本地 chat_template.jinja 特征自动推断
with tempfile.TemporaryDirectory() as td:
    for fname, tpl, expect in [
        ("mistral.jinja", "{% if tools %}[TOOL_CALLS]{% endif %}", "--tool-call-parser mistral"),
        ("coder.jinja", "<tool_call><function=demo><parameter=x>1</parameter></function></tool_call>", "--tool-call-parser qwen3_coder"),
        ("hermes.jinja", "<tool_call>{\"name\":\"demo\"}</tool_call>", "--tool-call-parser hermes"),
    ]:
        fp = os.path.join(td, fname)
        with open(fp, "w", encoding="utf-8") as f:
            f.write(tpl)
        out_tpl, _ = run_probe("acme/unknown-agent-9b", tpl_path=fp)
        assert "--enable-auto-tool-choice " + expect in out_tpl, f"{fname} 未按模板推断 {expect}: {out_tpl!r}"

# 6. 显式指定与 none 关闭
out_none, err_none = run_probe("Qwen/Qwen3-32B", tool_override="none")
assert "--tool-call-parser" not in out_none and "--enable-auto-tool-choice" not in out_none, out_none
assert "显式关闭工具解析" in err_none, err_none

out_exp, _ = run_probe("acme/unknown-agent-9b", tool_override="llama3_json")
assert "--enable-auto-tool-choice --tool-call-parser llama3_json" in out_exp, out_exp

print("R35_PARSER_PROBE_ALL_OK")
`
	cmd := exec.Command(pyBin, "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(script)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil || !strings.Contains(string(out), "R35_PARSER_PROBE_ALL_OK") {
		t.Fatalf("阶段 E 探针全矩阵验证失败: err=%v\n%s", runErr, string(out))
	}
}

// TestR35VLLMAndLlamaLauncherGuardsAndLimits 守卫 500 行红线、纯 LF 无 BOM、注入拦截与 llama 启动器加固。
func TestR35VLLMAndLlamaLauncherGuardsAndLimits(t *testing.T) {
	assets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取内嵌资产失败: %v", err)
	}
	for _, name := range []string{"vllm_launcher.sh", "vllm_parser_probe.py", "llama_launcher.sh", "health_probe.sh"} {
		raw, ok := assets[name]
		if !ok {
			t.Fatalf("缺少内嵌资产 %s", name)
		}
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("内嵌资产 %s 不得包含 UTF-8 BOM", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("内嵌资产 %s 不得包含 CR 回车字节", name)
		}
		if lines := bytes.Count(raw, []byte("\n")); lines > 500 {
			t.Errorf("内嵌资产 %s 行数 %d 超出 500 行红线", name, lines)
		}
	}

	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", Port: 8000, ToolCallParser: "hermes;id"}); err == nil {
		t.Fatal("预期拦截非法 tool_call_parser 注入字符")
	}
	if _, err := RenderVLLMLauncher(VLLMParams{ModelID: "org/m", Port: 8000, ReasoningParser: "qwen3$(id)"}); err == nil {
		t.Fatal("预期拦截非法 reasoning_parser 注入字符")
	}
	if _, err := RenderLlamaLauncher(LlamaParams{ModelID: "org/m", Port: 8000, ChatTemplate: "chatml;id"}); err == nil {
		t.Fatal("预期拦截非法 chat_template 注入字符")
	}

	llamaScript, err := RenderLlamaLauncher(LlamaParams{
		ModelID:      "unsloth/GLM-4.7-Flash-GGUF",
		QuantTag:     "Q4_K_M",
		CtxSize:      16384,
		NGL:          99,
		Port:         8000,
		ChatTemplate: "chatml",
	})
	if err != nil {
		t.Fatalf("渲染 llama 启动脚本失败: %v", err)
	}
	for _, needle := range []string{
		`llama-server --help 2>&1 | grep -q -- "--jinja"`,
		`NEXUS_GGUF_CHAT_TEMPLATE="chatml"`,
		`[星穹GGUF] 启动附加参数：`,
		`chatml-function-calling`,
	} {
		if !strings.Contains(llamaScript, needle) {
			t.Errorf("llama_launcher.sh 缺少加固锚点 %q", needle)
		}
	}
}
