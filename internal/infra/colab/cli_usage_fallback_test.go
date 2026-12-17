package colab

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// 在独立的 Python 环境模拟新版 SDK。使用真实的嵌入脚本和 Go 命令行回退路径，
// 不联网、不继承用户的 Python 包，也不要求安装 Colab CLI。
func TestCLIUsageFallsBackOnSDKMismatch(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil || strings.Contains(python, "WindowsApps") {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("没有 Python 3")
	}
	root := t.TempDir()
	if err = exec.CommandContext(t.Context(), python, "-I", "-B", "-m", "venv", "--without-pip", root).Run(); err != nil {
		t.Fatal("无法创建离线 Python 环境", err)
	}
	p := fixtureCLIProfile(t)
	dir, name := filepath.Join(root, "bin"), "colab"
	if runtime.GOOS == "windows" {
		dir, name = filepath.Join(root, "Scripts"), "colab.exe"
	}
	executable := filepath.Join(dir, name)
	// Windows 不能删除当前测试进程的可执行文件硬链接。
	data, err := os.ReadFile(p.bin)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(executable, data, 0700); err != nil {
		t.Fatal(err)
	}
	p.bin = executable
	loc, err := exec.CommandContext(t.Context(), siblingPython(executable), "-I", "-B", "-c", "import sysconfig;print(sysconfig.get_path('purelib'))").Output()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(strings.TrimSpace(string(loc)), "colab_cli")
	if rel, err := filepath.Rel(root, path); err != nil || !filepath.IsLocal(rel) {
		t.Fatal("测试包路径须在临时目录中")
	}
	if err = os.MkdirAll(path, 0700); err != nil {
		t.Fatal(err)
	}
	write := func(file, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(path, file), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write("__init__.py", "")
	write("auth.py", "class AuthProvider:\n    OAUTH2 = 1\ndef get_credentials(provider):return object()\n")
	writeCLIState(t, p, "sync-email", "fixture@example.invalid")
	for _, tc := range []struct {
		name, method  string
		probe, denied bool
	}{
		{"signature", "def _issue_request(self,url):raise AssertionError()", true, false},
		{"attribute", "def _issue_request(self,url,**kw):raise AttributeError()", false, false},
		{"rate-limit", "def _issue_request(self,url,**kw):raise Rejected()", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write("client.py", "class Prod:pass\nclass Rejected(Exception):\n    response=type('Reply',(),{'status_code':429})\nclass Client:\n    def __init__(self,prod,session):pass\n    "+tc.method+"\n")
			writeCLIState(t, p, "sync-commands", "")
			var ctx context.Context = t.Context()
			if tc.probe {
				ctx = WithSubscriptionProbe(ctx)
			}
			r := p.AccountReader("fixture@example.invalid")
			got, err := r.UsageWithEntitlements(WithSyncInventory(ctx))
			if tc.denied {
				if !errors.Is(err, ErrRateLimit) || got != nil {
					t.Fatal("真实 429 不应回退重试", err)
				}
			} else {
				wantStatus := ""
				if tc.probe {
					wantStatus = "unavailable"
				}
				if err != nil || got.CurrentBalance != 15.2 || got.AssignmentsCount != 0 || got.ConsumptionRateHourly != 1.96 || got.SubscriptionStatus != wantStatus || got.Hardware != nil {
					t.Fatal("SDK 变更后未保留余额同步或状态", err)
				}
				if _, err = r.Sessions(ctx); err != nil {
					t.Fatal(err)
				}
			}
			data, err := os.ReadFile(filepath.Join(p.home, "fixture-sync-commands"))
			want := "whoami usage sessions"
			if tc.denied {
				want = "whoami"
			}
			if err != nil || strings.Join(strings.Fields(string(data)), " ") != want {
				t.Error("命令行回退次数或核验顺序错误")
			}
		})
	}
}
