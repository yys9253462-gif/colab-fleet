package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
)

func TestCL64B0703StrictVenvNoSystemSitePackages(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("本测试依赖 POSIX Bash 与软链/权限行为，请在 Linux/WSL 下执行")
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("未找到 bash，跳过测试")
	}
	raw := mustReadAsset("multimodal_launcher.sh")
	startIdx := strings.Index(raw, `_nexus_strict_py="0"`)
	endIdx := strings.Index(raw, `if [ "$_nexus_strict_py" = "1" ] && ! _nexus_venv_ok; then`)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("未在 multimodal_launcher.sh 中定位到隔离环境创建区段")
	}
	snippet := raw[startIdx:endIdx]

	cases := []struct {
		profile           string
		wantSystemSitePkg bool
	}{
		{profile: "chatterbox", wantSystemSitePkg: false},
		{profile: "kokoro", wantSystemSitePkg: false},
		{profile: "acestep15", wantSystemSitePkg: false},
		{profile: "sglang-omni", wantSystemSitePkg: false},
		{profile: "indextts25", wantSystemSitePkg: false},
		{profile: "default", wantSystemSitePkg: true},
	}

	for _, tc := range cases {
		t.Run(tc.profile, func(t *testing.T) {
			tmp := t.TempDir()
			fakeBin := filepath.Join(tmp, "bin")
			if err := os.MkdirAll(fakeBin, 0o700); err != nil {
				t.Fatal(err)
			}
			argsLog := filepath.Join(tmp, "uv_args.log")
			envRoot := filepath.Join(tmp, "venv")

			// 仅提供 python3（刻意不提供 python3.12 / python3.11 / python3.10），复现 B07-03 误退化场景。
			pyStub := "#!/bin/sh\nexit 0\n"
			if err := os.WriteFile(filepath.Join(fakeBin, "python3"), []byte(pyStub), 0o700); err != nil {
				t.Fatal(err)
			}
			uvStub := fmt.Sprintf("#!/bin/sh\nprintf '%%s\\n' \"$*\" >> %q\nmkdir -p %q/bin\nprintf '#!/bin/sh\\nexit 0\\n' > %q/bin/python\nchmod +x %q/bin/python\nexit 0\n",
				argsLog, envRoot, envRoot, envRoot)
			if err := os.WriteFile(filepath.Join(fakeBin, "uv"), []byte(uvStub), 0o700); err != nil {
				t.Fatal(err)
			}

			harness := fmt.Sprintf(`set -euo pipefail
export PATH="%s:/bin:/usr/bin"
NEXUS_MM_ENV_PROFILE=%q
NEXUS_ENV_ROOT=%q
NEXUS_SYS_PY="python3"
_nexus_venv_py_bin=""
_nexus_py_ver_ok() { return 0; }
_nexus_verify_mm_py() { return 0; }
_nexus_has_uv() { return 0; }
_nexus_clean_broken_venv() { rm -rf -- "$NEXUS_ENV_ROOT"; }
command() {
  if [ "${1:-}" = "-v" ]; then
    case "${2:-}" in
      python3.12|python3.11|python3.10) return 1 ;;
      uv|python3) printf '%s/%%s\n' "$2"; return 0 ;;
    esac
  fi
  builtin command "$@"
}
%s
`, fakeBin, tc.profile, envRoot, fakeBin, snippet)

			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Stdin = strings.NewReader(harness)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("执行 venv 选型脚本失败：%v\n输出：\n%s", err, out)
			}
			gotBytes, err := os.ReadFile(argsLog)
			if err != nil {
				t.Fatalf("读取 uv 调用记录失败：%v", err)
			}
			got := string(gotBytes)
			hasSys := strings.Contains(got, "--system-site-packages")
			if hasSys != tc.wantSystemSitePkg {
				t.Fatalf("profile=%s 期望携带 --system-site-packages=%v，实际=%v，uv 参数：%q", tc.profile, tc.wantSystemSitePkg, hasSys, got)
			}
		})
	}
}

func TestCL64B0704UnsetHFTokenBeforeMultimodalExec(t *testing.T) {
	rendered, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:     "image",
		Port:         8012,
		ModelID:      "Qwen/Qwen-Image",
		PipelineKind: "flux",
		HFToken:      "hf_dummy_token_only_for_download",
	})
	if err != nil {
		t.Fatalf("渲染多模态启动脚本失败：%v", err)
	}
	execIdx := strings.Index(rendered, `exec "$NEXUS_MM_PY"`)
	if execIdx < 0 {
		t.Fatalf("渲染产物中缺少 exec \"$NEXUS_MM_PY\" 启动指令")
	}
	windowStart := execIdx - 400
	if windowStart < 0 {
		windowStart = 0
	}
	beforeExec := rendered[windowStart:execIdx]
	const wantUnset = "unset HF_TOKEN HUGGING_FACE_HUB_TOKEN HUGGINGFACE_HUB_TOKEN NEXUS_HF_AUTH"
	if !strings.Contains(beforeExec, wantUnset) {
		t.Fatalf("普通多模态服务 exec 前未剥离 HF 令牌环境变量，窗口内容：\n%s", beforeExec)
	}
}

func TestCL64B0705AudioReposPinnedAndDriftCorrected(t *testing.T) {
	src := mustReadAsset("multimodal_audio_setup.sh")
	pinVars := []string{
		"NEXUS_AUDIO_REF_COSYVOICE",
		"NEXUS_AUDIO_REF_INDEXTTS",
		"NEXUS_AUDIO_REF_ACESTEP",
		"NEXUS_AUDIO_REF_YUE2",
		"NEXUS_AUDIO_REF_SGLANG_OMNI",
	}
	for _, v := range pinVars {
		re := regexp.MustCompile(v + `:-[0-9a-f]{40}\}`)
		if !re.MatchString(src) {
			t.Errorf("音频源码仓环境变量 %s 未设置默认 40 位提交 SHA 锁定", v)
		}
	}

	if runtime.GOOS == "windows" {
		t.Skip("真机 git 漂移切换测试需在 Linux/WSL 下执行")
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("未找到 bash，跳过 git 漂移实测")
	}
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("未找到 git，跳过 git 漂移实测")
	}

	tmp := t.TempDir()
	originWork := filepath.Join(tmp, "origin-work")
	originBare := filepath.Join(tmp, "origin.git")
	targetDir := filepath.Join(tmp, "cloned-repo")
	if err := os.MkdirAll(originWork, 0o700); err != nil {
		t.Fatal(err)
	}
	gitInit := fmt.Sprintf(`set -euo pipefail
git -C %q init -q
git -C %q config user.name test
git -C %q config user.email test@example.invalid
echo v1 > %q/ver.txt
git -C %q add ver.txt
git -C %q commit -q -m "commit-a"
rev_a=$(git -C %q rev-parse HEAD)
echo v2 > %q/ver.txt
git -C %q add ver.txt
git -C %q commit -q -m "commit-b"
rev_b=$(git -C %q rev-parse HEAD)
git clone --bare -q %q %q
git -C %q config uploadpack.allowAnySHA1InWant true
printf '%%s %%s\n' "$rev_a" "$rev_b"
`, originWork, originWork, originWork, originWork, originWork, originWork, originWork,
		originWork, originWork, originWork, originWork, originWork, originBare, originBare)
	out, err := exec.Command(bashBin, "--noprofile", "--norc", "-c", gitInit).CombinedOutput()
	if err != nil {
		t.Fatalf("准备测试 git 仓失败：%v\n%s", err, out)
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 {
		t.Fatalf("解析测试提交哈希失败：%q", string(out))
	}
	revA, revB := fields[0], fields[1]

	// 截取 _nexus_clone_repo_safe 及其辅助函数。
	endFn := strings.Index(src, "\n_nexus_audio_pip_install()")
	if endFn < 0 {
		t.Fatalf("未找到 _nexus_audio_pip_install 定义边界")
	}
	fnSnippet := src[:endFn]
	harness := fmt.Sprintf(`set -euo pipefail
%s
_nexus_clone_repo_safe %q %q 0 "" %q
got1=$(git -C %q rev-parse HEAD)
[ "$got1" = %q ] || { echo "首次拉取未锁定 revA: $got1"; exit 11; }
# 不带 pin_ref 重入时保留当前 HEAD。
_nexus_clone_repo_safe %q %q 0 "" ""
got2=$(git -C %q rev-parse HEAD)
[ "$got2" = %q ] || { echo "空 pin_ref 意外变更 HEAD: $got2"; exit 12; }
# 传入新锁定修订 revB 时必须原子切换而非静默跳过。
_nexus_clone_repo_safe %q %q 0 "" %q
got3=$(git -C %q rev-parse HEAD)
[ "$got3" = %q ] || { echo "版本漂移未切换至 revB: $got3"; exit 13; }
echo "DRIFT_OK:$got3"
`, fnSnippet, originBare, targetDir, revA, targetDir, revA,
		originBare, targetDir, targetDir, revA,
		originBare, targetDir, revB, targetDir, revB)

	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Stdin = strings.NewReader(harness)
	runOut, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("_nexus_clone_repo_safe 版本漂移实测失败：%v\n输出：\n%s", err, runOut)
	}
	if !strings.Contains(string(runOut), "DRIFT_OK:"+revB) {
		t.Fatalf("缺少漂移切换成功标记，输出：\n%s", runOut)
	}
}

func TestCL64B0706NightlyVLLMExtrasProtectedFromDowngrade(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("本测试需在 Linux/WSL 下执行 Bash 与 Python")
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("未找到 bash，跳过测试")
	}
	raw := mustReadAsset("vllm_launcher.sh")
	startIdx := strings.Index(raw, `NEXUS_EXTRA_CANDS=""`)
	endIdx := strings.Index(raw, `if [ "$NEXUS_REQUIRE_BNB" = "1" ]; then`)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("未在 vllm_launcher.sh 中定位到额外依赖补装段")
	}
	snippet := strings.ReplaceAll(raw[startIdx:endIdx], "{{INSTALL_PKGS}}", `vllm[audio]`)

	runCase := func(t *testing.T, vllmVer string, nightlyDone string) (uvArgs string, constraintContent string) {
		t.Helper()
		tmp := t.TempDir()
		logFile := filepath.Join(tmp, "uv.log")
		cCopy := filepath.Join(tmp, "constraint_seen.txt")
		harness := fmt.Sprintf(`set -euo pipefail
export NEXUS_RUN_DIR=%q
NEXUS_NIGHTLY_DONE=%q
__nexus_run_uv_pip() {
  printf '%%s\n' "$*" > %q
  prev=""
  for a in "$@"; do
    if [ "$prev" = "-c" ] && [ -f "$a" ]; then cp "$a" %q; fi
    prev="$a"
  done
  return 0
}
python3() {
  if [ "${1:-}" = "-c" ] && printf '%%s' "${2:-}" | grep -q 'm.version("vllm")'; then
    printf '%%s\n' %q
    return 0
  fi
  command python3 "$@"
}
%s
`, tmp, nightlyDone, logFile, cCopy, vllmVer, snippet)

		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Stdin = strings.NewReader(harness)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("执行 vLLM 额外依赖段失败：%v\n输出：\n%s", err, out)
		}
		b, err := os.ReadFile(logFile)
		if err != nil {
			t.Fatalf("未捕获 __nexus_run_uv_pip 调用：%v\n输出：\n%s", err, out)
		}
		cb, _ := os.ReadFile(cCopy)
		return string(b), string(cb)
	}

	t.Run("夜间版补装vllm扩展带约束与夜间索引", func(t *testing.T) {
		args, cfile := runCase(t, "0.36.0.dev123", "1")
		if !strings.Contains(args, "--prerelease=allow") || !strings.Contains(args, "https://wheels.vllm.ai/nightly") {
			t.Fatalf("夜间版补装 vllm[audio] 缺少 --prerelease=allow 或夜间索引：%q", args)
		}
		if strings.TrimSpace(cfile) != "vllm==0.36.0.dev123" {
			t.Fatalf("夜间版约束文件内容不符：得到 %q，期望 %q", strings.TrimSpace(cfile), "vllm==0.36.0.dev123")
		}
	})

	t.Run("正式版补装vllm扩展走常规通道", func(t *testing.T) {
		args, cfile := runCase(t, "0.19.0", "0")
		if strings.Contains(args, "https://wheels.vllm.ai/nightly") {
			t.Fatalf("正式版不应误带夜间索引：%q", args)
		}
		if strings.TrimSpace(cfile) != "" {
			t.Fatalf("正式版不应生成夜间约束文件：%q", cfile)
		}
	})
}

func TestCL64B0707AudioPipCudaExtraIndexAndResetCleanup(t *testing.T) {
	if !strings.Contains(mustReadAsset("multimodal_launcher.sh"), "$_NEXUS_AUDIO_TMP_FILES") {
		t.Fatalf("multimodal_launcher.sh 退出清理钩子未回收 $_NEXUS_AUDIO_TMP_FILES")
	}
	resetSrc := mustReadAsset("node_reset.sh")
	for _, pat := range []string{".audio_c.*", ".sgl_ov.*", ".vllm_c.*"} {
		if !strings.Contains(resetSrc, pat) {
			t.Errorf("node_reset.sh 未清理残留约束临时文件模式 %s", pat)
		}
	}

	if runtime.GOOS == "windows" {
		t.Skip("POSIX Bash 实测需在 Linux/WSL 下执行")
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("未找到 bash，跳过测试")
	}
	src := mustReadAsset("multimodal_audio_setup.sh")
	startFn := strings.Index(src, "_nexus_audio_pip_install()")
	endFn := strings.Index(src, "\n_NEXUS_REPOS_BASE=")
	if startFn < 0 || endFn <= startFn {
		t.Fatalf("未找到 _nexus_audio_pip_install 函数体")
	}
	fnBody := src[startFn:endFn]
	tmp := t.TempDir()
	uvLog := filepath.Join(tmp, "uv_pip.log")
	harness := fmt.Sprintf(`set -euo pipefail
export NEXUS_RUN_DIR=%q
NEXUS_MM_PY="fake-py"
NEXUS_USE_ISOLATED_VENV="1"
NEXUS_USE_SYS_SITE_PKGS="0"
_NEXUS_AUDIO_TMP_FILES=""
_nexus_audio_torch_snapshot() { echo "1|2.6.0+cu128|12.8"; }
_nexus_uv_pip_install() {
  printf '%%s\n' "$*" > %q
  return 0
}
fake-py() {
  printf 'torch==2.6.0+cu128\n' > "${2:-/dev/null}"
  return 0
}
%s
_nexus_audio_pip_install soundfile
`, tmp, uvLog, fnBody)

	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Stdin = strings.NewReader(harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("执行 _nexus_audio_pip_install 失败：%v\n输出：\n%s", err, out)
	}
	got, err := os.ReadFile(uvLog)
	if err != nil {
		t.Fatalf("未捕获 _nexus_uv_pip_install 参数：%v", err)
	}
	if !strings.Contains(string(got), "--extra-index-url https://download.pytorch.org/whl/cu128") {
		t.Fatalf("_nexus_audio_pip_install 未透传 CUDA 轮子额外索引，参数：%q", string(got))
	}
}

func TestCL64B0708HealthProbeFallbackWhenProcFdFails(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("本测试需在 Linux/WSL 下执行 Bash")
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("未找到 bash，跳过测试")
	}
	src := mustReadAsset("health_probe.sh")
	startIdx := strings.Index(src, "_nexus_run_model_probe()")
	endIdx := strings.Index(src, `echo "__NEXUS_ALIVE__:${PROC_ALIVE}"`)
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("未在 health_probe.sh 中定位到模型探测与降级段落")
	}
	snippet := src[startIdx:endIdx]
	snippet = strings.ReplaceAll(snippet, "{{SPEED_ENGINE}}", "vllm")
	snippet = strings.ReplaceAll(snippet, "{{SPEED_MODEL}}", "")
	snippet = strings.ReplaceAll(snippet, "{{MODEL_SPEED_PROBE_PY}}", "pass")

	harness := fmt.Sprintf(`set -euo pipefail
PORT=8000
HTTP_CODE="200"
RESP_BODY='{"data":[{"id":"Qwen/Qwen4-35B"}]}'
python3() {
  cat >/dev/null
  # 模拟受限容器读取 /proc/self/fd/7 失败并静默退出 0 的真实场景。
  if [ "${NEXUS_RESP_FILE:-}" = "/proc/self/fd/7" ]; then
    return 0
  fi
  if [ -f "${NEXUS_RESP_FILE:-}" ] && grep -q 'Qwen/Qwen4-35B' "$NEXUS_RESP_FILE"; then
    echo "__NEXUS_SERVED_MODELS__:Qwen/Qwen4-35B"
    return 0
  fi
  return 1
}
%s
`, snippet)

	cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
	cmd.Stdin = strings.NewReader(harness)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("执行 health_probe 降级段落失败：%v\n输出：\n%s", err, out)
	}
	if !strings.Contains(string(out), "__NEXUS_SERVED_MODELS__:Qwen/Qwen4-35B") {
		t.Fatalf("/proc/self/fd/3 静默失败后未自动回退 mktemp 解析模型列表，输出：\n%s", out)
	}
}

func TestCL64B0709DeduplicatedAudioValidationAndCleanGGUFInstaller(t *testing.T) {
	py := requirePythonForTest(t)
	srv := mustReadAsset("multimodal_server.py")
	if c := strings.Count(srv, "该模型不支持克隆音色"); c != 1 {
		t.Fatalf("multimodal_server.py 音频克隆校验逻辑应仅保留一处单一真相源，实际出现 %d 次", c)
	}
	checkAST := `
import ast, sys
tree = ast.parse(sys.stdin.read())
defs = {n.name: n for n in tree.body if isinstance(n, ast.FunctionDef)}
assert "_validate_audio_request" in defs, "缺少 _validate_audio_request"
for fn_name in ("_run_audio_forward_locked", "_run_audio_forward_inner"):
    fn = defs[fn_name]
    calls = [n.func.id for n in ast.walk(fn) if isinstance(n, ast.Call) and isinstance(n.func, ast.Name)]
    assert "_validate_audio_request" in calls, f"{fn_name} 未复用 _validate_audio_request"
print("AST_DEDUP_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", checkAST)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	cmd.Stdin = strings.NewReader(srv)
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "AST_DEDUP_OK") {
		t.Fatalf("multimodal_server.py 校验去重 AST 验证失败：%v\n%s", err, out)
	}

	gguf := mustReadAsset("gguf_installer.py")
	if strings.Contains(gguf, "install_root = base_root\n    base_root = install_root") ||
		strings.Contains(gguf, "base_root = install_root") {
		t.Fatalf("gguf_installer.py 仍存在冗余自我赋值 base_root = install_root")
	}
}

func TestCL64LiveBug08MossTTSProcessorRevisionFallback(t *testing.T) {
	py := requirePythonForTest(t)
	tmp := t.TempDir()
	modelDir := filepath.Join(tmp, "moss-tts")
	if err := os.MkdirAll(modelDir, 0o700); err != nil {
		t.Fatal(err)
	}
	procCfg := `{"processor_class":"MossTTSDelayProcessor","auto_map":{"AutoProcessor":"processing_moss_tts.MossTTSDelayProcessor"}}`
	if err := os.WriteFile(filepath.Join(modelDir, "processor_config.json"), []byte(procCfg), 0o600); err != nil {
		t.Fatal(err)
	}

	driver := `
import ast, json, sys, types
from pathlib import Path
from typing import Any

src = sys.stdin.read()
tree = ast.parse(src)
fn = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == "_load_moss_tts_processor")
scope = {"Any": Any, "Path": Path, "json": json}
exec(compile(ast.Module(body=[fn], type_ignores=[]), "multimodal_audio_flagships.py", "exec"), scope)
loader = scope["_load_moss_tts_processor"]
model_dir = sys.argv[1]

class FakeProcOK:
    def __init__(self, tokenizer=None, audio_tokenizer=None, model_config=None, **kwargs):
        if kwargs:
            raise TypeError(f"Unexpected keyword argument {next(iter(kwargs))}.")
        self.tokenizer = tokenizer
        self.audio_tokenizer = audio_tokenizer
        self.model_config = model_config

    @classmethod
    def from_pretrained(cls, path, *args, **kwargs):
        kwargs.pop("trust_remote_code", True)
        kwargs.pop("_from_auto", None)
        return cls(tokenizer="tok", audio_tokenizer="codec", model_config="cfg", **kwargs)

class FakeAutoProcessor:
    @classmethod
    def from_pretrained(cls, path, *args, **kwargs):
        # 复现 transformers 5.x 向自定义 processor_class.from_pretrained 注入 revision=None 导致崩溃。
        return FakeProcOK.from_pretrained(path, *args, revision=None, **kwargs)

class FakeAutoConfig:
    @classmethod
    def from_pretrained(cls, path, **kwargs): return f"cfg:{path}"

class FakeAutoTokenizer:
    @classmethod
    def from_pretrained(cls, path, **kwargs): return f"tok:{path}"

class FakeAutoModel:
    @classmethod
    def from_pretrained(cls, path, **kwargs): return f"codec:{path}"

tf_mod = types.ModuleType("transformers")
tf_mod.AutoProcessor = FakeAutoProcessor
tf_mod.AutoConfig = FakeAutoConfig
tf_mod.AutoTokenizer = FakeAutoTokenizer
tf_mod.AutoModel = FakeAutoModel

dyn_mod = types.ModuleType("transformers.dynamic_module_utils")
state = {"cls": FakeProcOK}
def get_cls(ref, path):
    assert ref == "processing_moss_tts.MossTTSDelayProcessor" and path == model_dir
    return state["cls"]
dyn_mod.get_class_from_dynamic_module = get_cls
sys.modules["transformers"] = tf_mod
sys.modules["transformers.dynamic_module_utils"] = dyn_mod

# 场景 1：trust_remote_code=True 时绕过 AutoProcessor 注入的 revision=None 成功加载。
p1 = loader(model_dir, True)
assert isinstance(p1, FakeProcOK) and p1.tokenizer == "tok" and p1.audio_tokenizer == "codec"

# 场景 2：即使 proc_cls.from_pretrained 内部也抛 Unexpected keyword，也能降级手动装配。
class FakeProcManual(FakeProcOK):
    @classmethod
    def from_pretrained(cls, path, *args, **kwargs):
        raise TypeError("Unexpected keyword argument revision.")
state["cls"] = FakeProcManual
p2 = loader(model_dir, True)
assert isinstance(p2, FakeProcManual) and p2.audio_tokenizer == "codec:OpenMOSS-Team/MOSS-Audio-Tokenizer"

# 场景 3：trust_remote_code=False 时绝不私自调用 dynamic_module，必须透传原始异常。
try:
    loader(model_dir, False)
except TypeError as exc:
    assert "revision" in str(exc)
else:
    raise AssertionError("trust_remote_code=False 却绕过了安全限制")
print("LIVE_BUG_08_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver, modelDir)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	cmd.Stdin = strings.NewReader(mustReadAsset("multimodal_audio_flagships.py"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "LIVE_BUG_08_OK") {
		t.Fatalf("LIVE-BUG-08 MOSS-TTS 处理器 revision 兼容测试失败：%v\n%s", err, out)
	}
}

func TestCL64HeliosAutoencoderKLWanFloat32VAE(t *testing.T) {
	src := mustReadAsset("multimodal_pipelines.py")
	idx := strings.Index(src, `HeliosPyramidPipeline`)
	if idx < 0 {
		t.Fatalf("multimodal_pipelines.py 缺少 HeliosPyramidPipeline 分支")
	}
	block := src[idx : idx+550]
	if !strings.Contains(block, `getattr(_diffusers_mod, "AutoencoderKLWan", None)`) {
		t.Fatalf("Helios float32 VAE 预加载未优先使用 AutoencoderKLWan：\n%s", block)
	}
	if strings.Contains(block, "trust_remote_code=") {
		t.Fatalf("Helios float32 VAE 预加载不应向标准 VAE 传递引发误判的 trust_remote_code：\n%s", block)
	}
}

func TestCL64LiveBug09ChromaSpieceTokenizerRecovery(t *testing.T) {
	ext := mustReadAsset("multimodal_ext_setup.sh")
	if !strings.Contains(ext, "google.protobuf") || !strings.Contains(ext, "sentencepiece") {
		t.Fatalf("multimodal_ext_setup.sh 未对 image/video 环境核验并补装 sentencepiece 与 protobuf")
	}

	py := requirePythonForTest(t)
	tmp := t.TempDir()
	modelDir := filepath.Join(tmp, "Chroma1-HD")
	tokDir := filepath.Join(modelDir, "tokenizer")
	if err := os.MkdirAll(tokDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modelDir, "model_index.json"),
		[]byte(`{"_class_name":"ChromaPipeline","tokenizer":["transformers","T5Tokenizer"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokDir, "spiece.model"), []byte("\n\x0e\n\x05<pad>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tokDir, "tokenizer_config.json"),
		[]byte(`{"tokenizer_class":"T5Tokenizer","extra_ids":3,"model_max_length":512,"eos_token":"</s>","unk_token":"<unk>","pad_token":"<pad>"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	driver := `
import ast, json, os, sys, types
from pathlib import Path
from typing import Any, Dict, Optional

src = sys.stdin.read()
tree = ast.parse(src)
wanted = {"_build_spiece_tokenizer_from_dir", "_collect_spiece_tokenizer_overrides", "_load_diffusers_with_spiece_recovery"}
fns = [n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name in wanted]
calls = []
def fake_load(pipe_cls, model_dir, load_opts, extra_kw):
    calls.append(dict(extra_kw))
    if "tokenizer" not in extra_kw:
        raise ValueError(f"Error parsing line b'\\x0e' in {model_dir}/tokenizer/spiece.model")
    return {"loaded_tokenizer": extra_kw["tokenizer"]}

class FakeT5Tokenizer:
    def __init__(self, vocab=None, extra_ids=100, **kwargs):
        self.vocab = vocab
        self.extra_ids = extra_ids
        self.kwargs = kwargs
    @classmethod
    def from_pretrained(cls, path, **kwargs):
        raise ValueError(f"Error parsing line b'\\x0e' in {path}/spiece.model")

class FakeSPP:
    def load(self, path): self.path = path
    def get_piece_size(self): return 3
    def id_to_piece(self, i): return ["<pad>", "</s>", "<unk>"][i]
    def get_score(self, i): return float(-i)

tf_mod = types.ModuleType("transformers")
tf_mod.T5Tokenizer = FakeT5Tokenizer
spm_mod = types.ModuleType("sentencepiece")
spm_mod.SentencePieceProcessor = FakeSPP
sys.modules["transformers"] = tf_mod
sys.modules["sentencepiece"] = spm_mod

scope = {"Any": Any, "Dict": Dict, "Optional": Optional, "Path": Path, "json": json, "os": os, "_load_diffusers_pipeline_with_fallback": fake_load}
exec(compile(ast.Module(body=fns, type_ignores=[]), "multimodal_image_flagships.py", "exec"), scope)
res = scope["_load_diffusers_with_spiece_recovery"](object, sys.argv[1], {}, {})
tok = res["loaded_tokenizer"]
assert isinstance(tok, FakeT5Tokenizer), "未构建原生 T5Tokenizer 实例"
assert len(calls) == 2 and "tokenizer" in calls[1], f"重试次数异常：{calls}"
assert len(tok.vocab) == 6 and tok.extra_ids == 3, f"词表与 extra_ids 构建不符：{tok.vocab}"
print("LIVE_BUG_09_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver, modelDir)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	cmd.Stdin = strings.NewReader(mustReadAsset("multimodal_image_flagships.py"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "LIVE_BUG_09_OK") {
		t.Fatalf("LIVE-BUG-09 Chroma1-HD spiece.model 自愈测试失败：%v\n%s", err, out)
	}
}

func TestCL64LiveBug10VLLM036BitsAndBytesAutoFallback(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("本测试需在 Linux/WSL 下执行 Bash")
	}
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("未找到 bash，跳过测试")
	}
	raw := mustReadAsset("vllm_launcher.sh")
	startIdx := strings.Index(raw, `if [ "$NEXUS_GPU_SM_RC" -eq 20 ]; then`)
	endIdx := strings.Index(raw, `{{VLLM_FA_PROBE}}`)
	if endIdx < 0 {
		endIdx = strings.Index(raw, `# 阶段 D：`)
	}
	if startIdx < 0 || endIdx <= startIdx {
		t.Fatalf("未在 vllm_launcher.sh 中定位到阶段 C 量化自愈区段")
	}
	snippet := raw[startIdx:endIdx]

	runCase := func(t *testing.T, smRC int, hasBNB bool) (string, int) {
		t.Helper()
		pyExit := "1"
		if hasBNB {
			pyExit = "0"
		}
		harness := fmt.Sprintf(`set -euo pipefail
NEXUS_GPU_SM_RC=%d
NEXUS_VLLM_SELECTED_QUANT="bitsandbytes"
NEXUS_VLLM_QUANT_FLAGS="--quantization bitsandbytes --load-format bitsandbytes"
NEXUS_REQUIRE_BNB="1"
NEXUS_VLLM_DTYPE="bfloat16"
python3() { return %s; }
%s
echo "FLAGS=${NEXUS_VLLM_QUANT_FLAGS}|QUANT=${NEXUS_VLLM_SELECTED_QUANT}|BNB=${NEXUS_REQUIRE_BNB}"
`, smRC, pyExit, snippet)
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Stdin = strings.NewReader(harness)
		out, runErr := cmd.CombinedOutput()
		rc := 0
		if runErr != nil {
			if ee, ok := runErr.(*exec.ExitError); ok {
				rc = ee.ExitCode()
			} else {
				t.Fatalf("执行失败：%v", runErr)
			}
		}
		return string(out), rc
	}

	t.Run("vLLM0.36移除bnb且sm>=8.0自动切换fp8", func(t *testing.T) {
		out, rc := runCase(t, 0, false)
		if rc != 0 || !strings.Contains(out, "FLAGS=--quantization fp8|QUANT=fp8|BNB=0") {
			t.Fatalf("期望自动切换 --quantization fp8，实际 rc=%d out=%s", rc, out)
		}
	})
	t.Run("vLLM0.36移除bnb且旧卡T4明确阻断退出21", func(t *testing.T) {
		out, rc := runCase(t, 20, false)
		if rc != 21 || !strings.Contains(out, "已移除 bitsandbytes") {
			t.Fatalf("期望 T4 退出码 21 并给出中文指引，实际 rc=%d out=%s", rc, out)
		}
	})
	t.Run("旧版vLLM仍支持bnb时保持原样", func(t *testing.T) {
		out, rc := runCase(t, 0, true)
		if rc != 0 || !strings.Contains(out, "FLAGS=--quantization bitsandbytes --load-format bitsandbytes|QUANT=bitsandbytes|BNB=1") {
			t.Fatalf("旧版 vLLM 不应被误改，实际 rc=%d out=%s", rc, out)
		}
	})
}

func TestCL64LiveBug11GGUFAndMMRetry429DisableXetAndDiskReclaim(t *testing.T) {
	// 1. gguf_resolver.py 命中 429 Too Many Requests / CAS Client Error 时立刻置 HF_HUB_DISABLE_XET=1 并退避重试成功。
	py := requirePythonForTest(t)
	driver := `
import ast, glob, os, sys, types
src = sys.stdin.read()
tree = ast.parse(src)
fn = next(n for n in tree.body if isinstance(n, ast.FunctionDef) and n.name == "_download_gguf_with_retry")
scope = {"glob": glob, "os": os, "time": __import__("time")}
exec(compile(ast.Module(body=[fn], type_ignores=[]), "gguf_resolver.py", "exec"), scope)
dl = scope["_download_gguf_with_retry"]

# 构造已导入的 huggingface_hub.constants / file_download / utils._runtime 模拟真实缓存模块常量（LIVE-BUG-16）
hf_const = types.ModuleType("huggingface_hub.constants")
hf_const.HF_HUB_DISABLE_XET = False
hf_const.HF_XET_HIGH_PERFORMANCE = True
hf_const.HF_HUB_ENABLE_HF_TRANSFER = True
hf_rt = types.ModuleType("huggingface_hub.utils._runtime")
cache_cleared = {"n": 0}
def _is_xet(): return not hf_const.HF_HUB_DISABLE_XET
_is_xet.cache_clear = lambda: cache_cleared.__setitem__("n", cache_cleared["n"] + 1)
hf_rt.is_xet_available = _is_xet
hf_fd = types.ModuleType("huggingface_hub.file_download")
hf_fd.HF_HUB_DISABLE_XET = False
hf_fd.HF_HUB_ENABLE_HF_TRANSFER = True
hf_pkg = types.ModuleType("huggingface_hub")
hf_pkg.constants = hf_const
sys.modules["huggingface_hub"] = hf_pkg
sys.modules["huggingface_hub.constants"] = hf_const
sys.modules["huggingface_hub.utils._runtime"] = hf_rt
sys.modules["huggingface_hub.file_download"] = hf_fd

os.environ.pop("HF_TOKEN", None)
os.environ.pop("HUGGING_FACE_HUB_TOKEN", None)
os.environ["HF_XET_HIGH_PERFORMANCE"] = "1"
os.environ.pop("HF_HUB_DISABLE_XET", None)
os.environ["HF_HUB_ENABLE_HF_TRANSFER"] = "1"

attempts = []
paths_used = []
sleeps = []
def fake_dl(**kw):
    attempts.append((dict(kw), os.environ.get("HF_HUB_DISABLE_XET"), os.environ.get("HF_XET_HIGH_PERFORMANCE"), os.environ.get("HF_HUB_ENABLE_HF_TRANSFER")))
    if hf_rt.is_xet_available() or not hf_fd.HF_HUB_DISABLE_XET:
        paths_used.append("xet_get")
        raise RuntimeError("Task error: File reconstruction error: CAS Client Error: HTTP status client error (429 Too Many Requests)")
    paths_used.append("http_get")

dl(fake_dl, "org/model-gguf", ["m-Q4_K_M.gguf"], "/tmp/t", sleep_fn=lambda s: sleeps.append(s))
assert len(attempts) == 2, f"期望重试成功共 2 轮，实际 {len(attempts)}"
assert paths_used == ["xet_get", "http_get"], f"第 2 轮严禁再走 xet_get，实际路径：{paths_used}"
assert hf_const.HF_HUB_DISABLE_XET is True and hf_const.HF_XET_HIGH_PERFORMANCE is False and hf_const.HF_HUB_ENABLE_HF_TRANSFER is False
assert hf_fd.HF_HUB_DISABLE_XET is True and hf_fd.HF_HUB_ENABLE_HF_TRANSFER is False and cache_cleared["n"] >= 1
assert attempts[0][0]["max_workers"] == 4, f"匿名首轮并发应为 4，实际 {attempts[0][0]['max_workers']}"
assert attempts[1][1] == "1", f"命中 429 后第 2 轮必须置 HF_HUB_DISABLE_XET=1，实际 {attempts[1][1]}"
assert attempts[1][2] == "0" and attempts[1][3] == "0", f"命中 429 后应关闭 XET 高性能与 hf_transfer：{attempts[1]}"
assert attempts[1][0]["max_workers"] == 2 and sleeps == [3], f"退避与并发不符：{attempts[1]} {sleeps}"
print("LIVE_BUG_11_GGUF_OK")
`
	cmd := exec.Command(py, "-I", "-X", "utf8", "-c", driver)
	cmd.Env = append(os.Environ(), "PYTHONUTF8=1")
	cmd.Stdin = strings.NewReader(mustReadAsset("gguf_resolver.py"))
	out, err := cmd.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "LIVE_BUG_11_GGUF_OK") {
		t.Fatalf("LIVE-BUG-11 GGUF 429/Xet 自动降级重试失败：%v\n%s", err, out)
	}

	// 2. mm_downloader.py 命中 429/xet 首轮即禁用 Xet 且同步覆写已导入的 huggingface_hub.constants / file_download 模块常量（LIVE-BUG-16）；disk_reclaim.sh 覆盖 HF_HUB_CACHE 分区、远端仓库体积校准与 HF_XET_CACHE；health_probe.sh 捕获 429/CAS Client Error。
	mmSrc := mustReadAsset("mm_downloader.py")
	for _, want := range []string{
		"cas client error",
		`if is_xet_or_429 or dl_try == 1:`,
		`huggingface_hub.constants`,
		`huggingface_hub.file_download`,
		`setattr(_m, "HF_HUB_DISABLE_XET", True)`,
		`setattr(_m, "HF_XET_HIGH_PERFORMANCE", False)`,
	} {
		if !strings.Contains(mmSrc, want) {
			t.Errorf("mm_downloader.py 缺少 LIVE-BUG-11/16 运行期 Xet 禁用覆写项 %q", want)
		}
	}
	drSrc := mustReadAsset("disk_reclaim.sh")
	for _, want := range []string{"_existing_ancestor(hf_hub)", "remote_bytes", "HF_XET_CACHE", `hf_hub.parent / "xet"`} {
		if !strings.Contains(drSrc, want) {
			t.Errorf("disk_reclaim.sh 缺少关键磁盘回收增强项 %q", want)
		}
	}
	hpSrc := mustReadAsset("health_probe.sh")
	if !strings.Contains(hpSrc, "429 Too Many Requests") || !strings.Contains(hpSrc, "CAS Client Error") {
		t.Errorf("health_probe.sh ERR_HITS 未覆盖 429 Too Many Requests 与 CAS Client Error")
	}
}

func TestCL64LiveBug11HFXetOrderAfterHFEnv(t *testing.T) {
	// 1. 静态顺序断言：原始三份启动模板中 HF_XET_HIGH_PERFORMANCE 均不得出现在 {{HF_ENV}} 之前，且多模态脚本不再硬编码覆盖为 "1"。
	allAssets, err := AllAssets()
	if err != nil {
		t.Fatalf("读取内嵌资产失败：%v", err)
	}
	for _, asset := range []string{"vllm_launcher.sh", "llama_launcher.sh", "multimodal_launcher.sh"} {
		raw := string(allAssets[asset])
		hfEnvIdx := strings.Index(raw, "{{HF_ENV}}")
		xetIdx := strings.Index(raw, "HF_XET_HIGH_PERFORMANCE")
		if hfEnvIdx < 0 || xetIdx < 0 {
			t.Fatalf("%s 缺少 {{HF_ENV}} 或 HF_XET_HIGH_PERFORMANCE（hfEnv=%d xet=%d）", asset, hfEnvIdx, xetIdx)
		}
		if xetIdx < hfEnvIdx {
			t.Errorf("%s 中 HF_XET_HIGH_PERFORMANCE(idx=%d) 出现在 {{HF_ENV}}(idx=%d) 之前，会锁死面板注入令牌后的高性能开关", asset, xetIdx, hfEnvIdx)
		}
		if strings.Contains(raw, `export HF_XET_HIGH_PERFORMANCE="1"`) {
			t.Errorf("%s 仍残留硬编码 export HF_XET_HIGH_PERFORMANCE=\"1\"，会覆盖匿名场景的降级设置", asset)
		}
	}

	// 2. 渲染 + Bash 真跑断言：分别以「有官方令牌」「无令牌（匿名）」「宿主机残留旧令牌但面板匿名」渲染三份脚本并真跑 {{HF_ENV}} 至 {{RUN_DIR}} 前初始化段。
	type renderCase struct {
		name   string
		render func(tok string) (string, error)
	}
	cases := []renderCase{
		{
			name: "vllm",
			render: func(tok string) (string, error) {
				return RenderVLLMLauncher(VLLMParams{ModelID: "Qwen/Qwen3-8B", Port: 8000, HFToken: tok})
			},
		},
		{
			name: "llama",
			render: func(tok string) (string, error) {
				return RenderLlamaLauncher(LlamaParams{ModelID: "unsloth/Qwen3-8B-GGUF", Port: 8001, HFToken: tok})
			},
		},
		{
			name: "multimodal",
			render: func(tok string) (string, error) {
				return RenderMultimodalLauncher(MultimodalParams{Modality: "image", ModelID: "black-forest-labs/FLUX.1-dev", Port: 8188, HFToken: tok})
			},
		},
	}

	const fakeToken = "FAKE-HF-TOKEN-0000-TEST-ONLY"
	bashPath, bashErr := exec.LookPath("bash")
	for _, rc := range cases {
		for _, tc := range []struct {
			label    string
			token    string
			extraEnv []string
			wantXet  string
		}{
			{label: "有令牌开启高性能", token: fakeToken, wantXet: "1"},
			{label: "无令牌默认关闭防429", token: "", wantXet: "0"},
			{label: "宿主机残留令牌被hf_env清空后仍关闭防429", token: "", extraEnv: []string{"HF_TOKEN=STALE-HOST-TOKEN-TEST-ONLY"}, wantXet: "0"},
		} {
			script, err := rc.render(tc.token)
			if err != nil {
				t.Fatalf("%s(%s) 渲染失败：%v", rc.name, tc.label, err)
			}
			// 截取至首个 HF_XET_HIGH_PERFORMANCE 赋值行末尾（恰好位于 {{HF_ENV}} 之后、{{RUN_DIR}} 之前）。
			xetPos := strings.Index(script, "HF_XET_HIGH_PERFORMANCE")
			if xetPos <= 0 {
				t.Fatalf("%s(%s) 渲染脚本未找到 HF_XET_HIGH_PERFORMANCE", rc.name, tc.label)
			}
			lineEnd := strings.IndexByte(script[xetPos:], '\n')
			if lineEnd < 0 {
				lineEnd = len(script) - xetPos
			}
			prefix := script[:xetPos+lineEnd]
			// 核验 hf_env 的 `unset NEXUS_HF_TOKEN` 在 `HF_XET_HIGH_PERFORMANCE` 之前。
			unsetIdx := strings.Index(prefix, "unset NEXUS_HF_TOKEN")
			if unsetIdx < 0 || xetPos < unsetIdx {
				t.Fatalf("%s(%s) 渲染后 HF_XET_HIGH_PERFORMANCE(idx=%d) 未位于 hf_env 结尾(idx=%d)之后", rc.name, tc.label, xetPos, unsetIdx)
			}
			if runtime.GOOS != "windows" && bashErr == nil {
				// 额外模拟一段紧接在 runner 内部再次执行同类默认值逻辑的情形，验证不会翻车。
				probe := prefix + "\n" +
					`if [ -n "${HF_TOKEN:-}${HUGGING_FACE_HUB_TOKEN:-}" ]; then export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-1}"; else export HF_XET_HIGH_PERFORMANCE="${HF_XET_HIGH_PERFORMANCE:-0}"; fi` + "\n" +
					`printf 'XET=%s AUTH=%s\n' "${HF_XET_HIGH_PERFORMANCE:-}" "${NEXUS_HF_AUTH:-}"` + "\n"
				cmd := exec.Command(bashPath, "-c", probe)
				// 清空宿主机可能预置的 HF_TOKEN 与 HF_XET_HIGH_PERFORMANCE，模拟纯靠面板注入的场景。
				cmd.Env = append([]string{"PATH=/usr/local/bin:/usr/bin:/bin", "HOME=/tmp"}, tc.extraEnv...)
				out, runErr := cmd.CombinedOutput()
				if runErr != nil {
					t.Fatalf("%s(%s) bash 实跑失败：%v\n%s", rc.name, tc.label, runErr, out)
				}
				wantAuth := "0"
				if tc.token != "" {
					wantAuth = "1"
				}
				wantLine := "XET=" + tc.wantXet + " AUTH=" + wantAuth
				if !strings.Contains(string(out), wantLine) {
					t.Fatalf("%s(%s) 期望输出 %q，实际：%q", rc.name, tc.label, wantLine, string(out))
				}
			}
		}
	}
}
