// 包 accounts 对齐供应商余额，分别记录可估算的节点用量和原因未知的账号余额调整。
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// Provider postings may be batched. Allow two default 15-minute sync cycles
// when checking plausibility; this tolerance is never charged as runtime.
const balancePostingGrace = 30 * time.Minute

// 同时兼容旧版同步审计的余额字段；缺失或未公开的余额不能当成 0。
type officialBalanceSnapshot struct {
	Amount      *float64 `json:"current_balance"`
	Unavailable bool     `json:"balance_unavailable,omitempty"`
	// nil 是没有边界证据的旧观测；空数组表示采样时确认该秒尚无停机估算。
	ObservedStopIDs []string `json:"observed_stop_ids"`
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
	target := round4(math.Max(0, liveBalance))
	nowISO := formatISOUTC(now)
	expiresISO := formatISOUTC(now.AddDate(0, 0, 90))
	loggedConsumed := 0.0

	batchCnt, observedStops, err := readBalanceSyncInputs(ctx, tx, accountID, nowISO)
	if err != nil {
		return 0, err
	}

	if batchCnt > 0 {
		curBal, _, _, err := syncAccountCUFromBatchesExec(ctx, tx, accountID, now)
		if err != nil {
			return 0, err
		}
		diff := round4(target - curBal)
		if diff > 0.0001 {
			// 正差额（如手动停机估算略超谷歌实际出账）优先回补最近被扣的未到期原批次，不延长到期日也不制造碎片批次；
			// 仅当全部未到期原批次补满至原授信额后仍有剩余正差额（真实新充值）时，才追加一笔 90 天增额批次。
			// 停机结算按估算值扣了批次并记了账，若谷歌此时还没出账，这里的正差额就是在回补那笔估算；
			// 只回补批次不冲销账单的话，等谷歌真正出账时会再按实扣记一笔，同一段用量记两次。
			if recordLedger {
				if err := offsetUnbilledSettlementsTx(ctx, tx, accountID, diff, nowISO); err != nil {
					return 0, err
				}
			}
			remToRestore, restoreErr := restoreDeductedBatchesTx(ctx, tx, accountID, diff, nowISO)
			if restoreErr != nil {
				return 0, restoreErr
			}
			if remToRestore > 0.0001 {
				if _, err := tx.ExecContext(
					ctx,
					`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
					 VALUES (?, ?, ?, ?, ?, ?, ?)`,
					"batch-"+uuid.NewString()[:10], accountID, remToRestore, remToRestore, nowISO, expiresISO, "谷歌官方余额增额同步",
				); err != nil {
					return 0, err
				}
			}
		} else if diff < -0.0001 {
			deltaConsumed := round4(curBal - target)
			if _, err := deductCUFIFOExec(ctx, tx, accountID, deltaConsumed, now); err != nil {
				return 0, err
			}
			if recordLedger && curBal > 0 && deltaConsumed > LiveBalanceSyncLedgerMinDelta {
				previous, err := previousBalanceObservation(ctx, tx, accountID)
				if err != nil {
					return 0, err
				}
				// PostgreSQL's legacy batch columns use single precision. Retain
				// the observed four-decimal amount when the batch differs only by
				// that exact conversion. Local grants and settlements still count.
				if !previous.at.IsZero() && curBal == round4(float64(float32(previous.balance))) {
					curBal = previous.balance
					deltaConsumed = round4(curBal - target)
				}
				elapsed := now.Sub(previous.at)
				rate := math.Max(previous.rate, officialRate)
				limit := rate*(elapsed+balancePostingGrace).Hours() + LiveBalanceSyncLedgerMinDelta
				if deltaConsumed > LiveBalanceSyncLedgerMinDelta && !previous.at.IsZero() && elapsed >= 0 && rate > 0 && deltaConsumed <= limit {
					loggedConsumed, err = writeBalanceSyncLedgerTx(ctx, tx, accountID, curBal, target, deltaConsumed, officialRate, nowISO, formatISOUTC(previous.at))
				} else if deltaConsumed > LiveBalanceSyncLedgerMinDelta {
					err = writeAccountBalanceAdjustment(ctx, tx, accountID, curBal, target, nowISO)
				}
				if err != nil {
					return 0, err
				}
			}
		}
	} else if target > 0 {
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
			"batch-"+uuid.NewString()[:10], accountID, target, target, nowISO, expiresISO, "谷歌官方首次同步余额",
		); err != nil {
			return 0, err
		}
	}

	snapshot, err := json.Marshal(officialBalanceSnapshot{Amount: &target, ObservedStopIDs: observedStops})
	if err != nil {
		return 0, err
	}

	if _, err := tx.ExecContext(
		ctx,
		`UPDATE accounts
		 SET cu_balance = ?, cu_total_granted = CASE WHEN cu_total_granted > ? THEN cu_total_granted ELSE ? END,
		     last_cu_observed_at = ?, last_cu_observed_balance = ?, last_cu_observed_rate = ?, last_cu_official_snapshot = ?, updated_at = ?
		 WHERE id = ?`,
		target, target, target, nowISO, target, officialRate, string(snapshot), nowISO, accountID,
	); err != nil {
		return 0, err
	}
	return loggedConsumed, nil
}

// 常规同步仍只进行原有的一次批次数查询，附带读取同一账号、本秒已经存在的停机估算编号。
// 当前事务只可能新增官方实扣、调整或冲回，这些都不是停机估算。
func readBalanceSyncInputs(ctx context.Context, tx *sql.Tx, accountID, nowISO string) (int, []string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT batches.n, stop.id
		FROM (SELECT COUNT(*) AS n FROM cu_batches WHERE account_id=?) batches
		LEFT JOIN ledger_records stop ON stop.mode='live' AND stop.created_at=? AND stop.account_id=? AND stop.note LIKE ?`,
		accountID, nowISO, accountID, settlementNotePrefix+"%")
	if err != nil {
		return 0, nil, err
	}
	defer rows.Close()
	var count int
	seen := []string{}
	for rows.Next() {
		var id sql.NullString
		if err := rows.Scan(&count, &id); err != nil {
			return 0, nil, err
		}
		if id.Valid {
			seen = append(seen, id.String)
		}
	}
	return count, seen, rows.Err()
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

// offsetUnbilledSettlementsTx 在余额同步出现正差额时，按上次余额观测之后、尚未冲回的停机估算金额写一条负消耗流水冲回，
// 冲回额不超过本次正差额。
func offsetUnbilledSettlementsTx(ctx context.Context, tx *sql.Tx, accountID string, positiveDiff float64, nowISO string) error {
	previous, err := previousBalanceObservation(ctx, tx, accountID)
	if err != nil || previous.at.IsZero() {
		return err
	}
	sinceISO := formatISOUTC(previous.at)
	query := `SELECT NULL, COALESCE(SUM(cu_consumed),0) FROM ledger_records
		WHERE account_id=? AND mode='live' AND created_at>? AND (note LIKE ? OR note LIKE ?)`
	args := []any{accountID, sinceISO, settlementNotePrefix + "%", settlementOffsetNotePrefix + "%"}
	seen := make(map[string]bool, len(previous.observedStopIDs))
	if previous.observedStopIDs != nil {
		// 同秒冲回与其观测一起提交。只需找出上次观测后才登记的同秒停机估算；
		// 已从账本清理的旧编号不会产生差额。
		query += ` UNION ALL SELECT id,cu_consumed FROM ledger_records
			WHERE account_id=? AND mode='live' AND created_at=? AND note LIKE ?`
		args = append(args, accountID, sinceISO, settlementNotePrefix+"%")
		for _, id := range previous.observedStopIDs {
			seen[id] = true
		}
	}
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var pending float64
	for rows.Next() {
		var id sql.NullString
		var cu float64
		if err := rows.Scan(&id, &cu); err != nil {
			return err
		}
		if !id.Valid || !seen[id.String] {
			pending += cu
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	amount := round4(math.Min(positiveDiff, pending))
	if amount <= LiveBalanceSyncLedgerMinDelta {
		return nil
	}
	note := fmt.Sprintf("%s（谷歌尚未出账，余额同步回补 %.4f CU）", settlementOffsetNotePrefix, amount)
	_, err = tx.ExecContext(ctx, `INSERT INTO ledger_records
		(id, account_id, account_alias, node_id, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
		SELECT ?, id, alias, NULL, '', 0, ?, 0, 'live', ?, ? FROM accounts WHERE id = ?`,
		"led-"+uuid.NewString()[:10], -amount, note, nowISO, accountID)
	return err
}

// restoreDeductedBatchesTx 按 FIFO 扣减的精确逆序（到期日降序）优先回补最近被扣的未到期原批次至最高原授信额度，
// 返回回补全部原批次后仍剩余的真实新增充值额度。
func restoreDeductedBatchesTx(ctx context.Context, tx *sql.Tx, accountID string, positiveDiff float64, nowISO string) (float64, error) {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, granted_cu, remaining_cu
		 FROM cu_batches
		 WHERE account_id = ? AND expires_at > ? AND remaining_cu < granted_cu
		 ORDER BY expires_at DESC, granted_at DESC`,
		accountID, nowISO,
	)
	if err != nil {
		return 0, err
	}
	type restorableBatch struct {
		id        string
		granted   float64
		remaining float64
	}
	candidates := make([]restorableBatch, 0)
	for rows.Next() {
		var b restorableBatch
		if scanErr := rows.Scan(&b.id, &b.granted, &b.remaining); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		candidates = append(candidates, b)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	left := round4(positiveDiff)
	for _, b := range candidates {
		if left <= 0.00001 {
			break
		}
		headroom := round4(math.Max(0, b.granted-b.remaining))
		if headroom <= 0.00001 {
			continue
		}
		add := math.Min(headroom, left)
		nextRem := round4(math.Min(b.granted, b.remaining+add))
		if _, execErr := tx.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu = ? WHERE id = ?`, nextRem, b.id); execErr != nil {
			return 0, execErr
		}
		left = round4(math.Max(0, left-add))
	}
	return left, nil
}

func writeBalanceSyncLedgerTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	oldBal, newBal, deltaConsumed, officialRate float64,
	nowISO, previousISO string,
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

	type allocItem struct {
		nodeID    sql.NullString
		gpuType   string
		cu        float64
		rate      float64
		createdAt string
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
		allocs = append(allocs, allocItem{nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu, cu: deltaConsumed, rate: rate, createdAt: n.createdAt})
	case 0:
		var recentID, recentGPU, createdAt string
		var recentRate float64
		var candidateCount int
		scanErr := tx.QueryRowContext(
			ctx,
			`SELECT id, gpu_type, cu_per_hour, created_at, COUNT(*) OVER ()
			 FROM pool_nodes
			 WHERE account_id = ? AND source_type = 'colab' AND mode = 'live' AND updated_at >= ? AND updated_at <= ?
			 ORDER BY updated_at DESC
			 LIMIT 1`,
			accountID, previousISO, nowISO,
		).Scan(&recentID, &recentGPU, &recentRate, &createdAt, &candidateCount)
		if scanErr == nil && candidateCount == 1 {
			rate := officialRate
			if rate <= 0 {
				rate = recentRate
			}
			if recentGPU == "" {
				recentGPU = "Colab-Cloud"
			}
			allocs = append(allocs, allocItem{nodeID: sql.NullString{String: recentID, Valid: true}, gpuType: recentGPU, cu: deltaConsumed, rate: rate, createdAt: createdAt})
		} else if scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
			return 0, scanErr
		} else {
			return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
		}
	default:
		weights := make([]float64, len(activeNodes))
		totalW := 0.0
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
		}
		accSum := 0.0
		for i, n := range activeNodes {
			var part float64
			if i < len(activeNodes)-1 {
				part = round4(deltaConsumed * (weights[i] / totalW))
				accSum = round4(accSum + part)
			} else {
				part = round4(math.Max(0, deltaConsumed-accSum))
			}
			if part > 0.0001 {
				rate := n.CUPerHour
				if rate <= 0 {
					rate = weights[i]
				}
				gpu := n.GPUType
				if gpu == "" {
					gpu = "Colab-Cloud"
				}
				allocs = append(allocs, allocItem{nodeID: sql.NullString{String: n.ID, Valid: true}, gpuType: gpu, cu: part, rate: rate, createdAt: n.createdAt})
			}
		}
	}

	now, _ := parseISOUTC(nowISO)
	previous, _ := parseISOUTC(previousISO)
	for _, a := range allocs {
		start, known := parseISOUTC(a.createdAt)
		if !known || a.rate <= 0 || start.After(now) || (start.After(previous) &&
			a.cu > a.rate*(now.Sub(start)+balancePostingGrace).Hours()+LiveBalanceSyncLedgerMinDelta) {
			return 0, writeAccountBalanceAdjustment(ctx, tx, accountID, oldBal, newBal, nowISO)
		}
	}
	syncNote := fmt.Sprintf("%s（%.2f → %.2f CU），节点用量与时长按费率估算", LiveBalanceSyncLedgerNotePrefix, oldBal, newBal)
	for _, a := range allocs {
		estMin := 0.0
		if a.rate > 0.01 {
			estMin = round2(math.Min(1440.0, math.Max(1.0, (a.cu/a.rate)*60.0)))
		}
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
			round4(a.cu),
			syncNote,
			nowISO,
		); err != nil {
			return 0, err
		}
	}
	return deltaConsumed, nil
}
