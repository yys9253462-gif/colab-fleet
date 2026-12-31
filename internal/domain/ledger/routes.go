// 本文件向 Huma 注册账单汇总、账单流水、审计日志、系统设置、新手向导与脱敏配置备份恢复强类型接口。
package ledger

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

// RegisterRoutes 向 Huma 注册账单、审计、系统设置、新手向导与脱敏备份全套路由。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	type summaryInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Mode          string `query:"mode" doc:"可选口径过滤：live 或 simulation（留空按当前运行模式）"`
		Days          int    `query:"days" default:"30" minimum:"1" maximum:"90" doc:"每日曲线统计天数（默认 30 天）"`
	}
	type summaryOutput struct {
		Body LedgerSummaryOut
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-ledger-summary",
		Method:      http.MethodGet,
		Path:        "/api/ledger/summary",
		Summary:     "查询算力账单汇总、今日已耗与近 30 天每日曲线",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *summaryInput) (*summaryOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.GetSummary(ctx, input.Mode, input.Days)
		if err != nil {
			return nil, huma.Error500InternalServerError("汇总算力账单失败")
		}
		return &summaryOutput{Body: res}, nil
	})

	type recordsInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Mode          string `query:"mode" doc:"口径过滤：live 或 simulation"`
		AccountID     string `query:"account_id" doc:"按账号编号过滤"`
		GPUType       string `query:"gpu_type" doc:"按显卡档位过滤"`
		GPUUnassigned bool   `query:"gpu_unassigned" doc:"仅筛选未关联显卡档位的流水；不能与非空 gpu_type 同时使用"`
		Days          int    `query:"days" minimum:"0" maximum:"365" doc:"按最近 N 天筛选（0 表示不限）"`
		Limit         int    `query:"limit" default:"50" minimum:"1" maximum:"500" doc:"分页条数"`
		Offset        int    `query:"offset" default:"0" minimum:"0" maximum:"100000" doc:"分页偏移量"`
	}
	type recordsOutput struct {
		Body struct {
			Items []LedgerRecordOut `json:"items" doc:"算力账单流水明细"`
			Total int               `json:"total" doc:"符合条件的总流水数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-ledger-records",
		Method:      http.MethodGet,
		Path:        "/api/ledger/records",
		Summary:     "分页查询算力消耗账单流水",
		Tags:        []string{"账单与系统治理"},
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusInternalServerError},
	}, func(ctx context.Context, input *recordsInput) (*recordsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, total, err := svc.listFilteredRecords(ctx, ledgerRecordFilter{
			mode: input.Mode, accountID: input.AccountID, gpuType: input.GPUType,
			days: input.Days, gpuUnassigned: input.GPUUnassigned,
		}, input.Limit, input.Offset)
		if err != nil {
			if errors.Is(err, ErrInvalidLedgerInput) {
				return nil, mapLedgerError(err)
			}
			return nil, huma.Error500InternalServerError("查询算力账单流水失败")
		}
		out := &recordsOutput{}
		out.Body.Items = items
		out.Body.Total = total
		return out, nil
	})

	type AuditQuery struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Action        string `query:"action" doc:"按审计动作标识过滤"`
		Actor         string `query:"actor" doc:"按操作者过滤"`
		Status        string `query:"status" doc:"按状态过滤"`
		Days          int    `query:"days" minimum:"0" maximum:"365" doc:"按最近 N 天筛选"`
	}
	type auditInput struct {
		AuditQuery
		Limit  int `query:"limit" default:"50" minimum:"1" maximum:"200" doc:"分页条数"`
		Offset int `query:"offset" default:"0" minimum:"0" maximum:"100000" doc:"分页偏移量"`
	}
	type auditOutput struct {
		Body struct {
			Items []AuditLogOut `json:"items" doc:"系统安全与操作审计日志"`
			Total int           `json:"total" doc:"符合条件的总日志数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-ledger-audit",
		Method:      http.MethodGet,
		Path:        "/api/ledger/audit",
		Summary:     "分页倒序查询系统审计日志",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *auditInput) (*auditOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, total, err := svc.ListAuditLogs(ctx, input.Action, input.Actor, input.Status, input.Days, input.Limit, input.Offset)
		if err != nil {
			return nil, huma.Error500InternalServerError("查询审计日志失败")
		}
		out := &auditOutput{}
		out.Body.Items = items
		out.Body.Total = total
		return out, nil
	})

	type auditExportOutput struct {
		Body AuditExportOut
	}
	huma.Register(api, huma.Operation{
		OperationID: "export-ledger-audit",
		Method:      http.MethodGet,
		Path:        "/api/ledger/audit/export",
		Summary:     "按当前筛选导出最多一万条脱敏审计记录",
		Tags:        []string{"账单与系统治理"},
		Errors:      []int{http.StatusUnauthorized, http.StatusInternalServerError},
	}, func(ctx context.Context, input *AuditQuery) (*auditExportOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		out, err := svc.ExportAuditLogs(ctx, input.Action, input.Actor, input.Status, input.Days)
		if err != nil {
			return nil, huma.Error500InternalServerError("导出审计日志失败")
		}
		return &auditExportOutput{Body: out}, nil
	})

	type authHeaderInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	}
	type settingsOutput struct {
		Body SystemSettingsOut
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-settings",
		Method:      http.MethodGet,
		Path:        "/api/settings",
		Summary:     "查询系统全局设置（敏感凭据自动脱敏）",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *authHeaderInput) (*settingsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.GetSettings(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("读取系统设置失败")
		}
		return &settingsOutput{Body: res}, nil
	})

	type patchSettingsInput struct {
		Authorization string                `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          UpdateSettingsRequest `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-settings",
		Method:      http.MethodPatch,
		Path:        "/api/settings",
		Summary:     "更新系统全局设置",
		Tags:        []string{"账单与系统治理"},
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusConflict, http.StatusInternalServerError},
	}, func(ctx context.Context, input *patchSettingsInput) (*settingsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.UpdateSettings(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapLedgerError(err)
		}
		return &settingsOutput{Body: res}, nil
	})

	type onboardingOutput struct {
		Body OnboardingStateOut
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-settings-onboarding",
		Method:      http.MethodGet,
		Path:        "/api/settings/onboarding",
		Summary:     "查询新手引导向导进度与自动环境探测状态",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *authHeaderInput) (*onboardingOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.GetOnboarding(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("读取新手向导状态失败")
		}
		return &onboardingOutput{Body: res}, nil
	})

	type patchOnboardingInput struct {
		Authorization string                  `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          UpdateOnboardingRequest `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-settings-onboarding",
		Method:      http.MethodPatch,
		Path:        "/api/settings/onboarding",
		Summary:     "更新新手引导向导进度",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *patchOnboardingInput) (*onboardingOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.UpdateOnboarding(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapLedgerError(err)
		}
		return &onboardingOutput{Body: res}, nil
	})

	type exportBackupOutput struct {
		Body RedactedBackupSnapshot
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-system-backup",
		Method:      http.MethodGet,
		Path:        "/api/system/backup",
		Summary:     "导出严格脱敏的系统配置快照",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *authHeaderInput) (*exportBackupOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		snap, err := svc.ExportBackup(ctx, "admin")
		if err != nil {
			return nil, huma.Error500InternalServerError("导出脱敏配置快照失败")
		}
		return &exportBackupOutput{Body: snap}, nil
	})

	type restoreBackupInput struct {
		Authorization string                 `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          RedactedBackupSnapshot `json:"body"`
	}
	type restoreBackupOutput struct {
		Body BackupRestoreResult
	}
	huma.Register(api, huma.Operation{
		OperationID:  "post-system-backup",
		Method:       http.MethodPost,
		Path:         "/api/system/backup",
		Summary:      "全量预校验并单事务原子恢复脱敏配置快照",
		Tags:         []string{"账单与系统治理"},
		MaxBodyBytes: maxBackupRestoreBodyBytes,
	}, func(ctx context.Context, input *restoreBackupInput) (*restoreBackupOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.RestoreBackup(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapLedgerError(err)
		}
		return &restoreBackupOutput{Body: res}, nil
	})

	type pruneRecordsInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          struct {
			OlderThanDays int    `json:"older_than_days" minimum:"0" maximum:"3650" doc:"清理多少天前的账单流水（0 表示清空所选口径全部历史）"`
			Mode          string `json:"mode,omitempty" doc:"可选口径限制：live 或 simulation（留空清理双口径）"`
		}
	}
	type pruneRecordsOutput struct {
		Body struct {
			OK           bool   `json:"ok" doc:"清理是否成功"`
			DeletedCount int64  `json:"deleted_count" doc:"实际删除的历史账单条数"`
			Message      string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-ledger-records-prune",
		Method:      http.MethodPost,
		Path:        "/api/ledger/records/prune",
		Summary:     "按保留天数与口径清理历史算力账单流水",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *pruneRecordsInput) (*pruneRecordsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		deleted, err := svc.PruneRecords(ctx, input.Body.OlderThanDays, input.Body.Mode, "admin")
		if err != nil {
			return nil, mapLedgerError(err)
		}
		out := &pruneRecordsOutput{}
		out.Body.OK = true
		out.Body.DeletedCount = deleted
		out.Body.Message = fmt.Sprintf("已清理 %d 条历史账单流水", deleted)
		return out, nil
	})

	type testWebhookInput struct {
		Authorization string             `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          WebhookTestRequest `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-settings-webhooks-test",
		Method:      http.MethodPost,
		Path:        "/api/settings/webhooks/test",
		Summary:     "向指定告警通知钩子发送真实连通性测试消息",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *testWebhookInput) (*struct{ Body WebhookTestResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.TestWebhook(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapLedgerError(err)
		}
		return &struct{ Body WebhookTestResult }{Body: res}, nil
	})

	type preflightInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Fresh         bool   `query:"fresh" doc:"传 1 或 true 跳过 5 秒微缓存强制重查"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-system-preflight",
		Method:      http.MethodGet,
		Path:        "/api/system/preflight",
		Summary:     "执行系统开箱就绪评分、分项健康体检、临期预警与存储占用概览",
		Tags:        []string{"账单与系统治理"},
	}, func(ctx context.Context, input *preflightInput) (*struct{ Body PreflightReportOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		report, err := svc.GetPreflightWithFresh(ctx, input.Fresh)
		if err != nil {
			return nil, huma.Error500InternalServerError("执行系统就绪健康体检失败")
		}
		return &struct{ Body PreflightReportOut }{Body: report}, nil
	})
}

// MountCSVExport 在 chi 路由器上挂载带 UTF-8 BOM 的算力账单 CSV 附件导出端点 GET /api/ledger/export.csv。
// mode、account_id、days、gpu_type、gpu_unassigned 与明细查询一致。仅未关联显卡与指定档位互斥（HTTP 400）。
// X-Nexus-Exported-Rows 和 X-Nexus-Matched-Rows 分别表示 CSV 数据行数和同一快照下的匹配总数。
func MountCSVExport(r chi.Router, svc *Service, authSvc *auth.Service) {
	r.Get("/api/ledger/export.csv", func(w http.ResponseWriter, req *http.Request) {
		if authSvc == nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"认证服务未初始化"}`))
			return
		}
		// 仅接受标准 Authorization: Bearer 管理员令牌，严禁通过 ?token= 查询参数透传长效会话令牌防落日志。
		rawTok := auth.ExtractBearerToken(req.Header.Get("Authorization"))
		ok, err := authSvc.VerifySession(req.Context(), rawTok)
		if err != nil {
			// S64-A29-01：数据库瞬态故障绝不可伪装为 HTTP 401，防止前端误清管理员本地登录态。
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"detail":"校验管理员会话时数据库暂时不可用，请稍后重试"}`))
			return
		}
		if !ok {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"detail":"会话无效或已过期，请重新登录"}`))
			return
		}
		q := req.URL.Query()
		days := 0
		if dStr := strings.TrimSpace(q.Get("days")); dStr != "" {
			v, pErr := strconv.Atoi(dStr)
			if pErr != nil || v < 0 || v > 365 {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"detail":"days 必须为 0 至 365 之间的整数"}`))
				return
			}
			days = v
		}
		var unassigned bool
		if raw := strings.TrimSpace(q.Get("gpu_unassigned")); raw != "" {
			var err error
			if unassigned, err = strconv.ParseBool(raw); err != nil {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"detail":"gpu_unassigned 需要布尔值 true 或 false"}`))
				return
			}
		}
		export, expErr := svc.exportRecordsCSV(req.Context(), ledgerRecordFilter{
			mode: q.Get("mode"), accountID: q.Get("account_id"), gpuType: q.Get("gpu_type"),
			days: days, gpuUnassigned: unassigned,
		})
		if expErr != nil {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			if errors.Is(expErr, ErrInvalidLedgerInput) {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]string{"detail": expErr.Error()})
				return
			}
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"detail":"导出算力账单表格失败"}`))
			return
		}
		w.Header().Set("Content-Type", "text/csv; charset=utf-8")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, export.filename))
		w.Header().Set("X-Nexus-Exported-Rows", strconv.Itoa(export.exported))
		w.Header().Set("X-Nexus-Matched-Rows", strconv.Itoa(export.matched))
		if export.accountingBasis != "" {
			w.Header().Set("X-Nexus-Accounting-Basis", export.accountingBasis)
		}
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(export.body)
	})
}

func mapLedgerError(err error) error {
	switch {
	case errors.Is(err, errWebhookRevisionConflict):
		return huma.Error409Conflict(errWebhookRevisionConflict.Error())
	case errors.Is(err, ErrInvalidLedgerInput), errors.Is(err, ErrUnredactedBackup):
		return huma.Error400BadRequest(err.Error())
	default:
		return huma.Error500InternalServerError(core.HumanizeInternalError("系统治理操作失败，请稍后重试", err))
	}
}
