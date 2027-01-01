// 包 ledger 实现算力账单汇总与近 30 天曲线、流水与审计检索、系统设置、新手向导与脱敏配置备份恢复。
package ledger

import (
	"errors"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	// MaxBackupRecipes 单次脱敏配置恢复允许导入的最大自定义配方条数。
	MaxBackupRecipes = 200
	// MaxBackupPresets 单次脱敏配置恢复允许导入的最大抢卡策略预设条数。
	MaxBackupPresets = core.RacerPresetLimit
	// MaxBackupSnippets 单次脱敏配置恢复允许导入的最大工作台命令书签条数（与单库容量上限严格一致）。
	MaxBackupSnippets = core.WorkbenchSnippetLimit
)

var (
	// ErrInvalidLedgerInput 表示账单、设置或备份快照参数不合法。
	ErrInvalidLedgerInput = errors.New("参数不合法")
	// ErrUnredactedBackup 表示拒绝导入未标注 redacted=true 的非脱敏快照。
	ErrUnredactedBackup = errors.New("为防范明文凭据意外导入，仅接受显式标注 redacted=true 的脱敏配置快照")
)

// DailyCurvePoint 表示单个自然日（UTC）的算力消耗统计点。
type DailyCurvePoint struct {
	Date                string  `json:"date" doc:"自然日日期（YYYY-MM-DD）"`
	ConsumedCU          float64 `json:"consumed_cu" doc:"当日累计净消耗计算单元（CU；真实模式下等于官方已确认净消耗与本地停机暂估/冲回净额之和）"`
	OfficialConsumedCU  float64 `json:"official_consumed_cu" doc:"当日谷歌官方对账已确认消耗计算单元（演练模式下为 0）"`
	EstimatedConsumedCU float64 `json:"estimated_consumed_cu" doc:"当日仍属本地停机暂估或估算冲回待官方对账净额（演练模式下为 0）"`
	DurationMinutes     float64 `json:"duration_minutes" doc:"当日累计计费时长（分钟）"`
	RecordsCount        int     `json:"records_count" doc:"当日流水笔数"`
}

// AccountSpendStat 按账号分组的算力消耗统计。
type AccountSpendStat struct {
	AccountID    string  `json:"account_id" doc:"账号编号"`
	AccountAlias string  `json:"account_alias" doc:"账号别名"`
	ConsumedCU   float64 `json:"consumed_cu" doc:"累计消耗计算单元"`
	RecordsCount int     `json:"records_count" doc:"流水笔数"`
}

// AccountFilterOption 描述账本流水可筛选账号选项（同时覆盖普通消费流水与仅余额调整流水，含仍有历史流水的已删除账号）。
type AccountFilterOption struct {
	AccountID          string `json:"account_id" doc:"账号编号"`
	AccountAlias       string `json:"account_alias" doc:"账号别名（已删除账号自动回退窗口终点前最新非空历史别名）"`
	RecordsCount       int    `json:"records_count" doc:"当前窗口内全部可查询账本流水笔数（含消费与余额调整）"`
	ConsumptionRecords int    `json:"consumption_records" doc:"其中算力消耗/估算/冲回类流水笔数"`
	AdjustmentRecords  int    `json:"adjustment_records" doc:"其中余额调整类流水笔数"`
}

// GPUSpendStat 按显卡档位分组的算力消耗统计。
type GPUSpendStat struct {
	GPUType         string  `json:"gpu_type" doc:"显卡档位"`
	ConsumedCU      float64 `json:"consumed_cu" doc:"累计消耗计算单元"`
	DurationMinutes float64 `json:"duration_minutes" doc:"累计计费时长（分钟）"`
	RecordsCount    int     `json:"records_count" doc:"流水笔数"`
}

// LedgerSummaryOut 汇总今日已耗、近 30 天每日曲线、总消耗与 live/simulation 双口径对照。
type LedgerSummaryOut struct {
	Mode                        string             `json:"mode" doc:"当前统计主口径：live 或 simulation"`
	Days                        int                `json:"days" doc:"每日曲线窗口天数（默认 30）"`
	TodayConsumedCU             float64            `json:"today_consumed_cu" doc:"今日（UTC）当前口径累计净已耗计算单元（真实模式下包含官方已确认实扣与本地停机暂估/冲回净额）"`
	TodayOfficialConsumedCU     float64            `json:"today_official_consumed_cu" doc:"今日（UTC）谷歌官方对账已确认净消耗计算单元（演练模式下为 0）"`
	TodayEstimatedConsumedCU    float64            `json:"today_estimated_consumed_cu" doc:"今日（UTC）仍属本地停机暂估或估算冲回待官方对账部分的净额（演练模式下为 0）"`
	TodayIncludesEstimate       bool               `json:"today_includes_estimate" doc:"今日汇总是否包含待官方对账的本地停机暂估或估算冲回差额"`
	ConsumptionBasisNote        string             `json:"consumption_basis_note,omitempty" doc:"当前统计口径中文说明（明示官方已确认与本地停机估算区分）"`
	WindowConsumedCU            float64            `json:"window_consumed_cu" doc:"近 N 天窗口内当前口径累计消耗"`
	TotalConsumedCU             float64            `json:"total_consumed_cu" doc:"当前口径历史总消耗计算单元"`
	LiveTotalCU                 float64            `json:"live_total_cu" doc:"真实云端（live）历史总消耗（严格独立口径）"`
	SimulationTotalCU           float64            `json:"simulation_total_cu" doc:"仿真演练（simulation）历史总消耗（严格独立口径）"`
	TotalCUBalance              float64               `json:"total_cu_balance" doc:"全池非禁用已知余额账号剩余总计算单元（与 /api/accounts 的 total_cu_balance 同源一致）"`
	TotalCURemaining            float64               `json:"total_cu_remaining" doc:"全池剩余计算单元（与 total_cu_balance 同源同值）"`
	DispatchableCURemaining     float64               `json:"dispatchable_cu_remaining" doc:"可调度健康算力号剩余计算单元（与 /api/accounts 的 usable_cu_balance 同源一致）"`
	BalancePartial              bool                  `json:"balance_partial" doc:"是否处于已知与未公开余额混合状态（known>0 且 unknown>0；全部未公开时为 false，由 known=0 且 unknown>0 表达）"`
	KnownBalanceAccounts        int                   `json:"known_balance_accounts" doc:"余额已公开的非停用算力及存算一体账号数"`
	UnknownBalanceAccounts      int                   `json:"unknown_balance_accounts" doc:"余额未公开的非停用算力及存算一体账号数"`
	ActiveBurnRatePerHour       float64               `json:"active_burn_rate_per_hour" doc:"当前口径活跃计费显卡每小时燃烧速率"`
	EstimatedRunwayHours        *float64              `json:"estimated_runway_hours,omitempty" doc:"按最快断卡（木桶最短板）计算的预计剩余续航小时数"`
	MinActiveAccountRunwayHours *float64              `json:"min_active_account_runway_hours,omitempty" doc:"在跑账号中最快断卡的预计剩余可用时长（木桶最短板，小时）"`
	ActivePoolRunwayHours       *float64              `json:"active_pool_runway_hours,omitempty" doc:"在跑账号池加权可续时长（在跑账号有效余额之和除以在跑总燃速，小时）"`
	IdleStandbyCUBalance        float64               `json:"idle_standby_cu_balance" doc:"当前无在跑计费卡的可调度账号闲置备用计算单元总量"`
	RunwayBurnRateCUPerHour     float64               `json:"runway_burn_rate_cu_per_hour" doc:"参与预计可用时长计算的真实分母燃速（已排除无主卡与冻结/未上报僵尸卡）"`
	DailyCurve                  []DailyCurvePoint     `json:"daily_curve" doc:"连续近 N 天每日算力消耗曲线（空日补零）"`
	ByAccount                   []AccountSpendStat    `json:"by_account" doc:"按账号消耗分布"`
	FilterAccounts              []AccountFilterOption `json:"filter_accounts" doc:"当前窗口内全部可按账号筛选的账号清单（包含仅有余额调整流水的账号与已删账号历史流水）"`
	ByGPU                       []GPUSpendStat        `json:"by_gpu" doc:"按显卡档位消耗分布"`
	CheckedAt                   string                `json:"checked_at" doc:"统计生成时间"`
}

// LedgerRecordOut 单条算力消耗账单流水。
type LedgerRecordOut struct {
	ID                  string  `json:"id" doc:"流水编号"`
	AccountID           *string `json:"account_id,omitempty" doc:"关联账号编号"`
	AccountAlias        string  `json:"account_alias" doc:"账号别名"`
	NodeID              *string `json:"node_id,omitempty" doc:"关联节点编号"`
	GPUType             string  `json:"gpu_type" doc:"显卡档位"`
	DurationMinutes     float64 `json:"duration_minutes" doc:"计费时长（分钟）"`
	CUConsumed          float64 `json:"cu_consumed" doc:"消耗计算单元（CU）"`
	BalanceAdjustmentCU float64 `json:"balance_adjustment_cu,omitempty" doc:"账号余额调整（带符号的 CU 差额，单独列示）"`
	AccountingCategory  string  `json:"accounting_category,omitempty" doc:"统计口径分类：official_confirmed/local_stop_estimate/estimate_offset/balance_adjustment/simulation"`
	Mode                string  `json:"mode" doc:"口径模式：live 或 simulation"`
	Note                string  `json:"note" doc:"中文备注"`
	CreatedAt           string  `json:"created_at" doc:"记账原始时间文本"`
	CreatedAtUTC        string  `json:"created_at_utc,omitempty" doc:"统一规范化为标准 RFC3339 UTC 的记账时间（非法日历日期省略）"`
}

// AuditLogOut 单条系统操作审计日志。
type AuditLogOut struct {
	ID           string         `json:"id" doc:"审计编号"`
	Actor        string         `json:"actor" doc:"操作者"`
	Action       string         `json:"action" doc:"动作标识"`
	Resource     string         `json:"resource" doc:"目标资源"`
	Status       string         `json:"status" doc:"执行结果状态"`
	Detail       string         `json:"detail" doc:"中文详情说明"`
	Metadata     map[string]any `json:"metadata" doc:"结构化扩展元数据"`
	CreatedAt    string         `json:"created_at" doc:"发生原始时间文本"`
	CreatedAtUTC string         `json:"created_at_utc,omitempty" doc:"统一规范化为标准 RFC3339 UTC 的发生时间（非法日历日期省略）"`
}

// AuditExportItem 保留脱敏审计文件公开的六个字段。
type AuditExportItem struct {
	CreatedAt string `json:"created_at" doc:"发生时间"`
	Actor     string `json:"actor" doc:"操作者"`
	Action    string `json:"action" doc:"动作标识"`
	Resource  string `json:"resource" doc:"目标资源"`
	Status    string `json:"status" doc:"执行结果状态"`
	Detail    string `json:"detail" doc:"中文详情说明"`
}

// AuditExportOut 是单次导出的审计快照。
type AuditExportOut struct {
	ExportedAt time.Time         `json:"exported_at" doc:"生成文件的 UTC 时间"`
	WindowDays int               `json:"window_days" doc:"筛选的 UTC 自然日天数，0 表示全部历史"`
	Total      int               `json:"total" doc:"满足筛选条件的总记录数"`
	Sanitized  bool              `json:"sanitized" doc:"已排除审计编号和扩展元数据"`
	Items      []AuditExportItem `json:"items" nullable:"false" doc:"按时间倒序导出的审计明细，最多一万条"`
}

// WebhookItem 描述脱敏后的告警通知通道（绝不含密钥明文）。
type WebhookItem struct {
	ID        string   `json:"id,omitempty" doc:"通道编号"`
	Name      string   `json:"name" doc:"通道名称"`
	Channel   string   `json:"channel,omitempty" doc:"通道类型：generic/telegram/discord/feishu/dingtalk/wecom"`
	URL       string   `json:"url" doc:"脱敏回调地址"`
	Enabled   bool     `json:"enabled" doc:"是否启用"`
	Events    []string `json:"events,omitempty" doc:"订阅告警事件类型"`
	HasSecret bool     `json:"has_secret,omitempty" doc:"是否已配置签名密钥（当前版本未启用回调签名，恒为 false）"`
}

// SystemSettingsOut 系统全局设置对外视图（敏感代理仅返脱敏掩码）。
type SystemSettingsOut struct {
	Mode                            string        `json:"mode" doc:"当前运行模式：live 或 simulation"`
	SiteTitle                       string        `json:"site_title" doc:"站点展示标题"`
	PrivacyMaskDefault              bool          `json:"privacy_mask_default" doc:"是否默认开启录屏隐私打码模式"`
	HasDefaultProxy                 bool          `json:"has_default_proxy" doc:"是否已配置全局默认出口代理"`
	DefaultProxyMasked              string        `json:"default_proxy_masked" doc:"脱敏后的全局默认出口代理"`
	DefaultProxyDecryptFailed       bool          `json:"default_proxy_decrypt_failed,omitempty" doc:"默认出口代理密文是否因主密钥变更或损坏而无法解密"`
	HasHFToken                      bool          `json:"has_hf_token" doc:"是否已在系统设置中配置 HuggingFace 门禁令牌"`
	HFTokenMasked                   string        `json:"hf_token_masked" doc:"脱敏后的 HuggingFace 门禁令牌掩码"`
	HFTokenDecryptFailed            bool          `json:"hf_token_decrypt_failed,omitempty" doc:"HuggingFace 门禁令牌密文是否因主密钥变更或损坏而无法解密"`
	HasEnvHFToken                   bool          `json:"has_env_hf_token,omitempty" doc:"控制面宿主环境变量中是否已配置 HF_TOKEN"`
	BillingReconcileIntervalSeconds int           `json:"billing_reconcile_interval_seconds" doc:"后台官方账单对账周期（秒）"`
	KeepAliveDefaultIntervalSeconds int           `json:"keep_alive_default_interval_seconds" doc:"新卡默认自动保活周期（秒）"`
	Webhooks                        []WebhookItem `json:"webhooks" doc:"告警通知通道列表。空数组表示尚未配置，null 表示已存通道配置不可读。"`
	WebhooksRevision                string        `json:"webhooks_revision" doc:"当前告警通道列表的修订号，提交列表时可用它检查编辑冲突。"`
	UpdatedAt                       string        `json:"updated_at" doc:"最近更新时间"`
}

// UpdateSettingsRequest 局部更新系统设置请求。
type UpdateSettingsRequest struct {
	Mode                            *string        `json:"mode,omitempty" doc:"切换运行模式：live 或 simulation"`
	SiteTitle                       *string        `json:"site_title,omitempty" maxLength:"60" doc:"自定义站点标题"`
	PrivacyMaskDefault              *bool          `json:"privacy_mask_default,omitempty" doc:"默认录屏打码开关"`
	DefaultProxyURL                 *string        `json:"default_proxy_url,omitempty" maxLength:"512" doc:"全局默认出口代理（空串清空，非空加密存储）"`
	HFToken                         *string        `json:"hf_token,omitempty" maxLength:"512" doc:"HuggingFace 门禁模型访问令牌（空串清空，非空加密存储）"`
	BillingReconcileIntervalSeconds *int           `json:"billing_reconcile_interval_seconds,omitempty" doc:"对账周期（60~86400 秒）"`
	KeepAliveDefaultIntervalSeconds *int           `json:"keep_alive_default_interval_seconds,omitempty" doc:"默认保活周期（60~1800 秒）"`
	Webhooks                        *[]WebhookItem `json:"webhooks,omitempty" doc:"更新告警通道列表"`
	ExpectedWebhooksRevision        *string        `json:"expected_webhooks_revision,omitempty" maxLength:"64" doc:"编辑这份告警通道列表时读取的修订号。已被其他请求更新时返回 409。"`
}

// OnboardingStateOut 新手引导向导持久化状态与自动探测进展。
type OnboardingStateOut struct {
	Completed      bool            `json:"completed" doc:"是否已完成新手向导"`
	Dismissed      bool            `json:"dismissed" doc:"是否已手动关闭不再自动弹出"`
	CurrentStep    int             `json:"current_step" doc:"当前停留步骤序号（1~5）"`
	CompletedSteps []string        `json:"completed_steps" doc:"已手工勾选完成的引导步骤列表"`
	DetectedSteps  map[string]bool `json:"detected_steps" doc:"后端实时探测到的环境准备状态"`
	UpdatedAt      string          `json:"updated_at" doc:"最近更新时间"`
}

// UpdateOnboardingRequest 更新新手引导向导进度请求。
type UpdateOnboardingRequest struct {
	Completed      *bool     `json:"completed,omitempty" doc:"标记新手向导是否已完成"`
	Dismissed      *bool     `json:"dismissed,omitempty" doc:"标记是否关闭引导弹窗"`
	CurrentStep    *int      `json:"current_step,omitempty" doc:"当前步骤序号（1~5）"`
	CompletedSteps *[]string `json:"completed_steps,omitempty" doc:"已完成的步骤标识列表"`
}

// BackupSettingsSection 脱敏备份中的系统设置分节（绝不含密文或明文代理账密）。
type BackupSettingsSection struct {
	Mode                            string        `json:"mode,omitempty"`
	SiteTitle                       string        `json:"site_title,omitempty"`
	PrivacyMaskDefault              *bool         `json:"privacy_mask_default,omitempty"`
	DefaultProxyMasked              string        `json:"default_proxy_masked,omitempty"`
	HasHFToken                      bool          `json:"has_hf_token,omitempty"`
	HFTokenMasked                   string        `json:"hf_token_masked,omitempty"`
	BillingReconcileIntervalSeconds int           `json:"billing_reconcile_interval_seconds,omitempty"`
	KeepAliveDefaultIntervalSeconds int           `json:"keep_alive_default_interval_seconds,omitempty"`
	Webhooks                        []WebhookItem `json:"webhooks,omitempty"`
}

// BackupGatewayConfigSection 脱敏备份中的统一推理网关策略分节。
type BackupGatewayConfigSection struct {
	RoutingStrategy               string `json:"routing_strategy"`
	CircuitBreakerThreshold       int    `json:"circuit_breaker_threshold"`
	CircuitBreakerCooldownSeconds int    `json:"circuit_breaker_cooldown_seconds"`
	MaxRetries                    int    `json:"max_retries"`
	TimeoutSeconds                int    `json:"timeout_seconds"`
}

// BackupPresetItem 脱敏备份中的单条抢卡策略预设。
type BackupPresetItem struct {
	ID                  string   `json:"id"`
	Name                string   `json:"name"`
	Description         string   `json:"description,omitempty"`
	GPUTiers            []string `json:"gpu_tiers"`
	MinVRAMGB           float64  `json:"min_vram_gb"`
	AccountIDs          []string `json:"account_ids,omitempty"`
	PollIntervalSeconds float64  `json:"poll_interval_seconds"`
	MaxRounds           int      `json:"max_rounds"`
	Continuous          bool     `json:"continuous"`
}

// BackupSnippetItem 脱敏备份中的单条无密钥工作台常用命令书签。
type BackupSnippetItem struct {
	ID          string `json:"id"`
	Title       string `json:"title"`
	Command     string `json:"command"`
	Category    string `json:"category,omitempty"`
	Description string `json:"description,omitempty"`
}

// BackupCustomRecipeItem 脱敏备份中的单条用户自定义模型配方（严禁包含 builtin=1 官方配方）。
type BackupCustomRecipeItem struct {
	ID              string         `json:"id"`
	Name            string         `json:"name"`
	Category        string         `json:"category,omitempty"`
	Description     string         `json:"description,omitempty"`
	DefaultGPU      string         `json:"default_gpu,omitempty"`
	EstimatedVRAMGB float64        `json:"estimated_vram_gb"`
	EstimatedDiskGB float64        `json:"estimated_disk_gb"`
	ModelRepo       string         `json:"model_repo,omitempty"`
	LicenseName     string         `json:"license_name,omitempty"`
	ParamsB         float64        `json:"params_b,omitempty"`
	DefaultQuant    string         `json:"default_quant,omitempty"`
	ReleaseLabel    string         `json:"release_label,omitempty"`
	SourceURL       string         `json:"source_url,omitempty"`
	Workflow        map[string]any `json:"workflow_json,omitempty"`
	ExtractedParams []any          `json:"extracted_params,omitempty"`
}

// BackupAccountSummaryItem 脱敏备份中的账号只读摘要（零明文邮箱、零凭据、零代理账密）。
type BackupAccountSummaryItem struct {
	ID             string `json:"id"`
	Alias          string `json:"alias"`
	EmailMasked    string `json:"email_masked"`
	Tier           string `json:"tier"`
	Role           string `json:"role"`
	Status         string `json:"status"`
	ProxyMasked    string `json:"proxy_url_masked,omitempty"`
	HasCredentials bool   `json:"has_credentials"`
}

// RedactedBackupSnapshot 脱敏配置快照顶层结构。
type RedactedBackupSnapshot struct {
	SchemaVersion     string                      `json:"schema_version" doc:"快照结构版本"`
	ExportedAt        string                      `json:"exported_at" doc:"导出时间"`
	Version           string                      `json:"version" doc:"导出程序版本"`
	Redacted          bool                        `json:"redacted" doc:"脱敏标识（恢复时必须严格为 true）"`
	Settings          *BackupSettingsSection      `json:"settings,omitempty" doc:"脱敏系统设置"`
	GatewayConfig     *BackupGatewayConfigSection `json:"gateway_config,omitempty" doc:"统一推理网关路由策略"`
	RacerPresets      []BackupPresetItem          `json:"racer_presets,omitempty" doc:"抢卡策略预设清单"`
	WorkbenchSnippets []BackupSnippetItem         `json:"workbench_snippets,omitempty" doc:"无密钥工作台常用命令书签清单"`
	CustomRecipes     []BackupCustomRecipeItem    `json:"custom_recipes,omitempty" doc:"用户自定义模型配方清单"`
	AccountsSummary   []BackupAccountSummaryItem  `json:"accounts_summary,omitempty" doc:"只读账号脱敏清单（不自动写回）"`
	Warnings          []string                    `json:"warnings,omitempty" doc:"导出时跳过的条目编号及原因"`
}

// BackupRestoreResult 脱敏配置快照原子恢复结果回执。
type BackupRestoreResult struct {
	OK                      bool     `json:"ok" doc:"是否恢复成功"`
	RestoredSections        []string `json:"restored_sections" doc:"本次原子恢复生效的配置分节"`
	RestoredPresetsCount    int      `json:"restored_presets_count" doc:"恢复的抢卡策略预设数"`
	RestoredSnippetsCount   int      `json:"restored_snippets_count" doc:"恢复的工作台常用命令书签数"`
	RestoredRecipesCount    int      `json:"restored_recipes_count" doc:"恢复的用户自定义模型配方数"`
	SkippedBuiltinRecipeIDs []string `json:"skipped_builtin_recipe_ids" doc:"因与官方内置配方编号冲突而被保护跳过的配方列表"`
	Warnings                []string `json:"warnings" doc:"脱敏恢复后需管理员按需手动补充的敏感配置提醒列表"`
	Message                 string   `json:"message" doc:"中文恢复回执"`
}

// RoundFloat 四舍五入工具。
func RoundFloat(val float64, decimals int) float64 {
	if math.IsNaN(val) || math.IsInf(val, 0) {
		return 0
	}
	p := math.Pow(10, float64(decimals))
	if p == 0 || math.IsInf(val*p, 0) || math.IsInf(p, 0) {
		return 0
	}
	rounded := math.Round(val*p) / p
	if rounded == 0 || math.IsInf(rounded, 0) {
		return 0
	}
	return rounded
}

// MaskProxyURL 脱敏代理地址，抹除用户名与密码并仅保留协议与主机端口。
func MaskProxyURL(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	u, err := url.Parse(clean)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "***"
	}
	if u.User != nil {
		return u.Scheme + "://***@" + u.Host
	}
	return u.Scheme + "://" + u.Host
}

// MaskEmail 脱敏邮箱地址（保留首尾极少量字符），严防快照暴露完整邮箱。
func MaskEmail(raw string) string {
	clean := strings.TrimSpace(raw)
	parts := strings.SplitN(clean, "@", 2)
	if len(parts) != 2 || parts[0] == "" {
		return "***"
	}
	local := []rune(parts[0])
	if len(local) <= 2 {
		return string(local[0]) + "***@" + parts[1]
	}
	return string(local[:2]) + "***@" + parts[1]
}

// MaskWebhookURL 对告警 Webhook 回调地址执行视图层脱敏（隐藏全部路径令牌、查询参数与内嵌账密，绝不截断落库原值）。
func MaskWebhookURL(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	u, err := url.Parse(clean)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "***"
	}
	base := strings.ToLower(u.Scheme) + "://"
	if u.User != nil {
		base += "***@"
	}
	base += u.Host
	// 路径任何一段都可能是凭据（如 Telegram 的 /bot<TOKEN>/sendMessage、Slack 的 /services/T../B../xxx），一律整体隐藏。
	if u.Path != "" && u.Path != "/" {
		return base + "/***"
	}
	if u.RawQuery != "" {
		return base + "?***"
	}
	return base
}

// DecryptedWebhookItem 描述经保险箱解密后的完整告警通道配置（仅限服务端内部告警派发使用，绝不可直接返回前端）。
type DecryptedWebhookItem struct {
	ID        string
	Name      string
	Channel   string
	URL       string
	Enabled   bool
	Events    []string
	HasSecret bool
}
