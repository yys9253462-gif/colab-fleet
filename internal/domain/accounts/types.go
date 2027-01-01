// 包 accounts 实现星穹算力台二代多账号安全保险库、三步 PKCE 开放授权、90 天算力批次、官方账单动态校准与后台自动对账。
package accounts

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const (
	// LiveBalanceSyncLedgerNotePrefix 是谷歌官方账单余额同步实扣流水的统一备注前缀（与停机防重记账联动）。
	LiveBalanceSyncLedgerNotePrefix = cu.LiveBalanceSyncLedgerNotePrefix
	// LiveBalanceSyncLedgerMinDelta 是触发真实余额降幅自动落账的最小阈值（过滤浮点微抖）。
	LiveBalanceSyncLedgerMinDelta = cu.LiveBalanceSyncLedgerMinDelta
	// ExpiringSoonDays 定义即将到期计算单元预警窗口天数。
	ExpiringSoonDays = cu.ExpiringSoonDays
	// DefaultBillingReconcileInterval 是后台官方账单自动对账默认间隔（15 分钟）。
	DefaultBillingReconcileInterval = 900 * time.Second
	// MinBillingReconcileInterval 是生产环境允许配置的最小对账保护间隔。
	MinBillingReconcileInterval = 60 * time.Second
	// BillingReconcileLockKey 是防多实例并发重复对账的分布式互斥锁键名。
	BillingReconcileLockKey = "accounts:billing_reconcile"
)

var (
	// ErrNotFound 表示目标账号或关联资源不存在。
	ErrNotFound = errors.New("未找到指定账号")
	// ErrInvalidInput 表示请求参数校验未通过。
	ErrInvalidInput = errors.New("请求参数无效")
	// ErrAccountFrozen 表示账号未处于活跃可操作状态（如已冻结、暂停或过期）。
	ErrAccountFrozen = errors.New("账号当前未处于活跃状态，已阻断云端同步操作")
	// ErrOAuthConfigMissing 表示真实模式下本站谷歌 OAuth 客户端的配置未就绪。
	ErrOAuthConfigMissing = errors.New("本站 Google OAuth 配置未就绪")
	// ErrPKCEInvalid 表示开放授权会话不存在、已过期、状态码不匹配或已被消费。
	ErrPKCEInvalid = errors.New("授权会话校验未通过")
	// ErrConflict 表示存在资源状态冲突。
	ErrConflict = errors.New("资源状态冲突")
)

// ColabAPI 定义账号领域对谷歌 Colab 隧道控制面的最小依赖接口，便于离线单测与代理注入。
type ColabAPI interface {
	GetCCUInfo(ctx context.Context, accessToken string) (*colab.CCUInfo, error)
	ListAssignments(ctx context.Context, accessToken string) ([]colab.ListedAssignment, error)
}

// OAuthAPI 定义账号领域对谷歌开放授权客户端的最小依赖接口。
type OAuthAPI interface {
	BuildAuthURL(state, codeChallenge, loginHint string) (string, error)
	ExchangeCode(ctx context.Context, code, codeVerifier string) (*colab.TokenResponse, error)
	RefreshToken(ctx context.Context, refreshToken, tokenURI, clientID, clientSecret string) (*colab.TokenResponse, error)
	FetchUserInfo(ctx context.Context, accessToken string) (*colab.UserInfo, error)
}

// ColabClientFactory 按账号出口代理按需构造 Colab 控制面客户端。
type ColabClientFactory func(proxyURL string) (ColabAPI, error)

// OAuthClientFactory 按 OAuth 配置与账号出口代理按需构造谷歌开放授权客户端。
type OAuthClientFactory func(cfg colab.OAuthConfig, proxyURL string) (OAuthAPI, error)

// sqlExecutor 抽象 *sql.DB 与 *sql.Tx，避免单连接 SQLite 事务内复用主连接引发死锁。
type sqlExecutor interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// CUBatchOut 描述单条 90 天滚动有效期的计算单元批次。
type CUBatchOut struct {
	ID              string  `json:"id" doc:"批次唯一标识"`
	GrantedCU       float64 `json:"granted_cu" doc:"初始授信计算单元数"`
	RemainingCU     float64 `json:"remaining_cu" doc:"当前剩余可用计算单元数"`
	GrantedAt       string  `json:"granted_at" doc:"授信时间（UTC）"`
	ExpiresAt       string  `json:"expires_at" doc:"过期时间（UTC）"`
	DaysLeft        int     `json:"days_left" doc:"距离过期剩余自然天数"`
	ExpiryConfirmed bool    `json:"expiry_confirmed" doc:"到期日是否经管理员手工确认（false 表示官方自动同步盲写参考值，不清零不截断）"`
	Note            string  `json:"note" doc:"批次来源备注"`
}

// AccountOut 描述对前端安全脱敏后的单个账号视图（严禁回传密文凭据与明文代理账密）。
type AccountOut struct {
	Entitlements         *AccountEntitlements `json:"entitlements,omitempty" doc:"订阅来源和硬件申请资格，独立于余额及本地参考档位"`
	InventoryWarning     string               `json:"inventory_warning,omitempty" doc:"官方计费或实例数与已定位云端会话不一致时的持续提示"`
	ActiveGPUCount       int                  `json:"active_gpu_count" doc:"当前模式下该账号在显卡池中运行、预热或待回收的云端显卡数量"`
	CLIManaged           bool                 `json:"cli_managed" doc:"账号通过独立的官方 Colab CLI 环境管理"`
	CLIWebOAuth          bool                 `json:"cli_web_oauth" doc:"官方 CLI 环境使用本站 Web 授权"`
	CUBalanceReported    bool                 `json:"cu_balance_reported" doc:"当前 Colab 接口是否提供真实 CU 余额和燃速"`
	ID                   string               `json:"id" doc:"账号唯一标识"`
	Alias                string               `json:"alias" doc:"账号展示别名"`
	Email                string               `json:"email" doc:"谷歌账号邮箱"`
	EmailMasked          string               `json:"email_masked" doc:"隐私脱敏邮箱"`
	Tier                 string               `json:"tier" doc:"本地参考档位（free/pro/pro_plus/enterprise）"`
	Role                 string               `json:"role" doc:"账号角色（compute/storage/hybrid）"`
	StorageAccountID     *string              `json:"storage_account_id,omitempty" doc:"存算分离绑定的独立存储账号标识"`
	Status               string               `json:"status" doc:"账号运行状态（active/frozen/paused/cooldown/expired）"`
	Note                 string               `json:"note" doc:"账号备注"`
	ProxyURLMasked       *string              `json:"proxy_url_masked,omitempty" doc:"脱敏后的独立出口代理地址"`
	HasCredentials       bool                 `json:"has_credentials" doc:"是否已加密托管开放授权凭据"`
	CUBalanceObserved    *float64             `json:"cu_balance_observed,omitempty" doc:"上次成功同步的官方剩余计算单元，未观测或不可读时省略"`
	CUBalanceObservedAt  *string              `json:"cu_balance_observed_at,omitempty" doc:"上次成功取得官方余额的时间（UTC），与官方余额一起返回"`
	CUBalance            float64              `json:"cu_balance" doc:"经 90 天批次校准后的当前可用计算单元余额"`
	CUTotalGranted       float64              `json:"cu_total_granted" doc:"历史累计授信计算单元总量"`
	ExpiringSoonCU       float64              `json:"expiring_soon_cu" doc:"14 天内即将过期的计算单元数量"`
	BurnRatePerHour         float64              `json:"burn_rate_per_hour" doc:"当前每小时实时计算单元燃烧速率"`
	InflightCU              float64              `json:"inflight_cu,omitempty" doc:"按 2 小时在途封顶与逐卡起算点估算的未出账在途消耗（CU）"`
	EstimatedAvailableCU    *float64             `json:"estimated_available_cu,omitempty" doc:"扣除 2 小时封顶逐卡在途估算消耗后的当前预计可用计算单元（与续航同源，未知起点有余额时省略）"`
	HasUnknownInflightStart bool                 `json:"has_unknown_inflight_start,omitempty" doc:"上次官方余额同步后是否发现开卡时刻不明的在途计费云卡"`
	CurrentRunwayHours      *float64             `json:"current_runway_hours,omitempty" doc:"结合当前在跑燃速、已确认到期批次硬截断与在途估算的实时可用时长（小时）"`
	HasUnconfirmedExpiry bool                 `json:"has_unconfirmed_expiry" doc:"是否存在尚未手工确认到期日的有效计算单元批次"`
	EstimatedHoursByGPU  map[string]float64   `json:"estimated_hours_by_gpu" doc:"按当前余额估算的各档显卡连续运行时长（小时）"`
	RecommendedGPU       *string              `json:"recommended_gpu,omitempty" doc:"结合余额与订阅档位推荐的显卡型号"`
	CooldownUntil        *string              `json:"cooldown_until,omitempty" doc:"限流冷却截止时间"`
	LastError            *string              `json:"last_error,omitempty" doc:"最近一次同步或执行异常摘要"`
	Batches              []CUBatchOut         `json:"batches" doc:"账号关联的计算单元批次明细"`
	CreatedAt            string               `json:"created_at" doc:"创建时间"`
	UpdatedAt            string               `json:"updated_at" doc:"最近更新时间"`
}

// AccountListSummary 汇总全部账号及全池实时燃烧速率与续航预测。
type AccountListSummary struct {
	Items                        []AccountOut `json:"items" doc:"账号脱敏列表"`
	Total                        int          `json:"total" doc:"账号总数"`
	Mode                         string       `json:"mode" doc:"当前系统运行模式（live 或 simulation）"`
	TotalCUBalance               float64      `json:"total_cu_balance" doc:"全账号总计算单元余额"`
	UsableCUBalance              float64      `json:"usable_cu_balance" doc:"可用于算力的非冻结账号有效余额"`
	BalancePartial               bool         `json:"balance_partial" doc:"是否处于已知与未公开余额混合状态（known>0 且 unknown>0；全部未公开时为 false，由 known=0 且 unknown>0 表达）"`
	KnownBalanceAccounts         int          `json:"known_balance_accounts" doc:"余额已公开的非停用算力及存算一体账号数"`
	UnknownBalanceAccounts       int          `json:"unknown_balance_accounts" doc:"余额未公开的非停用算力及存算一体账号数"`
	ActiveBillingNodesCount      int          `json:"active_billing_nodes_count" doc:"当前正在计费的云端协作节点数"`
	TotalBurnRateCUPerHour       float64      `json:"total_burn_rate_cu_per_hour" doc:"全池当前每小时合并燃烧速率"`
	PoolRunwayHoursAtCurrentBurn *float64     `json:"pool_runway_hours_at_current_burn,omitempty" doc:"按最快断卡（木桶最短板）估算的预计续航小时数"`
	MinActiveAccountRunwayHours  *float64     `json:"min_active_account_runway_hours,omitempty" doc:"当前在跑账号中最快断卡的预计剩余可用时长（木桶最短板，小时）"`
	ActivePoolRunwayHours        *float64     `json:"active_pool_runway_hours,omitempty" doc:"在跑账号池加权可续时长（在跑账号有效余额之和除以在跑总燃速，小时）"`
	IdleStandbyCUBalance         float64      `json:"idle_standby_cu_balance" doc:"当前无在跑计费卡的可调度账号闲置备用计算单元总量"`
	RunwayBurnRateCUPerHour      float64      `json:"runway_burn_rate_cu_per_hour" doc:"参与预计可用时长计算的真实分母燃速（已排除无主卡与冻结/未上报僵尸卡）"`
	BurnForecastText             string       `json:"burn_forecast_text" doc:"全池消耗与续航中文解读"`
}

// AccountCreateInput 描述新建账号的请求体。
type AccountCreateInput struct {
	Alias            string         `json:"alias" minLength:"1" maxLength:"60" doc:"账号展示别名"`
	Email            string         `json:"email" minLength:"3" maxLength:"254" doc:"谷歌账号邮箱"`
	Tier             string         `json:"tier,omitempty" doc:"订阅档位（free/pro/pro_plus/enterprise，默认 pro）"`
	Role             string         `json:"role,omitempty" doc:"账号角色（compute/storage/hybrid，默认 compute）"`
	StorageAccountID *string        `json:"storage_account_id,omitempty" doc:"存算分离绑定的存储账号标识"`
	Note             string         `json:"note,omitempty" maxLength:"300" doc:"账号备注"`
	ProxyURL         *string        `json:"proxy_url,omitempty" doc:"可选独立出口代理地址（支持 http/https/socks5/socks5h）"`
	CUBalance        float64        `json:"cu_balance,omitempty" doc:"可选初始计算单元余额"`
	CredentialsJSON  map[string]any `json:"credentials_json,omitempty" doc:"可选谷歌 OAuth 凭据对象（入库自动 AES-256-GCM 加密）"`
}

// AccountUpdateInput 描述局部更新账号的请求体。
type AccountUpdateInput struct {
	GoogleAIPlan           *string        `json:"google_ai_plan,omitempty" enum:"auto,none,plus,pro,ultra_5x,ultra_20x" doc:"手动标记 Google AI 套餐，auto 取消手动标记"`
	ConfirmNodeOwnerChange bool           `json:"confirm_node_owner_change,omitempty" doc:"明确确认修改登记邮箱及在用云端节点的绑定身份"`
	Alias                  *string        `json:"alias,omitempty" doc:"新的账号展示别名"`
	Email                  *string        `json:"email,omitempty" doc:"新的邮箱地址"`
	Tier                   *string        `json:"tier,omitempty" doc:"新的订阅档位"`
	Role                   *string        `json:"role,omitempty" doc:"新的账号角色"`
	StorageAccountID       *string        `json:"storage_account_id,omitempty" doc:"新的绑定存储账号标识（空串表示解绑）"`
	Status                 *string        `json:"status,omitempty" doc:"新的状态（active/frozen/paused/cooldown/expired）"`
	Note                   *string        `json:"note,omitempty" doc:"新的备注说明"`
	ProxyURL               *string        `json:"proxy_url,omitempty" doc:"新的独立代理地址（空串表示清空）"`
	ClearProxy             *bool          `json:"clear_proxy,omitempty" doc:"是否显式清空该账号的独立出口代理"`
	ClearCooldown          *bool          `json:"clear_cooldown,omitempty" doc:"是否立即清除限流冷却时间"`
	CredentialsJSON        map[string]any `json:"credentials_json,omitempty" doc:"更新托管的 OAuth 凭据对象"`
}

// PKCEStartInputBody 描述启动三步 OAuth2 PKCE 授权的请求体。
type PKCEStartInputBody struct {
	ReauthorizeAccountID string  `json:"reauthorize_account_id,omitempty" maxLength:"128" doc:"定向重新授权的原账号 ID，保留原有账务、状态和关联"`
	Alias                string  `json:"alias" minLength:"1" maxLength:"60" doc:"账号展示别名"`
	Email                string  `json:"email,omitempty" doc:"可选预设邮箱（用于授权页 login_hint）"`
	Tier                 string  `json:"tier,omitempty" doc:"订阅档位（默认 pro）"`
	Role                 string  `json:"role,omitempty" doc:"账号角色（默认 compute）"`
	StorageAccountID     *string `json:"storage_account_id,omitempty" doc:"可选绑定的存储账号标识"`
	ProxyURL             *string `json:"proxy_url,omitempty" doc:"可选账号独立代理地址"`
	Note                 string  `json:"note,omitempty" maxLength:"300" doc:"可选备注"`
}

// PKCEStartOutputBody 描述第一步生成的 PKCE 会话与授权链接。
type PKCEStartOutputBody struct {
	SessionID     string `json:"session_id" doc:"开放授权会话标识"`
	State         string `json:"state" doc:"防跨站伪造状态校验码"`
	CodeChallenge string `json:"code_challenge" doc:"PKCE S256 挑战摘要"`
	AuthURL       string `json:"auth_url" doc:"谷歌开放授权跳转链接"`
	Mode          string `json:"mode" doc:"当前运行模式"`
	ExpiresAt     string `json:"expires_at" doc:"会话过期时间（15 分钟有效）"`
	Instructions  string `json:"instructions" doc:"简体中文操作指引"`
}

// PKCEExchangeInputBody 描述第三步提交授权码或完整回调链接换取令牌的请求体。
type PKCEExchangeInputBody struct {
	SessionID string `json:"session_id" minLength:"1" doc:"第一步返回的开放授权会话标识"`
	State     string `json:"state" minLength:"1" doc:"第一步返回的状态校验码"`
	Code      string `json:"code" minLength:"1" doc:"谷歌页面返回的授权码或完整回调链接"`
}

// PKCEExchangeOutputBody 描述完成开放授权换证与加密入库后的结果。
type PKCEExchangeOutputBody struct {
	OK      bool       `json:"ok" doc:"换证入库是否成功"`
	Mode    string     `json:"mode" doc:"当前运行模式"`
	Account AccountOut `json:"account" doc:"已完成授权入库的脱敏账号视图"`
	Message string     `json:"message" doc:"中文操作回执"`
}

// SyncedNodeItem 描述同步到的单个云端协作节点摘要。
type SyncedNodeItem struct {
	ID            string  `json:"id" doc:"显卡池节点标识"`
	Name          string  `json:"name" doc:"节点展示名称"`
	AccountID     string  `json:"account_id" doc:"所属账号标识"`
	GPUType       string  `json:"gpu_type" doc:"显卡型号"`
	VRAMTotalGB   float64 `json:"vram_total_gb" doc:"显存总量（GB）"`
	CUPerHour     float64 `json:"cu_per_hour" doc:"动态校准后的单卡每小时计算单元单价"`
	Status        string  `json:"status" doc:"节点运行状态"`
	ColabEndpoint string  `json:"colab_endpoint" doc:"谷歌云端运行时端点标识"`
	ProxyURL      string  `json:"proxy_url,omitempty" doc:"运行时代理基址"`
}

// CCUInfoSummary 汇总本次官方账单同步得到的余额、燃速与实扣落账信息。
type CCUInfoSummary struct {
	BalanceUnavailable    bool    `json:"balance_unavailable,omitempty" doc:"官方接口未提供余额和燃速"`
	CurrentBalance        float64 `json:"current_balance" doc:"谷歌官方当前计算单元余额"`
	ConsumptionRateHourly float64 `json:"consumption_rate_hourly" doc:"谷歌官方实时每小时总消耗速率"`
	LoggedCUConsumed      float64 `json:"logged_cu_consumed" doc:"本次自动写入账单流水的真实余额降幅"`
	AssignmentsCount      int     `json:"assignments_count" doc:"远端活跃云端实例数量"`
}

// SyncAccountResult 描述单个账号同步完成后的完整返回。
type SyncAccountResult struct {
	OK          bool             `json:"ok" doc:"同步是否成功"`
	Mode        string           `json:"mode" doc:"当前运行模式"`
	Account     AccountOut       `json:"account" doc:"同步更新后的账号脱敏视图"`
	CCUInfo     CCUInfoSummary   `json:"ccu_info" doc:"官方账单余额与消耗校准摘要"`
	SyncedNodes []SyncedNodeItem `json:"synced_nodes" doc:"该账号下当前活跃云端协作节点列表"`
	Message     string           `json:"message" doc:"中文同步结果说明"`
}

// SyncAllInputBody 描述批量一键同步账号的可选过滤参数。
type SyncAllInputBody struct {
	AccountIDs      []string `json:"account_ids,omitempty" doc:"可选指定同步的账号标识列表，留空同步全部"`
	IncludeDisabled bool     `json:"include_disabled,omitempty" doc:"是否包含冻结、暂停或纯存储账号（默认 false 跳过）"`
}

// SyncAllItem 描述批量同步中单个账号的执行结果。
type SyncAllItem struct {
	RetryAfterSeconds int      `json:"retry_after_seconds,omitempty" doc:"本账号再次手动同步前的剩余秒数"`
	AccountID         string   `json:"account_id" doc:"账号标识"`
	Alias             string   `json:"alias" doc:"账号别名"`
	OK                bool     `json:"ok" doc:"是否同步成功"`
	Skipped           bool     `json:"skipped" doc:"是否按规则跳过"`
	CUBalance         *float64 `json:"cu_balance,omitempty" doc:"同步后的最新可用余额"`
	Status            string   `json:"status" doc:"账号状态"`
	SyncedNodesCount  int      `json:"synced_nodes_count" doc:"活跃云端节点数量"`
	LoggedCUConsumed  float64  `json:"logged_cu_consumed" doc:"本次自动记录的实扣消耗"`
	Error             string   `json:"error,omitempty" doc:"失败或跳过原因（已脱敏）"`
}

// SyncAllResult 描述批量同步的整体统计。
type SyncAllResult struct {
	OK         bool          `json:"ok" doc:"是否全部无失败"`
	Mode       string        `json:"mode" doc:"当前运行模式"`
	Total      int           `json:"total" doc:"本次覆盖账号总数"`
	Succeeded  int           `json:"succeeded" doc:"成功同步数量"`
	Failed     int           `json:"failed" doc:"失败数量"`
	Skipped    int           `json:"skipped" doc:"跳过数量"`
	DurationMS int64         `json:"duration_ms" doc:"总耗时（毫秒）"`
	Items      []SyncAllItem `json:"items" doc:"逐账号结果明细"`
	Message    string        `json:"message" doc:"中文汇总说明"`
}

// AccountBatchesSummary 描述单个账号全部 90 天计算单元批次视图。
type AccountBatchesSummary struct {
	AccountID      string       `json:"account_id" doc:"账号标识"`
	ActiveBalance  float64      `json:"active_balance" doc:"未过期有效计算单元总余额"`
	ExpiringSoonCU float64      `json:"expiring_soon_cu" doc:"14 天内即将到期计算单元数量"`
	Total          int          `json:"total" doc:"批次总条数"`
	Items          []CUBatchOut `json:"items" doc:"批次明细列表（按过期日升序）"`
}

// AddBatchInput 描述追加一笔计算单元充值包的请求体。
type AddBatchInput struct {
	GrantedCU float64 `json:"granted_cu" doc:"新增计算单元数量（必须大于 0）"`
	ValidDays int     `json:"valid_days,omitempty" doc:"有效天数（1~365，默认 90 天）"`
	Note      string  `json:"note,omitempty" maxLength:"200" doc:"批次备注"`
}

// ReconcileRunResult 描述后台定时自动对账协程单轮执行统计。
type ReconcileRunResult struct {
	OK            bool     `json:"ok"`
	Skipped       bool     `json:"skipped"`
	SkippedLocked bool     `json:"skipped_locked"`
	Mode          string   `json:"mode"`
	Checked       int      `json:"checked"`
	Succeeded     int      `json:"succeeded"`
	Failed        int      `json:"failed"`
	AccountIDs    []string `json:"account_ids"`
}
