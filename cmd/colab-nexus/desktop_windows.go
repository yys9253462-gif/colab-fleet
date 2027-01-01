package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	windowssetup "github.com/yys9253462-gif/colab-nexus-v2/deploy/windows"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/app"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"golang.org/x/sys/windows"
)

const desktopCLIUsage = `
Windows 启动方式：
  无参数                 打开图形启动器，自动检查 WSL2 云卡环境
  --check                只检查 WSL2 环境
  desktop                打开原生自有主机面板（--no-browser 静默运行）
  desktop-wsl2           安装或打开 WSL2 云卡面板（--gui 图形窗口，--check 只检查环境）
`

func handleDesktopLaunch(args []string) (bool, error) {
	if len(args) > 0 {
		attachCommandConsole()
	}
	return dispatchDesktopLaunch(args, windowssetup.Run, startNativeDesktop, app.ApplyDesktopUpdate)
}

// resolveDesktopDataDir 统一解析原生桌面实例使用的数据目录（优先 COLAB_NEXUS_DATA_DIR，否则回退用户缓存目录）。
func resolveDesktopDataDir() (string, error) {
	dataDir := strings.TrimSpace(os.Getenv("COLAB_NEXUS_DATA_DIR"))
	if dataDir == "" {
		base, err := os.UserCacheDir()
		if err != nil {
			return "", fmt.Errorf("获取本机用户目录失败：%w", err)
		}
		dataDir = filepath.Join(base, "ColabNexus", "data")
	}
	return filepath.Abs(dataDir)
}

// isReadOnlyLauncherOptions 判断启动器参数是否仅用于只读体检或输出帮助信息。
func isReadOnlyLauncherOptions(options []string) bool {
	for _, arg := range options {
		switch arg {
		case "--check", "-check", "--help", "-help", "-h":
			return true
		}
	}
	return false
}

// isDesktopUpdatingInCurrentEnv 无创探测当前数据目录是否正被桌面更新助手持锁换包。
func isDesktopUpdatingInCurrentEnv() bool {
	dataDir, err := resolveDesktopDataDir()
	if err != nil {
		return false
	}
	return isDesktopUpdatingInDir(dataDir)
}

// 参数决定入口，不依赖浏览器、资源管理器或下载后的文件名。
func dispatchDesktopLaunch(args []string, setup func([]string, bool) error, native func(bool) error, update func([]string) error) (bool, error) {
	launch := func(options []string, graphical bool) (bool, error) {
		// Windows 默认双击（无参数）及图形启动入口在拉起 PowerShell 安装窗并锁死程序映像前，
		// 必须先探测 desktop.lock 更新中标记并毫秒级避让退出，防止击穿 10 秒换包窗口或误入云卡安装流。
		if !isReadOnlyLauncherOptions(options) && isDesktopUpdatingInCurrentEnv() {
			log.Printf("桌面版正在安装更新，本次重复启动已立即避让退出。")
			return true, errDesktopUpdating
		}
		err := setup(options, graphical)
		if errors.Is(err, windowssetup.ErrDesktopUpdating) {
			return true, errDesktopUpdating
		}
		if errors.Is(err, windowssetup.ErrNativeDesktop) {
			return true, native(false)
		}
		return true, err
	}
	if len(args) == 0 {
		return launch(nil, true)
	}
	switch args[0] {
	case "desktop-apply-update":
		return true, update(args[1:])
	case "desktop-wsl2":
		return launch(args[1:], false)
	case "--check", "-check", "--gui", "-gui":
		return launch(args, true)
	case "desktop":
	default:
		return false, nil
	}
	fs := flag.NewFlagSet("desktop", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	noBrowser := fs.Bool("no-browser", false, "仅启动原生服务，不打开浏览器或图形窗口")
	if err := fs.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Println("用法：colab-nexus desktop [--no-browser]")
			return true, nil
		}
		return true, err
	}
	if fs.NArg() > 0 {
		return true, errors.New("用法：colab-nexus desktop [--no-browser]")
	}
	return true, native(*noBrowser)
}

func startNativeDesktop(noBrowser bool) error {
	err := runDesktop(noBrowser)
	// 更新助手持有桌面更新锁期间，重复双击进程必须立刻静默退出释放程序映像锁，不能弹出阻塞对话框卡住文件替换。
	if err != nil && !noBrowser && !errors.Is(err, errDesktopUpdating) {
		msg, _ := windows.UTF16PtrFromString("无法打开自有主机面板。\n" + err.Error())
		title, _ := windows.UTF16PtrFromString("星穹算力台")
		_, _ = windows.MessageBox(0, msg, title, windows.MB_OK|windows.MB_ICONERROR|windows.MB_SETFOREGROUND)
	}
	return err
}

func runDesktop(noBrowser bool) error {
	dataDir, err := resolveDesktopDataDir()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return fmt.Errorf("创建桌面数据目录失败：%w", err)
	}
	// 先切换到用户自己的目录，避免从下载目录或解压目录加载配置。
	if err := os.Chdir(dataDir); err != nil {
		return err
	}
	if err := os.Setenv("COLAB_NEXUS_DATA_DIR", dataDir); err != nil {
		return err
	}
	lockPath := filepath.Join(dataDir, "desktop.lock")
	lock, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer lock.Close()
	err = windows.LockFileEx(windows.Handle(lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
	if errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
		if isDesktopUpdatingLock(lock) {
			log.Printf("桌面版正在安装更新，本次重复启动已立即避让退出。")
			return errDesktopUpdating
		}
		if noBrowser {
			return fmt.Errorf("该数据目录已有桌面版正在运行。数据目录：%s", dataDir)
		}
		return reopenNativeDesktop(lock)
	}
	if err != nil {
		return fmt.Errorf("锁定桌面数据目录失败：%w", err)
	}
	if _, err := lock.WriteAt([]byte(desktopStarting), 1); err != nil {
		return fmt.Errorf("保存桌面实例状态失败：%w", err)
	}
	defer lock.Truncate(0)

	// 在独占持有 desktop.lock 之后、任何打开数据库或启动服务之前，先执行桌面更新回滚恢复门禁核验（#49），
	// 严禁在回滚未完成时直接打开缺失 WAL 事务或与程序版本失配的旧主库。
	currentExe, _ := os.Executable()
	if err := app.VerifyDesktopRecoveryGate(dataDir, currentExe); err != nil {
		return err
	}

	settings := core.LoadSettings()
	settings.Host, settings.Role = "127.0.0.1", core.RoleAll
	settings.DBPath = filepath.Join(dataDir, "nexus_v2.db")
	settings.DatabaseURL, settings.RedisURL = "", ""
	settings.PublicBaseURL, settings.RootPath = "", ""
	settings.TrustProxyHeaders = false
	if err := settings.ValidateRuntime(); err != nil {
		return err
	}
	// 旧桌面库可能仅靠进程环境维持演练模式，升级时应沿用它的配置。
	if settings.Mode == core.ModeSimulation {
		info, statErr := os.Stat(settings.DBPath)
		switch {
		case errors.Is(statErr, os.ErrNotExist), statErr == nil && info.Size() == 0:
			return errors.New("桌面版首次安装使用真实模式，但当前 COLAB_NEXUS_MODE 为 simulation。请将 COLAB_NEXUS_MODE 设为 live，然后重新打开启动程序。")
		case statErr != nil:
			return fmt.Errorf("无法检查桌面数据库 %s：%w", settings.DBPath, statErr)
		}
	}
	listener, err := desktopListener(settings.Port, os.Getenv("COLAB_NEXUS_PORT") == "")
	if err != nil {
		return fmt.Errorf("监听本机端口失败：%w", err)
	}
	settings.Port = listener.Addr().(*net.TCPAddr).Port
	portPath := filepath.Join(dataDir, "desktop.port")
	if err := writeFileAtomic(portPath, []byte(strconv.Itoa(settings.Port)), 0600); err != nil {
		listener.Close()
		return fmt.Errorf("保存桌面端口失败：%w", err)
	}
	sigCtx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stopSignals()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	app.BindDesktopUpdateLifecycle(ctx)
	defer func() {
		app.ShutdownDesktopUpdates(2 * time.Second)
		app.BindDesktopUpdateLifecycle(context.Background())
	}()
	// 收到系统中断信号时先中止在途自更新下载协程并清理临时文件，再触发服务停机避免关库竞态。
	go func() {
		select {
		case <-sigCtx.Done():
			app.ShutdownDesktopUpdates(2 * time.Second)
			cancel()
		case <-ctx.Done():
		}
	}()
	// 自更新移交助手完成后由更新协程内部调用 RequestDesktopShutdown，此处直接取消服务上下文避免自等死锁。
	settings.RequestDesktopShutdown = cancel
	stopFromWindow := func() {
		app.ShutdownDesktopUpdates(2 * time.Second)
		cancel()
	}
	var panelDone chan struct{}
	var instanceRetryDone <-chan struct{}
	// 显式关闭 serveOnListener 内部重复信号监听（handleSignals=false），由 runDesktop 的 ctx 作为唯一取消源，
	// 严格确保按「停自更新 -> 排水 HTTP -> 关库」顺序收敛，消除双重 signal.NotifyContext 竞态。
	err = serveOnListenerWithOptions(ctx, settings, listener, func() {
		url := "http://" + listener.Addr().String() + "/"
		log.Printf("原生自有主机面板已启动 %s 数据目录：%s", url, dataDir)
		if err := saveDesktopInstance(ctx, lock, url); err != nil {
			log.Printf("首次记录桌面实例编号未完成，已转入后台退避重试：%v", err)
			instanceRetryDone = startDesktopInstanceRetry(ctx, lock, url, 500*time.Millisecond)
		}
		if !noBrowser || os.Getenv("COLAB_NEXUS_NATIVE_RESUME") == "1" {
			panelDone = make(chan struct{})
			go func() {
				defer close(panelDone)
				windowssetup.ShowNativePanel(ctx, url, dataDir, stopFromWindow, noBrowser)
			}()
		}
	}, false)
	// 先取消上下文并等待后台实例写入协程与状态窗口退出，确保在 defer lock.Close() 之前无并发句柄访问。
	cancel()
	if instanceRetryDone != nil {
		select {
		case <-instanceRetryDone:
		case <-time.After(2 * time.Second):
		}
	}
	if panelDone != nil {
		select {
		case <-panelDone:
		case <-time.After(3 * time.Second):
		}
	}
	return err
}

func desktopListener(preferred int, useSavedPort bool) (net.Listener, error) {
	if useSavedPort {
		// 浏览器按来源保存设置；重启后尽量沿用上次实际分配的端口。
		if raw, err := os.ReadFile("desktop.port"); err == nil {
			if port, err := strconv.Atoi(string(raw)); err == nil && port >= 1 && port <= 65535 {
				preferred = port
			}
		}
	}
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(preferred))
	listener, err := net.Listen("tcp4", addr)
	if err != nil && (errors.Is(err, windows.WSAEADDRINUSE) || errors.Is(err, windows.WSAEACCES)) {
		log.Printf("本机端口 %d 已被占用或保留，正在分配空闲端口。", preferred)
		return net.Listen("tcp4", "127.0.0.1:0")
	}
	return listener, err
}
