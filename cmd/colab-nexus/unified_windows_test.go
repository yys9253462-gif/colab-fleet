package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestUnifiedWindowsLauncherRecognizesCheckAfterRename(t *testing.T) {
	// 多余的位置参数必须先报用法错误，不得运行检查、安装或图形窗口。
	old := os.Args[0]
	t.Cleanup(func() { os.Args[0] = old })
	for _, name := range []string{
		"colab-nexus-v2-windows-amd64.exe",
		"colab-nexus-v2-windows-amd64 (1).exe",
		"星穹算力台.exe",
	} {
		os.Args[0] = filepath.Join(t.TempDir(), name)
		handled, err := handleDesktopLaunch([]string{"--check", "unexpected"})
		if !handled || err == nil {
			t.Errorf("%s 未将 --check 交给统一启动器，handled=%v err=%v", name, handled, err)
		}
	}
}

func TestUnifiedWindowsLauncherDoesNotHijackCommands(t *testing.T) {
	for _, arg := range []string{"serve", "version", "doctor", "openapi", "help", "--help", "--port"} {
		if handled, err := handleDesktopLaunch([]string{arg}); handled || err != nil {
			t.Fatalf("统一图形入口拦截了 %q: handled=%v err=%v", arg, handled, err)
		}
	}
}

func TestUnifiedWindowsLauncherNoBrowserDoesNotCreateSimulation(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("COLAB_NEXUS_DATA_DIR", dir)
	t.Setenv("COLAB_NEXUS_MODE", "simulation")
	handled, err := handleDesktopLaunch([]string{"desktop", "--no-browser"})
	if !handled || err == nil {
		t.Fatalf("无窗口桌面命令没有执行原生的首次启动保护：%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "nexus_v2.db")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("拒绝启动后数据目录内不应创建数据库：%v", err)
	}
}

func TestUnifiedWindowsLauncherKeepsRedirectedStreams(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()
	f, err := os.CreateTemp(t.TempDir(), "日志")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if canAttachCommandConsole(r, nil, nil) || canAttachCommandConsole(nil, w, nil) ||
		canAttachCommandConsole(nil, nil, f) || !canAttachCommandConsole(nil, nil, nil) {
		t.Fatal("已有管道或重定向文件时不得重新绑定控制台")
	}
}

type desktopTransport func(*http.Request) (*http.Response, error)

func (f desktopTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestUnifiedWindowsLauncherChecksLockedInstance(t *testing.T) {
	t.Chdir(t.TempDir())
	const instance = "56411674-86be-4930-b3b0-93faba870437"
	const base = "http://127.0.0.1:55817/"
	const other = "c6ee6371-bbab-4083-bcd6-4d2c9d3fc7ad"
	lock, err := os.OpenFile("desktop.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	err = windows.LockFileEx(windows.Handle(lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if err != nil {
		t.Fatal(err)
	}
	observer, err := os.Open("desktop.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()

	for _, tc := range []struct {
		name, port, marker, role string
		ready, stale, ok         bool
	}{
		{"已有同一实例", "55817", instance, "all", true, false, true},
		{"错误端口", "70001", instance, "all", true, false, false},
		{"冒充地址", "80/else", instance, "all", true, false, false},
		{"原实例启动中", "55817", desktopStarting, "all", true, false, false},
		{"面板不匹配", "55817", other, "all", true, false, false},
		{"角色不匹配", "55817", instance, "control", true, false, false},
		{"面板未就绪", "55817", instance, "all", false, false, false},
		{"兼容旧桌面版", "55817", "", "all", true, false, true},
		{"旧端口记录已过时", "55817", "", "all", true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := lock.Truncate(0); err != nil {
				t.Fatal(err)
			}
			if tc.marker != "" {
				if _, err := lock.WriteAt([]byte(tc.marker), 1); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile("desktop.port", []byte(tc.port), 0600); err != nil {
				t.Fatal(err)
			}
			stamp := time.Now().UTC()
			if tc.stale {
				stamp = stamp.Add(-2 * time.Hour)
			}
			client := desktopHTTPClient()
			client.Transport = desktopTransport(func(r *http.Request) (*http.Response, error) {
				var reply string
				switch r.URL.String() {
				case base + "api/health":
					reply = fmt.Sprintf(`{"status":"ok","version":"v2.2.11","role":"%s","mode":"live","instance_id":"%s","checked_at":"%s","uptime_sec":0}`, tc.role, instance, stamp.Format(time.RFC3339))
				case base + "api/ready":
					reply = fmt.Sprintf(`{"status":"ready","ready":%t}`, tc.ready)
				default:
					t.Fatalf("不应访问该端点：%s", r.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(reply))}, nil
			})
			addr, err := existingDesktopURL(t.Context(), client, observer)
			if tc.ok && (err != nil || addr != base) || !tc.ok && (err == nil || addr != "") {
				t.Fatalf("地址与身份判断不符，地址 %q，错误 %v", addr, err)
			}
		})
	}
}
