// 包 runtimes 的 vLLM 夜间版精确轮子解析与 PEP 440 版本倒挂修复专项单元测试。
package runtimes

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

// 用真实 Bash 执行夜间版安装函数，验证 VER-P2-08：缺失 64 位 SHA256 时拒绝无验签直链并回退官方索引，
// 携带有效 64 位 SHA256 且验签通过后走本地轮子安装与 pip 降级，且全局禁用 unsafe-best-match。
func TestVLLMNightlyInstallWithoutHash(t *testing.T) {
	var bash string
	for _, candidate := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if path, err := exec.LookPath(candidate); err == nil {
			bash = path
			break
		}
	}
	if bash == "" {
		t.Skip("未找到 Bash，跳过夜间版安装流程实测")
	}
	launcher, err := RenderVLLMLauncher(VLLMParams{
		ModelID: "OpenUncensored/Qwen4-35B-A3B-Uncensored", Port: 8000,
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(launcher, "unsafe-best-match") {
		t.Fatal("vllm_launcher.sh 严禁再启用 --index-strategy unsafe-best-match")
	}
	const signature = "__nexus_install_nightly_vllm() {"
	_, body, ok := strings.Cut(launcher, signature)
	if !ok {
		t.Fatal("找不到夜间版安装函数")
	}
	body, _, ok = strings.Cut(body, "\n}\n")
	if !ok {
		t.Fatal("夜间版安装函数不完整")
	}
	// 子用例 1：索引页未提供 64 位 SHA256 时，必须拒绝直接安装远端直链并回退官方夜间索引。
	t.Run("无64位摘要拒绝直链回退官方索引", func(t *testing.T) {
		const commands = `set -e
unset NEXUS_WHL_LOCAL
export NEXUS_RUN_DIR=$PWD
vllm_ready=0
uv() { :; }
__nexus_run_uv_pip() { echo "uv-args:$*"; [ "$uv_result" = "0" ] && vllm_ready=1; return "$uv_result"; }
python3() {
  case "$1" in
    -) printf '%s\n' 'https://wheels.vllm.ai/test/vllm-nightly.whl' ;;
    -c)
      case "$2" in
        *import\ vllm*) [ "$vllm_ready" = "1" ] && return 0 || return 1 ;;
        *) return 99 ;;
      esac ;;
    -m) echo "pip-install:$*"; return 99 ;;
    *) return 99 ;;
  esac
}
uv_result=$1
`
		for _, tc := range []struct {
			name, uv string
			wantCode int
		}{
			{"官方索引回退成功", "0", 0},
			{"官方索引回退失败", "1", 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(bash, "-s", "--", tc.uv)
				cmd.Dir = t.TempDir()
				cmd.Stdin = strings.NewReader(commands + signature + body + "\n}\n__nexus_install_nightly_vllm\necho next-stage\n")
				out, err := cmd.CombinedOutput()
				if err != nil && cmd.ProcessState == nil {
					t.Fatal(err)
				}
				logs := string(out)
				if cmd.ProcessState.ExitCode() != tc.wantCode ||
					!strings.Contains(logs, "缺少 64 位 sha256 校验摘要") ||
					strings.Contains(logs, "https://wheels.vllm.ai/test/vllm-nightly.whl") ||
					strings.Contains(logs, "pip-install:") ||
					!strings.Contains(logs, "uv-args:--prerelease=allow -U vllm --torch-backend=auto --extra-index-url https://wheels.vllm.ai/nightly") {
					t.Fatalf("无摘要拒绝直链行为异常，退出码 %d（期望 %d），日志：\n%s", cmd.ProcessState.ExitCode(), tc.wantCode, logs)
				}
			})
		}
	})

	// 子用例 2：索引页给出有效 64 位 SHA256 且验签通过后，安装本地轮子并保留 uv 失败降级 pip 语义。
	t.Run("64位摘要验签通过后走本地安装与降级", func(t *testing.T) {
		const commands = `set -e
unset NEXUS_WHL_LOCAL
export NEXUS_RUN_DIR=$PWD
vllm_ready=0
uv() { :; }
__nexus_run_uv_pip() { echo "uv-install:$*"; [ "$uv_result" = "0" ] && vllm_ready=1; return "$uv_result"; }
python3() {
  case "$1" in
    -) printf '%s\n%s\n' 'https://wheels.vllm.ai/test/vllm-0.9.0-cp38-abi3-manylinux_2_31_x86_64.whl' 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa' ;;
    -c)
      case "$2" in
        *unquote*) echo 'vllm-0.9.0-cp38-abi3-manylinux_2_31_x86_64.whl' ;;
        *hashlib*) : > "$4"; return 0 ;;
        *import\ vllm*) [ "$vllm_ready" = "1" ] && return 0 || return 1 ;;
        *) return 99 ;;
      esac ;;
    -m) echo "pip-install:$*"; [ "$pip_result" = "0" ] && vllm_ready=1; return "$pip_result" ;;
    *) return 99 ;;
  esac
}
uv_result=$1
pip_result=$2
`
		for _, tc := range []struct {
			name, uv, pip string
			wantPip       bool
			wantCode      int
		}{
			{"uv本地安装成功", "0", "42", false, 0},
			{"回退pip本地安装成功", "1", "0", true, 0},
			{"两种安装均失败", "1", "42", true, 42},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cmd := exec.Command(bash, "--noprofile", "--norc", "-s", "--", tc.uv, tc.pip)
				cmd.Dir = t.TempDir()
				cmd.Stdin = strings.NewReader(commands + signature + body + "\n}\n__nexus_install_nightly_vllm\necho next-stage\n")
				out, err := cmd.CombinedOutput()
				if err != nil && cmd.ProcessState == nil {
					t.Fatal(err)
				}
				logs := string(out)
				if left, err := os.ReadDir(cmd.Dir); err != nil || len(left) > 0 {
					t.Errorf("下载暂存目录未清理: %v %v", left, err)
				}
				if cmd.ProcessState.ExitCode() != tc.wantCode || !strings.Contains(logs, "sha256 校验通过") ||
					!strings.Contains(logs, "uv-install:") ||
					strings.Contains(logs, "pip-install:") != tc.wantPip ||
					strings.Contains(logs, "next-stage") != (tc.wantCode == 0) {
					t.Fatalf("退出码 %d（期望 %d），安装日志：\n%s", cmd.ProcessState.ExitCode(), tc.wantCode, logs)
				}
			})
		}
	})
}

// TestVLLMNightlyWheelResolverAndCooperativeSelfHeal 验证直链强装、域名白名单、版本打印、tiktoken 兜底与协同复检逻辑。
func TestVLLMNightlyWheelResolverAndCooperativeSelfHeal(t *testing.T) {
	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:          8000,
		MaxModelLen:   131072,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 启动脚本失败：%v", err)
	}
	if strings.ContainsRune(script, '\r') {
		t.Fatal("渲染后的 vLLM 启动脚本包含非法 CR 回车字节（必须为纯 LF）")
	}

	// 1. 核验脚本关键契约锚点：直链强装、pip 降级、版本打印、tiktoken 兜底、transformers 协同升级与二次原生复检
	requiredAnchors := []string{
		"__NEXUS_NIGHTLY_WHL_RESOLVE__",
		"https://wheels.vllm.ai/nightly/vllm/",
		"--reinstall-package vllm \"$NEXUS_NIGHTLY_WHL_URL\"",
		"--force-reinstall --no-deps \"$NEXUS_NIGHTLY_WHL_URL\"",
		`__nexus_print_vllm_versions "升级前"`,
		`__nexus_print_vllm_versions "升级后"`,
		`__nexus_print_vllm_versions "transformers协同升级后"`,
		"import tiktoken",
		"__nexus_run_uv_pip tiktoken",
		"__nexus_run_uv_pip --no-deps -U transformers",
		`NEXUS_VLLM_EXTRA_ARGS=""`,
		`NEXUS_VLLM_EXTRA_ARGS="--model-impl transformers"`,
		"https://wheels.vllm.ai/*.whl",
	}
	for _, anchor := range requiredAnchors {
		if !strings.Contains(script, anchor) {
			t.Errorf("vLLM 启动脚本缺少关键防回归锚点：%s", anchor)
		}
	}

	// 校验复检通过后保持原生启动、仅复检非零才回退 --model-impl transformers 的顺序关系
	recheckIdx := strings.Index(script, `if [ "$NEXUS_RECHECK_RC" -eq 10 ]; then`)
	nativeIdx := strings.Index(script, `if [ "$NEXUS_RECHECK_RC" -eq 0 ]; then`)
	fallbackIdx := strings.Index(script, `NEXUS_VLLM_EXTRA_ARGS="--model-impl transformers"`)
	if recheckIdx < 0 || nativeIdx <= recheckIdx || fallbackIdx <= nativeIdx {
		t.Fatalf("阶段 B 协同升级与二次复检顺序异常：recheck=%d native=%d fallback=%d", recheckIdx, nativeIdx, fallbackIdx)
	}

	// 2. 使用本机真实 Python 解释器抽取并实跑内嵌的 __NEXUS_NIGHTLY_WHL_RESOLVE__ 解析块
	py, err := exec.LookPath("python")
	if err != nil {
		py, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Skip("当前环境未找到 Python 解释器，跳过脚本实跑校验")
	}

	pyTestDriver := `
import ast, sys

script = sys.stdin.read()
marker = "__NEXUS_NIGHTLY_WHL_RESOLVE__"
start = script.index("<<'" + marker + "'")
body_start = script.index("\n", start) + 1
body_end = script.index("\n" + marker + "\n", body_start)
body = script[body_start:body_end]

# 先做语法树完整性校验
ast.parse(body)

ns = {"__name__": "nexus_nightly_test"}
exec(compile(body, "vllm_nightly_resolver.py", "exec"), ns)
resolve = ns["resolve_nightly_wheel"]

# 场景一：真实 PEP 503 夜间索引 HTML，包含相对路径 ../../<sha>/... 与多架构/多版本/带 #sha256 锚点，
# 同时混入高版本号的外域/非HTTPS/带query/命令注入恶意链接，检验全部被安全过滤并精准选中官方轮子
sample_html = """<!DOCTYPE html>
<html><body>
  <a href="https://evil.example/vllm-9.9.9.dev999-cp38-abi3-manylinux_2_31_x86_64.whl">外域高版本投毒</a>
  <a href="https://wheels.vllm.ai.evil.com/vllm-9.9.9.dev999-cp38-abi3-manylinux_2_31_x86_64.whl">域名后缀伪装</a>
  <a href="//evil.example/vllm-9.9.9.dev999-cp38-abi3-manylinux_2_31_x86_64.whl">协议相对外域</a>
  <a href="http://wheels.vllm.ai/6a80b7463/vllm-9.9.9.dev999-cp38-abi3-manylinux_2_31_x86_64.whl">明文HTTP降级</a>
  <a href="https://wheels.vllm.ai/6a80b7463/vllm-9.9.9.dev999-cp38-abi3-manylinux_2_31_x86_64.whl?evil=1">带查询参数</a>
  <a href="https://wheels.vllm.ai/6a80b7463/vllm-9.9.9-cp38-abi3-manylinux_2_31_x86_64.whl;id">命令注入</a>
  <a href="../../old000001/vllm-0.35.0rc1.dev695%2Bgold000001-cp38-abi3-manylinux_2_31_x86_64.whl">旧dev695</a>
  <a href="../../6a80b7463/vllm-0.35.0rc1.dev696%2Bg6a80b7463-cp38-abi3-manylinux_2_31_x86_64.whl#sha256=deadbeef">最新x86_64</a>
  <a href="../../6a80b7463/vllm-0.35.0rc1.dev696%2Bg6a80b7463-cp38-abi3-manylinux_2_31_aarch64.whl#sha256=cafebabe">最新aarch64</a>
  <a href="../../6a80b7463/vllm-0.35.0rc1.dev700%2Bcpu-cp38-abi3-manylinux_2_31_x86_64.whl">CPU特殊轮子应降权</a>
</body></html>"""

got_x86 = resolve(sample_html, arch="x86_64", py_ver=(3, 12))
want_x86 = "https://wheels.vllm.ai/6a80b7463/vllm-0.35.0rc1.dev696%2Bg6a80b7463-cp38-abi3-manylinux_2_31_x86_64.whl"
assert got_x86 == want_x86, f"x86_64 解析错误：got={got_x86!r} want={want_x86!r}"

got_arm = resolve(sample_html, arch="aarch64", py_ver=(3, 12))
want_arm = "https://wheels.vllm.ai/6a80b7463/vllm-0.35.0rc1.dev696%2Bg6a80b7463-cp38-abi3-manylinux_2_31_aarch64.whl"
assert got_arm == want_arm, f"aarch64 解析错误：got={got_arm!r} want={want_arm!r}"

# 场景二：仅含当前 Python 精确 ABI 轮子时按 cp<主><次> 精准匹配并忽略其他 Python 版本
exact_abi_html = """
<a href="../../abc1234/vllm-0.35.0rc1.dev696%2Bgabc1234-cp311-cp311-manylinux_2_31_x86_64.whl">py311</a>
<a href="../../abc1234/vllm-0.35.0rc1.dev696%2Bgabc1234-cp312-cp312-manylinux_2_31_x86_64.whl">py312</a>
"""
got_cp312 = resolve(exact_abi_html, arch="x86_64", py_ver=(3, 12))
assert got_cp312.endswith("-cp312-cp312-manylinux_2_31_x86_64.whl"), f"cp312 精确匹配失败：{got_cp312!r}"

# 场景三：纯恶意外域 HTML 必须彻底拒绝并返回空串
malicious_only_html = """
<a href="https://evil.example/vllm-0.35.0rc1.dev696-cp38-abi3-manylinux_2_31_x86_64.whl">外域</a>
<a href="http://wheels.vllm.ai/6a80b7463/vllm-0.35.0rc1.dev696-cp38-abi3-manylinux_2_31_x86_64.whl">非HTTPS</a>
<a href="https://wheels.vllm.ai/6a80b7463/not-a-wheel.tar.gz">非whl</a>
<a href="https://wheels.vllm.ai/6a80b7463/vllm-0.35.0rc1.dev696-cp38-abi3-manylinux_2_31_x86_64.whl?x=1">带query</a>
"""
got_bad = resolve(malicious_only_html, arch="x86_64", py_ver=(3, 12))
assert got_bad == "", f"纯恶意索引必须返回空串，实际={got_bad!r}"

# 场景四：抽取并实跑 __nexus_print_vllm_versions 内联脚本，确保兼容任意 Python 3.8~3.14 无语法错误
v_start = script.index("__nexus_print_vllm_versions()")
v_q1 = script.index("python3 -c '", v_start) + len("python3 -c '")
v_q2 = script.index("' \"$1\"", v_q1)
ver_snippet = script[v_q1:v_q2]
ast.parse(ver_snippet)
old_argv = sys.argv
try:
    sys.argv = ["ver_check", "升级前"]
    exec(compile(ver_snippet, "vllm_version_snapshot.py", "exec"), {})
finally:
    sys.argv = old_argv

print("NIGHTLY_RESOLVER_PY_OK")
`

	cmd := exec.Command(py, "-X", "utf8", "-c", pyTestDriver)
	cmd.Stdin = strings.NewReader(script)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("真实 Python 解释器执行夜间版轮子解析校验失败：%v\n输出：\n%s", runErr, string(out))
	}
	if !strings.Contains(string(out), "[版本快照] 升级前：vllm=") || !strings.Contains(string(out), "NIGHTLY_RESOLVER_PY_OK") {
		t.Fatalf("未观察到版本快照与 Python 校验成功标记，实际输出：%s", string(out))
	}
}

// TestVLLMSpeedupFlashInferHFTransferFrontierOneShotAndStageTiming 验证四项极速部署优化与阶段耗时输出。
func TestVLLMSpeedupFlashInferHFTransferFrontierOneShotAndStageTiming(t *testing.T) {
	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:          8000,
		MaxModelLen:   131072,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 极速启动脚本失败：%v", err)
	}

	// 1. 核验动态 MAX_JOBS、FLASHINFER_NVCC_THREADS=2、flashinfer download-kernels、hf_transfer 装后激活、前沿直装与阶段耗时日志
	required := []string{
		"33554432",
		"MAX_JOBS=12",
		`FLASHINFER_NVCC_THREADS="${FLASHINFER_NVCC_THREADS:-2}"`,
		"timeout 120 flashinfer download-kernels",
		"--disable-flashinfer-autotune",
		"__nexus_is_frontier_model",
		`qwen[-_]?4|qwen[-_]?3\.8|step[-_]?5`,
		"__nexus_install_nightly_vllm",
		"__nexus_run_uv_pip hf_transfer",
		`export HF_HUB_ENABLE_HF_TRANSFER="1"`,
		"[阶段 1/4 安装与加速]",
		"[阶段 2/4 架构自检与核函数预热]",
		"[阶段 3/4 启动引擎拉取权重与加载显存]",
		"[阶段耗时]",
	}
	for _, needle := range required {
		if !strings.Contains(script, needle) {
			t.Errorf("vLLM 极速启动脚本缺少关键提速锚点：%s", needle)
		}
	}

	// 校验 hf_transfer 激活必须位于补装之后（避免原脚本在装前检查导致恒为 0 的缺陷）
	installIdx := strings.Index(script, "__nexus_run_uv_pip hf_transfer")
	enableIdx := strings.Index(script, `export HF_HUB_ENABLE_HF_TRANSFER="1"`)
	if installIdx < 0 || enableIdx <= installIdx {
		t.Fatalf("HF_HUB_ENABLE_HF_TRANSFER=1 必须在补装 hf_transfer 之后复查激活：install=%d enable=%d", installIdx, enableIdx)
	}

	// 2. 核验 GGUF 与多模态启动脚本也已具备 hf_transfer 补装与装后激活
	llamaS, err := RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/GLM-4.7-Flash-GGUF", Port: 8001})
	if err != nil || !strings.Contains(llamaS, "uv pip install --system hf_transfer") {
		t.Fatalf("llama_launcher.sh 缺少 hf_transfer 补装加速：err=%v", err)
	}
	mmS, err := RenderMultimodalLauncher(MultimodalParams{Modality: "image", ModelID: "black-forest-labs/FLUX.1-dev", Port: 8188})
	if err != nil || !strings.Contains(mmS, `uv pip install --python "$NEXUS_MM_PY" hf_transfer`) {
		t.Fatalf("multimodal_launcher.sh 缺少 hf_transfer 补装加速：err=%v", err)
	}

	// 3. 真实 Python 解释器实跑阶段 E __NEXUS_VLLM_PARSER_PROBE__，验证 --disable-flashinfer-autotune 对普通模型与 Qwen4 均精准自动附加且不重复
	py, err := exec.LookPath("python")
	if err != nil {
		py, err = exec.LookPath("python3")
	}
	if err != nil {
		t.Skip("当前环境未找到 Python 解释器，跳过阶段 E 实跑校验")
	}

	pyProbeDriver := `
import io, os, subprocess, sys
from contextlib import redirect_stdout

script = sys.stdin.read()
marker = "__NEXUS_VLLM_PARSER_PROBE__"
start = script.index("<<'" + marker + "'")
body_start = script.index("\n", start) + 1
body_end = script.index("\n" + marker + "\n", body_start)
body = script[body_start:body_end]

class FakeHelp:
    stdout = "--reasoning-parser {qwen4,qwen3} --enable-auto-tool-choice --tool-call-parser {qwen4,hermes} --enable-prefix-caching --disable-flashinfer-autotune"
    stderr = ""

subprocess.run = lambda *a, **kw: FakeHelp()

def run_probe(model_id, extra=""):
    os.environ["NEXUS_CHECK_MODEL_ID"] = model_id
    os.environ["NEXUS_VLLM_EXTRA_ARGS"] = extra
    buf = io.StringIO()
    with redirect_stdout(buf):
        exec(compile(body, "vllm_parser_probe.py", "exec"), {})
    return buf.getvalue().strip()

# 普通模型（无推理/工具解析器需求）也必须自动探测并附加 --disable-flashinfer-autotune
out_plain = run_probe("meta-llama/Llama-3.1-8B-Instruct")
assert "--disable-flashinfer-autotune" in out_plain, f"普通模型未附加 --disable-flashinfer-autotune：{out_plain!r}"

# Qwen4 前沿模型同时获得解析器、前缀缓存与 --disable-flashinfer-autotune
out_q4 = run_probe("OpenUncensored/Qwen4-35B-A3B-Uncensored")
for flag in ("--reasoning-parser qwen4", "--tool-call-parser qwen4", "--enable-prefix-caching", "--disable-flashinfer-autotune"):
    assert flag in out_q4, f"Qwen4 缺少预期参数 {flag}：{out_q4!r}"

# 已显式指定时不重复追加
out_dup = run_probe("meta-llama/Llama-3.1-8B-Instruct", "--disable-flashinfer-autotune")
assert "--disable-flashinfer-autotune" not in out_dup, f"显式指定时不应重复追加：{out_dup!r}"

print("SPEEDUP_PROBE_PY_OK")
`
	cmd := exec.Command(py, "-X", "utf8", "-c", pyProbeDriver)
	cmd.Stdin = strings.NewReader(script)
	out, runErr := cmd.CombinedOutput()
	if runErr != nil {
		t.Fatalf("真实 Python 解释器实跑阶段 E 提速参数探测失败：%v\n输出：\n%s", runErr, string(out))
	}
	if !strings.Contains(string(out), "SPEEDUP_PROBE_PY_OK") {
		t.Fatalf("未观察到阶段 E 提速实跑成功标记：%s", string(out))
	}
}
