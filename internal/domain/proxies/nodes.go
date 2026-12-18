// 包 proxies 的节点管理、并发批量测活与地区聚合模块。
package proxies

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

const (
	// probeSaveBatchSize 为测活结果分批落库的单事务最大更新条数，避免大池单事务长锁或超时回滚。
	probeSaveBatchSize = 100
)

// ListNodes 按条件筛选查询全量脱敏代理节点列表。
func (s *Service) ListNodes(ctx context.Context, filter NodeFilter) ([]NodeOut, error) {
	nodes, err := listNodes(ctx, s.store.Reader(), filter)
	if err != nil {
		return nil, err
	}
	s.annotateNodesSelfLoop(nodes)
	return nodes, nil
}

func listNodes(ctx context.Context, reader subscriptionReader, filter NodeFilter) ([]NodeOut, error) {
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

	rows, err := reader.QueryContext(ctx, query, args...)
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

// UpdateNode 在写事务内读取当前节点，仅更改显式提交的不同字段。
func (s *Service) UpdateNode(ctx context.Context, nodeID string, input UpdateNodeInput, actor string) (*NodeOut, error) {
	id := strings.TrimSpace(nodeID)
	var name string
	if input.Name != nil {
		name = strings.TrimSpace(*input.Name)
		if name == "" {
			return nil, fmt.Errorf("%w：节点名称不能为空", ErrInvalidInput)
		}
	}
	var node *NodeOut
	changed := false
	regionChanged := false
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		node, err = s.nodeForMutation(ctx, tx, id)
		if err != nil {
			return err
		}
		prevRegion := strings.ToUpper(strings.TrimSpace(node.RegionCode))
		prevRec := node.ColabRecommended
		rename := input.Name != nil && name != node.Name
		toggle := input.Enabled != nil && *input.Enabled != node.Enabled
		changed = rename || toggle
		regionChanged = false
		if !changed {
			return nil
		}
		node.UpdatedAt = core.UTCNowISO()
		sets := []string{"updated_at=?"}
		args := []any{node.UpdatedAt}
		if rename {
			meta := proxycore.DetectRegion(name)
			node.Name, node.RegionCode, node.RegionLabel, node.RegionFlag = name, meta.Code, meta.Label, meta.Flag
			node.ColabRecommended = meta.ColabRecommended
			regionChanged = prevRegion != strings.ToUpper(strings.TrimSpace(meta.Code)) || prevRec != meta.ColabRecommended
			sets = append(sets, "name=?, region_code=?, region_label=?, region_flag=?, colab_recommended=?")
			args = append(args, name, meta.Code, meta.Label, meta.Flag, boolToInt(meta.ColabRecommended))
		}
		if toggle {
			node.Enabled = *input.Enabled
			sets = append(sets, "enabled=?")
			args = append(args, boolToInt(node.Enabled))
		}
		args = append(args, id)
		if _, err := tx.ExecContext(ctx, "UPDATE proxy_nodes SET "+strings.Join(sets, ", ")+" WHERE id=?", args...); err != nil {
			return err
		}
		if rename {
			if err := recountSubscription(ctx, tx, node.SubscriptionID, node.UpdatedAt); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, fmt.Errorf("更新代理节点失败: %w", err)
	}
	if (input.Enabled != nil && !*input.Enabled) || regionChanged {
		s.closeLiveDialers(id)
	}
	if !changed {
		return node, nil
	}
	stateText := "停用"
	if node.Enabled {
		stateText = "启用"
	}
	s.writeAudit(ctx, actor, "proxies.node_updated", "proxy_node:"+id,
		fmt.Sprintf("已更新代理节点「%s」（状态：%s，地区：%s）", node.Name, stateText, node.RegionCode), nil)
	return node, nil
}

// DeleteNode 删除单个代理节点并同步回算所属订阅的节点数与地区数。
func (s *Service) DeleteNode(ctx context.Context, nodeID, actor string) error {
	id := strings.TrimSpace(nodeID)
	var node *NodeOut
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		node, err = s.nodeForMutation(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM proxy_nodes WHERE id=?", id); err != nil {
			return err
		}
		if err := recountSubscription(ctx, tx, node.SubscriptionID, core.UTCNowISO()); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return fmt.Errorf("删除代理节点失败: %w", err)
	}
	s.closeLiveDialers(id)
	s.writeAudit(ctx, actor, "proxies.node_deleted", "proxy_node:"+id,
		fmt.Sprintf("已删除代理节点「%s」", node.Name), nil)
	return nil
}

func recountSubscription(ctx context.Context, tx *sql.Tx, subID, updatedAt string) error {
	var nodes, regions int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*), COUNT(DISTINCT region_code)
		FROM proxy_nodes WHERE subscription_id=?`, subID).Scan(&nodes, &regions); err != nil {
		return fmt.Errorf("读取订阅节点与地区数失败: %w", err)
	}
	_, err := tx.ExecContext(ctx, "UPDATE proxy_subscriptions SET node_count=?, region_count=?, updated_at=? WHERE id=?", nodes, regions, updatedAt, subID)
	return err
}

func boolToInt(value bool) int {
	if value {
		return 1
	}
	return 0
}

func cancelledProbeOutcome(target probeTarget) singleProbeOutcome {
	msg := "测活任务已取消"
	return singleProbeOutcome{
		item: NodeProbeItem{
			NodeID:     target.id,
			NodeName:   target.name,
			RegionCode: target.regionCode,
			OK:         false,
			Error:      &msg,
		},
		cancelled:       true,
		sanitizedErrMsg: msg,
	}
}

// calcProbeSaveTimeout 按待写回节点规模动态计算写回超时预算，防止大池批量测活被硬编码 5 秒预算整批回滚。
func calcProbeSaveTimeout(total int) time.Duration {
	if total <= 0 {
		return 5 * time.Second
	}
	batches := (total + probeSaveBatchSize - 1) / probeSaveBatchSize
	budget := 5*time.Second + time.Duration(batches)*2*time.Second
	if budget > 60*time.Second {
		return 60 * time.Second
	}
	return budget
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
	singleLimit := maxPositive(s.cfg.concurrency, DefaultTestConcurrency)
	workerCount := singleLimit
	if len(candidates) < workerCount {
		workerCount = len(candidates)
	}
	serviceSem := s.serviceProbeSem()
	var nextIdx atomic.Int64
	var wg sync.WaitGroup

	// 采用固定数量工作协程池并叠加服务级并发上限，避免大池瞬时拉起海量协程。
	for w := 0; w < workerCount; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				i := int(nextIdx.Add(1) - 1)
				if i >= len(candidates) {
					return
				}
				target := candidates[i]
				if ctx.Err() != nil {
					outcomes[i] = cancelledProbeOutcome(target)
					continue
				}
				select {
				case serviceSem <- struct{}{}:
				case <-ctx.Done():
					outcomes[i] = cancelledProbeOutcome(target)
					continue
				}
				// 仅在真正取得执行槽位、即将开测前按节点分配真实单调代际与起测时间戳，
				// 既防止先起后回的慢测活反杀新结果，也防止排队期间被定向测活插队后新鲜实测被误判为旧结果丢弃。
				func() {
					defer func() { <-serviceSem }()
					probeEpoch := s.probeSeq.Add(1)
					startedAt := core.UTCNowISO()
					oc := s.probeSingleNode(ctx, target, timeout)
					oc.cfgEnc = target.cfgEnc
					oc.startedAt = startedAt
					oc.probeEpoch = probeEpoch
					outcomes[i] = oc
				}()
			}
		}()
	}
	wg.Wait()

	healthy, failed, cancelledCount := 0, 0, 0
	items := make([]NodeProbeItem, 0, len(outcomes))
	writeTargets := make([]singleProbeOutcome, 0, len(outcomes))
	for _, oc := range outcomes {
		items = append(items, oc.item)
		if oc.item.OK {
			healthy++
		} else {
			failed++
		}
		if oc.cancelled {
			cancelledCount++
			// 尚未开跑就被取消的节点不覆盖数据库中原有测活记录。
			continue
		}
		writeTargets = append(writeTargets, oc)
	}

	// 写回前统一按节点编号升序排列，与批量治理等写事务保持一致锁序，降低数据库死锁概率。
	sort.Slice(writeTargets, func(i, j int) bool {
		if writeTargets[i].item.NodeID != writeTargets[j].item.NodeID {
			return writeTargets[i].item.NodeID < writeTargets[j].item.NodeID
		}
		return writeTargets[i].probeEpoch < writeTargets[j].probeEpoch
	})

	// 即使外层请求提前取消，仍通过独立动态预算上下文把已测完节点分批安全落库，避免丢失已完成测活成果。
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), calcProbeSaveTimeout(len(writeTargets)))
	defer cancelSave()

	var disabledIDs []string
	for batch := range slices.Chunk(writeTargets, probeSaveBatchSize) {
		var batchDisabled []string
		// 按批次串行化本进程内测活结果回写决策，兼顾防乱序覆写与短事务快速释锁。
		s.probeCommitMu.Lock()
		if s.probeCommitted == nil {
			s.probeCommitted = make(map[string]uint64)
		}
		batchErr := db.RunWithRetry(saveCtx, 5, func() error {
			batchDisabled = batchDisabled[:0]
			committedNow := make(map[string]uint64, len(batch))

			tx, err := s.store.SQL.BeginTx(saveCtx, nil)
			if err != nil {
				return err
			}
			defer func() { _ = tx.Rollback() }()
			for _, oc := range batch {
				// 若本进程内已有更晚发起的并发测活结果提交，直接跳过避免旧超时结果反杀新健康状态。
				if prevEpoch := s.probeCommitted[oc.item.NodeID]; oc.probeEpoch > 0 && prevEpoch > oc.probeEpoch {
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
				nodeTestedAt := oc.startedAt
				if nodeTestedAt == "" {
					nodeTestedAt = core.UTCNowISO()
				}
				if oc.disableNode {
					res, err := tx.ExecContext(saveCtx, `
						UPDATE proxy_nodes
						SET enabled = 0, latency_ms = ?, last_test_ok = 0, last_tested_at = ?, last_error = ?, updated_at = ?
						WHERE id = ? AND config_encrypted = ?
						  AND (last_tested_at IS NULL OR last_tested_at = '' OR last_tested_at <= ?)
					`, latVal, nodeTestedAt, errVal, nodeTestedAt, oc.item.NodeID, oc.cfgEnc, nodeTestedAt)
					if err != nil {
						return err
					}
					if aff, affErr := res.RowsAffected(); affErr == nil && aff > 0 {
						batchDisabled = append(batchDisabled, oc.item.NodeID)
						committedNow[oc.item.NodeID] = oc.probeEpoch
					}
				} else {
					res, err := tx.ExecContext(saveCtx, `
						UPDATE proxy_nodes
						SET latency_ms = ?, last_test_ok = ?, last_tested_at = ?, last_error = ?, updated_at = ?
						WHERE id = ? AND config_encrypted = ?
						  AND (last_tested_at IS NULL OR last_tested_at = '' OR last_tested_at <= ?)
					`, latVal, okInt, nodeTestedAt, errVal, nodeTestedAt, oc.item.NodeID, oc.cfgEnc, nodeTestedAt)
					if err != nil {
						return err
					}
					if aff, affErr := res.RowsAffected(); affErr == nil && aff > 0 {
						committedNow[oc.item.NodeID] = oc.probeEpoch
					}
				}
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			for nid, ep := range committedNow {
				if ep > s.probeCommitted[nid] {
					s.probeCommitted[nid] = ep
				}
			}
			return nil
		})
		s.probeCommitMu.Unlock()
		if batchErr != nil {
			if len(disabledIDs) > 0 {
				s.closeLiveDialers(disabledIDs...)
			}
			return nil, fmt.Errorf("写回代理节点测活结果失败: %w", batchErr)
		}
		disabledIDs = append(disabledIDs, batchDisabled...)
	}
	if len(disabledIDs) > 0 {
		s.closeLiveDialers(disabledIDs...)
	}

	s.writeAudit(saveCtx, actor, "proxies.nodes_tested", "proxy_pool",
		fmt.Sprintf("完成 %d 个代理节点并发测活：可用 %d 个，失败 %d 个", len(items), healthy, failed),
		map[string]any{"tested": len(items), "healthy": healthy, "failed": failed, "cancelled": cancelledCount})

	// 写后即读走主写库，避免读写分离主从延迟导致当次测活汇总回显陈旧健康态。
	allNodes, _ := listNodes(saveCtx, s.store.SQL, NodeFilter{})
	s.annotateNodesSelfLoop(allNodes)
	regions, _, _ := aggregateRegions(allNodes)
	return &TestNodesResult{
		Tested:    len(items),
		Healthy:   healthy,
		Failed:    failed,
		Cancelled: cancelledCount,
		Message:   fmt.Sprintf("已完成 %d 个节点连通性测活：%d 个可用、%d 个失败。", len(items), healthy, failed),
		Results:   items,
		Regions:   regions,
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
	nowISO := core.UTCNowISO()
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		regionNodeIDs = nil
		rows, execErr := s.store.SQL.QueryContext(
			ctx,
			`UPDATE proxy_nodes SET enabled = ?, updated_at = ? WHERE UPPER(region_code) = ? RETURNING id`,
			enVal, nowISO, rc,
		)
		if execErr != nil {
			return execErr
		}
		defer rows.Close()
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				return err
			}
			regionNodeIDs = append(regionNodeIDs, id)
		}
		affected = int64(len(regionNodeIDs))
		return rows.Err()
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
	nonSelfLoopCount := make(map[string]int)
	selfLoopCount := make(map[string]int)
	staleCutoff := time.Now().UTC().Add(-staleProxyTestThreshold)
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
			if n.LastTestOK == nil || *n.LastTestOK {
				if n.SelfLoop {
					selfLoopCount[n.RegionCode]++
				} else {
					nonSelfLoopCount[n.RegionCode]++
				}
				if n.LastTestedAt != nil && strings.TrimSpace(*n.LastTestedAt) != "" {
					if rb.LatestTestedAt == nil || *n.LastTestedAt > *rb.LatestTestedAt {
						v := *n.LastTestedAt
						rb.LatestTestedAt = &v
					}
				}
			}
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
		if selfLoopCount[rb.RegionCode] > 0 && nonSelfLoopCount[rb.RegionCode] == 0 {
			rb.SelfLoopOnly = true
		}
		if rb.EnabledNodes > 0 {
			if rb.LatestTestedAt == nil {
				rb.HasStaleTest = true
			} else if t, err := time.Parse(time.RFC3339, *rb.LatestTestedAt); err != nil || t.Before(staleCutoff) {
				rb.HasStaleTest = true
			}
		}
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
