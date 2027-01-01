// 本文件实现算力节点停机防双重记账结算、90 天批次 FIFO 扣减、账号燃烧率重算与同事务级联下线部署。
package pool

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
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/deployments"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// SettlementPlan 描述一次停机释放前计算出的防重扣结算方案。
type SettlementPlan struct {
	SettledCU       float64
	SettledMinutes  float64
	AlreadySyncedCU float64
	DedupSkipped    bool
	// UncoveredCU 是实机估算超过可用余额、批次未能扣到的部分。它不计入账本已扣，留待官方同步对账。
	UncoveredCU float64
}

// parseISOUTC 解析统一 UTC ISO 时间文本，兼容标准 RFC3339 与带小数秒格式。
func parseISOUTC(raw string) (time.Time, bool) {
	return core.ParseUTCTimestamp(raw)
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

	// 与本地登记时间同源的流水只抵扣本次会话，不能覆盖前一张卡。
	sinceTime := nowUTC.Add(-72 * time.Hour)
	if hasCreated {
		candidate := createdAt
		if candidate.After(sinceTime) {
			sinceTime = candidate
		}
	}
	charges, adjustment, err := cu.StopCharges(ctx, tx, accountID, nodeID, LiveBalanceSyncLedgerNotePrefix, sinceTime, nowUTC)
	if err != nil {
		return SettlementPlan{}, err
	}
	if !adjustment.IsZero() {
		elapsedMin = math.Min(4320, math.Max(0, nowUTC.Sub(adjustment).Minutes()))
		estimatedCU = RoundFloat(elapsedMin*cuPerHour/60, 4)
	}
	var alreadySynced float64
	var lastChargeAt time.Time
	for _, c := range charges {
		if !adjustment.IsZero() && !c.At.After(adjustment) {
			continue
		}
		alreadySynced += c.Amount * cuPerHour / (cuPerHour + c.OtherRates)
		if c.At.After(lastChargeAt) {
			lastChargeAt = c.At
		}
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

	// 读取后台官方账单对账间隔（默认 900 秒）：若用户配置了高频轮询（<=300 秒）且最近 10 分钟内已有官方实扣，
	// 则停机后留出 10 分钟静默等待官方 5 分钟计费步阶落账，不凭空白估。
	reconcileSec := 900
	var rawReconcile string
	if err := tx.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'billing_reconcile_interval_seconds'`).Scan(&rawReconcile); err == nil {
		var parsedSec int
		if json.Unmarshal([]byte(rawReconcile), &parsedSec) == nil && parsedSec > 0 {
			reconcileSec = parsedSec
		}
	}
	if reconcileSec > 0 && reconcileSec <= 300 && !lastChargeAt.IsZero() && nowUTC.Sub(lastChargeAt) <= 10*time.Minute {
		return SettlementPlan{
			SettledCU:       0,
			SettledMinutes:  0,
			AlreadySyncedCU: alreadySynced,
			DedupSkipped:    true,
		}, nil
	}

	// 已有官方余额同步实扣：仅估算「上次官方扣费至今」窗口尾差，并与全会话未同步差额取小，
	// 严禁按全生命周期墙钟倒扣导致豁免期被白估，同时解除旧 2 小时硬封顶避免长断网漏算。
	rawTail := RoundFloat(math.Max(0.0, estimatedCU-alreadySynced), 4)
	tailCU := rawTail
	if !lastChargeAt.IsZero() {
		windowMin := math.Min(4320.0, math.Max(0.0, nowUTC.Sub(lastChargeAt).Minutes()))
		windowCap := RoundFloat((windowMin/60.0)*cuPerHour, 4)
		tailCU = math.Min(rawTail, windowCap)
	}

	if tailCU <= LiveBalanceSyncLedgerMinDelta {
		return SettlementPlan{
			SettledCU:       0,
			SettledMinutes:  0,
			AlreadySyncedCU: alreadySynced,
			DedupSkipped:    true,
		}, nil
	}

	tailMinutes := RoundFloat(math.Min(4320.0, math.Max(1.0, (tailCU/cuPerHour)*60.0)), 2)
	return SettlementPlan{
		SettledCU:       tailCU,
		SettledMinutes:  tailMinutes,
		AlreadySyncedCU: alreadySynced,
		DedupSkipped:    false,
	}, nil
}

// settleCloudNodeStopInTx 在已赢得 status<>'stopped' -> 'stopped' 状态跃迁的同一事务内完成云卡停机估算结算、
// 账本流水落库与实机 90 天批次 FIFO 扣减，供 StopNode、保活 SessionGone、ReconcileNode 与失联复核共用，杜绝并发漏结算。
func settleCloudNodeStopInTx(
	ctx context.Context,
	tx *sql.Tx,
	dialect db.Dialect,
	nodeID, accountID, accountAlias, nodeName, gpuType, mode string,
	cuPerHour float64,
	createdAtISO, reason string,
	now time.Time,
) (SettlementPlan, error) {
	cleanAccountID := strings.TrimSpace(accountID)
	if cleanAccountID == "" || cuPerHour <= 0 {
		return SettlementPlan{}, nil
	}
	alias := strings.TrimSpace(accountAlias)
	if dialect == db.DialectPostgres && mode == string(core.ModeLive) {
		// PostgreSQL 读已提交下停机结算"先读批次后整体写回"会与同账号并发停机或余额同步互相覆盖，先按账号行锁串行。
		var dbAlias string
		err := tx.QueryRowContext(ctx, "SELECT COALESCE(alias, '') FROM accounts WHERE id = ? FOR UPDATE", cleanAccountID).Scan(&dbAlias)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SettlementPlan{}, err
		}
		if alias == "" {
			alias = strings.TrimSpace(dbAlias)
		}
	} else if alias == "" {
		var dbAlias string
		if err := tx.QueryRowContext(ctx, "SELECT COALESCE(alias, '') FROM accounts WHERE id = ?", cleanAccountID).Scan(&dbAlias); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return SettlementPlan{}, err
		}
		alias = strings.TrimSpace(dbAlias)
	}

	plan, err := ComputeStopSettlement(ctx, tx, cleanAccountID, nodeID, mode, cuPerHour, createdAtISO, now)
	if err != nil {
		return SettlementPlan{}, err
	}
	nowISO := now.UTC().Format("2006-01-02T15:04:05Z")
	if plan.SettledCU > 0 && !plan.DedupSkipped {
		cleanReason := strings.TrimSpace(reason)
		if cleanReason == "" {
			cleanReason = "停机结算"
		}
		note := fmt.Sprintf("节点停机估算补记：%s（%s）", nodeName, cleanReason)
		if plan.AlreadySyncedCU > 0 {
			note = fmt.Sprintf("节点停机估算尾差补记（已扣除同步流水 %.4f CU）：%s", plan.AlreadySyncedCU, cleanReason)
		}
		// 仅实机模式扣减真实账号的 90 天算力批次与余额，严禁演练模式动用真实账务。
		// 先扣批次再记账：余额最多扣到零，账本只能记录实际扣到的数额，否则残差会永久留在本地账本。
		if mode == string(core.ModeLive) {
			// 账本按秒记录，批次是否到期必须按本次结算的完整时刻判断。
			applied, err := deductAccountCUBatchesAppliedInTx(ctx, tx, cleanAccountID, plan.SettledCU, now.UTC().Format(time.RFC3339Nano))
			if err != nil {
				return SettlementPlan{}, err
			}
			if uncovered := RoundFloat(plan.SettledCU-applied, 4); uncovered > 0 {
				plan.UncoveredCU = uncovered
				if applied > 0 {
					plan.SettledMinutes = RoundFloat(plan.SettledMinutes*applied/plan.SettledCU, 2)
				} else {
					plan.SettledMinutes = 0
				}
				plan.SettledCU = applied
				note += fmt.Sprintf("；余额不足，另有 %.4f CU 估算未扣，待官方同步对账", uncovered)
			}
		}
		if plan.SettledCU > 0 {
			canonicalGPU := strings.TrimSpace(gpuType)
			if spec, ok := colab.LookupGPUSpec(canonicalGPU); ok && spec.Label != "" {
				canonicalGPU = spec.Label
			} else if norm := colab.CanonicalGPUTier(canonicalGPU); norm != "" {
				canonicalGPU = norm
			}
			if err := WriteLedgerRecordInTx(
				ctx, tx, cleanAccountID, alias, nodeID, canonicalGPU, mode, note,
				plan.SettledMinutes, plan.SettledCU, nowISO,
			); err != nil {
				return SettlementPlan{}, err
			}
		}
	}
	return plan, nil
}

// advanceAccountSyncRevisionInTx 在已持有账号行锁（先 accounts 后 pool_nodes）的事务内
// 同步推进 accounts.sync_revision 与 accounts.sync_applied_revision，阻断早先发起的在途慢扫描或旧同步
// 将刚停机或已物理清除的云卡重建入池并引发二次扣账。返回推进前后的 sync_applied_revision。
func advanceAccountSyncRevisionInTx(ctx context.Context, tx *sql.Tx, accountID string) (prevApplied, nextApplied int64, err error) {
	cleanAcc := strings.TrimSpace(accountID)
	if cleanAcc == "" {
		return 0, 0, nil
	}
	var syncRev int64
	err = tx.QueryRowContext(ctx, `SELECT sync_revision, sync_applied_revision FROM accounts WHERE id = ?`, cleanAcc).Scan(&syncRev, &prevApplied)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, 0, nil
	}
	if err != nil {
		return 0, 0, err
	}
	nextApplied = syncRev
	if prevApplied > nextApplied {
		nextApplied = prevApplied
	}
	nextApplied++
	if _, err := tx.ExecContext(ctx, `UPDATE accounts SET sync_revision = ?, sync_applied_revision = ? WHERE id = ?`, nextApplied, nextApplied, cleanAcc); err != nil {
		return 0, 0, err
	}
	return prevApplied, nextApplied, nil
}

type stoppedEndpointAuditMeta struct {
	AccountID       string `json:"account_id"`
	ColabEndpoint   string `json:"colab_endpoint"`
	Mode            string `json:"mode"`
	StoppedAt       string `json:"stopped_at"`
	VerifiedStopped bool   `json:"verified_stopped"`
}

// hasStoppedEndpointAtOrAfter 判断同账号同模式同端点是否存在已确认停机且停机时刻不早于 start 的留痕记录，
// 同时核查 pool_nodes 在表停机行与 audit_logs 持久化停机/清理审计，防止用户手动清除 72 小时留痕后
// 慢扫描重建已停机节点或旧会话开卡时间回拨污染新卡。
func hasStoppedEndpointAtOrAfter(
	ctx context.Context,
	q interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	},
	accountID, mode, endpoint string,
	start time.Time,
) (bool, error) {
	cleanAcc := strings.TrimSpace(accountID)
	cleanEp := strings.TrimSpace(endpoint)
	if cleanAcc == "" || cleanEp == "" {
		return false, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT COALESCE(NULLIF(stopped_at, ''), updated_at) FROM pool_nodes
		WHERE source_type = 'colab' AND account_id = ? AND mode = ?
		  AND TRIM(COALESCE(colab_endpoint, '')) = ?
		  AND status = 'stopped' AND verified_stopped = 1`,
		cleanAcc, mode, cleanEp)
	if err != nil {
		return false, err
	}
	startUTC := start.UTC()
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			_ = rows.Close()
			return false, err
		}
		if stoppedAt, ok := parseISOUTC(strings.TrimSpace(raw)); ok && !stoppedAt.Before(startUTC) {
			_ = rows.Close()
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return false, err
	}
	_ = rows.Close()

	// 兜底核查 audit_logs 中持久化的已确认停机与停机留痕清理证据（pool_nodes 留痕行被手动清除或未登记云卡经自动核对停机后依然生效）。
	// 使用 10 位日期下界（提前 1 天）并转义 LIKE 通配符，避免空格/时区文本漏查、通配误命中及硬编码 LIMIT 50 截断。
	auditSince := startUTC.Add(-24 * time.Hour).Format("2006-01-02")
	auditRows, err := q.QueryContext(ctx, `SELECT COALESCE(metadata_json, ''), created_at FROM audit_logs
		WHERE action IN ('pool.node_stopped', 'pool.node_reconciled', 'pool.node_vanished', 'pool.keep_alive_session_gone', 'pool.node_deleted', 'pool.cloud_verify_stopped')
		  AND created_at >= ?
		  AND metadata_json LIKE ? ESCAPE '\'
		  AND metadata_json LIKE ? ESCAPE '\'
		ORDER BY created_at DESC LIMIT 1000`,
		auditSince, `%"account_id":"`+escapeSQLLike(cleanAcc)+`"%`, `%"colab_endpoint":"`+escapeSQLLike(cleanEp)+`"%`)
	if err != nil {
		return false, err
	}
	defer auditRows.Close()
	for auditRows.Next() {
		var rawMeta, auditCreated string
		if err := auditRows.Scan(&rawMeta, &auditCreated); err != nil {
			return false, err
		}
		var meta stoppedEndpointAuditMeta
		if json.Unmarshal([]byte(rawMeta), &meta) != nil {
			continue
		}
		if !meta.VerifiedStopped || strings.TrimSpace(meta.AccountID) != cleanAcc ||
			strings.TrimSpace(meta.Mode) != mode || strings.TrimSpace(meta.ColabEndpoint) != cleanEp {
			continue
		}
		stopRaw := strings.TrimSpace(meta.StoppedAt)
		if stopRaw == "" {
			stopRaw = strings.TrimSpace(auditCreated)
		}
		if stoppedAt, ok := parseISOUTC(stopRaw); ok && !stoppedAt.Before(startUTC) {
			return true, nil
		}
	}
	return false, auditRows.Err()
}

// DeductAccountCUBatchesInTx 按 90 天先到期先扣（FIFO）顺序扣减有效批次并同步 accounts.cu_balance。
// 若账号存在批次记录（哪怕全部已过期），会先就地归零已过期残批再汇总有效余额，绝不滑入「无批次直扣」分支导致过期余额复活。
func DeductAccountCUBatchesInTx(ctx context.Context, tx *sql.Tx, accountID string, consumedCU float64, nowISO string) error {
	if accountID == "" || consumedCU <= 0 {
		return nil
	}

	nowTime, ok := core.ParseUTCTimestamp(nowISO)
	if !ok {
		nowTime = time.Now().UTC()
	}
	_, _, _, err := cu.Settle(ctx, tx, accountID, consumedCU, nowTime)
	return err
}

// deductAccountCUBatchesAppliedInTx 与 DeductAccountCUBatchesInTx 相同，额外返回批次实际扣减额。
func deductAccountCUBatchesAppliedInTx(ctx context.Context, tx *sql.Tx, accountID string, consumedCU float64, nowISO string) (float64, error) {
	if accountID == "" || consumedCU <= 0 {
		return 0, nil
	}
	nowTime, ok := core.ParseUTCTimestamp(nowISO)
	if !ok {
		nowTime = time.Now().UTC()
	}
	_, _, _, applied, err := cu.SettleApplied(ctx, tx, accountID, consumedCU, nowTime)
	return applied, err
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

// RecalculateAccountBurnRateInTx 在给定事务内重新汇总账号下所有实机活跃计费显卡的小时燃烧速率。
// 演练模式严禁写回共享的 accounts.burn_rate_per_hour，防止虚拟演练污染实机燃烧率与续航估算。
func RecalculateAccountBurnRateInTx(ctx context.Context, tx *sql.Tx, accountID, mode, nowISO string) error {
	if accountID == "" || mode != string(core.ModeLive) {
		return nil
	}
	var burnRate float64
	if err := tx.QueryRowContext(
		ctx,
		`SELECT COALESCE(SUM(cu_per_hour), 0.0)
		 FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = ?
		   AND (status IN ('running', 'warm', 'orphan') OR (status='stopped' AND verified_stopped=0))`,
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
		`SELECT id, logs_json FROM recipe_deployments
		 WHERE node_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`,
		nodeID,
	)
	if err != nil {
		return 0, fmt.Errorf("查询关联推理部署失败: %w", err)
	}
	defer rows.Close()
	appendLine := fmt.Sprintf("[%s] 所属显卡节点已停机下线（%s），模型推理服务已同事务级联停止", nowISO, reason)
	var targets []deployments.StopTarget
	for rows.Next() {
		var id, logsJSON string
		if err := rows.Scan(&id, &logsJSON); err != nil {
			return 0, err
		}
		var logs []string
		_ = json.Unmarshal([]byte(logsJSON), &logs)
		logs = append(logs, appendLine)
		if len(logs) > 50 {
			logs = logs[len(logs)-50:]
		}
		rawLogs, _ := json.Marshal(logs)
		targets = append(targets, deployments.StopTarget{ID: id, LogsJSON: string(rawLogs)})
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return deployments.StopActiveInTx(ctx, tx, targets)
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

// 停机、扫描和同步统一先锁账号再锁节点。已删除账号不阻断停机。
func lockSettlementAccount(ctx context.Context, tx *sql.Tx, dialect db.Dialect, account string) error {
	if dialect != db.DialectPostgres || account == "" {
		return nil
	}
	var id string
	err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=? FOR UPDATE", account).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	return err
}
