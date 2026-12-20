package proxies

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

const (
	// autoTestSyncNodeLimit 控制导入开启 auto_test 时同步测活的最大节点数；超过阈值自动转入后台协程避免 HTTP 请求 504 超时。
	autoTestSyncNodeLimit = 24
	// asyncAutoTestBudget 限制后台异步测活单次总超时预算，避免僵尸任务长驻。
	asyncAutoTestBudget = 90 * time.Second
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

	// 事务外预先生成节点编号并完成全部配置加密，避免在 PostgreSQL LOCK TABLE / SQLite 写锁内执行数百次 AES-GCM 加密。
	type preparedImportNode struct {
		id     string
		node   proxycore.NormalizedNode
		cfgEnc string
		recInt int
	}
	preparedNodes := make([]preparedImportNode, 0, len(parseRes.Nodes))
	insertedNodeIDs := make([]string, 0, len(parseRes.Nodes))
	for _, n := range parseRes.Nodes {
		nid := "pnode-" + uuid.NewString()[:10]
		cfgEnc, encErr := s.vault.EncryptJSON(n.Config)
		if encErr != nil {
			return nil, fmt.Errorf("加密代理节点配置失败: %w", encErr)
		}
		recInt := 0
		if n.ColabRecommended {
			recInt = 1
		}
		preparedNodes = append(preparedNodes, preparedImportNode{
			id:     nid,
			node:   n,
			cfgEnc: cfgEnc,
			recInt: recInt,
		})
		insertedNodeIDs = append(insertedNodeIDs, nid)
	}

	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		// SQLite 写事务使用 BEGIN IMMEDIATE。PostgreSQL 显式串行化订阅导入；
		// 在取得锁后的新快照里核对名额和重复项，远端下载与加密此前已完成。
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
		for _, pn := range preparedNodes {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO proxy_nodes (
					id, subscription_id, name, protocol, region_code, region_label,
					region_flag, colab_recommended, server, port, config_encrypted,
					enabled, local_port, latency_ms, last_test_ok, last_tested_at,
					last_error, created_at, updated_at
				) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 1, NULL, NULL, NULL, NULL, NULL, ?, ?)
			`, pn.id, subID, pn.node.Name, pn.node.Protocol, pn.node.RegionCode, pn.node.RegionLabel, pn.node.RegionFlag,
				pn.recInt, pn.node.Server, pn.node.Port, pn.cfgEnc, nowISO, nowISO); err != nil {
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

	// 导入落库后异步预热本次订阅去重域名，避免首次概览列表因冷缓存漏标同出口自环代理。
	prewarmHosts := make([]string, 0, len(parseRes.Nodes))
	for _, n := range parseRes.Nodes {
		if h := strings.TrimSpace(n.Server); h != "" {
			prewarmHosts = append(prewarmHosts, h)
		}
	}
	s.prewarmSelfLoopHosts(prewarmHosts)

	asyncAutoTestStarted := false
	if input.AutoTest && len(insertedNodeIDs) > 0 {
		if len(insertedNodeIDs) <= autoTestSyncNodeLimit {
			// 小批量新导入节点保持同步测活，兼顾即时结果回显与短耗时。
			_, _ = s.TestNodes(ctx, TestNodesInput{NodeIDs: insertedNodeIDs, TimeoutSeconds: 6}, actor)
		} else if rootCtx := s.rootContext(); rootCtx.Err() == nil {
			// 大批量节点转入受停机根上下文控制的异步后台协程测活，彻底避免导入 HTTP 请求超时返回 504 与停机后滞留写库。
			asyncAutoTestStarted = true
			nodeIDsCopy := append([]string(nil), insertedNodeIDs...)
			limiter := s.bgAutoTestLimiter()
			s.bgAutoTestWG.Add(1)
			go func() {
				defer s.bgAutoTestWG.Done()
				defer func() { _ = recover() }()
				bgCtx, cancel := context.WithTimeout(rootCtx, asyncAutoTestBudget)
				defer cancel()
				select {
				case limiter <- struct{}{}:
					defer func() { <-limiter }()
				case <-bgCtx.Done():
					return
				}
				_, _ = s.TestNodes(bgCtx, TestNodesInput{NodeIDs: nodeIDsCopy, TimeoutSeconds: 6}, actor)
			}()
		}
	}

	// 写后即读走主写库，避免读写分离主从延迟导致刚创建的订阅返回 404。
	subOut, err := s.getSubscriptionByIDFrom(ctx, s.store.SQL, subID)
	if err != nil {
		return nil, err
	}
	msg := fmt.Sprintf("成功导入订阅「%s」：新增 %d 个节点（覆盖 %d 个地区，自动过滤 %d 条）", subName, len(parseRes.Nodes), len(regionSet), parseRes.SkippedTotal)
	if asyncAutoTestStarted {
		msg += "，节点较多已转入后台并发测活"
	}
	return &CreateSubscriptionResult{
		Subscription:           *subOut,
		DetectedFormat:         parseRes.DetectedFormat,
		DetectedFormatLabel:    parseRes.DetectedFormatLabel,
		ImportedNodes:          len(parseRes.Nodes),
		SkippedTotal:           parseRes.SkippedTotal,
		SkippedVLESSEncryption: parseRes.SkippedVLESSEncryption,
		Message:                msg,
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

	// 单次查询全量节点及密文配置，将核心凭据纳入粘贴指纹避免同地址同名换凭据被误拦 409。
	nodeRows, err := reader.QueryContext(ctx, `
		SELECT n.subscription_id, n.protocol, n.server, n.port, n.name, n.config_encrypted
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
		var subID, proto, server, name, cfgEnc string
		var port int
		if scanErr := nodeRows.Scan(&subID, &proto, &server, &port, &name, &cfgEnc); scanErr != nil {
			return "", scanErr
		}
		cfgHash := ""
		if strings.TrimSpace(cfgEnc) != "" && s.vault != nil {
			var cfg proxycore.NodeConfig
			if s.vault.DecryptJSON(cfgEnc, &cfg) == nil {
				cfgHash = nodeConfigFingerprint(cfg)
			}
		}
		bySub[subID] = append(bySub[subID], nodeDedupKey(proto, server, port, strings.TrimSpace(name), cfgHash))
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

// normalizeSubscriptionURLForDedup 对远端订阅链接执行标准规范化（协议/主机小写、去默认端口、去尾斜杠、排序查询参数），
// 消除大小写与参数顺序差异导致的重复订阅绕过。
func normalizeSubscriptionURLForDedup(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Scheme == "" || u.Hostname() == "" {
		return strings.TrimRight(trimmed, "/")
	}
	scheme := strings.ToLower(u.Scheme)
	host := strings.ToLower(u.Hostname())
	port := u.Port()
	if (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		port = ""
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	cleanPath := strings.TrimRight(u.EscapedPath(), "/")
	cleanQuery := ""
	if u.RawQuery != "" {
		if qs, qErr := url.ParseQuery(u.RawQuery); qErr == nil {
			cleanQuery = qs.Encode()
		} else {
			cleanQuery = u.RawQuery
		}
	}
	var b strings.Builder
	b.WriteString(scheme)
	b.WriteString("://")
	if u.User != nil {
		b.WriteString(u.User.String())
		b.WriteByte('@')
	}
	b.WriteString(host)
	b.WriteString(cleanPath)
	if cleanQuery != "" {
		b.WriteByte('?')
		b.WriteString(cleanQuery)
	}
	return b.String()
}

func (s *Service) findDuplicateSubscriptionURL(ctx context.Context, reader subscriptionReader, candidateURL string) (string, error) {
	if s.vault == nil {
		return "", nil
	}
	want := normalizeSubscriptionURLForDedup(candidateURL)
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
		if normalizeSubscriptionURLForDedup(plain) == want {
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
