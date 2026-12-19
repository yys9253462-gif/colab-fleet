// 本文件为 S62 Windows 原生桌面端专属加固（console 无效句柄常量校验、desktop --help 用法输出与实例编号后台补写重试）的先红后绿回归测试。
package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestS62ConsoleHandleRejectsInvalidHandleValue(t *testing.T) {
	if isValidConsoleHandle(0) {
		t.Fatal("0 句柄不得视为有效标准流句柄")
	}
	if isValidConsoleHandle(windows.InvalidHandle) {
		t.Fatal("INVALID_HANDLE_VALUE（-1）不得视为有效标准流句柄")
	}
	if !isValidConsoleHandle(windows.Handle(42)) {
		t.Fatal("合法非零且非 InvalidHandle 的句柄应判定为有效")
	}
}

func TestS62DesktopHelpPrintsUsageAndDoesNotFail(t *testing.T) {
	out, err := captureStdout(t, func() error {
		handled, dErr := dispatchDesktopLaunch([]string{"desktop", "--help"}, nil, nil, nil)
		if !handled {
			t.Fatal("desktop --help 应由桌面分发接管")
		}
		return dErr
	})
	if err != nil {
		t.Fatalf("desktop --help 不应报错: %v", err)
	}
	if !strings.Contains(out, "colab-nexus desktop") {
		t.Fatalf("desktop --help 应输出明确用法说明，实际输出 %q", out)
	}
}

func TestS62DesktopInstanceBackgroundRetryEscapesDesktopStarting(t *testing.T) {
	const wantID = "9099746f-fb11-4210-8596-3c3f77af5df7"
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !ready.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = io.WriteString(w, `{"status":"ok","role":"all","mode":"live","version":"v2.2.61","instance_id":"`+wantID+`"}`)
	}))
	defer srv.Close()

	lockFile, err := os.CreateTemp(t.TempDir(), "desktop.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer lockFile.Close()
	if _, err := lockFile.WriteAt([]byte(desktopStarting), 1); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// 后台重试以短间隔启动；模拟服务在 60ms 后就绪，验证不再永久滞留 desktopStarting。
	done := startDesktopInstanceRetry(ctx, lockFile, srv.URL+"/", 20*time.Millisecond)
	time.Sleep(60 * time.Millisecond)
	ready.Store(true)

	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("后台实例编号重试协程未在健康恢复后完成写入并退出")
	}

	var stored [len(desktopStarting)]byte
	if _, err := lockFile.ReadAt(stored[:], 1); err != nil {
		t.Fatal(err)
	}
	if string(stored[:]) != wantID {
		t.Fatalf("后台重试未写入真实实例编号：got=%q want=%q", string(stored[:]), wantID)
	}
}
