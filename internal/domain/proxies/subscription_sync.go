package proxies

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// SyncSubscription 重新从加密存储的远程订阅链接拉取并事务刷新该订阅节点（保留同名节点启停状态）。
func (s *Service) SyncSubscription(ctx context.Context, subID string, actor string) (*SubscriptionOut, error) {
	cleanID := strings.TrimSpace(subID)
	var name, sourceType, urlEnc string
	err := s.store.SQL.QueryRowContext(ctx,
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
	prewarmHosts := make([]string, 0, len(parseRes.Nodes))
	for _, n := range parseRes.Nodes {
		if h := strings.TrimSpace(n.Server); h != "" {
			prewarmHosts = append(prewarmHosts, h)
		}
	}
	s.prewarmSelfLoopHosts(prewarmHosts)

	s.writeAudit(ctx, actor, "proxies.subscription_synced", "proxy_subscription:"+cleanID,
		fmt.Sprintf("已同步订阅「%s」（最新节点 %d 个，覆盖 %d 个地区，过滤 %d 条）", name, len(parseRes.Nodes), len(regionSet), parseRes.SkippedTotal),
		map[string]any{"node_count": len(parseRes.Nodes), "region_count": len(regionSet), "skipped_vless_encryption": parseRes.SkippedVLESSEncryption})

	// 写后即读走主写库，避免读写分离主从延迟回显陈旧节点与地区数。
	return s.getSubscriptionByIDFrom(ctx, s.store.SQL, cleanID)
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
	prewarmHosts := make([]string, 0, len(parseRes.Nodes))
	for _, n := range parseRes.Nodes {
		if h := strings.TrimSpace(n.Server); h != "" {
			prewarmHosts = append(prewarmHosts, h)
		}
	}
	s.prewarmSelfLoopHosts(prewarmHosts)

	s.writeAudit(ctx, actor, "proxies.subscription_content_updated", "proxy_subscription:"+cleanID,
		fmt.Sprintf("已原位覆盖粘贴订阅「%s」正文（最新节点 %d 个，覆盖 %d 个地区，过滤 %d 条）", name, len(parseRes.Nodes), len(regionSet), parseRes.SkippedTotal),
		map[string]any{"node_count": len(parseRes.Nodes), "region_count": len(regionSet), "skipped_total": parseRes.SkippedTotal})

	// 写后即读走主写库，避免读写分离主从延迟回显陈旧节点与地区数。
	return s.getSubscriptionByIDFrom(ctx, s.store.SQL, cleanID)
}

// applySubscriptionNodesInTx 在同一事务内执行原位增量更新：
// ① 精确身份 (protocol, server, port, name) 优先复用既有节点 ID 与全部运行态；
// ② 其次按同订阅唯一 (protocol, server, port) 兜底复用（防机场改名丢 enabled=0 与历史延迟）；
// ③ 仅对新增节点执行 INSERT，仅对真正下线的幽灵节点执行差量 DELETE，绝不删表重建打断并发抢卡与测活。
func (s *Service) applySubscriptionNodesInTx(ctx context.Context, subID string, newNodes []proxycore.NormalizedNode, nowISO string, revision int64) error {
	regionSet := make(map[string]struct{}, len(newNodes))
	// 事务外预序列化规范化 JSON 与预加密密文，大幅缩短写事务持锁时长。
	newCanonicalJSON := make([]string, len(newNodes))
	newPreEncrypted := make([]string, len(newNodes))
	for i, n := range newNodes {
		regionSet[n.RegionCode] = struct{}{}
		raw, _ := json.Marshal(n.Config)
		var norm map[string]any
		if json.Unmarshal(raw, &norm) == nil {
			if canonical, mErr := json.Marshal(norm); mErr == nil {
				raw = canonical
			}
		}
		newCanonicalJSON[i] = string(raw)
		enc, encErr := s.vault.EncryptJSON(n.Config)
		if encErr != nil {
			return fmt.Errorf("预加密代理节点配置失败: %w", encErr)
		}
		newPreEncrypted[i] = enc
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
			id               string
			name             string
			protocol         string
			server           string
			port             int
			regionCode       string
			colabRecommended bool
			configEncrypted  string
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id, name, protocol, server, port, region_code, colab_recommended, config_encrypted
			FROM proxy_nodes
			WHERE subscription_id = ?
			ORDER BY created_at ASC, id ASC
		`, subID)
		if err != nil {
			return err
		}
		var oldRows []existingRow
		oldByID := make(map[string]existingRow)
		for rows.Next() {
			var (
				er     existingRow
				recInt int
			)
			if scanErr := rows.Scan(&er.id, &er.name, &er.protocol, &er.server, &er.port, &er.regionCode, &recInt, &er.configEncrypted); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			er.colabRecommended = recInt == 1
			oldRows = append(oldRows, er)
			oldByID[er.id] = er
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

		// 执行原位 UPDATE（按节点 id 升序统一锁序，完整保留 id / enabled / 历史延迟）或增量 INSERT
		type updateOp struct {
			id  string
			idx int
		}
		var updateOps []updateOp
		var insertIndices []int
		for i := range newNodes {
			if existingID := matchedIDs[i]; existingID != "" {
				updateOps = append(updateOps, updateOp{id: existingID, idx: i})
			} else {
				insertIndices = append(insertIndices, i)
			}
		}
		sort.Slice(updateOps, func(a, b int) bool { return updateOps[a].id < updateOps[b].id })

		var removedIDs []string
		var deletedIDs []string
		for _, op := range updateOps {
			i := op.idx
			n := newNodes[i]
			existingID := op.id
			recInt := 0
			if n.ColabRecommended {
				recInt = 1
			}
			// 配置（密码、UUID 等）有变化时清空旧健康标记并标记失效，避免沿用旧凭据的"健康"结果与僵尸拨号器；
			// 若原位改名导致地区归属或 Colab 推荐状态变化（如 US 改为受限区 HK），同样驱逐旧拨号器防跨区错用。
			configChanged := true
			oldRow := oldByID[existingID]
			oldEnc := oldRow.configEncrypted
			if oldEnc != "" {
				var oldCfg map[string]any
				if s.vault.DecryptJSON(oldEnc, &oldCfg) == nil {
					oldRaw, _ := json.Marshal(oldCfg)
					configChanged = string(oldRaw) != newCanonicalJSON[i]
				}
			}
			regionChanged := !strings.EqualFold(strings.TrimSpace(oldRow.regionCode), strings.TrimSpace(n.RegionCode)) ||
				oldRow.colabRecommended != n.ColabRecommended
			cfgEnc := oldEnc
			healthReset := ""
			if configChanged || cfgEnc == "" {
				cfgEnc = newPreEncrypted[i]
				if configChanged {
					removedIDs = append(removedIDs, existingID)
					healthReset = ", latency_ms = NULL, last_test_ok = NULL, last_tested_at = NULL, last_error = NULL"
				}
			} else if regionChanged {
				removedIDs = append(removedIDs, existingID)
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
		}

		for _, i := range insertIndices {
			n := newNodes[i]
			recInt := 0
			if n.ColabRecommended {
				recInt = 1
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
				recInt, n.Server, n.Port, newPreEncrypted[i], nowISO, nowISO); err != nil {
				return err
			}
		}

		// 仅差量删除真正已下线的旧幽灵节点（按 id 升序与全局写锁序对齐）
		var toDelete []string
		for _, er := range oldRows {
			if !claimed[er.id] {
				toDelete = append(toDelete, er.id)
			}
		}
		sort.Strings(toDelete)
		for _, delID := range toDelete {
			if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_nodes WHERE id = ?`, delID); err != nil {
				return err
			}
			removedIDs = append(removedIDs, delID)
			deletedIDs = append(deletedIDs, delID)
		}

		if err := tx.Commit(); err != nil {
			return err
		}
		if len(removedIDs) > 0 {
			s.closeLiveDialers(removedIDs...)
		}
		if len(deletedIDs) > 0 {
			s.pruneProbeCommitted(deletedIDs...)
			s.pruneDeletedDialerGenerations(deletedIDs...)
		}
		return nil
	})
}
