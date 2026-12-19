package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/app"
	"golang.org/x/sys/windows"
)

// desktop.lock 只锁定首字节。其后的固定 36 字节存放本次启动的公开实例编号或更新中占位标识，
// 让再次双击的进程能核对 desktop.port，避免打开后来占用同一端口的其他面板或干扰自更新替换。
const desktopStarting = "00000000-0000-0000-0000-000000000000"

// errDesktopUpdating 表示桌面更新助手正持有 desktop.lock 替换可执行文件，并发启动应立刻避让退出。
var errDesktopUpdating = errors.New("桌面版正在安装更新，请稍候片刻后再打开")

func isDesktopUpdatingLock(lock *os.File) bool {
	var stored [len(app.DesktopUpdatingLockMarker)]byte
	n, err := lock.ReadAt(stored[:], 1)
	return err == nil && n == len(stored) && string(stored[:]) == app.DesktopUpdatingLockMarker
}

// isDesktopUpdatingInDir 只读无创检测指定数据目录的 desktop.lock 是否处于活跃更新独占态。
// 不创建任何目录或文件；仅在首字节确被排他锁定且偏移 1 为更新中占位标识时返回 true。
func isDesktopUpdatingInDir(dataDir string) bool {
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
	return isDesktopUpdatingLock(lock)
}

type desktopHealth struct {
	Status     string
	Role       string
	Mode       string
	Version    string
	InstanceID string    `json:"instance_id"`
	CheckedAt  time.Time `json:"checked_at"`
	UptimeSec  int64     `json:"uptime_sec"`
}

func desktopHTTPClient() *http.Client {
	return &http.Client{
		Timeout:   2 * time.Second,
		Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func desktopProbe(ctx context.Context, client *http.Client, endpoint string, dest any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return err
	}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return errors.New("原生面板暂未就绪")
	}
	if err := json.NewDecoder(io.LimitReader(res.Body, 16384)).Decode(dest); err != nil {
		return errors.New("无法识别原生面板响应")
	}
	return nil
}

func readDesktopHealth(ctx context.Context, client *http.Client, base string) (desktopHealth, error) {
	var h desktopHealth
	if err := desktopProbe(ctx, client, base+"api/health", &h); err != nil {
		return desktopHealth{}, err
	}
	if h.Role != "all" || h.Status != "ok" || h.Version == "" || (h.Mode != "live" && h.Mode != "simulation") ||
		len(h.InstanceID) != len(desktopStarting) || h.InstanceID == desktopStarting || uuid.Validate(h.InstanceID) != nil {
		return desktopHealth{}, errors.New("该端口没有返回原生面板标识")
	}
	return h, nil
}

func saveDesktopInstance(ctx context.Context, lock *os.File, base string) error {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	client := desktopHTTPClient()
	var last error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(150 * time.Millisecond):
			}
		}
		h, err := readDesktopHealth(ctx, client, base)
		if err == nil {
			_, err = lock.WriteAt([]byte(h.InstanceID), 1)
		}
		if err == nil {
			return nil
		}
		last = err
	}
	return last
}

// startDesktopInstanceRetry 在首次记录桌面实例编号失败后启动受 ctx 控制的退避补写协程，
// 防止 desktop.lock 偏移 1 永久滞留 desktopStarting 导致重复双击被永久拒收。
func startDesktopInstanceRetry(ctx context.Context, lock *os.File, base string, initialDelay time.Duration) <-chan struct{} {
	done := make(chan struct{})
	if initialDelay <= 0 {
		initialDelay = 500 * time.Millisecond
	}
	go func() {
		defer close(done)
		client := desktopHTTPClient()
		delay := initialDelay
		const maxDelay = 5 * time.Second
		for {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			probeCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
			h, err := readDesktopHealth(probeCtx, client, base)
			cancel()
			if err == nil {
				if _, wErr := lock.WriteAt([]byte(h.InstanceID), 1); wErr == nil {
					return
				}
			}
			delay = min(delay*2, maxDelay)
		}
	}()
	return done
}

func existingDesktopURL(ctx context.Context, client *http.Client, lock *os.File) (string, error) {
	var stored [len(desktopStarting)]byte
	n, err := lock.ReadAt(stored[:], 1)
	legacy := n == 0 && errors.Is(err, io.EOF)
	if !legacy && err == nil && string(stored[:]) == app.DesktopUpdatingLockMarker {
		return "", errDesktopUpdating
	}
	if !legacy && (err != nil || string(stored[:]) == desktopStarting) {
		return "", errors.New("原生面板尚在启动")
	}
	raw, err := os.ReadFile("desktop.port")
	if err != nil {
		return "", err
	}
	port, err := strconv.Atoi(string(raw))
	if err != nil || port < 1 || port > 65535 || string(raw) != strconv.Itoa(port) {
		return "", errors.New("原生面板端口无效")
	}
	base := fmt.Sprintf("http://127.0.0.1:%d/", port)
	h, err := readDesktopHealth(ctx, client, base)
	if err != nil {
		return "", err
	}
	if legacy {
		// 旧版没有在锁文件内记录实例编号。用启动时保存端口的时间核对健康回执。
		info, err := os.Stat("desktop.port")
		if err != nil || h.CheckedAt.IsZero() || h.UptimeSec < 0 || h.UptimeSec > h.CheckedAt.Unix() ||
			time.Unix(h.CheckedAt.Unix()-h.UptimeSec, 0).Sub(info.ModTime()).Abs() > 5*time.Second {
			return "", errors.New("端口记录与原生面板的启动时间不符")
		}
	} else if h.InstanceID != string(stored[:]) {
		return "", errors.New("该端口属于其他面板")
	}
	var ready struct {
		Status string
		Ready  bool
	}
	if err := desktopProbe(ctx, client, base+"api/ready", &ready); err != nil || !ready.Ready || ready.Status != "ready" {
		return "", errors.New("原生面板尚未就绪")
	}
	return base, nil
}

func reopenNativeDesktop(lock *os.File) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client := desktopHTTPClient()
	for {
		base, err := existingDesktopURL(ctx, client, lock)
		if errors.Is(err, errDesktopUpdating) {
			return errDesktopUpdating
		}
		if err == nil {
			// 探针检查期间原面板可能退出。只有它仍持有数据目录锁才打开浏览器。
			lockErr := windows.LockFileEx(windows.Handle(lock.Fd()), windows.LOCKFILE_EXCLUSIVE_LOCK|windows.LOCKFILE_FAIL_IMMEDIATELY, 0, 1, 0, new(windows.Overlapped))
			if !errors.Is(lockErr, windows.ERROR_LOCK_VIOLATION) {
				return errors.New("原生面板正在退出，请稍后再试")
			}
			target, _ := windows.UTF16PtrFromString(base)
			if err := windows.ShellExecute(0, nil, target, nil, nil, windows.SW_SHOWNORMAL); err != nil {
				return fmt.Errorf("原生面板已就绪，请在浏览器打开 %s", base)
			}
			return nil
		}
		select {
		case <-ctx.Done():
			return errors.New("该数据目录已有桌面版正在运行，暂时无法确认原生面板地址，请稍后再试")
		case <-time.After(250 * time.Millisecond):
		}
	}
}
