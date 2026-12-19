package runtimes

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func extractVLLMRunnerBody(t *testing.T, script string) string {
	t.Helper()
	const tag = "cat <<'__NEXUS_VLLM_RUNNER__'"
	idx := strings.Index(script, tag)
	if idx < 0 {
		t.Fatal("未找到 vLLM 内层运行脚本起始标记")
	}
	nl := strings.IndexByte(script[idx:], '\n')
	if nl < 0 {
		t.Fatal("vLLM 内层运行脚本起始行缺少换行")
	}
	rest := script[idx+nl+1:]
	body, _, ok := strings.Cut(rest, "\n__NEXUS_VLLM_RUNNER__\n")
	if !ok {
		t.Fatal("未找到 vLLM 内层运行脚本结束标记")
	}
	return body
}

// TestS54P139BlankCardNightlyUVFallbackNoEmptyShell 验证 P1-39：
// 1) 空白新卡直装前沿模型夜间版时，uv 失败严禁走 pip --no-deps 装出空壳并伪造成功，必须回退正式版完整安装；
// 2) 安装返回 0 前必须复核 python3 -c "import vllm"；
// 3) 节点已有旧版 uv 不支持 --torch-backend 时按需升级或省略该参数；
// 4) 仅当调用前已存在可用 vllm 时，uv 失败才允许 --no-deps 覆写轮子。
func TestS54P139BlankCardNightlyUVFallbackNoEmptyShell(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:          8000,
		MaxModelLen:   16384,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 脚本失败: %v", err)
	}
	runner := extractVLLMRunnerBody(t, script)
	stage1End := strings.Index(runner, "# 阶段 B：")
	if stage1End <= 0 {
		t.Fatal("未找到阶段 B 分界标记")
	}
	// 提取从函数定义到阶段 1 结束的真实内层脚本。
	stage1 := runner[:stage1End]

	t.Run("空白新卡uv失败禁走no-deps且触发正式版回退", func(t *testing.T) {
		tmpDir := t.TempDir()
		callLog := filepath.Join(tmpDir, "calls.log")
		harness := `set -e
export NEXUS_CHECK_MODEL_ID="OpenUncensored/Qwen4-35B-A3B-Uncensored"
export NEXUS_VLLM_PORT="8000"
export NEXUS_VLLM_MAX_LEN="16384"
export NEXUS_VLLM_SELECTED_QUANT="bf16"
export NEXUS_VLLM_QUANT_FLAGS=""
export NEXUS_REQUIRE_BNB="0"
export NEXUS_TRUST_REMOTE_CODE="0"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(tmpDir) + `"
CALL_LOG="` + toPOSIXPathForBash(callLog) + `"
STATE_FILE="` + toPOSIXPathForBash(filepath.Join(tmpDir, "state")) + `"
echo "none" > "$STATE_FILE"
: > "$CALL_LOG"
uv() {
  printf 'UV:%s\n' "$*" >> "$CALL_LOG"
  case "$*" in
    *"--help"*) echo "Usage: uv pip install --torch-backend"; return 0 ;;
    *"--reinstall-package vllm"*) return 1 ;;
    *"-U vllm"*) echo "full" > "$STATE_FILE"; return 0 ;;
    *"hf_transfer"*) return 0 ;;
  esac
  return 0
}
python3() {
  case "$1" in
    -)
      cat >/dev/null
      if [ "${2:-}" = "" ]; then
        printf '%s\n%s\n' 'https://wheels.vllm.ai/abc1234/vllm-0.35.0.dev1-cp38-abi3-manylinux_2_31_x86_64.whl' 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
      fi
      return 0 ;;
    -c)
      case "$2" in
        *"import vllm"*)
          [ "$(cat "$STATE_FILE")" = "full" ] && return 0 || return 1 ;;
        *"import hf_transfer"*) return 0 ;;
        *"unquote"*) echo 'vllm-0.35.0.dev1-cp38-abi3-manylinux_2_31_x86_64.whl'; return 0 ;;
        *"hashlib"*) : > "$4"; return 0 ;;
        *) return 0 ;;
      esac ;;
    -m)
      printf 'PIP:%s\n' "$*" >> "$CALL_LOG"
      case "$*" in
        *"--no-deps"*)
          # 模拟空白卡 --no-deps 仅解包空壳，实际 import vllm 仍缺 msgspec 失败
          echo "bare" > "$STATE_FILE"
          return 0 ;;
        *"pip install"*)
          # 模拟空白卡常规 pip 装夜间轮子遇依赖冲突失败，应退回正式版
          return 1 ;;
      esac
      return 0 ;;
  esac
  return 0
}
` + stage1 + `
printf 'STATE=%s NIGHTLY_DONE=%s\n' "$(cat "$STATE_FILE")" "${NEXUS_NIGHTLY_DONE:-0}"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行空白新卡阶段 1 失败: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		calls := string(callsBytes)
		if strings.Contains(calls, "--no-deps") {
			t.Fatalf("空白新卡 uv 失败后严禁执行 pip --no-deps 装出空壳，调用记录:\n%s", calls)
		}
		if !strings.Contains(string(out), "STATE=full NIGHTLY_DONE=0") {
			t.Fatalf("空白新卡夜间版失败后必须回退正式版完整安装且不得伪造 NEXUS_NIGHTLY_DONE=1，实际输出:\n%s\n调用:\n%s", string(out), calls)
		}
	})

	t.Run("旧版uv不支持torch-backend时自动升级或省略该参数", func(t *testing.T) {
		tmpDir := t.TempDir()
		callLog := filepath.Join(tmpDir, "calls.log")
		harness := `set -e
export NEXUS_CHECK_MODEL_ID="OpenUncensored/Qwen4-35B-A3B-Uncensored"
export NEXUS_VLLM_PORT="8000"
export NEXUS_VLLM_MAX_LEN="16384"
export NEXUS_VLLM_SELECTED_QUANT="bf16"
export NEXUS_VLLM_QUANT_FLAGS=""
export NEXUS_REQUIRE_BNB="0"
export NEXUS_TRUST_REMOTE_CODE="0"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(tmpDir) + `"
CALL_LOG="` + toPOSIXPathForBash(callLog) + `"
STATE_FILE="` + toPOSIXPathForBash(filepath.Join(tmpDir, "state")) + `"
echo "none" > "$STATE_FILE"
: > "$CALL_LOG"
uv() {
  printf 'UV:%s\n' "$*" >> "$CALL_LOG"
  case "$*" in
    *"--help"*) echo "Usage: uv pip install [OPTIONS]"; return 0 ;;
    *"--torch-backend"*) echo "error: unexpected argument '--torch-backend'" >&2; return 2 ;;
    *"--reinstall-package vllm"*) echo "nightly_ok" > "$STATE_FILE"; return 0 ;;
  esac
  return 0
}
python3() {
  case "$1" in
    -)
      cat >/dev/null
      if [ "${2:-}" = "" ]; then
        printf '%s\n%s\n' 'https://wheels.vllm.ai/abc1234/vllm-0.35.0.dev1-cp38-abi3-manylinux_2_31_x86_64.whl' 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'
      fi
      return 0 ;;
    -c)
      case "$2" in
        *"import vllm"*) [ "$(cat "$STATE_FILE")" = "nightly_ok" ] && return 0 || return 1 ;;
        *"import hf_transfer"*) return 0 ;;
        *"unquote"*) echo 'vllm-0.35.0.dev1-cp38-abi3-manylinux_2_31_x86_64.whl'; return 0 ;;
        *"hashlib"*) : > "$4"; return 0 ;;
        *) return 0 ;;
      esac ;;
    -m)
      printf 'PIP:%s\n' "$*" >> "$CALL_LOG"
      # 模拟离线或镜像原因 uv 自身无法升级，uv 仍为旧版
      return 1 ;;
  esac
  return 0
}
` + stage1 + `
printf 'STATE=%s NIGHTLY_DONE=%s\n' "$(cat "$STATE_FILE")" "${NEXUS_NIGHTLY_DONE:-0}"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行旧版 uv 兼容场景失败: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		calls := string(callsBytes)
		if !strings.Contains(string(out), "STATE=nightly_ok NIGHTLY_DONE=1") {
			t.Fatalf("旧版 uv 不支持 --torch-backend 时应尝试升级并在不支持时省略该参数完成安装，实际输出:\n%s\n调用:\n%s", string(out), calls)
		}
		if strings.Contains(calls, "UV:pip install --system --prerelease=allow --reinstall-package vllm") && strings.Contains(calls, "--torch-backend=auto") {
			t.Fatalf("确认旧版 uv 不支持 --torch-backend 后仍传入了该参数，调用记录:\n%s", calls)
		}
	})

	t.Run("已有vllm时允许no-deps覆写并在返回前复核import", func(t *testing.T) {
		tmpDir := t.TempDir()
		callLog := filepath.Join(tmpDir, "calls.log")
		const sig = "__nexus_install_nightly_vllm() {"
		_, body, ok := strings.Cut(runner, sig)
		if !ok {
			t.Fatal("未找到 __nexus_install_nightly_vllm")
		}
		body, _, ok = strings.Cut(body, "\n}\n")
		if !ok {
			t.Fatal("__nexus_install_nightly_vllm 函数体不完整")
		}
		uvHelperIdx := strings.Index(runner, "__nexus_run_uv_pip() {")
		fnIdx := strings.Index(runner, sig)
		helpers := runner[uvHelperIdx:fnIdx]
		harness := `set -e
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(tmpDir) + `"
CALL_LOG="` + toPOSIXPathForBash(callLog) + `"
: > "$CALL_LOG"
uv() {
  case "$*" in
    *"--help"*) echo "Usage: uv pip install --torch-backend"; return 0 ;;
  esac
  return 1
}
python3() {
  case "$1" in
    -) printf '%s\n%s\n' 'https://wheels.vllm.ai/abc1234/vllm-0.35.0.dev1-cp38-abi3-manylinux_2_31_x86_64.whl' 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa'; return 0 ;;
    -c)
      case "$2" in
        *"import vllm"*)
          # 调用前返回 0（已有 vllm），覆写后模拟 ABI 损坏返回 1 检验返回前复核
          if [ -f "$NEXUS_RUN_DIR/broken_after" ]; then return 1; fi
          return 0 ;;
        *"unquote"*) echo 'vllm-0.35.0.dev1-cp38-abi3-manylinux_2_31_x86_64.whl'; return 0 ;;
        *"hashlib"*) : > "$4"; return 0 ;;
        *) return 0 ;;
      esac ;;
    -m)
      printf 'PIP:%s\n' "$*" >> "$CALL_LOG"
      : > "$NEXUS_RUN_DIR/broken_after"
      return 0 ;;
  esac
  return 0
}
` + helpers + sig + body + "\n}\n" + `
rc=0
__nexus_install_nightly_vllm || rc=$?
printf 'RC=%d\n' "$rc"
`
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = tmpDir
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		if rErr != nil {
			t.Fatalf("执行已有 vllm 覆写复核场景失败: %v\n%s", rErr, string(out))
		}
		callsBytes, _ := os.ReadFile(callLog)
		calls := string(callsBytes)
		if !strings.Contains(calls, "--force-reinstall --no-deps") {
			t.Fatalf("已有 vllm 场景应允许 --no-deps 覆写，实际调用:\n%s", calls)
		}
		if !strings.Contains(string(out), "RC=1") {
			t.Fatalf("覆写后 import vllm 失败时必须返回非零，实际输出:\n%s", string(out))
		}
	})
}

// TestS54S53P251Stage2NightlyFailureFallsBackUnderSetE 验证 S53-P2-51：
// 阶段 2 在 set -e 下夜间版安装失败时不得直接中止脚本，必须继续进入复检与 --model-impl transformers 兼容回退分支。
func TestS54S53P251Stage2NightlyFailureFallsBackUnderSetE(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "org/frontier-new-arch",
		Port:          8000,
		MaxModelLen:   16384,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 脚本失败: %v", err)
	}
	runner := extractVLLMRunnerBody(t, script)
	bStart := strings.Index(runner, "NEXUS_PREFLIGHT_RC=0")
	bEnd := strings.Index(runner, "# 上下文原生上限安全钳位")
	if bStart < 0 || bEnd <= bStart {
		t.Fatalf("未能在 vllm_launcher.sh 定位阶段 2 架构升级段: start=%d end=%d", bStart, bEnd)
	}
	stage2Upgrade := runner[bStart:bEnd]

	tmpDir := t.TempDir()
	harness := `set -e
set -f
NEXUS_NIGHTLY_DONE=0
NEXUS_VLLM_EXTRA_ARGS=""
__nexus_print_vllm_versions() { echo "VER:$1"; }
__nexus_run_uv_pip() { return 0; }
__nexus_install_nightly_vllm() { echo "NIGHTLY_CALLED"; return 1; }
__nexus_check_vllm_arch() {
  echo "CHECK:${1:-initial}"
  return 11
}
python3() {
  case "$*" in
    *"import tiktoken"*) return 0 ;;
    *"--help"*) echo "--model-impl {auto,vllm,transformers}"; return 0 ;;
  esac
  return 0
}
` + stage2Upgrade + `
printf 'EXTRA_ARGS=%s\n' "$NEXUS_VLLM_EXTRA_ARGS"
`
	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Dir = tmpDir
	cmd.Stdin = strings.NewReader(harness)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil {
		t.Fatalf("阶段 2 夜间源失败在 set -e 下异常中止，未能进入兼容回退分支: err=%v\n输出:\n%s", rErr, string(out))
	}
	got := string(out)
	if !strings.Contains(got, "NIGHTLY_CALLED") || !strings.Contains(got, "CHECK:strict") || !strings.Contains(got, "EXTRA_ARGS=--model-impl transformers") {
		t.Fatalf("阶段 2 夜间版升级失败后未正确执行复检并启用 --model-impl transformers 兼容模式，输出:\n%s", got)
	}
}

// TestS54P140ReuseVLLMNodeInstallsExtraPackages 验证 P1-40：
// 已装 vLLM 的显卡节点复用部署自定义配方时，阶段 1 必须按包名与版本约束补装 workflow.packages 中全部缺失额外依赖。
func TestS54P140ReuseVLLMNodeInstallsExtraPackages(t *testing.T) {
	bashBin := findBashForR29Test(t)
	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "org/custom-vllm",
		Port:          8000,
		MaxModelLen:   8192,
		SelectedQuant: "bf16",
		Packages:      []string{"nexus-fake-present", "nexus-fake-old==2.0.0", "nexus-fake-missing", "nexus-fake-extra[opt]"},
	})
	if err != nil {
		t.Fatalf("渲染带额外依赖的 vLLM 脚本失败: %v", err)
	}
	runner := extractVLLMRunnerBody(t, script)
	stage1End := strings.Index(runner, "# 阶段 B：")
	if stage1End <= 0 {
		t.Fatal("未找到阶段 B 分界标记")
	}
	stage1 := runner[:stage1End]

	tmpDir := t.TempDir()
	fakeSite := filepath.Join(tmpDir, "site")
	// 构造真实可被 python3 importlib.metadata 识别的 dist-info：
	// vllm、hf_transfer、nexus-fake-present 已装；nexus-fake-old 版本为 1.0.0（低于 ==2.0.0）；其余未装。
	mkDist := func(dirName, meta string) {
		d := filepath.Join(fakeSite, dirName)
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "METADATA"), []byte(meta), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	mkDist("nexus_fake_present-1.0.0.dist-info", "Metadata-Version: 2.1\nName: nexus-fake-present\nVersion: 1.0.0\n")
	mkDist("nexus_fake_old-1.0.0.dist-info", "Metadata-Version: 2.1\nName: nexus-fake-old\nVersion: 1.0.0\n")
	if err := os.WriteFile(filepath.Join(fakeSite, "vllm.py"), []byte("# fake vllm\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(fakeSite, "hf_transfer.py"), []byte("# fake hf_transfer\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	callLog := filepath.Join(tmpDir, "calls.log")
	harness := `set -e
export NEXUS_CHECK_MODEL_ID="org/custom-vllm"
export NEXUS_VLLM_PORT="8000"
export NEXUS_VLLM_MAX_LEN="8192"
export NEXUS_VLLM_SELECTED_QUANT="bf16"
export NEXUS_VLLM_QUANT_FLAGS=""
export NEXUS_REQUIRE_BNB="0"
export NEXUS_TRUST_REMOTE_CODE="0"
export NEXUS_RUN_DIR="` + toPOSIXPathForBash(tmpDir) + `"
export PYTHONPATH="` + toPOSIXPathForBash(fakeSite) + `"
CALL_LOG="` + toPOSIXPathForBash(callLog) + `"
: > "$CALL_LOG"
uv() {
  printf 'UV:%s\n' "$*" >> "$CALL_LOG"
  return 0
}
` + stage1 + "\n"

	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Dir = tmpDir
	cmd.Stdin = strings.NewReader(harness)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil {
		t.Fatalf("执行复用卡额外依赖补装场景失败: %v\n%s", rErr, string(out))
	}
	callsBytes, _ := os.ReadFile(callLog)
	calls := string(callsBytes)
	for _, want := range []string{"nexus-fake-old==2.0.0", "nexus-fake-missing", "nexus-fake-extra[opt]"} {
		if !strings.Contains(calls, want) {
			t.Errorf("已装 vLLM 节点复用部署时漏装额外依赖 %s，实际调用记录:\n%s\n脚本输出:\n%s", want, calls, string(out))
		}
	}
	if strings.Contains(calls, "nexus-fake-present") {
		t.Errorf("已满足的额外依赖 nexus-fake-present 不应重复安装，调用记录:\n%s", calls)
	}
	if strings.Contains(calls, " vllm") {
		t.Errorf("已装 vLLM 不应被额外包补装分支重复安装，调用记录:\n%s", calls)
	}
}

// TestS54P252NightlyWheelResolverVersionBeforeABIAndPreReleaseOrder 验证 P2-52：
// 夜间版轮子解析器必须版本号优先于 abi_rank，且同阶段正式版 > 预发布无 dev > 预发布带 devN。
func TestS54P252NightlyWheelResolverVersionBeforeABIAndPreReleaseOrder(t *testing.T) {
	py := requirePythonForTest(t)
	script, err := RenderVLLMLauncher(VLLMParams{
		ModelID:       "OpenUncensored/Qwen4-35B-A3B-Uncensored",
		Port:          8000,
		MaxModelLen:   16384,
		SelectedQuant: "bf16",
	})
	if err != nil {
		t.Fatalf("渲染 vLLM 脚本失败: %v", err)
	}
	driver := `
import sys
script = sys.stdin.read()
marker = "__NEXUS_NIGHTLY_WHL_RESOLVE__"
start = script.index("<<'" + marker + "'")
body_start = script.index("\n", start) + 1
body_end = script.index("\n" + marker + "\n", body_start)
body = script[body_start:body_end]
ns = {"__name__": "test_s54_p2_52"}
exec(compile(body, "vllm_nightly_resolver.py", "exec"), ns)
resolve = ns["resolve_nightly_wheel"]

# 1. 新版 cp310-abi3 / cp312 必须压过旧版 cp38-abi3
mixed_abi_html = """
<a href="../../old001/vllm-0.11.0.dev10%2Bgold-cp38-abi3-manylinux_2_31_x86_64.whl#sha256=1111111111111111111111111111111111111111111111111111111111111111">old-cp38</a>
<a href="../../new001/vllm-0.35.0rc1.dev1%2Bgnew-cp310-abi3-manylinux_2_31_x86_64.whl#sha256=2222222222222222222222222222222222222222222222222222222222222222">new-cp310</a>
"""
got_mixed = resolve(mixed_abi_html, arch="x86_64", py_ver=(3, 12))
assert "0.35.0rc1.dev1" in got_mixed, f"历史 cp38-abi3 压过了新版 cp310-abi3: {got_mixed!r}"

mixed_exact_html = """
<a href="../../old001/vllm-0.11.0-cp38-abi3-manylinux_2_31_x86_64.whl">old-cp38</a>
<a href="../../new002/vllm-0.35.0-cp312-cp312-manylinux_2_31_x86_64.whl">new-cp312</a>
"""
got_exact = resolve(mixed_exact_html, arch="x86_64", py_ver=(3, 12))
assert "0.35.0-cp312-cp312" in got_exact, f"历史 cp38-abi3 压过了新版 cp312-cp312: {got_exact!r}"

# 2. 同版本无 .dev 的 rc1 必须高于 rc1.dev1
rc_html = """
<a href="../../g1/vllm-0.35.0rc1.dev1%2Bg1-cp38-abi3-manylinux_2_31_x86_64.whl">rc1.dev1</a>
<a href="../../g2/vllm-0.35.0rc1%2Bg2-cp38-abi3-manylinux_2_31_x86_64.whl">rc1</a>
"""
got_rc = resolve(rc_html, arch="x86_64", py_ver=(3, 12))
assert "0.35.0rc1%2Bg2" in got_rc, f"rc1.dev1 错误压过了 rc1: {got_rc!r}"

# 3. 完整 PEP 440 阶段序：dev < a1.dev1 < a1 < b1 < rc1.dev1 < rc1 < rc2.dev1 < final < post1
ordered = [
    "vllm-0.35.0.dev10-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0a1.dev1-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0a1-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0b1-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0rc1.dev1-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0rc1-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0rc2.dev1-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0-cp38-abi3-manylinux_2_31_x86_64.whl",
    "vllm-0.35.0.post1-cp38-abi3-manylinux_2_31_x86_64.whl",
]
for i in range(len(ordered) - 1):
    pair_html = f'<a href="../../b/{ordered[i+1]}">hi</a><a href="../../a/{ordered[i]}">lo</a>'
    pick = resolve(pair_html, arch="x86_64", py_ver=(3, 12))
    assert pick.endswith(ordered[i+1]), f"序关系错误：{ordered[i+1]} 应高于 {ordered[i]}，实际选了 {pick!r}"

# 4. 同版本完全一致时再按 abi_rank 择优（cp38-abi3 > cp312-cp312）
tie_html = """
<a href="../../t1/vllm-0.35.0rc1-cp312-cp312-manylinux_2_31_x86_64.whl">cp312</a>
<a href="../../t2/vllm-0.35.0rc1-cp38-abi3-manylinux_2_31_x86_64.whl">cp38-abi3</a>
"""
got_tie = resolve(tie_html, arch="x86_64", py_ver=(3, 12))
assert "cp38-abi3" in got_tie, f"同版本下未按 abi_rank 优选 cp38-abi3: {got_tie!r}"
print("S54_P2_52_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Stdin = strings.NewReader(script)
	out, rErr := cmd.CombinedOutput()
	if rErr != nil || !strings.Contains(string(out), "S54_P2_52_OK") {
		t.Fatalf("P2-52 夜间版轮子版本与 ABI 排序验证失败: err=%v\n%s", rErr, string(out))
	}
}

// TestS54P253VLLMQuantFP16UsesFloat16OnModernGPU 验证 P2-53：
// 配方显式选择 quantization=fp16（或 float16）时，在 sm>=8.0 主流显卡上必须传入 --dtype float16 而非静默覆盖为 bfloat16。
func TestS54P253VLLMQuantFP16UsesFloat16OnModernGPU(t *testing.T) {
	bashBin := findBashForR29Test(t)
	cases := []struct {
		name      string
		quant     string
		gpuProbe  int
		wantDtype string
	}{
		{"主流显卡显式fp16", "fp16", 0, "float16"},
		{"主流显卡显式float16别名", "float16", 0, "float16"},
		{"主流显卡显式bf16", "bf16", 0, "bfloat16"},
		{"主流显卡默认空值", "", 0, "bfloat16"},
		{"旧架构T4自动降级float16", "bf16", 20, "float16"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script, err := RenderVLLMLauncher(VLLMParams{
				ModelID:       "org/custom-vllm",
				Port:          8000,
				MaxModelLen:   8192,
				SelectedQuant: tc.quant,
			})
			if err != nil {
				t.Fatalf("渲染 vLLM 脚本失败: %v", err)
			}
			// 提取外层 export NEXUS_VLLM_* 与内层从变量初始化到 exec 启动的参数决议逻辑（跳过安装/预检/权重进度）。
			runner := extractVLLMRunnerBody(t, script)
			initIdx := strings.Index(runner, "NEXUS_VLLM_EXTRA_ARGS=")
			initEnd := strings.Index(runner, "__nexus_print_vllm_versions()")
			stageCIdx := strings.Index(runner, "# 阶段 C：")
			stageDIdx := strings.Index(runner, "# 阶段 D：")
			execIdx := strings.Index(runner, "exec python3 -m vllm.entrypoints.openai.api_server")
			if initIdx < 0 || initEnd <= initIdx || stageCIdx < 0 || stageDIdx <= stageCIdx || execIdx < 0 {
				t.Fatalf("未能定位 vllm_launcher.sh 精度决议片段")
			}
			var exports []string
			for _, line := range strings.Split(script, "\n") {
				if strings.HasPrefix(line, "export NEXUS_") {
					exports = append(exports, line)
				}
			}
			execLine := strings.Replace(runner[execIdx:], "exec python3 -m vllm.entrypoints.openai.api_server", "capture_vllm", 1)
			tmpDir := t.TempDir()
			harness := "set -e\n" + strings.Join(exports, "\n") + "\n" +
				`NEXUS_VLLM_TOKENIZER_ARGS=()
NEXUS_VLLM_TRUST_ARGS=""
python3() { cat >/dev/null; return ` + string(rune('0'+tc.gpuProbe/10)) + string(rune('0'+tc.gpuProbe%10)) + `; }
capture_vllm() { printf 'CMD:%s\n' "$*"; }
` + runner[initIdx:initEnd] + "\n" + runner[stageCIdx:stageDIdx] + "\n" + execLine + "\n"
			if tc.gpuProbe == 0 {
				harness = strings.Replace(harness, "return 00;", "return 0;", 1)
			}
			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			out, rErr := cmd.CombinedOutput()
			if rErr != nil {
				t.Fatalf("执行精度决议脚本失败: %v\n%s", rErr, string(out))
			}
			wantFlag := "--dtype " + tc.wantDtype
			if !strings.Contains(string(out), wantFlag) {
				t.Fatalf("场景 %s 期望包含 %q，实际输出:\n%s", tc.name, wantFlag, string(out))
			}
		})
	}
}
