package proxies

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// CreateSubscription 导入远程订阅链接或直接粘贴文本，全加密落库并记录审计日志。
func (s *Service) CreateSubscription(ctx context.Context, input CreateSubscriptionInput, actor string) (*CreateSubscriptionResult, error) {
	if s.vault == nil {
		return nil, errors.New("加密保险箱未初始化")
	}
	rawURL := strings.TrimSpace(input.URL)
	rawContent := strings.TrimSpace(input.RawContent)
	if rawContent == "" {
		rawContent = strings.TrimSpace(input.Content)
	}
	if rawURL == "" && rawContent == "" {
		return nil, fmt.Errorf("%w：请提供远程订阅链接或直接粘贴节点文本", ErrInvalidInput)
	}

	sourceType := "content"
	urlEncrypted := ""
	suggestedName := ""
	payload := rawContent

	if rawURL != "" {
		sourceType = "url"
		if !s.cfg.fetchOpts.AllowPrivateForTest {
			if _, err := proxycore.ValidateSubscriptionURLStatic(rawURL); err != nil {
				return nil, fmt.Errorf("%w：%s", ErrInvalidInput, err.Error())
			}
		}
		// 已经满额或已托管的 URL 无需重新下载；提交时仍要核实并发导入的结果。
		if err := s.checkImportAdmission(ctx, s.store.Reader(), rawURL, ""); err != nil {
			return nil, err
		}
		fetched, suggested, err := proxycore.FetchSubscription(ctx, rawURL, s.cfg.fetchOpts)
		if err != nil {
			return nil, fmt.Errorf("%w：%s", ErrInvalidInput, err.Error())
		}
		payload = fetched
		suggestedName = suggested
		enc, err := s.vault.Encrypt(rawURL)
		if err != nil {
			return nil, fmt.Errorf("加密订阅链接失败: %w", err)
		}
		urlEncrypted = enc
	} else if len(rawContent) > proxycore.MaxSubscriptionBytes {
		return nil, fmt.Errorf("%w：粘贴的订阅正文超过 4 MB 安全体积上限，请精简后重试", ErrInvalidInput)
	}

	parseRes := proxycore.ParseSubscription(payload)
	if len(parseRes.Nodes) == 0 {
		return nil, fmt.Errorf("%w：%s", ErrInvalidInput, proxycore.BuildEmptySubscriptionDiagnostic(parseRes, false))
	}
	var contentFingerprint string
	if sourceType == "content" {
		contentFingerprint = computeNormalizedNodesFingerprint(parseRes.Nodes)
	}

	subID := "psub-" + uuid.NewString()[:10]
	subName := strings.TrimSpace(input.Name)
	if subName == "" {
		subName = deriveDefaultSubName(rawURL, suggestedName)
	}
	nowISO := core.UTCNowISO()
	regionSet := make(map[string]struct{})
	for _, n := range parseRes.Nodes {
		regionSet[n.RegionCode] = struct{}{}
	}

	insertedNodeIDs := make([]string, 0, len(parseRes.Nodes))
	err := db.RunWithRetry(ctx, 5, func() error {
		insertedNodeIDs = insertedNodeIDs[:0]
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		// SQLite 写事务使用 BEGIN IMMEDIATE。PostgreSQL 显式串行化订阅导入；
		// 在取得锁后的新快照里核对名额和重复项，远端下载此前已完成。
		if s.store.Dialect == db.DialectPostgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE proxy_subscriptions IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		if err := s.checkImportAdmission(ctx, tx, rawURL, contentFingerprint); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO proxy_subscriptions (
				id, name, source_type, url_encrypted, node_count, region_count,
				enabled, last_synced_at, last_error, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 1, ?, NULL, ?, ?)
		`, subID, subName, sourceType, urlEncrypted, len(parseRes.Nodes), len(regionSet), nowISO, nowISO, nowISO); err != nil {
			return err
		}
		for _, n := range parseRes.Nodes {
			nid := "pnode-" + uuid.NewString()[:10]
			insertedNodeIDs = append(insertedNodeIDs, nid)
			cfgEnc, encErr := s.vault.EncryptJSON(n.Config)
			if encErr != nil {
				return encErr
			}
			recInt := 0
			if n.ColabRecommended {
				recInt = 1
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO proxy_nodes (
					id, subscription_id, name, protocol, region_code, region_label,
					region_flag, colab_recommended, server, port, config_encrypted,
					enabled, local_port, latency_ms, last_test_ok, last_tested_at,
					last_error, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, NULL, NULL, NULL, NULL, NULL, ?, ?)
			`, nid, subID, n.Name, n.Protocol, n.RegionCode, n.RegionLabel, n.RegionFlag,
				recInt, n.Server, n.Port, cfgEnc, nowISO, nowISO); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrLimitExceeded) {
			return nil, err
		}
		return nil, fmt.Errorf("写入代理订阅与节点失败: %w", err)
	}

	s.writeAudit(ctx, actor, "proxies.subscription_imported", "proxy_subscription:"+subID,
		fmt.Sprintf("已导入代理订阅「%s」（来源：%s，格式：%s，有效节点 %d 个，覆盖 %d 个地区，跳过 %d 条）",
			subName, sourceType, parseRes.DetectedFormatLabel, len(parseRes.Nodes), len(regionSet), parseRes.SkippedTotal),
		map[string]any{
			"subscription_id":          subID,
			"source_type":              sourceType,
			"detected_format":          parseRes.DetectedFormat,
			"node_count":               len(parseRes.Nodes),
			"region_count":             len(regionSet),
			"skipped_total":            parseRes.SkippedTotal,
			"skipped_vless_encryption": parseRes.SkippedVLESSEncryption,
		})

	if input.AutoTest && len(insertedNodeIDs) > 0 {
		// 仅并发测活本次新导入的节点，避免全库重测阻塞或拖垮导入响应。
		_, _ = s.TestNodes(ctx, TestNodesInput{NodeIDs: insertedNodeIDs, TimeoutSeconds: 6}, actor)
	}

	// 写后即读走主写库，避免读写分离主从延迟导致刚创建的订阅返回 404。
	subOut, err := s.getSubscriptionByIDFrom(ctx, s.store.SQL, subID)
	if err != nil {
		return nil, err
	}
	return &CreateSubscriptionResult{
		Subscription:           *subOut,
		DetectedFormat:         parseRes.DetectedFormat,
		DetectedFormatLabel:    parseRes.DetectedFormatLabel,
		ImportedNodes:          len(parseRes.Nodes),
		SkippedTotal:           parseRes.SkippedTotal,
		SkippedVLESSEncryption: parseRes.SkippedVLESSEncryption,
		Message:                fmt.Sprintf("成功导入订阅「%s」：新增 %d 个节点（覆盖 %d 个地区，自动过滤 %d 条）", subName, len(parseRes.Nodes), len(regionSet), parseRes.SkippedTotal),
	}, nil
}

func (s *Service) checkImportAdmission(ctx context.Context, reader subscriptionReader, rawURL, contentFingerprint string) error {
	var count int
	if err := reader.QueryRowContext(ctx, "SELECT COUNT(*) FROM proxy_subscriptions").Scan(&count); err != nil {
		return fmt.Errorf("统计订阅数量失败: %w", err)
	}
	if count >= MaxTotalSubscriptions {
		return fmt.Errorf("%w：代理订阅源数量已达上限（%d 个），请先删除旧订阅", ErrLimitExceeded, MaxTotalSubscriptions)
	}
	if rawURL != "" {
		name, err := s.findDuplicateSubscriptionURL(ctx, reader, rawURL)
		if err != nil {
			return err
		}
		if name != "" {
			return fmt.Errorf("%w：该远程订阅链接已托管于「%s」，请直接点击刷新同步无需重复添加", ErrConflict, name)
		}
		return nil
	}
	name, err := s.findDuplicateContentSubscription(ctx, reader, contentFingerprint)
	if err != nil {
		return err
	}
	if name != "" {
		return fmt.Errorf("%w：已存在节点清单完全相同的订阅「%s」，请直接使用更新正文覆盖而非重复导入", ErrConflict, name)
	}
	return nil
}

func (s *Service) findDuplicateContentSubscription(ctx context.Context, reader subscriptionReader, wantFingerprint string) (string, error) {
	if wantFingerprint == "" {
		return "", nil
	}
	subRows, err := reader.QueryContext(ctx, `SELECT id, name FROM proxy_subscriptions WHERE source_type = 'content' ORDER BY created_at ASC`)
	if err != nil {
		return "", fmt.Errorf("检查重复粘贴订阅失败: %w", err)
	}
	type subMeta struct {
		id   string
		name string
	}
	var subs []subMeta
	for subRows.Next() {
		var sm subMeta
		if scanErr := subRows.Scan(&sm.id, &sm.name); scanErr != nil {
			_ = subRows.Close()
			return "", scanErr
		}
		subs = append(subs, sm)
	}
	if rErr := subRows.Err(); rErr != nil {
		_ = subRows.Close()
		return "", rErr
	}
	_ = subRows.Close()

	if len(subs) == 0 {
		return "", nil
	}

	// 单次查询全量节点，避免在单连接池下嵌套查询或 N+1 循环
	nodeRows, err := reader.QueryContext(ctx, `
		SELECT n.subscription_id, n.protocol, n.server, n.port, n.name
		FROM proxy_nodes n
		INNER JOIN proxy_subscriptions s ON s.id = n.subscription_id
		WHERE s.source_type = 'content'
	`)
	if err != nil {
		return "", fmt.Errorf("读取既有粘贴订阅节点指纹失败: %w", err)
	}
	defer nodeRows.Close()

	bySub := make(map[string][]string, len(subs))
	for nodeRows.Next() {
		var subID, proto, server, name string
		var port int
		if scanErr := nodeRows.Scan(&subID, &proto, &server, &port, &name); scanErr != nil {
			return "", scanErr
		}
		bySub[subID] = append(bySub[subID], nodeIdentityKey(proto, server, port, strings.TrimSpace(name)))
	}
	if err := nodeRows.Err(); err != nil {
		return "", err
	}
	for _, sm := range subs {
		keys := bySub[sm.id]
		if len(keys) == 0 {
			continue
		}
		if computeNodeKeysFingerprint(keys) == wantFingerprint {
			return sm.name, nil
		}
	}
	return "", nil
}

func (s *Service) findDuplicateSubscriptionURL(ctx context.Context, reader subscriptionReader, candidateURL string) (string, error) {
	if s.vault == nil {
		return "", nil
	}
	want := strings.TrimRight(strings.TrimSpace(candidateURL), "/")
	if want == "" {
		return "", nil
	}
	rows, err := reader.QueryContext(ctx, `SELECT name, url_encrypted FROM proxy_subscriptions WHERE source_type = 'url' AND url_encrypted <> ''`)
	if err != nil {
		return "", fmt.Errorf("检查重复代理订阅失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, enc string
		if scanErr := rows.Scan(&name, &enc); scanErr != nil {
			return "", scanErr
		}
		plain, decErr := s.vault.Decrypt(enc)
		if decErr != nil {
			continue
		}
		if strings.TrimRight(strings.TrimSpace(plain), "/") == want {
			return name, nil
		}
	}
	return "", rows.Err()
}

func deriveDefaultSubName(rawURL, suggested string) string {
	if s := strings.TrimSpace(suggested); s != "" {
		return s
	}
	if rawURL != "" {
		if u, err := url.Parse(rawURL); err == nil && u.Hostname() != "" {
			return "订阅 · " + u.Hostname()
		}
	}
	now := core.UTCNowISO()
	if len(now) >= 16 {
		return "手工导入节点 · " + now[5:16]
	}
	return "手工导入节点"
}
