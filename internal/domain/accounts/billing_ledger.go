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

type stoppedBillingCandidate struct {
	id         string
	gpuType    string
	rate       float64
	createdAt  string
	stoppedAt  string
	maxAllowed float64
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
}

// addManualBatchDeltaTx 把手工批次操作造成的本地余额变动累加到当前官方观测快照。没有快照时无需记录。
// addedBatchID 非空时登记为本周期手工批次，供其到期时抵减。
func addManualBatchDeltaTx(ctx context.Context, tx *sql.Tx, accountID string, delta float64, addedBatchID string) error {
	if round4(delta) == 0 {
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
	if !raw.Valid || strings.TrimSpace(raw.String) == "" || json.Unmarshal([]byte(raw.String), &snap) != nil {
		return nil
	}
	snap.ManualBatchDeltaCU = round4(snap.ManualBatchDeltaCU + delta)
	if addedBatchID != "" {
		snap.ManualBatchIDs = append(snap.ManualBatchIDs, addedBatchID)
	}
	out, err := json.Marshal(snap)
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE accounts SET last_cu_official_snapshot = ? WHERE id = ?`, string(out), accountID)
	return err
}

// manualBatchDeltaTx 读取上次官方观测之后累计的手工批次净变动。
func manualBatchDeltaTx(ctx context.Context, tx *sql.Tx, accountID string) (float64, error) {
	var raw sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT last_cu_official_snapshot FROM accounts WHERE id = ?`, accountID).Scan(&raw); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, nil
		}
		return 0, err
	}
	var snap officialBalanceSnapshot
	if !raw.Valid || json.Unmarshal([]byte(raw.String), &snap) != nil {
		return 0, nil
	}
	return round4(snap.ManualBatchDeltaCU), nil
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
	return reconcileSampledCUBalanceTx(ctx, tx, accountID, liveBalance, officialRate, recordLedger, now, now)
}

// 节点归属、批次和停机抵扣仍以本轮清单处理时间为准。只有官方实扣流水
// 归回对应的余额采样，避免清单稍晚返回时漏掉本轮刚确认停机或发现的卡。
func reconcileSampledCUBalanceTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	liveBalance float64,
	officialRate float64,
	recordLedger bool,
	now, receivedAt time.Time,
) (float64, error) {
	debitISO := formatISOUTC(receivedAt)
	target := round4(math.Max(0, liveBalance))
	nowISO := formatISOUTC(now)
	expiresISO := formatISOUTC(now.AddDate(0, 0, 90))
	loggedConsumed := 0.0
	newGrant := 0.0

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
	// 官方变化的起点是本地余额剔除上次观测后的手工批次净变动。本地余额已按上次官方观测校准，
	// 其后只因停机估算扣减和批次到期变化，两者都与官方余额同向；手工入批、删批是纯本地操作，
	// 不能被当成官方消费，也不能抵掉一次真实下降。
	officialStart := func(local float64) (float64, error) {
		if !recordLedger {
			return local, nil
		}
		manual, err := manualBatchDeltaTx(ctx, tx, accountID)
		if err != nil {
			return 0, err
		}
		// 手工入批后停机估算可能超出原官方余额，起点为负才能让下次同步冲回全部未出账估算；
		// 下跌分支仍要求起点为正，冲回额以真实待冲回估算为上限。
		return round4(local - manual), nil
	}

	if len(batches) > 0 {
		curBal, _ := batches.Totals(0)
		diff := round4(target - curBal)
		start, err := officialStart(curBal)
		if err != nil {
			return 0, err
		}
		ledgerDiff := round4(target - start)
		// 先冲销估算。若原批次已被清走，仍应建立能承载回补余额的批次，
		// 但不能把同一笔回补再次累计到历史授信。
		var offset float64
		if recordLedger && ledgerDiff > 0 {
			offset, err = offsetUnbilledSettlementsTx(ctx, tx, accountID, ledgerDiff, nowISO)
			if err != nil {
				return 0, err
			}
		} else if recordLedger && start > 0 && -ledgerDiff > LiveBalanceSyncLedgerMinDelta {
			loggedConsumed, err = recordLiveBalanceDropTx(ctx, tx, accountID, start, target, officialRate, true, now, nowISO, debitISO)
			if err != nil {
				return 0, err
			}
		}
		if diff > 0 {
			if remToRestore := batches.Restore(diff); remToRestore > 0 {
				newGrant = min(remToRestore, round4(math.Max(0, diff-offset)))
				batchNote := "谷歌官方余额增额同步"
				if newGrant == 0 {
					batchNote = "谷歌官方余额回补同步"
				}
				if _, err := tx.ExecContext(
					ctx,
					`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
					 VALUES (?, ?, ?, ?, ?, ?, ?)`,
					"batch-"+uuid.NewString()[:10], accountID, remToRestore, remToRestore, nowISO, expiresISO, batchNote,
				); err != nil {
					return 0, err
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
		start, err := officialStart(oldBal)
		if err != nil {
			return 0, err
		}
		if recordLedger && start > 0 && round4(start-target) > LiveBalanceSyncLedgerMinDelta {
			loggedConsumed, err = recordLiveBalanceDropTx(ctx, tx, accountID, start, target, officialRate, false, now, nowISO, debitISO)
			if err != nil {
				return 0, err
			}
		}
		// 先冲回未出账估算：官方余额为 0 或未高于本地裸余额时，估算同样可能尚未出账。
		var offset float64
		if ledgerDiff := round4(target - start); recordLedger && ledgerDiff > 0 {
			offset, err = offsetUnbilledSettlementsTx(ctx, tx, accountID, ledgerDiff, nowISO)
			if err != nil {
				return 0, err
			}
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
				`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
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
	nextTotalGranted := round4(math.Max(target, round4(curTotalGranted)+round4(newGrant)))

	snapshot, err := json.Marshal(officialBalanceSnapshot{Amount: &target, ObservedStopIDs: observedStops})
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
) (float64, error) {
	deltaConsumed := round4(curBal - target)
	if curBal <= 0 || deltaConsumed <= LiveBalanceSyncLedgerMinDelta {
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
	var delayedCard *stoppedBillingCandidate
	// 两次观测均无在用卡时，除了检查本次观测区间内新建并停机的唯一卡外，
	// 还必须回溯 72 小时停机保护窗（优先匹配存在未抵消停机估算冲回的唯一停机卡），
	// 避免单卡停机估算后因中途同步推进观测时间、谷歌延迟出账时真实消耗掉入未确认余额调整。
	if rate == 0 && !previous.at.IsZero() && elapsed >= 0 {
		delayedCard, err = lookupStoppedNodeForDelayedBillingTx(ctx, tx, accountID, previous.at, now, deltaConsumed)
		if err != nil {
			return 0, err
		}
		if delayedCard != nil {
			rate = delayedCard.rate
		}
	}
	limit := rate*(elapsed+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
	if delayedCard != nil && deltaConsumed > LiveBalanceSyncLedgerMinDelta && deltaConsumed <= delayedCard.maxAllowed {
		return writeBalanceSyncLedgerTx(ctx, tx, accountID, curBal, target, deltaConsumed, officialRate, nowISO, debitISO, formatISOUTC(previous.at), delayedCard)
	}
	if deltaConsumed > LiveBalanceSyncLedgerMinDelta && !previous.at.IsZero() && elapsed >= 0 && rate > 0 && deltaConsumed <= limit {
		return writeBalanceSyncLedgerTx(ctx, tx, accountID, curBal, target, deltaConsumed, officialRate, nowISO, debitISO, formatISOUTC(previous.at), nil)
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
		note := fmt.Sprintf("%s（谷歌尚未出账，余额同步回补 %.4f CU，原流水 %s）", settlementOffsetNotePrefix, part, e.id)
		_, err = tx.ExecContext(ctx, `INSERT INTO ledger_records
            (id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,balance_adjustment_cu,mode,note,created_at)
            SELECT ?,id,alias,?,?,0,?,0,'live',?,? FROM accounts WHERE id=?`,
			"led-"+uuid.NewString()[:10], e.node, e.gpu, -part, note, nowISO, accountID)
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
	var activeCnt int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes
		WHERE account_id=? AND source_type='colab' AND mode='live' AND status IN ('running','warm','orphan')`,
		accountID).Scan(&activeCnt); err != nil {
		return nil, err
	}
	if activeCnt > 0 {
		return nil, nil
	}

	stopExpr := poolNodeStopTimeColumnExpr(ctx, tx)

	elapsed := now.Sub(previousAt)

	type rawStopRow struct {
		id               string
		gpuType          string
		cuPerHour        float64
		createdAt        string
		runtimeStartedAt string
		stoppedAt        string
	}
	queryStopped := func(query string, args ...any) ([]rawStopRow, error) {
		rows, err := tx.QueryContext(ctx, query, args...)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var list []rawStopRow
		for rows.Next() {
			var r rawStopRow
			if err := rows.Scan(&r.id, &r.gpuType, &r.cuPerHour, &r.createdAt, &r.runtimeStartedAt, &r.stoppedAt); err != nil {
				return nil, err
			}
			list = append(list, r)
		}
		return list, rows.Err()
	}

	buildCandidate := func(r rawStopRow, pendingReversed float64, includeElapsed bool) *stoppedBillingCandidate {
		rate := r.cuPerHour
		if rate <= 0 {
			rate = colab.GetGPUSpec(r.gpuType).CUPerHour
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

	// 旧库时间可能带偏移或空格，不能直接在 SQL 中按原文截断窗口。
	all, err := queryStopped(`SELECT id,gpu_type,cu_per_hour,created_at,COALESCE(runtime_started_at,''),`+stopExpr+`
 FROM pool_nodes WHERE account_id=? AND source_type='colab' AND mode='live' AND status='stopped' AND verified_stopped=1`, accountID)
	if err != nil {
		return nil, err
	}
	var intervalRows, windowRows []rawStopRow
	windowStart := now.Add(-stoppedNodeSettlementWindow)
	for _, r := range all {
		stop, ok := parseISOUTC(r.stoppedAt)
		if !ok || stop.After(now) {
			continue
		}
		if !stop.Before(windowStart) {
			windowRows = append(windowRows, r)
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
	var matchedByOffset []rawStopRow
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
	var alias string
	_ = tx.QueryRowContext(ctx, `SELECT alias FROM accounts WHERE id = ?`, accountID).Scan(&alias)
	if strings.TrimSpace(alias) == "" {
		alias = accountID
	}

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, gpu_type, cu_per_hour, created_at
		 FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = 'live' AND status IN ('running', 'warm', 'orphan')
		 ORDER BY id ASC`,
		accountID,
	)
	if err != nil {
		return 0, err
	}
	type observedNode struct {
		rateNode
		createdAt string
	}
	activeNodes := make([]observedNode, 0)
	for rows.Next() {
		var n observedNode
		if scanErr := rows.Scan(&n.ID, &n.GPUType, &n.CUPerHour, &n.createdAt); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		activeNodes = append(activeNodes, n)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}
	// 与燃速校准一致：同时有计费卡时，无卡会话不分摊官方实扣。
	billable := activeNodes[:0:0]
	for _, n := range activeNodes {
		if !colab.IsCPUAccelerator(n.GPUType) {
			billable = append(billable, n)
		}
	}
	if len(billable) > 0 {
		activeNodes = billable
	}

	type allocItem struct {
		nodeID          sql.NullString
		gpuType         string
		cu              float64
		rate            float64
		createdAt       string
		fromDelayedStop bool
		maxAllowed      float64
	}
	allocs := make([]allocItem, 0, max(1, len(activeNodes)))

	switch len(activeNodes) {
	case 1:
		n := activeNodes[0]
		rate := n.CUPerHour
		if rate <= 0 {
			rate = officialRate
		}
		gpu := n.GPUType
		if gpu == "" {
			gpu = "Colab-Cloud"
		}
		allocs = append(allocs, allocItem{nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu, cu: round4(deltaConsumed), rate: rate, createdAt: n.createdAt})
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
		stopExpr := poolNodeStopTimeColumnExpr(ctx, tx)
		var recentID, recentGPU, createdAt string
		var recentRate float64
		var candidateCount int
		from, okFrom := parseISOUTC(previousISO)
		to, okTo := parseISOUTC(nowISO)
		recentRows, qErr := tx.QueryContext(ctx, `SELECT id,gpu_type,cu_per_hour,created_at,`+stopExpr+` FROM pool_nodes WHERE account_id=? AND source_type='colab' AND mode='live'`, accountID)
		if qErr != nil {
			return 0, qErr
		}
		for recentRows.Next() {
			var id, gpu, created, stamp string
			var rate float64
			if err := recentRows.Scan(&id, &gpu, &rate, &created, &stamp); err != nil {
				recentRows.Close()
				return 0, err
			}
			if at, ok := parseISOUTC(stamp); ok && okFrom && okTo && !at.Before(from) && !at.After(to) {
				candidateCount++
				recentID, recentGPU, recentRate, createdAt = id, gpu, rate, created
			}
		}
		recentRows.Close()
		if err := recentRows.Err(); err != nil {
			return 0, err
		}
		if candidateCount == 1 {
			rate := officialRate
			if rate <= 0 {
				rate = recentRate
			}
			if recentGPU == "" {
				recentGPU = "Colab-Cloud"
			}
			allocs = append(allocs, allocItem{nodeID: sql.NullString{String: recentID, Valid: true}, gpuType: recentGPU, cu: round4(deltaConsumed), rate: rate, createdAt: createdAt})
		} else if candidateCount == 0 {
			// 本次观测区间未命中时回溯 72 小时停机保护窗。
			nowTime, okNow := parseISOUTC(nowISO)
			prevTime, okPrev := parseISOUTC(previousISO)
			if okNow && okPrev {
				fallbackCard, fbErr := lookupStoppedNodeForDelayedBillingTx(ctx, tx, accountID, prevTime, nowTime, deltaConsumed)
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
		} else {
			return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
		}
	default:
		weights := make([]float64, len(activeNodes))
		totalW := 0.0
		maxWeightIdx := 0
		for i, n := range activeNodes {
			w := n.CUPerHour
			if w <= 0 {
				w = colab.GetGPUSpec(n.GPUType).CUPerHour
			}
			if w <= 0 {
				w = 1.0
			}
			weights[i] = w
			totalW += w
			if w > weights[maxWeightIdx] {
				maxWeightIdx = i
			}
		}
		targetDelta := round4(deltaConsumed)
		parts := make([]float64, len(activeNodes))
		accSum := 0.0
		for i := range activeNodes {
			if i < len(activeNodes)-1 {
				parts[i] = round4(targetDelta * (weights[i] / totalW))
				accSum = round4(accSum + parts[i])
			} else {
				rem := round4(targetDelta - accSum)
				if rem < 0 {
					// 四位小数进位溢出时从最大分摊项精确扣回，保证非负且总和零误差。
					overflow := round4(-rem)
					maxIdx := 0
					for j := 1; j < i; j++ {
						if parts[j] > parts[maxIdx] {
							maxIdx = j
						}
					}
					parts[maxIdx] = round4(math.Max(0, parts[maxIdx]-overflow))
					reSum := 0.0
					for j := 0; j < i; j++ {
						reSum = round4(reSum + parts[j])
					}
					rem = round4(math.Max(0, targetDelta-reSum))
				}
				parts[i] = rem
			}
		}
		for i, n := range activeNodes {
			if parts[i] > 0.0001 {
				rate := n.CUPerHour
				if rate <= 0 {
					rate = weights[i]
				}
				gpu := n.GPUType
				if gpu == "" {
					gpu = "Colab-Cloud"
				}
				allocs = append(allocs, allocItem{nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu, cu: parts[i], rate: rate, createdAt: n.createdAt})
			}
		}
		if len(allocs) == 0 && targetDelta > 0 {
			n := activeNodes[maxWeightIdx]
			rate := n.CUPerHour
			if rate <= 0 {
				rate = weights[maxWeightIdx]
			}
			gpu := n.GPUType
			if gpu == "" {
				gpu = "Colab-Cloud"
			}
			allocs = append(allocs, allocItem{nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu, cu: targetDelta, rate: rate, createdAt: n.createdAt})
		}
	}

	now, _ := parseISOUTC(nowISO)
	previous, _ := parseISOUTC(previousISO)
	for _, a := range allocs {
		if a.fromDelayedStop {
			if a.rate <= 0 || a.cu > a.maxAllowed {
				return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
			}
			continue
		}
		start, known := parseISOUTC(a.createdAt)
		if !known || a.rate <= 0 || start.After(now) || (start.After(previous) &&
			a.cu > a.rate*(now.Sub(start)+balancePostingGrace).Hours()+LiveBalanceSyncLedgerMinDelta) {
			return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
		}
	}
	syncNote := fmt.Sprintf("%s（%.2f → %.2f CU），节点用量与时长按费率估算", LiveBalanceSyncLedgerNotePrefix, oldBal, newBal)
	loggedTotal := 0.0
	for _, a := range allocs {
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
			a.gpuType,
			estMin,
			cuVal,
			syncNote,
			debitISO,
		); err != nil {
			return 0, err
		}
		loggedTotal = round4(loggedTotal + cuVal)
	}
	return loggedTotal, nil
}

type settlementEntry struct {
	id, gpu string
	node    sql.NullString
	amount  float64
	at      time.Time
}

func settlementEntries(ctx context.Context, tx *sql.Tx, account string, start, end time.Time, positive, negative string) ([]settlementEntry, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,node_id,gpu_type,cu_consumed,created_at FROM ledger_records WHERE account_id=? AND mode='live'
 AND substr(trim(created_at),1,10) BETWEEN ? AND ?
 AND ((note LIKE ? AND cu_consumed>0) OR (note LIKE ? AND cu_consumed<0))`, account, start.UTC().AddDate(0, 0, -1).Format(time.DateOnly), end.UTC().AddDate(0, 0, 1).Format(time.DateOnly), positive+"%", negative+"%")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var entries []settlementEntry
	for rows.Next() {
		var e settlementEntry
		var raw string
		if err := rows.Scan(&e.id, &e.node, &e.gpu, &e.amount, &raw); err != nil {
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
