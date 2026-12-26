package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type sqlRowsQueryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// AccountHasActiveLiveRaceInTx 判断指定账号当前是否处于活跃实机抢卡任务的在途申请、显存实测、挂起接管或停机/胜出收尾窗口。
// 命中时定时账号同步与游离扫描必须避让、严禁抢先将尚未完成显存核验或待自动退卡的新云端实例纳管进显卡池。
func AccountHasActiveLiveRaceInTx(ctx context.Context, q sqlRowsQueryer, accountID string) (bool, error) {
	cleanAcc := strings.TrimSpace(accountID)
	if cleanAcc == "" {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(account_ids_json, '')
		FROM racer_tasks
		WHERE mode = 'live'
		  AND (
			  status IN ('pending', 'running', 'queued')
			  OR (status IN ('cancelled', 'succeeded') AND finished_at IS NULL)
		  )`)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw string
		if scanErr := rows.Scan(&raw); scanErr != nil {
			return false, scanErr
		}
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || trimmed == "[]" || trimmed == "null" {
			return true, nil
		}
		var ids []string
		if unmarshalErr := json.Unmarshal([]byte(trimmed), &ids); unmarshalErr != nil {
			// 解析异常时按保守策略视为全池活跃，严禁在不确定窗口内抢先纳管。
			return true, nil
		}
		if len(ids) == 0 || slices.Contains(ids, cleanAcc) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// CanReclaimAutoAdoptedDowngradeNode 核验同账号同端点的在池记录是否全部属于「本轮抢卡窗内被定时同步/游离扫描
// 抢先纳管、且无人工锁定、非胜卡、无活跃部署、无活跃训练」的安全可回收降级实例。
// 仅当存在匹配在池记录且所有匹配记录均严格满足全部六项安全条件时返回 true，否则返回 false 以守住防误杀护栏。
func CanReclaimAutoAdoptedDowngradeNode(ctx context.Context, q sqlRowsQueryer, accountID, endpoint, altEndpoint string, roundStarted time.Time) (bool, error) {
	cleanAcc := strings.TrimSpace(accountID)
	ep1 := strings.TrimSpace(endpoint)
	ep2 := strings.TrimSpace(altEndpoint)
	if cleanAcc == "" || (ep1 == "" && ep2 == "") || roundStarted.IsZero() {
		return false, nil
	}
	if ep1 == "" {
		ep1 = ep2
	}
	rows, err := q.QueryContext(ctx, `SELECT pool_nodes.id,
			COALESCE(pool_nodes.created_at, ''),
			COALESCE(pool_nodes.lock_holder, ''),
			EXISTS(SELECT 1 FROM racer_tasks t WHERE t.winner_node_id = pool_nodes.id),
			EXISTS(SELECT 1 FROM recipe_deployments d WHERE d.node_id = pool_nodes.id AND d.status NOT IN ('stopped', 'failed')),
			EXISTS(SELECT 1 FROM training_jobs j WHERE j.node_id = pool_nodes.id AND j.status IN ('preparing', 'training', 'saving') AND COALESCE(j.finished_at, '') = '')
		FROM pool_nodes
		WHERE pool_nodes.source_type = 'colab'
		  AND pool_nodes.mode = 'live'
		  AND pool_nodes.account_id = ?
		  AND pool_nodes.status <> 'stopped'
		  AND (
			  TRIM(COALESCE(pool_nodes.colab_endpoint, '')) = ?
			  OR (? <> '' AND LOWER(TRIM(COALESCE(pool_nodes.colab_endpoint, ''))) = LOWER(?))
			  OR EXISTS (
				  SELECT 1 FROM colab_public_runtime_links l
				  WHERE l.account_id = pool_nodes.account_id
				    AND (
						(TRIM(l.endpoint) = TRIM(COALESCE(pool_nodes.colab_endpoint, ''))
						 AND (LOWER(TRIM(l.runtime_id)) = LOWER(?) OR (? <> '' AND LOWER(TRIM(l.runtime_id)) = LOWER(?))))
						OR
						(LOWER(TRIM(l.runtime_id)) = LOWER(TRIM(COALESCE(pool_nodes.colab_endpoint, '')))
						 AND (TRIM(l.endpoint) = ? OR (? <> '' AND TRIM(l.endpoint) = ?)))
					)
			  )
		  )`, cleanAcc, ep1, ep2, ep2, ep1, ep2, ep2, ep1, ep2, ep2)
	if err != nil {
		return false, err
	}
	defer rows.Close()

	// 允许 5 秒时间容差以兼容秒级截断（RFC3339 与 RFC3339Nano 混存），同时严格拦截任何本轮前已存在的旧卡。
	minCreated := roundStarted.UTC().Add(-5 * time.Second)
	matched := 0
	for rows.Next() {
		var id, createdRaw, lockHolder string
		var hasWinner, hasDeploy, hasTrain bool
		if scanErr := rows.Scan(&id, &createdRaw, &lockHolder, &hasWinner, &hasDeploy, &hasTrain); scanErr != nil {
			return false, scanErr
		}
		matched++
		isAutoAdopted := strings.HasPrefix(id, "node-colab-") || strings.HasPrefix(id, "node-orphan-") || strings.HasPrefix(id, "node-adopt-")
		if !isAutoAdopted || strings.TrimSpace(lockHolder) != "" || hasWinner || hasDeploy || hasTrain {
			return false, nil
		}
		createdTS, ok := core.ParseUTCTimestamp(createdRaw)
		if !ok || createdTS.Before(minCreated) {
			return false, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return matched > 0, nil
}

// autoAdoptedNodeFilter 描述本轮抢卡自动回收已确认释放云卡的统一过滤条件，
// 供降级退卡与同轮迟到同伴卡共享同一套六项防误删红线、公开端点双向关联与 ±5 秒精确时间解析。
type autoAdoptedNodeFilter struct {
	account          string
	endpoint         string
	altEndpoint      string
	matchSession     bool
	session          string
	roundStarted     time.Time
	downgradeReclaim bool
}

// removeAutoAdoptedNodesInTx 统一清理同轮内被定时同步或游离扫描抢先自动纳管、且满足全部六项安全条件的本地节点记录，
// 并落盘带明确元数据的删除审计、重算账号燃速及失效本进程远端观测缓存。
func removeAutoAdoptedNodesInTx(ctx context.Context, tx *sql.Tx, filter autoAdoptedNodeFilter) ([]string, error) {
	cleanAcc := strings.TrimSpace(filter.account)
	ep1 := strings.TrimSpace(filter.endpoint)
	ep2 := strings.TrimSpace(filter.altEndpoint)
	if cleanAcc == "" || (ep1 == "" && ep2 == "") || filter.roundStarted.IsZero() {
		return nil, nil
	}
	if ep1 == "" {
		ep1 = ep2
	}
	nowUTC := time.Now().UTC()
	now := nowUTC.Format("2006-01-02T15:04:05Z")
	minCreated := filter.roundStarted.UTC().Add(-5 * time.Second)
	maxCreated := nowUTC.Add(5 * time.Second)

	sessionClause := ""
	candArgs := []any{cleanAcc, ep1, ep2, ep2, ep1, ep2, ep2, ep1, ep2, ep2}
	if filter.matchSession {
		sessionClause = "\n\t\t  AND COALESCE(pool_nodes.cli_session_name, '') = ?"
		candArgs = append(candArgs, filter.session)
	}

	// 先在事务内读取候选节点并用精确 UTC 时间解析校验创建窗口（避免 RFC3339 与 RFC3339Nano 字符串字典序差异），
	// 再按六项安全条件原子执行 DELETE ... RETURNING。
	candRows, err := tx.QueryContext(ctx, `SELECT pool_nodes.id, COALESCE(pool_nodes.created_at, '')
		FROM pool_nodes
		WHERE pool_nodes.source_type = 'colab'
		  AND pool_nodes.mode = 'live'
		  AND pool_nodes.account_id = ?
		  AND (
			  TRIM(COALESCE(pool_nodes.colab_endpoint, '')) = ?
			  OR (? <> '' AND LOWER(TRIM(COALESCE(pool_nodes.colab_endpoint, ''))) = LOWER(?))
			  OR EXISTS (
				  SELECT 1 FROM colab_public_runtime_links l
				  WHERE l.account_id = pool_nodes.account_id
				    AND (
						(TRIM(l.endpoint) = TRIM(COALESCE(pool_nodes.colab_endpoint, ''))
						 AND (LOWER(TRIM(l.runtime_id)) = LOWER(?) OR (? <> '' AND LOWER(TRIM(l.runtime_id)) = LOWER(?))))
						OR
						(LOWER(TRIM(l.runtime_id)) = LOWER(TRIM(COALESCE(pool_nodes.colab_endpoint, '')))
						 AND (TRIM(l.endpoint) = ? OR (? <> '' AND TRIM(l.endpoint) = ?)))
					)
			  )
		  )`+sessionClause+`
		  AND (pool_nodes.id LIKE 'node-colab-%' OR pool_nodes.id LIKE 'node-orphan-%' OR pool_nodes.id LIKE 'node-adopt-%')
		  AND pool_nodes.status IN ('running', 'warm', 'orphan')
		  AND TRIM(COALESCE(pool_nodes.lock_holder, '')) = ''
		  AND NOT EXISTS (SELECT 1 FROM racer_tasks t WHERE t.winner_node_id = pool_nodes.id)
		  AND NOT EXISTS (SELECT 1 FROM recipe_deployments d WHERE d.node_id = pool_nodes.id AND d.status NOT IN ('stopped', 'failed'))
		  AND NOT EXISTS (SELECT 1 FROM training_jobs j WHERE j.node_id = pool_nodes.id AND j.status IN ('preparing', 'training', 'saving') AND COALESCE(j.finished_at, '') = '')`,
		candArgs...)
	if err != nil {
		return nil, err
	}
	var eligibleIDs []string
	for candRows.Next() {
		var id, createdRaw string
		if scanErr := candRows.Scan(&id, &createdRaw); scanErr != nil {
			_ = candRows.Close()
			return nil, scanErr
		}
		createdTS, ok := core.ParseUTCTimestamp(createdRaw)
		if !ok || createdTS.Before(minCreated) || createdTS.After(maxCreated) {
			continue
		}
		eligibleIDs = append(eligibleIDs, id)
	}
	if closeErr := candRows.Close(); closeErr != nil {
		return nil, closeErr
	}
	if err := candRows.Err(); err != nil || len(eligibleIDs) == 0 {
		return nil, err
	}

	type removed struct{ id, name string }
	var nodes []removed
	delSessionClause := ""
	if filter.matchSession {
		delSessionClause = "\n\t\t\t  AND COALESCE(cli_session_name, '') = ?"
	}
	for _, cid := range eligibleIDs {
		var n removed
		delArgs := []any{cid, cleanAcc}
		if filter.matchSession {
			delArgs = append(delArgs, filter.session)
		}
		delErr := tx.QueryRowContext(ctx, `DELETE FROM pool_nodes
			WHERE id = ?
			  AND source_type = 'colab'
			  AND mode = 'live'
			  AND account_id = ?`+delSessionClause+`
			  AND (id LIKE 'node-colab-%' OR id LIKE 'node-orphan-%' OR id LIKE 'node-adopt-%')
			  AND status IN ('running', 'warm', 'orphan')
			  AND TRIM(COALESCE(lock_holder, '')) = ''
			  AND NOT EXISTS (SELECT 1 FROM racer_tasks t WHERE t.winner_node_id = pool_nodes.id)
			  AND NOT EXISTS (SELECT 1 FROM recipe_deployments d WHERE d.node_id = pool_nodes.id AND d.status NOT IN ('stopped', 'failed'))
			  AND NOT EXISTS (SELECT 1 FROM training_jobs j WHERE j.node_id = pool_nodes.id AND j.status IN ('preparing', 'training', 'saving') AND COALESCE(j.finished_at, '') = '')
			RETURNING id, name`, delArgs...).Scan(&n.id, &n.name)
		if errors.Is(delErr, sql.ErrNoRows) {
			continue
		}
		if delErr != nil {
			return nil, delErr
		}
		nodes = append(nodes, n)
	}
	if len(nodes) == 0 {
		return nil, nil
	}
	meta := map[string]any{
		"mode":             string(core.ModeLive),
		"verified_stopped": true,
		"stopped_at":       now,
	}
	if filter.downgradeReclaim {
		meta["downgrade_reclaim"] = true
	}
	if cleanAcc != "" {
		meta["account_id"] = cleanAcc
	}
	if ep1 != "" {
		meta["colab_endpoint"] = ep1
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if err := recordNodeRemovalWithMetaInTx(ctx, tx, "racer", n.id, n.name, "colab", meta, now); err != nil {
			return nil, err
		}
		ids = append(ids, n.id)
	}
	if err := RecalculateAccountBurnRateInTx(ctx, tx, cleanAcc, string(core.ModeLive), now); err != nil {
		return nil, err
	}
	for _, id := range ids {
		invalidateActiveRemoteCaches(id)
	}
	return ids, nil
}

// RemoveReclaimedDowngradeNodesInTxWithIDs 在云端双重确认已停机释放本轮降级卡后，
// 原子清理同轮内被定时同步或游离扫描抢先自动纳管、且满足全部六项安全条件的本地节点记录并重算燃速。
func RemoveReclaimedDowngradeNodesInTxWithIDs(ctx context.Context, tx *sql.Tx, account, endpoint, altEndpoint string, roundStarted time.Time) ([]string, error) {
	return removeAutoAdoptedNodesInTx(ctx, tx, autoAdoptedNodeFilter{
		account:          account,
		endpoint:         endpoint,
		altEndpoint:      altEndpoint,
		matchSession:     false,
		roundStarted:     roundStarted,
		downgradeReclaim: true,
	})
}

// RemoveReleasedPeerInTx 仅清理同轮被同步或扫描提前纳管、且已由竞速器确认退卡的 CLI 或公开接口实例，
// 并联动失效本进程远端观测缓存。不凭端点单独认领记录，尤其不能清掉历史胜卡、同名端点和无本地别名的异地实例。
func RemoveReleasedPeerInTx(ctx context.Context, tx *sql.Tx, account, endpoint, session string, roundStarted time.Time) error {
	_, err := RemoveReleasedPeerInTxWithIDs(ctx, tx, account, endpoint, session, roundStarted)
	return err
}

// RemoveReleasedPeerInTxWithIDs 与 RemoveReleasedPeerInTx 语义一致，但额外返回实际被删除的节点编号清单，
// 供调用方在事务提交后联动广播跨副本隧道与缓存失效。
func RemoveReleasedPeerInTxWithIDs(ctx context.Context, tx *sql.Tx, account, endpoint, session string, roundStarted time.Time) ([]string, error) {
	return RemoveReleasedPeerWithAltInTxWithIDs(ctx, tx, account, endpoint, "", session, roundStarted)
}

// RemoveReleasedPeerWithAltInTxWithIDs 与 RemoveReleasedPeerInTxWithIDs 一致，
// 额外接受公开运行时编号 altEndpoint 以通过 colab_public_runtime_links 双向关联匹配同轮已退迟到卡。
func RemoveReleasedPeerWithAltInTxWithIDs(ctx context.Context, tx *sql.Tx, account, endpoint, altEndpoint, session string, roundStarted time.Time) ([]string, error) {
	return removeAutoAdoptedNodesInTx(ctx, tx, autoAdoptedNodeFilter{
		account:          account,
		endpoint:         endpoint,
		altEndpoint:      altEndpoint,
		matchSession:     true,
		session:          session,
		roundStarted:     roundStarted,
		downgradeReclaim: false,
	})
}
