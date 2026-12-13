package app

import (
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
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
