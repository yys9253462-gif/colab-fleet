// 本文件实现算力节点停机防双重记账结算、90 天批次 FIFO 扣减、账号燃烧率重算与同事务级联下线部署。
package pool

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// SettlementPlan 描述一次停机释放前计算出的防重扣结算方案。
type SettlementPlan struct {
	SettledCU       float64
	SettledMinutes  float64
	AlreadySyncedCU float64
	DedupSkipped    bool
}

// parseISOUTC 解析统一 UTC ISO 时间文本，兼容标准 RFC3339 与带小数秒格式。
func parseISOUTC(raw string) (time.Time, bool) {
	if raw == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05Z",
		"2006-01-02 15:04:05",
	} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ComputeStopSettlement 执行防双重记账结算计算：
// 在 live 模式下按会话时间窗扣减已入账的「谷歌官方账单余额同步实扣」流水，仅结算未同步尾差（尾差 <= 0.005 CU 跳过记账）。
func ComputeStopSettlement(
	ctx context.Context,
	tx *sql.Tx,
	accountID string,
	nodeID string,
	mode string,
	cuPerHour float64,
	createdAtISO string,
	now time.Time,
) (SettlementPlan, error) {
	if cuPerHour <= 0 || accountID == "" {
		return SettlementPlan{}, nil
	}

	nowUTC := now.UTC()
	createdAt, hasCreated := parseISOUTC(createdAtISO)

	var elapsedMin float64
	if hasCreated {
		elapsedMin = math.Max(1.0, nowUTC.Sub(createdAt).Minutes())
		if elapsedMin > 4320.0 {
			elapsedMin = 4320.0
		}
	} else {
		elapsedMin = 1.0
	}
	estimatedCU := RoundFloat((elapsedMin/60.0)*cuPerHour, 4)

	// simulation 模式不存在谷歌官方余额同步实扣，直接按估算值全额结算。
	if mode != string(core.ModeLive) {
		return SettlementPlan{
			SettledCU:      estimatedCU,
			SettledMinutes: RoundFloat(elapsedMin, 2),
		}, nil
	}

	// 会话起算点回退 2 分钟时钟容差，最远回溯不超过 72 小时。
	sinceTime := nowUTC.Add(-72 * time.Hour)
	if hasCreated {
		candidate := createdAt.Add(-2 * time.Minute)
		if candidate.After(sinceTime) {
			sinceTime = candidate
		}
	}
	sinceISO := sinceTime.Format("2006-01-02T15:04:05Z")

	// The reconciled balance already incorporates the entire interval up to an
	// unexplained adjustment. Its GPU share is unknown. Estimate only the tail.
	var adjustment sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT MAX(created_at) FROM ledger_records
		WHERE account_id=? AND mode='live' AND balance_adjustment_cu <> 0
		  AND created_at >= ? AND created_at <= ?`,
		accountID, sinceISO, nowUTC.Format(time.RFC3339)).Scan(&adjustment); err != nil {
		return SettlementPlan{}, err
	}
	if at, valid := parseISOUTC(adjustment.String); valid && (!hasCreated || !at.Before(createdAt)) {
		elapsedMin = math.Min(4320, math.Max(0, nowUTC.Sub(at).Minutes()))
		estimatedCU = RoundFloat(elapsedMin*cuPerHour/60, 4)
	} else {
		adjustment = sql.NullString{}
	}
	var alreadySynced float64
	err := tx.QueryRowContext(
		ctx,
		`SELECT COALESCE(SUM(cu_consumed), 0.0)
		 FROM ledger_records
		 WHERE account_id = ?
		   AND mode = 'live'
		   AND note LIKE ?
		   AND created_at >= ?
		   AND (?='' OR created_at > ?)
		   AND (node_id = ? OR node_id IS NULL)`,
		accountID,
		LiveBalanceSyncLedgerNotePrefix+"%",
		sinceISO,
		adjustment.String,
		adjustment.String,
		nodeID,
	).Scan(&alreadySynced)
	if err != nil {
		return SettlementPlan{}, fmt.Errorf("查询已同步官方实扣流水失败: %w", err)
	}
	alreadySynced = RoundFloat(alreadySynced, 4)

	// 本会话窗口内尚无官方余额同步实扣流水：全额入账。
	if alreadySynced <= 0.0001 {
		return SettlementPlan{
			SettledCU:       estimatedCU,
			SettledMinutes:  RoundFloat(elapsedMin, 2),
			AlreadySyncedCU: 0,
		}, nil
	}

	// 已有官方余额同步实扣：以全会话理论消耗扣除已同步部分，仅补记未同步尾差并用 2 小时封顶。
	rawTail := RoundFloat(math.Max(0.0, estimatedCU-alreadySynced), 4)
	maxTail := RoundFloat(2.0*cuPerHour, 4)
	tailCU := math.Min(rawTail, maxTail)

	if tailCU <= LiveBalanceSyncLedgerMinDelta {
		return SettlementPlan{
			SettledCU:       0,
			SettledMinutes:  0,
			AlreadySyncedCU: alreadySynced,
			DedupSkipped:    true,
		}, nil
	}

	tailMinutes := RoundFloat(math.Min(120.0, math.Max(1.0, (tailCU/cuPerHour)*60.0)), 2)
	return SettlementPlan{
		SettledCU:       tailCU,
		SettledMinutes:  tailMinutes,
		AlreadySyncedCU: alreadySynced,
		DedupSkipped:    false,
	}, nil
}

// DeductAccountCUBatchesInTx 按 90 天先到期先扣（FIFO）顺序扣减有效批次并同步 accounts.cu_balance。
// 若账号存在批次记录（哪怕全部已过期），会先就地归零已过期残批再汇总有效余额，绝不滑入「无批次直扣」分支导致过期余额复活。
func DeductAccountCUBatchesInTx(ctx context.Context, tx *sql.Tx, accountID string, consumedCU float64, nowISO string) error {
	if accountID == "" || consumedCU <= 0 {
		return nil
	}

	nowTime, hasNow := parseISOUTC(nowISO)
	if !hasNow {
		nowTime = time.Now().UTC()
		nowISO = nowTime.Format("2006-01-02T15:04:05Z")
	}

	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, remaining_cu, expires_at
		 FROM cu_batches
		 WHERE account_id = ?
		 ORDER BY expires_at ASC, granted_at ASC, id ASC`,
		accountID,
	)
	if err != nil {
		return fmt.Errorf("查询账号算力批次失败: %w", err)
	}
	type batchItem struct {
		id        string
		rem       float64
		expiresAt string
		normExp   string
		expired   bool
	}
	var allBatches []batchItem
	for rows.Next() {
		var b batchItem
		if scanErr := rows.Scan(&b.id, &b.rem, &b.expiresAt); scanErr != nil {
			_ = rows.Close()
			return scanErr
		}
		if expTime, ok := parseISOUTC(b.expiresAt); ok {
			b.normExp = expTime.Format("2006-01-02T15:04:05Z")
			b.expired = !expTime.After(nowTime)
		} else {
			b.normExp = b.expiresAt
			b.expired = b.expiresAt <= nowISO
		}
		allBatches = append(allBatches, b)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return closeErr
	}
	if rErr := rows.Err(); rErr != nil {
		return rErr
	}

	if len(allBatches) > 0 {
		// 先对所有已过期未归零残批执行归零结算，并统一规范化历史非标准空格时间戳。
		activeBatches := make([]batchItem, 0, len(allBatches))
		for _, b := range allBatches {
			if b.normExp != b.expiresAt {
				if _, execErr := tx.ExecContext(ctx, `UPDATE cu_batches SET expires_at = ? WHERE id = ?`, b.normExp, b.id); execErr != nil {
					return execErr
				}
			}
			if b.expired {
				if b.rem > 0 {
					if _, execErr := tx.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu = 0.0 WHERE id = ?`, b.id); execErr != nil {
						return execErr
					}
				}
				continue
			}
			if b.rem > 0 {
				activeBatches = append(activeBatches, b)
			}
		}

		need := consumedCU
		totalRem := 0.0
		for _, b := range activeBatches {
			nextRem := b.rem
			if need > 0.00001 {
				take := math.Min(b.rem, need)
				nextRem = RoundFloat(math.Max(0.0, b.rem-take), 4)
				if _, execErr := tx.ExecContext(
					ctx,
					`UPDATE cu_batches SET remaining_cu = ? WHERE id = ?`,
					nextRem, b.id,
				); execErr != nil {
					return execErr
				}
				need = RoundFloat(math.Max(0.0, need-take), 4)
			}
			totalRem += nextRem
		}

		_, err = tx.ExecContext(
			ctx,
			`UPDATE accounts SET cu_balance = ?, updated_at = ? WHERE id = ?`,
			RoundFloat(math.Max(0.0, totalRem), 4), nowISO, accountID,
		)
		return err
	}

	// 仅在账号完全无批次记录时直接扣减裸余额并下限夹紧至 0。
	var curBal float64
	if err := tx.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = ?`, accountID).Scan(&curBal); err != nil {
		return err
	}
	nextBal := RoundFloat(math.Max(0.0, curBal-RoundFloat(consumedCU, 4)), 4)
	_, err = tx.ExecContext(
		ctx,
		`UPDATE accounts SET cu_balance = ?, updated_at = ? WHERE id = ?`,
		nextBal, nowISO, accountID,
	)
	return err
}

// WriteLedgerRecordInTx 在给定事务中写入一条算力消耗流水记录。
func WriteLedgerRecordInTx(
	ctx context.Context,
	tx *sql.Tx,
	accountID, accountAlias, nodeID, gpuType, mode, note string,
	durationMin, cuConsumed float64,
	nowISO string,
) error {
	id := "led-" + uuid.NewString()[:12]
	var accArg any
	if accountID != "" {
		accArg = accountID
	}
	var nodeArg any
	if nodeID != "" {
		nodeArg = nodeID
	}
	_, err := tx.ExecContext(
		ctx,
		`INSERT INTO ledger_records (
			id, account_id, account_alias, node_id, gpu_type,
			duration_minutes, cu_consumed, mode, note, created_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		id, accArg, accountAlias, nodeArg, gpuType,
		RoundFloat(durationMin, 2), RoundFloat(cuConsumed, 4), mode, note, nowISO,
	)
	return err
}

// RecalculateAccountBurnRateInTx 在给定事务内重新汇总账号下所有活跃计费显卡的小时燃烧速率。
func RecalculateAccountBurnRateInTx(ctx context.Context, tx *sql.Tx, accountID, mode, nowISO string) error {
	if accountID == "" {
		return nil
	}
	var burnRate float64
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COALESCE(SUM(cu_per_hour), 0.0)
		 FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = ?
		   AND status IN ('running', 'warm', 'orphan')`,
		accountID, mode,
	).Scan(&burnRate); err != nil {
		return err
	}
	_, err := tx.ExecContext(
		ctx,
		`UPDATE accounts SET burn_rate_per_hour = ?, updated_at = ? WHERE id = ?`,
		RoundFloat(burnRate, 4), nowISO, accountID,
	)
	return err
}

// CascadeStopNodeDeploymentsInTx 同事务将绑定该节点的全部活跃占位模型部署（覆盖六态）级联置为 stopped，
// 并定向停用这些部署绑定的专属网关密钥（确认无其他活跃部署复用，绝不误伤手工通用密钥）。
func CascadeStopNodeDeploymentsInTx(ctx context.Context, tx *sql.Tx, nodeID, reason, nowISO string) (int, error) {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT id, logs_json, COALESCE(api_key_id, '')
		 FROM recipe_deployments
		 WHERE node_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`,
		nodeID,
	)
	if err != nil {
		return 0, fmt.Errorf("查询关联推理部署失败: %w", err)
	}
	type depRow struct {
		id       string
		logsJSON string
		apiKeyID string
	}
	var deps []depRow
	for rows.Next() {
		var d depRow
		if scanErr := rows.Scan(&d.id, &d.logsJSON, &d.apiKeyID); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		deps = append(deps, d)
	}
	_ = rows.Close()

	if len(deps) == 0 {
		return 0, nil
	}

	appendLine := fmt.Sprintf("[%s] 所属显卡节点已停机下线（%s），模型推理服务已同事务级联停止", nowISO, reason)
	seenKeys := make(map[string]struct{}, len(deps))
	for _, d := range deps {
		var logs []string
		_ = json.Unmarshal([]byte(d.logsJSON), &logs)
		logs = append(logs, appendLine)
		if len(logs) > 50 {
			logs = logs[len(logs)-50:]
		}
		rawLogs, _ := json.Marshal(logs)
		if _, execErr := tx.ExecContext(
			ctx,
			`UPDATE recipe_deployments SET status = 'stopped', logs_json = ? WHERE id = ?`,
			string(rawLogs), d.id,
		); execErr != nil {
			return 0, execErr
		}
		if keyID := strings.TrimSpace(d.apiKeyID); keyID != "" {
			seenKeys[keyID] = struct{}{}
		}
	}

	// 同事务定向停用已无其他活跃部署引用的专属网关密钥（recipe_deployments.api_key_id 仅存自动签发绑定密钥，不伤手工通用密钥）。
	for keyID := range seenKeys {
		if _, keyErr := tx.ExecContext(
			ctx,
			`UPDATE gateway_keys
			 SET enabled = 0
			 WHERE id = ? AND enabled = 1
			   AND NOT EXISTS (
			     SELECT 1 FROM recipe_deployments
			     WHERE api_key_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)
			   )`,
			keyID, keyID,
		); keyErr != nil {
			return 0, fmt.Errorf("级联停用部署专属网关密钥失败: %w", keyErr)
		}
	}
	return len(deps), nil
}

// writeAuditInTx 在同一事务或独立连接中写入操作审计日志。
func writeAuditInTx(ctx context.Context, execer interface {
	ExecContext(context.Context, string, ...any) (sql.Result, error)
}, actor, action, resource, status, detail string, meta map[string]any, nowISO string) error {
	if actor == "" {
		actor = "admin"
	}
	if status == "" {
		status = "ok"
	}
	metaRaw := "{}"
	if meta != nil {
		if b, err := json.Marshal(meta); err == nil {
			metaRaw = string(b)
		}
	}
	_, err := execer.ExecContext(
		ctx,
		`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		"aud-"+uuid.NewString()[:12], actor, action, resource, status, detail, metaRaw, nowISO,
	)
	return err
}
