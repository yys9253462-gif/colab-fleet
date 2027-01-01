// 包 accounts 提供多账号安全保险库核心领域服务构造、查询、删除与全池燃烧预测。
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ServiceOption 允许测试或上层装配注入自定义客户端工厂、时钟与定时对账间隔。
type ServiceOption func(*Service)

// WithColabClientFactory 注入自定义谷歌 Colab 控制面客户端工厂（供代理池或 httptest 单测使用）。
func WithColabClientFactory(fn ColabClientFactory) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.colabFactory = func(proxy string, _ bool) (ColabAPI, error) { return fn(proxy) }
		}
	}
}

// WithOAuthClientFactory 注入自定义谷歌开放授权客户端工厂。
func WithOAuthClientFactory(fn OAuthClientFactory) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.oauthFactory = fn
		}
	}
}

// WithOAuthConfigOverride 显式覆盖谷歌 OAuth 客户端配置（便于无环境变量单测）。
func WithOAuthConfigOverride(cfg colab.OAuthConfig) ServiceOption {
	return func(s *Service) {
		c := cfg
		s.oauthConfigOverride = &c
	}
}

// WithReconcileInterval 覆盖后台账单自动对账周期（单测可设为毫秒级验证周期执行）。
func WithReconcileInterval(d time.Duration) ServiceOption {
	return func(s *Service) {
		if d > 0 {
			s.reconcileInterval = d
		}
	}
}

// WithClock 注入自定义时钟便于时间敏感单测。
func WithClock(fn func() time.Time) ServiceOption {
	return func(s *Service) {
		if fn != nil {
			s.clock = fn
		}
	}
}

// Service 承载多账号保险库、90 天批次、官方账单校准与后台自动对账全部业务。
type Service struct {
	store               *db.Store
	vault               *core.Vault
	lock                bus.DistLock
	settings            core.Settings
	colabFactory        func(string, bool) (ColabAPI, error)
	oauthFactory        OAuthClientFactory
	oauthConfigOverride *colab.OAuthConfig
	reconcileInterval   time.Duration
	perAccountTimeout   time.Duration
	clock               func() time.Time

	manualSyncs              manualSyncLimiter
	accountSyncs             sync.Map // 仅保存正在同步的账号及其完成通知
	tokenRefreshes           sync.Map // 仅保存正在刷新 OAuth 访问令牌的账号互斥通知（防临期并发重复刷新）
	webADCSyncs              sync.Map // 仅保存正在同步网页命令行凭据文件的账号互斥通知（防轮换后并发争抢操作锁）
	cliVerification          sync.Mutex
	cliWebMu                 sync.Mutex
	cliWebSessions           map[string]*managedCLIWebLogin
	cliWebReserved           int // 已预占、尚未写入 cliWebSessions 的网页登录名额（受 cliWebMu 保护）
	cliWebBeforeRegisterHook func(envID string)
	mutateCbMu               sync.RWMutex
	onAccountMutated         func(accountID string)
	onNodeInvalidated        func(nodeID string)
	onRuntimeSync            func(accountID string)
	onBatchesChanged         func()
	asyncQuotaMu             sync.RWMutex
	asyncQuotaBootstrapper   AsyncQuotaBootstrapper
	asyncQuotaFlightMu       sync.Mutex
	asyncQuotaFlights        map[string]*asyncQuotaFlight
	asyncQuotaBgMu           sync.Mutex
	asyncQuotaBgWG           sync.WaitGroup
	asyncQuotaBgCtx          context.Context
	asyncQuotaBgCancel       context.CancelFunc
	asyncQuotaBgClosed       bool
	asyncQuotaBgDone         map[string]chan struct{}
	asyncQuotaSilentWait     time.Duration
}

// SetOnRuntimeSync 在 CLI 账号同步完成后通知已纳管节点的观察器。
func (s *Service) SetOnRuntimeSync(fn func(accountID string)) {
	s.mutateCbMu.Lock()
	s.onRuntimeSync = fn
	s.mutateCbMu.Unlock()
}

// SetOnNodeInvalidated 在同步确认节点消失且事务成功提交后通知隧道管理器。
func (s *Service) SetOnNodeInvalidated(fn func(string)) {
	s.mutateCbMu.Lock()
	s.onNodeInvalidated = fn
	s.mutateCbMu.Unlock()
}

// SetOnAccountMutated 注册账号删除或变更后的下游缓存驱逐回调（如驱逐原生 CLI 核验缓存）。
func (s *Service) SetOnAccountMutated(fn func(accountID string)) {
	s.mutateCbMu.Lock()
	s.onAccountMutated = fn
	s.mutateCbMu.Unlock()
}

// SetOnBatchesChanged 注册 90 天算力批次新增、删除或清理后的下游缓存失效回调（如清理系统体检微缓存）。
func (s *Service) SetOnBatchesChanged(fn func()) {
	s.mutateCbMu.Lock()
	s.onBatchesChanged = fn
	s.mutateCbMu.Unlock()
}

func (s *Service) notifyBatchesChanged() {
	s.mutateCbMu.RLock()
	fn := s.onBatchesChanged
	s.mutateCbMu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (s *Service) notifyAccountMutated(accountID string) {
	if strings.TrimSpace(accountID) == "" {
		return
	}
	s.mutateCbMu.RLock()
	fn := s.onAccountMutated
	s.mutateCbMu.RUnlock()
	if fn != nil {
		fn(accountID)
	}
}

// NewService 创建多账号领域服务实例。
func NewService(store *db.Store, vault *core.Vault, lock bus.DistLock, settings core.Settings, opts ...ServiceOption) *Service {
	interval := DefaultBillingReconcileInterval
	if settings.BillingReconcileIntervalSec > 0 {
		d := time.Duration(settings.BillingReconcileIntervalSec) * time.Second
		if d < MinBillingReconcileInterval {
			d = MinBillingReconcileInterval
		}
		interval = d
	}
	bgCtx, bgCancel := context.WithCancel(context.Background())
	svc := &Service{
		store:                store,
		vault:                vault,
		lock:                 lock,
		settings:             settings,
		reconcileInterval:    interval,
		perAccountTimeout:    45 * time.Second,
		clock:                func() time.Time { return time.Now().UTC() },
		cliWebSessions:       make(map[string]*managedCLIWebLogin),
		asyncQuotaFlights:    make(map[string]*asyncQuotaFlight),
		asyncQuotaBgCtx:      bgCtx,
		asyncQuotaBgCancel:   bgCancel,
		asyncQuotaBgDone:     make(map[string]chan struct{}),
		asyncQuotaSilentWait: asyncQuotaDefaultSilentWait,
		colabFactory: func(proxyURL string, publicV1Beta bool) (ColabAPI, error) {
			return colab.NewClient(colab.ClientOptions{ProxyURL: proxyURL, PublicV1Beta: publicV1Beta})
		},
		oauthFactory: func(cfg colab.OAuthConfig, proxyURL string) (OAuthAPI, error) {
			cfg.ProxyURL = proxyURL
			return colab.NewOAuthClient(cfg)
		},
	}
	for _, opt := range opts {
		if opt != nil {
			opt(svc)
		}
	}
	return svc
}

// closeIdleIfSupported 在短生命周期外部客户端实现空闲连接关闭接口时立即回收连接池，避免空闲 HTTP/2 连接滞留。
func closeIdleIfSupported(client any) {
	if client == nil {
		return
	}
	if closer, ok := client.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func (s *Service) now() time.Time {
	return s.clock().UTC()
}

// ResolveRuntimeMode 统一委托 core.ResolveRuntimeMode 读取当前生效的运行模式（兼容 runtime_mode 与 mode 双键）。
func (s *Service) ResolveRuntimeMode(ctx context.Context) core.RuntimeMode {
	if s.store == nil || s.store.SQL == nil {
		return core.ResolveRuntimeMode(ctx, nil, s.settings.Mode)
	}
	return core.ResolveRuntimeMode(ctx, s.store.Reader(), s.settings.Mode)
}

// OccupiedGPUCountSQL 在账号列表和抢卡调度中共用，以 accounts.id 关联，参数为运行模式。
const OccupiedGPUCountSQL = `(SELECT COUNT(*) FROM pool_nodes AS n
	WHERE n.account_id = accounts.id AND n.mode = ? AND n.source_type = 'colab'
	AND (n.status IN ('running', 'warm', 'orphan') OR (n.status = 'stopped' AND n.verified_stopped = 0))
	AND UPPER(TRIM(n.gpu_type)) NOT IN ('', 'NONE', 'CPU', 'VARIANT_CPU', 'V5E1', 'V6E1')
	AND UPPER(TRIM(n.gpu_type)) NOT LIKE '%TPU%')`

// ListAccounts 列出所有脱敏账号并汇总当前模式全池燃速；默认纯只读零事务查询，仅在检测到已过期批次或余额偏差时按需落库。
func (s *Service) ListAccounts(ctx context.Context) (*AccountListSummary, error) {
	mode := string(s.ResolveRuntimeMode(ctx))
	now := s.now()

	reader := s.store.Reader()
	rows, qErr := reader.QueryContext(
		ctx,
		`SELECT id, alias, email, tier, role, storage_account_id, status, note,
		        proxy_url_masked, credentials_encrypted, cu_balance, cu_total_granted,
		        last_cu_observed_at, last_cu_official_snapshot, burn_rate_per_hour, cooldown_until, last_error, created_at, updated_at, `+BalanceReportedSQL+`, `+ManagedCLIAccountSQL+`, `+publicAccountBindingSQL+`, `+OccupiedGPUCountSQL+`, COALESCE(inventory_observation,''), colab_entitlements, google_ai_plan
		 FROM accounts
		 ORDER BY created_at ASC`, mode,
	)
	if qErr != nil {
		return nil, qErr
	}
	type rawAcc struct {
		activeGPUCount                                                             int
		inventory, rightsJSON, plan                                                string
		balanceReported, cliManaged, publicBinding                                 bool
		id, alias, email, tier, role, status, note, credsEnc, createdAt, updatedAt string
		storageID, proxyMasked, cooldownUntil, lastError                           sql.NullString
		cuBalance, cuTotalGranted, burnRate                                        float64
		observedAt, officialSnapshot                                               sql.NullString
	}
	raws := make([]rawAcc, 0)
	for rows.Next() {
		var r rawAcc
		if scanErr := rows.Scan(
			&r.id, &r.alias, &r.email, &r.tier, &r.role, &r.storageID, &r.status, &r.note,
			&r.proxyMasked, &r.credsEnc, &r.cuBalance, &r.cuTotalGranted,
			&r.observedAt, &r.officialSnapshot, &r.burnRate, &r.cooldownUntil, &r.lastError, &r.createdAt, &r.updatedAt, &r.balanceReported, &r.cliManaged, &r.publicBinding, &r.activeGPUCount, &r.inventory, &r.rightsJSON, &r.plan,
		); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		raws = append(raws, r)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// 单次批量预取全池账号计算单元批次与统一四层续航视图，保证与账本汇总、算力池、MCP 100% 同源。
	batchesByAccount := map[string][]cuBatchRawRow{}
	if len(raws) > 0 {
		var batchErr error
		batchesByAccount, batchErr = loadAllAccountBatchesMap(ctx, reader)
		if batchErr != nil {
			return nil, batchErr
		}
	}
	runwayOverview, forecastErr := ledger.ComputePoolRunwayOverview(ctx, reader, mode, now)
	if forecastErr != nil {
		return nil, forecastErr
	}

	items := make([]AccountOut, 0, len(raws))
	globalAsyncQuota := ""
	if mode == string(core.ModeLive) && len(raws) > 0 {
		globalAsyncQuota = s.resolveGlobalAsyncQuotaProject(ctx, reader)
	}
	dirtyAccountIDs := make([]string, 0)
	balanceViews := make([]ledger.AccountBalanceView, 0, len(raws))
	isLiveMode := mode == string(core.ModeLive)
	for _, r := range raws {
		bal, expSoon, batches, needsPersist := evaluateAccountBatchesReadOnly(batchesByAccount[r.id], r.cuBalance, now)
		if needsPersist {
			dirtyAccountIDs = append(dirtyAccountIDs, r.id)
		}
		detail := runwayOverview.AccountDetails[r.id]
		effBurnRate := round4(detail.ActiveBurnRate)
		if isLiveMode && effBurnRate <= 0 && r.activeGPUCount == 0 {
			effBurnRate = round2(r.burnRate)
		}
		var estimatedAvail *float64
		if r.balanceReported && !(isLiveMode && detail.HasUnknownInflightStart && detail.EffectiveBalance > 0) {
			val := round4(detail.EstimatedAvailableCU)
			estimatedAvail = &val
		}
		item := AccountOut{
			ActiveGPUCount:          r.activeGPUCount,
			ID:                      r.id,
			Alias:                   r.alias,
			Email:                   r.email,
			EmailMasked:             MaskEmail(r.email),
			Tier:                    r.tier,
			Role:                    r.role,
			StorageAccountID:        nullStringPtr(r.storageID),
			Status:                  r.status,
			Note:                    r.note,
			ProxyURLMasked:          nullStringPtr(r.proxyMasked),
			CUBalanceReported:       r.balanceReported,
			HasCredentials:          strings.TrimSpace(r.credsEnc) != "" || r.cliManaged,
			CLIManaged:              r.cliManaged,
			CLIWebOAuth:             r.cliManaged && r.publicBinding,
			CUBalance:               bal,
			CUTotalGranted:          round4(r.cuTotalGranted),
			ExpiringSoonCU:          expSoon,
			BurnRatePerHour:         effBurnRate,
			InflightCU:              round4(detail.InflightCU),
			EstimatedAvailableCU:    estimatedAvail,
			HasUnknownInflightStart: detail.HasUnknownInflightStart,
			CurrentRunwayHours:      detail.CurrentRunwayHours,
			HasUnconfirmedExpiry:    hasUnconfirmedBatchItems(batches),
			CooldownUntil:           nullStringPtr(r.cooldownUntil),
			LastError:               nullStringPtr(r.lastError),
			Batches:                 batches,
			CreatedAt:               r.createdAt,
			UpdatedAt:               r.updatedAt,
		}
		item.setBalanceObservation(mode, r.observedAt, r.officialSnapshot)
		item.InventoryWarning = inventoryWarning(mode, r.inventory)
		item.applyEntitlements(mode, r.rightsJSON, r.plan, now)
		item.applyGlobalAsyncQuotaFallback(mode, globalAsyncQuota)
		item.EstimatedHoursByGPU, item.RecommendedGPU = ComputeRunwayMetricsWithEntitlements(bal, r.tier, r.role, item.Entitlements)
		items = append(items, item)
		balanceViews = append(balanceViews, ledger.AccountBalanceView{
			ID:                r.id,
			Role:              r.role,
			Status:            r.status,
			CUBalance:         bal,
			CUBalanceReported: r.balanceReported,
		})
	}
	// 全池剩余、可调度余额与已知/未知余额账号计数完全复用账本同源口径，确保总览与账本零偏差。
	balSummary := ledger.SummarizeAccountBalancesDetailed(balanceViews)
	totalCU := balSummary.TotalCU
	usableCU := balSummary.DispatchableCU

	activeBillingCnt := runwayOverview.ActiveNodeCount
	totalBurnRate := runwayOverview.TotalBurnRate
	reportedBillingCnt := runwayOverview.RunwayNodeCount
	reportedBurnRate := runwayOverview.RunwayBurnRate

	// 仅当确实检出过期批次或余额漂移时按需落库，避免日常只读 GET 争抢 SQLite 单写锁。
	if len(dirtyAccountIDs) > 0 {
		_ = s.persistDirtyAccountBatches(ctx, dirtyAccountIDs, now)
	}

	var runway *float64
	var forecastText string
	switch {
	case mode != string(core.ModeLive):
		// 离线演练模式绝不将虚拟卡燃速与真实余额混算，避免误报可用算力已耗尽。
		if activeBillingCnt == 0 || totalBurnRate <= 0 {
			forecastText = "当前暂无正在计费的运行中显卡，算力零消耗"
		} else {
			forecastText = fmt.Sprintf("演练模式当前 %d 张虚拟显卡参考消耗 %.2f 单元/时（不消耗真实算力余额）", activeBillingCnt, totalBurnRate)
		}
	case reportedBillingCnt > 0 && reportedBurnRate > 0:
		// 决策 2 方案 A：全池主续航数字采用在跑账号中最快断卡时长（木桶最短板），同时公开在跑池加权可续与闲置备用计算单元。
		runway = runwayOverview.MinActiveAccountRunwayHours
		formatHoursText := func(h float64) string {
			if h > 0 && h < 0.1 {
				return "不足 0.1 小时"
			}
			return fmt.Sprintf("%.1f 小时", h)
		}
		if runway != nil {
			forecastText = fmt.Sprintf("当前 %d 张计费显卡合并燃速 %.2f 单元/时，最快断卡预计 %s", reportedBillingCnt, reportedBurnRate, formatHoursText(*runway))
			if runwayOverview.ActivePoolRunwayHours != nil {
				forecastText += fmt.Sprintf("，在跑账号池加权可续 %s", formatHoursText(*runwayOverview.ActivePoolRunwayHours))
			}
			if runwayOverview.IdleStandbyCUBalance > 0 {
				forecastText += fmt.Sprintf("（另有 %.2f 闲置备用计算单元）", runwayOverview.IdleStandbyCUBalance)
			}
		} else {
			_, forecastText = formatBurnForecast(reportedBillingCnt, reportedBurnRate, usableCU)
		}
		if activeBillingCnt > reportedBillingCnt {
			forecastText += fmt.Sprintf("（另有 %d 张无主、未上报余额或非可调度账号显卡未计入续航分母）", activeBillingCnt-reportedBillingCnt)
		}
	case activeBillingCnt > 0 && totalBurnRate > 0:
		forecastText = fmt.Sprintf("当前 %d 张活跃显卡所属账号未提供官方算力余额或未计入可调度余额，暂不折算全池续航", activeBillingCnt)
	default:
		forecastText = "当前暂无正在计费的运行中显卡，算力零消耗"
	}
	return &AccountListSummary{
		Items:                        items,
		Total:                        len(items),
		Mode:                         mode,
		TotalCUBalance:               round4(totalCU),
		UsableCUBalance:              round4(usableCU),
		BalancePartial:               balSummary.BalancePartial,
		KnownBalanceAccounts:         balSummary.KnownBalanceAccounts,
		UnknownBalanceAccounts:       balSummary.UnknownBalanceAccounts,
		ActiveBillingNodesCount:      activeBillingCnt,
		TotalBurnRateCUPerHour:       totalBurnRate,
		PoolRunwayHoursAtCurrentBurn: runway,
		MinActiveAccountRunwayHours:  runwayOverview.MinActiveAccountRunwayHours,
		ActivePoolRunwayHours:        runwayOverview.ActivePoolRunwayHours,
		IdleStandbyCUBalance:         runwayOverview.IdleStandbyCUBalance,
		RunwayBurnRateCUPerHour:      reportedBurnRate,
		BurnForecastText:             forecastText,
	}, nil
}

// GetAccount 查询单个脱敏账号视图（默认纯只读零写锁，仅当存在过期批次或偏差时按需落库）。
func (s *Service) GetAccount(ctx context.Context, accountID string) (*AccountOut, error) {
	now := s.now()
	var activeGPUCount int
	var inventory, rightsJSON, plan string
	var id, alias, email, tier, role, status, note, credsEnc, createdAt, updatedAt string
	var storageID, proxyMasked, cooldownUntil, lastError sql.NullString
	var balanceReported, cliManaged, publicBinding bool
	var cuBalance, cuTotalGranted, burnRate float64
	var observedAt, officialSnapshot sql.NullString
	reader := s.store.Reader()
	mode := string(s.ResolveRuntimeMode(ctx))
	err := reader.QueryRowContext(
		ctx,
		`SELECT id, alias, email, tier, role, storage_account_id, status, note,
		        proxy_url_masked, credentials_encrypted, cu_balance, cu_total_granted,
		        last_cu_observed_at, last_cu_official_snapshot, burn_rate_per_hour, cooldown_until, last_error, created_at, updated_at, `+BalanceReportedSQL+`, `+ManagedCLIAccountSQL+`, `+publicAccountBindingSQL+`, `+OccupiedGPUCountSQL+`, COALESCE(inventory_observation,''), colab_entitlements, google_ai_plan
		 FROM accounts WHERE id = ?`,
		mode, accountID,
	).Scan(
		&id, &alias, &email, &tier, &role, &storageID, &status, &note,
		&proxyMasked, &credsEnc, &cuBalance, &cuTotalGranted,
		&observedAt, &officialSnapshot, &burnRate, &cooldownUntil, &lastError, &createdAt, &updatedAt, &balanceReported, &cliManaged, &publicBinding, &activeGPUCount, &inventory, &rightsJSON, &plan,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	bal, expSoon, batches, needsPersist, syncErr := inspectAccountCUFromBatchesReadOnly(ctx, reader, id, cuBalance, now)
	if syncErr != nil {
		return nil, syncErr
	}
	if needsPersist {
		_ = s.persistDirtyAccountBatches(ctx, []string{id}, now)
	}
	effBurnRate := s.querySingleAccountModeBurnRate(ctx, reader, id, mode, burnRate, activeGPUCount)
	isLiveMode := mode == string(core.ModeLive)
	var currentRunway *float64
	var estimatedAvail *float64
	var inflightCU float64
	var hasUnknownInflightStart bool
	if balanceReported {
		if effBurnRate > 0 {
			bs, _ := cu.Load(ctx, reader, id, now)
			if detail, rErr := ledger.ComputeAccountRunway(ctx, reader, id, mode, bs, bal, observedAt.String, effBurnRate, balanceReported, now); rErr == nil {
				currentRunway = detail.CurrentRunwayHours
				inflightCU = round4(detail.InflightCU)
				hasUnknownInflightStart = detail.HasUnknownInflightStart
				if !(isLiveMode && detail.HasUnknownInflightStart && detail.EffectiveBalance > 0) {
					val := round4(detail.EstimatedAvailableCU)
					estimatedAvail = &val
				}
			}
		} else {
			val := round4(bal)
			estimatedAvail = &val
		}
	}
	item := &AccountOut{
		ActiveGPUCount:          activeGPUCount,
		ID:                      id,
		Alias:                   alias,
		Email:                   email,
		EmailMasked:             MaskEmail(email),
		Tier:                    tier,
		Role:                    role,
		StorageAccountID:        nullStringPtr(storageID),
		Status:                  status,
		Note:                    note,
		ProxyURLMasked:          nullStringPtr(proxyMasked),
		CUBalanceReported:       balanceReported,
		HasCredentials:          strings.TrimSpace(credsEnc) != "" || cliManaged,
		CLIManaged:              cliManaged,
		CLIWebOAuth:             cliManaged && publicBinding,
		CUBalance:               bal,
		CUTotalGranted:          round4(cuTotalGranted),
		ExpiringSoonCU:          expSoon,
		BurnRatePerHour:         effBurnRate,
		InflightCU:              inflightCU,
		EstimatedAvailableCU:    estimatedAvail,
		HasUnknownInflightStart: hasUnknownInflightStart,
		CurrentRunwayHours:      currentRunway,
		HasUnconfirmedExpiry:    hasUnconfirmedBatchItems(batches),
		CooldownUntil:        nullStringPtr(cooldownUntil),
		LastError:            nullStringPtr(lastError),
		Batches:              batches,
		CreatedAt:            createdAt,
		UpdatedAt:            updatedAt,
	}
	item.setBalanceObservation(mode, observedAt, officialSnapshot)
	item.InventoryWarning = inventoryWarning(mode, inventory)
	item.applyEntitlements(mode, rightsJSON, plan, now)
	if mode == string(core.ModeLive) {
		item.applyGlobalAsyncQuotaFallback(mode, s.resolveGlobalAsyncQuotaProject(ctx, reader))
	}
	item.EstimatedHoursByGPU, item.RecommendedGPU = ComputeRunwayMetricsWithEntitlements(bal, tier, role, item.Entitlements)
	return item, nil
}

func (s *Service) persistDirtyAccountBatches(ctx context.Context, accountIDs []string, now time.Time) error {
	// 两个页面可能按不同的显示顺序发现多个待校准账号。
	slices.Sort(accountIDs)
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		for _, id := range accountIDs {
			if err := s.lockBatchAccount(ctx, tx, id); err != nil {
				if errors.Is(err, ErrNotFound) {
					continue
				}
				return err
			}
			if _, _, _, err := syncAccountCUFromBatchesExec(ctx, tx, id, now); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err == nil {
		s.notifyBatchesChanged()
	}
	return err
}

func (s *Service) readAccountView(ctx context.Context, exec sqlExecutor, accountID string, now time.Time, persistBatches bool) (*AccountOut, error) {
	var activeGPUCount int
	var inventory, rightsJSON, plan string
	var id, alias, email, tier, role, status, note, credsEnc, createdAt, updatedAt string
	var storageID, proxyMasked, cooldownUntil, lastError sql.NullString
	var balanceReported, cliManaged, publicBinding bool
	var cuBalance, cuTotalGranted, burnRate float64
	var observedAt, officialSnapshot sql.NullString
	mode := string(core.ResolveRuntimeMode(ctx, exec, s.settings.Mode))
	err := exec.QueryRowContext(
		ctx,
		`SELECT id, alias, email, tier, role, storage_account_id, status, note,
		        proxy_url_masked, credentials_encrypted, cu_balance, cu_total_granted,
		        last_cu_observed_at, last_cu_official_snapshot, burn_rate_per_hour, cooldown_until, last_error, created_at, updated_at, `+BalanceReportedSQL+`, `+ManagedCLIAccountSQL+`, `+publicAccountBindingSQL+`, `+OccupiedGPUCountSQL+`, COALESCE(inventory_observation,''), colab_entitlements, google_ai_plan
		 FROM accounts WHERE id = ?`,
		mode, accountID,
	).Scan(
		&id, &alias, &email, &tier, &role, &storageID, &status, &note,
		&proxyMasked, &credsEnc, &cuBalance, &cuTotalGranted,
		&observedAt, &officialSnapshot, &burnRate, &cooldownUntil, &lastError, &createdAt, &updatedAt, &balanceReported, &cliManaged, &publicBinding, &activeGPUCount, &inventory, &rightsJSON, &plan,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	var bal, expSoon float64
	var batches []CUBatchOut
	var syncErr error
	if persistBatches {
		bal, expSoon, batches, syncErr = syncAccountCUFromBatchesExec(ctx, exec, id, now)
	} else {
		bal, expSoon, batches, _, syncErr = inspectAccountCUFromBatchesReadOnly(ctx, exec, id, cuBalance, now)
	}
	if syncErr != nil {
		return nil, syncErr
	}
	effBurnRate := s.querySingleAccountModeBurnRate(ctx, exec, id, mode, burnRate, activeGPUCount)
	var currentRunway *float64
	if effBurnRate > 0 && balanceReported {
		bs, _ := cu.Load(ctx, exec, id, now)
		if detail, rErr := ledger.ComputeAccountRunway(ctx, exec, id, mode, bs, bal, observedAt.String, effBurnRate, balanceReported, now); rErr == nil {
			currentRunway = detail.CurrentRunwayHours
		}
	}
	item := &AccountOut{
		ActiveGPUCount:       activeGPUCount,
		ID:                   id,
		Alias:                alias,
		Email:                email,
		EmailMasked:          MaskEmail(email),
		Tier:                 tier,
		Role:                 role,
		StorageAccountID:     nullStringPtr(storageID),
		Status:               status,
		Note:                 note,
		ProxyURLMasked:       nullStringPtr(proxyMasked),
		CUBalanceReported:    balanceReported,
		HasCredentials:       strings.TrimSpace(credsEnc) != "" || cliManaged,
		CLIManaged:           cliManaged,
		CLIWebOAuth:          cliManaged && publicBinding,
		CUBalance:            bal,
		CUTotalGranted:       round4(cuTotalGranted),
		ExpiringSoonCU:       expSoon,
		BurnRatePerHour:      effBurnRate,
		CurrentRunwayHours:   currentRunway,
		HasUnconfirmedExpiry: hasUnconfirmedBatchItems(batches),
		CooldownUntil:        nullStringPtr(cooldownUntil),
		LastError:            nullStringPtr(lastError),
		Batches:              batches,
		CreatedAt:            createdAt,
		UpdatedAt:            updatedAt,
	}
	item.setBalanceObservation(mode, observedAt, officialSnapshot)
	item.InventoryWarning = inventoryWarning(mode, inventory)
	item.applyEntitlements(mode, rightsJSON, plan, now)
	if mode == string(core.ModeLive) {
		item.applyGlobalAsyncQuotaFallback(mode, s.resolveGlobalAsyncQuotaProject(ctx, exec))
	}
	item.EstimatedHoursByGPU, item.RecommendedGPU = ComputeRunwayMetricsWithEntitlements(bal, tier, role, item.Entitlements)
	return item, nil
}

func hasUnconfirmedBatchItems(batches []CUBatchOut) bool {
	for _, b := range batches {
		if !b.ExpiryConfirmed && b.RemainingCU > 0 {
			return true
		}
	}
	return false
}

func (s *Service) querySingleAccountModeBurnRate(ctx context.Context, exec sqlExecutor, accountID, mode string, storedBurn float64, activeGPUCount int) float64 {
	var modeBurn float64
	if err := exec.QueryRowContext(
		ctx,
		`SELECT COALESCE(SUM(cu_per_hour), 0.0)
		 FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab' AND mode = ?
		   AND (status IN ('running', 'warm', 'orphan') OR (status = 'stopped' AND verified_stopped = 0)) AND cu_per_hour > 0`,
		accountID, mode,
	).Scan(&modeBurn); err == nil {
		if mode != string(core.ModeLive) {
			return round4(math.Max(0, modeBurn))
		}
		if modeBurn > 0 {
			return round4(modeBurn)
		}
	}
	if mode != string(core.ModeLive) {
		return 0
	}
	if activeGPUCount == 0 {
		return round2(storedBurn)
	}
	return 0
}

func inventoryWarning(mode, raw string) string {
	if mode != string(core.ModeLive) {
		return ""
	}
	return pool.ReadInventoryObservation(raw).Warning()
}

// 只对实际取得过官方余额的账号返回采样；默认数值 0 本身无法区分未采样和真实零余额。
func (a *AccountOut) setBalanceObservation(mode string, at, snapshot sql.NullString) {
	if mode != string(core.ModeLive) || !a.CUBalanceReported || !at.Valid || !snapshot.Valid {
		return
	}
	when, ok := parseISOUTC(at.String)
	if !ok {
		return
	}
	stamp := formatISOUTC(when)
	var sample officialBalanceSnapshot
	if json.Unmarshal([]byte(snapshot.String), &sample) != nil || sample.Unavailable || sample.Amount == nil || *sample.Amount < 0 {
		return
	}
	a.CUBalanceObservedAt = &stamp
	a.CUBalanceObserved = sample.Amount
}

// DeleteAccount 删除指定账号及其关联的 90 天计算单元批次记录。
func (s *Service) DeleteAccount(ctx context.Context, accountID, actor string) error {
	var deletedAlias, profile, role, status string
	var expiredReauthEnvs []string
	err := db.RunWithRetry(ctx, 5, func() error {
		profile = ""
		expiredReauthEnvs = nil

		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		// 与账号同步争用同一行，先排除仍在计费或尚未核清的云端实例。
		if scanErr := tx.QueryRowContext(ctx, `UPDATE accounts SET updated_at=updated_at WHERE id=? RETURNING alias,COALESCE(cli_profile_dir,''),role,status`, accountID).Scan(&deletedAlias, &profile, &role, &status); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}
		if err := checkActiveCloudCardsTx(ctx, tx, accountID, deletedAlias, "删除账号"); err != nil {
			return err
		}
		mode, err := core.ReadRuntimeMode(ctx, tx, s.settings.Mode)
		if err != nil {
			return err
		}
		if err := checkAccountReferences(ctx, tx, accountID, mode, role != "storage" && status == "active"); err != nil {
			return err
		}
		if cliEnvironmentID.MatchString(profile) {
			result, err := tx.ExecContext(ctx, `UPDATE cli_account_environments SET result_status='expired' WHERE id=? AND account_id=?
				AND NOT EXISTS(SELECT 1 FROM accounts WHERE cli_profile_dir=? AND id<>?)`, profile, accountID, profile, accountID)
			if err != nil {
				return err
			}
			if n, err := result.RowsAffected(); err != nil {
				return err
			} else if n == 0 {
				profile = ""
			}
		} else {
			profile = ""
		}
		// 删除账号前先将名下所有 pending/authenticating 定向重授权环境标为 expired，
		// 避免外键 ON DELETE SET NULL 抹空 account_id 后静默降级为无邮箱校验的新建账号环境。
		reauthRows, reauthErr := tx.QueryContext(
			ctx,
			`UPDATE cli_account_environments SET result_status='expired'
			 WHERE account_id=? AND result_status IN ('pending','authenticating')
			 RETURNING id`,
			accountID,
		)
		if reauthErr != nil {
			return reauthErr
		}
		for reauthRows.Next() {
			var envID string
			if scanErr := reauthRows.Scan(&envID); scanErr != nil {
				_ = reauthRows.Close()
				return scanErr
			}
			if cliEnvironmentID.MatchString(envID) && envID != profile {
				expiredReauthEnvs = append(expiredReauthEnvs, envID)
			}
		}
		if rowsErr := reauthRows.Err(); rowsErr != nil {
			_ = reauthRows.Close()
			return rowsErr
		}
		if closeErr := reauthRows.Close(); closeErr != nil {
			return closeErr
		}
		if _, execErr := tx.ExecContext(ctx, `DELETE FROM accounts WHERE id = ?`, accountID); execErr != nil {
			return execErr
		}
		return tx.Commit()
	})
	if err != nil {
		return err
	}
	s.notifyAccountMutated(accountID)
	s.notifyBatchesChanged()
	cleanupCtx := context.WithoutCancel(ctx)
	if profile != "" {
		if err := s.cleanupExpiredCLIEnvironment(cleanupCtx, profile); err != nil {
			s.writeAuditLog(ctx, actor, "account.profile_cleanup", accountID, "warning", "账号已删除，凭据目录等待下一次回收", nil)
		}
		if dir, dirErr := checkedCLIProfile(s.settings.DataDir, profile); dirErr == nil {
			colab.PurgeCLIProfileRuntimeState(dir)
		}
	}
	for _, envID := range expiredReauthEnvs {
		_, _ = s.CancelCLIWebLogin(cleanupCtx, envID)
		if cleanErr := s.cleanupExpiredCLIEnvironment(cleanupCtx, envID); cleanErr != nil {
			slog.Warn("删除账号后回收已过期定向重授权环境目录暂未完成，将等待下一次清理", "account_id", accountID, "environment_id", envID, "error", colab.RedactSecrets(cleanErr.Error()))
		}
		if dir, dirErr := checkedCLIProfile(s.settings.DataDir, envID); dirErr == nil {
			colab.PurgeCLIProfileRuntimeState(dir)
		}
	}
	s.writeAuditLog(ctx, actor, "account.delete", accountID, "ok", fmt.Sprintf("删除账号「%s」", deletedAlias), nil)
	return nil
}

func (s *Service) ensureAccountExists(ctx context.Context, accountID string) (string, error) {
	var alias string
	err := s.store.SQL.QueryRowContext(ctx, `SELECT alias FROM accounts WHERE id = ?`, accountID).Scan(&alias)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return alias, err
}

func (s *Service) writeAuditLog(ctx context.Context, actor, action, resource, status, detail string, meta map[string]any) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(actor) == "" {
		actor = "admin"
	}
	metaJSON := "{}"
	if len(meta) > 0 {
		if b, err := json.Marshal(meta); err == nil {
			metaJSON = string(b)
		}
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if err := db.RunWithRetry(auditCtx, 3, func() error {
		_, err := s.store.SQL.ExecContext(
			auditCtx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			"aud-"+uuid.NewString()[:12], actor, action, resource, status, detail, metaJSON, formatISOUTC(s.now()),
		)
		return err
	}); err != nil {
		slog.Warn("写入账号审计日志失败", "action", action, "resource", resource, "error", colab.RedactSecrets(err.Error()))
	}
}

// queryPoolRunwayBurnStatsExec 同时统计全池活跃计费卡总燃速，以及与 usableCU 同口径（活跃计算/混合且已上报余额，或无主历史卡）的续航分母燃速。
func queryPoolRunwayBurnStatsExec(ctx context.Context, exec sqlExecutor, mode string) (
	activeCount int, totalBurnRate float64,
	reportedCount int, reportedBurnRate float64,
	err error,
) {
	// 注意：BalanceReportedSQL 显式引用 accounts 表名，因此 LEFT JOIN accounts 不使用表别名。
	const usableOwnerCond = `COALESCE(pool_nodes.account_id, '') = '' OR (
		accounts.id IS NOT NULL
		AND accounts.status NOT IN ('frozen', 'paused', 'disabled', 'expired')
		AND accounts.role IN ('compute', 'hybrid')
		AND (` + BalanceReportedSQL + `)
	)`
	err = exec.QueryRowContext(
		ctx,
		`SELECT COUNT(1), COALESCE(SUM(pool_nodes.cu_per_hour), 0.0),
		        COALESCE(SUM(CASE WHEN `+usableOwnerCond+` THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN `+usableOwnerCond+` THEN pool_nodes.cu_per_hour ELSE 0.0 END), 0.0)
		 FROM pool_nodes
		 LEFT JOIN accounts ON accounts.id = pool_nodes.account_id
		 WHERE pool_nodes.source_type = 'colab' AND pool_nodes.mode = ? AND (pool_nodes.status IN ('running', 'warm', 'orphan') OR (pool_nodes.status = 'stopped' AND pool_nodes.verified_stopped = 0)) AND pool_nodes.cu_per_hour > 0`,
		mode,
	).Scan(&activeCount, &totalBurnRate, &reportedCount, &reportedBurnRate)
	return activeCount, cu.Round(math.Max(0, totalBurnRate)), reportedCount, cu.Round(math.Max(0, reportedBurnRate)), err
}

func formatBurnForecast(activeCount int, totalBurnRate, usableCU float64) (*float64, string) {
	runway := cu.RunwayHours(usableCU, totalBurnRate)
	if activeCount == 0 || runway == nil {
		return nil, "当前暂无正在计费的运行中显卡，算力零消耗"
	}
	if *runway == 0 {
		zero := 0.0
		return &zero, fmt.Sprintf("当前 %d 张显卡合计每小时消耗 %.2f 单元，可用算力余额已耗尽（0.0 单元），请及时充值或停机", activeCount, totalBurnRate)
	}
	if *runway < 0.1 {
		return runway, fmt.Sprintf("当前 %d 张显卡合计每小时消耗 %.4f 单元，现有余额预计不足 0.1 小时，请及时充值或停机", activeCount, totalBurnRate)
	}
	return runway, fmt.Sprintf("当前 %d 张显卡合计每小时消耗 %.4f 单元，现有余额预计可连续运行 %.1f 小时", activeCount, totalBurnRate, *runway)
}

func nullStringPtr(ns sql.NullString) *string {
	if !ns.Valid || strings.TrimSpace(ns.String) == "" {
		return nil
	}
	v := ns.String
	return &v
}

func stringPtrToNull(p *string) sql.NullString {
	if p == nil || strings.TrimSpace(*p) == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: strings.TrimSpace(*p), Valid: true}
}

// checkActiveCloudCardsTx 在写事务内核查账号名下是否仍有未释放或待复核的云端显卡。
func checkPendingPublicCreateTx(ctx context.Context, tx *sql.Tx, accountID string) error {
	var pending bool
	if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM colab_public_runtime_links WHERE account_id=? AND pending_create=1)", accountID).Scan(&pending); err != nil {
		return err
	}
	if pending {
		return fmt.Errorf("%w: 账号存在尚未核实的公开异步显卡申请，请先在显卡池核对", ErrConflict)
	}
	return nil
}

func checkActiveCloudCardsTx(ctx context.Context, tx *sql.Tx, accountID, alias, action string) error {
	if err := checkPendingPublicCreateTx(ctx, tx, accountID); err != nil {
		return err
	}
	var activeCloudCards int
	if err := tx.QueryRowContext(ctx,
		`SELECT COUNT(1) FROM pool_nodes
		 WHERE account_id = ? AND source_type = 'colab'
		   AND (status != 'stopped' OR verified_stopped = 0)`,
		accountID,
	).Scan(&activeCloudCards); err != nil {
		return err
	}
	if activeCloudCards > 0 {
		return fmt.Errorf("%w：账号「%s」名下仍有 %d 张未释放或待核对的云端显卡，请先在显卡池释放或移除本地记录后再%s",
			ErrConflict, alias, activeCloudCards, action)
	}
	return nil
}

// checkComputeReferencesTx 核查账号是否仍被活跃部署、训练或进行中/收尾中的抢卡任务引用。
func checkComputeReferencesTx(ctx context.Context, tx *sql.Tx, id string, mode core.RuntimeMode, eligible bool, action string) error {
	var busy bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pool_nodes n WHERE n.account_id=? AND (
 EXISTS(SELECT 1 FROM recipe_deployments d WHERE d.node_id=n.id AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`))
 OR EXISTS(SELECT 1 FROM training_jobs j WHERE j.node_id=n.id AND j.status IN ('preparing','training','saving') AND j.finished_at='')))`, id).Scan(&busy)
	if err != nil {
		return err
	}
	if busy {
		return fmt.Errorf("%w：请先结束关联部署或训练任务再%s", ErrConflict, action)
	}
	// 同时覆盖进行中与“已取消/已胜出但尚在收尾补查”的抢卡任务，并核对胜出账号与未结清认领记录，避免提前改动或删号破坏在途收尾。
	rows, err := tx.QueryContext(ctx, `SELECT account_ids_json, mode, COALESCE(winner_account_id,''), COALESCE(review_json,'')
		FROM racer_tasks
		WHERE status IN ('pending','running','queued') OR (status IN ('cancelled','succeeded') AND finished_at IS NULL)`)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, taskMode, winnerID, reviewRaw string
		if err := rows.Scan(&raw, &taskMode, &winnerID, &reviewRaw); err != nil {
			return err
		}
		var ids []string
		if err := json.Unmarshal([]byte(raw), &ids); err != nil ||
			(len(ids) == 0 && eligible && taskMode == string(mode)) ||
			slices.Contains(ids, id) ||
			strings.TrimSpace(winnerID) == id ||
			racerReviewReferencesAccount(reviewRaw, id) {
			return fmt.Errorf("%w：请先结束关联抢卡任务再%s", ErrConflict, action)
		}
	}
	return rows.Err()
}

func checkAccountReferences(ctx context.Context, tx *sql.Tx, id string, mode core.RuntimeMode, eligible bool) error {
	var storageUsed bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE storage_account_id=?)`, id).Scan(&storageUsed); err != nil {
		return err
	}
	if storageUsed {
		return fmt.Errorf("%w：请先解除存储绑定或结束关联部署、训练任务", ErrConflict)
	}
	return checkComputeReferencesTx(ctx, tx, id, mode, eligible, "删除账号")
}

// racerReviewReferencesAccount 判断抢卡任务复核检查点中是否存在指定账号的未结清认领或复核记录。
func racerReviewReferencesAccount(reviewRaw, accountID string) bool {
	clean := strings.TrimSpace(reviewRaw)
	if clean == "" || clean == "{}" {
		return false
	}
	var cp struct {
		Owned *struct {
			AccountID string `json:"AccountID"`
		} `json:"Owned"`
		Accounts map[string]*struct {
			ManualEndpoint   string                     `json:"ManualEndpoint"`
			Claims           []json.RawMessage          `json:"Claims"`
			Isolated         bool                       `json:"Isolated"`
			Measuring        map[string]bool            `json:"Measuring"`
			A100Wait         map[string]json.RawMessage `json:"A100Wait"`
			Deferred         []string                   `json:"Deferred"`
			PostCreateReview bool                       `json:"PostCreateReview"`
			ReleasedAt       string                     `json:"ReleasedAt"`
			Inventory        *struct {
				Kind string `json:"Kind"`
			} `json:"Inventory"`
		} `json:"Accounts"`
	}
	if err := json.Unmarshal([]byte(clean), &cp); err != nil {
		// 复核记录损坏无法解析时保守拦截，避免删号打断在途收尾。
		return true
	}
	if cp.Owned != nil && strings.TrimSpace(cp.Owned.AccountID) == accountID {
		return true
	}
	if rec := cp.Accounts[accountID]; rec != nil {
		if strings.TrimSpace(rec.ManualEndpoint) != "" ||
			len(rec.Claims) > 0 ||
			rec.Isolated ||
			len(rec.Measuring) > 0 ||
			len(rec.A100Wait) > 0 ||
			len(rec.Deferred) > 0 ||
			rec.PostCreateReview ||
			strings.TrimSpace(rec.ReleasedAt) != "" ||
			(rec.Inventory != nil && strings.TrimSpace(rec.Inventory.Kind) != "") {
			return true
		}
	}
	return false
}
