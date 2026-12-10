// 包 proxies 的节点管理、并发批量测活与地区聚合模块。
package proxies

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// ListNodes 按条件筛选查询全量脱敏代理节点列表。
func (s *Service) ListNodes(ctx context.Context, filter NodeFilter) ([]NodeOut, error) {
	where := []string{"1=1"}
	args := []any{}
	if id := strings.TrimSpace(filter.SubscriptionID); id != "" {
		where = append(where, "subscription_id = ?")
		args = append(args, id)
	}
	if rc := strings.ToUpper(strings.TrimSpace(filter.RegionCode)); rc != "" {
		where = append(where, "UPPER(region_code) = ?")
		args = append(args, rc)
	}
	if proto := strings.ToLower(strings.TrimSpace(filter.Protocol)); proto != "" {
		where = append(where, "LOWER(protocol) = ?")
		args = append(args, proto)
	}
	if filter.EnabledOnly {
		where = append(where, "enabled = 1")
	}
	if filter.HealthyOnly {
		where = append(where, "last_test_ok = 1")
	}

	query := fmt.Sprintf(`
		SELECT id, subscription_id, name, protocol, region_code, region_label,
		       region_flag, colab_recommended, server, port, enabled,
		       latency_ms, last_test_ok, last_tested_at, last_error, created_at, updated_at
		FROM proxy_nodes
		WHERE %s
		ORDER BY
			colab_recommended DESC,
			CASE WHEN last_test_ok = 1 THEN 0 WHEN last_test_ok IS NULL THEN 1 ELSE 2 END ASC,
			COALESCE(latency_ms, 999999) ASC,
			region_code ASC,
			name ASC
	`, strings.Join(where, " AND "))

	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询代理节点列表失败: %w", err)
	}
	defer rows.Close()

	out := make([]NodeOut, 0)
	for rows.Next() {
		item, scanErr := scanNodeOut(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// UpdateNode 切换单个代理节点启用状态或更新展示名称（改名时同步重算地区四字段并刷新所属订阅地区数）。
func (s *Service) UpdateNode(ctx context.Context, nodeID string, input UpdateNodeInput, actor string) (*NodeOut, error) {
	cleanID := strings.TrimSpace(nodeID)
	var (
		subID, curName, curRegionCode, curRegionLabel, curRegionFlag string
		curEnabled, curRecommended                                   int
	)
	err := s.store.SQL.QueryRowContext(ctx, `
		SELECT subscription_id, name, enabled, region_code, region_label, region_flag, colab_recommended
		FROM proxy_nodes WHERE id = ?
	`, cleanID).Scan(&subID, &curName, &curEnabled, &curRegionCode, &curRegionLabel, &curRegionFlag, &curRecommended)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w：指定的代理节点不存在", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}

	newName := curName
	newRegionCode := curRegionCode
	newRegionLabel := curRegionLabel
	newRegionFlag := curRegionFlag
	newRecommended := curRecommended
	nameChanged := false
	if input.Name != nil {
		trimmed := strings.TrimSpace(*input.Name)
		if trimmed == "" {
			return nil, fmt.Errorf("%w：节点名称不能为空", ErrInvalidInput)
		}
		if trimmed != curName {
			nameChanged = true
			newName = trimmed
			meta := proxycore.DetectRegion(newName)
			newRegionCode = meta.Code
			newRegionLabel = meta.Label
			newRegionFlag = meta.Flag
			if meta.ColabRecommended {
				newRecommended = 1
			} else {
				newRecommended = 0
			}
		}
	}
	newEnabled := curEnabled
	// 未传入 enabled 时写 NULL 由 COALESCE 保留库内当前值，避免与批量停用或测活自动停用并发时把节点重新启用。
	var enabledArg any
	if input.Enabled != nil {
		if *input.Enabled {
			newEnabled = 1
		} else {
			newEnabled = 0
		}
		enabledArg = newEnabled
	}

	nowISO := core.UTCNowISO()
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		if _, e := tx.ExecContext(ctx, `
			UPDATE proxy_nodes
			SET name = ?, enabled = COALESCE(?, enabled), region_code = ?, region_label = ?, region_flag = ?, colab_recommended = ?, updated_at = ?
			WHERE id = ?
		`, newName, enabledArg, newRegionCode, newRegionLabel, newRegionFlag, newRecommended, nowISO, cleanID); e != nil {
			return e
		}
		if nameChanged && subID != "" {
			var rCnt int
			_ = tx.QueryRowContext(ctx, `SELECT COUNT(DISTINCT region_code) FROM proxy_nodes WHERE subscription_id = ?`, subID).Scan(&rCnt)
			if _, e := tx.ExecContext(ctx, `UPDATE proxy_subscriptions SET region_count = ?, updated_at = ? WHERE id = ?`, rCnt, nowISO, subID); e != nil {
				return e
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, fmt.Errorf("更新代理节点失败: %w", err)
	}
	if input.Enabled != nil && !*input.Enabled {
		s.closeLiveDialers(cleanID)
	}
	stateText := "停用"
	if newEnabled == 1 {
		stateText = "启用"
	}
	s.writeAudit(ctx, actor, "proxies.node_updated", "proxy_node:"+cleanID,
		fmt.Sprintf("已更新代理节点「%s」（状态：%s，地区：%s）", newName, stateText, newRegionCode), nil)
	return s.getNodeByID(ctx, cleanID)
}

// DeleteNode 删除单个代理节点并同步回算所属订阅的节点数与地区数。
func (s *Service) DeleteNode(ctx context.Context, nodeID string, actor string) error {
	cleanID := strings.TrimSpace(nodeID)
	var subID, name string
	err := s.store.SQL.QueryRowContext(ctx, `SELECT subscription_id, name FROM proxy_nodes WHERE id = ?`, cleanID).Scan(&subID, &name)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w：指定的代理节点不存在", ErrNotFound)
	}
	if err != nil {
		return err
	}

	nowISO := core.UTCNowISO()
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		if _, err := tx.ExecContext(ctx, `DELETE FROM proxy_nodes WHERE id = ?`, cleanID); err != nil {
			return err
		}
		var nCnt, rCnt int
		_ = tx.QueryRowContext(ctx,
			`SELECT COUNT(*), COUNT(DISTINCT region_code) FROM proxy_nodes WHERE subscription_id = ?`,
			subID,
		).Scan(&nCnt, &rCnt)
		if _, err := tx.ExecContext(ctx,
			`UPDATE proxy_subscriptions SET node_count = ?, region_count = ?, updated_at = ? WHERE id = ?`,
			nCnt, rCnt, nowISO, subID,
		); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return fmt.Errorf("删除代理节点失败: %w", err)
	}
	s.closeLiveDialers(cleanID)
	s.writeAudit(ctx, actor, "proxies.node_deleted", "proxy_node:"+cleanID,
		fmt.Sprintf("已删除代理节点「%s」", name), nil)
	return nil
}

// TestNodes 并发受控批量测活已启用代理节点，落库延迟与脱敏诊断并返回汇总结果。
func (s *Service) TestNodes(ctx context.Context, input TestNodesInput, actor string) (*TestNodesResult, error) {
	timeout := DefaultTestTimeout
	if input.TimeoutSeconds > 0 {
		timeout = time.Duration(input.TimeoutSeconds) * time.Second
	}

	candidates, err := s.loadProbeTargets(ctx, input.NodeIDs, input.RegionCodes)
	if err != nil {
		return nil, err
	}
	if len(candidates) == 0 {
		nodes, _ := s.ListNodes(ctx, NodeFilter{})
		regions, _, _ := aggregateRegions(nodes)
		return &TestNodesResult{
			Message: "没有符合筛选条件的已启用代理节点可供测活。",
			Results: []NodeProbeItem{},
			Regions: regions,
		}, nil
	}

	outcomes := make([]singleProbeOutcome, len(candidates))
	sem := make(chan struct{}, maxPositive(s.cfg.concurrency, DefaultTestConcurrency))
	var wg sync.WaitGroup

	for idx, cand := range candidates {
		wg.Add(1)
		go func(i int, target probeTarget) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				msg := "测活任务已取消"
				outcomes[i] = singleProbeOutcome{
					item:            NodeProbeItem{NodeID: target.id, NodeName: target.name, RegionCode: target.regionCode, OK: false, Error: &msg},
					cancelled:       true,
					sanitizedErrMsg: msg,
				}
				return
			}
			outcomes[i] = s.probeSingleNode(ctx, target, timeout)
			// 记录测活所用配置快照：回写时仅当节点配置未被订阅同步替换才落库，避免旧配置结果写到新凭据上。
			outcomes[i].cfgEnc = target.cfgEnc
		}(idx, cand)
	}
	wg.Wait()

	testedAt := core.UTCNowISO()
	healthy, failed := 0, 0
	items := make([]NodeProbeItem, 0, len(outcomes))

	// 即使外层请求提前取消，仍通过独立短超时上下文把已测完节点的结果安全落库，避免丢失已完成测活成果。
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancelSave()

	err = db.RunWithRetry(saveCtx, 5, func() error {
		// 每次 SQLite 锁冲突重试前必须重置累计计数与结果切片，彻底根治重试翻倍统计（BUG-V2-13）。
		healthy, failed = 0, 0
		items = items[:0]

		tx, err := s.store.SQL.BeginTx(saveCtx, nil)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback() }()
		for _, oc := range outcomes {
			items = append(items, oc.item)
			if oc.item.OK {
				healthy++
			} else {
				failed++
			}
			if oc.cancelled {
				// 尚未开跑就被取消的节点不覆盖数据库中原有测活记录
				continue
			}
			okInt := 0
			if oc.item.OK {
				okInt = 1
			}
			var latVal any
			if oc.item.LatencyMs != nil {
				latVal = *oc.item.LatencyMs
			}
			var errVal any
			if oc.sanitizedErrMsg != "" {
				errVal = oc.sanitizedErrMsg
			}
			if oc.disableNode {
				if _, err := tx.ExecContext(saveCtx, `
					UPDATE proxy_nodes
					SET enabled = 0, latency_ms = ?, last_test_ok = 0, last_tested_at = ?, last_error = ?, updated_at = ?
					WHERE id = ? AND config_encrypted = ?
				`, latVal, testedAt, errVal, testedAt, oc.item.NodeID, oc.cfgEnc); err != nil {
					return err
				}
			} else {
				if _, err := tx.ExecContext(saveCtx, `
					UPDATE proxy_nodes
					SET latency_ms = ?, last_test_ok = ?, last_tested_at = ?, last_error = ?, updated_at = ?
					WHERE id = ? AND config_encrypted = ?
				`, latVal, okInt, testedAt, errVal, testedAt, oc.item.NodeID, oc.cfgEnc); err != nil {
					return err
				}
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, fmt.Errorf("写回代理节点测活结果失败: %w", err)
	}

	s.writeAudit(saveCtx, actor, "proxies.nodes_tested", "proxy_pool",
		fmt.Sprintf("完成 %d 个代理节点并发测活：可用 %d 个，失败 %d 个", len(items), healthy, failed),
		map[string]any{"tested": len(items), "healthy": healthy, "failed": failed})

	allNodes, _ := s.ListNodes(saveCtx, NodeFilter{})
	regions, _, _ := aggregateRegions(allNodes)
	return &TestNodesResult{
		Tested:  len(items),
		Healthy: healthy,
		Failed:  failed,
		Message: fmt.Sprintf("已完成 %d 个节点连通性测活：%d 个可用、%d 个失败。", len(items), healthy, failed),
		Results: items,
		Regions: regions,
	}, nil
}

// ToggleRegionNodes 按国家或地区代码批量启用或停用其下全部代理节点。
func (s *Service) ToggleRegionNodes(ctx context.Context, regionCode string, enabled bool, actor string) (int64, error) {
	rc := strings.ToUpper(strings.TrimSpace(regionCode))
	if rc == "" || len(rc) > 16 {
		return 0, fmt.Errorf("%w：国家或地区代码不合法", ErrInvalidInput)
	}
	enVal := 0
	if enabled {
		enVal = 1
	}
	var regionNodeIDs []string
	if !enabled {
		regionNodeIDs = s.nodeIDsWhere(ctx, `UPPER(region_code) = ?`, rc)
	}
	nowISO := core.UTCNowISO()
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(
			ctx,
			`UPDATE proxy_nodes SET enabled = ?, updated_at = ? WHERE UPPER(region_code) = ?`,
			enVal, nowISO, rc,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("按地区批量切换代理节点状态失败: %w", err)
	}
	if affected == 0 {
		return 0, fmt.Errorf("%w：地区 %s 下暂无可操作的代理节点", ErrNotFound, rc)
	}
	if !enabled {
		s.closeLiveDialers(regionNodeIDs...)
	}
	verb := "停用"
	if enabled {
		verb = "启用"
	}
	s.writeAudit(ctx, actor, "proxies.region_toggled", "proxy_region:"+rc,
		fmt.Sprintf("已批量%s地区 %s 下 %d 个代理节点", verb, rc, affected),
		map[string]any{"region_code": rc, "enabled": enabled, "updated_count": affected})
	return affected, nil
}

func aggregateRegions(nodes []NodeOut) ([]RegionSummaryOut, int, int) {
	buckets := make(map[string]*RegionSummaryOut)
	enabledTotal, healthyTotal := 0, 0
	for _, n := range nodes {
		isHealthyEnabled := n.Enabled && n.LastTestOK != nil && *n.LastTestOK
		if n.Enabled {
			enabledTotal++
		}
		if isHealthyEnabled {
			healthyTotal++
		}
		rb, ok := buckets[n.RegionCode]
		if !ok {
			rb = &RegionSummaryOut{
				RegionCode:       n.RegionCode,
				RegionLabel:      n.RegionLabel,
				RegionFlag:       n.RegionFlag,
				ColabRecommended: n.ColabRecommended,
			}
			buckets[n.RegionCode] = rb
		}
		rb.TotalNodes++
		if n.Enabled {
			rb.EnabledNodes++
		}
		if isHealthyEnabled {
			rb.HealthyNodes++
			if n.LatencyMs != nil {
				if rb.BestLatencyMs == nil || *n.LatencyMs < *rb.BestLatencyMs {
					v := *n.LatencyMs
					rb.BestLatencyMs = &v
				}
			}
		}
	}
	out := make([]RegionSummaryOut, 0, len(buckets))
	for _, rb := range buckets {
		out = append(out, *rb)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ColabRecommended != out[j].ColabRecommended {
			return out[i].ColabRecommended
		}
		if out[i].HealthyNodes != out[j].HealthyNodes {
			return out[i].HealthyNodes > out[j].HealthyNodes
		}
		li, lj := 999999, 999999
		if out[i].BestLatencyMs != nil {
			li = *out[i].BestLatencyMs
		}
		if out[j].BestLatencyMs != nil {
			lj = *out[j].BestLatencyMs
		}
		if li != lj {
			return li < lj
		}
		if out[i].EnabledNodes != out[j].EnabledNodes {
			return out[i].EnabledNodes > out[j].EnabledNodes
		}
		return out[i].RegionCode < out[j].RegionCode
	})
	return out, enabledTotal, healthyTotal
}
