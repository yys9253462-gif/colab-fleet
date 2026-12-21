// 本文件实现系统开箱就绪评分、分项健康体检、90 天临期预警、近期失败登录统计与存储占用概览（GET /api/system/preflight）。
package ledger

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const preflightCacheTTL = 5 * time.Second

// PreflightCheckItem 描述单条系统就绪与安全健康体检项。
type PreflightCheckItem struct {
	Key         string `json:"key" doc:"体检项标识"`
	Label       string `json:"label" doc:"体检项中文标题"`
	Status      string `json:"status" doc:"状态（ok/warn/fail）"`
	Detail      string `json:"detail" doc:"中文诊断详情"`
	ActionRoute string `json:"action_route,omitempty" doc:"建议一键跳转修复的前端路由"`
}

// PreflightReportOut 汇总系统就绪度评分、安全体检明细、临期算力、异常登录与库容量概览。
type PreflightReportOut struct {
	ReadyScore            int                  `json:"ready_score" doc:"综合就绪度评分（0~100）"`
	Checks                []PreflightCheckItem `json:"checks" doc:"分项健康与安全体检清单"`
	ExpiringSoonCU        float64              `json:"expiring_soon_cu" doc:"14 天内临期计算单元总额"`
	ExpiringAccountsCount int                  `json:"expiring_accounts_count" doc:"存在临期批次的账号数量"`
	RecentFailedLogins    int                  `json:"recent_failed_logins" doc:"近 7 天管理员失败登录次数"`
	LockedSourcesCount    int                  `json:"locked_sources_count" doc:"当前触发防爆破锁定的来源数"`
	ActiveSessionsCount   int                  `json:"active_sessions_count" doc:"当前有效管理会话数量"`
	DBSizeBytes           int64                `json:"db_size_bytes" doc:"本地数据库文件占用字节数"`
	TableCounts           map[string]int       `json:"table_counts" doc:"核心业务表当前记录行数"`
	Mode                  string               `json:"mode" doc:"当前运行模式"`
	CheckedAt             string               `json:"checked_at" doc:"体检执行时间（UTC）"`
}

type preflightCacheEntry struct {
	report    PreflightReportOut
	expiresAt time.Time
	lockouts  int
}

// InvalidatePreflightCache 主动清空系统体检 5 秒微缓存并递增代际，阻断并发在途的旧模式体检结果回填污染缓存。
func (s *Service) InvalidatePreflightCache() {
	s.preflightMu.Lock()
	s.preflightCacheGen++
	s.preflightCache = nil
	s.preflightMu.Unlock()
}

// clonePreflightReport 深拷贝体检报告切片与映射，避免并发调用方读写共享切片。
func clonePreflightReport(src PreflightReportOut) PreflightReportOut {
	cp := src
	if src.Checks != nil {
		cp.Checks = make([]PreflightCheckItem, len(src.Checks))
		copy(cp.Checks, src.Checks)
	}
	if src.TableCounts != nil {
		cp.TableCounts = make(map[string]int, len(src.TableCounts))
		for k, v := range src.TableCounts {
			cp.TableCounts[k] = v
		}
	}
	return cp
}

// GetPreflight 执行一次性轻量系统就绪度与安全健康体检（默认启用 5 秒并发安全微缓存），供总览页与设置页直接消费。
func (s *Service) GetPreflight(ctx context.Context) (PreflightReportOut, error) {
	return s.GetPreflightWithFresh(ctx, false)
}

// 同账号、同到期时间的有效余额先在库内汇总。历史时间可能带时区或小数秒，按 UTC 时刻判断 (now, now+14天]。
func (s *Service) preflightExpiry(ctx context.Context, now time.Time) (float64, int, error) {
	return s.preflightExpiryWithReader(ctx, s.store.Reader(), now)
}

func (s *Service) preflightExpiryWithReader(ctx context.Context, reader ledgerReader, now time.Time) (float64, int, error) {
	rows, err := reader.QueryContext(ctx, `
		SELECT b.account_id, b.expires_at, SUM(b.remaining_cu)
		FROM cu_batches b JOIN accounts ON accounts.id = b.account_id
		WHERE b.remaining_cu > 0
		  AND b.expiry_confirmed = 1
		  AND accounts.status NOT IN ('frozen','paused','disabled','expired')
		  AND accounts.role IN ('compute', 'hybrid')
		  AND `+core.AccountBalanceReportedSQL+`
		GROUP BY b.account_id, b.expires_at
		ORDER BY b.account_id, b.expires_at`)
	if err != nil {
		return 0, 0, err
	}
	defer rows.Close()
	cutoff := now.Add(cu.ExpiringSoonDays * 24 * time.Hour)
	var total float64
	var count int
	var previous string
	for rows.Next() {
		var id, raw string
		var amount float64
		if err := rows.Scan(&id, &raw, &amount); err != nil {
			return 0, 0, err
		}
		end, ok := core.ParseUTCTimestamp(raw)
		if !ok || !end.After(now) || end.After(cutoff) {
			continue
		}
		total += amount
		if count == 0 || id != previous {
			count++
			previous = id
		}
	}
	return cu.Round(total), count, rows.Err()
}

// GetPreflightWithFresh 执行系统就绪度与安全健康体检；传入 fresh=true 时跳过 5 秒微缓存强制重查。
func (s *Service) GetPreflightWithFresh(ctx context.Context, fresh bool) (PreflightReportOut, error) {
	mode := s.resolveMode(ctx, "")
	lockouts := 0
	if s.lockoutCounterFn != nil {
		lockouts = s.lockoutCounterFn()
	}

	// 仅在非自定义测试时钟且未要求强刷时尝试命中 5 秒微缓存（锁定数变化或模式不匹配自动失效）。
	var cacheGen uint64
	if !s.customNow {
		realNow := time.Now()
		s.preflightMu.Lock()
		cacheGen = s.preflightCacheGen
		if !fresh {
			if entry, ok := s.preflightCache[mode]; ok &&
				realNow.Before(entry.expiresAt) &&
				entry.lockouts == lockouts &&
				entry.report.Mode == mode {
				s.preflightMu.Unlock()
				return clonePreflightReport(entry.report), nil
			}
		}
		s.preflightMu.Unlock()
	}

	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	sevenDaysAgo := now.AddDate(0, 0, -7)
	sevenDaysAgoKey := formatUTCTimelineKey(sevenDaysAgo)
	// 用提前 1 天的 10 位日期作索引范围下界，确保直击 idx_audit_action_time(action, created_at)
	// 且兼容空格分隔（' ' < 'T'）与规范时区行；非规范行仍由紧随其后的慢路径全量兜底。
	sevenDaysAgoDateFloor := sevenDaysAgo.UTC().AddDate(0, 0, -1).Format("2006-01-02")

	tx, err := s.beginReadSnapshot(ctx)
	if err != nil {
		return PreflightReportOut{}, fmt.Errorf("开启系统体检只读快照失败: %w", err)
	}
	defer tx.Rollback()
	mode = s.resolveModeWithReader(ctx, tx, "")

	report := PreflightReportOut{
		Checks:             make([]PreflightCheckItem, 0, 6),
		TableCounts:        make(map[string]int, 8),
		LockedSourcesCount: lockouts,
		Mode:               mode,
		CheckedAt:          nowISO,
	}

	// SQL 1：单次往返合并 8 张核心表行数 + 管理员安全态 + 有效会话 + 近 7 天失败登录（统一时间轴键）。
	var (
		cntAccounts, cntPoolNodes, cntDeployments, cntLedger   int
		cntAudits, cntProxies, cntGatewayKeys, cntAdminSession int
		initialized, usingDefault, nonCanonicalFailed          int
	)
	coreErr := tx.QueryRowContext(
		ctx,
		`SELECT
		   (SELECT COUNT(1) FROM accounts),
		   (SELECT COUNT(1) FROM pool_nodes),
		   (SELECT COUNT(1) FROM recipe_deployments),
		   (SELECT COUNT(1) FROM ledger_records),
		   (SELECT COUNT(1) FROM audit_logs),
		   (SELECT COUNT(1) FROM proxy_nodes),
		   (SELECT COUNT(1) FROM gateway_keys),
		   (SELECT COUNT(1) FROM admin_sessions),
		   (SELECT COUNT(1) FROM admin_auth WHERE id = 1),
		   (SELECT COALESCE(MAX(using_default_password), 0) FROM admin_auth WHERE id = 1),
		   (SELECT COUNT(1) FROM admin_sessions WHERE revoked = 0 AND expires_at > ?),
		   (SELECT COUNT(1) FROM audit_logs WHERE action = 'auth.login_failed' AND created_at >= ? AND `+utcTimelineIsCanonicalSQL+` AND (`+utcTimelineKeySQL+`) >= ?),
		   (SELECT CASE WHEN EXISTS(SELECT 1 FROM audit_logs WHERE action = 'auth.login_failed' AND `+utcTimelineIsNonCanonicalSQL+`) THEN 1 ELSE 0 END)`,
		nowISO, sevenDaysAgoDateFloor, sevenDaysAgoKey,
	).Scan(
		&cntAccounts, &cntPoolNodes, &cntDeployments, &cntLedger,
		&cntAudits, &cntProxies, &cntGatewayKeys, &cntAdminSession,
		&initialized, &usingDefault, &report.ActiveSessionsCount, &report.RecentFailedLogins,
		&nonCanonicalFailed,
	)
	if coreErr != nil {
		// 查询失败时各项均为 0，若继续会误报"管理员口令未初始化"等结论，直接返回错误。
		return report, fmt.Errorf("读取系统核心状态失败: %w", coreErr)
	}
	if nonCanonicalFailed != 0 {
		rows, qErr := tx.QueryContext(ctx, `SELECT created_at FROM audit_logs WHERE action = 'auth.login_failed' AND `+utcTimelineIsNonCanonicalSQL)
		if qErr != nil {
			return report, fmt.Errorf("读取非标准时间失败登录记录失败: %w", qErr)
		}
		for rows.Next() {
			var rawTS string
			if scanErr := rows.Scan(&rawTS); scanErr != nil {
				rows.Close()
				return report, fmt.Errorf("读取非标准时间失败登录记录失败: %w", scanErr)
			}
			if parsed, ok := parseLedgerTimelineUTC(rawTS); ok && !parsed.Before(sevenDaysAgo) {
				report.RecentFailedLogins++
			}
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			rows.Close()
			return report, fmt.Errorf("读取非标准时间失败登录记录失败: %w", rowsErr)
		}
		rows.Close()
	}
	report.TableCounts["accounts"] = cntAccounts
	report.TableCounts["pool_nodes"] = cntPoolNodes
	report.TableCounts["recipe_deployments"] = cntDeployments
	report.TableCounts["ledger_records"] = cntLedger
	report.TableCounts["audit_logs"] = cntAudits
	report.TableCounts["proxy_nodes"] = cntProxies
	report.TableCounts["gateway_keys"] = cntGatewayKeys
	report.TableCounts["admin_sessions"] = cntAdminSession

	if s.store == nil || s.store.Dialect != db.DialectPostgres {
		if s.settings.DBPath != "" {
			// SE-OPS-12③：SQLite WAL 模式下实时写入大量停留在 -wal/-shm，三者体积一并计入避免体检低报。
			var total int64
			for _, suffix := range []string{"", "-wal", "-shm"} {
				if fi, err := os.Stat(s.settings.DBPath + suffix); err == nil && fi.Mode().IsRegular() {
					total += fi.Size()
				}
			}
			report.DBSizeBytes = total
		}
	}

	// SQL 2：单次往返合并算力来源、代理池、在线/游离节点与活跃部署统计（严禁吞错返回假零结果或写入缓存）。
	// S64-A29-03：真实云端模式下排除既无网页凭据又无已注册 CLI 环境的空壳账号，与新手引导口径对齐。
	var (
		activeAccs, sshNodes         int
		enabledProxies, healthyProxy int
		onlineNodes, orphanNodes     int
		runningDeps, activeKeys      int
	)
	if stateErr := tx.QueryRowContext(
		ctx,
		`SELECT
		   (SELECT COUNT(1) FROM accounts WHERE status = 'active' AND role IN ('compute', 'hybrid')
		      AND (? = 'simulation'
		           OR credentials_encrypted <> ''
		           OR EXISTS (SELECT 1 FROM cli_account_environments e WHERE e.result_status = 'registered' AND e.id = accounts.cli_profile_dir AND e.account_id = accounts.id))),
		   (SELECT COUNT(1) FROM pool_nodes WHERE source_type = 'ssh' AND mode = ? AND status IN ('running','warm')),
		   (SELECT COUNT(1) FROM proxy_nodes WHERE enabled = 1),
		   (SELECT COUNT(1) FROM proxy_nodes WHERE enabled = 1 AND last_test_ok = 1),
		   (SELECT COUNT(1) FROM pool_nodes WHERE mode = ? AND status IN ('running', 'warm')),
		   (SELECT COUNT(1) FROM pool_nodes WHERE mode = ? AND status = 'orphan'),
		   (SELECT COUNT(1) FROM recipe_deployments WHERE mode = ? AND status = 'running')`,
		mode, mode, mode, mode, mode,
	).Scan(
		&activeAccs, &sshNodes,
		&enabledProxies, &healthyProxy,
		&onlineNodes, &orphanNodes,
		&runningDeps,
	); stateErr != nil {
		return report, fmt.Errorf("读取系统运行态统计失败: %w", stateErr)
	}
	// S64-A29-03：活跃网关密钥必须排除已过期密钥与非当前运行模式的固定模型密钥。
	keyRows, keyErr := tx.QueryContext(
		ctx,
		`SELECT COALESCE(expires_at, '') FROM gateway_keys WHERE enabled = 1 AND (COALESCE(fixed_mode, '') = '' OR fixed_mode = ?)`,
		mode,
	)
	if keyErr != nil {
		return report, fmt.Errorf("读取系统活跃网关密钥失败: %w", keyErr)
	}
	for keyRows.Next() {
		var rawExp string
		if scanErr := keyRows.Scan(&rawExp); scanErr != nil {
			keyRows.Close()
			return report, fmt.Errorf("读取网关密钥有效期失败: %w", scanErr)
		}
		exp := strings.TrimSpace(rawExp)
		if exp != "" {
			if expTime, ok := parseLedgerTimelineUTC(exp); ok && !expTime.After(now) {
				continue
			}
		}
		activeKeys++
	}
	if keyRowsErr := keyRows.Err(); keyRowsErr != nil {
		keyRows.Close()
		return report, fmt.Errorf("读取系统活跃网关密钥失败: %w", keyRowsErr)
	}
	keyRows.Close()

	// SQL 3：只统计活跃且余额已公开账号的临期批次，读取失败时不缓存空结果。
	amount, accounts, err := s.preflightExpiryWithReader(ctx, tx, now)
	if err != nil {
		return report, fmt.Errorf("读取临期计算单元失败: %w", err)
	}
	settingsSnap, settingsSnapErr := s.readSettings(ctx, tx)
	if err := tx.Commit(); err != nil {
		return report, fmt.Errorf("提交系统体检只读快照失败: %w", err)
	}
	// PostgreSQL 库体积查询独立放在快照事务之外执行，彻底避免权限受限或超时报错引发 25P02 污染整组体检事务。
	if s.store != nil && s.store.Dialect == db.DialectPostgres {
		if sizeErr := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(pg_database_size(current_database()), 0)`).Scan(&report.DBSizeBytes); sizeErr != nil {
			slog.Warn("查询 PostgreSQL 数据库体积失败（已降级为 0）", "error", core.RedactSecrets(sizeErr.Error()))
		}
	}
	report.ExpiringSoonCU, report.ExpiringAccountsCount = amount, accounts

	// 1. 管理员安全口令与活跃会话检查（20 分）。
	score := 0
	if initialized > 0 && usingDefault == 0 {
		score += 20
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "admin_security", Label: "管理员口令安全", Status: "ok",
			Detail: fmt.Sprintf("已启用自定义高强度管理员口令（当前活跃会话 %d 台）", report.ActiveSessionsCount),
		})
	} else {
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "admin_security", Label: "管理员口令安全", Status: "fail",
			Detail: "管理员口令尚未初始化或仍为默认口令，请尽快修改", ActionRoute: "/settings?tab=security",
		})
	}

	// 2. 算力来源就绪（活跃计算账号或自有 SSH 主机，25 分）。
	if activeAccs > 0 || sshNodes > 0 {
		score += 25
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "compute_sources", Label: "算力来源接入", Status: "ok",
			Detail: fmt.Sprintf("已接入 %d 个健康算力账号、%d 台在线自有主机", activeAccs, sshNodes),
		})
	} else {
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "compute_sources", Label: "算力来源接入", Status: "fail",
			Detail: "尚无可用算力账号或自有主机，请先接入算力来源", ActionRoute: "/accounts",
		})
	}

	// 3. 多国家代理节点池连通性（15 分）。
	if healthyProxy > 0 {
		score += 15
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "proxy_pool", Label: "多区域代理池", Status: "ok",
			Detail: fmt.Sprintf("已有 %d 个测活通过的可用代理节点（共启用 %d 个）", healthyProxy, enabledProxies),
		})
	} else if enabledProxies > 0 {
		score += 8
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "proxy_pool", Label: "多区域代理池", Status: "warn",
			Detail: fmt.Sprintf("已导入 %d 个节点但尚未完成测活通过，建议执行一键测活", enabledProxies), ActionRoute: "/proxies",
		})
	} else {
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "proxy_pool", Label: "多区域代理池", Status: "warn",
			Detail: "尚未导入代理订阅，当前仅支持本机直连抢卡", ActionRoute: "/proxies",
		})
	}

	// 4. 在线显卡节点与游离风险（15 分）。
	if onlineNodes > 0 && orphanNodes == 0 {
		score += 15
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "gpu_nodes", Label: "显卡池", Status: "ok",
			Detail: fmt.Sprintf("当前有 %d 台在线显卡待命或运行，无游离计费实例", onlineNodes),
		})
	} else if orphanNodes > 0 {
		score += 8
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "gpu_nodes", Label: "显卡池", Status: "warn",
			Detail: fmt.Sprintf("发现 %d 台云端游离实例正在计费，请及时核实或释放停费", orphanNodes), ActionRoute: "/gpu-pool",
		})
	} else {
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "gpu_nodes", Label: "显卡池", Status: "warn",
			Detail: "当前暂无在线显卡，可前往多区域抢卡获取云端算力", ActionRoute: "/racer",
		})
	}

	// 5. 在线模型服务与统一网关（15 分）。
	if runningDeps > 0 && activeKeys > 0 {
		score += 15
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "gateway_models", Label: "在线模型与网关", Status: "ok",
			Detail: fmt.Sprintf("当前有 %d 个运行中模型部署、%d 把活跃网关密钥", runningDeps, activeKeys),
		})
	} else {
		if activeKeys > 0 || runningDeps > 0 {
			score += 8
		}
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "gateway_models", Label: "在线模型与网关", Status: "warn",
			Detail: fmt.Sprintf("在线模型 %d 个、活跃网关密钥 %d 把，部署首个模型即可通过统一接口调用", runningDeps, activeKeys), ActionRoute: "/recipes",
		})
	}

	// 6. 90 天算力批次临期预警与异常登录审计（10 分）。
	if report.LockedSourcesCount == 0 && report.ExpiringSoonCU == 0 {
		score += 10
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "risk_guard", Label: "安全登录与临期守卫", Status: "ok",
			Detail: fmt.Sprintf("无活跃爆破锁定，14 天内无临期浪费算力（近 7 天失败登录 %d 次）", report.RecentFailedLogins),
		})
	} else {
		score += 4
		detail := fmt.Sprintf("14 天内临期 %.1f CU（%d 个账号），当前锁定来源 %d 个，近 7 天失败登录 %d 次",
			report.ExpiringSoonCU, report.ExpiringAccountsCount, report.LockedSourcesCount, report.RecentFailedLogins)
		route := "/accounts"
		if report.LockedSourcesCount > 0 {
			route = "/settings?tab=security"
		}
		report.Checks = append(report.Checks, PreflightCheckItem{
			Key: "risk_guard", Label: "安全登录与临期守卫", Status: "warn",
			Detail: detail, ActionRoute: route,
		})
	}

	// 7. 加密配置与外部告警通道可读性诊断（仅异常时附带提示，不改变既有 6 项 100 分权重）。
	if settingsSnapErr == nil {
		var issues []string
		if settingsSnap.DefaultProxyDecryptFailed {
			issues = append(issues, "默认出口代理密文无法解密")
		}
		if settingsSnap.HFTokenDecryptFailed {
			issues = append(issues, "HuggingFace 门禁令牌密文无法解密")
		}
		if settingsSnap.Webhooks == nil {
			issues = append(issues, "外部告警通道配置 JSON 已损坏")
		}
		if len(issues) > 0 {
			report.Checks = append(report.Checks, PreflightCheckItem{
				Key:         "crypto_settings",
				Label:       "加密配置与告警通道",
				Status:      "warn",
				Detail:      fmt.Sprintf("检测到 %s（可能主密钥已变更或存储异常），请前往系统设置重新填写保存", strings.Join(issues, "、")),
				ActionRoute: "/settings",
			})
		}
	}

	if score > 100 {
		score = 100
	}
	report.ReadyScore = score

	if !s.customNow {
		s.preflightMu.Lock()
		// 仅当体检期间未发生设置/模式切换失效时才回填缓存，防止模式切换瞬间的并发旧体检污染 5 秒缓存窗口。
		if s.preflightCacheGen == cacheGen {
			if s.preflightCache == nil {
				s.preflightCache = make(map[string]preflightCacheEntry, 2)
			}
			s.preflightCache[mode] = preflightCacheEntry{
				report:    clonePreflightReport(report),
				expiresAt: time.Now().Add(preflightCacheTTL),
				lockouts:  lockouts,
			}
		}
		s.preflightMu.Unlock()
	}
	return report, nil
}
