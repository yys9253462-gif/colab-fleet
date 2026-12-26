package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
)

const desktopAsset = "colab-nexus-v2-windows-amd64.exe"
const officialFleetRepository = "yys9253462-gif/colab-fleet"

var (
	desktopQueueMu       sync.Mutex
	desktopUpdates       = newDesktopUpdateManager()
	stageDesktopUpdateFn = stageDesktopUpdate
	setDesktopProgressFn = setDesktopProgressWithOptions
)

type desktopProgress struct {
	State, Tag, Message string
	PID                 int
	Started             int64
	InProcess           bool `json:"InProcess,omitempty"`
}

type desktopUpdateTask struct {
	tag       string
	cancel    context.CancelFunc
	done      chan struct{}
	closeOnce sync.Once
}

func (t *desktopUpdateTask) markDone() {
	t.closeOnce.Do(func() {
		close(t.done)
	})
}

type desktopUpdateManager struct {
	mu                  sync.Mutex
	parentCtx           context.Context
	stopping            bool
	active              map[string]*desktopUpdateTask
	unpersistedFailures map[string]desktopProgress
	approvedConverged   map[string]string
}

func newDesktopUpdateManager() *desktopUpdateManager {
	return &desktopUpdateManager{
		parentCtx:           context.Background(),
		active:              make(map[string]*desktopUpdateTask),
		unpersistedFailures: make(map[string]desktopProgress),
		approvedConverged:   make(map[string]string),
	}
}

// approveConvergedOnce 在更新助手被意外中断、但面板已启动目标版本并收敛为 succeeded 时，
// 按 (数据目录, 版本标签) 去重解除抢卡挂起租约，避免轮询界面重复开库写盘。
func (m *desktopUpdateManager) approveConvergedOnce(dataDir, tag string) {
	key := desktopUpdateKey(dataDir)
	m.mu.Lock()
	if m.approvedConverged[key] == tag {
		m.mu.Unlock()
		return
	}
	m.approvedConverged[key] = tag
	m.mu.Unlock()
	approveDesktopSuspendedRaces(dataDir)
}

func desktopUpdateKey(dataDir string) string {
	clean := filepath.Clean(strings.TrimSpace(dataDir))
	if abs, err := filepath.Abs(clean); err == nil {
		clean = abs
	}
	return strings.ToLower(clean)
}

// BindDesktopUpdateLifecycle 将桌面后台自更新协程挂接到桌面进程生命周期上下文。
// 当外部触发停机或关闭状态窗口时，在途下载/备份协程会立即收到取消信号并有序清理临时文件。
func BindDesktopUpdateLifecycle(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	desktopUpdates.mu.Lock()
	desktopUpdates.parentCtx = ctx
	desktopUpdates.stopping = false
	desktopUpdates.mu.Unlock()
}

// ShutdownDesktopUpdates 取消本进程内全部在途桌面自更新协程，并在超时窗口内等待其完成清理退出。
func ShutdownDesktopUpdates(timeout time.Duration) {
	if timeout <= 0 {
		timeout = 2 * time.Second
	}
	desktopUpdates.mu.Lock()
	desktopUpdates.stopping = true
	tasks := make([]*desktopUpdateTask, 0, len(desktopUpdates.active))
	for _, task := range desktopUpdates.active {
		tasks = append(tasks, task)
		task.cancel()
	}
	desktopUpdates.mu.Unlock()
	if len(tasks) == 0 {
		return
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for _, task := range tasks {
		select {
		case <-task.done:
		case <-timer.C:
			return
		}
	}
}

func (m *desktopUpdateManager) parentContext() context.Context {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.parentCtx == nil {
		return context.Background()
	}
	return m.parentCtx
}

func (m *desktopUpdateManager) isActive(dataDir string) bool {
	key := desktopUpdateKey(dataDir)
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.active[key]
	return ok
}

func (m *desktopUpdateManager) begin(dataDir, tag string, cancel context.CancelFunc) *desktopUpdateTask {
	key := desktopUpdateKey(dataDir)
	task := &desktopUpdateTask{
		tag:    tag,
		cancel: cancel,
		done:   make(chan struct{}),
	}
	m.mu.Lock()
	if m.stopping {
		m.mu.Unlock()
		return nil
	}
	m.active[key] = task
	delete(m.unpersistedFailures, key)
	m.mu.Unlock()
	return task
}

func (m *desktopUpdateManager) abort(dataDir string, task *desktopUpdateTask) {
	key := desktopUpdateKey(dataDir)
	m.mu.Lock()
	if m.active[key] == task {
		delete(m.active, key)
	}
	m.mu.Unlock()
	task.cancel()
	task.markDone()
}

func (m *desktopUpdateManager) finish(dataDir string, task *desktopUpdateTask) {
	key := desktopUpdateKey(dataDir)
	m.mu.Lock()
	if m.active[key] == task {
		delete(m.active, key)
	}
	m.mu.Unlock()
	task.markDone()
}

func (m *desktopUpdateManager) recordFailure(dataDir, tag, msg string) {
	key := desktopUpdateKey(dataDir)
	m.mu.Lock()
	m.unpersistedFailures[key] = desktopProgress{State: "failed", Tag: tag, Message: msg}
	m.mu.Unlock()
}

func (m *desktopUpdateManager) clearFailure(dataDir string) {
	key := desktopUpdateKey(dataDir)
	m.mu.Lock()
	delete(m.unpersistedFailures, key)
	m.mu.Unlock()
}

func (m *desktopUpdateManager) unpersistedFailure(dataDir string) (desktopProgress, bool) {
	key := desktopUpdateKey(dataDir)
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.unpersistedFailures[key]
	return p, ok
}

func (m *desktopUpdateManager) recordFailureAndFinish(dataDir, tag, msg string, task *desktopUpdateTask) {
	if writeErr := setDesktopProgressFn(dataDir, tag, "failed", msg, 0, false); writeErr != nil {
		// 严禁静默吞掉写盘失败：记录明确日志并在内存中保留失败态，防止同进程永久卡死在 running。
		log.Printf("[星穹二代] 写入桌面更新失败状态落盘失败（目标版本 %s）：%v；原始原因：%s", tag, writeErr, msg)
		m.recordFailure(dataDir, tag, msg)
	} else {
		m.clearFailure(dataDir)
	}
	m.finish(dataDir, task)
}

func processStart(pid int) int64 {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return 0
	}
	defer windows.CloseHandle(h)
	var created, exited, kernel, user windows.Filetime
	state, err := windows.WaitForSingleObject(h, 0)
	if err != nil || state != uint32(windows.WAIT_TIMEOUT) || windows.GetProcessTimes(h, &created, &exited, &kernel, &user) != nil {
		return 0
	}
	return created.Nanoseconds()
}

// isWindowsFileBusy 判断是否为 Windows 常见的短暂文件占用或共享冲突错误。
func isWindowsFileBusy(err error) bool {
	return errors.Is(err, windows.ERROR_SHARING_VIOLATION) || errors.Is(err, windows.ERROR_ACCESS_DENIED)
}

// renameDesktopFileWithRetry 在 Windows 下遇到短暂共享冲突或权限占用时执行退避重试，避免并发读取导致原子替换失败。
func renameDesktopFileWithRetry(from, to string, maxAttempts int, delay time.Duration) error {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if err = os.Rename(from, to); err == nil {
			return nil
		}
		if !isWindowsFileBusy(err) || attempt == maxAttempts-1 {
			return err
		}
		time.Sleep(delay)
	}
	return err
}

// readDesktopFileWithRetry 读取状态文件时容忍与更新助手写入瞬间的短暂共享冲突。
func readDesktopFileWithRetry(path string, maxAttempts int, delay time.Duration) ([]byte, error) {
	if maxAttempts < 1 {
		maxAttempts = 1
	}
	var raw []byte
	var err error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		raw, err = os.ReadFile(path)
		if err == nil || os.IsNotExist(err) {
			return raw, err
		}
		if !isWindowsFileBusy(err) || attempt == maxAttempts-1 {
			return nil, err
		}
		time.Sleep(delay)
	}
	return nil, err
}

func setDesktopProgress(data, tag, state, msg string, pid int) error {
	return setDesktopProgressWithOptions(data, tag, state, msg, pid, false)
}

func setDesktopProgressWithOptions(data, tag, state, msg string, pid int, inProcess bool) error {
	root := filepath.Join(data, "desktop-updates")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	progress := desktopProgress{State: state, Tag: tag, Message: msg, PID: pid, InProcess: inProcess}
	if pid > 0 {
		progress.Started = processStart(pid)
	}
	f, err := os.CreateTemp(root, "status-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(progress)
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	// Windows 下前端轮询读取 status.json 或杀软短暂扫描时可能触发共享冲突，增加短退避重试避免成功升级误报失败。
	return renameDesktopFileWithRetry(f.Name(), filepath.Join(root, "status.json"), 25, 40*time.Millisecond)
}

func inspectPanelUpdate(s core.Settings) panelUpdatePlatform {
	result := panelUpdatePlatform{Supported: s.RequestDesktopShutdown != nil && runtime.GOARCH == "amd64", State: "idle"}
	if !result.Supported {
		result.Hint = "可从官方发行页下载 Windows 版，退出旧程序后替换。"
		return result
	}
	// 备份与助手位于用户可写的数据目录，助手始终以普通桌面用户运行。
	if windows.GetCurrentProcessToken().IsElevated() {
		result.Supported = false
		result.Hint = "请用普通 Windows 用户权限打开桌面版后安装更新。"
		return result
	}
	var st desktopProgress
	raw, err := readDesktopFileWithRetry(filepath.Join(s.DataDir, "desktop-updates", "status.json"), 10, 25*time.Millisecond)
	if os.IsNotExist(err) {
		return result
	}
	if err != nil {
		result.Supported = false
		result.Hint = "无法读取 desktop-updates/status.json，请检查数据目录权限或使用官方发行页。"
		return result
	}
	if json.Unmarshal(raw, &st) != nil {
		// 状态文件损坏或截断时不永久锁死自更新入口，降级为可重新发起更新的失败提示态。
		result.State = "failed"
		result.Message = "上次更新状态文件已损坏，请核对当前版本后重新检查并重试。"
		return result
	}
	// 对状态枚举实施严格白名单收敛：Windows 桌面端不存在 queued 排队态，过期/残留排队态及未知枚举值统一降级为可重试失败态。
	switch st.State {
	case "", "idle":
		result.State, result.Tag, result.Message = "idle", st.Tag, st.Message
	case "succeeded", "failed":
		result.State, result.Tag, result.Message = st.State, st.Tag, st.Message
	case "queued":
		result.State = "failed"
		result.Tag = st.Tag
		result.Message = "检测到不支持或已过期的排队更新状态，请核对当前版本后重新检查并重试。"
	case "running":
		result.State, result.Tag, result.Message = "running", st.Tag, st.Message
		if st.Started == 0 || processStart(st.PID) != st.Started {
			result.State = "failed"
			result.Message = "上次更新进程已退出。请核对当前版本，必要时重新检查并重试。"
			if !st.InProcess && officialPanelTag(st.Tag) && canonicalPanelVersion(core.Version) == st.Tag {
				result.State = "succeeded"
				result.Message = "目标版本已启动，更新助手未写入最终状态。"
				desktopUpdates.approveConvergedOnce(s.DataDir, st.Tag)
			}
		} else if st.PID == os.Getpid() {
			if fail, ok := desktopUpdates.unpersistedFailure(s.DataDir); ok {
				result.State = "failed"
				result.Tag = fail.Tag
				result.Message = fail.Message
			} else if st.InProcess && !desktopUpdates.isActive(s.DataDir) {
				result.State = "failed"
				result.Message = "上次更新任务已结束，但未能写入最终状态。请核对当前版本后重新检查并重试。"
			}
		}
	default:
		result.State = "failed"
		result.Tag = st.Tag
		result.Message = "上次更新状态文件包含无法识别的状态，请核对当前版本后重新检查并重试。"
	}
	return result
}

func enqueuePanelUpdate(_ context.Context, s core.Settings, store *db.Store, tag string) error {
	desktopQueueMu.Lock()
	defer desktopQueueMu.Unlock()
	state := inspectPanelUpdate(s)
	if !state.Supported || state.State == "running" || desktopUpdates.isActive(s.DataDir) {
		return errors.New("桌面更新当前不可用或正在进行")
	}
	if !officialPanelTag(tag) {
		return errors.New("请选择正式发行版本")
	}
	parentCtx := desktopUpdates.parentContext()
	if parentCtx.Err() != nil {
		return errors.New("桌面应用正在退出，无法启动更新")
	}
	ctx, cancel := context.WithTimeout(parentCtx, 8*time.Minute)
	task := desktopUpdates.begin(s.DataDir, tag, cancel)
	if task == nil {
		cancel()
		return errors.New("桌面应用正在退出，无法启动更新")
	}
	if err := setDesktopProgressFn(s.DataDir, tag, "running", "正在下载并校验 Windows 发行文件。", os.Getpid(), true); err != nil {
		desktopUpdates.abort(s.DataDir, task)
		return err
	}
	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				msg := fmt.Sprintf("桌面自更新后台任务发生异常：%v", r)
				log.Printf("[星穹二代] %s", msg)
				desktopUpdates.recordFailureAndFinish(s.DataDir, tag, msg, task)
				return
			}
			desktopUpdates.finish(s.DataDir, task)
		}()
		if err := stageDesktopUpdateFn(ctx, s, store, tag); err != nil {
			msg := err.Error()
			if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
				msg = "桌面应用已关闭，本次更新已取消。"
			}
			desktopUpdates.recordFailureAndFinish(s.DataDir, tag, msg, task)
			return
		}
		desktopUpdates.clearFailure(s.DataDir)
	}()
	return nil
}

func desktopGet(ctx context.Context, url string) (*http.Response, error) {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment, TLSHandshakeTimeout: 10 * time.Second}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	transport.ResponseHeaderTimeout = 30 * time.Second
	transport.MaxResponseHeaderBytes = 1 << 20
	transport.DisableKeepAlives = true
	client := &http.Client{Transport: transport, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		host := req.URL.Hostname()
		if len(via) > 5 || req.URL.Scheme != "https" || !(host == "api.github.com" || host == "github.com" || strings.HasSuffix(host, ".githubusercontent.com")) {
			return errors.New("发行下载重定向异常")
		}
		return nil
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req)
	if err != nil {
		return nil, errors.New("无法连接 GitHub 下载源，请检查网络后重试")
	}
	if res.StatusCode != 200 {
		res.Body.Close()
		return nil, fmt.Errorf("GitHub 下载源返回 HTTP %d，请稍后重试", res.StatusCode)
	}
	// 为响应体读取施加单次停滞超时，避免 CDN 半开连接卡死整段下载窗口。
	res.Body = newDesktopIdleTimeoutReader(res.Body, 30*time.Second)
	return res, nil
}

type desktopIdleTimeoutReader struct {
	rc       io.ReadCloser
	timeout  time.Duration
	mu       sync.Mutex
	timer    *time.Timer
	timedOut atomic.Bool
	closed   bool
}

func newDesktopIdleTimeoutReader(rc io.ReadCloser, timeout time.Duration) io.ReadCloser {
	if rc == nil || timeout <= 0 {
		return rc
	}
	return &desktopIdleTimeoutReader{rc: rc, timeout: timeout}
}

func (r *desktopIdleTimeoutReader) Read(p []byte) (int, error) {
	if r.timedOut.Load() {
		return 0, errors.New("下载发行文件连接停滞超时，请检查网络后重试")
	}
	r.mu.Lock()
	if !r.closed {
		if r.timer == nil {
			r.timer = time.AfterFunc(r.timeout, func() {
				r.timedOut.Store(true)
				_ = r.rc.Close()
			})
		} else {
			r.timer.Reset(r.timeout)
		}
	}
	r.mu.Unlock()

	n, err := r.rc.Read(p)

	r.mu.Lock()
	stopped := true
	if r.timer != nil {
		stopped = r.timer.Stop()
		if !stopped {
			// 回调已触发，丢弃该句柄避免后续错误复用。
			r.timer = nil
		}
	}
	r.mu.Unlock()

	if (!stopped || r.timedOut.Load()) && err != nil {
		return n, errors.New("下载发行文件连接停滞超时，请检查网络后重试")
	}
	return n, err
}

func (r *desktopIdleTimeoutReader) Close() error {
	r.mu.Lock()
	r.closed = true
	if r.timer != nil {
		r.timer.Stop()
		r.timer = nil
	}
	r.mu.Unlock()
	return r.rc.Close()
}

func downloadDesktopRelease(ctx context.Context, tag string, dst *os.File) (string, error) {
	res, err := desktopGet(ctx, "https://api.github.com/repos/"+officialFleetRepository+"/releases/tags/"+tag)
	if err != nil {
		return "", err
	}
	var meta struct {
		Tag               string `json:"tag_name"`
		Draft, Prerelease bool
		Assets            []struct {
			Name, Digest string
			Size         int64
		}
	}
	err = json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(&meta)
	res.Body.Close()
	if err != nil || meta.Tag != tag || meta.Draft || meta.Prerelease {
		return "", errors.New("GitHub 未返回所选正式版，已取消更新")
	}
	for _, a := range meta.Assets {
		if a.Name != desktopAsset {
			continue
		}
		digest, ok := strings.CutPrefix(a.Digest, "sha256:")
		if _, err := hex.DecodeString(digest); !ok || err != nil || len(digest) != 64 || a.Size < 1 || a.Size > 256<<20 {
			return "", errors.New("Windows 发行文件缺少有效的大小或 SHA-256")
		}
		oldExe, err := os.Executable()
		if err != nil {
			return "", err
		}
		oldSize, err := desktopFileSize(oldExe, false)
		if err != nil {
			return "", err
		}
		if err = checkDesktopDiskSpace(filepath.Dir(dst.Name()), uint64(a.Size)+oldSize+desktopDiskReserve, desktopAvailableBytes); err != nil {
			return "", err
		}
		res, err := desktopGet(ctx, "https://github.com/"+officialFleetRepository+"/releases/download/"+tag+"/"+desktopAsset)
		if err != nil {
			return "", err
		}
		defer res.Body.Close()
		hash := sha256.New()
		n, err := io.Copy(io.MultiWriter(dst, hash), io.LimitReader(res.Body, a.Size+1))
		if err != nil || n != a.Size || hex.EncodeToString(hash.Sum(nil)) != digest {
			return "", errors.New("Windows 发行文件未通过大小或 SHA-256 校验，请重试")
		}
		return digest, dst.Sync()
	}
	return "", errors.New("该正式版没有发布 Windows x64 程序")
}

func stageDesktopUpdate(ctx context.Context, s core.Settings, store *db.Store, tag string) error {
	if !validDesktopUpgrade(core.Version, tag) {
		return errors.New("只允许安装高于当前版本的正式发行版")
	}
	target, err := os.Executable()
	if err != nil {
		return err
	}
	stage, err := os.CreateTemp(filepath.Dir(target), ".colab-fleet-*.new")
	if err != nil {
		return errors.New("程序所在目录无法写入。可将桌面版放到自己的可写目录后重试。")
	}
	handedOff := false
	defer func() {
		stage.Close()
		if !handedOff {
			os.Remove(stage.Name())
		}
	}()
	digest, err := downloadDesktopRelease(ctx, tag, stage)
	if err != nil {
		return err
	}
	if err = stage.Close(); err != nil {
		return err
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = panelUpdateTasksIdleInMode(ctx, store, s.Mode); err != nil {
		return err
	}
	release, err := suspendPanelRacesInMode(ctx, store, s.Mode)
	if err != nil {
		return err
	}
	var renewedUntil int64
	defer func() {
		if !handedOff {
			release()
			if renewedUntil > 0 {
				releasePanelRacesByLease(store, renewedUntil)
			}
		}
	}()
	// 挂起收敛可能耗时最长 4 分钟；备份前续期至当前时间后 5 分钟，确保快照与后续就绪窗内不会提前解冻抢跑。
	renewedUntil, err = renewPanelRacesSuspension(ctx, store)
	if err != nil {
		return fmt.Errorf("续期已挂起抢卡任务租约失败：%w", err)
	}
	if err := checkDesktopBackupSpace(s.DataDir, target); err != nil {
		return err
	}
	backup, err := os.MkdirTemp(filepath.Join(s.DataDir, "desktop-updates"), "backup-*")
	if err != nil {
		return err
	}
	defer func() {
		if !handedOff {
			_ = os.Remove(filepath.Join(backup, "previous.exe"))
			_ = os.Remove(filepath.Join(backup, "nexus_v2.db"))
			_ = os.Remove(backup)
		}
	}()
	helper := filepath.Join(backup, "previous.exe")
	if err = copyDesktopFile(target, helper); err != nil {
		return fmt.Errorf("保留旧程序失败：%w", err)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// VACUUM INTO 在数据库在线时生成一致的单文件快照，包含 WAL 已提交的事务。
	snapshot := filepath.Join(backup, "nexus_v2.db")
	if _, err = store.SQL.ExecContext(ctx, "VACUUM INTO ?", snapshot); err != nil {
		return fmt.Errorf("备份数据库失败：%w", err)
	}
	check, err := db.OpenExisting(ctx, snapshot, "", true)
	if err != nil {
		return fmt.Errorf("无法验证数据库备份：%w", err)
	}
	var integrity string
	err = check.Reader().QueryRowContext(ctx, "PRAGMA quick_check").Scan(&integrity)
	_ = check.Close()
	if err != nil || integrity != "ok" {
		return errors.New("数据库备份完整性检查失败，已取消更新")
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if err = panelUpdateTasksIdleInMode(ctx, store, s.Mode); err != nil {
		return err
	}
	if err := verifyPanelRacesSuspendedInMode(ctx, store, s.Mode); err != nil {
		return err
	}
	// 备份与完整性校验可能持续数分钟；移交助手前再次续期挂起租约，确保原进程退出与新版启动就绪窗口内绝不提前解冻。
	if refreshedUntil, rErr := renewPanelRacesSuspension(ctx, store); rErr != nil {
		return fmt.Errorf("移交前续期已挂起抢卡任务租约失败：%w", rErr)
	} else if refreshedUntil > 0 {
		renewedUntil = refreshedUntil
	}
	var parent windows.Handle
	err = windows.DuplicateHandle(windows.CurrentProcess(), windows.CurrentProcess(), windows.CurrentProcess(), &parent, windows.SYNCHRONIZE, true, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(parent)
	// 助手只继承等待权限。即使父进程在写状态时意外退出，也不会把退出本身当作安装许可。
	gate, childGate, err := newDesktopHandoff()
	if err != nil {
		return fmt.Errorf("建立更新移交确认失败：%w", err)
	}
	defer windows.CloseHandle(gate)
	defer windows.CloseHandle(childGate)
	cmd := exec.Command(helper, "desktop-apply-update", target, stage.Name(), tag, digest, strconv.Itoa(s.Port), strconv.FormatUint(uint64(parent), 10), strconv.FormatUint(uint64(childGate), 10))
	cmd.Dir = s.DataDir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(parent), syscall.Handle(childGate)}}
	if err = desktopUpdates.startHelper(ctx, cmd); err != nil {
		return fmt.Errorf("启动桌面更新助手失败：%w", err)
	}
	if err = setDesktopProgressFn(s.DataDir, tag, "running", "已保存旧程序和数据库，正在重启面板。", cmd.Process.Pid, false); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	// 状态写盘不持有管理锁。最终授权和主动取消按同一把锁确定先后顺序。
	if err := desktopUpdates.confirmHandoff(ctx, gate); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	handedOff = true
	_ = cmd.Process.Release()
	s.RequestDesktopShutdown()
	return nil
}

func newDesktopHandoff() (windows.Handle, windows.Handle, error) {
	gate, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return 0, 0, err
	}
	var child windows.Handle
	if err := windows.DuplicateHandle(windows.CurrentProcess(), gate, windows.CurrentProcess(), &child, windows.SYNCHRONIZE, true, 0); err != nil {
		windows.CloseHandle(gate)
		return 0, 0, err
	}
	return gate, child, nil
}

func (m *desktopUpdateManager) checkHandoffLocked(ctx context.Context) error {
	if m.stopping {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.parentCtx != nil {
		return m.parentCtx.Err()
	}
	return nil
}

func (m *desktopUpdateManager) confirmHandoff(ctx context.Context, gate windows.Handle) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkHandoffLocked(ctx); err != nil {
		return err
	}
	return windows.SetEvent(gate)
}

// 启动助手和退出取消共用互斥锁，避免已取消的后台任务在最后一步重新拉起面板。
func (m *desktopUpdateManager) startHelper(ctx context.Context, cmd *exec.Cmd) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.checkHandoffLocked(ctx); err != nil {
		return err
	}
	return cmd.Start()
}

func copyDesktopFile(src, dst string) error {
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	return copyDesktopFileToHandle(src, out)
}

// copyDesktopFileToHandle 将源文件完整拷贝到已创建的目标句柄并落盘关闭，避免先删后建临时文件产生竞态窗口。
func copyDesktopFileToHandle(src string, out *os.File) error {
	in, err := os.Open(src)
	if err != nil {
		_ = out.Close()
		return err
	}
	defer in.Close()
	_, err = io.Copy(out, in)
	if err == nil {
		err = out.Sync()
	}
	closeErr := out.Close()
	if err != nil {
		return err
	}
	return closeErr
}
