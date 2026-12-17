package pool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// vanishedGracePeriod 刚登记不久的卡不参与"谷歌侧已消失"判定，避免与正在进行的抢卡、同步交错误判。
const vanishedGracePeriod = 5 * time.Minute

// stoppedCloudRetentionWindow 实机已确认停机云卡在自动物理清理前的最短保留窗口（72 小时），
// 用于保障延迟官方出账归属、历史多卡分摊与旧端点复用防污染卫兵正常生效。
const stoppedCloudRetentionWindow = 72 * time.Hour

// PurgeStoppedCloudNodes 自动清理已确认停止（verified_stopped=1）的云端显卡记录，返回删除条数。
// 实机模式仅自动清理已超过 72 小时对账结算窗的记录（按不可变 stopped_at 判定，72 小时内保留护账，用户仍可主动手动清除）；
// 演练模式不涉及谷歌官方对账，直接自动清理；同时清理跨模式下超窗历史留痕。自有主机停用后可重新启用，不在此清理。
func (s *Service) PurgeStoppedCloudNodes(ctx context.Context, actor string) int {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id, mode, COALESCE(NULLIF(stopped_at, ''), updated_at) FROM pool_nodes
		WHERE source_type = 'colab' AND status = 'stopped' AND verified_stopped = 1`)
	if err != nil {
		return 0
	}
	cutoff := s.nowUTC().Add(-stoppedCloudRetentionWindow)
	idsByMode := make(map[string][]string)
	for rows.Next() {
		var id, mode, stoppedRaw string
		if rows.Scan(&id, &mode, &stoppedRaw) != nil {
			continue
		}
		if mode == string(core.ModeLive) {
			stoppedAt, ok := parseISOUTC(strings.TrimSpace(stoppedRaw))
			if !ok || !stoppedAt.Before(cutoff) {
				continue
			}
		}
		idsByMode[mode] = append(idsByMode[mode], id)
	}
	_ = rows.Close()
	totalRemoved := 0
	for _, mode := range []string{string(core.ModeLive), string(core.ModeSimulation)} {
		ids := idsByMode[mode]
		if len(ids) == 0 {
			continue
		}
		res, clearErr := s.clearStoppedNodesInMode(ctx, mode, ids, actor)
		if clearErr == nil {
			totalRemoved += res.Removed
		}
	}
	return totalRemoved
}

type scanCandidate struct {
	id, name, ep, status, created string
	revision                      int64
}

// 先记下本地节点，再请求上游。扫描期间清掉的卡不能靠旧清单重新登记。
func (s *Service) scanCandidates(ctx context.Context, accountID, mode string) ([]scanCandidate, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id, name, TRIM(colab_endpoint),status,created_at,colab_presence_revision FROM pool_nodes
		WHERE account_id = ? AND source_type = 'colab' AND mode = ?
		AND (status IN ('running','warm','orphan') OR (status='stopped' AND verified_stopped=0))
		AND TRIM(COALESCE(colab_endpoint, '')) <> ''`, accountID, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var nodes []scanCandidate
	for rows.Next() {
		var c scanCandidate
		if err := rows.Scan(&c.id, &c.name, &c.ep, &c.status, &c.created, &c.revision); err != nil {
			return nil, err
		}
		nodes = append(nodes, c)
	}
	return nodes, rows.Err()
}

// 未核实停机的卡也需要复查。真实驱动按账号校验身份及清单完整性，不能只凭一次列表缺失清理。
func (s *Service) markVanishedCloudNodes(ctx context.Context, accountID, mode string, nodes []scanCandidate, remotes map[string]bool, actor string) error {
	cutoff := s.nowUTC().Add(-vanishedGracePeriod)
	var second map[string]bool
	var firstErr error
	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	for _, c := range nodes {
		if ctx.Err() != nil {
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			break
		}
		created, valid := parseISOUTC(c.created)
		if remotes[c.ep] || (c.status != "stopped" && (!valid || !created.Before(cutoff))) {
			continue
		}
		if checker, ok := s.operator.(runtimeAbsenceChecker); ok && mode == string(core.ModeLive) {
			gone, err := checker.ConfirmRuntimeAbsent(ctx, accountID, c.ep)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if !gone {
				continue
			}
		} else {
			if second == nil {
				again, err := s.operator.ScanRemoteAssignments(ctx, accountID)
				if err != nil {
					return err
				}
				second = endpointSet(again)
			}
			if second[c.ep] {
				continue
			}
		}
		changed := false
		err := db.RunWithRetry(ctx, 3, func() error {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			if err := lockSettlementAccount(ctx, tx, s.store.Dialect, accountID); err != nil {
				return err
			}
			var gpuType string
			var cuPerHour float64
			execErr := tx.QueryRowContext(ctx, `UPDATE pool_nodes
				SET status = 'stopped',
				    stopped_at = COALESCE(NULLIF(stopped_at, ''), ?),
				    verified_stopped = 1, keep_alive_enabled = 0, lock_holder = NULL, locked_at = NULL,
				    gpu_revision=gpu_revision+1,gpu_sample_revision=gpu_revision+1,
 vram_used_gb = 0.0, gpu_util_percent = 0.0, vram_used_observed = FALSE, gpu_util_observed = FALSE,
				    proxy_token_encrypted = '', jupyter_kernel_id = NULL,
				    gpu_temperature_c = NULL, heartbeat_failed_at = NULL, last_keep_alive_error = NULL,
				    updated_at = ?
				WHERE id=? AND account_id=? AND mode=? AND source_type='colab' AND TRIM(colab_endpoint)=?
				AND status=? AND created_at=? AND colab_presence_revision=? AND verified_stopped=0
				RETURNING gpu_type, cu_per_hour`,
				nowISO, nowISO, c.id, accountID, mode, c.ep, c.status, c.created, c.revision).Scan(&gpuType, &cuPerHour)
			if errors.Is(execErr, sql.ErrNoRows) {
				return nil
			}
			if execErr != nil {
				return execErr
			}
			if c.status != "stopped" {
				if _, err := settleCloudNodeStopInTx(
					ctx, tx, s.store.Dialect, c.id, accountID, "", c.name, gpuType, mode, cuPerHour,
					c.created, "云端运行时已被谷歌回收", now,
				); err != nil {
					return err
				}
			}
			if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, c.id, "云端运行时已被谷歌回收", nowISO); err != nil {
				return err
			}
			if mode == string(core.ModeLive) {
				if err := RecalculateAccountBurnRateInTx(ctx, tx, accountID, mode, nowISO); err != nil {
					return err
				}
			}
			if err := ResolveWinnerNoticesForEndpoint(ctx, tx, mode, accountID, c.ep, "扫描二次确认该端点已不在云端，自动关闭提示", now); err != nil {
				return err
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_vanished", c.id, "ok",
				fmt.Sprintf("节点「%s」在谷歌侧已不存在（两次扫描确认），已标记停止", c.name), nil, nowISO); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			changed = true
			return nil
		})
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if changed {
			s.invalidateNodeTunnel(c.id)
			s.InvalidateRemoteNode(c.id)
		}
	}
	return firstErr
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
