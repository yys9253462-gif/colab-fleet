package app

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
	"strings"
	"testing"
	"time"
)

func TestR35DesktopCloseBeforeParentCancellation(t *testing.T) {
	prev := stageDesktopUpdateFn
	t.Cleanup(func() { stageDesktopUpdateFn = prev; BindDesktopUpdateLifecycle(context.Background()) })
	parent, cancel := context.WithCancel(t.Context())
	defer cancel()
	BindDesktopUpdateLifecycle(parent)
	entered := make(chan struct{})
	stageDesktopUpdateFn = func(ctx context.Context, _ core.Settings, _ *db.Store, _ string) error {
		close(entered)
		<-ctx.Done()
		return ctx.Err()
	}
	settings := core.Settings{DataDir: t.TempDir(), RequestDesktopShutdown: func() { t.Error("关窗后不应请求重启") }}
	if err := enqueuePanelUpdate(t.Context(), settings, nil, "v2.2.99"); err != nil {
		t.Fatal(err)
	}
	<-entered
	ShutdownDesktopUpdates(2 * time.Second)
	st := inspectPanelUpdate(settings)
	if st.State != "failed" || !strings.Contains(st.Message, "已取消") {
		t.Errorf("关窗取消回执不正确 %q", st.Message)
	}
	if parent.Err() != nil {
		t.Fatal("此时父上下文尚未取消")
	}
}

func TestR35DesktopHandoffGate(t *testing.T) {
	gate, child, err := newDesktopHandoff()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(gate)
	defer windows.CloseHandle(child)
	if desktopHandoffConfirmed(child) {
		t.Fatal("未写盘即放行助手")
	}
	if err := windows.SetEvent(child); err == nil {
		t.Fatal("助手不应有自行确认的权限")
	}
	m := newDesktopUpdateManager()
	parent, cancel := context.WithCancel(t.Context())
	m.parentCtx = parent
	cancel()
	if err := m.confirmHandoff(t.Context(), gate); !errors.Is(err, context.Canceled) || desktopHandoffConfirmed(child) {
		t.Fatal("退出后错误移交")
	}
	m.parentCtx = t.Context()
	if err := m.confirmHandoff(t.Context(), gate); err != nil || !desktopHandoffConfirmed(child) {
		t.Fatal("完成保存后未能放行助手", err)
	}
}

func TestR35CloseDuringHandoffWrite(t *testing.T) {
	BindDesktopUpdateLifecycle(context.Background())
	defer BindDesktopUpdateLifecycle(context.Background())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate, child, err := newDesktopHandoff()
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(gate)
	defer windows.CloseHandle(child)
	dir := t.TempDir()
	task := desktopUpdates.begin(dir, "v2.2.99", cancel)
	if task == nil {
		t.Fatal("未能登记模拟更新")
	}
	defer desktopUpdates.finish(dir, task)
	// 模拟进度写盘仍在等待操作系统。关窗等待超时不会令助手获准替换。
	ShutdownDesktopUpdates(time.Millisecond)
	if desktopHandoffConfirmed(child) {
		t.Fatal("关窗超时后自动放行")
	}
	if err := desktopUpdates.confirmHandoff(ctx, gate); !errors.Is(err, context.Canceled) || desktopHandoffConfirmed(child) {
		t.Fatal("进度晚到依然放行")
	}
	if err := desktopUpdates.confirmHandoff(context.Background(), gate); !errors.Is(err, context.Canceled) || desktopHandoffConfirmed(child) {
		t.Fatal("进程退出期间不能新增放行")
	}
}
