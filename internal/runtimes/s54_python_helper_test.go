package runtimes

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// lookupWorkingPython3 仅探测可真实执行的 python3（用于 bash 内直接调用 python3 的测试），跳过应用商店 0 字节占位桩。
func lookupWorkingPython3() string {
	if p, err := exec.LookPath("python3"); err == nil {
		if exec.Command(p, "--version").Run() == nil {
			return p
		}
	}
	return ""
}

// lookupPython3OrPython 优先探测标准 Linux/WSL 的 python3，再回退 Windows 常见命令名 python。
// 命中后通过 --version 探活过滤 Windows 应用商店 0 字节占位桩（退出码 9009）等不可执行假路径。
func lookupPython3OrPython() string {
	for _, cand := range []string{"python3", "python"} {
		if p, err := exec.LookPath(cand); err == nil {
			if exec.Command(p, "--version").Run() == nil {
				return p
			}
		}
	}
	return ""
}

// requirePythonForTest 统一获取测试用 Python 解释器；缺失时显式跳过测试，严禁静默假绿。
func requirePythonForTest(t *testing.T) string {
	t.Helper()
	if py := lookupPython3OrPython(); py != "" {
		return py
	}
	t.Skip("本机未找到 python3 或 python，跳过脚本实跑测试")
	return ""
}

// TestS54P280AudioContractPython312TypingScope 核验 audio_contract_test.go 的作用域注入包含 Dict 与 List，
// 防止在 Python 3.12 等立即求值类型注解的解释器下抛出 NameError。
func TestS54P280AudioContractPython312TypingScope(t *testing.T) {
	py := requirePythonForTest(t)
	raw, err := os.ReadFile("audio_contract_test.go")
	if err != nil {
		t.Fatalf("读取 audio_contract_test.go 失败: %v", err)
	}
	src := string(raw)
	start := strings.Index(src, "check := `")
	if start < 0 {
		t.Fatal("未在 audio_contract_test.go 中找到内嵌 Python 检查脚本")
	}
	rest := src[start+len("check := `"):]
	end := strings.Index(rest, "`")
	if end < 0 {
		t.Fatal("audio_contract_test.go 内嵌脚本缺少结束反引号")
	}
	pyScript := rest[:end]
	cmd := exec.Command(py, "-X", "utf8", "-c", pyScript)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	if out, runErr := cmd.CombinedOutput(); runErr != nil {
		t.Fatalf("在当前 Python (%s) 下执行 audio_contract_test.go 内嵌检查脚本失败: %v\n%s", py, runErr, string(out))
	}
}

// TestS54P281VoiceCloneRunDirPermissions 核验 r18_voice_clone_test.go 在 Linux 下为 NEXUS_RUN_DIR 设置 0700 权限，
// 并实跑确认 0755 目录被 multimodal_voices.py 以 HTTP 422 拒绝、0700 目录放行。
func TestS54P281VoiceCloneRunDirPermissions(t *testing.T) {
	py := requirePythonForTest(t)
	raw, err := os.ReadFile("r18_voice_clone_test.go")
	if err != nil {
		t.Fatalf("读取 r18_voice_clone_test.go 失败: %v", err)
	}
	src := string(raw)
	if strings.Contains(src, `"NEXUS_RUN_DIR=" + t.TempDir()`) {
		t.Fatal("r18_voice_clone_test.go 仍直接将未收紧权限的 t.TempDir() 写入 NEXUS_RUN_DIR")
	}
	if !strings.Contains(src, "0o700") && !strings.Contains(src, "0700") {
		t.Fatal("r18_voice_clone_test.go 未显式将 NEXUS_RUN_DIR 权限设置为 0700")
	}
	check := `
import ast, base64, os, sys, tempfile
from pathlib import Path
from types import SimpleNamespace
class HTTPException(Exception):
    def __init__(self, status_code, detail):
        self.status_code, self.detail = status_code, detail
scope = dict(HTTPException=HTTPException, _AudReq=object, Any=object, Optional=__import__('typing').Optional,
             Dict=dict, List=list, base64=base64, os=os, tempfile=tempfile, Path=Path)
fns = [n for n in ast.parse(sys.stdin.read()).body if isinstance(n, ast.FunctionDef) and n.name == "_reference_wav_path"]
exec(compile(ast.Module(body=fns, type_ignores=[]), "voices.py", "exec"), scope)
wav = b"RIFF" + b"\x00"*4 + b"WAVE" + b"\x00"*40
req = SimpleNamespace(reference_audio_b64=base64.b64encode(wav).decode())
if hasattr(os, "getuid"):
    os.environ["NEXUS_RUN_DIR"] = sys.argv[1]
    try:
        scope["_reference_wav_path"](req)
        raise AssertionError("0755 权限目录未被 422 拦截")
    except HTTPException as exc:
        assert exc.status_code == 422 and "权限" in exc.detail, (exc.status_code, exc.detail)
os.environ["NEXUS_RUN_DIR"] = sys.argv[2]
p = scope["_reference_wav_path"](req)
assert p and Path(p).read_bytes() == wav
print("P2_81_PERM_OK")
`
	badDir := t.TempDir()
	goodDir := t.TempDir()
	if err := os.Chmod(badDir, 0o755); err != nil {
		t.Fatalf("设置 0755 测试目录失败: %v", err)
	}
	if err := os.Chmod(goodDir, 0o700); err != nil {
		t.Fatalf("设置 0700 测试目录失败: %v", err)
	}
	cmd := exec.Command(py, "-X", "utf8", "-I", "-c", check, badDir, goodDir)
	cmd.Stdin = strings.NewReader(MultimodalServerSource())
	if out, runErr := cmd.CombinedOutput(); runErr != nil || !strings.Contains(string(out), "P2_81_PERM_OK") {
		t.Fatalf("语音克隆目录权限正反例校验失败: err=%v\n%s", runErr, string(out))
	}
}

// TestS54P279RuntimesTestsPreferPython3Fallback 通过 Go AST 扫描 internal/runtimes/*_test.go，
// 确保不再存在孤立硬编码 exec.LookPath("python") 导致标准 Linux 跳过或静默假绿，并验证 python3->python 回退逻辑。
func TestS54P279RuntimesTestsPreferPython3Fallback(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatalf("枚举 runtimes 测试文件失败: %v", err)
	}
	fset := token.NewFileSet()
	var violations []string
	for _, fname := range files {
		if fname == "s54_python_helper_test.go" {
			continue
		}
		f, parseErr := parser.ParseFile(fset, fname, nil, 0)
		if parseErr != nil {
			t.Fatalf("解析测试文件 %s 失败: %v", fname, parseErr)
		}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			var hasPython, hasPython3 bool
			var firstPos token.Pos
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) != 1 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "LookPath" {
					return true
				}
				lit, ok := call.Args[0].(*ast.BasicLit)
				if !ok {
					return true
				}
				switch lit.Value {
				case `"python"`:
					hasPython = true
					if !firstPos.IsValid() {
						firstPos = call.Pos()
					}
				case `"python3"`:
					hasPython3 = true
				}
				return true
			})
			if hasPython && !hasPython3 {
				pos := fset.Position(firstPos)
				violations = append(violations, pos.String()+" ("+fn.Name.Name+" 仅查 python 未回退 python3)")
			}
		}
	}
	if len(violations) > 0 {
		t.Fatalf("发现孤立硬编码 exec.LookPath(\"python\") 未回退 python3：\n%s", strings.Join(violations, "\n"))
	}

	// 验证 lookupPython3OrPython 的优先顺序与回退行为（在 Linux/WSL 真实可执行文件下验证）。
	if runtime.GOOS == "linux" {
		makeExec := func(dir, name string) {
			p := filepath.Join(dir, name)
			if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
				t.Fatalf("创建假解释器 %s 失败: %v", p, err)
			}
		}
		onlyPy3 := t.TempDir()
		makeExec(onlyPy3, "python3")
		t.Setenv("PATH", onlyPy3)
		if got := lookupPython3OrPython(); filepath.Base(got) != "python3" {
			t.Fatalf("仅存在 python3 时应命中 python3，实际 %q", got)
		}
		bothDir := t.TempDir()
		makeExec(bothDir, "python3")
		makeExec(bothDir, "python")
		t.Setenv("PATH", bothDir)
		if got := lookupPython3OrPython(); filepath.Base(got) != "python3" {
			t.Fatalf("同时存在 python3 与 python 时应优先命中 python3，实际 %q", got)
		}
		onlyPy := t.TempDir()
		makeExec(onlyPy, "python")
		t.Setenv("PATH", onlyPy)
		if got := lookupPython3OrPython(); filepath.Base(got) != "python" {
			t.Fatalf("仅存在 python 时应回退命中 python，实际 %q", got)
		}
		emptyDir := t.TempDir()
		t.Setenv("PATH", emptyDir)
		if got := lookupPython3OrPython(); got != "" {
			t.Fatalf("无任何解释器时应返回空串，实际 %q", got)
		}
	}
}

// TestS55M2301LookupPython3SkipsBrokenStubAndFallsBackToPython 验证 S55-P2-57（M23-01）：
// 当 PATH 中排在前面的 python3 仅为不可执行的占位桩（例如 WindowsApps 0 字节重解析点，执行 --version 返回退出码 9009 或非零）时，
// lookupPython3OrPython 与 findPythonBinary 必须通过 --version 探活跳过坏桩，正确回退到可用的 python。
func TestS55M2301LookupPython3SkipsBrokenStubAndFallsBackToPython(t *testing.T) {
	stubDir := t.TempDir()
	if runtime.GOOS == "windows" {
		badPy3 := filepath.Join(stubDir, "python3.cmd")
		goodPy := filepath.Join(stubDir, "python.cmd")
		if err := os.WriteFile(badPy3, []byte("@echo off\r\nexit /b 9009\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goodPy, []byte("@echo off\r\necho Python 3.12.0\r\nexit /b 0\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	} else {
		badPy3 := filepath.Join(stubDir, "python3")
		goodPy := filepath.Join(stubDir, "python")
		if err := os.WriteFile(badPy3, []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goodPy, []byte("#!/bin/sh\necho Python 3.12.0\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", stubDir)

	got := lookupPython3OrPython()
	if got == "" || strings.HasPrefix(strings.ToLower(filepath.Base(got)), "python3") {
		t.Fatalf("python3 占位桩返回非零退出码时应回退可用 python，实际命中 %q", got)
	}
	if !strings.HasPrefix(strings.ToLower(filepath.Base(got)), "python") {
		t.Fatalf("期望回退到 python，实际 %q", got)
	}

	// 全坏桩场景：python3 与 python 均返回非零码时，必须返回空串而非错误放行假桩。
	allBadDir := t.TempDir()
	if runtime.GOOS == "windows" {
		for _, name := range []string{"python3.cmd", "python.cmd"} {
			if err := os.WriteFile(filepath.Join(allBadDir, name), []byte("@echo off\r\nexit /b 9009\r\n"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	} else {
		for _, name := range []string{"python3", "python"} {
			if err := os.WriteFile(filepath.Join(allBadDir, name), []byte("#!/bin/sh\nexit 127\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	t.Setenv("PATH", allBadDir)
	if gotBad := lookupPython3OrPython(); gotBad != "" {
		t.Fatalf("所有候选解释器均不可执行时应返回空串，实际 %q", gotBad)
	}
	if gotFind := findPythonBinary(); gotFind != "" {
		t.Fatalf("相邻辅助函数 findPythonBinary 在全坏桩场景下也应返回空串，实际 %q", gotFind)
	}
}
