// 包 accounts 对齐供应商余额，分别记录可估算的节点用量和原因未知的账号余额调整。
package accounts

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// Provider postings may be batched. Allow two default 15-minute sync cycles
// when checking plausibility; this tolerance is never charged as runtime.
const (
	balancePostingGrace         = 30 * time.Minute
	stoppedNodeSettlementWindow = 72 * time.Hour
)

// hasPoolStoppedAtCol 在当前事务内以标准 SAVEPOINT 安全探测 pool_nodes 是否已包含 0031 迁移新增的 stopped_at 列，
// 从而在未迁移旧库与已迁移新库（SQLite / PostgreSQL）上均保持零报错兼容。
func hasPoolStoppedAtCol(ctx context.Context, tx *sql.Tx) bool {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT check_pool_stopped_at`); err != nil {
		return false
	}
	var dummy string
	err := tx.QueryRowContext(ctx, `SELECT COALESCE(NULLIF(stopped_at,''), updated_at) FROM pool_nodes LIMIT 1`).Scan(&dummy)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		_, _ = tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT check_pool_stopped_at`)
		_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT check_pool_stopped_at`)
		return false
	}
	_, _ = tx.ExecContext(ctx, `RELEASE SAVEPOINT check_pool_stopped_at`)
	return true
}

func poolNodeStopTimeColumnExpr(ctx context.Context, tx *sql.Tx) string {
	if hasPoolStoppedAtCol(ctx, tx) {
		return "COALESCE(NULLIF(stopped_at,''), updated_at)"
	}
	return "updated_at"
}

// fallbackDelayedBillingRate 返回已停机节点 72 小时延迟出账核验的参考费率：
// 统一从包 A 权威规格注册表（colab.LookupGPUSpec）读取 GPU 与 TPU 参考费率，无卡会话返回 0。
func fallbackDelayedBillingRate(gpuType string) float64 {
	if colab.IsCPUAccelerator(gpuType) {
		return 0
	}
	if spec, ok := colab.LookupGPUSpec(gpuType); ok && spec.CUPerHour > 0 {
		return spec.CUPerHour
	}
	if specRate := colab.GetGPUSpec(gpuType).CUPerHour; specRate > 0 {
		return specRate
	}
	return 0
}

// canonicalLedgerGPUType 统一将账本流水的显卡型号收口为包 A 权威规范档位名（如 T4-16GB、L4-24GB、V5E1）。
func canonicalLedgerGPUType(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "Colab-Cloud"
	}
	if spec, ok := colab.LookupGPUSpec(clean); ok && spec.Label != "" {
		return spec.Label
	}
	if norm := colab.CanonicalGPUTier(clean); norm != "" {
		return norm
	}
	return clean
}

type stoppedBillingCandidate struct {
	id         string
	gpuType    string
	rate       float64
	createdAt  string
	stoppedAt  string
	maxAllowed float64
}

type rawStoppedBillingRow struct {
	id               string
	gpuType          string
	cuPerHour        float64
	zeroCUT4         bool
	createdAt        string
	runtimeStartedAt string
	stoppedAt        string
}

type deletedStoppedNodeAuditMeta struct {
	AccountID        string  `json:"account_id"`
	ColabEndpoint    string  `json:"colab_endpoint"`
	Mode             string  `json:"mode"`
	StoppedAt        string  `json:"stopped_at"`
	VerifiedStopped  bool    `json:"verified_stopped"`
	GPUType          string  `json:"gpu_type"`
	CUPerHour        float64 `json:"cu_per_hour"`
	ZeroCUT4         bool    `json:"zero_cu_t4"`
	CreatedAt        string  `json:"created_at"`
	RuntimeStartedAt string  `json:"runtime_started_at"`
}

func escapeBillingLikePattern(raw string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(raw)
}

var (
	// deletedStoppedAuditPageSize 与 deletedStoppedAuditMaxPages 控制 72 小时删卡归因审计稳定分页步长与保护上限，
	// 避免单次 LIMIT 1000 被同账号较新的窗外历史批清回执挤掉仍在对账窗内的有效删卡快照（#38）。
	deletedStoppedAuditPageSize = 500
	deletedStoppedAuditMaxPages = 200
)

// loadStoppedBillingRowsTx 双源读取同账号已确认停机（verified_stopped=1）的延迟实扣归因候选：
// 1）仍在 pool_nodes 表中的已确认停机云端记录；
// 2）已在对账窗口内被用户单删或批量清理、但保留在 audit_logs（pool.node_deleted）中的只读归因快照。
// 采用基于 (created_at DESC, id DESC) 的稳定分页流式读取，并按真实 stopped_at 提前过滤窗外历史清理回执；
// 若触及分页安全上限仍有剩余记录，返回 truncated=true，供调用方明确降级为未知归因，绝不在不完整集合上误判唯一候选。
func loadStoppedBillingRowsTx(ctx context.Context, tx *sql.Tx, accountID string, auditWindowStart time.Time) ([]rawStoppedBillingRow, bool, error) {
	stopExpr := poolNodeStopTimeColumnExpr(ctx, tx)
	rows, err := tx.QueryContext(ctx, `SELECT id,gpu_type,cu_per_hour,COALESCE(zero_cu_t4,0)<>0,created_at,COALESCE(runtime_started_at,''),`+stopExpr+`
 FROM pool_nodes WHERE account_id=? AND source_type='colab' AND mode='live' AND status='stopped' AND verified_stopped=1`, accountID)
	if err != nil {
		return nil, false, err
	}
	var list []rawStoppedBillingRow
	seenIDs := make(map[string]bool)
	for rows.Next() {
		var r rawStoppedBillingRow
		if scanErr := rows.Scan(&r.id, &r.gpuType, &r.cuPerHour, &r.zeroCUT4, &r.createdAt, &r.runtimeStartedAt, &r.stoppedAt); scanErr != nil {
			_ = rows.Close()
			return nil, false, scanErr
		}
		list = append(list, r)
		seenIDs[r.id] = true
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, false, err
	}
	_ = rows.Close()

	// 兜底稳定分页读取持久化删除归因快照（提前 1 天下界兼容旧时区文本，流式按真实 stopped_at 过滤窗外旧清理回执）。
	pageSize := deletedStoppedAuditPageSize
	if pageSize <= 0 {
		pageSize = 500
	}
	maxPages := deletedStoppedAuditMaxPages
	if maxPages <= 0 {
		maxPages = 200
	}
	likePattern := `%"account_id":"` + escapeBillingLikePattern(accountID) + `"%`
	hasWindowFloor := !auditWindowStart.IsZero()
	auditSince := ""
	if hasWindowFloor {
		auditSince = auditWindowStart.UTC().Add(-24 * time.Hour).Format("2006-01-02")
	}

	var cursorCreated, cursorID string
	for page := 0; page < maxPages; page++ {
		var query string
		var args []any
		if hasWindowFloor {
			if page == 0 {
				query = `SELECT id, created_at, resource, COALESCE(metadata_json, '') FROM audit_logs
					WHERE action = 'pool.node_deleted'
					  AND created_at >= ?
					  AND metadata_json LIKE ? ESCAPE '\'
					ORDER BY created_at DESC, id DESC LIMIT ?`
				args = []any{auditSince, likePattern, pageSize + 1}
			} else {
				query = `SELECT id, created_at, resource, COALESCE(metadata_json, '') FROM audit_logs
					WHERE action = 'pool.node_deleted'
					  AND created_at >= ?
					  AND metadata_json LIKE ? ESCAPE '\'
					  AND (created_at < ? OR (created_at = ? AND id < ?))
					ORDER BY created_at DESC, id DESC LIMIT ?`
				args = []any{auditSince, likePattern, cursorCreated, cursorCreated, cursorID, pageSize + 1}
			}
		} else {
			if page == 0 {
				query = `SELECT id, created_at, resource, COALESCE(metadata_json, '') FROM audit_logs
					WHERE action = 'pool.node_deleted'
					  AND metadata_json LIKE ? ESCAPE '\'
					ORDER BY created_at DESC, id DESC LIMIT ?`
				args = []any{likePattern, pageSize + 1}
			} else {
				query = `SELECT id, created_at, resource, COALESCE(metadata_json, '') FROM audit_logs
					WHERE action = 'pool.node_deleted'
					  AND metadata_json LIKE ? ESCAPE '\'
					  AND (created_at < ? OR (created_at = ? AND id < ?))
					ORDER BY created_at DESC, id DESC LIMIT ?`
				args = []any{likePattern, cursorCreated, cursorCreated, cursorID, pageSize + 1}
			}
		}

		auditRows, qErr := tx.QueryContext(ctx, query, args...)
		if qErr != nil {
			return nil, false, qErr
		}
		fetched := 0
		hasMore := false
		for auditRows.Next() {
			var auditID, auditCreated, nodeID, rawMeta string
			if scanErr := auditRows.Scan(&auditID, &auditCreated, &nodeID, &rawMeta); scanErr != nil {
				_ = auditRows.Close()
				return nil, false, scanErr
			}
			fetched++
			if fetched > pageSize {
				hasMore = true
				continue
			}
			cursorCreated = auditCreated
			cursorID = auditID

			nodeID = strings.TrimSpace(nodeID)
			if nodeID == "" || seenIDs[nodeID] {
				continue
			}
			var meta deletedStoppedNodeAuditMeta
			if json.Unmarshal([]byte(rawMeta), &meta) != nil {
				continue
			}
			if !meta.VerifiedStopped || strings.TrimSpace(meta.Mode) != "live" || strings.TrimSpace(meta.AccountID) != accountID {
				continue
			}
			stoppedAt := strings.TrimSpace(meta.StoppedAt)
			createdAt := strings.TrimSpace(meta.CreatedAt)
			rtStart := strings.TrimSpace(meta.RuntimeStartedAt)
			if createdAt == "" {
				createdAt = rtStart
			}
			if stoppedAt == "" || createdAt == "" {
				continue
			}
			if hasWindowFloor {
				stopTime, ok := parseISOUTC(stoppedAt)
				if !ok || stopTime.Before(auditWindowStart) {
					continue
				}
			}
			seenIDs[nodeID] = true
			list = append(list, rawStoppedBillingRow{
				id:               nodeID,
				gpuType:          strings.TrimSpace(meta.GPUType),
				cuPerHour:        meta.CUPerHour,
				zeroCUT4:         meta.ZeroCUT4,
				createdAt:        createdAt,
				runtimeStartedAt: rtStart,
				stoppedAt:        stoppedAt,
			})
		}
		if rowsErr := auditRows.Err(); rowsErr != nil {
			_ = auditRows.Close()
			return nil, false, rowsErr
		}
		_ = auditRows.Close()
		if !hasMore {
			return list, false, nil
		}
	}
	return list, true, nil
}

// 同时兼容旧版同步审计的余额字段；缺失或未公开的余额不能当成 0。
type officialBalanceSnapshot struct {
	Amount      *float64 `json:"current_balance"`
	Unavailable bool     `json:"balance_unavailable,omitempty"`
	// nil 是没有边界证据的旧观测；空数组表示采样时确认该秒尚无停机估算。
	ObservedStopIDs []string `json:"observed_stop_ids"`
	// ManualBatchDeltaCU 是本次官方观测之后手工入批、删批造成的本地余额净变动。下次同步计算官方变化时剔除，
	// 同步写入新观测时清零。到期与停机估算扣减仍留在本地余额里，与官方余额同向变化。
	ManualBatchDeltaCU float64 `json:"manual_batch_delta_cu,omitempty"`
	// ManualBatchIDs 是本周期手工追加的批次。它们到期清零时由 cu.Batches.ReleaseManualExpiry
	// 从 ManualBatchDeltaCU 抵减到期额，避免到期与手工入批重复扣减本地余额起点。同步写入新观测时清空。
	ManualBatchIDs []string `json:"manual_batch_ids,omitempty"`
	// ManualBatchAmounts 记录本周期仍在追踪的手工追加批各自追加时的原始授信额（向下兼容仅含 ManualBatchIDs 的旧快照），
	// 用于在同周期叠加删除存量官方批时仍按手工追加总额准确计算未印证撤回额度，防止正负抵消导致撤回不足。
	ManualBatchAmounts map[string]float64 `json:"manual_batch_amounts,omitempty"`
	// PendingMicroDropCU 累计单次 <= 0.005 CU 的高频微小余额降幅，累计超过 0.005 CU 后自动合并记账并归零，彻底消除微额漏账。
	PendingMicroDropCU float64 `json:"pending_micro_drop_cu,omitempty"`
}

// addManualBatchDeltaTx 把手工批次操作造成的本地余额变动累加到当前官方观测快照。没有快照时无需记录。
// addedBatchID 非空时登记为本周期手工批次，供其到期或未获官方印证时优先扣回；deletedBatchID 非空时从追踪名单移除。
func addManualBatchDeltaTx(ctx context.Context, tx *sql.Tx, accountID string, delta float64, addedBatchID string) error {
	return updateManualBatchSnapshotTx(ctx, tx, accountID, delta, addedBatchID, "")
}

func updateManualBatchSnapshotTx(ctx context.Context, tx *sql.Tx, accountID string, delta float64, addedBatchID, deletedBatchID string) error {
	if round4(delta) == 0 && addedBatchID == "" && deletedBatchID == "" {
		return nil
	}
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT last_cu_official_snapshot FROM accounts WHERE id = ?`, accountID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	var snap officialBalanceSnapshot
	if !raw.Valid || strings.TrimSpace(raw.String) == "" {
		if addedBatchID == "" {
			return nil
		}
	} else if json.Unmarshal([]byte(raw.String), &snap) != nil {
		return nil
	}
	snap.ManualBatchDeltaCU = round4(snap.ManualBatchDeltaCU + delta)
	if addedBatchID != "" {
		if snap.ManualBatchAmounts == nil {
			snap.ManualBatchAmounts = make(map[string]float64)
		}
		// 若旧版快照已有 manual_batch_ids 但缺失对应的 manual_batch_amounts 条目，先按库内 granted_cu 回填，
		// 避免追加新批后旧批金额映射缺失导致对账撤回漏计。
		for _, prevID := range snap.ManualBatchIDs {
			if prevID == "" || prevID == addedBatchID {
				continue
			}
			if _, exists := snap.ManualBatchAmounts[prevID]; exists {
				continue
			}
			var prevGranted float64
			if qErr := tx.QueryRowContext(ctx, `SELECT granted_cu FROM cu_batches WHERE id = ? AND account_id = ?`, prevID, accountID).Scan(&prevGranted); qErr == nil && prevGranted > 0 && !math.IsNaN(prevGranted) && !math.IsInf(prevGranted, 0) {
				snap.ManualBatchAmounts[prevID] = round4(prevGranted)
			} else if qErr != nil && !errors.Is(qErr, sql.ErrNoRows) {
				return qErr
			}
		}
		if !slices.Contains(snap.ManualBatchIDs, addedBatchID) {
			snap.ManualBatchIDs = append(snap.ManualBatchIDs, addedBatchID)
		}
		if addedAmt := round4(delta); addedAmt > 0 {
			snap.ManualBatchAmounts[addedBatchID] = addedAmt
		}
		if len(snap.ManualBatchAmounts) == 0 {
			snap.ManualBatchAmounts = nil
		}
	}
	if deletedBatchID != "" {
		if len(snap.ManualBatchIDs) > 0 {
			snap.ManualBatchIDs = slices.DeleteFunc(snap.ManualBatchIDs, func(id string) bool {
				return id == deletedBatchID
			})
		}
		if len(snap.ManualBatchAmounts) > 0 {
			delete(snap.ManualBatchAmounts, deletedBatchID)
			if len(snap.ManualBatchAmounts) == 0 {
				snap.ManualBatchAmounts = nil
			}
		}
	}
	out, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE accounts SET last_cu_official_snapshot = ? WHERE id = ?`, string(out), accountID)
	return err
}

// manualBatchStateTx 读取上次官方观测之后累计的手工批次净变动、仍在追踪的手工批次编号列表、
// 本周期仍在追踪的手工追加总额，以及尚未达到 0.005 CU 记账阈值的待合并微抖累计额。
func manualBatchStateTx(ctx context.Context, tx *sql.Tx, accountID string) (float64, []string, float64, float64, error) {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT last_cu_official_snapshot FROM accounts WHERE id = ?`, accountID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil, 0, 0, nil
		}
		return 0, nil, 0, 0, err
	}
	var snap officialBalanceSnapshot
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &snap) != nil {
		return 0, nil, 0, 0, nil
	}
	netDelta := round4(snap.ManualBatchDeltaCU)
	trackedAdded := 0.0
	missing := make(map[string]bool)
	seen := make(map[string]bool)
	for _, bid := range snap.ManualBatchIDs {
		if bid == "" || seen[bid] {
			continue
		}
		seen[bid] = true
		if amt, ok := snap.ManualBatchAmounts[bid]; ok && amt >= 0 && !math.IsNaN(amt) && !math.IsInf(amt, 0) {
			trackedAdded = round4(trackedAdded + amt)
		} else {
			missing[bid] = true
		}
	}
	// 向下兼容缺失 manual_batch_amounts 映射的旧版快照（或新旧混用快照）：
	// 逐批从 cu_batches 精确恢复缺失手工批的当前授信额，严禁退回到无关的净变动值。
	if len(missing) > 0 {
		rows, err := tx.QueryContext(ctx, `SELECT id, granted_cu FROM cu_batches WHERE account_id = ?`, accountID)
		if err != nil {
			return 0, nil, 0, 0, err
		}
		defer rows.Close()
		for rows.Next() {
			var bid string
			var grant float64
			if err := rows.Scan(&bid, &grant); err != nil {
				return 0, nil, 0, 0, err
			}
			if missing[bid] && grant > 0 && !math.IsNaN(grant) && !math.IsInf(grant, 0) {
				trackedAdded = round4(trackedAdded + round4(grant))
			}
		}
		if err := rows.Err(); err != nil {
			return 0, nil, 0, 0, err
		}
	}
	pendingMicro := round4(math.Max(0, snap.PendingMicroDropCU))
	return netDelta, snap.ManualBatchIDs, trackedAdded, pendingMicro, nil
}

// manualBatchDeltaTx 读取上次官方观测之后累计的手工批次净变动。
func manualBatchDeltaTx(ctx context.Context, tx *sql.Tx, accountID string) (float64, error) {
	delta, _, _, _, err := manualBatchStateTx(ctx, tx, accountID)
	return delta, err
}

// reconcileLiveCUBalanceTx 同一事务内对齐批次余额、保存采样并记录超过微抖阈值的余额下降。
// 返回值只包括有节点用量依据的部分。
func reconcileLiveCUBalanceTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	liveBalance float64,
	officialRate float64,
	recordLedger bool,
	now time.Time,
) (float64, error) {
	return reconcileSampledCUBalanceTx(ctx, tx, accountID, liveBalance, officialRate, recordLedger, now, now, nil)
}

// 节点归属、批次和停机抵扣仍以本轮清单处理时间为准。只有官方实扣流水
// 归回对应的余额采样，避免清单稍晚返回时漏掉本轮刚确认停机或发现的卡。
// remoteEndpoints 非 nil 时，仅对端点在本轮官方清单内的活跃节点分摊实扣，避免未入清单的并发新卡被摊入旧快照。
func reconcileSampledCUBalanceTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	liveBalance float64,
	officialRate float64,
	recordLedger bool,
	now, receivedAt time.Time,
	remoteEndpoints map[string]bool,
) (float64, error) {
	return reconcileSampledCUBalanceWithGuardTx(ctx, tx, accountID, liveBalance, officialRate, recordLedger, now, receivedAt, remoteEndpoints, false)
}

// reconcileSampledCUBalanceWithGuardTx 在余额对账时支持传入活跃抢卡窗口延后纳管标记：
// 当本轮官方清单存在尚未写入 pool_nodes 的在途可计费云端新卡时，余额降幅统一保守记为未确认余额调整，绝不错摊给存量单卡。
func reconcileSampledCUBalanceWithGuardTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	liveBalance float64,
	officialRate float64,
	recordLedger bool,
	now, receivedAt time.Time,
	remoteEndpoints map[string]bool,
	hasDeferredBillableAdoption bool,
) (float64, error) {
	debitISO := formatISOUTC(receivedAt)
	target := round4(math.Max(0, liveBalance))
	nowISO := formatISOUTC(now)
	expiresISO := formatISOUTC(now.AddDate(0, 0, 90))
	loggedConsumed := 0.0
	newGrant := 0.0
	unwoundManualGrant := 0.0
	nextPendingMicroDrop := 0.0

	batches, err := cu.Load(ctx, tx, accountID, now)
	if err != nil {
		return 0, err
	}
	// 本轮才发现到期的手工批次先抵减手工净变动，再计算官方变化起点。
	if err := batches.ReleaseManualExpiry(ctx, tx); err != nil {
		return 0, err
	}
	observedStops, err := readObservedStopIDs(ctx, tx, accountID, nowISO)
	if err != nil {
		return 0, err
	}

	if len(batches) > 0 {
		curBal, _ := batches.Totals(0)
		diff := round4(target - curBal)
		var manual, trackedAdded, prevMicroDrop float64
		var manualIDList []string
		if recordLedger {
			manual, manualIDList, trackedAdded, prevMicroDrop, err = manualBatchStateTx(ctx, tx, accountID)
			if err != nil {
				return 0, err
			}
		}
		start := round4(curBal - manual)
		ledgerDiff := round4(target - start)
		// 先冲销估算。若原批次已被清走，仍应建立能承载回补余额的批次，
		// 但不能把同一笔回补再次累计到历史授信。
		var offset float64
		if recordLedger && ledgerDiff > 0 {
			offset, err = offsetUnbilledSettlementsTx(ctx, tx, accountID, ledgerDiff, nowISO)
			if err != nil {
				return 0, err
			}
			nextPendingMicroDrop = 0
		} else if recordLedger && start > 0 && -ledgerDiff > 0 {
			effectiveDrop := round4(-ledgerDiff + prevMicroDrop)
			if effectiveDrop > LiveBalanceSyncLedgerMinDelta {
				effectiveStart := round4(target + effectiveDrop)
				loggedConsumed, err = recordLiveBalanceDropWithGuardTx(ctx, tx, accountID, effectiveStart, target, officialRate, true, now, nowISO, debitISO, remoteEndpoints, hasDeferredBillableAdoption)
				if err != nil {
					return 0, err
				}
				nextPendingMicroDrop = 0
			} else {
				nextPendingMicroDrop = effectiveDrop
			}
		} else if recordLedger {
			nextPendingMicroDrop = prevMicroDrop
		}
		// 调整批次前先从仍在追踪名单内的手工批次扣回未获官方增额印证的部分，
		// 避免短效手工批接管官方有效期次日到期吞扣，也避免长效手工批反扣临期官方批或在回补估算时被重新灌满。
		// 即使同周期叠加删存量官方批导致净变动 manual 变小或为负，仍按本周期追踪的手工追加总额 trackedAdded 计提撤回。
		// 即使手工批在同步前已被停机估算扣至 0（DeductIDs 返回 0），仍须按 officialGain 封顶或彻底排除其回补。
		var excludeRestoreIDs map[string]bool
		var manualRestoreCap float64
		if recordLedger && trackedAdded > 0 && len(manualIDList) > 0 {
			officialGain := round4(math.Max(0, ledgerDiff-offset))
			if unwind := round4(math.Max(0, trackedAdded-officialGain)); unwind > 0 {
				manualIDs := make(map[string]bool, len(manualIDList))
				for _, bid := range manualIDList {
					if bid != "" {
						manualIDs[bid] = true
					}
				}
				deducted := batches.DeductIDs(unwind, manualIDs)
				if deducted > 0 {
					curBal, _ = batches.Totals(0)
					diff = round4(target - curBal)
				}
				// 同步缩减未印证手工批的 granted_cu 并记录实际缩减额以扣减账号 cu_total_granted，
				// 使 accounts.cu_total_granted 与 cu_batches.granted_cu 严格一致，避免后续删批双减或虚高。
				shrunk := batches.ShrinkGrantedIDs(unwind, manualIDs)
				unwoundManualGrant = shrunk
				excludeRestoreIDs = manualIDs
				if officialGain > 0 {
					manualRemNow := batches.RemainingByIDs(manualIDs)
					manualRestoreCap = round4(math.Max(0, officialGain-manualRemNow))
				}
			}
		}
		if diff > 0 {
			remDiff := diff
			if manualRestoreCap > 0 && len(excludeRestoreIDs) > 0 {
				appliedManual := batches.RestoreIDs(min(remDiff, manualRestoreCap), excludeRestoreIDs)
				remDiff = round4(remDiff - appliedManual)
			}
			if remDiff > 0 {
				if remToRestore := batches.RestoreExcluding(remDiff, excludeRestoreIDs); remToRestore > 0 {
					newGrant = min(remToRestore, round4(math.Max(0, remDiff-offset)))
					batchNote := "谷歌官方余额增额同步"
					if newGrant == 0 {
						batchNote = "谷歌官方余额回补同步"
					}
					if _, err := tx.ExecContext(
						ctx,
						`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
						 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
						"batch-"+uuid.NewString()[:10], accountID, remToRestore, remToRestore, nowISO, expiresISO, batchNote,
					); err != nil {
						return 0, err
					}
				}
			}
		} else if diff < 0 {
			batches.Deduct(-diff)
		}
		if err := batches.SaveChanges(ctx, tx); err != nil {
			return 0, err
		}
	} else {
		// 历史批次可能已被全部清理为空，也可能是尚未拆批的裸余额历史/迁移导入账号。
		// 无论官方余额是否降至 0，均先核对较原裸余额的下降额并按统一规则记入实扣或未确认调整流水。
		var oldBalance, oldTotalGranted float64
		if err := tx.QueryRowContext(
			ctx,
			`SELECT cu_balance, cu_total_granted FROM accounts WHERE id = ?`,
			accountID,
		).Scan(&oldBalance, &oldTotalGranted); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}
		oldBal := round4(math.Max(0, oldBalance))
		var manual, prevMicroDrop float64
		if recordLedger {
			manual, _, _, prevMicroDrop, err = manualBatchStateTx(ctx, tx, accountID)
			if err != nil {
				return 0, err
			}
		}
		start := round4(oldBal - manual)
		ledgerDiff := round4(target - start)
		if recordLedger && start > 0 && -ledgerDiff > 0 {
			effectiveDrop := round4(-ledgerDiff + prevMicroDrop)
			if effectiveDrop > LiveBalanceSyncLedgerMinDelta {
				effectiveStart := round4(target + effectiveDrop)
				loggedConsumed, err = recordLiveBalanceDropWithGuardTx(ctx, tx, accountID, effectiveStart, target, officialRate, false, now, nowISO, debitISO, remoteEndpoints, hasDeferredBillableAdoption)
				if err != nil {
					return 0, err
				}
				nextPendingMicroDrop = 0
			} else {
				nextPendingMicroDrop = effectiveDrop
			}
		} else if recordLedger && ledgerDiff == 0 {
			nextPendingMicroDrop = prevMicroDrop
		}
		// 先冲回未出账估算：官方余额为 0 或未高于本地裸余额时，估算同样可能尚未出账。
		var offset float64
		if recordLedger && ledgerDiff > 0 {
			offset, err = offsetUnbilledSettlementsTx(ctx, tx, accountID, ledgerDiff, nowISO)
			if err != nil {
				return 0, err
			}
			nextPendingMicroDrop = 0
		}
		if target > 0 {
			newGrant = round4(math.Max(0, target-oldBal-offset))
			batchNote := "谷歌官方首次同步余额"
			if oldTotalGranted > 0 && newGrant == 0 {
				batchNote = "谷歌官方余额回补同步"
			} else if oldTotalGranted > 0 {
				batchNote = "谷歌官方余额增额同步"
			}
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
				 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
				"batch-"+uuid.NewString()[:10], accountID, target, target, nowISO, expiresISO, batchNote,
			); err != nil {
				return 0, err
			}
		}
	}

	var curTotalGranted float64
	if err := tx.QueryRowContext(ctx, `SELECT cu_total_granted FROM accounts WHERE id = ?`, accountID).Scan(&curTotalGranted); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	nextTotalGranted := round4(math.Max(target, round4(math.Max(0, round4(curTotalGranted)-round4(unwoundManualGrant)))+round4(newGrant)))

	snapshot, err := json.Marshal(officialBalanceSnapshot{
		Amount:             &target,
		ObservedStopIDs:    observedStops,
		PendingMicroDropCU: round4(nextPendingMicroDrop),
	})
	if err != nil {
		return 0, err
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE accounts
		 SET cu_balance = ?, cu_total_granted = ?,
		     last_cu_observed_at = ?, last_cu_observed_balance = ?, last_cu_observed_rate = ?, last_cu_official_snapshot = ?, updated_at = ?
		 WHERE id = ?`,
		target, nextTotalGranted, nowISO, target, officialRate, string(snapshot), nowISO, accountID,
	); err != nil {
		return 0, err
	}
	return loggedConsumed, nil
}

// recordLiveBalanceDropTx 按统一实扣与 72 小时延迟出账规则记录官方余额下降（覆盖有批次及无批次裸余额账号）。
func recordLiveBalanceDropTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	curBal, target, officialRate float64,
	fromBatches bool,
	now time.Time,
	nowISO, debitISO string,
	remoteEndpoints map[string]bool,
) (float64, error) {
	return recordLiveBalanceDropWithGuardTx(ctx, tx, accountID, curBal, target, officialRate, fromBatches, now, nowISO, debitISO, remoteEndpoints, false)
}

func recordLiveBalanceDropWithGuardTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	curBal, target, officialRate float64,
	fromBatches bool,
	now time.Time,
	nowISO, debitISO string,
	remoteEndpoints map[string]bool,
	hasDeferredBillableAdoption bool,
) (float64, error) {
	deltaConsumed := round4(curBal - target)
	if curBal <= 0 || deltaConsumed <= LiveBalanceSyncLedgerMinDelta {
		return 0, nil
	}
	if hasDeferredBillableAdoption {
		if err := writeAccountBalanceAdjustment(ctx, tx, accountID, curBal, target, nowISO); err != nil {
			return 0, err
		}
		return 0, nil
	}
	previous, err := previousBalanceObservation(ctx, tx, accountID)
	if err != nil {
		return 0, err
	}
	// PostgreSQL 历史批次列为单精度浮点，仅当批次余额恰好源于该精度折损时保留四位小数观测值。
	if fromBatches && !previous.at.IsZero() && curBal == round4(float64(float32(previous.balance))) {
		curBal = previous.balance
		deltaConsumed = round4(curBal - target)
	}
	elapsed := now.Sub(previous.at)
	rate := math.Max(previous.rate, officialRate)
	limit := rate*(elapsed+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
	var delayedCard *stoppedBillingCandidate
	// 两次观测均无在用卡，或本次官方燃速已归零且单轮集中出账超出短窗上限时，
	// 均须回溯 72 小时停机保护窗（优先匹配存在未抵消停机估算冲回的唯一停机卡，其次匹配唯一停机卡全生命周期上限），
	// 避免单卡运行多小时后在停机同轮集中出账时真实消费永久掉入未确认余额调整。
	if !previous.at.IsZero() && elapsed >= 0 && (rate == 0 || (officialRate == 0 && deltaConsumed > limit)) {
		delayedCard, err = lookupStoppedNodeForDelayedBillingWithEndpointsTx(ctx, tx, accountID, previous.at, now, deltaConsumed, remoteEndpoints)
		if err != nil {
			return 0, err
		}
		if delayedCard != nil {
			rate = delayedCard.rate
		}
	}
	if delayedCard != nil && deltaConsumed > LiveBalanceSyncLedgerMinDelta && deltaConsumed <= delayedCard.maxAllowed {
		return writeBalanceSyncLedgerWithEndpointsTx(ctx, tx, accountID, curBal, target, deltaConsumed, officialRate, nowISO, debitISO, formatISOUTC(previous.at), delayedCard, remoteEndpoints)
	}
	if deltaConsumed > LiveBalanceSyncLedgerMinDelta && !previous.at.IsZero() && elapsed >= 0 && rate > 0 && deltaConsumed <= limit {
		return writeBalanceSyncLedgerWithEndpointsTx(ctx, tx, accountID, curBal, target, deltaConsumed, officialRate, nowISO, debitISO, formatISOUTC(previous.at), nil, remoteEndpoints)
	}
	if deltaConsumed > LiveBalanceSyncLedgerMinDelta {
		if err := writeAccountBalanceAdjustment(ctx, tx, accountID, curBal, target, nowISO); err != nil {
			return 0, err
		}
	}
	return 0, nil
}

// 记录本次观测时当前秒已存在的停机估算。非 nil 空切片代表明确没有记录。
func readObservedStopIDs(ctx context.Context, tx *sql.Tx, accountID, nowISO string) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM ledger_records
		WHERE mode='live' AND created_at=? AND account_id=? AND note LIKE ?`, nowISO, accountID, settlementNotePrefix+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	seen := []string{}
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		seen = append(seen, id)
	}
	return seen, rows.Err()
}

type balanceObservation struct {
	at              time.Time
	balance         float64
	rate            float64
	observedStopIDs []string
}

// On upgrade, the most recent successful numeric balance audit can establish the first interval.
func previousBalanceObservation(ctx context.Context, tx *sql.Tx, accountID string) (balanceObservation, error) {
	var at, snapshot sql.NullString
	var obs balanceObservation
	if err := tx.QueryRowContext(ctx, `SELECT last_cu_observed_at, last_cu_observed_balance, last_cu_observed_rate, last_cu_official_snapshot
		FROM accounts WHERE id = ?`, accountID).Scan(&at, &obs.balance, &obs.rate, &snapshot); err != nil {
		return obs, err
	}
	if at.Valid {
		var saved officialBalanceSnapshot
		if snapshot.Valid && json.Unmarshal([]byte(snapshot.String), &saved) == nil && saved.Amount != nil && !saved.Unavailable {
			obs.observedStopIDs = saved.ObservedStopIDs
		}
	} else {
		var metadata string
		err := tx.QueryRowContext(ctx, `SELECT created_at, metadata_json FROM audit_logs WHERE resource = ? AND action = 'account.sync_live' AND status = 'ok' ORDER BY created_at DESC LIMIT 1`, accountID).Scan(&at, &metadata)
		if errors.Is(err, sql.ErrNoRows) {
			return balanceObservation{}, nil
		}
		if err != nil {
			return balanceObservation{}, err
		}
		var audit struct {
			Balance     *float64 `json:"current_balance"`
			Rate        float64  `json:"consumption_rate_hourly"`
			Unavailable bool     `json:"balance_unavailable"`
		}
		if json.Unmarshal([]byte(metadata), &audit) != nil || audit.Balance == nil || audit.Unavailable {
			return balanceObservation{}, nil
		}
		obs.rate = audit.Rate
		obs.balance = round4(*audit.Balance)
	}
	obs.at, _ = parseISOUTC(at.String)
	return obs, nil
}

func writeAccountBalanceAdjustment(ctx context.Context, tx *sql.Tx, accountID string, oldBal, newBal float64, nowISO string) error {
	note := fmt.Sprintf("账号余额调整（%.4f → %.4f CU，原因未确认）", oldBal, newBal)
	_, err := tx.ExecContext(ctx, `INSERT INTO ledger_records
		(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
		SELECT ?, id, alias, NULL, '', 0, 0, ?, 'live', ?, ? FROM accounts WHERE id = ?`,
		"led-"+uuid.NewString()[:10], round4(newBal-oldBal), note, nowISO, accountID)
	return err
}

const (
	settlementNotePrefix       = "节点停机估算"
	settlementOffsetNotePrefix = "停机估算冲回"
)

// 只冲回上次官方观测后产生的估算。余额没有逐卡出账顺序，部分冲回时先回补
// 较晚的停机记录，每笔以该记录剩余估算封顶。返回实际冲回额，用于排除新增授信。
func offsetUnbilledSettlementsTx(ctx context.Context, tx *sql.Tx, accountID string, positiveDiff float64, nowISO string) (float64, error) {
	previous, err := previousBalanceObservation(ctx, tx, accountID)
	if err != nil || previous.at.IsZero() {
		return 0, err
	}
	end, ok := parseISOUTC(nowISO)
	if !ok {
		return 0, ErrInvalidInput
	}
	pending, estimates, err := unbilledSettlementsTx(ctx, tx, accountID, previous, end)
	if err != nil {
		return 0, err
	}
	amount := round4(min(positiveDiff, pending))
	if amount <= LiveBalanceSyncLedgerMinDelta {
		return 0, nil
	}
	left := amount
	for _, e := range estimates {
		if left <= 0 {
			break
		}
		part := min(left, e.amount)
		offsetDuration := 0.0
		if e.duration > 0 && e.amount > 0 {
			ratio := min(1.0, max(0.0, part/e.amount))
			offsetDuration = -round2(e.duration * ratio)
		}
		note := fmt.Sprintf("%s（谷歌尚未出账，余额同步回补 %.4f CU，原流水 %s）", settlementOffsetNotePrefix, part, e.id)
		// 冲回流水必须保留与原估算完全一致的 gpu_type，确保账本按显卡分组统计时正负精确抵消不分裂。
		_, err = tx.ExecContext(ctx, `INSERT INTO ledger_records
            (id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,balance_adjustment_cu,mode,note,created_at)
            SELECT ?,id,alias,?,?,?,?,0,'live',?,? FROM accounts WHERE id=?`,
			"led-"+uuid.NewString()[:10], e.node, e.gpu, offsetDuration, -part, note, nowISO, accountID)
		if err != nil {
			return 0, err
		}
		left = round4(left - part)
	}
	return amount, nil
}

// unbilledSettlementsTx 汇总上次官方观测后尚未冲回的停机估算净额，并按时间倒序返回正向估算记录。
func unbilledSettlementsTx(ctx context.Context, tx *sql.Tx, accountID string, previous balanceObservation, end time.Time) (float64, []settlementEntry, error) {
	seen := make(map[string]bool, len(previous.observedStopIDs))
	for _, id := range previous.observedStopIDs {
		seen[id] = true
	}
	estimates := []settlementEntry{}
	entries, err := settlementEntries(ctx, tx, accountID, previous.at, end, settlementNotePrefix, settlementOffsetNotePrefix)
	if err != nil {
		return 0, nil, err
	}
	var pending float64
	slices.Reverse(entries)
	for _, e := range entries {
		// 同秒冲回已和观测一起提交。旧观测没有采样边界时，不推测同秒先后。
		if e.at.Equal(previous.at) && (previous.observedStopIDs == nil || seen[e.id] || e.amount < 0) {
			continue
		}
		e.amount = round4(e.amount)
		pending = round4(pending + e.amount)
		if e.amount > 0 {
			estimates = append(estimates, e)
		}
	}
	return pending, estimates, nil
}

// lookupStoppedNodeForDelayedBillingTx 在当前无活跃云端卡时，为谷歌延迟出账查找唯一可归属的已确认停机云卡：
// 1. 优先匹配本次观测区间 [previousAt, now] 内创建并确认停机的唯一云卡；
// 2. 否则回溯 72 小时停机保护窗（优先采用 stopped_at，兼容旧库 updated_at）：
//   - 若存在恰好一张卡具有未完全抵消的「停机估算冲回」待出账记录，精准锁定该卡；
//   - 否则若 72 小时窗内仅有唯一一张已确认停机云卡，则按其自身生命周期运行时长上限核验并归属。
func lookupStoppedNodeForDelayedBillingTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	previousAt, now time.Time,
	deltaConsumed float64,
) (*stoppedBillingCandidate, error) {
	return lookupStoppedNodeForDelayedBillingWithEndpointsTx(ctx, tx, accountID, previousAt, now, deltaConsumed, nil)
}

func lookupStoppedNodeForDelayedBillingWithEndpointsTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	previousAt, now time.Time,
	deltaConsumed float64,
	remoteEndpoints map[string]bool,
) (*stoppedBillingCandidate, error) {
	activeRows, err := tx.QueryContext(ctx, `SELECT gpu_type, cu_per_hour, COALESCE(zero_cu_t4, 0) != 0, COALESCE(colab_endpoint,'') FROM pool_nodes
		WHERE account_id=? AND source_type='colab' AND mode='live' AND (status IN ('running','warm','orphan') OR (status='stopped' AND verified_stopped=0))`,
		accountID)
	if err != nil {
		return nil, err
	}
	activeCnt := 0
	for activeRows.Next() {
		var gpuType, ep string
		var rate float64
		var zeroT4 bool
		if scanErr := activeRows.Scan(&gpuType, &rate, &zeroT4, &ep); scanErr != nil {
			_ = activeRows.Close()
			return nil, scanErr
		}
		if colab.IsCPUAccelerator(gpuType) || (zeroT4 && rate <= 0) {
			continue
		}
		if remoteEndpoints == nil || remoteEndpoints[strings.TrimSpace(ep)] {
			activeCnt++
		}
	}
	_ = activeRows.Close()
	if err := activeRows.Err(); err != nil {
		return nil, err
	}
	if activeCnt > 0 {
		return nil, nil
	}

	elapsed := now.Sub(previousAt)

	buildCandidate := func(r rawStoppedBillingRow, pendingReversed float64, includeElapsed bool) *stoppedBillingCandidate {
		rate := r.cuPerHour
		if rate <= 0 {
			rate = fallbackDelayedBillingRate(r.gpuType)
		}
		if rate <= 0 {
			return nil
		}
		stopTime, stopOK := parseISOUTC(r.stoppedAt)
		startTime, startOK := parseISOUTC(r.createdAt)
		if rtStart, ok := parseISOUTC(r.runtimeStartedAt); ok && (!stopOK || !rtStart.After(stopTime)) {
			startTime, startOK = rtStart, true
		}
		if !startOK || !stopOK || startTime.After(now) || stopTime.Before(startTime) {
			return nil
		}
		runDur := stopTime.Sub(startTime)
		if includeElapsed && elapsed > runDur {
			runDur = elapsed
		}
		runCap := rate*(runDur+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
		maxAllowed := runCap
		if pendingReversed > 0 {
			offsetCap := pendingReversed + rate*balancePostingGrace.Hours() + LiveBalanceSyncLedgerMinDelta
			if offsetCap > maxAllowed {
				maxAllowed = offsetCap
			}
		}
		if deltaConsumed > maxAllowed {
			return nil
		}
		gpu := r.gpuType
		if gpu == "" {
			gpu = "Colab-Cloud"
		}
		return &stoppedBillingCandidate{
			id:         r.id,
			gpuType:    gpu,
			rate:       rate,
			createdAt:  r.createdAt,
			stoppedAt:  r.stoppedAt,
			maxAllowed: maxAllowed,
		}
	}

	// 旧库时间可能带偏移或空格，不能直接在 SQL 中按原文截断窗口；同时合并已删停机节点的只读归因快照。
	windowStart := now.Add(-stoppedNodeSettlementWindow)
	auditFloor := windowStart
	if !previousAt.IsZero() && previousAt.Before(auditFloor) {
		auditFloor = previousAt
	}
	all, truncated, err := loadStoppedBillingRowsTx(ctx, tx, accountID, auditFloor)
	if err != nil {
		return nil, err
	}
	if truncated {
		// 删卡审计分页若触及保护上限仍未遍历完，绝不在不完整候选集合上判定唯一候选或无候选，保守降级为未知归因。
		return nil, nil
	}
	var intervalRows, stoppedInIntervalRows, windowRows []rawStoppedBillingRow
	for _, r := range all {
		if colab.IsCPUAccelerator(r.gpuType) || (r.zeroCUT4 && r.cuPerHour <= 0) {
			continue
		}
		stop, ok := parseISOUTC(r.stoppedAt)
		if !ok || stop.After(now) {
			continue
		}
		if !stop.Before(windowStart) {
			windowRows = append(windowRows, r)
		}
		if !stop.Before(previousAt) {
			stoppedInIntervalRows = append(stoppedInIntervalRows, r)
		}
		if start, ok := parseISOUTC(r.createdAt); ok && elapsed > 0 && !start.Before(previousAt) && !stop.Before(start) {
			intervalRows = append(intervalRows, r)
		}
	}
	if len(intervalRows) == 1 {
		if cand := buildCandidate(intervalRows[0], 0, true); cand != nil {
			return cand, nil
		}
	}
	if len(windowRows) == 0 {
		return nil, nil
	}

	// 按时间顺序统计 72 小时内每个节点尚未被后续实扣抵消的停机估算冲回净额。
	pendingByNode := make(map[string]float64, len(windowRows))
	entries, err := settlementEntries(ctx, tx, accountID, windowStart, now, LiveBalanceSyncLedgerNotePrefix, settlementOffsetNotePrefix)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if !e.node.Valid {
			continue
		}
		id := e.node.String
		pendingByNode[id] = round4(math.Max(0, pendingByNode[id]-e.amount))
	}
	var matchedByOffset []rawStoppedBillingRow
	for _, r := range windowRows {
		if pendingByNode[r.id] > LiveBalanceSyncLedgerMinDelta {
			matchedByOffset = append(matchedByOffset, r)
		}
	}
	if len(matchedByOffset) == 1 {
		r := matchedByOffset[0]
		return buildCandidate(r, pendingByNode[r.id], false), nil
	}
	if len(matchedByOffset) > 1 {
		return nil, nil
	}
	// 无待抵消冲回证据时，优先匹配停机时刻落在本次观测区间 [previousAt, now] 内的唯一跨周期停机卡，
	// 按其完整生命周期（runtime_started_at/created_at 至 stopped_at）上限核验，避免被 72 小时窗内早已结清的历史停机卡干扰。
	if len(stoppedInIntervalRows) == 1 {
		r := stoppedInIntervalRows[0]
		if cand := buildCandidate(r, pendingByNode[r.id], false); cand != nil {
			return cand, nil
		}
	}
	if len(windowRows) == 1 {
		r := windowRows[0]
		return buildCandidate(r, pendingByNode[r.id], false), nil
	}
	return nil, nil
}

func writeBalanceSyncLedgerTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	oldBal, newBal, deltaConsumed, officialRate float64,
	nowISO, debitISO, previousISO string,
	delayedCard *stoppedBillingCandidate,
) (float64, error) {
	return writeBalanceSyncLedgerWithEndpointsTx(ctx, tx, accountID, oldBal, newBal, deltaConsumed, officialRate, nowISO, debitISO, previousISO, delayedCard, nil)
}

func writeBalanceSyncLedgerWithEndpointsTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	oldBal, newBal, deltaConsumed, officialRate float64,
	nowISO, debitISO, previousISO string,
	delayedCard *stoppedBillingCandidate,
	remoteEndpoints map[string]bool,
) (float64, error) {
	// 未决公开创建或其持久映射尚未绑定当前本地活跃计费节点前，持续保护账户级官方余额降幅，
	// 严禁被同端点的历史已确认停机行（72 小时留痕）、未确认停机旧行、不同归属邮箱行或更早代际僵尸行误解除保护（#54）。
	var unresolvedPublicRuntime bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM colab_public_runtime_links l
		WHERE l.account_id=? AND (l.pending_create=1 OR (l.released=0 AND NOT EXISTS (
			SELECT 1 FROM colab_public_runtime_links mapped
			JOIN pool_nodes n ON n.account_id=mapped.account_id
				AND TRIM(COALESCE(n.colab_endpoint,''))=TRIM(mapped.endpoint)
			WHERE mapped.account_id=l.account_id AND mapped.runtime_id=l.runtime_id
				AND mapped.released=0 AND n.source_type='colab' AND n.mode='live'
				AND n.status IN ('running', 'warm', 'orphan')
				AND (TRIM(COALESCE(n.account_owner_hash,''))='' OR TRIM(COALESCE(mapped.owner_hash,''))='' OR n.account_owner_hash=mapped.owner_hash)
				AND NOT EXISTS (
					SELECT 1 FROM pool_nodes stopped_prev
					WHERE stopped_prev.account_id=n.account_id
						AND TRIM(COALESCE(stopped_prev.colab_endpoint,''))=TRIM(mapped.endpoint)
						AND stopped_prev.source_type='colab' AND stopped_prev.mode='live'
						AND stopped_prev.status='stopped' AND stopped_prev.verified_stopped=1
						AND COALESCE(NULLIF(stopped_prev.stopped_at,''), stopped_prev.updated_at) > n.created_at
						AND COALESCE(NULLIF(stopped_prev.stopped_at,''), stopped_prev.updated_at) > n.updated_at
				)
		)))
	)`, accountID).Scan(&unresolvedPublicRuntime); err != nil {
		return 0, err
	}
	if unresolvedPublicRuntime {
		return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
	}

	var alias string
	_ = tx.QueryRowContext(ctx, `SELECT alias FROM accounts WHERE id = ?`, accountID).Scan(&alias)
	if strings.TrimSpace(alias) == "" {
		alias = accountID
	}

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, gpu_type, cu_per_hour, COALESCE(zero_cu_t4, 0) != 0, created_at, COALESCE(runtime_started_at, ''), COALESCE(colab_endpoint, ''), status
		 FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = 'live' AND (status IN ('running', 'warm', 'orphan') OR (status='stopped' AND verified_stopped=0))
		 ORDER BY id ASC`,
		accountID,
	)
	if err != nil {
		return 0, err
	}
	type observedNode struct {
		rateNode
		createdAt        string
		runtimeStartedAt string
		endpoint         string
	}
	activeNodes := make([]observedNode, 0)
	unverifiedWithoutRoster := false
	for rows.Next() {
		var n observedNode
		var status string
		if scanErr := rows.Scan(&n.ID, &n.GPUType, &n.CUPerHour, &n.ZeroCUT4, &n.createdAt, &n.runtimeStartedAt, &n.endpoint, &status); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		// 仅将本轮官方清单内存在的活跃节点纳入实扣分摊，避免同步在途新入池的显卡被摊入旧快照。
		if remoteEndpoints != nil && !remoteEndpoints[strings.TrimSpace(n.endpoint)] {
			continue
		}
		if status == "stopped" && remoteEndpoints == nil {
			// Unverified stops remain in risk/burn-rate totals, but without
			// a fresh roster they are not proven billable allocation owners.
			if !colab.IsCPUAccelerator(n.GPUType) && !(n.ZeroCUT4 && n.CUPerHour <= 0) {
				unverifiedWithoutRoster = true
			}
			continue
		}
		activeNodes = append(activeNodes, n)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	if unverifiedWithoutRoster {
		return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
	}
	// 与燃速校准一致：同时存在常规计费卡（含 GPU、张量处理器 TPU 与已校准正费率的原 0 CU T4）时，
	// 仅排除无卡会话与当前仍免费（cu_per_hour<=0）的 zero_cu_t4=1 T4；绝不凭来源标志剥夺正费率节点的分摊归属；
	// 仅当账号只跑免费 T4 而官方实际扣费时才允许归属免费 T4；
	// 若已通过 72 小时保护窗锁定停机计费卡，或当前仅有零燃速无卡会话，亦不让无卡会话抢占停机显卡归属。
	billable := make([]observedNode, 0, len(activeNodes))
	zeroT4Nodes := make([]observedNode, 0)
	for _, n := range activeNodes {
		if colab.IsCPUAccelerator(n.GPUType) {
			continue
		}
		if n.ZeroCUT4 && n.CUPerHour <= 0 {
			zeroT4Nodes = append(zeroT4Nodes, n)
			continue
		}
		billable = append(billable, n)
	}
	if delayedCard != nil {
		activeNodes = nil
	} else if len(billable) > 0 {
		activeNodes = billable
	} else if len(zeroT4Nodes) > 0 && officialRate > 0 {
		activeNodes = zeroT4Nodes
	} else if len(activeNodes) > 0 && officialRate <= 0 {
		activeNodes = nil
	}

	type allocItem struct {
		nodeID           sql.NullString
		gpuType          string
		cu               float64
		rate             float64
		createdAt        string
		runtimeStartedAt string
		fromDelayedStop  bool
		maxAllowed       float64
	}
	allocs := make([]allocItem, 0, max(1, len(activeNodes)))

	switch len(activeNodes) {
	case 1:
		n := activeNodes[0]
		rate := n.CUPerHour
		if rate <= 0 {
			rate = officialRate
		}
		if rate <= 0 {
			rate = fallbackDelayedBillingRate(n.GPUType)
		}
		gpu := n.GPUType
		if gpu == "" {
			gpu = "Colab-Cloud"
		}
		allocs = append(allocs, allocItem{
			nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu,
			cu: round4(deltaConsumed), rate: rate,
			createdAt: n.createdAt, runtimeStartedAt: n.runtimeStartedAt,
		})
	case 0:
		if delayedCard != nil {
			allocs = append(allocs, allocItem{
				nodeID:          sql.NullString{String: delayedCard.id, Valid: true},
				gpuType:         delayedCard.gpuType,
				cu:              round4(deltaConsumed),
				rate:            delayedCard.rate,
				createdAt:       delayedCard.createdAt,
				fromDelayedStop: true,
				maxAllowed:      delayedCard.maxAllowed,
			})
			break
		}
		var recentID, recentGPU, createdAt, runtimeStartedAt string
		var recentRate float64
		var candidateCount int
		from, okFrom := parseISOUTC(previousISO)
		to, okTo := parseISOUTC(nowISO)
		auditFloor := from
		if !okFrom && okTo {
			auditFloor = to.Add(-stoppedNodeSettlementWindow)
		}
		recentList, recentTruncated, qErr := loadStoppedBillingRowsTx(ctx, tx, accountID, auditFloor)
		if qErr != nil {
			return 0, qErr
		}
		if recentTruncated {
			return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
		}
		for _, r := range recentList {
			if colab.IsCPUAccelerator(r.gpuType) || (r.zeroCUT4 && r.cuPerHour <= 0) {
				continue
			}
			if at, ok := parseISOUTC(r.stoppedAt); ok && okFrom && okTo && !at.Before(from) && !at.After(to) {
				candidateCount++
				recentID, recentGPU, recentRate, createdAt, runtimeStartedAt = r.id, r.gpuType, r.cuPerHour, r.createdAt, r.runtimeStartedAt
			}
		}
		if candidateCount == 1 {
			rate := officialRate
			if rate <= 0 {
				rate = recentRate
			}
			if rate <= 0 {
				rate = fallbackDelayedBillingRate(recentGPU)
			}
			if recentGPU == "" {
				recentGPU = "Colab-Cloud"
			}
			allocs = append(allocs, allocItem{
				nodeID: sql.NullString{String: recentID, Valid: true}, gpuType: recentGPU,
				cu: round4(deltaConsumed), rate: rate,
				createdAt: createdAt, runtimeStartedAt: runtimeStartedAt,
			})
		} else {
			// 本次观测区间未命中或存在多张已停机卡时，统一回溯 72 小时保护窗（可凭未抵消停机冲回证据精确锁定唯一待出账卡）。
			nowTime, okNow := parseISOUTC(nowISO)
			prevTime, okPrev := parseISOUTC(previousISO)
			if okNow && okPrev {
				fallbackCard, fbErr := lookupStoppedNodeForDelayedBillingWithEndpointsTx(ctx, tx, accountID, prevTime, nowTime, deltaConsumed, remoteEndpoints)
				if fbErr != nil {
					return 0, fbErr
				}
				if fallbackCard != nil {
					allocs = append(allocs, allocItem{
						nodeID:          sql.NullString{String: fallbackCard.id, Valid: true},
						gpuType:         fallbackCard.gpuType,
						cu:              round4(deltaConsumed),
						rate:            fallbackCard.rate,
						createdAt:       fallbackCard.createdAt,
						fromDelayedStop: true,
						maxAllowed:      fallbackCard.maxAllowed,
					})
					break
				}
			}
			return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
		}
	default:
		nowTime, okNow := parseISOUTC(nowISO)
		prevTime, okPrev := parseISOUTC(previousISO)
		rates := make([]float64, len(activeNodes))
		createdAts := make([]string, len(activeNodes))
		maxRateIdx := 0
		for i, n := range activeNodes {
			r := n.CUPerHour
			if r <= 0 {
				r = fallbackDelayedBillingRate(n.GPUType)
			}
			if r <= 0 {
				r = 1.0
			}
			rates[i] = r
			createdAts[i] = earlierEffectiveStartISO(n.createdAt, n.runtimeStartedAt, nowTime, okNow)
			if r > rates[maxRateIdx] {
				maxRateIdx = i
			}
		}
		targetDelta := round4(deltaConsumed)
		parts := allocateMultiCardDebit(rates, createdAts, nowTime, prevTime, okNow, okPrev, targetDelta)
		for i, n := range activeNodes {
			if round4(parts[i]) > 0 {
				rate := n.CUPerHour
				if rate <= 0 {
					rate = rates[i]
				}
				gpu := n.GPUType
				if gpu == "" {
					gpu = "Colab-Cloud"
				}
				allocs = append(allocs, allocItem{
					nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu,
					cu: round4(parts[i]), rate: rate,
					createdAt: n.createdAt, runtimeStartedAt: n.runtimeStartedAt,
				})
			}
		}
		if len(allocs) == 0 && targetDelta > 0 {
			n := activeNodes[maxRateIdx]
			rate := n.CUPerHour
			if rate <= 0 {
				rate = rates[maxRateIdx]
			}
			gpu := n.GPUType
			if gpu == "" {
				gpu = "Colab-Cloud"
			}
			allocs = append(allocs, allocItem{
				nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu,
				cu: targetDelta, rate: rate,
				createdAt: n.createdAt, runtimeStartedAt: n.runtimeStartedAt,
			})
		}
	}

	now, _ := parseISOUTC(nowISO)
	previous, _ := parseISOUTC(previousISO)
	// 多卡逐卡截断保护：
	// 1）若全员卡片均为本周期刚启新卡且总扣款超过全部新卡物理上限之和（没有任何存量合规卡可解释余量），
	//    整体转入未确认余额调整（守住防异常暴跌误归账底线）；
	// 2）若存在合规存量老卡或仅部分卡片超限，仅逐卡截断超限单卡，保护合规卡正常落账，仅将超额尾差单独写调整，绝不整批连坐。
	if len(allocs) > 1 {
		allNewCards := true
		totalNewCap := 0.0
		for _, a := range allocs {
			if a.fromDelayedStop || a.rate <= 0 {
				allNewCards = false
				break
			}
			start, known := parseISOUTC(earlierEffectiveStartISO(a.createdAt, a.runtimeStartedAt, now, !now.IsZero()))
			if !known || start.After(now) || !start.After(previous) {
				allNewCards = false
				break
			}
			totalNewCap += a.rate*(now.Sub(start)+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
		}
		if allNewCards && deltaConsumed > totalNewCap+1e-9 {
			return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
		}
	}
	var unattributedExcess float64
	cappedCount := 0
	validAllocs := make([]allocItem, 0, len(allocs))
	for _, a := range allocs {
		if a.fromDelayedStop {
			if a.rate <= 0 || a.cu > a.maxAllowed+1e-9 {
				cappedCount++
				if len(allocs) == 1 {
					return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
				}
				capVal := math.Floor(math.Max(0, a.maxAllowed)*10000) / 10000
				if a.rate > 0 && capVal > 0 {
					unattributedExcess = round4(unattributedExcess + math.Max(0, a.cu-capVal))
					a.cu = capVal
					validAllocs = append(validAllocs, a)
				} else {
					unattributedExcess = round4(unattributedExcess + a.cu)
				}
				continue
			}
			validAllocs = append(validAllocs, a)
			continue
		}
		start, known := parseISOUTC(earlierEffectiveStartISO(a.createdAt, a.runtimeStartedAt, now, !now.IsZero()))
		if !known || a.rate <= 0 || start.After(now) {
			cappedCount++
			if len(allocs) == 1 {
				return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
			}
			unattributedExcess = round4(unattributedExcess + a.cu)
			continue
		}
		if start.After(previous) {
			rawCap := a.rate*(now.Sub(start)+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
			if a.cu > rawCap+1e-9 {
				cappedCount++
				if len(allocs) == 1 {
					return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
				}
				capVal := math.Floor(math.Max(0, rawCap)*10000) / 10000
				unattributedExcess = round4(unattributedExcess + math.Max(0, a.cu-capVal))
				if capVal > 0 {
					a.cu = capVal
					validAllocs = append(validAllocs, a)
				}
				continue
			}
		}
		validAllocs = append(validAllocs, a)
	}
	if len(validAllocs) == 0 || cappedCount == len(allocs) {
		return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
	}
	syncNote := fmt.Sprintf("%s（%.2f → %.2f CU），节点用量与时长按费率估算", LiveBalanceSyncLedgerNotePrefix, oldBal, newBal)
	loggedTotal := 0.0
	for _, a := range validAllocs {
		estMin := 0.0
		if a.rate > 0.01 {
			estMin = round2(math.Min(1440.0, math.Max(1.0, (a.cu/a.rate)*60.0)))
		}
		cuVal := round4(a.cu)
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO ledger_records (
				id, account_id, account_alias, node_id, gpu_type,
				duration_minutes, cu_consumed, mode, note, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, 'live', ?, ?)`,
			"led-"+uuid.NewString()[:10],
			accountID,
			alias,
			a.nodeID,
			canonicalLedgerGPUType(a.gpuType),
			estMin,
			cuVal,
			syncNote,
			debitISO,
		); err != nil {
			return 0, err
		}
		loggedTotal = round4(loggedTotal + cuVal)
	}
	if unattributedExcess > LiveBalanceSyncLedgerMinDelta {
		adjOld := round4(newBal + unattributedExcess)
		if err := writeAccountBalanceAdjustment(ctx, tx, accountID, adjOld, newBal, nowISO); err != nil {
			return 0, err
		}
	}
	return loggedTotal, nil
}

// earlierEffectiveStartISO 在存在合法且不晚于 now 且更早的真实开卡时刻 runtime_started_at 时优先返回它，
// 保持与延迟停机核验口径一致，防止同期迟滞发现或复活节点触发误拦。
func earlierEffectiveStartISO(createdAt, runtimeStartedAt string, now time.Time, okNow bool) string {
	rt, okRT := parseISOUTC(runtimeStartedAt)
	if !okRT || (okNow && rt.After(now)) {
		return createdAt
	}
	cr, okCR := parseISOUTC(createdAt)
	if !okCR || rt.Before(cr) {
		return runtimeStartedAt
	}
	return createdAt
}

// allocateMultiCardDebit 按「每小时费率 × 本周期有效运行时长」加权分摊多卡实扣，
// 并对本周期内新启用的卡执行单卡时长上限水填充收敛，保证四位小数精确守恒。
func allocateMultiCardDebit(
	rates []float64,
	createdAts []string,
	now, previous time.Time,
	okNow, okPrev bool,
	targetDelta float64,
) []float64 {
	n := len(rates)
	parts := make([]float64, n)
	if n == 0 || targetDelta <= 0 {
		return parts
	}
	weights := make([]float64, n)
	caps := make([]float64, n)
	hasCap := make([]bool, n)
	for i := range n {
		w := rates[i]
		if okNow && okPrev && !now.Before(previous) {
			if start, okStart := parseISOUTC(createdAts[i]); okStart && !start.After(now) {
				if start.After(previous) {
					w = rates[i] * now.Sub(start).Hours()
					rawCap := rates[i]*(now.Sub(start)+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
					// 向下截断至四位小数并逐格消解 IEEE 754 乘 10000 进位（如 1.97/11.77/6.00），
					// 严格保证 caps[i] <= rawCap，避免合规实扣击穿上限校验。
					capVal := math.Floor(rawCap*10000) / 10000
					for capVal > rawCap && capVal > 0 {
						capVal = round4(capVal - 0.0001)
					}
					caps[i] = capVal
					hasCap[i] = true
				} else {
					w = rates[i] * now.Sub(previous).Hours()
				}
			}
		}
		weights[i] = w
	}

	locked := make([]bool, n)
	rem := round4(targetDelta)
	for range n {
		free := make([]int, 0, n)
		sumW := 0.0
		for i := range n {
			if !locked[i] {
				free = append(free, i)
				sumW += weights[i]
			}
		}
		if len(free) == 0 || rem <= 0 {
			break
		}
		useRates := sumW <= 0
		if useRates {
			sumW = 0
			for _, idx := range free {
				sumW += rates[idx]
			}
		}
		cappedAny := false
		for _, idx := range free {
			if !hasCap[idx] {
				continue
			}
			w := weights[idx]
			if useRates {
				w = rates[idx]
			}
			share := rem * (w / sumW)
			if share > caps[idx] || round4(share) > caps[idx] {
				parts[idx] = caps[idx]
				locked[idx] = true
				rem = round4(rem - caps[idx])
				if rem < 0 {
					rem = 0
				}
				cappedAny = true
			}
		}
		if cappedAny {
			continue
		}

		// 未触发单卡上限时按精确四位小数完成末项余数收敛。
		accSum := 0.0
		for pos, idx := range free {
			w := weights[idx]
			if useRates {
				w = rates[idx]
			}
			if pos < len(free)-1 {
				parts[idx] = round4(rem * (w / sumW))
				accSum = round4(accSum + parts[idx])
			} else {
				tail := round4(rem - accSum)
				if tail < 0 {
					overflow := round4(-tail)
					maxIdx := free[0]
					for _, j := range free[1:pos] {
						if parts[j] > parts[maxIdx] {
							maxIdx = j
						}
					}
					take := min(parts[maxIdx], overflow)
					parts[maxIdx] = round4(parts[maxIdx] - take)
					overflow = round4(overflow - take)
					// Rounding many tiny shares can overflow more than one
					// part. Remove the entire remainder deterministically.
					for _, j := range free[:pos] {
						if overflow <= 0 {
							break
						}
						if j == maxIdx {
							continue
						}
						take = min(parts[j], overflow)
						parts[j] = round4(parts[j] - take)
						overflow = round4(overflow - take)
					}
					reSum := 0.0
					for _, j := range free[:pos] {
						reSum = round4(reSum + parts[j])
					}
					tail = round4(math.Max(0, rem-reSum))
				}
				if hasCap[idx] && tail > caps[idx] {
					excess := round4(tail - caps[idx])
					tail = caps[idx]
					for _, j := range free[:pos] {
						if excess <= 0 {
							break
						}
						if !hasCap[j] {
							parts[j] = round4(parts[j] + excess)
							excess = 0
						} else if room := round4(caps[j] - parts[j]); room > 0 {
							add := min(excess, room)
							parts[j] = round4(parts[j] + add)
							excess = round4(excess - add)
						}
					}
					if excess > 0 {
						tail = round4(tail + excess)
					}
				}
				parts[idx] = tail
			}
		}
		rem = 0
		break
	}
	if rem > 0 {
		// 全部卡片均已达到物理上限仍有剩余时，把超额部分留在末项交由后续上限校验统一转入余额调整。
		parts[n-1] = round4(parts[n-1] + rem)
	}
	return parts
}

type settlementEntry struct {
	id, gpu  string
	node     sql.NullString
	amount   float64
	duration float64
	at       time.Time
}

func settlementEntries(ctx context.Context, tx *sql.Tx, account string, start, end time.Time, positive, negative string) ([]settlementEntry, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,node_id,gpu_type,cu_consumed,duration_minutes,created_at FROM ledger_records WHERE account_id=? AND mode='live'
 AND created_at>=? AND created_at<?
 AND ((note LIKE ? AND cu_consumed>0) OR (note LIKE ? AND cu_consumed<0))`, account, start.UTC().AddDate(0, 0, -1).Format(time.DateOnly), end.UTC().AddDate(0, 0, 2).Format(time.DateOnly), positive+"%", negative+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []settlementEntry
	for rows.Next() {
		var e settlementEntry
		var raw string
		if err := rows.Scan(&e.id, &e.node, &e.gpu, &e.amount, &e.duration, &raw); err != nil {
			return nil, err
		}
		if at, ok := parseISOUTC(raw); ok && !at.Before(start) && !at.After(end) {
			e.at = at
			entries = append(entries, e)
		}
	}
	slices.SortFunc(entries, func(a, b settlementEntry) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})
	return entries, rows.Err()
}
