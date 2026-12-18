package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// cliSessionStateFileEntry 与官方 colab_cli 0.8.1 的 SessionState 字段逐一对齐，
// 确保原生 Go 引擎写入的 sessions.json 可被官方 colab ssh / colab stop 无缝接管。
type cliSessionStateFileEntry struct {
	Name           string  `json:"name"`
	Token          string  `json:"token"`
	URL            string  `json:"url"`
	Endpoint       string  `json:"endpoint"`
	TokenExpiresAt string  `json:"token_expires_at"`
	Variant        string  `json:"variant"`
	Accelerator    string  `json:"accelerator"`
	MachineShape   string  `json:"machine_shape"`
	KernelID       *string `json:"kernel_id"`
	SessionID      *string `json:"session_id"`
	LastExecution  *string `json:"last_execution"`
	Running        *string `json:"running"`
}

// cliHistoryEventRecord 按官方 colab_cli 0.8.1 字段顺序（timestamp、event_type 置顶）写出历史事件。
type cliHistoryEventRecord struct {
	Timestamp    string `json:"timestamp"`
	EventType    string `json:"event_type"`
	Endpoint     string `json:"endpoint"`
	Variant      string `json:"variant,omitempty"`
	Accelerator  string `json:"accelerator,omitempty"`
	MachineShape string `json:"machine_shape,omitempty"`
}

var cliSessionsFileLocks sync.Map // cleanHome -> *sync.Mutex

func cliSessionsMutex(home string) *sync.Mutex {
	clean := filepath.Clean(home)
	if v, ok := cliSessionsFileLocks.Load(clean); ok {
		return v.(*sync.Mutex)
	}
	mu := &sync.Mutex{}
	actual, _ := cliSessionsFileLocks.LoadOrStore(clean, mu)
	return actual.(*sync.Mutex)
}

func acquireCLISessionsFileLock(home string) (func(), error) {
	lockPath := filepath.Join(home, "sessions.json.lock")
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for range 100 {
		ok, lErr := tryCLIFileLock(lf)
		if lErr != nil {
			_ = lf.Close()
			return nil, lErr
		}
		if ok {
			return func() { _ = lf.Close() }, nil
		}
		time.Sleep(15 * time.Millisecond)
	}
	_ = lf.Close()
	return nil, errors.New("获取官方命令行 sessions.json.lock 超时")
}

// persistNativeSessionState 原子写入新胜出会话到 sessions.json 并追加 session_created 历史事件，
// 持进程内互斥锁 + sessions.json.lock 跨进程文件锁，避免同号并发多区域同时胜出写盘竞争。
func (p *CLIProfile) persistNativeSessionState(entry cliSessionStateFileEntry) error {
	mu := cliSessionsMutex(p.home)
	mu.Lock()
	defer mu.Unlock()

	unlock, err := acquireCLISessionsFileLock(p.home)
	if err != nil {
		return err
	}
	defer unlock()

	sessionsPath := filepath.Join(p.home, "sessions.json")
	doc := make(map[string]json.RawMessage)
	if raw, rErr := os.ReadFile(sessionsPath); rErr == nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, &doc); err != nil || doc == nil {
			doc = make(map[string]json.RawMessage)
		}
	}
	encodedEntry, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	doc[entry.Name] = encodedEntry
	out, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}
	out = append(out, '\n')
	if err := atomicWritePrivateFile(sessionsPath, out); err != nil {
		return err
	}

	// 追加 session_created 历史记录，保持 SessionCreatedAt 10 分钟归属与过期别名判定完全兼容。
	_ = p.appendCLIHistoryLocked(entry.Name, cliHistoryEventRecord{
		Timestamp:    time.Now().UTC().Format(time.RFC3339Nano),
		EventType:    "session_created",
		Endpoint:     entry.Endpoint,
		Variant:      entry.Variant,
		Accelerator:  entry.Accelerator,
		MachineShape: entry.MachineShape,
	})
	return nil
}

// removeNativeSessionState 从本地 sessions.json 原子移除已释放会话，并追加 session_terminated 历史记录。
func (p *CLIProfile) removeNativeSessionState(name, endpoint string) {
	mu := cliSessionsMutex(p.home)
	mu.Lock()
	defer mu.Unlock()

	unlock, err := acquireCLISessionsFileLock(p.home)
	if err != nil {
		return
	}
	defer unlock()

	sessionsPath := filepath.Join(p.home, "sessions.json")
	raw, rErr := os.ReadFile(sessionsPath)
	if rErr == nil && len(bytes.TrimSpace(raw)) > 0 {
		var doc map[string]json.RawMessage
		if json.Unmarshal(raw, &doc) == nil && doc != nil {
			changed := false
			if name != "" {
				if _, ok := doc[name]; ok {
					delete(doc, name)
					changed = true
				}
			}
			if endpoint != "" {
				for k, v := range doc {
					var item struct {
						Endpoint string `json:"endpoint"`
					}
					if json.Unmarshal(v, &item) == nil && strings.TrimSpace(item.Endpoint) == endpoint {
						delete(doc, k)
						changed = true
					}
				}
			}
			if changed {
				if out, mErr := json.MarshalIndent(doc, "", "  "); mErr == nil {
					out = append(out, '\n')
					_ = atomicWritePrivateFile(sessionsPath, out)
				}
			}
		}
	}

	if name != "" && endpoint != "" {
		_ = p.appendCLIHistoryLocked(name, cliHistoryEventRecord{
			Timestamp: time.Now().UTC().Format(time.RFC3339Nano),
			EventType: "session_terminated",
			Endpoint:  endpoint,
		})
	}
}

func (p *CLIProfile) appendCLIHistoryLocked(name string, ev cliHistoryEventRecord) error {
	if !cliName.MatchString(name) {
		return nil
	}
	histDir := filepath.Join(p.home, ".config", "colab-cli", "history")
	if err := os.MkdirAll(histDir, 0o700); err != nil {
		return err
	}
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	f, err := os.OpenFile(filepath.Join(histDir, name+".jsonl"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(line); err != nil {
		return err
	}
	return f.Sync()
}

// nativeAssignSession 直接经原生 Go HTTP/2 执行官方 Colab 两步握手分配（GET XSRF -> POST /tun/m/assign），
// 彻底消除每次探测拉起 Python 子进程与本地回环代理桥的开销：
// - sentPost=false 表示确凿未发出 POST 分配字节（如令牌刷新、代理拨号、GET 阶段失败），上层可零核对秒切备胎；
// - sentPost=true 表示 POST 字节已发出，断流或超时交回既有 3/3 或 60 秒核对闭环；
// - 胜出（200 OK）后原子落盘 sessions.json 与 history/<name>.jsonl，与官方 colab ssh/stop 100% 兼容。
func (p *CLIProfile) nativeAssignSession(
	ctx context.Context,
	name string,
	accelerator string,
	highMem bool,
	dialFn DialContextFunc,
	receipt *AllocationReceipt,
) (*CLIListedSession, bool, error) {
	reqTimeout := time.Duration(cliRequestTimeoutSeconds()) * time.Second
	if reqTimeout <= 0 {
		reqTimeout = 120 * time.Second
	}
	hc, cleanup, err := p.buildNativeHTTPClient(dialFn, reqTimeout+15*time.Second)
	if err != nil {
		if dialFn != nil {
			return nil, false, fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(err.Error()))
		}
		return nil, false, err
	}
	defer cleanup()

	token, err := p.nativeAccessToken(ctx, dialFn, false)
	if err != nil {
		return nil, false, err
	}

	accel := ToAccelerator(accelerator)
	variant := "GPU"
	if accel == "NONE" {
		variant = "DEFAULT"
	}
	machineShape := "STANDARD"
	if highMem && SupportsHighMem(accel) {
		machineShape = "HIGH_RAM"
	}

	nbh := GenerateNotebookHash()
	query := url.Values{}
	query.Set("nbh", nbh)
	query.Set("variant", variant)
	if accel != "" && accel != "NONE" {
		query.Set("accelerator", accel)
	}
	if machineShape == "HIGH_RAM" {
		query.Set("shape", "hm")
	}

	client, err := NewClient(ClientOptions{
		BaseURL:    nativeColabBaseURL,
		HTTPClient: hc,
		Timeout:    reqTimeout + 15*time.Second,
	})
	if err != nil {
		return nil, false, err
	}

	// 第 1 步：GET /tun/m/assign 获取跨站防护令牌（此步不创建云端实例；若 401 自动强制刷新令牌重试一次）。
	getCtx, getCancel := context.WithTimeout(ctx, min(reqTimeout, 30*time.Second))
	getRaw, err := client.doTunnelRequest(getCtx, http.MethodGet, "/tun/m/assign", query, nil, token)
	getCancel()
	if err != nil && isNativeHTTP401(err) {
		refreshed, rErr := p.nativeAccessToken(ctx, dialFn, true)
		if rErr != nil {
			return nil, false, rErr
		}
		token = refreshed
		getCtx2, getCancel2 := context.WithTimeout(ctx, min(reqTimeout, 30*time.Second))
		getRaw, err = client.doTunnelRequest(getCtx2, http.MethodGet, "/tun/m/assign", query, nil, token)
		getCancel2()
	}
	if err != nil {
		// GET 阶段绝无云端新建风险：区分上游业务拒绝与代理拨号/断流，全部保持 sentPost=false。
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && dialFn != nil {
			return nil, false, fmt.Errorf("%w：预检请求超时", ErrCLIProxyFailed)
		}
		return nil, false, classifyNativeTransportErr(ctx, dialFn, err)
	}

	var step1 struct {
		Token            string           `json:"token"`
		Endpoint         string           `json:"endpoint"`
		Accelerator      string           `json:"accelerator"`
		RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(getRaw, &step1); err != nil {
		return nil, false, fmt.Errorf("%w：解析谷歌分配预检响应失败: %w", ErrInvalidAllocationReply, err)
	}
	if ep := strings.TrimSpace(step1.Endpoint); ep != "" && strings.TrimSpace(step1.RuntimeProxyInfo.URL) != "" {
		return p.finalizeNativeAssignedSession(name, ep, accel, step1.Accelerator, variant, machineShape, step1.RuntimeProxyInfo)
	}
	xsrfToken := strings.TrimSpace(step1.Token)
	if xsrfToken == "" {
		return nil, false, fmt.Errorf("%w：谷歌分配预检响应缺少跨站防护令牌（X-Goog-Colab-Token）", ErrInvalidAllocationReply)
	}

	if err := ctx.Err(); err != nil {
		return nil, false, err
	}

	// 第 2 步：POST /tun/m/assign 提交分配；通过 httptrace 精确区分「0 字节建连前失败」与「已发字节后断流/超时」。
	postCtx, postCancel := context.WithTimeout(ctx, reqTimeout)
	defer postCancel()

	var postWireSent atomic.Bool
	tracedCtx := httptrace.WithClientTrace(postCtx, &httptrace.ClientTrace{
		WroteHeaders: func() { postWireSent.Store(true) },
		WroteRequest: func(httptrace.WroteRequestInfo) { postWireSent.Store(true) },
	})

	headers := map[string]string{
		HeaderColabXSRFToken: xsrfToken,
	}
	postRaw, err := client.doTunnelRequestWithReceipt(tracedCtx, http.MethodPost, "/tun/m/assign", query, headers, token, receipt)
	sentPost := postWireSent.Load()
	if err != nil {
		if !sentPost {
			// 确凿 0 字节发往 POST 上游（如代理拨号/TLS 握手失败），复位 Started 标记允许上层毫秒级切换备胎。
			if receipt != nil {
				receipt.Started = false
			}
			if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil && dialFn != nil {
				return nil, false, fmt.Errorf("%w：建立代理连接超时", ErrCLIProxyFailed)
			}
			return nil, false, classifyNativeTransportErr(ctx, dialFn, err)
		}
		// POST 字节已发往上游：严格区分远端单次请求超时（-> ErrCLIAllocationTimeout）、业务明确拒绝（503/429/412/400/401）与代理中途断流。
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			if receipt != nil {
				receipt.TimedOut = true
			}
			return nil, true, ErrCLIAllocationTimeout
		}
		return nil, true, classifyNativeTransportErr(ctx, dialFn, err)
	}

	var step2 struct {
		Accelerator      string           `json:"accelerator"`
		Endpoint         string           `json:"endpoint"`
		RuntimeProxyInfo RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(postRaw, &step2); err != nil {
		return nil, true, fmt.Errorf("解析谷歌分配提交响应失败: %w", err)
	}
	ep := strings.TrimSpace(step2.Endpoint)
	if ep == "" {
		return nil, true, errors.New("谷歌分配提交响应缺少有效 endpoint")
	}
	return p.finalizeNativeAssignedSession(name, ep, accel, step2.Accelerator, variant, machineShape, step2.RuntimeProxyInfo)
}

func (p *CLIProfile) finalizeNativeAssignedSession(
	name string,
	endpoint string,
	requestedAccel string,
	returnedAccel string,
	variant string,
	machineShape string,
	proxyInfo RuntimeProxyInfo,
) (*CLIListedSession, bool, error) {
	gotAccel := strings.TrimSpace(returnedAccel)
	if gotAccel == "" {
		gotAccel = requestedAccel
	}
	now := time.Now().UTC()
	expiresAt := proxyInfo.ExpiresAt(now)
	if expiresAt.IsZero() {
		expiresAt = now.Add(time.Hour)
	}
	stateEntry := cliSessionStateFileEntry{
		Name:           name,
		Token:          strings.TrimSpace(proxyInfo.Token),
		URL:            strings.TrimSpace(proxyInfo.URL),
		Endpoint:       endpoint,
		TokenExpiresAt: expiresAt.UTC().Format(time.RFC3339),
		Variant:        variant,
		Accelerator:    gotAccel,
		MachineShape:   machineShape,
	}
	if err := p.persistNativeSessionState(stateEntry); err != nil {
		// 即使本地落盘失败，云端实例已真实创建；返回 sentPost=true 让上层经云端清单接管或核对，绝不漏释。
		return nil, true, fmt.Errorf("云端已分配但写入本地会话状态失败: %w", err)
	}
	return &CLIListedSession{
		Name:        name,
		Endpoint:    endpoint,
		Accelerator: gotAccel,
	}, true, nil
}

// nativeStopEndpoint 原生经 HTTP/2 调用 /tun/m/unassign/{endpoint} 停卡，并同步清理本地 sessions.json 与追加历史记录。
func (p *CLIProfile) nativeStopEndpoint(ctx context.Context, name, endpoint string, dialFn DialContextFunc) error {
	client, cleanup, err := p.nativeColabClient(dialFn, 30*time.Second)
	if err != nil {
		return err
	}
	defer cleanup()

	token, err := p.nativeAccessToken(ctx, dialFn, false)
	if err != nil {
		return err
	}
	err = client.Unassign(ctx, token, endpoint)
	if err != nil && isNativeHTTP401(err) {
		token, rErr := p.nativeAccessToken(ctx, dialFn, true)
		if rErr != nil {
			return rErr
		}
		err = client.Unassign(ctx, token, endpoint)
	}
	if err != nil {
		var apiErr *APIError
		// 404 表示云端已释放不存在，继续移除本地别名并交由后续两次强确认核验。
		if !(errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound) {
			return classifyNativeTransportErr(ctx, dialFn, err)
		}
	}
	p.removeNativeSessionState(name, endpoint)
	return nil
}
