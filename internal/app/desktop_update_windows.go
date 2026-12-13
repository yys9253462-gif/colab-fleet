package app

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/sys/windows"
)

const desktopAsset = "colab-nexus-v2-windows-amd64.exe"
const officialFleetRepository = "yys9253462-gif/colab-fleet"

var desktopQueueMu sync.Mutex

type desktopProgress struct {
	State, Tag, Message string
	PID                 int
	Started             int64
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
	root := filepath.Join(data, "desktop-updates")
	if err := os.MkdirAll(root, 0700); err != nil {
		return err
	}
	progress := desktopProgress{State: state, Tag: tag, Message: msg, PID: pid}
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
	result.State, result.Tag, result.Message = st.State, st.Tag, st.Message
	if st.State == "running" && (st.Started == 0 || processStart(st.PID) != st.Started) {
		result.State = "failed"
		result.Message = "上次更新进程已退出。请核对当前版本，必要时重新检查并重试。"
	}
	return result
}

func enqueuePanelUpdate(_ context.Context, s core.Settings, store *db.Store, tag string) error {
	desktopQueueMu.Lock()
	defer desktopQueueMu.Unlock()
	state := inspectPanelUpdate(s)
	if !state.Supported || state.State == "running" {
		return errors.New("桌面更新当前不可用或正在进行")
	}
	if !officialPanelTag(tag) {
		return errors.New("请选择正式发行版本")
	}
	if err := setDesktopProgress(s.DataDir, tag, "running", "正在下载并校验 Windows 发行文件。", os.Getpid()); err != nil {
		return err
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
		defer cancel()
		if err := stageDesktopUpdate(ctx, s, store, tag); err != nil {
			_ = setDesktopProgress(s.DataDir, tag, "failed", err.Error(), 0)
		}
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
	return res, nil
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
	if err = panelUpdateTasksIdle(ctx, store); err != nil {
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
	if err = panelUpdateTasksIdle(ctx, store); err != nil {
		return err
	}
	var parent windows.Handle
	err = windows.DuplicateHandle(windows.CurrentProcess(), windows.CurrentProcess(), windows.CurrentProcess(), &parent, windows.SYNCHRONIZE, true, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(parent)
	cmd := exec.Command(helper, "desktop-apply-update", target, stage.Name(), tag, digest, strconv.Itoa(s.Port), strconv.FormatUint(uint64(parent), 10))
	cmd.Dir = s.DataDir
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, AdditionalInheritedHandles: []syscall.Handle{syscall.Handle(parent)}}
	if err = cmd.Start(); err != nil {
		return fmt.Errorf("启动桌面更新助手失败：%w", err)
	}
	if err = setDesktopProgress(s.DataDir, tag, "running", "已保存旧程序和数据库，正在重启面板。", cmd.Process.Pid); err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	handedOff = true
	_ = cmd.Process.Release()
	s.RequestDesktopShutdown()
	return nil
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
