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

type ReconcileNodeResult struct {
	Removed bool   `json:"removed" doc:"已清理本地记录"`
	Online  bool   `json:"online" doc:"云端仍列有该实例"`
	Message string `json:"message" doc:"本次核对结果"`
}

// 只有能核实账号归属和云端实例消失的驱动才能执行清理。不能以心跳失败推断停机。
type runtimeAbsenceChecker interface {
	ConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error)
}

// ReconcileNode 核对单张云卡真实状态（不发送云端停卡指令）。
// 实机模式下确认活跃/待复核云卡已消失时，按 72 小时护账窗转为已确认停机（写入不可变 stopped_at、清理凭据与锁并补做停机结算），
// 绝不直接物理删行击穿 72 小时保护窗；仅对本就已是已确认停机留痕或演练模式停机卡执行物理删除。
func (s *Service) ReconcileNode(ctx context.Context, id, actor string) (ReconcileNodeResult, error) {
	mode := string(s.effectiveMode(ctx))
	var source, account, endpoint, state, created string
	var revision int64
	var verified, accountExists bool
	err := s.store.Reader().QueryRowContext(ctx, `SELECT n.source_type, COALESCE(n.account_id,''), TRIM(COALESCE(n.colab_endpoint,'')),
		n.status, n.created_at, n.colab_presence_revision, n.verified_stopped, (a.id IS NOT NULL)
		FROM pool_nodes n LEFT JOIN accounts a ON a.id = n.account_id WHERE n.id=? AND n.mode=?`, id, mode).
		Scan(&source, &account, &endpoint, &state, &created, &revision, &verified, &accountExists)
	if errors.Is(err, sql.ErrNoRows) {
		return ReconcileNodeResult{}, ErrNodeNotFound
	}
	if err != nil {
		return ReconcileNodeResult{}, err
	}
	if source != "colab" {
		return ReconcileNodeResult{}, fmt.Errorf("%w：仅支持云端显卡", ErrNodeStateConflict)
	}
	alreadyConfirmedStopped := state == "stopped" && verified
	absent := alreadyConfirmedStopped
	var checkStarted time.Time
	if mode == string(core.ModeSimulation) {
		absent = state == "stopped"
	} else if !absent {
		if strings.TrimSpace(account) == "" || !accountExists {
			return ReconcileNodeResult{}, fmt.Errorf("%w：所属账号已不存在，无法联动云端核对；请确认云端实例状态后使用「移除本地记录」清理", ErrNodeStateConflict)
		}
		checker, ok := s.operator.(runtimeAbsenceChecker)
		if !ok || endpoint == "" {
			return ReconcileNodeResult{}, fmt.Errorf("%w：无法核实账号或实例，记录已保留，请先同步账号", ErrNodeStateConflict)
		}
		// 冻结云端核对发起前时刻，避免核对在途期间复用同端点产生的新未定位告警被本次滞后核对误关。
		checkStarted = s.nowUTC()
		checkCtx, cancel := context.WithTimeout(ctx, 90*time.Second)
		defer cancel()
		absent, err = checker.ConfirmRuntimeAbsent(checkCtx, account, endpoint)
		if err != nil {
			return ReconcileNodeResult{}, fmt.Errorf("%w：请检查账号授权和网络后重试，记录已保留", ErrStopNotVerified)
		}
	}
	if !absent {
		return ReconcileNodeResult{Online: true, Message: "实例仍在线，记录已保留。如需停止计费，请使用「释放显卡」。"}, nil
	}

	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	verifiedInt := 0
	if verified {
		verifiedInt = 1
	}
	retainFor72h := mode == string(core.ModeLive) && !alreadyConfirmedStopped
	var plan SettlementPlan
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		plan = SettlementPlan{}
		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		if mode == string(core.ModeLive) {
			if err := lockSettlementAccount(ctx, tx, s.store.Dialect, account); err != nil {
				return err
			}
		}
		if retainFor72h {
			// 等待官方清单时可能刚完成一次心跳、换绑或重新纳管，晚到的结论不能覆盖更新的在线证据。
			var name, gpuType, stoppedAtISO string
			var cuPerHour float64
			err = tx.QueryRowContext(ctx, `UPDATE pool_nodes
				SET status = 'stopped',
				    verified_stopped = 1,
				    stopped_at = COALESCE(NULLIF(stopped_at, ''), ?),
				    keep_alive_enabled = 0,
				    lock_holder = NULL,
				    locked_at = NULL,
				    proxy_token_encrypted = '',
				    jupyter_kernel_id = NULL,
				    gpu_revision=gpu_revision+1,gpu_sample_revision=gpu_revision+1,
 vram_used_gb = 0.0,
				    gpu_util_percent = 0.0,
				    vram_used_observed = FALSE,
				    gpu_util_observed = FALSE,
				    gpu_temperature_c = NULL,
				    heartbeat_failed_at = NULL,
				    last_keep_alive_error = NULL,
				    updated_at = ?
				WHERE id=? AND mode=? AND source_type='colab'
				  AND COALESCE(account_id,'')=? AND TRIM(COALESCE(colab_endpoint,''))=?
				  AND status=? AND verified_stopped=? AND created_at=? AND colab_presence_revision=?
				RETURNING name, gpu_type, cu_per_hour, COALESCE(NULLIF(stopped_at, ''), updated_at)`,
				nowISO, nowISO, id, mode, account, endpoint, state, verifiedInt, created, revision).Scan(&name, &gpuType, &cuPerHour, &stoppedAtISO)
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w：核对期间显卡状态已变化，请刷新后重试", ErrNodeStateConflict)
			}
			if err != nil {
				return err
			}
			if state != "stopped" && account != "" {
				plan, err = settleCloudNodeStopInTx(
					ctx, tx, s.store.Dialect, id, account, "", name, gpuType, mode, cuPerHour,
					created, "单卡核对确认云端实例已消失", now,
				)
				if err != nil {
					return err
				}
			}
			cascaded, err := CascadeStopNodeDeploymentsInTx(ctx, tx, id, "单卡核对确认云端实例已消失", nowISO)
			if err != nil {
				return err
			}
			if account != "" {
				if err := RecalculateAccountBurnRateInTx(ctx, tx, account, mode, nowISO); err != nil {
					return err
				}
				if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, account); err != nil {
					return err
				}
			}
			noticeCutoff := checkStarted
			if noticeCutoff.IsZero() {
				noticeCutoff = now
			}
			if err := ResolveWinnerNoticesForEndpoint(ctx, tx, mode, account, endpoint, "单卡核对确认该端点已停机，自动关闭提示", noticeCutoff); err != nil {
				return err
			}
			if strings.TrimSpace(stoppedAtISO) == "" {
				stoppedAtISO = nowISO
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_reconciled", id, "ok",
				fmt.Sprintf("核对确认云端节点「%s」已消失，已转入 72 小时停机护账窗（补记 %.4f CU，级联下线部署 %d 个）",
					name, plan.SettledCU, cascaded),
				map[string]any{
					"previous_status":      state,
					"settled_cu":           plan.SettledCU,
					"already_synced_cu":    plan.AlreadySyncedCU,
					"dedup_skipped":        plan.DedupSkipped,
					"cascaded_deployments": cascaded,
					"account_id":           account,
					"colab_endpoint":       endpoint,
					"mode":                 mode,
					"stopped_at":           stoppedAtISO,
					"verified_stopped":     true,
				}, nowISO); err != nil {
				return err
			}
			return tx.Commit()
		}

		// 演练模式停机卡或已处于 72 小时已确认停机态的记录：直接物理清理，同时保留完整只读对账归因快照。
		var name, delStoppedAt, delGPUType, delCreatedAt, delRuntimeStartedAt string
		var delCUPerHour float64
		var delZeroCUT4 bool
		err = tx.QueryRowContext(ctx, `DELETE FROM pool_nodes WHERE id=? AND mode=? AND source_type='colab'
			AND COALESCE(account_id,'')=? AND TRIM(COALESCE(colab_endpoint,''))=?
			AND status=? AND verified_stopped=? AND created_at=? AND colab_presence_revision=?
			RETURNING name, COALESCE(NULLIF(stopped_at, ''), updated_at), COALESCE(gpu_type, ''), cu_per_hour, COALESCE(zero_cu_t4, 0) != 0, COALESCE(created_at, ''), COALESCE(runtime_started_at, '')`,
			id, mode, account, endpoint, state, verifiedInt, created, revision).Scan(
			&name, &delStoppedAt, &delGPUType, &delCUPerHour, &delZeroCUT4, &delCreatedAt, &delRuntimeStartedAt,
		)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w：核对期间显卡状态已变化，请刷新后重试", ErrNodeStateConflict)
		}
		if err != nil {
			return err
		}
		delMeta := buildDeletedCloudNodeAuditMeta(mode, account, endpoint, delStoppedAt, verified, delGPUType, delCUPerHour, delZeroCUT4, delCreatedAt, delRuntimeStartedAt)
		if err := recordNodeRemovalWithMetaInTx(ctx, tx, actor, id, name, source, delMeta, nowISO); err != nil {
			return err
		}
		// 历史已确认停机留痕或演练停机卡物理清理未访问云端，绝不在此调用 ResolveWinnerNoticesForEndpoint，
		// 避免用未核对云端的当前时刻误关 72 小时内同端点复用产生的新未定位胜卡告警。
		if mode == string(core.ModeLive) && account != "" {
			if err := RecalculateAccountBurnRateInTx(ctx, tx, account, mode, nowISO); err != nil {
				return err
			}
			if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, account); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return ReconcileNodeResult{}, err
	}
	s.invalidateNodeTunnel(id)
	s.InvalidateRemoteNodeLocal(id)
	s.publishPoolEvent(ctx, map[string]any{"node_id": id, "status": "stopped", "removed": !retainFor72h, "retained_72h": retainFor72h})
	if retainFor72h {
		msg := "已核实实例不在线，已转入 72 小时停机护账留痕（未发送云端停卡请求）"
		if plan.SettledCU > 0 {
			msg += fmt.Sprintf("，本地账本按估算补记 %.4f CU", plan.SettledCU)
		}
		return ReconcileNodeResult{Removed: true, Message: msg}, nil
	}
	return ReconcileNodeResult{Removed: true, Message: "已核实实例不在线，已清理本地记录。未发送停卡请求，未补扣计算点。"}, nil
}
