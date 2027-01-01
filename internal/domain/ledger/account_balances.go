package ledger

import (
	"context"
	"database/sql"
	"math"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
)

// AccountBalanceView 仅包含只读余额报表所需的账号字段。
type AccountBalanceView struct {
	ID, Alias, Tier, Role, Status, UpdatedAt string
	CUBalance, BurnRatePerHour               float64
	CUBalanceReported                        bool
}

func accountBalanceQuery(filterStatus bool) string {
	query := `SELECT accounts.id, accounts.alias, accounts.tier, accounts.role, accounts.status,
		accounts.updated_at, accounts.cu_balance, accounts.burn_rate_per_hour, ` + core.AccountBalanceReportedSQL + `,
		b.expires_at, COALESCE(b.expiry_confirmed, 0), SUM(CASE WHEN b.remaining_cu > 0 THEN b.remaining_cu ELSE 0 END)
		FROM accounts LEFT JOIN cu_batches b ON b.account_id = accounts.id`
	if filterStatus {
		query += " WHERE accounts.status = ?"
	}
	return query + " GROUP BY accounts.id, b.expires_at, b.expiry_confirmed ORDER BY accounts.id"
}

// ReadAccountBalances 汇集已提交的账号和批次；仅对已确认到期日（expiry_confirmed=1）的过期批次扣除。
// 同账号、同到期时间与确认标记的额度先由数据库汇总，每个有效期使用与账号页相同的时间解析。
func ReadAccountBalances(ctx context.Context, reader ledgerReader, now time.Time, status string) ([]AccountBalanceView, error) {
	var args []any
	if status != "" {
		args = append(args, status)
	}
	rows, err := reader.QueryContext(ctx, accountBalanceQuery(status != ""), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]AccountBalanceView, 0)
	for rows.Next() {
		var a AccountBalanceView
		var expiry sql.NullString
		var confirmed int
		var batchCU float64
		if err := rows.Scan(&a.ID, &a.Alias, &a.Tier, &a.Role, &a.Status, &a.UpdatedAt, &a.CUBalance, &a.BurnRatePerHour, &a.CUBalanceReported, &expiry, &confirmed, &batchCU); err != nil {
			return nil, err
		}
		if len(items) == 0 || items[len(items)-1].ID != a.ID {
			if expiry.Valid {
				a.CUBalance = 0 // 有批次时以批次合计为准，包括全部已过期的账号。
			} else {
				a.CUBalance = max(0, a.CUBalance)
			}
			items = append(items, a)
		}
		if expiry.Valid && batchCU > 0 && (confirmed == 0 || !cu.Expired(expiry.String, now)) {
			items[len(items)-1].CUBalance += batchCU
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range items {
		items[i].CUBalance = cu.Round(items[i].CUBalance)
	}
	return items, nil
}

// AccountBalanceSummary 汇总全池已知余额总额、可调度余额以及活跃算力账号的余额公开覆盖情况。
type AccountBalanceSummary struct {
	TotalCU                float64
	DispatchableCU         float64
	KnownBalanceAccounts   int
	UnknownBalanceAccounts int
	BalancePartial         bool
}

// SummarizeAccountBalancesDetailed 汇总已知余额总额、可调度余额，以及非停用算力/存算一体账号的已知/未知余额账号计数。
// 仅在既有已知余额账号又存在未知余额账号（known > 0 && unknown > 0）时将 BalancePartial 置为 true；
// 当全部活跃算力/存算一体账号余额均未公开（known == 0 && unknown > 0）时，BalancePartial 为 false，由已知=0且未知>0准确表达全未知语义。
func SummarizeAccountBalancesDetailed(items []AccountBalanceView) AccountBalanceSummary {
	var total, dispatchable float64
	var known, unknown int
	for _, a := range items {
		if a.Status == "frozen" || a.Status == "paused" || a.Status == "disabled" || a.Status == "expired" {
			continue
		}
		isComputePool := a.Role == "compute" || a.Role == "hybrid"
		if a.CUBalanceReported {
			total += a.CUBalance
			if isComputePool {
				dispatchable += a.CUBalance
				known++
			}
		} else if isComputePool {
			unknown++
		}
	}
	return AccountBalanceSummary{
		TotalCU:                RoundFloat(total, 4),
		DispatchableCU:         RoundFloat(dispatchable, 4),
		KnownBalanceAccounts:   known,
		UnknownBalanceAccounts: unknown,
		BalancePartial:         known > 0 && unknown > 0,
	}
}

// SummarizeAccountBalances 与账号页一致，已知、可用的账号计入总余额，计算和混合角色计入可调度余额。
func SummarizeAccountBalances(items []AccountBalanceView) (total, dispatchable float64) {
	summary := SummarizeAccountBalancesDetailed(items)
	return summary.TotalCU, summary.DispatchableCU
}

// PoolRunwayBurnStats 同时包含全池实际计费燃速（用于面板总燃速展示）与可调度余额同口径续航分母燃速。
type PoolRunwayBurnStats struct {
	ActiveCount    int
	TotalBurnRate  float64
	RunwayCount    int
	RunwayBurnRate float64
}

// RunwayOwnerSQL 定义与可调度余额（dispatchableCU / usable_cu_balance）100% 同源的续航分母节点归属条件：
// 严格排除无主卡（account_id 为空）、冻结/暂停/禁用/过期账号、纯存储账号及余额未上报账号，
// 防止僵尸卡与无主卡拉低真实分母或扭曲续航预估。
// 注意：core.AccountBalanceReportedSQL 显式引用 accounts 表名，因此 LEFT JOIN accounts 不得起表别名。
const RunwayOwnerSQL = `COALESCE(pool_nodes.account_id, '') <> ''
	AND accounts.id IS NOT NULL
	AND accounts.status NOT IN ('frozen', 'paused', 'disabled', 'expired')
	AND accounts.role IN ('compute', 'hybrid')
	AND (` + core.AccountBalanceReportedSQL + `)`

// AccountRunwayDetail 描述单个账号在当前运行模式下的四层统一续航明细。
type AccountRunwayDetail struct {
	AccountID               string
	EffectiveBalance        float64
	InflightCU              float64
	EstimatedAvailableCU    float64
	ActiveBurnRate          float64
	CurrentRunwayHours      *float64
	HasUnconfirmedExpiry    bool
	HasUnknownInflightStart bool
	Dispatchable            bool
	BalanceReported         bool
}

// PoolRunwayOverview 汇总全池与各账号的统一四层续航指标，供账号列表、账本汇总、算力池与智能体协议同源复用。
type PoolRunwayOverview struct {
	ActiveNodeCount             int
	TotalBurnRate               float64
	RunwayNodeCount             int
	RunwayBurnRate              float64
	MinActiveAccountRunwayHours *float64
	ActivePoolRunwayHours       *float64
	IdleStandbyCUBalance        float64
	AccountDetails              map[string]AccountRunwayDetail
}

// ComputePoolRunwayOverview 在同一只读连接或快照事务中计算全池与单账号的统一续航指标：
// 1）单账号续航结合已确认到期日批次硬截断与上次官方同步至今的在途估算消耗；
// 2）全池分母严格排除无主卡与冻结/暂停/禁用/过期/纯存储/未上报账号；
// 3）分别输出最快断卡最短板（MinActiveAccountRunwayHours）、在跑账号池加权可续（ActivePoolRunwayHours）与闲置备用计算单元（IdleStandbyCUBalance）。
func ComputePoolRunwayOverview(ctx context.Context, reader ledgerReader, mode string, now time.Time) (PoolRunwayOverview, error) {
	nowUTC := now.UTC()
	out := PoolRunwayOverview{
		AccountDetails: make(map[string]AccountRunwayDetail),
	}

	type rawAcc struct {
		id, role, status string
		rawBalance       float64
		lastObservedAt   string
		reported         bool
		dispatchable     bool
	}
	accMap := make(map[string]rawAcc)
	accOrder := make([]string, 0)

	accRows, err := reader.QueryContext(ctx, `
		SELECT accounts.id, accounts.role, accounts.status, accounts.cu_balance,
		       COALESCE(accounts.last_cu_observed_at, ''), `+core.AccountBalanceReportedSQL+`
		FROM accounts
		ORDER BY accounts.id`)
	if err != nil {
		return PoolRunwayOverview{}, err
	}
	for accRows.Next() {
		var a rawAcc
		if scanErr := accRows.Scan(&a.id, &a.role, &a.status, &a.rawBalance, &a.lastObservedAt, &a.reported); scanErr != nil {
			_ = accRows.Close()
			return PoolRunwayOverview{}, scanErr
		}
		a.dispatchable = a.reported &&
			a.status != "frozen" && a.status != "paused" && a.status != "disabled" && a.status != "expired" &&
			(a.role == "compute" || a.role == "hybrid")
		accMap[a.id] = a
		accOrder = append(accOrder, a.id)
	}
	if err := accRows.Err(); err != nil {
		_ = accRows.Close()
		return PoolRunwayOverview{}, err
	}
	_ = accRows.Close()

	batchesByAcc := make(map[string]cu.Batches)
	batchRows, err := reader.QueryContext(ctx, `
		SELECT account_id, id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed
		FROM cu_batches
		ORDER BY account_id, expires_at ASC, granted_at ASC`)
	if err != nil {
		return PoolRunwayOverview{}, err
	}
	for batchRows.Next() {
		var accID string
		var b cu.Batch
		var confirmed int
		if scanErr := batchRows.Scan(&accID, &b.ID, &b.GrantedCU, &b.RemainingCU, &b.GrantedAt, &b.ExpiresAt, &b.Note, &confirmed); scanErr != nil {
			_ = batchRows.Close()
			return PoolRunwayOverview{}, scanErr
		}
		b.ExpiryConfirmed = confirmed != 0
		batchesByAcc[accID] = append(batchesByAcc[accID], b)
	}
	if err := batchRows.Err(); err != nil {
		_ = batchRows.Close()
		return PoolRunwayOverview{}, err
	}
	_ = batchRows.Close()

	accBurn := make(map[string]float64)
	accNodes := make(map[string][]cu.InflightNode)
	nodeRows, err := reader.QueryContext(ctx, `
		SELECT id, COALESCE(account_id, ''), cu_per_hour, COALESCE(created_at, ''), COALESCE(runtime_started_at, '')
		FROM pool_nodes
		WHERE source_type = 'colab'
		  AND mode = ?
		  AND (status IN ('running', 'warm', 'orphan') OR (status = 'stopped' AND verified_stopped = 0))
		  AND cu_per_hour > 0`, mode)
	if err != nil {
		return PoolRunwayOverview{}, err
	}
	for nodeRows.Next() {
		var nodeID, accID, createdAt, runtimeStartedAt string
		var rate float64
		if scanErr := nodeRows.Scan(&nodeID, &accID, &rate, &createdAt, &runtimeStartedAt); scanErr != nil {
			_ = nodeRows.Close()
			return PoolRunwayOverview{}, scanErr
		}
		out.ActiveNodeCount++
		out.TotalBurnRate += rate
		if accID != "" {
			accBurn[accID] += rate
			accNodes[accID] = append(accNodes[accID], cu.InflightNode{
				ID:               nodeID,
				CUPerHour:        rate,
				RuntimeStartedAt: runtimeStartedAt,
				CreatedAt:        createdAt,
			})
			if a, ok := accMap[accID]; ok && a.dispatchable {
				out.RunwayNodeCount++
				out.RunwayBurnRate += rate
			}
		}
	}
	if err := nodeRows.Err(); err != nil {
		_ = nodeRows.Close()
		return PoolRunwayOverview{}, err
	}
	_ = nodeRows.Close()

	var activePoolEffBal, activePoolBurn float64
	isLive := mode == string(core.ModeLive)

	for _, id := range accOrder {
		a := accMap[id]
		bs := batchesByAcc[id]
		detail, usableRunwayCU := evaluateAccountRunway(id, bs, a.rawBalance, a.lastObservedAt, accBurn[id], accNodes[id], a.reported, a.dispatchable, isLive, nowUTC)
		out.AccountDetails[id] = detail

		if a.dispatchable {
			if detail.ActiveBurnRate > 0 {
				if isLive && detail.CurrentRunwayHours != nil {
					activePoolEffBal += usableRunwayCU
					activePoolBurn += detail.ActiveBurnRate
					v := *detail.CurrentRunwayHours
					if out.MinActiveAccountRunwayHours == nil || v < *out.MinActiveAccountRunwayHours {
						cp := v
						out.MinActiveAccountRunwayHours = &cp
					}
				}
			} else {
				out.IdleStandbyCUBalance += detail.EffectiveBalance
			}
		}
	}

	out.TotalBurnRate = cu.Round(math.Max(0, out.TotalBurnRate))
	out.RunwayBurnRate = cu.Round(math.Max(0, out.RunwayBurnRate))
	out.IdleStandbyCUBalance = cu.Round(math.Max(0, out.IdleStandbyCUBalance))
	if isLive && out.RunwayNodeCount > 0 && activePoolBurn > 0 {
		out.ActivePoolRunwayHours = cu.RunwayHours(activePoolEffBal, activePoolBurn)
	}
	return out, nil
}

func evaluateAccountRunway(
	accountID string,
	batches cu.Batches,
	rawBalance float64,
	lastObservedAt string,
	rawBurnRate float64,
	nodes []cu.InflightNode,
	balanceReported bool,
	dispatchable bool,
	isLive bool,
	nowUTC time.Time,
) (AccountRunwayDetail, float64) {
	batches.Prepare(nowUTC)
	activeBal, _ := batches.Totals(rawBalance)
	hasUnconfirmed := batches.HasUnconfirmedExpiry()
	burnRate := cu.Round(math.Max(0, rawBurnRate))

	inflight := 0.0
	hasUnknownStart := false
	if isLive && burnRate > 0 {
		if len(nodes) > 0 {
			inflight, hasUnknownStart = cu.EstimateNodesInflightCU(lastObservedAt, nodes, nowUTC)
		} else {
			inflight = cu.EstimateInflightCU(lastObservedAt, burnRate, nowUTC)
		}
	}

	var currentRunway *float64
	var usableRunwayCU float64
	estimatedAvail := activeBal
	if burnRate > 0 && balanceReported {
		if isLive && hasUnknownStart {
			if activeBal <= 0 {
				zero := 0.0
				currentRunway = &zero
				estimatedAvail = 0
			}
			// 存在观测后才发现且开卡时刻不明的云端卡且账面仍有余额时，明确返回未知续航（nil），
			// 严禁把旧余额观测整段时长倒扣给不确定起点的新卡，提示用户同步余额刷新观测点。
		} else {
			currentRunway, usableRunwayCU = cu.ProjectRunwayWithBatches(batches, rawBalance, burnRate, inflight, nowUTC)
			estimatedAvail = cu.Round(math.Max(0, activeBal-inflight))
		}
	}

	return AccountRunwayDetail{
		AccountID:               accountID,
		EffectiveBalance:        activeBal,
		InflightCU:              inflight,
		EstimatedAvailableCU:    estimatedAvail,
		ActiveBurnRate:          burnRate,
		CurrentRunwayHours:      currentRunway,
		HasUnconfirmedExpiry:    hasUnconfirmed,
		HasUnknownInflightStart: hasUnknownStart,
		Dispatchable:            dispatchable,
		BalanceReported:         balanceReported,
	}, usableRunwayCU
}

// ComputeAccountRunway 使用与全池 ComputePoolRunwayOverview 完全一致的逐卡起算窗口核算单账号在途消耗与当前续航，
// 供账号详情接口复用，确保账号列表、账号详情、显卡池与账本汇总四端同源一致。
func ComputeAccountRunway(
	ctx context.Context,
	reader ledgerReader,
	accountID string,
	mode string,
	batches cu.Batches,
	fallbackBalance float64,
	lastObservedAt string,
	fallbackBurnRate float64,
	balanceReported bool,
	now time.Time,
) (AccountRunwayDetail, error) {
	rows, err := reader.QueryContext(ctx, `
		SELECT id, cu_per_hour, COALESCE(created_at, ''), COALESCE(runtime_started_at, '')
		FROM pool_nodes
		WHERE account_id = ?
		  AND source_type = 'colab'
		  AND mode = ?
		  AND (status IN ('running', 'warm', 'orphan') OR (status = 'stopped' AND verified_stopped = 0))
		  AND cu_per_hour > 0`, accountID, mode)
	if err != nil {
		return AccountRunwayDetail{}, err
	}
	var nodes []cu.InflightNode
	var burnRate float64
	for rows.Next() {
		var n cu.InflightNode
		if scanErr := rows.Scan(&n.ID, &n.CUPerHour, &n.CreatedAt, &n.RuntimeStartedAt); scanErr != nil {
			_ = rows.Close()
			return AccountRunwayDetail{}, scanErr
		}
		burnRate += n.CUPerHour
		nodes = append(nodes, n)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return AccountRunwayDetail{}, err
	}
	_ = rows.Close()

	if burnRate <= 0 && fallbackBurnRate > 0 {
		burnRate = fallbackBurnRate
	}
	detail, _ := evaluateAccountRunway(
		accountID, batches, fallbackBalance, lastObservedAt, burnRate, nodes,
		balanceReported, false, mode == string(core.ModeLive), now.UTC(),
	)
	return detail, nil
}

// QueryPoolRunwayBurnStats 在同一只读快照中查询全池活跃计费显卡总燃速与续航分母燃速，
// 与 accounts/service.go:queryPoolRunwayBurnStatsExec 保持严格同口径。
func QueryPoolRunwayBurnStats(ctx context.Context, reader ledgerReader, mode string) (PoolRunwayBurnStats, error) {
	var stats PoolRunwayBurnStats
	err := reader.QueryRowContext(
		ctx,
		`SELECT COUNT(1), COALESCE(SUM(pool_nodes.cu_per_hour), 0.0),
		        COALESCE(SUM(CASE WHEN `+RunwayOwnerSQL+` THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN `+RunwayOwnerSQL+` THEN pool_nodes.cu_per_hour ELSE 0.0 END), 0.0)
		 FROM pool_nodes
		 LEFT JOIN accounts ON accounts.id = pool_nodes.account_id
		 WHERE pool_nodes.source_type = 'colab'
		   AND pool_nodes.mode = ?
		   AND (pool_nodes.status IN ('running', 'warm', 'orphan') OR (pool_nodes.status = 'stopped' AND pool_nodes.verified_stopped = 0))
		   AND pool_nodes.cu_per_hour > 0`,
		mode,
	).Scan(&stats.ActiveCount, &stats.TotalBurnRate, &stats.RunwayCount, &stats.RunwayBurnRate)
	if err != nil {
		return PoolRunwayBurnStats{}, err
	}
	stats.TotalBurnRate = cu.Round(math.Max(0, stats.TotalBurnRate))
	stats.RunwayBurnRate = cu.Round(math.Max(0, stats.RunwayBurnRate))
	return stats, nil
}
