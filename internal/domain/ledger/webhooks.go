// 本文件实现告警 Webhook 回调地址的保险箱加密落库、视图层脱敏展示与服务端安全解密。
package ledger

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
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
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("%w: 告警 Webhook 地址包含非法空白或控制字符", ErrInvalidLedgerInput)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" {
		return fmt.Errorf("%w: 告警 Webhook 地址格式不合法", ErrInvalidLedgerInput)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return fmt.Errorf("%w: 告警 Webhook 仅支持 http 或 https 协议", ErrInvalidLedgerInput)
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%w: 告警 Webhook 端口不能为空", ErrInvalidLedgerInput)
	}
	if port := u.Port(); port != "" {
		n, pErr := strconv.ParseUint(port, 10, 16)
		if pErr != nil || n == 0 {
			return fmt.Errorf("%w: 告警 Webhook 端口须在 1 至 65535 之间", ErrInvalidLedgerInput)
		}
	}
	rawHost := strings.TrimSpace(u.Hostname())
	host := strings.TrimSuffix(strings.ToLower(strings.Trim(rawHost, "[]")), ".")
	if host == "" || strings.ContainsRune(rawHost, '%') {
		return fmt.Errorf("%w: 告警 Webhook 地址缺少有效主机名", ErrInvalidLedgerInput)
	}
	return nil
}

// isMaskedWebhookURL 仅识别服务端视图层回显的脱敏掩码形态（"***"、".../***"、"...?***"），
// 避免将路径中间合法包含 "***" 的真实新回调地址误判为脱敏掩码。
func isMaskedWebhookURL(raw string) bool {
	clean := strings.TrimSpace(raw)
	return clean == "***" || (hasWebhookPlaceholder(clean) && clean == MaskWebhookURL(clean))
}

func hasWebhookPlaceholder(raw string) bool {
	clean := strings.TrimSpace(raw)
	if strings.HasSuffix(clean, "/***") || strings.HasSuffix(clean, "?***") {
		return true
	}
	u, err := url.Parse(clean)
	if err != nil {
		return false
	}
	// 基于解析后的路径与查询串拦截追加参数、子路径、额外键或锚点对脱敏掩码的篡改绕过。
	return (u.User != nil && u.User.Username() == "***") ||
		u.Path == "/***" || strings.HasPrefix(u.Path, "/***/") || strings.HasSuffix(u.Path, "/***") ||
		u.RawQuery == "***" || strings.HasPrefix(u.RawQuery, "***&")
}

func checkWebhookPlaceholder(raw string) error {
	if hasWebhookPlaceholder(raw) && !isMaskedWebhookURL(raw) {
		return fmt.Errorf("%w：请重新填写完整的告警地址，不能直接修改脱敏地址", ErrInvalidLedgerInput)
	}
	return nil
}

func (s *Service) decodeStoredWebhooks(raw string) ([]storedWebhookItem, error) {
	var list []storedWebhookItem
	if err := json.Unmarshal([]byte(raw), &list); err != nil || list == nil {
		return nil, errors.New("已存告警通道配置无法解析为列表")
	}
	ids := make(map[string]int, len(list))
	for i := range list {
		list[i].ID = strings.TrimSpace(list[i].ID)
		ids[list[i].ID]++
	}
	// 历史无编号记录只读时也要能被识别。完整记录由保险箱做键控派生，
	// 无关条目换位不改变编号；仅内容完全相同的副本需要顺延后缀。
	suffix := make(map[string]int)
	for i, item := range list {
		if item.ID != "" && ids[item.ID] == 1 {
			continue
		}
		record, err := json.Marshal(item)
		if err != nil {
			return nil, err
		}
		digest := s.vault.OpaqueRecordID("legacy-webhooks-v1", record)
		if digest == "" {
			continue
		}
		base := "wh-legacy-" + digest
		id := base
		for ids[id] > 0 {
			suffix[base]++
			id = fmt.Sprintf("%s-%d", base, suffix[base])
		}
		ids[id] = 1
		list[i].ID = id
	}
	return list, nil
}

func (s *Service) readStoredWebhooks(row *sql.Row) ([]storedWebhookItem, error) {
	var raw string
	err := row.Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取告警通道配置失败: %w", err)
	}
	return s.decodeStoredWebhooks(raw)
}

const (
	webhookRowQuery        = "SELECT value_json FROM system_settings WHERE key='webhooks'"
	webhookRevisionKey     = "webhooks_revision"
	initialWebhookRevision = "initial"
)

var errWebhookRevisionConflict = errors.New("告警通道列表已更新，请核对最新内容后重新保存")

func decodeWebhookRevision(raw string) string {
	var revision uuid.UUID
	if err := json.Unmarshal([]byte(raw), &revision); err != nil || revision == uuid.Nil {
		// 旧客户端的修订已失效，同时维持普通设置可读，下次保存会生成新的修订。
		return "invalid"
	}
	return revision.String()
}

func checkWebhookRevision(ctx context.Context, tx *sql.Tx, expected string) error {
	current := initialWebhookRevision
	var raw string
	err := tx.QueryRowContext(ctx, "SELECT value_json FROM system_settings WHERE key=?", webhookRevisionKey).Scan(&raw)
	if err == nil {
		current = decodeWebhookRevision(raw)
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if current != expected {
		return errWebhookRevisionConflict
	}
	return nil
}

func (s *Service) prepareWebhooksInTx(ctx context.Context, tx *sql.Tx, incoming []WebhookItem, expected *string, now string) ([]storedWebhookItem, error) {
	query := webhookRowQuery
	if s.store.Dialect == db.DialectPostgres {
		// 首次写入也须有可以锁定的行。校验失败会连这条空记录一同回滚。
		if _, err := tx.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at)
			VALUES('webhooks','[]',?) ON CONFLICT(key) DO NOTHING`, now); err != nil {
			return nil, err
		}
		query += " FOR UPDATE"
	}
	existing, err := s.readStoredWebhooks(tx.QueryRowContext(ctx, query))
	if err != nil {
		return nil, err
	}
	// 已取得通道行写锁。PG 等待前一个事务提交后，用新语句读取其最新修订。
	if expected != nil {
		if err := checkWebhookRevision(ctx, tx, *expected); err != nil {
			return nil, err
		}
	}
	channels, err := s.encodeWebhooksForStorage(incoming, existing)
	if err != nil {
		return nil, err
	}
	if err := upsertSettingInTx(ctx, tx, webhookRevisionKey, uuid.NewString(), now); err != nil {
		return nil, err
	}
	return channels, nil
}

func (s *Service) encodeWebhooksForStorage(incoming []WebhookItem, existing []storedWebhookItem) ([]storedWebhookItem, error) {
	if len(incoming) > max(64, len(existing)) {
		return nil, fmt.Errorf("%w: 告警通道最多允许 64 个，请先减少通道数量", ErrInvalidLedgerInput)
	}
	byID := make(map[string]storedWebhookItem, len(existing))
	byName := make(map[string][]storedWebhookItem, len(existing))
	for _, old := range existing {
		if id := strings.TrimSpace(old.ID); id != "" {
			byID[id] = old
		}
		if name := strings.TrimSpace(old.Name); name != "" {
			byName[name] = append(byName[name], old)
		}
	}

	out := make([]storedWebhookItem, 0, len(incoming))
	savedIDs := make(map[string]bool, len(incoming))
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
			HasSecret: false, // 当前版本未启用回调签名密钥，服务端强制置为 false 防虚假状态标识。
		}
		if hasDisallowedBackupControl(rec.ID, false) || hasDisallowedBackupControl(rec.Name, false) || hasDisallowedBackupControl(rec.Channel, false) {
			return nil, fmt.Errorf("%w: 告警通道名称、编号或类型包含非法控制字符", ErrInvalidLedgerInput)
		}
		rawURL := strings.TrimSpace(wh.URL)
		if rawURL == "" {
			if wh.Enabled {
				return nil, fmt.Errorf("%w: 已启用的告警通道必须填写有效的回调地址", ErrInvalidLedgerInput)
			}
		} else {
			if err := checkWebhookPlaceholder(rawURL); err != nil {
				return nil, err
			}
			if isMaskedWebhookURL(rawURL) {
				prev, found := byID[rec.ID]
				// 旧客户端可能没有发送编号。只在名称唯一时兼容原有的切换开关等操作。
				if rec.ID == "" && len(byName[name]) == 1 {
					prev, found = byName[name][0], true
				}
				if !found {
					return nil, fmt.Errorf("%w: 无法确认脱敏地址对应的通道，请刷新列表或重新填写完整地址", ErrInvalidLedgerInput)
				}
				full, err := s.storedWebhookAddress(prev)
				if err != nil {
					return nil, err
				}
				if full == "" || isMaskedWebhookURL(full) || (rawURL != "***" && rawURL != MaskWebhookURL(full)) {
					return nil, fmt.Errorf("%w: 无法确认原告警地址，请刷新列表或重新填写完整地址", ErrInvalidLedgerInput)
				}
				rec.ID = prev.ID
				rec.URLEncrypted = prev.URLEncrypted
				rawURL = full
			}
			if err := validateWebhookURL(rawURL); err != nil {
				return nil, err
			}
			if s.vault == nil {
				return nil, errors.New("加密保险箱未就绪，无法安全保存告警 Webhook 地址")
			}
			if rec.URLEncrypted == "" {
				enc, err := s.vault.Encrypt(rawURL)
				if err != nil {
					return nil, fmt.Errorf("加密告警 Webhook 地址失败: %w", err)
				}
				rec.URLEncrypted = enc
			}
			rec.URLMasked = MaskWebhookURL(rawURL)
		}
		if rec.ID == "" {
			rec.ID = "wh-" + uuid.NewString()
		}
		if savedIDs[rec.ID] {
			return nil, fmt.Errorf("%w: 告警通道编号重复，请刷新列表后重试", ErrInvalidLedgerInput)
		}
		savedIDs[rec.ID] = true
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
			HasSecret: false,
		})
	}
	return views
}

// GetDecryptedWebhooks 解密读取全部完整告警通道 URL（仅限服务端告警派发器与内部校验调用）。
// 采用单条容错隔离策略：某条通道密文损坏或无法解密时记录告警日志并跳过，绝不中断整批读取。
func (s *Service) GetDecryptedWebhooks(ctx context.Context) ([]DecryptedWebhookItem, error) {
	stored, err := s.readStoredWebhooks(s.store.Reader().QueryRowContext(ctx, webhookRowQuery))
	if err != nil {
		return nil, err
	}
	out := make([]DecryptedWebhookItem, 0, len(stored))
	for _, item := range stored {
		fullURL, decErr := s.storedWebhookAddress(item)
		if decErr != nil {
			log.Printf("[告警通道] 跳过解密失败的通道（id=%s enabled=%v）: 密文无法解密或保险箱未就绪", item.ID, item.Enabled)
			continue
		}
		out = append(out, DecryptedWebhookItem{
			ID:        item.ID,
			Name:      item.Name,
			Channel:   item.Channel,
			URL:       fullURL,
			Enabled:   item.Enabled,
			Events:    item.Events,
			HasSecret: false,
		})
	}
	return out, nil
}

func (s *Service) storedWebhookAddress(item storedWebhookItem) (string, error) {
	if strings.TrimSpace(item.URLEncrypted) == "" {
		return strings.TrimSpace(item.URL), nil
	}
	if s.vault == nil {
		return "", errors.New("加密保险箱未就绪，无法解密告警 Webhook 地址")
	}
	plain, err := s.vault.Decrypt(item.URLEncrypted)
	if err != nil {
		return "", fmt.Errorf("解密告警通道地址失败: %w", err)
	}
	return plain, nil
}

// WebhookTestRequest 表示发起一次告警通知钩子实测投递的请求参数。
type WebhookTestRequest struct {
	ID      string `json:"id,omitempty" doc:"可选已保存通道编号（提供时直接由服务端解密已托管地址测试）"`
	Name    string `json:"name,omitempty" doc:"通道名称"`
	Channel string `json:"channel,omitempty" doc:"通道类型（generic/telegram/discord/feishu/dingtalk/wecom）"`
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
	reqID := strings.TrimSpace(req.ID)

	if err := checkWebhookPlaceholder(targetURL); err != nil {
		return WebhookTestResult{}, err
	}
	if targetURL == "" || isMaskedWebhookURL(targetURL) {
		if reqID == "" && name == "" {
			return WebhookTestResult{}, fmt.Errorf("%w: 请提供待测试的告警通道编号或完整回调地址", ErrInvalidLedgerInput)
		}
		stored, err := s.readStoredWebhooks(s.store.Reader().QueryRowContext(ctx, webhookRowQuery))
		if err != nil {
			return WebhookTestResult{}, err
		}
		var matched *storedWebhookItem
		nameMatches := 0
		for i := range stored {
			h := &stored[i]
			if reqID != "" {
				if h.ID == reqID {
					matched = h
					break
				}
				continue
			}
			if name != "" && strings.TrimSpace(h.Name) == name {
				nameMatches++
				matched = h
			}
		}
		if reqID == "" && nameMatches > 1 {
			return WebhookTestResult{}, fmt.Errorf("%w: 存在多个同名告警通道，请提供通道编号进行测试", ErrInvalidLedgerInput)
		}
		if matched == nil {
			return WebhookTestResult{}, fmt.Errorf("%w: 未找到对应的已托管告警通知通道", ErrInvalidLedgerInput)
		}
		// 仅对目标通道执行单条解密，避免无关通道密文损坏拖垮其他健康通道测试。
		decURL, err := s.storedWebhookAddress(*matched)
		if err != nil {
			return WebhookTestResult{}, err
		}
		if targetURL != "" && targetURL != "***" && targetURL != MaskWebhookURL(decURL) {
			return WebhookTestResult{}, fmt.Errorf("%w：脱敏地址与已保存通道不匹配，请重填完整地址", ErrInvalidLedgerInput)
		}
		targetURL = strings.TrimSpace(decURL)
		if channel == "" {
			channel = strings.ToLower(strings.TrimSpace(matched.Channel))
		}
		if name == "" {
			name = matched.Name
		}
		if targetURL == "" {
			return WebhookTestResult{}, fmt.Errorf("%w: 目标告警通知通道尚未配置有效回调地址", ErrInvalidLedgerInput)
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

// DispatchAlert 向所有已启用且订阅该事件的告警通道广播真实告警（单通道异常或解密失败互不阻塞）。
func (s *Service) DispatchAlert(ctx context.Context, eventType, title, body string) int {
	stored, err := s.readStoredWebhooks(s.store.Reader().QueryRowContext(ctx, webhookRowQuery))
	if err != nil {
		log.Printf("[告警派发] 读取告警通道配置失败: %v", err)
		return 0
	}
	if len(stored) == 0 {
		return 0
	}
	var sent atomic.Int32
	var wg sync.WaitGroup
	slots := make(chan struct{}, 4)

dispatchLoop:
	for _, item := range stored {
		if ctx.Err() != nil {
			break
		}
		if !item.Enabled {
			continue
		}
		if len(item.Events) > 0 && !webhookMatchesEvent(item.Events, eventType) {
			continue
		}
		fullURL, decErr := s.storedWebhookAddress(item)
		if decErr != nil {
			log.Printf("[告警派发] 跳过解密失败的已启用通道（id=%s）: 密文无法解密或保险箱未就绪", item.ID)
			continue
		}
		fullURL = strings.TrimSpace(fullURL)
		if fullURL == "" {
			continue
		}
		select {
		case slots <- struct{}{}:
		case <-ctx.Done():
			break dispatchLoop
		}
		if ctx.Err() != nil {
			<-slots
			break
		}
		target := DecryptedWebhookItem{
			ID:      item.ID,
			Name:    item.Name,
			Channel: item.Channel,
			URL:     fullURL,
			Enabled: item.Enabled,
			Events:  item.Events,
		}
		wg.Add(1)
		go func(h DecryptedWebhookItem) {
			defer wg.Done()
			defer func() { <-slots }()
			if ctx.Err() != nil {
				return
			}
			var pinnedAddrs []netip.Addr
			if !s.allowPrivateHooks {
				dnsCtx, dnsCancel := context.WithTimeout(ctx, 4*time.Second)
				var pubErr error
				pinnedAddrs, pubErr = s.assertWebhookURLPublic(dnsCtx, h.URL)
				dnsCancel()
				if pubErr != nil {
					return
				}
			}
			if res := s.deliverWebhook(ctx, h.Channel, h.URL, eventType, title, body, pinnedAddrs); res.OK {
				sent.Add(1)
			}
		}(target)
	}
	wg.Wait()
	return int(sent.Load())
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

const (
	// maxWebhookDialAddrs 限制单次告警投递最多尝试的公网 IP 数量（IPv4 优先），防止多 IP 串行耗尽 8 秒总超时。
	maxWebhookDialAddrs  = 4
	webhookSingleDialMax = 3 * time.Second
	webhookSingleDialMin = 1200 * time.Millisecond
)

// prepareWebhookDialAddrs 先对全部候选地址做公网安全黑名单复核，再去重按 IPv4 优先排序并限制上限。
func prepareWebhookDialAddrs(targets []netip.Addr) ([]netip.Addr, error) {
	v4 := make([]netip.Addr, 0, len(targets))
	v6 := make([]netip.Addr, 0, len(targets))
	seen := make(map[netip.Addr]struct{}, len(targets))
	for _, raw := range targets {
		ip := raw.Unmap()
		if !proxycore.IsPublicSafeIP(ip) {
			return nil, fmt.Errorf("%w: 告警目标解析结果命中非公网安全黑名单", ErrInvalidLedgerInput)
		}
		if _, dup := seen[ip]; dup {
			continue
		}
		seen[ip] = struct{}{}
		if ip.Is4() {
			v4 = append(v4, ip)
		} else {
			v6 = append(v6, ip)
		}
	}
	ordered := append(v4, v6...)
	if len(ordered) > maxWebhookDialAddrs {
		ordered = ordered[:maxWebhookDialAddrs]
	}
	return ordered, nil
}

func webhookDialAttemptTimeout(dCtx context.Context, addrsLeft int) time.Duration {
	remaining := 8 * time.Second
	if deadline, ok := dCtx.Deadline(); ok {
		remaining = time.Until(deadline)
	}
	if remaining <= 0 {
		return 0
	}
	if addrsLeft <= 1 {
		if remaining > 4*time.Second {
			return 4 * time.Second
		}
		return remaining
	}
	budget := remaining / time.Duration(addrsLeft)
	if remaining > webhookSingleDialMin && budget < webhookSingleDialMin {
		budget = webhookSingleDialMin
	}
	if budget > webhookSingleDialMax {
		budget = webhookSingleDialMax
	}
	if budget > remaining {
		budget = remaining
	}
	return budget
}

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

	baseDialer := &net.Dialer{Timeout: 4 * time.Second, KeepAlive: 0}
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
			ordered, prepErr := prepareWebhookDialAddrs(targets)
			if prepErr != nil {
				return nil, prepErr
			}
			var lastErr error
			for i, ip := range ordered {
				if err := dCtx.Err(); err != nil {
					return nil, err
				}
				budget := webhookDialAttemptTimeout(dCtx, len(ordered)-i)
				if budget <= 0 {
					return nil, context.DeadlineExceeded
				}
				attemptCtx, attemptCancel := context.WithTimeout(dCtx, budget)
				conn, dErr := baseDialer.DialContext(attemptCtx, network, net.JoinHostPort(ip.String(), port))
				attemptCancel()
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
	case "discord":
		// 以 Unicode 字符计数，避免截断多字节文本或把告警中的用户输入当作群组提及。
		text := []rune(fullText)
		if len(text) > 2000 {
			fullText = string(text[:1999]) + "…"
		}
		return map[string]any{"content": fullText, "allowed_mentions": map[string]any{"parse": []string{}}}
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
