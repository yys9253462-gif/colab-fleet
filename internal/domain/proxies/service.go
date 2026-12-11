// 包 proxies 的订阅源加密托管、远程同步与概览主服务模块。
package proxies

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"sync"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// Service 管理多国家代理订阅池、节点测活与面向抢卡引擎的区域拨号器调度。
type Service struct {
	store *db.Store
	vault *core.Vault
	cfg   serviceConfig

	liveOnce sync.Once
	live     *liveDialerRegistry
}

// NewService 创建代理订阅与节点领域服务实例。
func NewService(store *db.Store, vault *core.Vault, opts ...ServiceOption) *Service {
	cfg := serviceConfig{
		testTargetURL: proxycore.ColabHealthTestURL,
		concurrency:   DefaultTestConcurrency,
	}
	for _, fn := range opts {
		if fn != nil {
			fn(&cfg)
		}
	}
	return &Service{store: store, vault: vault, cfg: cfg}
}

// Overview 只读查询代理池全景概览、按地区聚合健康状态与全量脱敏节点清单。
func (s *Service) Overview(ctx context.Context) (*OverviewOut, error) {
	// 订阅和节点可能随时同步。整份总览使用同一个已提交快照。
	opts := &sql.TxOptions{ReadOnly: true}
	if s.store.Dialect == db.DialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	tx, err := s.store.Reader().BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	nodes, err := listNodes(ctx, tx, NodeFilter{})
	if err != nil {
		return nil, err
	}
	stats := make(map[string]*subStat)
	for _, n := range nodes {
		addNodeStat(stats, n.SubscriptionID, n.RegionCode, n.Enabled && n.LastTestOK != nil && *n.LastTestOK)
	}
	subs, err := s.listSubscriptionDetails(ctx, tx, stats)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}

	regions, enabledTotal, healthyTotal := aggregateRegions(nodes)
	build := proxycore.CurrentBuildInfo()
	return &OverviewOut{
		EngineAvailable:    true,
		EngineName:         build.EngineName,
		EngineVersion:      build.EngineVersion,
		QUICEnabled:        build.QUICEnabled,
		UTLSEnabled:        build.UTLSEnabled,
		TotalSubscriptions: len(subs),
		TotalNodes:         len(nodes),
		EnabledNodes:       enabledTotal,
		HealthyNodes:       healthyTotal,
		Subscriptions:      subs,
		Regions:            regions,
		Nodes:              nodes,
	}, nil
}

// ListSubscriptions 列出全部已托管的代理订阅源（链接全程脱敏零明文）。
func (s *Service) ListSubscriptions(ctx context.Context) ([]SubscriptionOut, error) {
	statMap, err := s.loadSubscriptionStats(ctx)
	if err != nil {
		return nil, err
	}

	return s.listSubscriptionDetails(ctx, s.store.Reader(), statMap)
}

func (s *Service) listSubscriptionDetails(ctx context.Context, reader subscriptionReader, statMap map[string]*subStat) ([]SubscriptionOut, error) {
	subRows, err := reader.QueryContext(ctx, `
		SELECT id, name, source_type, url_encrypted, node_count, region_count,
		       enabled, last_synced_at, last_error, created_at, updated_at
		FROM proxy_subscriptions
		ORDER BY created_at DESC, id DESC
	`)
	if err != nil {
		return nil, fmt.Errorf("查询代理订阅列表失败: %w", err)
	}
	defer subRows.Close()

	out := make([]SubscriptionOut, 0)
	for subRows.Next() {
		var (
			id, name, sourceType, urlEnc, createdAt, updatedAt string
			nodeCount, regionCount, enabledInt                 int
			lastSynced, lastErr                                sql.NullString
		)
		if err := subRows.Scan(
			&id, &name, &sourceType, &urlEnc, &nodeCount, &regionCount,
			&enabledInt, &lastSynced, &lastErr, &createdAt, &updatedAt,
		); err != nil {
			return nil, fmt.Errorf("读取订阅记录失败: %w", err)
		}
		urlMasked := ""
		if strings.TrimSpace(urlEnc) != "" && s.vault != nil {
			if plain, decErr := s.vault.Decrypt(urlEnc); decErr == nil {
				urlMasked = proxycore.MaskSubscriptionURL(plain)
			} else {
				urlMasked = "***"
			}
		}
		st := statMap[id]
		item := SubscriptionOut{
			ID:         id,
			Name:       name,
			SourceType: sourceType,
			URLMasked:  urlMasked,
			Enabled:    enabledInt == 1,
			CreatedAt:  createdAt,
			UpdatedAt:  updatedAt,
		}
		if st != nil {
			item.NodeCount = st.nodes
			item.RegionCount = len(st.regions)
			item.HealthyNodeCount = st.healthy
		}
		if lastSynced.Valid && lastSynced.String != "" {
			v := lastSynced.String
			item.LastSyncedAt = &v
		}
		if lastErr.Valid && strings.TrimSpace(lastErr.String) != "" {
			v := proxycore.SanitizeError(lastErr.String, 220)
			item.LastError = &v
		}
		out = append(out, item)
	}
	return out, subRows.Err()
}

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

	subOut, err := s.getSubscriptionByID(ctx, subID)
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

// SyncSubscription 重新从加密存储的远程订阅链接拉取并事务刷新该订阅节点（保留同名节点启停状态）。
func (s *Service) SyncSubscription(ctx context.Context, subID string, actor string) (*SubscriptionOut, error) {
	cleanID := strings.TrimSpace(subID)
	var name, sourceType, urlEnc string
	err := s.store.Reader().QueryRowContext(ctx,
		`SELECT name, source_type, url_encrypted FROM proxy_subscriptions WHERE id = ?`,
		cleanID,
	).Scan(&name, &sourceType, &urlEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w：指定的代理订阅源不存在", ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取订阅记录失败: %w", err)
	}
	if sourceType != "url" || strings.TrimSpace(urlEnc) == "" {
		return nil, fmt.Errorf("%w：手工粘贴文本型订阅不支持远程同步，请重新导入", ErrInvalidInput)
	}

	rawURL, err := s.vault.Decrypt(urlEnc)
	if err != nil {
		return nil, errors.New("订阅链接解密失败，请删除后重新导入")
	}

	// 先为本次刷新分配序号，然后释放写连接进行下载；成功和失败的回写均须匹配此序号。
	var revision int64
	err = db.RunWithRetry(ctx, 5, func() error {
		return s.store.SQL.QueryRowContext(ctx, `UPDATE proxy_subscriptions SET sync_revision=sync_revision+1
			WHERE id=? RETURNING sync_revision`, cleanID).Scan(&revision)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("登记订阅同步失败: %w", err)
	}
	rawText, _, fetchErr := proxycore.FetchSubscription(ctx, rawURL, s.cfg.fetchOpts)
	nowISO := core.UTCNowISO()
	if fetchErr != nil {
		return nil, s.subscriptionSyncFailure(ctx, cleanID, fetchErr.Error(), nowISO, revision)
	}

	parseRes := proxycore.ParseSubscription(rawText)
	if len(parseRes.Nodes) == 0 {
		diag := proxycore.BuildEmptySubscriptionDiagnostic(parseRes, true)
		return nil, s.subscriptionSyncFailure(ctx, cleanID, diag, nowISO, revision)
	}

	regionSet := make(map[string]struct{})
	for _, n := range parseRes.Nodes {
		regionSet[n.RegionCode] = struct{}{}
	}

	if err := s.applySubscriptionNodesInTx(ctx, cleanID, parseRes.Nodes, nowISO, revision); err != nil {
		return nil, fmt.Errorf("同步写入代理节点失败: %w", err)
	}

	s.writeAudit(ctx, actor, "proxies.subscription_synced", "proxy_subscription:"+cleanID,
		fmt.Sprintf("已同步订阅「%s」（最新节点 %d 个，覆盖 %d 个地区，过滤 %d 条）", name, len(parseRes.Nodes), len(regionSet), parseRes.SkippedTotal),
		map[string]any{"node_count": len(parseRes.Nodes), "region_count": len(regionSet), "skipped_vless_encryption": parseRes.SkippedVLESSEncryption})

	return s.getSubscriptionByID(ctx, cleanID)
}

// UpdateSubscriptionContent 原地覆盖粘贴型订阅正文，复用事务内原位增量更新引擎，保留既有节点 ID 与手工停用状态。
func (s *Service) UpdateSubscriptionContent(ctx context.Context, subID string, rawContent string, actor string) (*SubscriptionOut, error) {
	if s.vault == nil {
		return nil, errors.New("加密保险箱未初始化")
	}
	cleanID := strings.TrimSpace(subID)
	var name, sourceType string
	err := s.store.SQL.QueryRowContext(ctx,
		`SELECT name, source_type FROM proxy_subscriptions WHERE id = ?`,
		cleanID,
	).Scan(&name, &sourceType)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w：指定的代理订阅源不存在", ErrNotFound)
	}
	if err != nil {
		return nil, fmt.Errorf("读取订阅记录失败: %w", err)
	}
	if sourceType != "content" {
		return nil, fmt.Errorf("%w：远程链接型订阅不支持手动覆盖正文，请直接点击刷新同步", ErrInvalidInput)
	}

	trimmed := strings.TrimSpace(rawContent)
	if trimmed == "" {
		return nil, fmt.Errorf("%w：订阅正文不能为空，请粘贴节点链接或配置文件内容", ErrInvalidInput)
	}
	if len(trimmed) > proxycore.MaxSubscriptionBytes {
		return nil, fmt.Errorf("%w：粘贴的订阅正文超过 4 MB 安全体积上限，请精简后重试", ErrInvalidInput)
	}

	parseRes := proxycore.ParseSubscription(trimmed)
	if len(parseRes.Nodes) == 0 {
		return nil, fmt.Errorf("%w：%s", ErrInvalidInput, proxycore.BuildEmptySubscriptionDiagnostic(parseRes, false))
	}

	nowISO := core.UTCNowISO()
	regionSet := make(map[string]struct{})
	for _, n := range parseRes.Nodes {
		regionSet[n.RegionCode] = struct{}{}
	}
	if err := s.applySubscriptionNodesInTx(ctx, cleanID, parseRes.Nodes, nowISO, 0); err != nil {
		return nil, fmt.Errorf("原位更新粘贴订阅节点失败: %w", err)
	}

	s.writeAudit(ctx, actor, "proxies.subscription_content_updated", "proxy_subscription:"+cleanID,
		fmt.Sprintf("已原位覆盖粘贴订阅「%s」正文（最新节点 %d 个，覆盖 %d 个地区，过滤 %d 条）", name, len(parseRes.Nodes), len(regionSet), parseRes.SkippedTotal),
		map[string]any{"node_count": len(parseRes.Nodes), "region_count": len(regionSet), "skipped_total": parseRes.SkippedTotal})

	return s.getSubscriptionByID(ctx, cleanID)
}

// applySubscriptionNodesInTx 在同一事务内执行原位增量更新：
// ① 精确身份 (protocol, server, port, name) 优先复用既有节点 ID 与全部运行态；
// ② 其次按同订阅唯一 (protocol, server, port) 兜底复用（防机场改名丢 enabled=0 与历史延迟）；
// ③ 仅对新增节点执行 INSERT，仅对真正下线的幽灵节点执行差量 DELETE，绝不删表重建打断并发抢卡与测活。
func (s *Service) applySubscriptionNodesInTx(ctx context.Context, subID string, newNodes []proxycore.NormalizedNode, nowISO string, revision int64) error {
	regionSet := make(map[string]struct{}, len(newNodes))
	for _, n := range newNodes {
		regionSet[n.RegionCode] = struct{}{}
	}

	return db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()

		query := `UPDATE proxy_subscriptions SET node_count=?, region_count=?, last_synced_at=?, last_error=NULL, updated_at=? WHERE id=?`
		args := []any{len(newNodes), len(regionSet), nowISO, nowISO, subID}
		if revision != 0 {
			query += " AND sync_revision=?"
			args = append(args, revision)
		}
		result, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		rowsChanged, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if rowsChanged == 0 {
			if revision != 0 {
				return errSyncSuperseded
			}
			return ErrNotFound
		}

		type existingRow struct {
			id       string
			name     string
			protocol string
			server   string
			port     int
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, name, protocol, server, port
			FROM proxy_nodes
			WHERE subscription_id = ?
			ORDER BY created_at ASC, id ASC
		`, subID)
		if err != nil {
			return err
		}
		var oldRows []existingRow
		for rows.Next() {
			var er existingRow
			if scanErr := rows.Scan(&er.id, &er.name, &er.protocol, &er.server, &er.port); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			oldRows = append(oldRows, er)
		}
		if rErr := rows.Err(); rErr != nil {
			_ = rows.Close()
			return rErr
		}
		_ = rows.Close()

		exactBuckets := make(map[string][]string, len(oldRows))
		epBuckets := make(map[string][]string, len(oldRows))
		for _, er := range oldRows {
			ek := nodeIdentityKey(er.protocol, er.server, er.port, er.name)
			exactBuckets[ek] = append(exactBuckets[ek], er.id)
			epk := nodeEndpointKey(er.protocol, er.server, er.port)
			epBuckets[epk] = append(epBuckets[epk], er.id)
		}

		matchedIDs := make([]string, len(newNodes))
		claimed := make(map[string]bool, len(oldRows))

		// 第一阶段：精确身份匹配优先
		for i, n := range newNodes {
			ek := nodeIdentityKey(n.Protocol, n.Server, n.Port, n.Name)
			for _, candidateID := range exactBuckets[ek] {
				if !claimed[candidateID] {
					matchedIDs[i] = candidateID
					claimed[candidateID] = true
					break
				}
			}
		}

		// 第二阶段：同订阅唯一 (protocol, server, port) 兜底匹配（仅当旧侧未认领与新侧未匹配该端点均唯一时触发）
		unmatchedNewEPCount := make(map[string]int)
		for i, n := range newNodes {
			if matchedIDs[i] != "" {
				continue
			}
			epk := nodeEndpointKey(n.Protocol, n.Server, n.Port)
			unmatchedNewEPCount[epk]++
		}
		for i, n := range newNodes {
			if matchedIDs[i] != "" {
				continue
			}
			epk := nodeEndpointKey(n.Protocol, n.Server, n.Port)
			if unmatchedNewEPCount[epk] != 1 {
				continue
			}
			var singleOld string
			avail := 0
			for _, candidateID := range epBuckets[epk] {
				if !claimed[candidateID] {
					singleOld = candidateID
					avail++
				}
			}
			if avail == 1 && singleOld != "" {
				matchedIDs[i] = singleOld
				claimed[singleOld] = true
			}
		}

		// 执行原位 UPDATE（完整保留 id / enabled / latency_ms / last_test_ok / last_tested_at / last_error / created_at）或增量 INSERT
		for i, n := range newNodes {
			cfgEnc, encErr := s.vault.EncryptJSON(n.Config)
			if encErr != nil {
				return encErr
			}
			recInt := 0
			if n.ColabRecommended {
				recInt = 1
			}
			if existingID := matchedIDs[i]; existingID != "" {
				// 配置（密码、UUID 等）有变化时清空旧健康标记，避免沿用旧凭据的"健康"结果让新配置在挑选中排前。
				configChanged := true
				var oldEnc string
				if qErr := tx.QueryRowContext(ctx, `SELECT config_encrypted FROM proxy_nodes WHERE id = ?`, existingID).Scan(&oldEnc); qErr == nil {
					var oldCfg map[string]any
					if s.vault.DecryptJSON(oldEnc, &oldCfg) == nil {
						oldRaw, _ := json.Marshal(oldCfg)
						newRaw, _ := json.Marshal(n.Config)
						var newNorm map[string]any
						if json.Unmarshal(newRaw, &newNorm) == nil {
							newRaw, _ = json.Marshal(newNorm)
						}
						configChanged = string(oldRaw) != string(newRaw)
					}
				}
				healthReset := ""
				if configChanged {
					healthReset = ", latency_ms = NULL, last_test_ok = NULL, last_tested_at = NULL, last_error = NULL"
				} else if oldEnc != "" {
					// 配置未变时沿用旧密文：每次重新加密都会因随机 nonce 改变密文，使进行中的测活结果因快照条件不匹配被丢弃。
					cfgEnc = oldEnc
				}
				if _, err := tx.ExecContext(ctx, `
					UPDATE proxy_nodes
					SET name = ?, protocol = ?, region_code = ?, region_label = ?,
					    region_flag = ?, colab_recommended = ?, server = ?, port = ?,
					    config_encrypted = ?, updated_at = ?`+healthReset+`
					WHERE id = ?
				`, n.Name, n.Protocol, n.RegionCode, n.RegionLabel, n.RegionFlag,
					recInt, n.Server, n.Port, cfgEnc, nowISO, existingID); err != nil {
					return err
				}
				continue
			}
			nid := "pnode-" + uuid.NewString()[:10]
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

		// 仅差量删除真正已下线的旧幽灵节点
		var removedIDs []string
		for _, er := range oldRows {
			if claimed[er.id] {
				continue
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_nodes WHERE id = ?`, er.id); err != nil {
				return err
			}
			removedIDs = append(removedIDs, er.id)
		}

		if err := tx.Commit(); err != nil {
			return err
		}
		if len(removedIDs) > 0 {
			s.closeLiveDialers(removedIDs...)
		}
		return nil
	})
}

type subscriptionReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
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

// DeleteSubscription 事务级联删除指定订阅源及旗下全部代理节点。
func (s *Service) DeleteSubscription(ctx context.Context, subID string, actor string) error {
	cleanID := strings.TrimSpace(subID)
	var name string
	var subNodeIDs []string
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		query := "SELECT name FROM proxy_subscriptions WHERE id=?"
		if s.store.Dialect == db.DialectPostgres {
			query += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, query, cleanID).Scan(&name); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w：指定的代理订阅源不存在", ErrNotFound)
			}
			return err
		}
		rows, err := tx.QueryContext(ctx, `DELETE FROM proxy_nodes WHERE subscription_id=? RETURNING id`, cleanID)
		if err != nil {
			return err
		}
		subNodeIDs = subNodeIDs[:0]
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			subNodeIDs = append(subNodeIDs, id)
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_subscriptions WHERE id = ?`, cleanID); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return fmt.Errorf("删除代理订阅源失败: %w", err)
	}
	s.closeLiveDialers(subNodeIDs...)
	s.writeAudit(ctx, actor, "proxies.subscription_deleted", "proxy_subscription:"+cleanID,
		fmt.Sprintf("已删除代理订阅源「%s」及旗下全部代理节点", name), nil)
	return nil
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

func (s *Service) writeAudit(ctx context.Context, actor, action, resource, detail string, meta map[string]any) {
	if actor == "" {
		actor = "admin"
	}
	metaJSON := "{}"
	if len(meta) > 0 {
		if b, err := json.Marshal(meta); err == nil {
			metaJSON = string(b)
		}
	}
	_, _ = s.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES (?, ?, ?, ?, 'ok', ?, ?, ?)
	`, "aud-"+uuid.NewString()[:12], actor, action, resource, detail, metaJSON, core.UTCNowISO())
}
