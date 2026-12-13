package main

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/app"
	"golang.org/x/sys/windows"
)

func TestDesktopInstanceRetriesInitialProbe(t *testing.T) {
	var probes atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if probes.Add(1) == 1 {
			w.WriteHeader(503)
			return
		}
		io.WriteString(w, `{"status":"ok","role":"all","mode":"live","version":"v2.2.24","instance_id":"9099746f-fb11-4210-8596-3c3f77af5df7"}`)
	}))
	defer s.Close()
	f, err := os.CreateTemp(t.TempDir(), "desktop.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err = saveDesktopInstance(t.Context(), f, s.URL+"/"); err != nil {
		t.Fatalf("初始探针波动后未重试 %v", err)
	}
	info, err := f.Stat()
	if err != nil || info.Size() != 37 || probes.Load() != 2 {
		t.Fatal("实例标记不完整或请求次数异常")
	}
}

func TestDesktopRunAndReopenYieldImmediatelyDuringUpdateLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "desktop.lock")
	holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Close()
	if err = windows.LockFileEx(windows.Handle(holder.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		t.Fatal(err)
	}
	if _, err = holder.WriteAt([]byte(app.DesktopUpdatingLockMarker), 1); err != nil {
		t.Fatal(err)
	}

	// 验证另一句柄调用 reopenNativeDesktop 时立即识别更新锁并在毫秒级返回，不傻等 5 秒阻塞程序映像替换。
	reader, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if !isDesktopUpdatingLock(reader) {
		t.Fatal("未识别到更新助手写入的 desktop.lock 更新标识")
	}
	start := time.Now()
	if err := reopenNativeDesktop(reader); !errors.Is(err, errDesktopUpdating) {
		t.Fatalf("更新期间重复唤醒未返回避让错误：%v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("更新期间重复唤醒未立即退出（耗时 %v），会拖慢程序替换", elapsed)
	}

	// 验证 runDesktop 遇到更新锁也立即返回 errDesktopUpdating，绝不抢锁启动旧版服务。
	t.Setenv("COLAB_NEXUS_DATA_DIR", dir)
	origDir, _ := os.Getwd()
	t.Cleanup(func() { _ = os.Chdir(origDir) })
	start = time.Now()
	if err := runDesktop(true); !errors.Is(err, errDesktopUpdating) {
		t.Fatalf("更新期间 runDesktop 未立即避让退出：%v", err)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("更新期间 runDesktop 避让耗时过长：%v", elapsed)
	}
}
