package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
)

func openWithoutDeleteShare(t *testing.T, path string) windows.Handle {
	t.Helper()
	p, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	// 仅允许共享读/写但不共享删除与重命名覆盖，真实复现 Windows 下的共享冲突（ERROR_SHARING_VIOLATION）。
	h, err := windows.CreateFile(
		p,
		windows.GENERIC_READ,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func TestUpdatedDesktopReturnsToNativeWithoutConsole(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "星穹统一启动器.exe")
	cmd := updatedDesktopCommand(exe, dir, 57654)
	if !slices.Equal(cmd.Args, []string{exe, "desktop", "--no-browser"}) || cmd.Dir != dir {
		t.Fatalf("桌面更新未沿用原生入口与目录：%v", cmd.Args)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 ||
		cmd.SysProcAttr.CreationFlags&windows.CREATE_NEW_CONSOLE != 0 {
		t.Fatal("自动更新后不应出现终端窗口")
	}
	if !slices.Contains(cmd.Env, "COLAB_NEXUS_DATA_DIR="+dir) || !slices.Contains(cmd.Env, "COLAB_NEXUS_PORT=57654") {
		t.Fatal("重新启动时必须沿用数据目录和端口")
	}
	if !slices.Contains(cmd.Env, "COLAB_NEXUS_NATIVE_RESUME=1") {
		t.Fatal("更新后原生服务无人管理，需恢复状态窗口且不重复打开浏览器")
	}
}

func TestDesktopUpdateTracksLiveWorkerAndInterruptedAttempt(t *testing.T) {
	s := core.Settings{DataDir: t.TempDir(), RequestDesktopShutdown: func() {}}
	if processStart(os.Getpid()) == 0 {
		t.Fatal("未识别当前进程")
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		if inspectPanelUpdate(s).Supported {
			t.Fatal("提升权限的桌面进程不应使用用户目录中的更新助手")
		}
		return
	}
	if err := setDesktopProgress(s.DataDir, "v2.0.2", "running", "下载中", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	if got := inspectPanelUpdate(s); got.State != "running" {
		t.Fatalf("运行中的更新被判定为 %q", got.State)
	}
	if err := setDesktopProgress(s.DataDir, "v2.0.2", "running", "下载中", 0); err != nil {
		t.Fatal(err)
	}
	if got := inspectPanelUpdate(s); got.State != "failed" {
		t.Fatalf("失去更新进程后状态为 %q", got.State)
	}
}

func TestDesktopUpdateRejectsChangedFile(t *testing.T) {
	dir := t.TempDir()
	current, stage := filepath.Join(dir, "program.exe"), filepath.Join(dir, "download.new")
	if err := os.WriteFile(current, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stage, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := applyDesktopCandidate(current, stage, "invalid"); err == nil {
		t.Fatal("接受了摘要不一致的文件")
	}
	data, err := os.ReadFile(current)
	if err != nil || string(data) != "original" {
		t.Fatal("原程序已被更改")
	}
}

func TestAcquireDesktopUpdateLockBlocksConcurrentInstanceAndClearsOnRelease(t *testing.T) {
	dir := t.TempDir()
	release, err := acquireDesktopUpdateLock(dir, time.Second)
	if err != nil {
		t.Fatalf("更新助手未能获取 desktop.lock：%v", err)
	}
	defer release()
	// 验证偏移 1 写入了 36 字节更新中标识，且首字节锁阻断并发加锁。
	probe, err := os.OpenFile(filepath.Join(dir, "desktop.lock"), os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	var marker [len(DesktopUpdatingLockMarker)]byte
	n, err := probe.ReadAt(marker[:], 1)
	if err != nil || n != len(marker) || string(marker[:]) != DesktopUpdatingLockMarker {
		probe.Close()
		t.Fatalf("未写入正确的更新锁标识：n=%d got=%q err=%v", n, string(marker[:]), err)
	}
	lockErr := windows.LockFileEx(windows.Handle(probe.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	probe.Close()
	if lockErr == nil {
		t.Fatal("更新锁未独占保护首字节，允许了并发实例抢锁")
	}
	if _, secondErr := acquireDesktopUpdateLock(dir, 120*time.Millisecond); secondErr == nil {
		t.Fatal("并发重复获取更新锁未被拦截")
	}
	release()
	// 释放后应清空标识且允许新实例重新获取。
	info, err := os.Stat(filepath.Join(dir, "desktop.lock"))
	if err != nil || info.Size() != 0 {
		t.Fatalf("释放更新锁后未清空标识文件：size=%d err=%v", info.Size(), err)
	}
	nextRelease, err := acquireDesktopUpdateLock(dir, time.Second)
	if err != nil {
		t.Fatalf("释放更新锁后无法重新获取：%v", err)
	}
	nextRelease()
}

func TestReplaceDesktopFileRetriesTransientSharingViolation(t *testing.T) {
	if time.Duration(desktopReplaceAttempts)*desktopReplaceDelay < 10*time.Second {
		t.Fatalf("可执行文件替换重试窗口过短（%v），不足以覆盖双击唤醒竞争期", time.Duration(desktopReplaceAttempts)*desktopReplaceDelay)
	}
	dir := t.TempDir()
	target := filepath.Join(dir, "target.exe")
	stage := filepath.Join(dir, ".colab-fleet-test.new")
	if err := os.WriteFile(target, []byte("old-exe"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(stage, []byte("new-exe"), 0600); err != nil {
		t.Fatal(err)
	}
	h := openWithoutDeleteShare(t, target)
	go func() {
		time.Sleep(250 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	if err := replaceDesktopFile(stage, target); err != nil {
		t.Fatalf("短暂共享占用解除后未能通过重试替换程序：%v", err)
	}
	got, err := os.ReadFile(target)
	if err != nil || string(got) != "new-exe" {
		t.Fatalf("替换后的目标文件内容不符：%q err=%v", string(got), err)
	}
}

func TestSetDesktopProgressRetriesSharingViolationAndRecoversCorruptStatus(t *testing.T) {
	dir := t.TempDir()
	if err := setDesktopProgress(dir, "v2.2.28", "running", "正在写入", os.Getpid()); err != nil {
		t.Fatal(err)
	}
	statusPath := filepath.Join(dir, "desktop-updates", "status.json")
	h := openWithoutDeleteShare(t, statusPath)
	go func() {
		time.Sleep(150 * time.Millisecond)
		_ = windows.CloseHandle(h)
	}()
	if err := setDesktopProgress(dir, "v2.2.28", "succeeded", "更新已完成", 0); err != nil {
		t.Fatalf("并发读取导致共享冲突时未通过重试完成 status.json 写入：%v", err)
	}
	s := core.Settings{DataDir: dir, RequestDesktopShutdown: func() {}}
	if !windows.GetCurrentProcessToken().IsElevated() {
		if got := inspectPanelUpdate(s); got.State != "succeeded" || got.Message != "更新已完成" {
			t.Fatalf("写入后的更新状态不符：%+v", got)
		}
		// 并发高频读写压力验证：不因 Windows 原子重命名冲突报错。
		var wg sync.WaitGroup
		errCh := make(chan error, 64)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for j := 0; j < 25; j++ {
					got := inspectPanelUpdate(s)
					if !got.Supported {
						errCh <- os.ErrPermission
						return
					}
				}
			}()
		}
		for j := 0; j < 20; j++ {
			if err := setDesktopProgress(dir, "v2.2.28", "succeeded", "并发校验", 0); err != nil {
				errCh <- err
				break
			}
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			t.Fatalf("高频读写 status.json 发生共享冲突失败：%v", err)
		}
		// 验证损坏的 status.json 不会永久锁死桌面自更新能力。
		if err := os.WriteFile(statusPath, []byte("{corrupt"), 0600); err != nil {
			t.Fatal(err)
		}
		got := inspectPanelUpdate(s)
		if !got.Supported || got.State != "failed" {
			t.Fatalf("损坏的状态文件不应锁死更新入口：%+v", got)
		}
	}
}

func TestInspectPanelUpdateNormalizesQueuedAndUnknownStates(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("提升权限环境下桌面自更新默认禁用")
	}
	dir := t.TempDir()
	root := filepath.Join(dir, "desktop-updates")
	if err := os.MkdirAll(root, 0700); err != nil {
		t.Fatal(err)
	}
	statusPath := filepath.Join(root, "status.json")
	s := core.Settings{DataDir: dir, RequestDesktopShutdown: func() {}}

	cases := []struct {
		name      string
		raw       string
		wantState string
	}{
		{name: "queued-degrades-to-failed", raw: `{"State":"queued","Tag":"v2.2.30","Message":"排队中"}`, wantState: "failed"},
		{name: "unknown-enum-degrades-to-failed", raw: `{"State":"error","Tag":"v2.2.30","Message":"未知"}`, wantState: "failed"},
		{name: "empty-normalizes-to-idle", raw: `{"State":"","Tag":"","Message":""}`, wantState: "idle"},
		{name: "succeeded-preserved", raw: `{"State":"succeeded","Tag":"v2.2.30","Message":"已完成"}`, wantState: "succeeded"},
		{name: "failed-preserved", raw: `{"State":"failed","Tag":"v2.2.30","Message":"上次失败"}`, wantState: "failed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(statusPath, []byte(tc.raw), 0600); err != nil {
				t.Fatal(err)
			}
			got := inspectPanelUpdate(s)
			if !got.Supported || got.State != tc.wantState {
				t.Fatalf("用例 %s 状态不符：got=%+v wantState=%q", tc.name, got, tc.wantState)
			}
		})
	}
}

func TestEnqueueDesktopUpdateLifecycleShutdownAndWriteFailureRecovery(t *testing.T) {
	if windows.GetCurrentProcessToken().IsElevated() {
		t.Skip("提升权限环境下桌面自更新默认禁用")
	}
	origStage := stageDesktopUpdateFn
	origSet := setDesktopProgressFn
	t.Cleanup(func() {
		stageDesktopUpdateFn = origStage
		setDesktopProgressFn = origSet
		BindDesktopUpdateLifecycle(context.Background())
		ShutdownDesktopUpdates(time.Second)
	})

	// 1. 验证后台自更新协程纳入可控停机生命周期：触发 ShutdownDesktopUpdates 后立即收到取消并有序退出。
	t.Run("shutdown-cancels-and-drains-worker", func(t *testing.T) {
		dir := t.TempDir()
		s := core.Settings{DataDir: dir, RequestDesktopShutdown: func() {}}
		lifeCtx, lifeCancel := context.WithCancel(context.Background())
		defer lifeCancel()
		BindDesktopUpdateLifecycle(lifeCtx)

		started := make(chan struct{})
		canceled := make(chan struct{})
		stageDesktopUpdateFn = func(ctx context.Context, _ core.Settings, _ *db.Store, _ string) error {
			close(started)
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		}
		setDesktopProgressFn = setDesktopProgressWithOptions

		if err := enqueuePanelUpdate(context.Background(), s, nil, "v2.2.99"); err != nil {
			t.Fatalf("入队桌面更新失败：%v", err)
		}
		<-started
		if got := inspectPanelUpdate(s); got.State != "running" {
			t.Fatalf("下载期间状态应为 running，实际 %+v", got)
		}
		if err := enqueuePanelUpdate(context.Background(), s, nil, "v2.2.99"); err == nil {
			t.Fatal("同目录已有下载任务运行时不应允许重复入队")
		}
		lifeCancel()
		ShutdownDesktopUpdates(2 * time.Second)
		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("停机后后台自更新协程未收到取消信号")
		}
		if got := inspectPanelUpdate(s); got.State != "failed" || !strings.Contains(got.Message, "已取消") {
			t.Fatalf("停机取消后状态未收敛为 failed：%+v", got)
		}
	})

	// 2. 验证写入失败态落盘失败时不会因同进程 PID 存活而永久卡死在 running，且保留真实错误并允许重试。
	t.Run("write-failure-does-not-stick-in-running", func(t *testing.T) {
		dir := t.TempDir()
		s := core.Settings{DataDir: dir, RequestDesktopShutdown: func() {}}
		BindDesktopUpdateLifecycle(context.Background())

		stageDesktopUpdateFn = func(context.Context, core.Settings, *db.Store, string) error {
			return errors.New("模拟下载网络中断")
		}
		setDesktopProgressFn = func(data, tag, state, msg string, pid int, inProcess bool) error {
			if state == "failed" {
				return errors.New("模拟磁盘满无法写入失败态")
			}
			return setDesktopProgressWithOptions(data, tag, state, msg, pid, inProcess)
		}
		if err := enqueuePanelUpdate(context.Background(), s, nil, "v2.2.99"); err != nil {
			t.Fatalf("入队失败：%v", err)
		}
		// 等待后台任务退出。
		deadline := time.Now().Add(2 * time.Second)
		for desktopUpdates.isActive(dir) && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
		if desktopUpdates.isActive(dir) {
			t.Fatal("失败的后台任务未注销活跃状态")
		}
		// 磁盘 status.json 此时仍为本进程 PID 的 running，但 inspectPanelUpdate 必须收敛为 failed 且保留真实原因。
		got := inspectPanelUpdate(s)
		if !got.Supported || got.State != "failed" || !strings.Contains(got.Message, "模拟下载网络中断") {
			t.Fatalf("写失败态落盘失败后仍卡死或丢失原因：%+v", got)
		}
		// 恢复落盘能力后，应可直接再次发起更新重试。
		done := make(chan struct{})
		setDesktopProgressFn = setDesktopProgressWithOptions
		stageDesktopUpdateFn = func(context.Context, core.Settings, *db.Store, string) error {
			defer close(done)
			return nil
		}
		if err := enqueuePanelUpdate(context.Background(), s, nil, "v2.2.99"); err != nil {
			t.Fatalf("收敛失败态后无法重新发起更新：%v", err)
		}
		<-done
	})
}
