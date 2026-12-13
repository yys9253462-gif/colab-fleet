package pool

import (
	"context"
	"database/sql"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// RemoveReleasedPeerInTx 仅清理同轮被同步或扫描提前纳管、且已由竞速器确认退卡的 CLI 或公开接口实例。
// 不凭端点单独认领记录，尤其不能清掉历史胜卡、同名端点和无本地别名的异地实例。
func RemoveReleasedPeerInTx(ctx context.Context, tx *sql.Tx, account, endpoint, session string, roundStarted time.Time) error {
	now := core.UTCNowISO()
	rows, err := tx.QueryContext(ctx, `DELETE FROM pool_nodes
		WHERE source_type='colab' AND mode='live' AND account_id=? AND colab_endpoint=? AND COALESCE(cli_session_name,'')=?
		  AND (id LIKE 'node-colab-%' OR id LIKE 'node-orphan-%' OR id LIKE 'node-adopt-%')
		  AND status IN ('running','warm','orphan') AND created_at>=? AND created_at<=?
		  AND NOT EXISTS (SELECT 1 FROM racer_tasks t WHERE t.winner_node_id=pool_nodes.id)
		RETURNING id,name`, account, endpoint, session, roundStarted.UTC().Format(time.RFC3339), now)
	if err != nil {
		return err
	}
	defer rows.Close()
	type removed struct{ id, name string }
	var nodes []removed
	for rows.Next() {
		var n removed
		if err := rows.Scan(&n.id, &n.name); err != nil {
			return err
		}
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil || len(nodes) == 0 {
		return err
	}
	for _, n := range nodes {
		if err := recordNodeRemovalInTx(ctx, tx, "racer", n.id, n.name, "colab", now); err != nil {
			return err
		}
	}
	return RecalculateAccountBurnRateInTx(ctx, tx, account, string(core.ModeLive), now)
}
