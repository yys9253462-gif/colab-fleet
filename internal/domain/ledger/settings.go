// 本文件实现系统全局设置（含默认出口代理加密脱敏存储）与新手引导向导进度持久化读写。
package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const (
	minKeepAliveIntervalSeconds = 60
	maxKeepAliveIntervalSeconds = 1800
)

// GetSettings 读取系统设置并保证所有敏感代理与告警 Webhook 字段仅在视图层输出脱敏掩码。
func (s *Service) GetSettings(ctx context.Context) (SystemSettingsOut, error) {
	return s.readSettings(ctx, s.store.Reader())
}

func (s *Service) readSettings(ctx context.Context, reader ledgerReader) (SystemSettingsOut, error) {
	out := SystemSettingsOut{
		SiteTitle:                       "星穹算力台",
		PrivacyMaskDefault:              false,
		BillingReconcileIntervalSeconds: s.settings.BillingReconcileIntervalSec,
		KeepAliveDefaultIntervalSeconds: 300,
		Webhooks:                        make([]WebhookItem, 0),
		WebhooksRevision:                initialWebhookRevision,
		UpdatedAt:                       s.nowISO(),
	}
	if out.BillingReconcileIntervalSeconds < 60 || out.BillingReconcileIntervalSeconds > 86400 {
		out.BillingReconcileIntervalSeconds = 900
	}

	rows, err := reader.QueryContext(ctx, `SELECT key, value_json, updated_at FROM system_settings`)
	if err != nil {
		return SystemSettingsOut{}, fmt.Errorf("读取系统设置失败: %w", err)
	}
	defer rows.Close()

	var latestUpdated, runtimeMode, legacyMode string
	for rows.Next() {
		var k, raw, upd string
		if scanErr := rows.Scan(&k, &raw, &upd); scanErr != nil {
			return SystemSettingsOut{}, scanErr
		}
		if upd > latestUpdated {
			latestUpdated = upd
		}
		switch k {
		case "runtime_mode":
			runtimeMode = raw
		case "mode":
			legacyMode = raw
		case "site_title":
			var v string
			if json.Unmarshal([]byte(raw), &v) == nil && strings.TrimSpace(v) != "" {
				out.SiteTitle = strings.TrimSpace(v)
			}
		case "privacy_mask_default":
			var v bool
			if json.Unmarshal([]byte(raw), &v) == nil {
				out.PrivacyMaskDefault = v
			}
		case "default_proxy_encrypted":
			var enc string
			if json.Unmarshal([]byte(raw), &enc) == nil && strings.TrimSpace(enc) != "" {
				out.HasDefaultProxy = true
				if s.vault != nil {
					if plain, decErr := s.vault.Decrypt(enc); decErr == nil && plain != "" {
						out.DefaultProxyMasked = MaskProxyURL(plain)
					} else {
						out.DefaultProxyMasked = "***"
						out.DefaultProxyDecryptFailed = true
						slog.Warn("解密系统默认出口代理失败，可能主密钥已变更或密文损坏")
					}
				} else {
					out.DefaultProxyMasked = "***"
					out.DefaultProxyDecryptFailed = true
					slog.Warn("加密保险箱未就绪，无法解密系统默认出口代理")
				}
			}
		case "hf_token_encrypted":
			var enc string
			if json.Unmarshal([]byte(raw), &enc) == nil && strings.TrimSpace(enc) != "" {
				out.HasHFToken = true
				if s.vault != nil {
					if plain, decErr := s.vault.Decrypt(enc); decErr == nil && plain != "" {
						out.HFTokenMasked = MaskHFToken(plain)
					} else {
						out.HFTokenMasked = "***"
						out.HFTokenDecryptFailed = true
						slog.Warn("解密系统 HuggingFace 门禁令牌失败，可能主密钥已变更或密文损坏")
					}
				} else {
					out.HFTokenMasked = "***"
					out.HFTokenDecryptFailed = true
					slog.Warn("加密保险箱未就绪，无法解密系统 HuggingFace 门禁令牌")
				}
			}
		case "billing_reconcile_interval_seconds":
			var v int
			if json.Unmarshal([]byte(raw), &v) == nil && v >= 60 && v <= 86400 {
				out.BillingReconcileIntervalSeconds = v
			}
		case "keep_alive_default_interval_seconds":
			var v int
			if json.Unmarshal([]byte(raw), &v) == nil && v >= minKeepAliveIntervalSeconds && v <= maxKeepAliveIntervalSeconds {
				out.KeepAliveDefaultIntervalSeconds = v
			}
		case "webhooks":
			stored, err := s.decodeStoredWebhooks(raw)
			if err != nil {
				// 通道配置损坏时，其余设置仍可使用；null 区别于合法空列表 []，并记录脱敏告警日志。
				out.Webhooks = nil
				slog.Warn("解析系统外部告警通道配置失败，已存 JSON 不可读")
				continue
			}
			out.Webhooks = s.toWebhookViews(stored)
		case webhookRevisionKey:
			out.WebhooksRevision = decodeWebhookRevision(raw)
		}
	}
	if err := rows.Err(); err != nil {
		return SystemSettingsOut{}, err
	}
	out.HasEnvHFToken = strings.TrimSpace(os.Getenv("HF_TOKEN")) != "" || strings.TrimSpace(os.Getenv("HUGGING_FACE_HUB_TOKEN")) != ""
	out.Mode = string(core.RuntimeModeFromSettings(runtimeMode, legacyMode, s.settings.Mode))
	if latestUpdated != "" {
		out.UpdatedAt = latestUpdated
	}
	return out, nil
}

// UpdateSettings 校验并原子更新系统全局设置（代理地址入库加密，严禁非法协议与越界周期）。
func (s *Service) UpdateSettings(ctx context.Context, req UpdateSettingsRequest, actor string) (SystemSettingsOut, error) {
	updates := make(map[string]any)

	if req.Mode != nil {
		m := strings.ToLower(strings.TrimSpace(*req.Mode))
		if m != string(core.ModeLive) && m != string(core.ModeSimulation) {
			return SystemSettingsOut{}, fmt.Errorf("%w: 运行模式仅允许 live 或 simulation", ErrInvalidLedgerInput)
		}
		updates["runtime_mode"] = m
	}
	if req.SiteTitle != nil {
		title := strings.TrimSpace(*req.SiteTitle)
		if title == "" || len([]rune(title)) > 60 || hasDisallowedBackupControl(title, false) {
			return SystemSettingsOut{}, fmt.Errorf("%w: 站点标题不能为空、不得包含控制字符且不得超过 60 字", ErrInvalidLedgerInput)
		}
		updates["site_title"] = title
	}
	if req.PrivacyMaskDefault != nil {
		updates["privacy_mask_default"] = *req.PrivacyMaskDefault
	}
	if req.DefaultProxyURL != nil {
		rawProxy := strings.TrimSpace(*req.DefaultProxyURL)
		if rawProxy == "" {
			updates["default_proxy_encrypted"] = ""
		} else {
			// S64-A29-02：拦截将 GET /api/settings 脱敏掩码（如 http://***@host:port）原样回传覆写真实代理凭据。
			if isMaskedProxyPlaceholder(rawProxy) {
				return SystemSettingsOut{}, fmt.Errorf("%w: 禁止将脱敏掩码或占位符回传保存为默认出口代理，如需保留原代理请省略该字段", ErrInvalidLedgerInput)
			}
			if err := validateProxyURLContext(ctx, rawProxy); err != nil {
				return SystemSettingsOut{}, err
			}
			if s.vault == nil {
				return SystemSettingsOut{}, errors.New("加密保险箱未就绪，无法安全保存出口代理")
			}
			enc, err := s.vault.Encrypt(rawProxy)
			if err != nil {
				return SystemSettingsOut{}, fmt.Errorf("加密默认出口代理失败: %w", err)
			}
			updates["default_proxy_encrypted"] = enc
		}
	}
	if req.HFToken != nil {
		rawTok := strings.TrimSpace(*req.HFToken)
		if rawTok == "" {
			updates["hf_token_encrypted"] = ""
		} else {
			if len(rawTok) > 512 {
				return SystemSettingsOut{}, fmt.Errorf("%w: HuggingFace 令牌长度不能超过 512 字节", ErrInvalidLedgerInput)
			}
			if isMaskedHFTokenPlaceholder(rawTok) {
				return SystemSettingsOut{}, fmt.Errorf("%w: 禁止将脱敏掩码或占位符回传保存为 HuggingFace 令牌，如需保留原令牌请省略该字段", ErrInvalidLedgerInput)
			}
			safeTok, err := runtimes.SanitizeShellValue(rawTok, "hf_token")
			if err != nil {
				return SystemSettingsOut{}, fmt.Errorf("%w: %v", ErrInvalidLedgerInput, err)
			}
			if s.vault == nil {
				return SystemSettingsOut{}, errors.New("加密保险箱未就绪，无法安全保存 HuggingFace 令牌")
			}
			enc, err := s.vault.Encrypt(safeTok)
			if err != nil {
				return SystemSettingsOut{}, fmt.Errorf("加密保存 HuggingFace 令牌失败: %w", err)
			}
			updates["hf_token_encrypted"] = enc
		}
	}
	if req.BillingReconcileIntervalSeconds != nil {
		v := *req.BillingReconcileIntervalSeconds
		if v < 60 || v > 86400 {
			return SystemSettingsOut{}, fmt.Errorf("%w: 账单对账周期必须在 60~86400 秒之间", ErrInvalidLedgerInput)
		}
		updates["billing_reconcile_interval_seconds"] = v
	}
	if req.KeepAliveDefaultIntervalSeconds != nil {
		v := *req.KeepAliveDefaultIntervalSeconds
		if v < minKeepAliveIntervalSeconds || v > maxKeepAliveIntervalSeconds {
			return SystemSettingsOut{}, fmt.Errorf("%w: 默认保活周期必须在 60~1800 秒之间", ErrInvalidLedgerInput)
		}
		updates["keep_alive_default_interval_seconds"] = v
	}
	if len(updates) > 0 || req.Webhooks != nil {
		nowISO := s.nowISO()
		var saved SystemSettingsOut
		var changedKeys []string
		err := db.RunWithRetry(ctx, 5, func() error {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			// 先按字典序写入所有小于 "webhooks" 的键，再锁定并校验告警通道行，最后按字典序写入 "webhooks"、"webhooks_revision"
			// 及剩余键，确保 PostgreSQL 并发多键更新时所有 system_settings 行锁严格遵循全局字典序，杜绝 AB-BA 死锁（40P01）。
			var beforeKeys []string
			tailUpdates := make(map[string]any, len(updates)+2)
			auditKeys := make([]string, 0, len(updates)+1)
			for k, v := range updates {
				auditKeys = append(auditKeys, k)
				if req.Webhooks != nil && k < "webhooks" {
					beforeKeys = append(beforeKeys, k)
				} else {
					tailUpdates[k] = v
				}
			}
			slices.Sort(beforeKeys)
			for _, k := range beforeKeys {
				if err := upsertSettingInTx(ctx, tx, k, updates[k], nowISO); err != nil {
					return err
				}
			}
			if req.Webhooks != nil {
				channels, nextRev, err := s.prepareWebhooksInTx(ctx, tx, *req.Webhooks, req.ExpectedWebhooksRevision, nowISO)
				if err != nil {
					return err
				}
				tailUpdates["webhooks"] = channels
				tailUpdates[webhookRevisionKey] = nextRev
				auditKeys = append(auditKeys, "webhooks")
			}
			tailKeys := make([]string, 0, len(tailUpdates))
			for k := range tailUpdates {
				tailKeys = append(tailKeys, k)
			}
			slices.Sort(tailKeys)
			for _, k := range tailKeys {
				if err := upsertSettingInTx(ctx, tx, k, tailUpdates[k], nowISO); err != nil {
					return err
				}
			}
			slices.Sort(auditKeys)
			// 回执和写入来自同一事务，配置无法读出时也不会留下已提交的部分修改。
			view, err := s.readSettings(ctx, tx)
			if err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			saved = view
			changedKeys = auditKeys
			return nil
		})
		if err != nil {
			return SystemSettingsOut{}, fmt.Errorf("写入系统设置失败: %w", err)
		}
		s.InvalidatePreflightCache()
		s.writeAudit(ctx, actor, "settings.updated", "system_settings", "ok",
			fmt.Sprintf("更新系统全局设置（共 %d 项）", len(changedKeys)),
			map[string]any{"keys": changedKeys})
		return saved, nil
	}
	return s.GetSettings(ctx)
}

type storedOnboarding struct {
	Completed      bool     `json:"completed"`
	Dismissed      bool     `json:"dismissed"`
	CurrentStep    int      `json:"current_step"`
	CompletedSteps []string `json:"completed_steps"`
	UpdatedAt      string   `json:"updated_at"`
}

// GetOnboarding 查询新手向导进度并结合库内实时资产返回自动探测状态。
func (s *Service) GetOnboarding(ctx context.Context) (OnboardingStateOut, error) {
	reader := s.store.Reader()
	st, err := readOnboardingProgress(reader.QueryRowContext(ctx, onboardingProgressSQL), s.nowISO())
	if err != nil {
		return OnboardingStateOut{}, err
	}
	return s.onboardingView(ctx, reader, st)
}

const onboardingProgressSQL = `SELECT value_json, updated_at FROM system_settings WHERE key = 'onboarding_state'`

func readOnboardingProgress(row *sql.Row, nowISO string) (storedOnboarding, error) {
	var raw, updated string
	err := row.Scan(&raw, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return storedOnboarding{CurrentStep: 1, CompletedSteps: []string{}, UpdatedAt: nowISO}, nil
	}
	if err != nil {
		return storedOnboarding{}, err
	}
	var st *storedOnboarding
	if err := json.Unmarshal([]byte(raw), &st); err != nil || st == nil {
		return storedOnboarding{}, errors.New("已保存的新手引导进度无法解析")
	}
	if updated != "" {
		st.UpdatedAt = updated
	} else if st.UpdatedAt == "" {
		st.UpdatedAt = nowISO
	}
	if st.CurrentStep < 1 || st.CurrentStep > 5 {
		st.CurrentStep = 1
	}
	if st.CompletedSteps == nil {
		st.CompletedSteps = []string{}
	}
	return *st, nil
}

func (s *Service) onboardingView(ctx context.Context, reader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, st storedOnboarding) (OnboardingStateOut, error) {
	mode, err := core.ReadRuntimeMode(ctx, reader, s.settings.Mode)
	if err != nil {
		return OnboardingStateOut{}, fmt.Errorf("读取新手引导运行模式失败: %w", err)
	}
	var hasAccount, hasSource, hasNode, hasDeployment, hasProxy, hasInference bool
	err = reader.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM accounts),
		(EXISTS (SELECT 1 FROM accounts WHERE role IN ('compute','hybrid') AND status = 'active'
		         AND (? = 'simulation'
		              OR credentials_encrypted <> ''
		              OR EXISTS (SELECT 1 FROM cli_account_environments e WHERE e.result_status = 'registered' AND e.id = accounts.cli_profile_dir AND e.account_id = accounts.id)))
		 OR EXISTS (SELECT 1 FROM pool_nodes WHERE source_type = 'ssh' AND mode = ? AND status IN ('running','warm'))),
		EXISTS (SELECT 1 FROM pool_nodes WHERE mode = ? AND status IN ('running','warm')),
		EXISTS (SELECT 1 FROM recipe_deployments WHERE mode = ? AND status = 'running'),
		EXISTS (SELECT 1 FROM proxy_subscriptions),
		EXISTS (SELECT 1 FROM gateway_requests WHERE mode = ? AND status_code BETWEEN 200 AND 299
		        AND COALESCE(node_id, '') <> '' AND COALESCE(error_message, '') = '')`,
		mode, mode, mode, mode, mode).Scan(&hasAccount, &hasSource, &hasNode, &hasDeployment, &hasProxy, &hasInference)
	if err != nil {
		return OnboardingStateOut{}, fmt.Errorf("读取新手引导进度失败: %w", err)
	}

	return OnboardingStateOut{
		Completed:      st.Completed,
		Dismissed:      st.Dismissed,
		CurrentStep:    st.CurrentStep,
		CompletedSteps: st.CompletedSteps,
		DetectedSteps: map[string]bool{
			"has_account":        hasAccount,
			"has_compute_source": hasSource,
			"has_active_node":    hasNode,
			"has_deployment":     hasDeployment,
			"has_proxy_sources":  hasProxy,
			"has_inference":      hasInference,
		},
		UpdatedAt: st.UpdatedAt,
	}, nil
}

// UpdateOnboarding 更新新手引导向导完成态、关闭态与步骤列表。
func (s *Service) UpdateOnboarding(ctx context.Context, req UpdateOnboardingRequest, actor string) (OnboardingStateOut, error) {
	if req.CurrentStep != nil && (*req.CurrentStep < 1 || *req.CurrentStep > 5) {
		return OnboardingStateOut{}, fmt.Errorf("%w: 向导步骤序号必须在 1~5 之间", ErrInvalidLedgerInput)
	}
	if req.CompletedSteps != nil {
		dedup := make([]string, 0, len(*req.CompletedSteps))
		seen := make(map[string]struct{})
		for _, item := range *req.CompletedSteps {
			c := strings.TrimSpace(item)
			if c == "" || len(c) > 48 {
				continue
			}
			if _, ok := seen[c]; !ok {
				seen[c] = struct{}{}
				dedup = append(dedup, c)
			}
		}
		req.CompletedSteps = &dedup
	}

	nowISO := s.nowISO()
	var out OnboardingStateOut
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		query := onboardingProgressSQL
		if s.store.Dialect == db.DialectPostgres {
			// 首次保存也要有可锁定的行。SQLite 已在 BeginTx 时取得即时写锁。
			if _, err := tx.ExecContext(ctx, `INSERT INTO system_settings (key,value_json,updated_at)
				VALUES ('onboarding_state','{}',?) ON CONFLICT(key) DO NOTHING`, nowISO); err != nil {
				return err
			}
			query += " FOR UPDATE"
		}
		next, err := readOnboardingProgress(tx.QueryRowContext(ctx, query), nowISO)
		if err != nil {
			return err
		}
		if req.Completed != nil {
			next.Completed = *req.Completed
		}
		if req.Dismissed != nil {
			next.Dismissed = *req.Dismissed
		}
		if req.CurrentStep != nil {
			next.CurrentStep = *req.CurrentStep
		}
		if req.CompletedSteps != nil {
			next.CompletedSteps = *req.CompletedSteps
		}
		next.UpdatedAt = nowISO
		if err := upsertSettingInTx(ctx, tx, "onboarding_state", next, nowISO); err != nil {
			return err
		}
		out, err = s.onboardingView(ctx, tx, next)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return OnboardingStateOut{}, fmt.Errorf("保存新手向导状态失败: %w", err)
	}
	s.writeAudit(ctx, actor, "settings.onboarding_updated", "onboarding_state", "ok",
		fmt.Sprintf("更新新手引导状态（completed=%v, dismissed=%v, step=%d）", out.Completed, out.Dismissed, out.CurrentStep), nil)
	return out, nil
}

func upsertSettingInTx(ctx context.Context, tx *sql.Tx, key string, val any, nowISO string) error {
	raw, err := json.Marshal(val)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
		key, string(raw), nowISO,
	)
	return err
}

var (
	proxyValidDomainRE    = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?(?:\.[a-z0-9](?:[a-z0-9-]*[a-z0-9])?)*$`)
	proxyNumericSegmentRE = regexp.MustCompile(`^(?:0x[0-9a-f]+|[0-9]+)$`)
	proxyPrefixZeroNet    = netip.MustParsePrefix("0.0.0.0/8")
	proxyPrefixNAT64Well  = netip.MustParsePrefix("64:ff9b::/96")
	proxyPrefixNAT64Local = netip.MustParsePrefix("64:ff9b:1::/48")
	proxyPrefix6to4       = netip.MustParsePrefix("2002::/16")
	proxyPrefixV4Compat   = netip.MustParsePrefix("::/96")
	proxyPrefixSIIT       = netip.MustParsePrefix("::ffff:0:0:0/96")
	proxyPrefixTeredo     = netip.MustParsePrefix("2001::/32")
	proxyAddrAliyunMeta   = netip.MustParseAddr("100.100.100.200")
	proxyAddrOracleMeta   = netip.MustParseAddr("192.0.0.192")
	proxyAddrAWSV6Meta    = netip.MustParseAddr("fd00:ec2::254")
	proxyAddrBroadcast    = netip.MustParseAddr("255.255.255.255")

	// lookupDefaultProxyHostIPs 可在单元测试中替换为确定性替身，默认执行短超时域名解析预检拦截指向云元数据或未授权回环的域名。
	lookupDefaultProxyHostIPs = defaultLookupProxyHostIPs
)

func defaultLookupProxyHostIPs(ctx context.Context, host string) ([]netip.Addr, error) {
	if isReservedProxyTestDomain(host) {
		return nil, nil
	}
	lookupCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	defer cancel()
	return net.DefaultResolver.LookupNetIP(lookupCtx, "ip", host)
}

func isReservedProxyTestDomain(host string) bool {
	return host == "invalid" || strings.HasSuffix(host, ".invalid") ||
		host == "test" || strings.HasSuffix(host, ".test") ||
		host == "example" || strings.HasSuffix(host, ".example") ||
		host == "example.com" || strings.HasSuffix(host, ".example.com") ||
		host == "example.org" || strings.HasSuffix(host, ".example.org") ||
		host == "example.net" || strings.HasSuffix(host, ".example.net")
}

func validateProxyURL(raw string) error {
	return validateProxyURLContext(context.Background(), raw)
}

// validateProxyURLContext 校验默认出口代理地址并透传请求上下文至短超时 DNS 预检。
// 注：为兼容管理员自建局域网代理（如 Clash/Mihomo），此处放行 RFC1918 私网地址，
// 实际拨号侧仍执行云元数据地址拦截与 DNS 重绑定复核。
func validateProxyURLContext(ctx context.Context, raw string) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.IndexFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("%w: 代理地址包含非法空白或控制字符", ErrInvalidLedgerInput)
	}
	if len(raw) > 512 {
		return fmt.Errorf("%w: 代理地址长度不能超过 512 个字符", ErrInvalidLedgerInput)
	}
	if strings.ContainsRune(raw, '\\') {
		return fmt.Errorf("%w: 代理地址包含非法反斜杠字符", ErrInvalidLedgerInput)
	}
	u, err := url.Parse(raw)
	if err != nil || u.Opaque != "" || u.Host == "" {
		return fmt.Errorf("%w: 代理地址格式不合法", ErrInvalidLedgerInput)
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" && scheme != "socks5" && scheme != "socks5h" {
		return fmt.Errorf("%w: 代理协议仅支持 http/https/socks5/socks5h", ErrInvalidLedgerInput)
	}
	if u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return fmt.Errorf("%w: 代理地址不得包含子路径、查询参数或片段", ErrInvalidLedgerInput)
	}
	if strings.HasSuffix(u.Host, ":") {
		return fmt.Errorf("%w: 代理端口不能为空", ErrInvalidLedgerInput)
	}
	var portNum int
	hasPort := false
	if port := u.Port(); port != "" {
		n, e := strconv.ParseUint(port, 10, 16)
		if e != nil || n == 0 {
			return fmt.Errorf("%w: 代理端口须在 1 至 65535 之间", ErrInvalidLedgerInput)
		}
		portNum = int(n)
		hasPort = true
	}
	rawHost := strings.TrimSpace(u.Hostname())
	if rawHost == "" || strings.ContainsRune(rawHost, '%') {
		return fmt.Errorf("%w: 代理地址缺少有效主机名或包含非法区域标识", ErrInvalidLedgerInput)
	}
	host := strings.TrimSuffix(strings.ToLower(strings.Trim(rawHost, "[]")), ".")
	if host == "" || len(host) > 255 {
		return fmt.Errorf("%w: 代理地址缺少有效主机名", ErrInvalidLedgerInput)
	}
	if isCloudMetadataProxyHost(host) {
		return fmt.Errorf("%w: 安全策略禁止将云厂商元数据或保留地址配置为默认出口代理", ErrInvalidLedgerInput)
	}
	// 与账号代理校验策略对齐：仅允许显式标准回环主机搭配 1024 及以上非特权端口，严禁非标准回环与回环别名。
	if isExplicitStdLoopbackProxyHost(host) {
		if !hasPort || portNum < 1024 {
			return fmt.Errorf("%w: 本机回环代理必须显式指定 1024 至 65535 的非特权代理端口", ErrInvalidLedgerInput)
		}
		return nil
	}
	if isDisallowedLoopbackProxyHost(host) {
		return fmt.Errorf("%w: 安全策略禁止使用混淆或非标准回环地址作为默认出口代理", ErrInvalidLedgerInput)
	}
	if _, stdIP := netip.ParseAddr(host); stdIP != nil {
		if _, obfOK := proxycore.ParseObfuscatedIP(host); obfOK || isSuspiciousNumericHost(host) {
			return fmt.Errorf("%w: 安全策略禁止将伪装数值主机配置为默认出口代理", ErrInvalidLedgerInput)
		}
		if !proxyValidDomainRE.MatchString(host) {
			return fmt.Errorf("%w: 代理主机名包含非法字符", ErrInvalidLedgerInput)
		}
		// 对普通域名执行短超时解析预检：透传请求 ctx，若当前解析结果命中云元数据、保留网段或本机回环地址，直接拦截。
		addrs, err := lookupDefaultProxyHostIPs(ctx, host)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == nil {
			for _, addr := range addrs {
				a := addr.Unmap()
				if isDisallowedProxyIP(a) || a.IsLoopback() {
					return fmt.Errorf("%w: 安全策略禁止将解析至云元数据、保留地址或本机回环的域名配置为默认出口代理", ErrInvalidLedgerInput)
				}
			}
		} else {
			slog.Warn("默认出口代理域名解析预检未命中解析结果，已按配置放行，请确认代理域名在运行环境可达",
				"host", host, "reason", core.RedactSecrets(err.Error()))
		}
	}
	return nil
}

func isExplicitStdLoopbackProxyHost(host string) bool {
	return host == "127.0.0.1" || host == "::1" || host == "localhost"
}

func isDisallowedLoopbackProxyHost(host string) bool {
	if host == "ip6-localhost" || host == "ip6-loopback" || host == "localhost.localdomain" ||
		strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".localdomain") {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Unmap().IsLoopback() {
			return !isExplicitStdLoopbackProxyHost(host)
		}
	}
	if addr, ok := proxycore.ParseObfuscatedIP(host); ok {
		if addr.Unmap().IsLoopback() {
			return !isExplicitStdLoopbackProxyHost(host)
		}
	}
	return false
}

func isSuspiciousNumericHost(host string) bool {
	parts := strings.Split(host, ".")
	if len(parts) == 0 {
		return true
	}
	allNumeric := true
	for _, seg := range parts {
		if !proxyNumericSegmentRE.MatchString(seg) {
			allNumeric = false
			break
		}
	}
	if allNumeric {
		return true
	}
	// RFC 1123 合法公网顶级域不能为纯数字或十六进制数。
	last := parts[len(parts)-1]
	return len(parts) >= 2 && proxyNumericSegmentRE.MatchString(last)
}

func isCloudMetadataProxyHost(host string) bool {
	if proxycore.IsCloudMetadataHost(host) {
		return true
	}
	if hasWildcardDNSMetadataHint(host) {
		return true
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		return isDisallowedProxyIP(addr)
	}
	if addr, ok := proxycore.ParseObfuscatedIP(host); ok {
		return isDisallowedProxyIP(addr)
	}
	return false
}

func hasWildcardDNSMetadataHint(host string) bool {
	wildcardSuffixes := []string{".nip.io", ".sslip.io", ".xip.io", ".localtest.me", ".lvh.me"}
	matched := false
	for _, suf := range wildcardSuffixes {
		if strings.HasSuffix(host, suf) {
			matched = true
			break
		}
	}
	if !matched {
		return false
	}
	for _, hint := range []string{
		"169.254.", "169-254-", "a9fe",
		"100.100.100.200", "100-100-100-200", "646464c8",
		"192.0.0.192", "192-0-0-192",
		"fd00-ec2",
	} {
		if strings.Contains(host, hint) {
			return true
		}
	}
	return false
}

func isDisallowedProxyIP(addr netip.Addr) bool {
	if !addr.IsValid() {
		return true
	}
	a := addr.Unmap()
	if a.IsUnspecified() || a.IsLinkLocalUnicast() || a.IsLinkLocalMulticast() ||
		a.IsMulticast() || a.IsInterfaceLocalMulticast() {
		return true
	}
	if a == proxyAddrAliyunMeta || a == proxyAddrOracleMeta || a == proxyAddrAWSV6Meta || a == proxyAddrBroadcast {
		return true
	}
	if proxyPrefixZeroNet.Contains(a) {
		return true
	}
	if a.Is6() && !a.IsLoopback() {
		b := a.As16()
		switch {
		case proxyPrefixNAT64Well.Contains(a), proxyPrefixNAT64Local.Contains(a), proxyPrefixV4Compat.Contains(a), proxyPrefixSIIT.Contains(a):
			embedded := netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
			if embedded.IsLoopback() || isDisallowedProxyIP(embedded) {
				return true
			}
		case proxyPrefix6to4.Contains(a):
			embedded := netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]})
			if embedded.IsLoopback() || isDisallowedProxyIP(embedded) {
				return true
			}
		case proxyPrefixTeredo.Contains(a):
			embedded := netip.AddrFrom4([4]byte{^b[12], ^b[13], ^b[14], ^b[15]})
			if embedded.IsLoopback() || isDisallowedProxyIP(embedded) {
				return true
			}
		}
	}
	return false
}

func isMaskedProxyPlaceholder(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	if s == "***" || s == "****" || strings.Contains(s, "[已脱敏]") {
		return true
	}
	u, err := url.Parse(s)
	if err != nil || u.User == nil {
		return false
	}
	user := u.User.Username()
	pwd, hasPwd := u.User.Password()
	if strings.Contains(user, "***") || (hasPwd && strings.Contains(pwd, "***")) {
		return true
	}
	return false
}

func isMaskedHFTokenPlaceholder(raw string) bool {
	s := strings.TrimSpace(raw)
	if s == "" {
		return false
	}
	return s == "***" || s == "****" || strings.Contains(s, "****") || strings.Contains(s, "[已脱敏]")
}

// MaskHFToken 返回 HuggingFace 令牌的不可逆脱敏掩码（按 Unicode 字符切片保留前 3 位与末 4 位，绝不回显明文与半截 UTF-8）。
func MaskHFToken(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	runes := []rune(s)
	if len(runes) <= 8 {
		return "****"
	}
	return string(runes[:3]) + "****" + string(runes[len(runes)-4:])
}
