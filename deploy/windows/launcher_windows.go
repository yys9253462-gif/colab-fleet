package windowssetup

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
)

// 只有用户在窗口中明确选择自有主机时才启动原生服务。
var ErrNativeDesktop = errors.New("用户选择原生面板")

// ErrDesktopUpdating 表示桌面更新助手正独占持有 desktop.lock 执行程序替换，重复启动必须立即避让退出。
var ErrDesktopUpdating = errors.New("桌面版正在安装更新，请稍候片刻后再打开")

const (
	missingWPFExitCode        = 41
	nativeExitCode            = 42
	desktopUpdatingLockMarker = "updating-0000-0000-0000-000000000000"
	runtimeStaleGrace         = 60 * time.Second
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
	if err != nil && graphical && !errors.Is(err, ErrNativeDesktop) && !errors.Is(err, ErrDesktopUpdating) {
		_, _ = showDialog(err.Error(), windows.MB_OK|windows.MB_ICONERROR)
	}
	return err
}

// resolveLocalAppDataDir 与 cmd/colab-nexus 的 os.UserCacheDir() 保持同一读取口径：
// 优先读取非空环境变量 LOCALAPPDATA，缺失时回退至系统已知目录 FOLDERID_LocalAppData。
func resolveLocalAppDataDir() (string, error) {
	if raw := strings.TrimSpace(os.Getenv("LOCALAPPDATA")); raw != "" {
		if abs, err := filepath.Abs(raw); err == nil {
			return abs, nil
		}
		return raw, nil
	}
	return windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
}

// resolveDesktopDataDir 定位原生桌面实例使用的数据目录（与 runDesktop 保持一致）。
func resolveDesktopDataDir(localAppData string) string {
	if custom := strings.TrimSpace(os.Getenv("COLAB_NEXUS_DATA_DIR")); custom != "" {
		if abs, err := filepath.Abs(custom); err == nil {
			return abs
		}
		return custom
	}
	dataDir := filepath.Join(localAppData, "ColabNexus", "data")
	if abs, err := filepath.Abs(dataDir); err == nil {
		return abs
	}
	return dataDir
}

func isRuntimeTempDirName(name string) bool {
	return strings.HasPrefix(name, "ColabNexus-WSL2-") || strings.HasPrefix(name, "ColabNexus-Desktop-")
}

// cleanupStaleRuntimeDirs 在启动时清理先前强杀或断电遗留的非活跃临时脚本目录，同时避让正在运行的并发实例。
func cleanupStaleRuntimeDirs(runtimeBase string) {
	entries, err := os.ReadDir(runtimeBase)
	if err != nil {
		return
	}
	now := time.Now()
	for _, entry := range entries {
		name := entry.Name()
		if !isRuntimeTempDirName(name) || !entry.IsDir() {
			continue
		}
		full := filepath.Join(runtimeBase, name)
		info, err := os.Lstat(full)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		lockPath := filepath.Join(full, "runtime.lock")
		lockFile, err := os.OpenFile(lockPath, os.O_RDWR, 0600)
		if err == nil {
			lockErr := windows.LockFileEx(
				windows.Handle(lockFile.Fd()),
				windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
				0, 1, 0, new(windows.Overlapped),
			)
			if lockErr != nil {
				_ = lockFile.Close()
				continue
			}
			_ = windows.UnlockFileEx(windows.Handle(lockFile.Fd()), 0, 1, 0, new(windows.Overlapped))
			_ = lockFile.Close()
			_ = os.RemoveAll(full)
			continue
		}
		if errors.Is(err, os.ErrNotExist) && now.Sub(info.ModTime()) >= runtimeStaleGrace {
			_ = os.RemoveAll(full)
		}
	}
}

// createExclusiveRuntimeLock 使用 Win32 CreateFile 零共享模式（dwShareMode=0）原子创建并独占锁定 runtime.lock，
// 消除 OpenFile 与 LockFileEx 之间的无锁间隙，防止并发实例启动清理误删正在初始化的运行目录。
func createExclusiveRuntimeLock(lockPath string) (*os.File, error) {
	p, err := windows.UTF16PtrFromString(lockPath)
	if err != nil {
		return nil, err
	}
	handle, err := windows.CreateFile(
		p,
		windows.GENERIC_READ|windows.GENERIC_WRITE,
		0, // 零共享：创建句柄瞬间即阻止其他进程打开该锁文件
		nil,
		windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_NORMAL,
		0,
	)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(handle), lockPath), nil
}

func prepareRuntimeDir(local, prefix string) (string, func(), error) {
	runtimeBase := filepath.Join(local, "ColabNexus", "runtime")
	if err := os.MkdirAll(runtimeBase, 0700); err != nil {
		return "", nil, fmt.Errorf("创建运行时临时根目录失败：%w", err)
	}
	cleanupStaleRuntimeDirs(runtimeBase)
	dir, err := os.MkdirTemp(runtimeBase, prefix)
	if err != nil {
		return "", nil, fmt.Errorf("创建安装临时目录失败：%w", err)
	}
	lockFile, err := createExclusiveRuntimeLock(filepath.Join(dir, "runtime.lock"))
	if err != nil {
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("创建并独占锁定运行时临时锁文件失败：%w", err)
	}
	if err := windows.LockFileEx(
		windows.Handle(lockFile.Fd()),
		windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, new(windows.Overlapped),
	); err != nil {
		_ = lockFile.Close()
		_ = os.RemoveAll(dir)
		return "", nil, fmt.Errorf("锁定运行时临时目录失败：%w", err)
	}
	cleanup := func() {
		_ = lockFile.Close()
		_ = os.RemoveAll(dir)
	}
	return dir, cleanup, nil
}

// isDesktopUpdating 只读无创检测指定数据目录是否正在被更新助手持锁替换可执行文件。
// 绝不新建目录或锁文件，且要求同时满足“首字节被独占锁定”与“偏移 1 匹配更新中标记”，避免残留文件误判。
func isDesktopUpdating(dataDir string) bool {
	if strings.TrimSpace(dataDir) == "" {
		return false
	}
	lock, err := os.Open(filepath.Join(dataDir, "desktop.lock"))
	if err != nil {
		return false
	}
	defer lock.Close()
	err = windows.LockFileEx(
		windows.Handle(lock.Fd()),
		windows.LOCKFILE_FAIL_IMMEDIATELY,
		0, 1, 0, new(windows.Overlapped),
	)
	if err == nil {
		_ = windows.UnlockFileEx(windows.Handle(lock.Fd()), 0, 1, 0, new(windows.Overlapped))
		return false
	}
	if !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		return false
	}
	var stored [len(desktopUpdatingLockMarker)]byte
	n, readErr := lock.ReadAt(stored[:], 1)
	return readErr == nil && n == len(stored) && string(stored[:]) == desktopUpdatingLockMarker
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
	local, err := resolveLocalAppDataDir()
	if err != nil {
		return fmt.Errorf("获取当前 Windows 用户目录失败：%w", err)
	}
	if !checkOnly {
		// 更新助手正在换包期间，双击启动器不得拉起 PowerShell 窗口或长期锁定目标 .exe 映像。
		if isDesktopUpdating(resolveDesktopDataDir(local)) {
			return ErrDesktopUpdating
		}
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
	dir, cleanupDir, err := prepareRuntimeDir(local, "ColabNexus-WSL2-")
	if err != nil {
		return err
	}
	defer cleanupDir()
	cmd, err := desktopWSL2Process(dir, checkOnly, graphical)
	if err != nil {
		return err
	}
	if graphical {
		if dataDir := resolveDesktopDataDir(local); dataDir != "" {
			cmd.Args = append(cmd.Args, "-DataDir", dataDir)
		}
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

// ShowNativePanel 显示原生模式状态窗口。仅当用户主动关闭已打开的窗口时停止后台服务；
// 若受限环境（如精简版缺失 WPF 或脚本策略限制）导致窗口或浏览器无法拉起，绝不倒逼健康后台服务自杀。
func ShowNativePanel(ctx context.Context, url, dataDir string, stop context.CancelFunc, noBrowser bool) {
	runNativePanelWindow(ctx, url, dataDir, stop, noBrowser, showNativePanel, openNativeBrowserURL, showDialog)
}

func runNativePanelWindow(
	ctx context.Context,
	url, dataDir string,
	stop context.CancelFunc,
	noBrowser bool,
	launcher func(context.Context, string, string, bool) error,
	fallbackOpen func(string) error,
	notify func(string, uint32) (int32, error),
) {
	err := launcher(ctx, url, dataDir, noBrowser)
	if err == nil {
		// 窗口成功展示后由用户主动关闭退出，按预期优雅停止原生后台服务。
		if ctx.Err() == nil && stop != nil {
			stop()
		}
		return
	}
	if ctx.Err() != nil {
		return
	}
	// 状态窗口拉起失败时保留后台服务继续运行，绝不因图形层故障杀死刚启动或刚自更新成功的本机面板。
	log.Printf("自有主机面板状态窗口未能启动（%v），后台服务将继续在 %s 运行。", err, url)
	if noBrowser {
		return
	}
	if fallbackOpen != nil && fallbackOpen(url) == nil {
		return
	}
	if notify != nil {
		_, _ = notify("自有主机面板状态窗口无法启动，但后台服务已在 "+url+" 正常运行。请复制并在浏览器中访问该地址。", windows.MB_OK|windows.MB_ICONWARNING)
	}
}

func openNativeBrowserURL(url string) error {
	target, err := windows.UTF16PtrFromString(url)
	if err != nil {
		return err
	}
	return windows.ShellExecute(0, nil, target, nil, nil, windows.SW_SHOWNORMAL)
}

func showNativePanel(ctx context.Context, url, dataDir string, noBrowser bool) error {
	const prefix = "http://127.0.0.1:"
	port, err := strconv.ParseUint(strings.TrimSuffix(strings.TrimPrefix(url, prefix), "/"), 10, 16)
	if err != nil || port == 0 || url != prefix+strconv.FormatUint(port, 10)+"/" {
		return errors.New("原生面板地址无效")
	}
	local, err := resolveLocalAppDataDir()
	if err != nil {
		return err
	}
	dir, cleanupDir, err := prepareRuntimeDir(local, "ColabNexus-Desktop-")
	if err != nil {
		return err
	}
	defer cleanupDir()
	cmd, err := desktopWSL2Process(dir, false, true)
	if err != nil {
		return err
	}
	window := exec.CommandContext(ctx, cmd.Path, cmd.Args[1:]...)
	window.Args = append(window.Args, "-NativeAddress", url)
	if dataDir != "" {
		window.Args = append(window.Args, "-DataDir", dataDir)
	}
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
