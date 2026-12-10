// 本文件实现告警 Webhook 回调地址的保险箱加密落库、视图层脱敏展示与服务端安全解密。
package ledger

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// storedWebhookItem 表示落盘至 system_settings 的加密告警通道结构（完整 URL 经保险箱密文存储，绝不截断丢失令牌）。
type storedWebhookItem struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	Channel      string   `json:"channel"`
	URLEncrypted string   `json:"url_encrypted,omitempty"`
	URLMasked    string   `json:"url_masked,omitempty"`
	URL          string   `json:"url,omitempty"` // 仅用于平滑兼容历史旧格式读取
	Enabled      bool     `json:"enabled"`
	Events       []string `json:"events"`
	HasSecret    bool     `json:"has_secret"`
}

func validateWebhookURL(raw string) error {
	if strings.ContainsAny(raw, "\r\n\x00 ") {
		return fmt.Errorf("%w: 告警 Webhook 地址包含非法空白或控制字符", ErrInvalidLedgerInput)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("%w: 告警 Webhook 地址格式不合法", ErrInvalidLedgerInput)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: 告警 Webhook 仅支持 http 或 https 协议", ErrInvalidLedgerInput)
	}
	return nil
}

func (s *Service) loadStoredWebhooks(ctx context.Context) []storedWebhookItem {
	var raw string
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'webhooks'`).Scan(&raw); err != nil {
		return nil
	}
	var list []storedWebhookItem
	if json.Unmarshal([]byte(raw), &list) != nil {
		return nil
	}
	return list
}

func (s *Service) encodeWebhooksForStorage(incoming []WebhookItem, existing []storedWebhookItem) ([]storedWebhookItem, error) {
	byID := make(map[string]storedWebhookItem, len(existing))
	byName := make(map[string]storedWebhookItem, len(existing))
	for _, old := range existing {
		if id := strings.TrimSpace(old.ID); id != "" {
			byID[id] = old
		}
		if name := strings.TrimSpace(old.Name); name != "" {
			byName[name] = old
		}
	}

	out := make([]storedWebhookItem, 0, len(incoming))
	for _, wh := range incoming {
		name := strings.TrimSpace(wh.Name)
		if name == "" {
			return nil, fmt.Errorf("%w: 告警通道名称不能为空", ErrInvalidLedgerInput)
		}
		events := wh.Events
		if events == nil {
			events = []string{}
		}
		rec := storedWebhookItem{
			ID:        strings.TrimSpace(wh.ID),
			Name:      name,
			Channel:   strings.TrimSpace(wh.Channel),
			Enabled:   wh.Enabled,
			Events:    events,
			HasSecret: wh.HasSecret,
		}
		rawURL := strings.TrimSpace(wh.URL)
		if rawURL != "" {
			// 若前端编辑其他字段时回传脱敏占位串（含 ***），无损保留该通道已有密文，严防清空原 URL。
			if strings.Contains(rawURL, "***") {
				prev, found := byID[rec.ID]
				if !found || rec.ID == "" {
					prev, found = byName[name]
				}
				if found && strings.TrimSpace(prev.URLEncrypted) != "" {
					rec.URLEncrypted = prev.URLEncrypted
					// 重新脱敏历史掩码：旧版本会在掩码里保留第一段路径（可能是机器人令牌）。
					rec.URLMasked = MaskWebhookURL(prev.URLMasked)
					if rec.URLMasked == "" {
						rec.URLMasked = MaskWebhookURL(rawURL)
					}
					out = append(out, rec)
					continue
				}
			}
			if err := validateWebhookURL(rawURL); err != nil {
				return nil, err
			}
			if s.vault == nil {
				return nil, errors.New("加密保险箱未就绪，无法安全保存告警 Webhook 地址")
			}
			enc, err := s.vault.Encrypt(rawURL)
			if err != nil {
				return nil, fmt.Errorf("加密告警 Webhook 地址失败: %w", err)
			}
			rec.URLEncrypted = enc
			rec.URLMasked = MaskWebhookURL(rawURL)
		}
		out = append(out, rec)
	}
	return out, nil
}

func (s *Service) toWebhookViews(stored []storedWebhookItem) []WebhookItem {
	views := make([]WebhookItem, 0, len(stored))
	for _, item := range stored {
		// 不直接信任已存掩码（旧版本掩码会带出路径首段令牌）：能解密时按原值重新脱敏，否则对已存掩码再脱敏一次。
		masked := ""
		if strings.TrimSpace(item.URLEncrypted) != "" && s.vault != nil {
			if plain, err := s.vault.Decrypt(item.URLEncrypted); err == nil && plain != "" {
				masked = MaskWebhookURL(plain)
			} else {
				masked = "***"
			}
		}
		if masked == "" && strings.TrimSpace(item.URLMasked) != "" {
			masked = MaskWebhookURL(item.URLMasked)
		}
		if masked == "" && strings.TrimSpace(item.URL) != "" {
			masked = MaskWebhookURL(item.URL)
		}
		events := item.Events
		if events == nil {
			events = []string{}
		}
		views = append(views, WebhookItem{
			ID:        item.ID,
			Name:      item.Name,
			Channel:   item.Channel,
			URL:       masked,
			Enabled:   item.Enabled,
			Events:    events,
			HasSecret: item.HasSecret,
		})
	}
	return views
}

// GetDecryptedWebhooks 解密读取全部完整告警通道 URL（仅限服务端告警派发器与内部校验调用）。
func (s *Service) GetDecryptedWebhooks(ctx context.Context) ([]DecryptedWebhookItem, error) {
	stored := s.loadStoredWebhooks(ctx)
	out := make([]DecryptedWebhookItem, 0, len(stored))
	for _, item := range stored {
		fullURL := ""
		if strings.TrimSpace(item.URLEncrypted) != "" {
			if s.vault == nil {
				return nil, errors.New("加密保险箱未就绪，无法解密告警 Webhook 地址")
			}
			plain, err := s.vault.Decrypt(item.URLEncrypted)
			if err != nil {
				return nil, fmt.Errorf("解密告警通道「%s」地址失败: %w", item.Name, err)
			}
			fullURL = plain
		} else {
			fullURL = strings.TrimSpace(item.URL)
		}
		out = append(out, DecryptedWebhookItem{
			ID:        item.ID,
			Name:      item.Name,
			Channel:   item.Channel,
			URL:       fullURL,
			Enabled:   item.Enabled,
			Events:    item.Events,
			HasSecret: item.HasSecret,
		})
	}
	return out, nil
}

// WebhookTestRequest 表示发起一次告警通知钩子实测投递的请求参数。
type WebhookTestRequest struct {
	ID      string `json:"id,omitempty" doc:"可选已保存通道编号（提供时直接由服务端解密已托管地址测试）"`
	Name    string `json:"name,omitempty" doc:"通道名称"`
	Channel string `json:"channel,omitempty" doc:"通道类型（generic/feishu/dingtalk/wecom/telegram）"`
	URL     string `json:"url,omitempty" doc:"可选临时待测试完整回调地址"`
}

// WebhookTestResult 表示单次告警通知测试投递结果。
type WebhookTestResult struct {
	OK         bool   `json:"ok" doc:"是否投递成功（2xx）"`
	StatusCode int    `json:"status_code" doc:"目标服务端返回的 HTTP 状态码"`
	LatencyMS  int64  `json:"latency_ms" doc:"本次请求耗时毫秒"`
	Message    string `json:"message" doc:"中文测试回执"`
}

// TestWebhook 对指定已保存通道或临时回调地址发起真实告警连通性测试，内置防内网穿透保护。
func (s *Service) TestWebhook(ctx context.Context, req WebhookTestRequest, actor string) (WebhookTestResult, error) {
	targetURL := strings.TrimSpace(req.URL)
	channel := strings.ToLower(strings.TrimSpace(req.Channel))
	name := strings.TrimSpace(req.Name)

	if targetURL == "" || strings.Contains(targetURL, "***") {
		if strings.TrimSpace(req.ID) == "" && name == "" {
			return WebhookTestResult{}, fmt.Errorf("%w: 请提供待测试的告警通道编号或完整回调地址", ErrInvalidLedgerInput)
		}
		hooks, err := s.GetDecryptedWebhooks(ctx)
		if err != nil {
			return WebhookTestResult{}, err
		}
		found := false
		for _, h := range hooks {
			if (req.ID != "" && h.ID == req.ID) || (req.ID == "" && name != "" && h.Name == name) {
				targetURL = h.URL
				if channel == "" {
					channel = strings.ToLower(strings.TrimSpace(h.Channel))
				}
				if name == "" {
					name = h.Name
				}
				found = true
				break
			}
		}
		if !found || targetURL == "" {
			return WebhookTestResult{}, fmt.Errorf("%w: 未找到对应的已托管告警通知通道", ErrInvalidLedgerInput)
		}
	}

	if err := validateWebhookURL(targetURL); err != nil {
		return WebhookTestResult{}, err
	}
	var pinnedAddrs []netip.Addr
	if !s.allowPrivateHooks {
		var pubErr error
		pinnedAddrs, pubErr = s.assertWebhookURLPublic(ctx, targetURL)
		if pubErr != nil {
			return WebhookTestResult{}, pubErr
		}
	}
	if channel == "" {
		channel = "generic"
	}
	if name == "" {
		name = "测试告警通道"
	}

	res := s.deliverWebhook(ctx, channel, targetURL, "webhook.test", "星穹算力台告警通道连通性测试",
		fmt.Sprintf("通道「%s」连通性测试成功（时间：%s）", name, s.nowISO()), pinnedAddrs)
	auditStatus := "ok"
	if !res.OK {
		auditStatus = "warning"
	}
	s.writeAudit(ctx, actor, "settings.webhook_tested", name, auditStatus, res.Message,
		map[string]any{"channel": channel, "status_code": res.StatusCode, "latency_ms": res.LatencyMS})
	return res, nil
}

// DispatchAlert 向所有已启用且订阅该事件的告警通道广播真实告警（单通道异常互不阻塞）。
func (s *Service) DispatchAlert(ctx context.Context, eventType, title, body string) int {
	hooks, err := s.GetDecryptedWebhooks(ctx)
	if err != nil || len(hooks) == 0 {
		return 0
	}
	sent := 0
	for _, h := range hooks {
		if !h.Enabled || strings.TrimSpace(h.URL) == "" {
			continue
		}
		if len(h.Events) > 0 && !webhookMatchesEvent(h.Events, eventType) {
			continue
		}
		var pinnedAddrs []netip.Addr
		if !s.allowPrivateHooks {
			var pubErr error
			pinnedAddrs, pubErr = s.assertWebhookURLPublic(ctx, h.URL)
			if pubErr != nil {
				continue
			}
		}
		if res := s.deliverWebhook(ctx, h.Channel, h.URL, eventType, title, body, pinnedAddrs); res.OK {
			sent++
		}
	}
	return sent
}

func webhookMatchesEvent(events []string, target string) bool {
	for _, ev := range events {
		clean := strings.TrimSpace(ev)
		if clean == "*" || strings.EqualFold(clean, target) {
			return true
		}
	}
	return false
}

var errWebhookRedirectBlocked = errors.New("安全策略禁止告警回调跟随 HTTP 重定向")

func (s *Service) deliverWebhook(ctx context.Context, channel, targetURL, eventType, title, body string, pinnedAddrs []netip.Addr) WebhookTestResult {
	payload := buildWebhookPayload(channel, eventType, title, body, s.nowISO())
	raw, _ := json.Marshal(payload)
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodPost, targetURL, bytes.NewReader(raw))
	if err != nil {
		return WebhookTestResult{OK: false, Message: "构造告警投递请求失败：" + err.Error()}
	}
	httpReq.Header.Set("Content-Type", "application/json; charset=utf-8")
	httpReq.Header.Set("User-Agent", "ColabNexus-Alert/2.0")

	baseDialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 0}
	transport := &http.Transport{
		Proxy:                 nil, // 显式禁用环境变量代理，防止借出站代理绕过内网隔离。
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: 6 * time.Second,
	}
	if !s.allowPrivateHooks {
		transport.DialContext = func(dCtx context.Context, network, addr string) (net.Conn, error) {
			host, port, splitErr := net.SplitHostPort(addr)
			if splitErr != nil {
				return nil, fmt.Errorf("%w: 目标地址格式异常", ErrInvalidLedgerInput)
			}
			targets := pinnedAddrs
			if len(targets) == 0 {
				var ssrfErr error
				targets, ssrfErr = proxycore.AssertHostDNSSSRFSafe(dCtx, host, s.webhookResolver)
				if ssrfErr != nil {
					return nil, ssrfErr
				}
			}
			var lastErr error
			for _, ip := range targets {
				if !proxycore.IsPublicSafeIP(ip) {
					return nil, fmt.Errorf("%w: 告警目标解析结果命中非公网安全黑名单", ErrInvalidLedgerInput)
				}
				conn, dErr := baseDialer.DialContext(dCtx, network, net.JoinHostPort(ip.String(), port))
				if dErr == nil {
					return conn, nil
				}
				lastErr = dErr
			}
			if lastErr != nil {
				return nil, lastErr
			}
			return nil, fmt.Errorf("%w: 告警目标无可用公网地址", ErrInvalidLedgerInput)
		}
	} else {
		transport.DialContext = baseDialer.DialContext
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{
		Timeout:   8 * time.Second,
		Transport: transport,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errWebhookRedirectBlocked
		},
	}
	started := time.Now()
	resp, err := client.Do(httpReq)
	latMS := max(int64(1), time.Since(started).Milliseconds())
	if err != nil {
		if errors.Is(err, errWebhookRedirectBlocked) {
			return WebhookTestResult{OK: false, LatencyMS: latMS, Message: "告警回调已被安全拦截：禁止跟随 HTTP 重定向跳转"}
		}
		if errors.Is(err, proxycore.ErrSSRFBlocked) || errors.Is(err, ErrInvalidLedgerInput) {
			return WebhookTestResult{OK: false, LatencyMS: latMS, Message: "告警回调已被安全拦截：目标命中私网、回环或云元数据黑名单"}
		}
		return WebhookTestResult{OK: false, LatencyMS: latMS, Message: "告警回调投递失败：连接超时或目标不可达"}
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return WebhookTestResult{
			OK:         true,
			StatusCode: resp.StatusCode,
			LatencyMS:  latMS,
			Message:    fmt.Sprintf("告警测试消息投递成功（HTTP %d，耗时 %d 毫秒）", resp.StatusCode, latMS),
		}
	}
	return WebhookTestResult{
		OK:         false,
		StatusCode: resp.StatusCode,
		LatencyMS:  latMS,
		Message:    fmt.Sprintf("目标服务端返回非成功状态码（HTTP %d）", resp.StatusCode),
	}
}

func buildWebhookPayload(channel, eventType, title, body, ts string) map[string]any {
	fullText := fmt.Sprintf("【%s】\n%s\n时间：%s", title, body, ts)
	switch strings.ToLower(strings.TrimSpace(channel)) {
	case "feishu":
		return map[string]any{"msg_type": "text", "content": map[string]any{"text": fullText}}
	case "dingtalk", "wecom":
		return map[string]any{"msgtype": "text", "text": map[string]any{"content": fullText}}
	case "telegram":
		return map[string]any{"text": fullText}
	default:
		return map[string]any{
			"event":     eventType,
			"title":     title,
			"message":   body,
			"timestamp": ts,
			"source":    "colab-nexus-v2",
		}
	}
}

func (s *Service) assertWebhookURLPublic(ctx context.Context, raw string) ([]netip.Addr, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, fmt.Errorf("%w: 告警地址格式无效", ErrInvalidLedgerInput)
	}
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(u.Hostname())), ".")
	if host == "" {
		return nil, fmt.Errorf("%w: 告警回调缺少目标主机名", ErrInvalidLedgerInput)
	}
	pinned, ssrfErr := proxycore.AssertHostDNSSSRFSafe(ctx, host, s.webhookResolver)
	if ssrfErr != nil {
		return nil, fmt.Errorf("%w: %s", ErrInvalidLedgerInput, ssrfErr.Error())
	}
	return pinned, nil
}

func assertWebhookURLPublic(ctx context.Context, raw string) error {
	var tmp Service
	_, err := tmp.assertWebhookURLPublic(ctx, raw)
	return err
}

func isPrivateOrLoopbackIP(ip net.IP) bool {
	if ip == nil {
		return true
	}
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	return !proxycore.IsPublicSafeIP(addr.Unmap())
}
