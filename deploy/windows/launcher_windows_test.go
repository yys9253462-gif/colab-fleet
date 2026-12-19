package windowssetup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func TestDesktopWSL2GUIUsesHiddenConsoleAndSTA(t *testing.T) {
	dir := t.TempDir()
	cmd, err := desktopWSL2Process(dir, false, true)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.SysProcAttr == nil || cmd.SysProcAttr.CreationFlags&windows.CREATE_NO_WINDOW == 0 ||
		!slices.Contains(cmd.Args, "-STA") || cmd.Args[len(cmd.Args)-1] != filepath.Join(dir, "wsl2-window.ps1") {
		t.Fatalf("图形模式没有使用独立 STA 窗口或仍然会创建终端：%v", cmd.Args)
	}
	if _, err := os.Stat(filepath.Join(dir, "wsl2-window.ps1")); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopWSL2GUIReportsMissingWPF(t *testing.T) {
	dir := t.TempDir()
	cmd, err := desktopWSL2Process(dir, false, true)
	if err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "wsl2-window.ps1")
	body, err := os.ReadFile(script)
	if err != nil {
		t.Fatal(err)
	}
	// 模拟精简版缺少 WPF。即使异常处理意外吞错，也不能运行安装或显示实际窗口。
	prefix, _, ok := bytes.Cut(body, []byte("$layout = @'"))
	if !ok || !bytes.Contains(prefix, []byte("Add-Type -AssemblyName PresentationFramework")) {
		t.Fatal("找不到图形依赖加载入口")
	}
	prefix = bytes.Replace(prefix, []byte("Add-Type -AssemblyName PresentationFramework"), []byte("Add-Type -AssemblyName NexusMissingFrameworkFixture"), 1)
	if err := os.WriteFile(script, append(prefix, []byte("\nexit 0\n")...), 0600); err != nil {
		t.Fatal(err)
	}
	var exit *exec.ExitError
	err = cmd.Run()
	if !errors.As(err, &exit) || exit.ExitCode() != 41 {
		t.Fatalf("WPF 不可用时应向启动器返回独立的错误码 41，实际 %v", err)
	}
	if hint := launcherError(err, true); hint == nil || !strings.Contains(hint.Error(), "WPF") || !strings.Contains(hint.Error(), ".NET Framework") {
		t.Fatalf("缺失 WPF 时未指出应修复的组件：%v", hint)
	}
}

func TestDesktopWSL2GUIReportsMissingPowerShell(t *testing.T) {
	err := exec.Command(filepath.Join(t.TempDir(), "powershell.exe")).Run()
	if msg := launcherError(err, true); msg == nil || !strings.Contains(msg.Error(), "Windows PowerShell 5.1") {
		t.Fatalf("系统 PowerShell 缺失时未提供恢复提示：%v", msg)
	}
	if msg := launcherError(windows.ERROR_ACCESS_DENIED, true); msg == nil || !strings.Contains(msg.Error(), "策略") {
		t.Fatalf("系统阻止进程运行时未提供策略提示：%v", msg)
	}
}

func TestDesktopWSL2CheckUsesEmbeddedFilesAndSystemPowerShell(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", dir)
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		t.Fatal(err)
	}
	cmd, err := desktopWSL2Process(dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	if cmd.Path != filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe") ||
		cmd.Dir != dir || !slices.Equal(cmd.Args[len(cmd.Args)-3:], []string{"-File", filepath.Join(dir, "install-wsl2.ps1"), "-CheckOnly"}) {
		t.Fatalf("诊断模式没有调用系统 PowerShell 或未指定只读检查：%v", cmd.Args)
	}
	for _, name := range []string{"install-wsl2.ps1", "install-wsl2-guest.sh"} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		want, err := Scripts.ReadFile(name)
		if err != nil || len(got) == 0 || !bytes.Equal(got, want) {
			t.Fatalf("临时脚本 %s 与内嵌脚本不一致：%v", name, err)
		}
	}
}

func TestDesktopWSL2ConcurrentInstallAndRetry(t *testing.T) {
	dir := t.TempDir()
	first, err := lockDesktopWSL2(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	if second, err := lockDesktopWSL2(dir); err == nil {
		second.Close()
		t.Fatal("并发启动没有被拦截")
	}
	first.Close()
	retry, err := lockDesktopWSL2(dir)
	if err != nil {
		t.Fatalf("上次退出后无法重试：%v", err)
	}
	retry.Close()
}

// 用上一版 Go 启动器使用的 LockFileEx 锁，实际调用图形窗口的加锁函数。
func TestGraphicalWindowHonorsConsoleInstallerLock(t *testing.T) {
	dir := t.TempDir()
	cmd, err := desktopWSL2Process(dir, true, false)
	if err != nil {
		t.Fatal(err)
	}
	consoleLock, err := lockDesktopWSL2(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { consoleLock.Close() })
	check := func() error {
		// 只加载窗口的锁函数，不创建窗口或执行工作进程。
		const verify = `$ErrorActionPreference = 'Stop'
$ast = [Management.Automation.Language.Parser]::ParseFile($env:NEXUS_QA_WINDOW,[ref]$null,[ref]$null)
$f = $ast.Find({ param($n) $n -is [Management.Automation.Language.FunctionDefinitionAst] -and $n.Name -eq 'Acquire-InstallLock' },$true)
. ([scriptblock]::Create($f.Extent.Text))
$stream = Acquire-InstallLock $env:NEXUS_QA_LOCK
if ($null -eq $stream) { exit 23 }
$stream.Dispose()`
		ps := exec.Command(cmd.Path, "-NoProfile", "-NonInteractive", "-Command", verify)
		ps.Env = append(os.Environ(), "NEXUS_QA_WINDOW="+filepath.Join(dir, "wsl2-window.ps1"),
			"NEXUS_QA_LOCK="+filepath.Join(dir, "wsl2-install.lock"))
		return ps.Run()
	}
	var busy *exec.ExitError
	if err := check(); !errors.As(err, &busy) || busy.ExitCode() != 23 {
		t.Fatalf("图形窗口应识别已有控制台锁：%v", err)
	}
	if err := consoleLock.Close(); err != nil {
		t.Fatal(err)
	}
	if err := check(); err != nil {
		t.Fatalf("旧窗口释放锁后应允许重试：%v", err)
	}
}

func TestRunDesktopWSL2YieldsDuringDesktopUpdateLock(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, "desktop.lock")
	holder, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.LockFileEx(windows.Handle(holder.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		holder.Close()
		t.Fatal(err)
	}
	if _, err = holder.WriteAt([]byte(desktopUpdatingLockMarker), 1); err != nil {
		holder.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	t.Setenv("COLAB_NEXUS_DATA_DIR", dir)

	start := time.Now()
	if err := Run(nil, true); !errors.Is(err, ErrDesktopUpdating) {
		t.Fatalf("更新锁持有期间 Run(nil, true) 未立即避让：%v", err)
	}
	if elapsed := time.Since(start); elapsed > 500*time.Millisecond {
		t.Fatalf("Run(nil, true) 避让耗时过长（%v），会阻塞程序替换", elapsed)
	}
	if err := holder.Close(); err != nil {
		t.Fatal(err)
	}
	if isDesktopUpdating(dir) {
		t.Fatal("排他锁已释放，残留标记不应继续被判为更新中")
	}
}

func TestRunNativePanelWindowFailureDoesNotKillService(t *testing.T) {
	const panelURL = "http://127.0.0.1:18765/"
	const dataDir = `C:\temp\custom-data`

	// 1. 状态窗口正常展示后由用户关闭（launcher 返回 nil）：必须触发 stop() 优雅退出后台服务。
	t.Run("normal-close-stops-service", func(t *testing.T) {
		stopped := 0
		var gotDataDir string
		runNativePanelWindow(
			context.Background(),
			panelURL,
			dataDir,
			func() { stopped++ },
			false,
			func(_ context.Context, _ string, dir string, _ bool) error {
				gotDataDir = dir
				return nil
			},
			func(string) error { t.Fatal("正常关闭不应回退打开浏览器"); return nil },
			func(string, uint32) (int32, error) { t.Fatal("正常关闭不应弹窗"); return 0, nil },
		)
		if stopped != 1 || gotDataDir != dataDir {
			t.Fatalf("正常关闭状态窗后未停止服务或未传递数据目录：stopped=%d dir=%q", stopped, gotDataDir)
		}
	})

	// 2. 状态窗口拉起失败但默认浏览器可打开：绝不停止后台服务，也不弹阻塞错误框。
	t.Run("window-failed-browser-fallback-keeps-service", func(t *testing.T) {
		stopped, opened, notified := 0, 0, 0
		runNativePanelWindow(
			context.Background(),
			panelURL,
			dataDir,
			func() { stopped++ },
			false,
			func(context.Context, string, string, bool) error { return errors.New("缺失 WPF") },
			func(u string) error {
				if u != panelURL {
					t.Fatalf("浏览器回退地址不符：%q", u)
				}
				opened++
				return nil
			},
			func(string, uint32) (int32, error) { notified++; return 0, nil },
		)
		if stopped != 0 || opened != 1 || notified != 0 {
			t.Fatalf("窗口拉起失败回退浏览器后行为异常：stopped=%d opened=%d notified=%d", stopped, opened, notified)
		}
	})

	// 3. 状态窗口与默认浏览器双双失败：仍绝不杀后台服务，改为给出带访问地址的非破坏提示。
	t.Run("window-and-browser-failed-keeps-service", func(t *testing.T) {
		stopped, notified := 0, 0
		var msg string
		runNativePanelWindow(
			context.Background(),
			panelURL,
			dataDir,
			func() { stopped++ },
			false,
			func(context.Context, string, string, bool) error { return errors.New("策略拦截") },
			func(string) error { return errors.New("无默认浏览器") },
			func(text string, _ uint32) (int32, error) {
				notified++
				msg = text
				return 0, nil
			},
		)
		if stopped != 0 || notified != 1 || !strings.Contains(msg, panelURL) {
			t.Fatalf("双失败场景不得停服且应提示服务地址：stopped=%d notified=%d msg=%q", stopped, notified, msg)
		}
	})

	// 4. 自更新后台恢复模式（noBrowser=true）下拉窗失败：不杀服务、不重开浏览器、不弹阻塞窗。
	t.Run("resume-no-browser-failed-silent-keeps-service", func(t *testing.T) {
		stopped, opened, notified := 0, 0, 0
		runNativePanelWindow(
			context.Background(),
			panelURL,
			dataDir,
			func() { stopped++ },
			true,
			func(context.Context, string, string, bool) error { return errors.New("无图形会话") },
			func(string) error { opened++; return nil },
			func(string, uint32) (int32, error) { notified++; return 0, nil },
		)
		if stopped != 0 || opened != 0 || notified != 0 {
			t.Fatalf("静默恢复下拉窗失败不应停服或弹窗：stopped=%d opened=%d notified=%d", stopped, opened, notified)
		}
	})
}

func TestResolveLocalAppDataDirAlignsWithUserCacheDir(t *testing.T) {
	custom := filepath.Join(t.TempDir(), "portable-local")
	t.Setenv("LOCALAPPDATA", custom)
	t.Setenv("COLAB_NEXUS_DATA_DIR", "")

	gotLocal, err := resolveLocalAppDataDir()
	if err != nil {
		t.Fatal(err)
	}
	wantCache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.EqualFold(gotLocal, wantCache) {
		t.Fatalf("覆写 LOCALAPPDATA 后与 os.UserCacheDir() 不一致：got=%q want=%q", gotLocal, wantCache)
	}
	gotData := resolveDesktopDataDir(gotLocal)
	wantData := filepath.Join(wantCache, "ColabNexus", "data")
	if !strings.EqualFold(gotData, wantData) {
		t.Fatalf("默认数据目录未对齐：got=%q want=%q", gotData, wantData)
	}

	// 验证仅覆写 LOCALAPPDATA（未设 COLAB_NEXUS_DATA_DIR）时，更新锁探测仍能精准命中并避让。
	if err := os.MkdirAll(gotData, 0700); err != nil {
		t.Fatal(err)
	}
	holder, err := os.OpenFile(filepath.Join(gotData, "desktop.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.LockFileEx(windows.Handle(holder.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped)); err != nil {
		holder.Close()
		t.Fatal(err)
	}
	if _, err := holder.WriteAt([]byte(desktopUpdatingLockMarker), 1); err != nil {
		holder.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	if err := Run(nil, true); !errors.Is(err, ErrDesktopUpdating) {
		t.Fatalf("覆写 LOCALAPPDATA 下未探测到桌面更新锁：%v", err)
	}
}

func TestPrepareRuntimeDirConvergesAndCleansStaleOnly(t *testing.T) {
	local := t.TempDir()
	runtimeBase := filepath.Join(local, "ColabNexus", "runtime")
	if err := os.MkdirAll(runtimeBase, 0700); err != nil {
		t.Fatal(err)
	}

	// 1. 已释放锁的强杀残留目录应被启动清理回收。
	staleLocked := filepath.Join(runtimeBase, "ColabNexus-WSL2-crashed")
	if err := os.MkdirAll(staleLocked, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleLocked, "runtime.lock"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(staleLocked, "install-wsl2.ps1"), []byte("stale"), 0600); err != nil {
		t.Fatal(err)
	}

	// 2. 无锁文件但超过宽限期（60 秒）的陈旧目录应被回收。
	staleOld := filepath.Join(runtimeBase, "ColabNexus-Desktop-old")
	if err := os.MkdirAll(staleOld, 0700); err != nil {
		t.Fatal(err)
	}
	oldTime := time.Now().Add(-2 * time.Minute)
	if err := os.Chtimes(staleOld, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 3. 无关用户目录必须保留。
	unrelated := filepath.Join(runtimeBase, "custom-keep")
	if err := os.MkdirAll(unrelated, 0700); err != nil {
		t.Fatal(err)
	}

	// 4. 仍在活跃持锁的并发实例目录绝不能被误删。
	activeDir, activeCleanup, err := prepareRuntimeDir(local, "ColabNexus-Desktop-")
	if err != nil {
		t.Fatal(err)
	}
	defer activeCleanup()
	if filepath.Dir(activeDir) != runtimeBase {
		t.Fatalf("运行时目录未收敛至 ColabNexus\\runtime：%q", activeDir)
	}

	// 第二个实例启动时应清理两个残留目录，同时保留 activeDir 和 unrelated。
	secondDir, secondCleanup, err := prepareRuntimeDir(local, "ColabNexus-WSL2-")
	if err != nil {
		t.Fatal(err)
	}
	defer secondCleanup()
	if filepath.Dir(secondDir) != runtimeBase {
		t.Fatalf("第二个运行时目录未收敛至 ColabNexus\\runtime：%q", secondDir)
	}
	if _, err := os.Stat(staleLocked); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("未清理已释放锁的残留目录：%v", err)
	}
	if _, err := os.Stat(staleOld); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("未清理超龄无锁残留目录：%v", err)
	}
	if _, err := os.Stat(activeDir); err != nil {
		t.Fatalf("误删正在活跃持锁的并发运行时目录：%v", err)
	}
	if _, err := os.Stat(unrelated); err != nil {
		t.Fatalf("误删 runtime 下无关目录：%v", err)
	}

	secondCleanup()
	if _, err := os.Stat(secondDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("正常退出清理未删除本次运行时目录：%v", err)
	}
}

func TestS62RuntimeStaleGraceAndZeroShareLock(t *testing.T) {
	if runtimeStaleGrace < 60*time.Second {
		t.Fatalf("runtimeStaleGrace 应放宽至至少 60 秒以防杀软扫描误删，当前 %v", runtimeStaleGrace)
	}
	local := t.TempDir()
	runtimeBase := filepath.Join(local, "ColabNexus", "runtime")
	if err := os.MkdirAll(runtimeBase, 0700); err != nil {
		t.Fatal(err)
	}
	// 30 秒前创建的无锁目录在 60 秒宽限期内不得被误删。
	recentNoLock := filepath.Join(runtimeBase, "ColabNexus-WSL2-recent")
	if err := os.MkdirAll(recentNoLock, 0700); err != nil {
		t.Fatal(err)
	}
	recentTime := time.Now().Add(-30 * time.Second)
	if err := os.Chtimes(recentNoLock, recentTime, recentTime); err != nil {
		t.Fatal(err)
	}
	activeDir, cleanup, err := prepareRuntimeDir(local, "ColabNexus-WSL2-")
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if _, err := os.Stat(recentNoLock); err != nil {
		t.Fatalf("30 秒内处于宽限期的无锁目录被误删：%v", err)
	}
	// 原子零共享锁：其他进程在持锁期间连 OpenFile 打开 runtime.lock 都必须失败（无 LockFileEx 前间隙）。
	if f, openErr := os.OpenFile(filepath.Join(activeDir, "runtime.lock"), os.O_RDWR, 0600); openErr == nil {
		_ = f.Close()
		t.Fatal("runtime.lock 未使用零共享独占创建，并发实例仍可打开并触发竞态清理")
	}
}
