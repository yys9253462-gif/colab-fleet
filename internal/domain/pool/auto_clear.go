package pool

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// vanishedGracePeriod 刚登记不久的卡不参与"谷歌侧已消失"判定，避免与正在进行的抢卡、同步交错误判。
const vanishedGracePeriod = 5 * time.Minute

// PurgeStoppedCloudNodes 自动删除已确认停止（verified_stopped=1）的云端显卡记录，返回删除条数。
// 云端卡停止后不可恢复，保留记录只会让人误以为卡还在。自有主机停用后可重新启用，不在此清理。
func (s *Service) PurgeStoppedCloudNodes(ctx context.Context, actor string) int {
	mode := string(s.effectiveMode(ctx))
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT id FROM pool_nodes
		WHERE source_type = 'colab' AND status = 'stopped' AND verified_stopped = 1 AND mode = ?`, mode)
	if err != nil {
		return 0
	}
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	_ = rows.Close()
	if len(ids) == 0 {
		return 0
	}
	res, err := s.ClearStoppedNodes(ctx, ids, actor)
	if err != nil {
		return 0
	}
	return res.Removed
}

// markVanishedCloudNodes 把本站登记为在线、但谷歌侧已确认不存在的云端卡标记为已停止并下线其部署。
// remotes 为本次扫描到的端点；confirm 用于二次复核（单次列表偶发遗漏不能把仍在运行的卡移出算力池）。
func (s *Service) markVanishedCloudNodes(ctx context.Context, accountID string, remotes map[string]bool, confirm func() (map[string]bool, error), actor string) int {
	mode := string(s.effectiveMode(ctx))
	cutoff := time.Now().UTC().Add(-vanishedGracePeriod).Format("2006-01-02T15:04:05Z")
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT id, name, TRIM(COALESCE(colab_endpoint, '')) FROM pool_nodes
		WHERE account_id = ? AND source_type = 'colab' AND mode = ? AND status IN ('running', 'warm', 'orphan')
		AND created_at < ? AND TRIM(COALESCE(colab_endpoint, '')) <> ''`, accountID, mode, cutoff)
	if err != nil {
		return 0
	}
	type cand struct{ id, name, ep string }
	var missing []cand
	for rows.Next() {
		var c cand
		if rows.Scan(&c.id, &c.name, &c.ep) == nil && !remotes[c.ep] {
			missing = append(missing, c)
		}
	}
	_ = rows.Close()
	if len(missing) == 0 {
		return 0
	}
	second, err := confirm()
	if err != nil {
		return 0
	}
	nowISO := s.nowISO()
	marked := 0
	for _, c := range missing {
		if second[c.ep] {
			continue
		}
		_ = db.RunWithRetry(ctx, 3, func() error {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			res, execErr := tx.ExecContext(ctx, `UPDATE pool_nodes
				SET status = 'stopped', verified_stopped = 1, keep_alive_enabled = 0, lock_holder = NULL, locked_at = NULL,
				    vram_used_gb = 0.0, gpu_util_percent = 0.0, vram_used_observed = FALSE, gpu_util_observed = FALSE, proxy_token_encrypted = '', jupyter_kernel_id = NULL, updated_at = ?
				WHERE id = ? AND status IN ('running', 'warm', 'orphan')`, nowISO, c.id)
			if execErr != nil {
				return execErr
			}
			if n, _ := res.RowsAffected(); n == 0 {
				return nil
			}
			if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, c.id, "云端运行时已被谷歌回收", nowISO); err != nil {
				return err
			}
			if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, mode, nowISO); err != nil {
				return err
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_vanished", c.id, "ok",
				fmt.Sprintf("节点「%s」在谷歌侧已不存在（两次扫描确认），已标记停止", c.name), nil, nowISO); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			marked++
			return nil
		})
	}
	return marked
}

func endpointSet(remotes []RemoteAssignment) map[string]bool {
	out := make(map[string]bool, len(remotes))
	for _, r := range remotes {
		if ep := strings.TrimSpace(r.ColabEndpoint); ep != "" {
			out[ep] = true
		}
	}
	return out
}
