package pool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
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
		var before *time.Time
		if mode == string(core.ModeLive) {
			c := cutoff
			before = &c
		}
		res, clearErr := s.clearStoppedNodesInModeBefore(ctx, mode, ids, actor, before)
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

type vanishedScanSnapshot struct {
	remotes    []RemoteAssignment
	info       *colab.CCUInfo
	scanErr    error
	observedAt time.Time
}

// vanishedScanOutcome 封装离线二次复核的结构化结果：
// 除复核错误外，显式回传二次核验是否反证发现首轮清单缺失的在线端点，以及二次 ScanRemoteInventory 获取到的最新用量与清单快照，
// 供上层游离扫描阻断以陈旧首轮快照覆写库存观测或误关仍在云端计费的未定位胜卡告警。
type vanishedScanOutcome struct {
	err                error
	discoveredOnline   bool
	secondRemotes      []RemoteAssignment
	secondInfo         *colab.CCUInfo
	hasSecondInventory bool
}

// 未核实停机的卡也需要复查。真实驱动按账号校验身份及清单完整性，不能只凭一次列表缺失清理。
func (s *Service) markVanishedCloudNodes(ctx context.Context, accountID, mode string, nodes []scanCandidate, remotes map[string]bool, actor string) error {
	return s.markVanishedCloudNodesForScan(ctx, accountID, mode, nodes, remotes, nil, actor, nil).err
}

// markVanishedCloudNodesForScan 执行离线二次复核与标停；若传入 curRevision 且本事务自身将
// sync_applied_revision 从 *curRevision 原子推进，则同步刷新 *curRevision 以便同轮扫描后续的
// 库存观测与新卡纳管继续生效，同时阻断外部并发慢扫描重建节点。
func (s *Service) markVanishedCloudNodesForScan(ctx context.Context, accountID, mode string, nodes []scanCandidate, remotes map[string]bool, first *vanishedScanSnapshot, actor string, curRevision *int64) vanishedScanOutcome {
	var outcome vanishedScanOutcome
	cutoff := s.nowUTC().Add(-vanishedGracePeriod)
	pending := make([]scanCandidate, 0, len(nodes))
	pendingEndpoints := make(map[string]bool)
	for _, c := range nodes {
		created, valid := parseISOUTC(c.created)
		if remotes[c.ep] || (c.status != "stopped" && (!valid || !created.Before(cutoff))) {
			continue
		}
		pending = append(pending, c)
		pendingEndpoints[c.ep] = true
	}
	if len(pending) == 0 {
		return outcome
	}
	// 在发起任何云端离线复核外联之前冻结告警核销截止时刻，避免外联耗时期间同端点复用产生的新未定位告警被误关。
	noticeCutoff := s.nowUTC()
	if first != nil && !first.observedAt.IsZero() {
		noticeCutoff = first.observedAt
	}

	var batchActive map[string]bool
	var secondSeen map[string]bool
	var second map[string]bool

	markDiscoveredFromSet := func(eps map[string]bool) {
		for ep := range eps {
			if !remotes[ep] {
				outcome.discoveredOnline = true
				return
			}
		}
	}

	// 实机模式下当同账号存在多张候选离线卡且首轮有完整官方用量背书时，
	// 复用现有 inventoryScanner 执行固定 1 次二次完整清单复核，消除逐卡线性放大外部子进程与谷歌请求。
	if mode == string(core.ModeLive) && len(pendingEndpoints) >= 2 {
		if scanner, ok := s.operator.(inventoryScanner); ok && first != nil && first.scanErr == nil && isCompleteRemoteInventory(first.remotes, remotes, first.info) {
			secondRemotes, secondInfo, secondErr := scanner.ScanRemoteInventory(ctx, accountID)
			secondSet := endpointSet(secondRemotes)
			if len(secondSet) > 0 {
				markDiscoveredFromSet(secondSet)
			}
			if secondErr != nil {
				// 明确的身份失配、外层上下文取消，或二次扫描虽伴错但已返回官方用量并揭露未定位计费时，必须直接报错拒停。
				if errors.Is(secondErr, colab.ErrCLIIdentityMismatch) || ctx.Err() != nil {
					outcome.err = secondErr
					return outcome
				}
				if secondInfo != nil && !secondInfo.BalanceUnavailable {
					outcome.hasSecondInventory = true
					outcome.secondRemotes = secondRemotes
					outcome.secondInfo = secondInfo
					if !isCompleteRemoteInventory(secondRemotes, secondSet, secondInfo) {
						outcome.err = errors.New("二次复核官方用量与实例清单不一致，暂时无法确认离线")
						return outcome
					}
				}
				// 非阻塞锁忙（ErrCLIProfileBusy）或非权威瞬时读错/超时：若操作器支持阻塞式 ConfirmRuntimeAbsent，
				// 安全回退至下方按端点去重的阻塞式逐端点确认，恢复并发可靠性；否则直接报错拒停，不退化为裸列表扫描。
				if _, hasChecker := s.operator.(runtimeAbsenceChecker); !hasChecker {
					outcome.err = secondErr
					return outcome
				}
			} else if secondInfo != nil && !secondInfo.BalanceUnavailable {
				outcome.hasSecondInventory = true
				outcome.secondRemotes = secondRemotes
				outcome.secondInfo = secondInfo
				if !isCompleteRemoteInventory(secondRemotes, secondSet, secondInfo) {
					outcome.err = errors.New("二次复核官方用量与实例清单不一致，暂时无法确认离线")
					return outcome
				}
				if maps.Equal(remotes, secondSet) {
					batchActive = secondSet
				} else {
					secondSeen = secondSet
				}
			}
		}
	}

	absentChecked := make(map[string]bool, len(pendingEndpoints))
	absentResult := make(map[string]bool, len(pendingEndpoints))
	for _, c := range pending {
		if ctx.Err() != nil {
			if outcome.err == nil {
				outcome.err = ctx.Err()
			}
			break
		}
		if batchActive != nil {
			if batchActive[c.ep] {
				if !remotes[c.ep] {
					outcome.discoveredOnline = true
				}
				continue
			}
		} else if secondSeen != nil && secondSeen[c.ep] {
			outcome.discoveredOnline = true
			continue
		} else if checker, ok := s.operator.(runtimeAbsenceChecker); ok && mode == string(core.ModeLive) {
			if !absentChecked[c.ep] {
				gone, err := checker.ConfirmRuntimeAbsent(ctx, accountID, c.ep)
				if err != nil {
					if outcome.err == nil {
						outcome.err = err
					}
					absentChecked[c.ep] = true
					absentResult[c.ep] = false
					continue
				}
				if !gone {
					outcome.discoveredOnline = true
				}
				absentChecked[c.ep] = true
				absentResult[c.ep] = gone
			}
			if !absentResult[c.ep] {
				continue
			}
		} else {
			if second == nil {
				again, err := s.operator.ScanRemoteAssignments(ctx, accountID)
				if err != nil {
					outcome.err = err
					return outcome
				}
				second = endpointSet(again)
				markDiscoveredFromSet(second)
			}
			if second[c.ep] {
				outcome.discoveredOnline = true
				continue
			}
		}
		now := s.nowUTC()
		nowISO := now.Format("2006-01-02T15:04:05Z")
		changed := false
		var prevRev, nextRev int64
		var revAdvanced bool
		err := db.RunWithRetry(ctx, 3, func() error {
			prevRev, nextRev, revAdvanced = 0, 0, false
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
				return err
			}
			if err := lockSettlementAccount(ctx, tx, s.store.Dialect, accountID); err != nil {
				return err
			}
			var gpuType, stoppedAtISO string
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
				RETURNING gpu_type, cu_per_hour, COALESCE(NULLIF(stopped_at, ''), updated_at)`,
				nowISO, nowISO, c.id, accountID, mode, c.ep, c.status, c.created, c.revision).Scan(&gpuType, &cuPerHour, &stoppedAtISO)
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
				var revErr error
				prevRev, nextRev, revErr = advanceAccountSyncRevisionInTx(ctx, tx, accountID)
				if revErr != nil {
					return revErr
				}
				revAdvanced = nextRev > 0
			}
			if err := ResolveWinnerNoticesForEndpoint(ctx, tx, mode, accountID, c.ep, "扫描二次确认该端点已不在云端，自动关闭提示", noticeCutoff); err != nil {
				return err
			}
			if strings.TrimSpace(stoppedAtISO) == "" {
				stoppedAtISO = nowISO
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_vanished", c.id, "ok",
				fmt.Sprintf("节点「%s」在谷歌侧已不存在（两次扫描确认），已标记停止", c.name),
				map[string]any{
					"account_id":       accountID,
					"colab_endpoint":   c.ep,
					"mode":             mode,
					"stopped_at":       stoppedAtISO,
					"verified_stopped": true,
				}, nowISO); err != nil {
				return err
			}
			if err := tx.Commit(); err != nil {
				return err
			}
			changed = true
			return nil
		})
		if err != nil {
			if outcome.err == nil {
				outcome.err = err
			}
			continue
		}
		if changed {
			if revAdvanced && curRevision != nil && prevRev == *curRevision {
				*curRevision = nextRev
			}
			s.invalidateNodeTunnel(c.id)
			s.InvalidateRemoteNode(c.id)
		}
	}
	return outcome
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
