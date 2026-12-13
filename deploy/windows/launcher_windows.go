package windowssetup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

// 只有用户在窗口中明确选择自有主机时才启动原生服务。
var ErrNativeDesktop = errors.New("用户选择原生面板")

const (
	missingWPFExitCode = 41
	nativeExitCode     = 42
)

func showDialog(message string, flags uint32) (int32, error) {
	text, err := windows.UTF16PtrFromString(message)
	if err != nil {
		return 0, err
	}
	title, _ := windows.UTF16PtrFromString("星穹算力台 · 启动器")
	return windows.MessageBox(0, text, title, flags|windows.MB_SETFOREGROUND)
}

// Run 从 Windows GUI 或普通桌面的命令行入口启动同一安装流程。
func Run(args []string, graphical bool) error {
	fs := flag.NewFlagSet("desktop-wsl2", flag.ContinueOnError)
	checkOnly := fs.Bool("check", false, "仅检查本机的 WSL2 环境")
	fs.BoolVar(&graphical, "gui", graphical, "打开图形安装窗口")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if fs.NArg() != 0 {
		return errors.New("用法：colab-nexus desktop-wsl2 [--check | --gui]")
	}
	if *checkOnly {
		graphical = false
	}
	err := runDesktopWSL2(*checkOnly, graphical)
	if err != nil && graphical && !errors.Is(err, ErrNativeDesktop) {
		_, _ = showDialog(err.Error(), windows.MB_OK|windows.MB_ICONERROR)
	}
	return err
}

func lockDesktopWSL2(dir string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(dir, "wsl2-install.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	err = windows.LockFileEx(windows.Handle(f.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if err != nil {
		f.Close()
		if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return nil, errors.New("另一个云卡窗口正在安装或运行。请使用原窗口显示的网址")
		}
		return nil, err
	}
	return f, nil
}

func runDesktopWSL2(checkOnly, graphical bool) error {
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return fmt.Errorf("获取当前 Windows 用户目录失败：%w", err)
	}
	if !checkOnly && !graphical {
		base := filepath.Join(local, "ColabNexus")
		if err := os.MkdirAll(base, 0700); err != nil {
			return err
		}
		lock, err := lockDesktopWSL2(base)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	dir, err := os.MkdirTemp(local, "ColabNexus-WSL2-")
	if err != nil {
		return fmt.Errorf("创建安装临时目录失败：%w", err)
	}
	defer os.RemoveAll(dir)
	cmd, err := desktopWSL2Process(dir, checkOnly, graphical)
	if err != nil {
		return err
	}
	if !graphical {
		cmd.Stdin = os.Stdin
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	}
	return launcherError(cmd.Run(), graphical)
}

func launcherError(err error, graphical bool) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return errors.New("找不到系统自带的 Windows PowerShell。请修复 Windows PowerShell 5.1 后重新打开启动器。")
	}
	if errors.Is(err, os.ErrPermission) {
		return errors.New("Windows 未允许启动 PowerShell。请联系设备管理员检查应用和脚本运行策略。")
	}
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		if exit.ExitCode() == 3010 {
			return errors.New("Windows 需要重新启动才能继续。请先保存工作，重启电脑，再次打开云卡安装入口")
		}
		if graphical {
			switch exit.ExitCode() {
			case nativeExitCode:
				return ErrNativeDesktop
			case missingWPFExitCode:
				return errors.New("无法加载 Windows 图形组件 WPF。请通过 Windows 更新修复系统自带的 .NET Framework，或联系设备管理员。")
			default:
				return fmt.Errorf("图形启动器异常退出（代码 %d）。请检查 Windows PowerShell 5.1 和脚本运行策略，或联系设备管理员。", exit.ExitCode())
			}
		}
	}
	return fmt.Errorf("Windows PowerShell 未能完成启动流程：%w", err)
}

// 原生模式也显示状态窗口。窗口退出时停止当前进程，程序自更新时反向关闭窗口。
func ShowNativePanel(ctx context.Context, url string, stop context.CancelFunc, noBrowser bool) {
	defer stop()
	if err := showNativePanel(ctx, url, noBrowser); err != nil && ctx.Err() == nil {
		_, _ = showDialog("自有主机面板窗口无法启动。请确认 Windows PowerShell 和图形组件可用。", windows.MB_OK|windows.MB_ICONERROR)
	}
}

func showNativePanel(ctx context.Context, url string, noBrowser bool) error {
	const prefix = "http://127.0.0.1:"
	port, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(url, prefix), "/"), 10, 16)
	if err != nil || port == 0 || url != prefix+strconv.FormatUint(port, 10)+"/" {
		return errors.New("原生面板地址无效")
	}
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp(local, "ColabNexus-Desktop-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	cmd, err := desktopWSL2Process(dir, false, true)
	if err != nil {
		return err
	}
	window := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	window.Args = append(window.Args, "-NativeAddress", url)
	if noBrowser {
		window.Args = append(window.Args, "-NoAutoOpen")
	}
	window.Dir, window.SysProcAttr = cmd.Dir, cmd.SysProcAttr
	return window.Run()
}

func desktopWSL2Process(dir string, checkOnly, graphical bool) (*exec.Cmd, error) {
	for _, name := range []string{"install-wsl2.ps1", "install-wsl2-guest.sh", "wsl2-window.ps1"} {
		data, err := Scripts.ReadFile(name)
		if err != nil {
			return nil, err
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0600); err != nil {
			return nil, fmt.Errorf("写入安装脚本失败：%w", err)
		}
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, fmt.Errorf("获取 Windows 系统目录失败：%w", err)
	}
	// RemoteSigned 只设置子进程策略，组策略仍由 Windows 执行。
	args := []string{"-NoLogo", "-NoProfile", "-ExecutionPolicy", "RemoteSigned"}
	if graphical {
		args = append(args, "-STA", "-File", filepath.Join(dir, "wsl2-window.ps1"))
	} else {
		args = append(args, "-File", filepath.Join(dir, "install-wsl2.ps1"))
		if checkOnly {
			args = append(args, "-CheckOnly")
		}
	}
	cmd := exec.Command(filepath.Join(sys, "WindowsPowerShell", "v1.0", "powershell.exe"), args...)
	cmd.Dir = dir
	if graphical || checkOnly {
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW}
	}
	return cmd, nil
}
