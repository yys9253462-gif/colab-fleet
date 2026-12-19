package runtimes

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestS64AllShellEmbeddedPythonASTCompile(t *testing.T) {
	py := requirePythonForTest(t)
	assetsDir := filepath.Join("assets")
	entries, err := os.ReadDir(assetsDir)
	if err != nil {
		t.Fatalf("读取 assets 目录失败: %v", err)
	}
	var shPaths []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sh") {
			shPaths = append(shPaths, filepath.Join(assetsDir, e.Name()))
		}
	}
	if len(shPaths) == 0 {
		t.Fatal("未找到任何内嵌 Shell 脚本资产")
	}

	checker := `
import ast, re, sys
from pathlib import Path

bad = []
checked = 0
for raw_path in sys.argv[1:]:
    p = Path(raw_path)
    txt = p.read_text(encoding="utf-8")
    # 1. Bash 单引号 -c '...'：单引号内不反转义，原样传给 Python，任何 \" 都会直接 SyntaxError
    for m in re.finditer(r"(?<!\w)-c\s+'([^']+)'", txt):
        code = m.group(1)
        line = txt.count("\n", 0, m.start()) + 1
        prefix = txt[max(0, m.start() - 100):m.start()]
        if re.search(r"\b(?:stat|bash|sh|zsh|dash|su|sudo|curl|grep|sed)\b[^;\n|&]*$", prefix) and not re.search(r"(?:python|PY|py\b)", prefix):
            continue
        test_code = re.sub(r"\{\{[A-Z0-9_]+\}\}", "os", code)
        checked += 1
        try:
            ast.parse(test_code)
        except SyntaxError as exc:
            bad.append(f"{p.name}:{line} [SQ] {exc}: {code!r}")

    # 2. Bash 双引号 python -c "..."（跳过含 Shell 参数展开 ${...} 的动态片段）
    for m in re.finditer(r'(?:python3?|"\$[A-Za-z0-9_]*PY")\s+-c\s+"([^"]+)"', txt):
        code = m.group(1)
        if "${" in code:
            continue
        line = txt.count("\n", 0, m.start()) + 1
        unesc = code.replace('\\"', '"').replace('\\$', '$').replace('\\\\', '\\')
        test_code = re.sub(r"\{\{[A-Z0-9_]+\}\}", "os", unesc)
        checked += 1
        try:
            ast.parse(test_code)
        except SyntaxError as exc:
            bad.append(f"{p.name}:{line} [DQ] {exc}: {code!r}")

    # 3. 单引号 heredoc python ... <<'EOF'
    for m in re.finditer(r"""(?:python3?|"\$[A-Za-z0-9_]*PY")[^\n]*<<'([A-Za-z0-9_]+)'\n(.*?)\n\1(?:\n|$)""", txt, re.S):
        code = m.group(2)
        line = txt.count("\n", 0, m.start()) + 1
        test_code = re.sub(r"\{\{[A-Z0-9_]+\}\}", "os", code)
        checked += 1
        try:
            ast.parse(test_code)
        except SyntaxError as exc:
            bad.append(f"{p.name}:{line} [HEREDOC] {exc}")

if checked < 10:
    print(f"checked snippets unexpectedly low: {checked}", file=sys.stderr)
    sys.exit(2)
if bad:
    print("\n".join(bad), file=sys.stderr)
    sys.exit(1)
print(f"AST_OK files={len(sys.argv)-1} snippets={checked}")
`
	args := append([]string{"-c", checker}, shPaths...)
	cmd := exec.Command(py, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("Shell 内嵌 Python 代码 AST 语法检查失败:\n%s\nerr=%v", string(out), err)
	}
}

func TestS64RealPythonExecAudioTorchSnapshotAndDrama3ModelName(t *testing.T) {
	bashBin := findBashForR29Test(t)
	py := requirePythonForTest(t)

	script, err := RenderMultimodalLauncher(MultimodalParams{
		Modality:     "audio",
		ModelID:      "fishaudio/drama-3-int4",
		PipelineKind: "drama3_sglang_omni",
		Port:         8090,
	})
	if err != nil {
		t.Fatalf("渲染 Drama 3 启动脚本失败: %v", err)
	}
	if !strings.Contains(script, `--model-name "$NEXUS_MM_REPO"`) {
		t.Fatalf("Drama 3 启动命令应透传 --model-name \"$NEXUS_MM_REPO\" 以精确对齐 /v1/models 身份")
	}

	rawSetup := mustReadAsset("multimodal_audio_setup.sh")
	fnIdx := strings.Index(rawSetup, "_nexus_audio_torch_snapshot()")
	if fnIdx < 0 {
		t.Fatal("未找到 _nexus_audio_torch_snapshot 函数定义")
	}
	fnEnd := strings.Index(rawSetup[fnIdx:], "\n}\n")
	if fnEnd < 0 {
		t.Fatal("未找到 _nexus_audio_torch_snapshot 函数结束符")
	}
	fnBody := rawSetup[fnIdx : fnIdx+fnEnd+3]

	// 使用真实 Python 解释器 + 轻量级假 torch 包，严禁假冒解释器绕过语法校验。
	tmpDir := t.TempDir()
	fakeSite := filepath.Join(tmpDir, "site")
	if err := os.MkdirAll(fakeSite, 0o700); err != nil {
		t.Fatal(err)
	}
	fakeTorch := `import os, types
__version__ = os.environ.get("FAKE_TORCH_VER", "2.14.1+cu130")
version = types.SimpleNamespace(cuda=(None if os.environ.get("FAKE_TORCH_CUDA") == "__NONE__" else os.environ.get("FAKE_TORCH_CUDA", "13.0")))
cuda = types.SimpleNamespace(is_available=lambda: os.environ.get("FAKE_TORCH_AVAIL", "1") == "1")
`
	if err := os.WriteFile(filepath.Join(fakeSite, "torch.py"), []byte(fakeTorch), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		avail string
		ver   string
		cuda  string
		want  string
	}{
		{"CUDA正常可用", "1", "2.14.1+cu130", "13.0", "1|2.14.1+cu130|13.0"},
		{"CUDA可用但版本为空", "1", "2.14.1", "__NONE__", "1|2.14.1|"},
		{"CUDA不可用", "0", "2.14.1+cu130", "13.0", "0|2.14.1+cu130|13.0"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			harness := fmt.Sprintf(`set -e
NEXUS_MM_PY=%q
export PYTHONPATH=%q
export FAKE_TORCH_AVAIL=%q
export FAKE_TORCH_VER=%q
export FAKE_TORCH_CUDA=%q
%s
_nexus_audio_torch_snapshot
`, toPOSIXPathForBash(py), toPOSIXPathForBash(fakeSite), tc.avail, tc.ver, tc.cuda, fnBody)

			cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
			cmd.Dir = tmpDir
			cmd.Stdin = strings.NewReader(harness)
			out, rErr := cmd.CombinedOutput()
			if rErr != nil {
				t.Fatalf("执行 _nexus_audio_torch_snapshot 失败: %v\n%s", rErr, string(out))
			}
			got := strings.TrimSpace(string(out))
			if got != tc.want {
				t.Fatalf("_nexus_audio_torch_snapshot 在真实 Python 下输出不符: got=%q want=%q", got, tc.want)
			}
		})
	}
}
