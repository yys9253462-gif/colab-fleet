package windowssetup

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
