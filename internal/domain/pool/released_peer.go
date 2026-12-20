package pool

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// RemoveReleasedPeerInTx 仅清理同轮被同步或扫描提前纳管、且已由竞速器确认退卡的 CLI 或公开接口实例，
// 并联动失效本进程远端观测缓存。不凭端点单独认领记录，尤其不能清掉历史胜卡、同名端点和无本地别名的异地实例。
func RemoveReleasedPeerInTx(ctx context.Context, tx *sql.Tx, account, endpoint, session string, roundStarted time.Time) error {
	_, err := RemoveReleasedPeerInTxWithIDs(ctx, tx, account, endpoint, session, roundStarted)
	return err
}

// RemoveReleasedPeerInTxWithIDs 与 RemoveReleasedPeerInTx 语义一致，但额外返回实际被删除的节点编号清单，
// 供调用方在事务提交后联动广播跨副本隧道与缓存失效。
func RemoveReleasedPeerInTxWithIDs(ctx context.Context, tx *sql.Tx, account, endpoint, session string, roundStarted time.Time) ([]string, error) {
	now := core.UTCNowISO()
	cleanAccount := strings.TrimSpace(account)
	cleanEndpoint := strings.TrimSpace(endpoint)
	rows, err := tx.QueryContext(ctx, `DELETE FROM pool_nodes
		WHERE source_type='colab' AND mode='live' AND account_id=? AND TRIM(COALESCE(colab_endpoint,''))=? AND COALESCE(cli_session_name,'')=?
		  AND (id LIKE 'node-colab-%' OR id LIKE 'node-orphan-%' OR id LIKE 'node-adopt-%')
		  AND status IN ('running','warm','orphan') AND created_at>=? AND created_at<=?
		  AND NOT EXISTS (SELECT 1 FROM racer_tasks t WHERE t.winner_node_id=pool_nodes.id)
		RETURNING id,name`, cleanAccount, cleanEndpoint, session, roundStarted.UTC().Format(time.RFC3339), now)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type removed struct{ id, name string }
	var nodes []removed
	for rows.Next() {
		var n removed
		if err := rows.Scan(&n.id, &n.name); err != nil {
			return nil, err
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil || len(nodes) == 0 {
		return nil, err
	}
	meta := map[string]any{
		"mode":             string(core.ModeLive),
		"verified_stopped": true,
		"stopped_at":       now,
	}
	if cleanAccount != "" {
		meta["account_id"] = cleanAccount
	}
	if cleanEndpoint != "" {
		meta["colab_endpoint"] = cleanEndpoint
	}
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		if err := recordNodeRemovalWithMetaInTx(ctx, tx, "racer", n.id, n.name, "colab", meta, now); err != nil {
			return nil, err
		}
		ids = append(ids, n.id)
	}
	if err := RecalculateAccountBurnRateInTx(ctx, tx, cleanAccount, string(core.ModeLive), now); err != nil {
		return nil, err
	}
	for _, id := range ids {
		invalidateActiveRemoteCaches(id)
	}
	return ids, nil
}
