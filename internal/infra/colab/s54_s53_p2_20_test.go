package colab

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

// TestS54S53P220CLIEntitlementsStreamWriteDoesNotCrashOrDropHardware 验证 S53-P2-20：
// 内嵌权益采集脚本 cli_entitlements.py 必须将标准输出与标准错误重定向到真实黑洞流（os.devnull），
// 当官方库在 get_credentials 或 usage 阶段直接调用 sys.stdout.write / sys.stderr.write / flush / isatty 时，
// 既不得抛 AttributeError 导致同步失败或退出码 78 回退丢弃硬件清单，也不得向 Go 输出管道泄漏诊断文本。
func TestS54S53P220CLIEntitlementsStreamWriteDoesNotCrashOrDropHardware(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil || strings.Contains(python, "WindowsApps") {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("当前环境未安装 Python 3")
	}

	root := t.TempDir()
	if err := exec.CommandContext(t.Context(), python, "-I", "-B", "-m", "venv", "--without-pip", root).Run(); err != nil {
		t.Fatal("无法创建离线 Python 虚拟环境:", err)
	}
	p := fixtureCLIProfile(t)
	binDir, binName := filepath.Join(root, "bin"), "colab"
	if runtime.GOOS == "windows" {
		binDir, binName = filepath.Join(root, "Scripts"), "colab.exe"
	}
	executable := filepath.Join(binDir, binName)
	data, err := os.ReadFile(p.bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(executable, data, 0700); err != nil {
		t.Fatal(err)
	}
	p.bin = executable

	loc, err := exec.CommandContext(t.Context(), siblingPython(executable), "-I", "-B", "-c", "import sysconfig;print(sysconfig.get_path('purelib'))").Output()
	if err != nil {
		t.Fatal(err)
	}
	pkgDir := filepath.Join(strings.TrimSpace(string(loc)), "colab_cli")
	if rel, err := filepath.Rel(root, pkgDir); err != nil || !filepath.IsLocal(rel) {
		t.Fatal("测试包路径须位于临时目录中")
	}
	if err := os.MkdirAll(pkgDir, 0700); err != nil {
		t.Fatal(err)
	}
	writePkg := func(file, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(pkgDir, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	writePkg("__init__.py", "")
	writeCLIState(t, p, "sync-email", "fixture@example.invalid")

	cases := []struct {
		name     string
		authPy   string
		clientPy string
	}{
		{
			name: "get_credentials直接写stdout与stderr不崩溃",
			authPy: `import io, sys
class AuthProvider:
    OAUTH2 = 1
    ADC = 2
class Response:
    status_code = 200
    def __init__(self): self._buf = io.BytesIO(b'{"tier":"SUBSCRIPTION_TIER_PRO_PLUS"}')
    def __enter__(self): return self
    def __exit__(self, *args): pass
    @property
    def raw(self): return self
    def read(self, n, **kwargs): return self._buf.read(n)
class Session:
    def get(self, url, **kwargs):
        sys.stderr.write("must-not-leak-sub\n")
        return Response()
def get_credentials(provider):
    sys.stdout.write("must-not-leak-auth-stdout\n")
    sys.stdout.flush()
    sys.stderr.write("must-not-leak-auth-stderr\n")
    _ = sys.stderr.isatty()
    return Session()
`,
			clientPy: `class Prod: pass
class Client:
    def __init__(self, prod, session): pass
    def _issue_request(self, url, **kwargs):
        return {"currentBalance": 25.5, "consumptionRateHourly": 1.96, "assignmentsCount": 1, "eligibleGpus": ["A100", "G4"], "ineligibleGpus": ["H100"], "eligibleTpus": ["V6E1"], "ineligibleTpus": []}
`,
		},
		{
			name: "usage直接写stdout与stderr不回退且保留硬件清单",
			authPy: `import io
class AuthProvider:
    OAUTH2 = 1
    ADC = 2
class Response:
    status_code = 200
    def __init__(self): self._buf = io.BytesIO(b'{"tier":"SUBSCRIPTION_TIER_PRO"}')
    def __enter__(self): return self
    def __exit__(self, *args): pass
    @property
    def raw(self): return self
    def read(self, n, **kwargs): return self._buf.read(n)
class Session:
    def get(self, url, **kwargs): return Response()
def get_credentials(provider):
    return Session()
`,
			clientPy: `import sys
class Prod: pass
class Client:
    def __init__(self, prod, session): pass
    def _issue_request(self, url, **kwargs):
        sys.stderr.write("[colab] A new version is available (must-not-leak)\n")
        sys.stderr.flush()
        sys.stdout.write("diagnostic-notice-must-not-leak\n")
        sys.stdout.flush()
        return {"currentBalance": 25.5, "consumptionRateHourly": 1.96, "assignmentsCount": 1, "eligibleGpus": ["A100", "G4"], "ineligibleGpus": ["H100"], "eligibleTpus": ["V6E1"], "ineligibleTpus": []}
`,
		},
	}

	wantHW := &HardwareEligibility{
		EligibleGPUs:   []string{"A100", "G4"},
		IneligibleGPUs: []string{"H100"},
		EligibleTPUs:   []string{"V6E1"},
		IneligibleTPUs: []string{},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			writePkg("auth.py", tc.authPy)
			writePkg("client.py", tc.clientPy)
			writeCLIState(t, p, "sync-commands", "")

			r := p.AccountReader("fixture@example.invalid")
			got, err := r.UsageWithEntitlements(WithSubscriptionProbe(context.Background()))
			if err != nil {
				t.Fatalf("官方库直接调用流写入不应导致同步失败：%v", err)
			}
			if got.CurrentBalance != 25.5 || got.AssignmentsCount != 1 {
				t.Fatalf("用量字段异常，疑误触发回退：got=%+v", got)
			}
			if !reflect.DeepEqual(got.Hardware, wantHW) {
				t.Fatalf("官方库写流后不应回退丢弃硬件清单：got=%+v want=%+v", got.Hardware, wantHW)
			}
			if got.SubscriptionStatus != "ok" {
				t.Fatalf("订阅状态应为 ok，实际 got=%q", got.SubscriptionStatus)
			}
			cmdLog, err := os.ReadFile(filepath.Join(p.home, "fixture-sync-commands"))
			if err != nil || strings.Join(strings.Fields(string(cmdLog)), " ") != "whoami" {
				t.Fatalf("不应额外回退调用 colab usage，实际命令日志=%q err=%v", string(cmdLog), err)
			}
		})
	}
}
