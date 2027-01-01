// 本文件实现算力账单聚合统计（今日已耗、近 30 天连续每日曲线、live/simulation 分口径）、流水查询与审计日志检索。
package ledger

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// BillablePoolNodeSQL 筛选当前仍按计算单元计费或存在未确认停机计费风险的云端节点，调用方另按运行模式限定范围。
const BillablePoolNodeSQL = `source_type = 'colab' AND (status IN ('running', 'warm', 'orphan') OR (status = 'stopped' AND COALESCE(verified_stopped, 0) = 0)) AND cu_per_hour > 0`

// Service 承载账单统计、审计日志、系统设置、新手向导、就绪体检与脱敏备份恢复业务。
type Service struct {
	store                   *db.Store
	vault                   *core.Vault
	settings                core.Settings
	nowFunc                 func() time.Time
	customNow               bool
	lockoutCounterFn        func() int
	allowPrivateHooks       bool
	webhookResolver         proxycore.DNSResolver
	onGatewayConfigRestored func()
	onRecipesRestored       func()

	preflightMu       sync.Mutex
	preflightCache    map[string]preflightCacheEntry
	preflightCacheGen uint64
}

// SetOnGatewayConfigRestored 注册配置快照恢复网关策略后的缓存失效回调（供应用层接通 gateway.InvalidateConfigCache）。
func (s *Service) SetOnGatewayConfigRestored(fn func()) {
	s.onGatewayConfigRestored = fn
}

// SetOnRecipesRestored 在自定义配方恢复事务提交后通知目录更新。
func (s *Service) SetOnRecipesRestored(fn func()) {
	s.onRecipesRestored = fn
}

// SetLockoutCounter 注入当前活跃防爆破锁定来源计数回调（供 /api/system/preflight 使用）。
func (s *Service) SetLockoutCounter(fn func() int) {
	s.lockoutCounterFn = fn
}

// SetAllowPrivateWebhooksForTest 仅用于离线单元测试放行本机 httptest 回调地址。
func (s *Service) SetAllowPrivateWebhooksForTest(allow bool) {
	s.allowPrivateHooks = allow
}

// SetWebhookDNSResolverForTest 仅用于离线单元测试注入自定义 DNS 解析器验证 Webhook Pinned IP 与防重绑定。
func (s *Service) SetWebhookDNSResolverForTest(r proxycore.DNSResolver) {
	s.webhookResolver = r
}

// NewService 创建账单与系统治理领域服务。
func NewService(store *db.Store, vault *core.Vault, settings core.Settings) *Service {
	if settings.Mode == "" {
		settings.Mode = core.ModeLive
	}
	return &Service{
		store:    store,
		vault:    vault,
		settings: settings,
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

// SetNowFunc 注入自定义时钟供单元测试精确校验跨天与 30 天曲线补零逻辑。
func (s *Service) SetNowFunc(fn func() time.Time) {
	if fn != nil {
		s.nowFunc = fn
		s.customNow = true
		s.InvalidatePreflightCache()
	}
}

func (s *Service) nowUTC() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) nowISO() string {
	return s.nowUTC().Format("2006-01-02T15:04:05Z")
}

// UTCDayWindow 返回包含今天的 N 个 UTC 自然日，终点为明日零点（不含）。
// 查询使用 YYYY-MM-DD 日期前缀作为边界，旧的空格分隔和 RFC3339 流水都可使用 created_at 索引。
func UTCDayWindow(now time.Time, days int) (time.Time, time.Time) {
	utc := now.UTC()
	end := time.Date(utc.Year(), utc.Month(), utc.Day()+1, 0, 0, 0, 0, time.UTC)
	return end.AddDate(0, 0, -days), end
}

func (s *Service) resolveMode(ctx context.Context, requested string) string {
	return s.resolveModeWithReader(ctx, s.store.Reader(), requested)
}

func (s *Service) resolveModeWithReader(ctx context.Context, reader ledgerReader, requested string) string {
	clean := strings.ToLower(strings.TrimSpace(requested))
	if clean == string(core.ModeLive) || clean == string(core.ModeSimulation) {
		return clean
	}
	return string(core.ResolveRuntimeMode(ctx, reader, s.settings.Mode))
}

// GetSummary 在同一只读快照事务中聚合指定口径（默认当前模式）的今日已耗、近 N 天连续每日曲线、总消耗与双口径对照。
func (s *Service) GetSummary(ctx context.Context, modeParam string, days int) (LedgerSummaryOut, error) {
	if days <= 0 {
		days = 30
	}
	if days > 90 {
		days = 90
	}
	tx, err := s.beginReadSnapshot(ctx)
	if err != nil {
		return LedgerSummaryOut{}, fmt.Errorf("开启账单汇总只读快照失败: %w", err)
	}
	defer tx.Rollback()

	mode := s.resolveModeWithReader(ctx, tx, modeParam)
	now := s.nowUTC()
	todayPrefix := now.Format("2006-01-02")
	startDay, endDay := UTCDayWindow(now, days)
	startDate, endDate := startDay.Format(time.DateOnly), endDay.Format(time.DateOnly)

	out := LedgerSummaryOut{
		Mode:           mode,
		Days:           days,
		DailyCurve:     make([]DailyCurvePoint, 0, days),
		ByAccount:      make([]AccountSpendStat, 0),
		FilterAccounts: make([]AccountFilterOption, 0),
		ByGPU:          make([]GPUSpendStat, 0),
		CheckedAt:      now.Format("2006-01-02T15:04:05Z"),
	}

	// 1. 严格分口径统计 live 与 simulation 各自历史总消耗（排除手动余额校准调节项，绝不混算）。
	err = querySummaryRows(
		ctx,
		tx,
		`SELECT mode, COALESCE(SUM(cu_consumed), 0.0) FROM ledger_records WHERE balance_adjustment_cu = 0 GROUP BY mode`,
		func(rows *sql.Rows) error {
			var m string
			var sumCU float64
			if err := rows.Scan(&m, &sumCU); err != nil {
				return err
			}
			switch m {
			case string(core.ModeLive):
				out.LiveTotalCU = RoundFloat(sumCU, 4)
			case string(core.ModeSimulation):
				out.SimulationTotalCU = RoundFloat(sumCU, 4)
			}
			return nil
		},
	)
	if err != nil {
		return LedgerSummaryOut{}, fmt.Errorf("汇总分口径总消耗失败: %w", err)
	}

	if mode == string(core.ModeSimulation) {
		out.TotalConsumedCU = out.SimulationTotalCU
	} else {
		out.TotalConsumedCU = out.LiveTotalCU
	}

	// 2. 检测当前口径下是否存在非标准时间行（如非零时区偏移、小写 z、平年 2 月 29 日等）。
	// 常规全标准 UTC 库直接走索引快路径；存在特殊时间行时切换精确 UTC 聚合，确保曲线、账号与显卡分布严格勾稽。
	var hasNonCanonical int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT CASE WHEN EXISTS(
			SELECT 1 FROM ledger_records
			WHERE mode = ? AND `+utcTimelineIsNonCanonicalSQL+`
		) THEN 1 ELSE 0 END`,
		mode,
	).Scan(&hasNonCanonical); err != nil {
		return LedgerSummaryOut{}, fmt.Errorf("查询每日账单曲线失败: %w", err)
	}

	if hasNonCanonical != 0 {
		if err := s.populateSummaryWindowPrecise(ctx, tx, mode, days, startDay, endDay, startDate, endDate, todayPrefix, &out); err != nil {
			return LedgerSummaryOut{}, err
		}
	} else {
		// 2. 统计今日已耗与近 N 天每日消耗（统一 UTC 排序键窗口，连续自然日空日自动补零）。
		dayMap := make(map[string]DailyCurvePoint, days)
		err = querySummaryRows(
			ctx,
			tx,
			`SELECT substr(`+utcTimelineKeySQL+`, 1, 10) AS day_key,
			        COALESCE(SUM(cu_consumed), 0.0),
			        COALESCE(SUM(duration_minutes), 0.0),
			        COUNT(1)
			 FROM ledger_records
			 WHERE mode = ? AND `+utcTimelineWindowSQL+` AND balance_adjustment_cu = 0
			 GROUP BY day_key
			 ORDER BY day_key ASC`,
			func(rows *sql.Rows) error {
				var pt DailyCurvePoint
				if err := rows.Scan(&pt.Date, &pt.ConsumedCU, &pt.DurationMinutes, &pt.RecordsCount); err != nil {
					return err
				}
				pt.ConsumedCU = RoundFloat(pt.ConsumedCU, 4)
				pt.DurationMinutes = RoundFloat(pt.DurationMinutes, 2)
				dayMap[pt.Date] = pt
				return nil
			}, mode, startDate, endDate,
		)
		if err != nil {
			return LedgerSummaryOut{}, fmt.Errorf("查询每日账单曲线失败: %w", err)
		}

		for i := 0; i < days; i++ {
			dKey := startDay.AddDate(0, 0, i).Format("2006-01-02")
			if pt, ok := dayMap[dKey]; ok {
				out.DailyCurve = append(out.DailyCurve, pt)
				out.WindowConsumedCU = RoundFloat(out.WindowConsumedCU+pt.ConsumedCU, 4)
				if dKey == todayPrefix {
					out.TodayConsumedCU = pt.ConsumedCU
				}
			} else {
				out.DailyCurve = append(out.DailyCurve, DailyCurvePoint{Date: dKey})
			}
		}

		// 3. 按账号分布（近 N 天窗口，统一 UTC 排序键表达式与当前口径隔离）。
		hTimelineKey := utcTimelineKeyForColumn("h.created_at")
		aliasOrderSQL := `ORDER BY (` + hTimelineKey + `) DESC, h.id DESC LIMIT 1`
		accountOrderSQL := `ORDER BY s.consumed DESC, s.account_key, s.legacy_alias`
		if s.store.Dialect == db.DialectPostgres {
			// 关系型数据库本地化排序与字节序存在差异，补充字节序排序规则与精确路径保持一致。
			aliasOrderSQL = `ORDER BY (` + hTimelineKey + `) COLLATE "C" DESC, h.id COLLATE "C" DESC LIMIT 1`
			accountOrderSQL = `ORDER BY s.consumed DESC, s.account_key COLLATE "C", s.legacy_alias COLLATE "C"`
		}
		err = querySummaryRows(
			ctx,
			tx,
			`WITH spend AS (
				SELECT COALESCE(account_id, '') AS account_key,
				       CASE WHEN COALESCE(account_id, '') = '' THEN COALESCE(account_alias, '') ELSE '' END AS legacy_alias,
				       SUM(cu_consumed) AS consumed, COUNT(*) AS entries
				FROM ledger_records
				WHERE mode = ? AND `+utcTimelineWindowSQL+` AND balance_adjustment_cu = 0
				GROUP BY account_key, legacy_alias
			)
			SELECT s.account_key,
			       CASE WHEN s.account_key = '' THEN s.legacy_alias ELSE COALESCE(NULLIF(a.alias, ''),
			           (SELECT h.account_alias FROM ledger_records h
			            WHERE h.account_id = s.account_key AND h.mode = ? AND (`+hTimelineKey+`) < ? AND h.account_alias <> ''
			            `+aliasOrderSQL+`), '') END,
			       s.consumed, s.entries
			FROM spend s LEFT JOIN accounts a ON a.id = s.account_key
			`+accountOrderSQL,
			func(rows *sql.Rows) error {
				var st AccountSpendStat
				if err := rows.Scan(&st.AccountID, &st.AccountAlias, &st.ConsumedCU, &st.RecordsCount); err != nil {
					return err
				}
				st.ConsumedCU = RoundFloat(st.ConsumedCU, 4)
				out.ByAccount = append(out.ByAccount, st)
				return nil
			}, mode, startDate, endDate, mode, endDate,
		)
		if err != nil {
			return LedgerSummaryOut{}, fmt.Errorf("查询账号消耗分布失败: %w", err)
		}

		// 3b. 独立查询当前窗口内全部可筛选账号列表（包含仅有 balance_adjustment_cu != 0 余额调整流水的账号与仍有历史流水的已删除账号），
		// 严格与账本明细查询口径一致，绝不污染 ByAccount 消费统计与消费总额。
		filterOrderSQL := `ORDER BY f.entries DESC, f.account_key ASC`
		if s.store.Dialect == db.DialectPostgres {
			filterOrderSQL = `ORDER BY f.entries DESC, f.account_key COLLATE "C" ASC`
		}
		err = querySummaryRows(
			ctx,
			tx,
			`WITH acct_filter AS (
				SELECT account_id AS account_key,
				       COUNT(*) AS entries,
				       SUM(CASE WHEN balance_adjustment_cu = 0 THEN 1 ELSE 0 END) AS consumption_entries,
				       SUM(CASE WHEN balance_adjustment_cu <> 0 THEN 1 ELSE 0 END) AS adjustment_entries
				FROM ledger_records
				WHERE mode = ? AND `+utcTimelineWindowSQL+` AND account_id IS NOT NULL AND account_id <> ''
				GROUP BY account_id
			)
			SELECT f.account_key,
			       COALESCE(NULLIF(a.alias, ''),
			           (SELECT h.account_alias FROM ledger_records h
			            WHERE h.account_id = f.account_key AND h.mode = ? AND (`+hTimelineKey+`) < ? AND h.account_alias <> ''
			            `+aliasOrderSQL+`), ''),
			       f.entries, f.consumption_entries, f.adjustment_entries
			FROM acct_filter f LEFT JOIN accounts a ON a.id = f.account_key
			`+filterOrderSQL,
			func(rows *sql.Rows) error {
				var opt AccountFilterOption
				if scanErr := rows.Scan(&opt.AccountID, &opt.AccountAlias, &opt.RecordsCount, &opt.ConsumptionRecords, &opt.AdjustmentRecords); scanErr != nil {
					return scanErr
				}
				out.FilterAccounts = append(out.FilterAccounts, opt)
				return nil
			}, mode, startDate, endDate, mode, endDate,
		)
		if err != nil {
			return LedgerSummaryOut{}, fmt.Errorf("查询账本可筛选账号清单失败: %w", err)
		}

		// 4. 按显卡分布，已关联显卡的停机估算冲回直接按原卡型计入。
		gpuMap := make(map[string]*GPUSpendStat)
		err = querySummaryRows(
			ctx,
			tx,
			`SELECT gpu_type, COALESCE(SUM(cu_consumed), 0.0), COALESCE(SUM(duration_minutes), 0.0), COUNT(1)
			 FROM ledger_records
			 WHERE mode = ? AND `+utcTimelineWindowSQL+` AND balance_adjustment_cu = 0
			   AND NOT (gpu_type = '' AND (note LIKE ? OR cu_consumed < 0))
			 GROUP BY gpu_type`,
			func(rows *sql.Rows) error {
				var st GPUSpendStat
				if err := rows.Scan(&st.GPUType, &st.ConsumedCU, &st.DurationMinutes, &st.RecordsCount); err != nil {
					return err
				}
				cp := st
				gpuMap[st.GPUType] = &cp
				return nil
			}, mode, startDate, endDate, liveSettlementOffsetNotePrefix+"%",
		)
		if err != nil {
			return LedgerSummaryOut{}, fmt.Errorf("查询显卡消耗分布失败: %w", err)
		}

		// 旧版合并冲回没有原流水编号。只允许回补同一窗口、72 小时结算回看上限内、同一账号尚未
		// 抵扣的估算。新版带卡型的冲回已在上面的 GROUP BY 里计入，不能再扣一次。
		type legacyEstimate struct {
			gpu, node string
			at        time.Time
			left      float64
		}
		var account string
		var pending []legacyEstimate
		legacyOffsetOrderSQL := `ORDER BY account_id, (` + utcTimelineKeySQL + `), CASE WHEN cu_consumed>0 THEN 0 ELSE 1 END, id`
		if s.store.Dialect == db.DialectPostgres {
			legacyOffsetOrderSQL = `ORDER BY account_id COLLATE "C", (` + utcTimelineKeySQL + `) COLLATE "C", CASE WHEN cu_consumed>0 THEN 0 ELSE 1 END, id COLLATE "C"`
		}
		err = querySummaryRows(
			ctx, tx,
			`SELECT account_id,gpu_type,COALESCE(node_id,''),cu_consumed,created_at
	         FROM ledger_records
	         WHERE mode=? AND `+utcTimelineWindowSQL+` AND balance_adjustment_cu=0
	           AND account_id IS NOT NULL AND account_id<>''
	           AND ((note LIKE ? AND cu_consumed>0) OR (note LIKE ? AND cu_consumed<0))
	         `+legacyOffsetOrderSQL,
			func(rows *sql.Rows) error {
				var id, gpu, node, stamp string
				var amount float64
				if err := rows.Scan(&id, &gpu, &node, &amount, &stamp); err != nil {
					return err
				}
				if id != account {
					pending = pending[:0]
					account = id
				}
				at, _ := parseLedgerTimelineUTC(stamp)
				if amount > 0 {
					pending = append(pending, legacyEstimate{gpu: gpu, node: node, at: at, left: cu.Round(amount)})
					return nil
				}
				left := cu.Round(-amount)
				counted := map[string]bool{}
				for i := len(pending) - 1; i >= 0 && left > 0; i-- {
					e := &pending[i]
					if e.left <= 0 {
						continue
					}
					if !at.IsZero() && !e.at.IsZero() && at.Sub(e.at) > settlementDedupWindow {
						continue
					}
					if (node != "" && e.node != node) || (gpu != "" && e.gpu != gpu) {
						continue
					}
					take := min(left, e.left)
					if st := gpuMap[e.gpu]; gpu == "" && st != nil && take > 0 {
						st.ConsumedCU -= take
						if !counted[e.gpu] {
							st.RecordsCount++
							counted[e.gpu] = true
						}
					}
					left = cu.Round(left - take)
					e.left = cu.Round(e.left - take)
				}
				for len(pending) > 0 && pending[len(pending)-1].left <= 0 {
					pending = pending[:len(pending)-1]
				}
				return nil
			}, mode, startDate, endDate, liveSettlementNotePrefix+"%", liveSettlementOffsetNotePrefix+"%",
		)
		if err != nil {
			return LedgerSummaryOut{}, fmt.Errorf("查询显卡消耗分布失败: %w", err)
		}

		out.ByGPU = finalizeGPUSpendStats(gpuMap)

		// 4b. 真实模式下按同一只读快照将每日曲线与今日汇总拆分为官方已确认消耗与本地停机暂估/冲回净额。
		if mode == string(core.ModeLive) {
			estByDay := make(map[string]float64)
			offByDay := make(map[string]float64)
			err = querySummaryRows(
				ctx,
				tx,
				`SELECT substr(`+utcTimelineKeySQL+`, 1, 10) AS day_key,
				        COALESCE(SUM(CASE WHEN note LIKE ? OR note LIKE ? THEN cu_consumed ELSE 0.0 END), 0.0),
				        COALESCE(SUM(CASE WHEN NOT (note LIKE ? OR note LIKE ?) THEN cu_consumed ELSE 0.0 END), 0.0)
				 FROM ledger_records
				 WHERE mode = ? AND `+utcTimelineWindowSQL+` AND balance_adjustment_cu = 0
				 GROUP BY day_key`,
				func(rows *sql.Rows) error {
					var dayKey string
					var estCU, offCU float64
					if scanErr := rows.Scan(&dayKey, &estCU, &offCU); scanErr != nil {
						return scanErr
					}
					estByDay[dayKey] = RoundFloat(estCU, 4)
					offByDay[dayKey] = RoundFloat(offCU, 4)
					return nil
				},
				liveSettlementNotePrefix+"%", liveSettlementOffsetNotePrefix+"%",
				liveSettlementNotePrefix+"%", liveSettlementOffsetNotePrefix+"%",
				mode, startDate, endDate,
			)
			if err != nil {
				return LedgerSummaryOut{}, fmt.Errorf("查询每日账单官方与暂估拆分失败: %w", err)
			}
			for i := range out.DailyCurve {
				dKey := out.DailyCurve[i].Date
				out.DailyCurve[i].OfficialConsumedCU = offByDay[dKey]
				out.DailyCurve[i].EstimatedConsumedCU = estByDay[dKey]
				if dKey == todayPrefix {
					out.TodayOfficialConsumedCU = offByDay[dKey]
					out.TodayEstimatedConsumedCU = estByDay[dKey]
					out.TodayIncludesEstimate = math.Abs(estByDay[dKey]) > 1e-9
				}
			}
		}
	}

	// 5. 计算全池非禁用已知余额账号总余额（与 /api/accounts 的 total_cu_balance 100% 同源）与可调度算力号余额（与 usable_cu_balance 100% 同源），
	// 并同步输出已知/未知余额账号计数及部分余额标记，避免将混合池已知部分合计误表现为完整全池余额。
	balances, err := ReadAccountBalances(ctx, tx, now, "")
	if err != nil {
		return LedgerSummaryOut{}, fmt.Errorf("查询全池有效算力余额失败: %w", err)
	}
	balSummary := SummarizeAccountBalancesDetailed(balances)
	// 保留四位小数精度，彻底避免 0.001 CU 等合法微额余额被提前两位舍入抹零误判耗尽。
	out.TotalCUBalance = RoundFloat(balSummary.TotalCU, 4)
	out.TotalCURemaining = out.TotalCUBalance
	out.DispatchableCURemaining = RoundFloat(balSummary.DispatchableCU, 4)
	out.BalancePartial = balSummary.BalancePartial
	out.KnownBalanceAccounts = balSummary.KnownBalanceAccounts
	out.UnknownBalanceAccounts = balSummary.UnknownBalanceAccounts

	// 6. 查询当前口径四层统一续航指标（决策 2 方案 A）：
	// 保留全池实际总燃速展示不变；续航主数字采用最快断卡最短板（min_active_account_runway_hours），
	// 并同步输出在跑池加权可续、闲置备用计算单元与排除无主/僵尸卡后的真实分母燃速，与 /api/accounts 及 MCP 100% 同源。
	runwayOverview, err := ComputePoolRunwayOverview(ctx, tx, mode, now)
	if err != nil {
		return LedgerSummaryOut{}, fmt.Errorf("查询当前活跃显卡四层续航指标失败: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return LedgerSummaryOut{}, fmt.Errorf("提交账单汇总只读快照失败: %w", err)
	}
	out.ActiveBurnRatePerHour = RoundFloat(runwayOverview.TotalBurnRate, 4)
	out.RunwayBurnRateCUPerHour = RoundFloat(runwayOverview.RunwayBurnRate, 4)
	out.IdleStandbyCUBalance = RoundFloat(runwayOverview.IdleStandbyCUBalance, 4)
	out.MinActiveAccountRunwayHours = runwayOverview.MinActiveAccountRunwayHours
	out.ActivePoolRunwayHours = runwayOverview.ActivePoolRunwayHours
	if mode == string(core.ModeLive) && runwayOverview.RunwayNodeCount > 0 && runwayOverview.RunwayBurnRate > 0 {
		out.EstimatedRunwayHours = runwayOverview.MinActiveAccountRunwayHours
	}
	out.ConsumptionBasisNote = buildConsumptionBasisNote(mode, out.TodayIncludesEstimate)
	return out, nil
}

// QueryWindowSpend 使用与主账本 GetSummary 100% 相同的 UTC 时间轴解析逻辑聚合指定时间窗 [startDay, endDay) 内的真实消耗，
// 供 MCP get_billing_summary 等跨包读取方共享，彻底消除空格分隔或时区偏移时间戳导致的窗口统计分裂。
func QueryWindowSpend(ctx context.Context, reader ledgerReader, mode string, startDay, endDay time.Time) (float64, error) {
	startUTC, endUTC := startDay.UTC(), endDay.UTC()
	startDate, endDate := startUTC.Format(time.DateOnly), endUTC.Format(time.DateOnly)

	var hasNonCanonical int
	if err := reader.QueryRowContext(
		ctx,
		`SELECT CASE WHEN EXISTS(
			SELECT 1 FROM ledger_records
			WHERE mode = ? AND balance_adjustment_cu = 0 AND `+utcTimelineIsNonCanonicalSQL+`
		) THEN 1 ELSE 0 END`,
		mode,
	).Scan(&hasNonCanonical); err != nil {
		return 0, err
	}
	if hasNonCanonical == 0 {
		var total float64
		err := reader.QueryRowContext(
			ctx,
			`SELECT COALESCE(SUM(cu_consumed), 0.0)
			 FROM ledger_records
			 WHERE mode = ? AND `+utcTimelineWindowSQL+` AND balance_adjustment_cu = 0`,
			mode, startDate, endDate,
		).Scan(&total)
		if err != nil {
			return 0, err
		}
		return RoundFloat(total, 4), nil
	}

	rows, err := reader.QueryContext(
		ctx,
		`SELECT created_at, cu_consumed
		 FROM ledger_records
		 WHERE mode = ? AND balance_adjustment_cu = 0`,
		mode,
	)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var sum float64
	for rows.Next() {
		var rawTS string
		var consumed float64
		if scanErr := rows.Scan(&rawTS, &consumed); scanErr != nil {
			return 0, scanErr
		}
		ts, ok := parseLedgerTimelineUTC(rawTS)
		if !ok || ts.Before(startUTC) || !ts.Before(endUTC) {
			continue
		}
		sum += consumed
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	return RoundFloat(sum, 4), nil
}

func finalizeGPUSpendStats(gpuMap map[string]*GPUSpendStat) []GPUSpendStat {
	out := make([]GPUSpendStat, 0, len(gpuMap))
	for _, st := range gpuMap {
		st.ConsumedCU = RoundFloat(st.ConsumedCU, 4)
		st.DurationMinutes = RoundFloat(st.DurationMinutes, 2)
		// 同一窗口内完全抵消的项目隐藏。跨日冲回可能只有负数，
		// 保留已知卡型的净退款，避免正消费分项之和高于窗口净耗。
		if st.ConsumedCU == 0 || (st.GPUType == "" && st.ConsumedCU < 0) {
			continue
		}
		out = append(out, *st)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ConsumedCU != out[j].ConsumedCU {
			return out[i].ConsumedCU > out[j].ConsumedCU
		}
		return out[i].GPUType < out[j].GPUType
	})
	return out
}

// populateSummaryWindowPrecise 在存在非零时区偏移、小写 z 或非法日历日期时，
// 按真实 UTC 时刻在同一份精确入窗记录集上同时聚合每日曲线、按账号分布与按显卡分布，确保三者严格勾稽。
func (s *Service) populateSummaryWindowPrecise(
	ctx context.Context,
	tx *sql.Tx,
	mode string,
	days int,
	startDay, endDay time.Time,
	startDate, endDate, todayPrefix string,
	out *LedgerSummaryOut,
) error {
	type windowRecord struct {
		id           string
		accountID    string
		accountAlias string
		nodeID       string
		gpuType      string
		durationMin  float64
		cuConsumed   float64
		note         string
		at           time.Time
	}

	records := make([]windowRecord, 0)
	err := querySummaryRows(
		ctx,
		tx,
		`SELECT id, COALESCE(account_id, ''), COALESCE(account_alias, ''), COALESCE(node_id, ''),
		        COALESCE(gpu_type, ''), duration_minutes, cu_consumed, COALESCE(note, ''), created_at
		 FROM ledger_records
		 WHERE mode = ? AND balance_adjustment_cu = 0
		   AND ((`+utcTimelineWindowSQL+`) OR `+utcTimelineIsNonCanonicalSQL+`)`,
		func(rows *sql.Rows) error {
			var r windowRecord
			var stamp string
			if err := rows.Scan(&r.id, &r.accountID, &r.accountAlias, &r.nodeID, &r.gpuType,
				&r.durationMin, &r.cuConsumed, &r.note, &stamp); err != nil {
				return err
			}
			at, ok := inUTCTimelineWindow(stamp, startDay, endDay)
			if !ok {
				return nil
			}
			r.at = at
			records = append(records, r)
			return nil
		}, mode, startDate, endDate,
	)
	if err != nil {
		return fmt.Errorf("查询每日账单曲线失败: %w", err)
	}

	// 1. 每日曲线与窗口净耗（同步拆分真实模式官方已确认与本地停机暂估/冲回净额）
	isLive := mode == string(core.ModeLive)
	dayMap := make(map[string]*DailyCurvePoint, days)
	type accGroupKey struct {
		accountID   string
		legacyAlias string
	}
	accMap := make(map[accGroupKey]*AccountSpendStat)
	gpuMap := make(map[string]*GPUSpendStat)

	for _, r := range records {
		dayKey := r.at.UTC().Format("2006-01-02")
		pt := dayMap[dayKey]
		if pt == nil {
			pt = &DailyCurvePoint{Date: dayKey}
			dayMap[dayKey] = pt
		}
		pt.ConsumedCU += r.cuConsumed
		if isLive {
			if isLocalEstimateOrOffsetNote(r.note) {
				pt.EstimatedConsumedCU += r.cuConsumed
			} else {
				pt.OfficialConsumedCU += r.cuConsumed
			}
		}
		pt.DurationMinutes += r.durationMin
		pt.RecordsCount++

		ak := accGroupKey{accountID: r.accountID}
		if r.accountID == "" {
			ak.legacyAlias = r.accountAlias
		}
		ast := accMap[ak]
		if ast == nil {
			ast = &AccountSpendStat{AccountID: r.accountID, AccountAlias: ak.legacyAlias}
			accMap[ak] = ast
		}
		ast.ConsumedCU += r.cuConsumed
		ast.RecordsCount++

		isExcludedUnassigned := r.gpuType == "" && (strings.HasPrefix(r.note, liveSettlementOffsetNotePrefix) || r.cuConsumed < 0)
		if !isExcludedUnassigned {
			gst := gpuMap[r.gpuType]
			if gst == nil {
				gst = &GPUSpendStat{GPUType: r.gpuType}
				gpuMap[r.gpuType] = gst
			}
			gst.ConsumedCU += r.cuConsumed
			gst.DurationMinutes += r.durationMin
			gst.RecordsCount++
		}
	}

	for i := 0; i < days; i++ {
		dKey := startDay.AddDate(0, 0, i).Format("2006-01-02")
		if pt, ok := dayMap[dKey]; ok {
			rounded := DailyCurvePoint{
				Date:                dKey,
				ConsumedCU:          RoundFloat(pt.ConsumedCU, 4),
				OfficialConsumedCU:  RoundFloat(pt.OfficialConsumedCU, 4),
				EstimatedConsumedCU: RoundFloat(pt.EstimatedConsumedCU, 4),
				DurationMinutes:     RoundFloat(pt.DurationMinutes, 2),
				RecordsCount:        pt.RecordsCount,
			}
			out.DailyCurve = append(out.DailyCurve, rounded)
			out.WindowConsumedCU = RoundFloat(out.WindowConsumedCU+rounded.ConsumedCU, 4)
			if dKey == todayPrefix {
				out.TodayConsumedCU = rounded.ConsumedCU
				if isLive {
					out.TodayOfficialConsumedCU = rounded.OfficialConsumedCU
					out.TodayEstimatedConsumedCU = rounded.EstimatedConsumedCU
					out.TodayIncludesEstimate = math.Abs(rounded.EstimatedConsumedCU) > 1e-9
				}
			}
		} else {
			out.DailyCurve = append(out.DailyCurve, DailyCurvePoint{Date: dKey})
		}
	}

	// 2. 独立聚合当前窗口内全部可筛选账号（包含仅余额调整流水的账号与已删除账号），与账号消耗分布共用实时/历史别名补齐。
	filterAccMap := make(map[string]*AccountFilterOption)
	if err := querySummaryRows(
		ctx,
		tx,
		`SELECT account_id, balance_adjustment_cu, created_at
		 FROM ledger_records
		 WHERE mode = ? AND account_id IS NOT NULL AND account_id <> ''
		   AND ((`+utcTimelineWindowSQL+`) OR `+utcTimelineIsNonCanonicalSQL+`)`,
		func(rows *sql.Rows) error {
			var accID, stamp string
			var balAdj float64
			if scanErr := rows.Scan(&accID, &balAdj, &stamp); scanErr != nil {
				return scanErr
			}
			if _, ok := inUTCTimelineWindow(stamp, startDay, endDay); !ok {
				return nil
			}
			opt := filterAccMap[accID]
			if opt == nil {
				opt = &AccountFilterOption{AccountID: accID}
				filterAccMap[accID] = opt
			}
			opt.RecordsCount++
			if balAdj != 0 {
				opt.AdjustmentRecords++
			} else {
				opt.ConsumptionRecords++
			}
			return nil
		}, mode, startDate, endDate,
	); err != nil {
		return fmt.Errorf("查询账本可筛选账号清单失败: %w", err)
	}

	// 补齐账号别名（优先当前账号表，已删除账号回退到窗口终点前最新一条非空历史别名）
	if len(accMap) > 0 || len(filterAccMap) > 0 {
		liveAliases := make(map[string]string)
		if err := querySummaryRows(ctx, tx, `SELECT id, alias FROM accounts`, func(rows *sql.Rows) error {
			var id, alias string
			if err := rows.Scan(&id, &alias); err != nil {
				return err
			}
			if alias != "" {
				liveAliases[id] = alias
			}
			return nil
		}); err != nil {
			return fmt.Errorf("查询账号消耗分布失败: %w", err)
		}

		missingAliasIDs := make(map[string]struct{})
		for ak, ast := range accMap {
			if ak.accountID == "" {
				continue
			}
			if alias := liveAliases[ak.accountID]; alias != "" {
				ast.AccountAlias = alias
			} else {
				missingAliasIDs[ak.accountID] = struct{}{}
			}
		}
		for accID, opt := range filterAccMap {
			if alias := liveAliases[accID]; alias != "" {
				opt.AccountAlias = alias
			} else {
				missingAliasIDs[accID] = struct{}{}
			}
		}
		if len(missingAliasIDs) > 0 {
			type aliasCandidate struct {
				alias string
				at    time.Time
				id    string
			}
			bestAlias := make(map[string]aliasCandidate, len(missingAliasIDs))
			if err := querySummaryRows(ctx, tx, `
				SELECT id, account_id, account_alias, created_at
				FROM ledger_records
				WHERE mode = ? AND account_id IS NOT NULL AND account_id <> '' AND account_alias <> ''`,
				func(rows *sql.Rows) error {
					var id, accID, alias, stamp string
					if err := rows.Scan(&id, &accID, &alias, &stamp); err != nil {
						return err
					}
					if _, need := missingAliasIDs[accID]; !need {
						return nil
					}
					at, ok := parseLedgerTimelineUTC(stamp)
					if !ok || !at.Before(endDay) {
						return nil
					}
					cur, exists := bestAlias[accID]
					if !exists || at.After(cur.at) || (at.Equal(cur.at) && id > cur.id) {
						bestAlias[accID] = aliasCandidate{alias: alias, at: at, id: id}
					}
					return nil
				}, mode); err != nil {
				return fmt.Errorf("查询账号消耗分布失败: %w", err)
			}
			for ak, ast := range accMap {
				if ak.accountID != "" && ast.AccountAlias == "" {
					if cand, ok := bestAlias[ak.accountID]; ok {
						ast.AccountAlias = cand.alias
					}
				}
			}
			for accID, opt := range filterAccMap {
				if opt.AccountAlias == "" {
					if cand, ok := bestAlias[accID]; ok {
						opt.AccountAlias = cand.alias
					}
				}
			}
		}

		for _, ast := range accMap {
			ast.ConsumedCU = RoundFloat(ast.ConsumedCU, 4)
			out.ByAccount = append(out.ByAccount, *ast)
		}
		slices.SortFunc(out.ByAccount, func(a, b AccountSpendStat) int {
			if c := cmp.Compare(b.ConsumedCU, a.ConsumedCU); c != 0 {
				return c
			}
			if c := cmp.Compare(a.AccountID, b.AccountID); c != 0 {
				return c
			}
			return cmp.Compare(a.AccountAlias, b.AccountAlias)
		})

		for _, opt := range filterAccMap {
			out.FilterAccounts = append(out.FilterAccounts, *opt)
		}
		slices.SortFunc(out.FilterAccounts, func(a, b AccountFilterOption) int {
			if c := cmp.Compare(b.RecordsCount, a.RecordsCount); c != 0 {
				return c
			}
			return cmp.Compare(a.AccountID, b.AccountID)
		})
	}

	// 3. 旧版合并冲回在精确 UTC 序下按 72 小时回看上限与估算余额限额摊销
	var settleRows []windowRecord
	for _, r := range records {
		if r.accountID == "" {
			continue
		}
		isEst := strings.HasPrefix(r.note, liveSettlementNotePrefix) && r.cuConsumed > 0
		isOff := strings.HasPrefix(r.note, liveSettlementOffsetNotePrefix) && r.cuConsumed < 0
		if isEst || isOff {
			settleRows = append(settleRows, r)
		}
	}
	slices.SortFunc(settleRows, func(a, b windowRecord) int {
		if c := cmp.Compare(a.accountID, b.accountID); c != 0 {
			return c
		}
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		aRank, bRank := 1, 1
		if a.cuConsumed > 0 {
			aRank = 0
		}
		if b.cuConsumed > 0 {
			bRank = 0
		}
		if c := cmp.Compare(aRank, bRank); c != 0 {
			return c
		}
		return cmp.Compare(a.id, b.id)
	})

	type legacyEstimate struct {
		gpu, node string
		at        time.Time
		left      float64
	}
	var account string
	var pending []legacyEstimate
	for _, r := range settleRows {
		if r.accountID != account {
			pending = pending[:0]
			account = r.accountID
		}
		if r.cuConsumed > 0 {
			pending = append(pending, legacyEstimate{gpu: r.gpuType, node: r.nodeID, at: r.at, left: cu.Round(r.cuConsumed)})
			continue
		}
		left := cu.Round(-r.cuConsumed)
		counted := map[string]bool{}
		for i := len(pending) - 1; i >= 0 && left > 0; i-- {
			e := &pending[i]
			if e.left <= 0 {
				continue
			}
			if !r.at.IsZero() && !e.at.IsZero() && r.at.Sub(e.at) > settlementDedupWindow {
				continue
			}
			if (r.nodeID != "" && e.node != r.nodeID) || (r.gpuType != "" && e.gpu != r.gpuType) {
				continue
			}
			take := min(left, e.left)
			if st := gpuMap[e.gpu]; r.gpuType == "" && st != nil && take > 0 {
				st.ConsumedCU -= take
				if !counted[e.gpu] {
					st.RecordsCount++
					counted[e.gpu] = true
				}
			}
			left = cu.Round(left - take)
			e.left = cu.Round(e.left - take)
		}
		for len(pending) > 0 && pending[len(pending)-1].left <= 0 {
			pending = pending[:len(pending)-1]
		}
	}

	out.ByGPU = finalizeGPUSpendStats(gpuMap)
	return nil
}

func querySummaryRows(ctx context.Context, reader ledgerReader, query string, visit func(*sql.Rows) error, args ...any) error {
	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if err := visit(rows); err != nil {
			return err
		}
	}
	return rows.Err()
}

// EstimateRunwayHours 以可调度余额和当前节点燃速计算续航，微额正余额至少显示 0.0001 小时。
func EstimateRunwayHours(dispatchableCU, rawBurnRate float64) *float64 {
	return cu.RunwayHours(dispatchableCU, rawBurnRate)
}

// ListRecords 按模式、账号、显卡与近 N 天条件分页查询算力消耗账单流水（公开接口单页上限 500 条）。
func (s *Service) ListRecords(
	ctx context.Context,
	modeParam, accountID, gpuType string,
	days, limit, offset int,
) ([]LedgerRecordOut, int, error) {
	return s.listFilteredRecords(ctx, ledgerRecordFilter{mode: modeParam, accountID: accountID, gpuType: gpuType, days: days}, limit, offset)
}

type ledgerRecordFilter struct {
	now                      time.Time
	mode, accountID, gpuType string
	days                     int
	gpuUnassigned            bool
}

func (s *Service) resolveRecordFilter(ctx context.Context, filter ledgerRecordFilter) (ledgerRecordFilter, error) {
	return s.resolveRecordFilterWithReader(ctx, s.store.Reader(), filter)
}

func (s *Service) resolveRecordFilterWithReader(ctx context.Context, reader ledgerReader, filter ledgerRecordFilter) (ledgerRecordFilter, error) {
	filter.now = s.nowUTC()
	filter.gpuType = strings.TrimSpace(filter.gpuType)
	if filter.gpuUnassigned && filter.gpuType != "" {
		return ledgerRecordFilter{}, fmt.Errorf("%w：不能同时筛选指定显卡档位和未关联显卡的流水", ErrInvalidLedgerInput)
	}
	filter.mode = s.resolveModeWithReader(ctx, reader, filter.mode)
	return filter, nil
}

func (s *Service) listFilteredRecords(ctx context.Context, query ledgerRecordFilter, limit, offset int) ([]LedgerRecordOut, int, error) {
	tx, err := s.beginReadSnapshot(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()
	filter, err := s.resolveRecordFilterWithReader(ctx, tx, query)
	if err != nil {
		return nil, 0, err
	}
	items, total, err := s.listRecordsWithMaxLimit(ctx, tx, filter, limit, offset, 500)
	if err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

type ledgerReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func (s *Service) listRecordsWithMaxLimit(
	ctx context.Context,
	reader ledgerReader,
	filter ledgerRecordFilter,
	limit, offset, maxLimit int,
) ([]LedgerRecordOut, int, error) {
	if maxLimit <= 0 {
		maxLimit = 500
	}
	if limit <= 0 || limit > maxLimit {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	baseWhere := []string{"mode = ?"}
	baseArgs := []any{filter.mode}
	if c := strings.TrimSpace(filter.accountID); c != "" {
		baseWhere = append(baseWhere, "account_id = ?")
		baseArgs = append(baseArgs, c)
	}
	if filter.gpuUnassigned {
		baseWhere = append(baseWhere, "gpu_type = ''")
	} else if filter.gpuType != "" {
		baseWhere = append(baseWhere, "gpu_type = ?")
		baseArgs = append(baseArgs, filter.gpuType)
	}
	baseClause := "WHERE " + strings.Join(baseWhere, " AND ")

	var hasNonCanonical int
	if err := reader.QueryRowContext(
		ctx,
		`SELECT CASE WHEN EXISTS(SELECT 1 FROM ledger_records `+baseClause+` AND `+utcTimelineIsNonCanonicalSQL+`) THEN 1 ELSE 0 END`,
		baseArgs...,
	).Scan(&hasNonCanonical); err != nil {
		return nil, 0, err
	}

	var rows *sql.Rows
	var total int
	var err error
	if hasNonCanonical != 0 {
		rows, total, err = s.precisePage(ctx, reader, "ledger_records", "id,account_id,account_alias,node_id,gpu_type,duration_minutes,cu_consumed,balance_adjustment_cu,mode,note,created_at", baseWhere, baseArgs, filter.now, filter.days, limit, offset)
	} else {
		where := append([]string(nil), baseWhere...)
		args := append([]any(nil), baseArgs...)
		if filter.days > 0 {
			start, end := UTCDayWindow(filter.now, filter.days)
			where = append(where, utcTimelineWindowSQL)
			args = append(args, start.Format(time.DateOnly), end.Format(time.DateOnly))
		}
		whereClause := "WHERE " + strings.Join(where, " AND ")

		if err := reader.QueryRowContext(ctx, "SELECT COUNT(1) FROM ledger_records "+whereClause, args...).Scan(&total); err != nil {
			return nil, 0, err
		}

		qArgs := append(append([]any{}, args...), limit, offset)
		rows, err = reader.QueryContext(
			ctx,
			`SELECT id, account_id, account_alias, node_id, gpu_type,
		        duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at
		 FROM ledger_records `+whereClause+`
		 ORDER BY `+s.timelineOrderSQL()+` LIMIT ? OFFSET ?`,
			qArgs...,
		)
	}
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items := make([]LedgerRecordOut, 0)
	for rows.Next() {
		var (
			r             LedgerRecordOut
			accID, nodeID sql.NullString
		)
		if scanErr := rows.Scan(&r.ID, &accID, &r.AccountAlias, &nodeID, &r.GPUType,
			&r.DurationMinutes, &r.CUConsumed, &r.BalanceAdjustmentCU, &r.Mode, &r.Note, &r.CreatedAt); scanErr != nil {
			return nil, 0, scanErr
		}
		if accID.Valid && accID.String != "" {
			v := accID.String
			r.AccountID = &v
		}
		if nodeID.Valid && nodeID.String != "" {
			v := nodeID.String
			r.NodeID = &v
		}
		r.AccountingCategory, _ = classifyLedgerRecord(r.Mode, r.Note, r.BalanceAdjustmentCU)
		if canonicalUTC, ok := NormalizeLedgerTimestampUTC(r.CreatedAt); ok {
			r.CreatedAtUTC = canonicalUTC
		}
		items = append(items, r)
	}
	return items, total, rows.Err()
}

// ExportRecordsCSV 导出符合筛选条件的算力账单明细为带 UTF-8 BOM 的安全 CSV 字节流（防电子表格公式注入，上限 5000 条）。
func (s *Service) ExportRecordsCSV(ctx context.Context, modeParam, accountID, gpuType string, days int) ([]byte, string, error) {
	export, err := s.exportRecordsCSV(ctx, ledgerRecordFilter{mode: modeParam, accountID: accountID, gpuType: gpuType, days: days})
	return export.body, export.filename, err
}

type ledgerCSV struct {
	body            []byte
	filename        string
	exported        int
	matched         int
	accountingBasis string
}

// 多次查询组成同一份导出时，PostgreSQL 需要可重复读，SQLite 的只读事务会固定 WAL 快照。
func (s *Service) beginReadSnapshot(ctx context.Context) (*sql.Tx, error) {
	opts := &sql.TxOptions{ReadOnly: true}
	if s.store.Dialect == db.DialectPostgres {
		opts.Isolation = sql.LevelRepeatableRead
	}
	return s.store.Reader().BeginTx(ctx, opts)
}

func (s *Service) exportRecordsCSV(ctx context.Context, query ledgerRecordFilter) (ledgerCSV, error) {
	const maxExportRows = 5000
	tx, err := s.beginReadSnapshot(ctx)
	if err != nil {
		return ledgerCSV{}, err
	}
	defer tx.Rollback()
	filter, err := s.resolveRecordFilterWithReader(ctx, tx, query)
	if err != nil {
		return ledgerCSV{}, err
	}
	items, matched, err := s.listRecordsWithMaxLimit(ctx, tx, filter, maxExportRows, 0, maxExportRows)
	if err != nil {
		return ledgerCSV{}, err
	}
	if err := tx.Commit(); err != nil {
		return ledgerCSV{}, err
	}
	var buf bytes.Buffer
	// 写入 UTF-8 BOM，确保 Excel 直接双击打开中文零乱码。
	buf.Write([]byte{0xEF, 0xBB, 0xBF})
	w := csv.NewWriter(&buf)
	_ = w.Write([]string{"流水编号", "入账时间(UTC)", "所属账号", "显卡档位", "计费时长(分钟)", "消耗计算单元(CU)", "余额校准调整(CU)", "运行口径", "统计口径分类", "备注"})
	for _, r := range items {
		alias := r.AccountAlias
		if alias == "" && r.AccountID != nil {
			alias = *r.AccountID
		}
		_, categoryLabel := classifyLedgerRecord(r.Mode, r.Note, r.BalanceAdjustmentCU)
		_ = w.Write([]string{
			sanitizeCSVCell(r.ID),
			sanitizeCSVCell(r.CreatedAt),
			sanitizeCSVCell(alias),
			sanitizeCSVCell(r.GPUType),
			fmt.Sprintf("%.2f", r.DurationMinutes),
			fmt.Sprintf("%.4f", r.CUConsumed),
			fmt.Sprintf("%.4f", r.BalanceAdjustmentCU),
			sanitizeCSVCell(r.Mode),
			sanitizeCSVCell(categoryLabel),
			sanitizeCSVCell(r.Note),
		})
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return ledgerCSV{}, err
	}
	filename := fmt.Sprintf("colab-nexus-ledger-%s.csv", filter.now.Format("20060102"))
	basisHeader := "live:official_vs_local_estimate"
	if filter.mode == string(core.ModeSimulation) {
		basisHeader = "simulation:local_simulated"
	}
	return ledgerCSV{body: buf.Bytes(), filename: filename, exported: len(items), matched: matched, accountingBasis: basisHeader}, nil
}

func sanitizeCSVCell(v string) string {
	trimmed := strings.TrimLeftFunc(strings.TrimSpace(v), func(r rune) bool { return unicode.IsControl(r) || unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) })
	if trimmed == "" {
		return ""
	}
	switch trimmed[0] {
	case '=', '+', '-', '@':
		return "'" + trimmed
	default:
		return trimmed
	}
}

const (
	// liveBalanceSyncNotePrefix 与 pool.LiveBalanceSyncLedgerNotePrefix 保持一致（避免 ledger 反向依赖 pool）。
	liveBalanceSyncNotePrefix = "谷歌官方账单余额同步实扣"
	// liveSettlementNotePrefix 与 accounts 停机估算流水备注前缀保持一致，用于 72 小时结算窗清理保护与显卡归并。
	liveSettlementNotePrefix = "节点停机估算"
	// liveSettlementOffsetNotePrefix 与 accounts 停机估算冲回流水备注前缀保持一致，用于 72 小时结算窗清理保护与显卡归并。
	liveSettlementOffsetNotePrefix = "停机估算冲回"
	// settlementDedupWindow 与 pool 停机结算的最长回看窗口一致。
	settlementDedupWindow = 72 * time.Hour
)

func isLocalEstimateOrOffsetNote(note string) bool {
	return strings.HasPrefix(note, liveSettlementNotePrefix) ||
		strings.HasPrefix(note, liveSettlementOffsetNotePrefix)
}

func classifyLedgerRecord(mode, note string, balanceAdj float64) (code, label string) {
	if balanceAdj != 0 {
		return "balance_adjustment", "账号余额调整（原因未确认）"
	}
	if mode == string(core.ModeSimulation) {
		return "simulation", "仿真演练记账"
	}
	switch {
	case strings.HasPrefix(note, liveSettlementNotePrefix):
		return "local_stop_estimate", "本地停机估算（待官方对账）"
	case strings.HasPrefix(note, liveSettlementOffsetNotePrefix):
		return "estimate_offset", "停机估算冲回"
	case strings.HasPrefix(note, liveBalanceSyncNotePrefix):
		return "official_confirmed", "谷歌官方已确认实扣"
	default:
		return "official_confirmed", "官方或历史已确认记账"
	}
}

func buildConsumptionBasisNote(mode string, todayIncludesEstimate bool) string {
	if mode == string(core.ModeSimulation) {
		return "仿真演练本地记账口径，不涉及谷歌云端真实扣费"
	}
	if todayIncludesEstimate {
		return "真实模式本地净记账（含待官方对账的本地停机估算或冲回差额，已拆分官方已确认与本地暂估明细）"
	}
	return "真实模式官方对账已确认净消耗（每日曲线与导出明细均已区分官方实扣与本地停机估算）"
}

func isProtectedSettlementRecord(note string, balanceAdj float64) bool {
	if balanceAdj != 0 {
		return true
	}
	return strings.HasPrefix(note, liveBalanceSyncNotePrefix) ||
		strings.HasPrefix(note, liveSettlementNotePrefix) ||
		strings.HasPrefix(note, liveSettlementOffsetNotePrefix)
}

// PruneRecords 按保留天数清理过旧的历史账单流水（支持按口径仅清理演练模式记录）。
func (s *Service) PruneRecords(ctx context.Context, olderThanDays int, modeParam, actor string) (int64, error) {
	if olderThanDays < 0 || olderThanDays > 3650 {
		return 0, fmt.Errorf("%w: 保留天数必须在 0 至 3650 天之间", ErrInvalidLedgerInput)
	}
	now := s.nowUTC()
	cutoffTime := now.AddDate(0, 0, -olderThanDays)
	cutoffKey := formatUTCTimelineKey(cutoffTime)
	cleanMode := strings.ToLower(strings.TrimSpace(modeParam))
	if cleanMode != "" && cleanMode != string(core.ModeLive) && cleanMode != string(core.ModeSimulation) {
		return 0, fmt.Errorf("%w: 运行口径仅允许 live、simulation 或留空", ErrInvalidLedgerInput)
	}

	// 停机结算与冲回闭环依赖近 72 小时（含边界 >=）内的官方余额同步实扣、节点停机估算、停机估算冲回与余额校准流水，清理时必须完整保护。
	settleGuardTime := now.Add(-settlementDedupWindow)
	settleGuardKey := formatUTCTimelineKey(settleGuardTime)
	const keepSettlementRefs = ` AND NOT (mode = 'live' AND (` + utcTimelineKeySQL + `) >= ? AND (note LIKE ? OR note LIKE ? OR note LIKE ? OR balance_adjustment_cu <> 0))`
	var deleted int64
	err := db.RunWithRetry(ctx, 5, func() error {
		deleted = 0
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		var (
			res sql.Result
			e   error
		)
		if cleanMode != "" {
			res, e = tx.ExecContext(ctx, `DELETE FROM ledger_records WHERE mode = ? AND `+utcTimelineIsCanonicalSQL+` AND (`+utcTimelineKeySQL+`) <= ?`+keepSettlementRefs,
				cleanMode, cutoffKey, settleGuardKey,
				liveBalanceSyncNotePrefix+"%", liveSettlementNotePrefix+"%", liveSettlementOffsetNotePrefix+"%")
		} else {
			res, e = tx.ExecContext(ctx, `DELETE FROM ledger_records WHERE `+utcTimelineIsCanonicalSQL+` AND (`+utcTimelineKeySQL+`) <= ?`+keepSettlementRefs,
				cutoffKey, settleGuardKey,
				liveBalanceSyncNotePrefix+"%", liveSettlementNotePrefix+"%", liveSettlementOffsetNotePrefix+"%")
		}
		if e != nil {
			return e
		}
		if n, _ := res.RowsAffected(); n > 0 {
			deleted += n
		}

		// 对含非零时区偏移、小写 z 等非标准时间行按真实 UTC 时刻精确裁定，严防负偏移提前失去 72 小时结算保护。
		nonCanonQuery := `SELECT id, mode, COALESCE(note, ''), balance_adjustment_cu, created_at FROM ledger_records WHERE ` + utcTimelineIsNonCanonicalSQL
		nonCanonArgs := make([]any, 0, 1)
		if cleanMode != "" {
			nonCanonQuery = `SELECT id, mode, COALESCE(note, ''), balance_adjustment_cu, created_at FROM ledger_records WHERE mode = ? AND ` + utcTimelineIsNonCanonicalSQL
			nonCanonArgs = append(nonCanonArgs, cleanMode)
		}
		rows, qErr := tx.QueryContext(ctx, nonCanonQuery, nonCanonArgs...)
		if qErr != nil {
			return qErr
		}
		var toDelete []string
		for rows.Next() {
			var id, rowMode, note, rawTS string
			var adj float64
			if scanErr := rows.Scan(&id, &rowMode, &note, &adj, &rawTS); scanErr != nil {
				rows.Close()
				return scanErr
			}
			if parsed, ok := parseLedgerTimelineUTC(rawTS); ok {
				if parsed.After(cutoffTime) {
					continue
				}
				if rowMode == string(core.ModeLive) && !parsed.Before(settleGuardTime) && isProtectedSettlementRecord(note, adj) {
					continue
				}
				toDelete = append(toDelete, id)
				continue
			}
			if rawTS <= cutoffKey {
				if rowMode == string(core.ModeLive) && rawTS >= settleGuardKey && isProtectedSettlementRecord(note, adj) {
					continue
				}
				toDelete = append(toDelete, id)
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return rowsErr
		}
		rows.Close()

		for batch := range slices.Chunk(toDelete, 256) {
			placeholders := strings.Repeat("?,", len(batch)-1) + "?"
			args := make([]any, len(batch))
			for i, id := range batch {
				args[i] = id
			}
			dRes, dErr := tx.ExecContext(ctx, `DELETE FROM ledger_records WHERE id IN (`+placeholders+`)`, args...)
			if dErr != nil {
				return dErr
			}
			if n, _ := dRes.RowsAffected(); n > 0 {
				deleted += n
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, fmt.Errorf("清理历史账单流水失败: %w", err)
	}
	s.writeAudit(ctx, actor, "ledger.records_pruned", "ledger_records", "ok",
		fmt.Sprintf("已清理 %d 天前的历史账单流水 %d 条（口径：%s）", olderThanDays, deleted, cleanMode),
		map[string]any{"older_than_days": olderThanDays, "mode": cleanMode, "deleted_count": deleted})
	return deleted, nil
}

func auditLogBaseFilter(action, actor, statusFilter string) ([]string, []any) {
	where := make([]string, 0, 4)
	args := make([]any, 0, 6)
	if c := strings.TrimSpace(action); c != "" {
		where = append(where, `LOWER(action) LIKE LOWER(?) ESCAPE '\'`)
		args = append(args, "%"+escapeLikePattern(c)+"%")
	}
	if c := strings.TrimSpace(actor); c != "" {
		where = append(where, "actor = ?")
		args = append(args, c)
	}
	if c := strings.TrimSpace(statusFilter); c != "" {
		where = append(where, "status = ?")
		args = append(args, c)
	}
	return where, args
}

func auditLogFilter(now time.Time, action, actor, statusFilter string, days int) (string, []any) {
	where, args := auditLogBaseFilter(action, actor, statusFilter)
	if days > 0 {
		start, end := UTCDayWindow(now, days)
		where = append(where, utcTimelineWindowSQL)
		args = append(args, start.Format(time.DateOnly), end.Format(time.DateOnly))
	}

	whereClause := ""
	if len(where) > 0 {
		whereClause = "WHERE " + strings.Join(where, " AND ")
	}
	return whereClause, args
}

// ListAuditLogs 在一致只读快照中分页倒序检索系统安全与操作审计日志。
func (s *Service) ListAuditLogs(
	ctx context.Context,
	action, actor, statusFilter string,
	days, limit, offset int,
) ([]AuditLogOut, int, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}

	now := s.nowUTC()
	tx, err := s.beginReadSnapshot(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer tx.Rollback()

	baseWhere, baseArgs := auditLogBaseFilter(action, actor, statusFilter)
	nonCanonWhere := append(append([]string(nil), baseWhere...), utcTimelineIsNonCanonicalSQL)
	var hasNonCanonical int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT CASE WHEN EXISTS(SELECT 1 FROM audit_logs WHERE `+strings.Join(nonCanonWhere, " AND ")+`) THEN 1 ELSE 0 END`,
		baseArgs...,
	).Scan(&hasNonCanonical); err != nil {
		return nil, 0, err
	}

	var rows *sql.Rows
	var total int
	if hasNonCanonical != 0 {
		rows, total, err = s.precisePage(ctx, tx, "audit_logs", "id,actor,action,resource,status,detail,metadata_json,created_at", baseWhere, baseArgs, now, days, limit, offset)
	} else {
		whereClause, args := auditLogFilter(now, action, actor, statusFilter, days)

		if err := tx.QueryRowContext(ctx, "SELECT COUNT(1) FROM audit_logs "+whereClause, args...).Scan(&total); err != nil {
			return nil, 0, err
		}

		qArgs := append(append([]any{}, args...), limit, offset)
		rows, err = tx.QueryContext(
			ctx,
			`SELECT id, actor, action, resource, status, detail, metadata_json, created_at
		 FROM audit_logs `+whereClause+`
		 ORDER BY `+s.timelineOrderSQL()+` LIMIT ? OFFSET ?`,
			qArgs...,
		)
	}
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()

	items := make([]AuditLogOut, 0)
	for rows.Next() {
		var (
			a       AuditLogOut
			metaRaw string
		)
		if scanErr := rows.Scan(&a.ID, &a.Actor, &a.Action, &a.Resource, &a.Status, &a.Detail, &metaRaw, &a.CreatedAt); scanErr != nil {
			return nil, 0, scanErr
		}
		a.Metadata = make(map[string]any)
		_ = json.Unmarshal([]byte(metaRaw), &a.Metadata)
		if canonicalUTC, ok := NormalizeLedgerTimestampUTC(a.CreatedAt); ok {
			a.CreatedAtUTC = canonicalUTC
		}
		items = append(items, a)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// ExportAuditLogs 从同一份已提交快照取得总数和最多一万条可导出的审计字段。
func (s *Service) ExportAuditLogs(ctx context.Context, action, actor, statusFilter string, days int) (AuditExportOut, error) {
	now := s.nowUTC()
	tx, err := s.beginReadSnapshot(ctx)
	if err != nil {
		return AuditExportOut{}, err
	}
	defer tx.Rollback()

	baseWhere, baseArgs := auditLogBaseFilter(action, actor, statusFilter)
	nonCanonWhere := append(append([]string(nil), baseWhere...), utcTimelineIsNonCanonicalSQL)
	var hasNonCanonical int
	if err := tx.QueryRowContext(
		ctx,
		`SELECT CASE WHEN EXISTS(SELECT 1 FROM audit_logs WHERE `+strings.Join(nonCanonWhere, " AND ")+`) THEN 1 ELSE 0 END`,
		baseArgs...,
	).Scan(&hasNonCanonical); err != nil {
		return AuditExportOut{}, err
	}

	var rows *sql.Rows
	out := AuditExportOut{ExportedAt: now, WindowDays: days, Sanitized: true, Items: []AuditExportItem{}}
	if hasNonCanonical != 0 {
		rows, out.Total, err = s.precisePage(ctx, tx, "audit_logs", "created_at,actor,action,resource,status,detail", baseWhere, baseArgs, now, days, 10000, 0)
	} else {
		filter, args := auditLogFilter(now, action, actor, statusFilter, days)
		rows, err = tx.QueryContext(ctx, `SELECT created_at, actor, action, resource, status, detail, COUNT(*) OVER()
		FROM audit_logs `+filter+` ORDER BY `+s.timelineOrderSQL()+` LIMIT 10000`, args...)
	}
	if err != nil {
		return AuditExportOut{}, err
	}
	defer rows.Close()

	for rows.Next() {
		var item AuditExportItem
		dest := []any{&item.CreatedAt, &item.Actor, &item.Action, &item.Resource, &item.Status, &item.Detail}
		if hasNonCanonical == 0 {
			dest = append(dest, &out.Total)
		}
		if err := rows.Scan(dest...); err != nil {
			return AuditExportOut{}, err
		}
		if item.Actor == "" {
			item.Actor = "系统"
		}
		out.Items = append(out.Items, item)
	}
	if err := rows.Err(); err != nil {
		return AuditExportOut{}, err
	}
	if err := tx.Commit(); err != nil {
		return AuditExportOut{}, err
	}
	return out, nil
}

func (s *Service) writeAudit(ctx context.Context, actor, action, resource, status, detail string, meta map[string]any) {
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
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	err := db.RunWithRetry(ctx, 3, func() error {
		_, err := s.store.SQL.ExecContext(
			ctx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"aud-"+uuid.NewString()[:12], actor, action, resource, status, detail, metaRaw, s.nowISO(),
		)
		return err
	})
	if err != nil {
		slog.Error("写入账本审计失败", "action", action, "error_type", fmt.Sprintf("%T", err))
	}
}

// escapeLikePattern 转义模糊匹配通配符（反斜杠、百分号与下划线），防止用户搜索词被当作 SQL 通配符扩大范围。
func escapeLikePattern(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(raw)
}
