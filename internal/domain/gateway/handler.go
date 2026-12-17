// 包 gateway 的控制面 Huma 强类型 OpenAPI 3.1 路由注册实现。
package gateway

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

type authOnlyInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌"`
}

// RegisterRoutes 注册网关密钥、全局配置、用量统计、定向探活与试验场历史的全部控制面接口。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	type keysListOut struct {
		Body struct {
			Items []GatewayKey `json:"items" doc:"网关密钥列表（管理员态含已加密存储密钥的明文回显）"`
			Total int          `json:"total" doc:"密钥总数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-gateway-keys",
		Method:      http.MethodGet,
		Path:        "/api/gateway/keys",
		Summary:     "查询全部统一网关接口密钥列表",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *authOnlyInput) (*keysListOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListKeys(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("查询网关密钥列表失败")
		}
		out := &keysListOut{}
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type voiceIDReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		ID            string `path:"id" doc:"音色编号"`
	}
	type voiceOKOut struct {
		Body struct {
			OK      bool   `json:"ok"`
			Message string `json:"message"`
		}
	}
	type voicesOut struct {
		Body struct {
			Items []VoiceProfile `json:"items"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-voices",
		Method:      http.MethodGet,
		Path:        "/api/gateway/voices",
		Summary:     "列出「我的音色」（克隆音色与训练音色）",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *authOnlyInput) (*voicesOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListVoices(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("查询音色失败")
		}
		out := &voicesOut{}
		out.Body.Items = items
		return out, nil
	})

	type voiceCreateReq struct {
		Authorization string           `header:"Authorization" doc:"管理员会话令牌"`
		Body          VoiceCreateInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-voice",
		Method:        http.MethodPost,
		Path:          "/api/gateway/voices",
		DefaultStatus: http.StatusCreated,
		MaxBodyBytes:  6 << 20,
		Summary:       "上传一段 3～30 秒参考录音，保存为可在语音接口 voice 参数里使用的克隆音色",
		Tags:          []string{"统一多协议网关"},
	}, func(ctx context.Context, input *voiceCreateReq) (*struct{ Body VoiceProfile }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		v, err := svc.CreateVoice(ctx, input.Body)
		if err != nil {
			if errors.Is(err, ErrInvalidRequest) {
				return nil, huma.Error400BadRequest(strings.TrimPrefix(err.Error(), ErrInvalidRequest.Error()+": "))
			}
			return nil, huma.Error500InternalServerError("保存音色失败")
		}
		return &struct{ Body VoiceProfile }{Body: v}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-voice-audio",
		Method:      http.MethodGet,
		Path:        "/api/gateway/voices/{id}/audio",
		Summary:     "取回音色的参考录音（base64 WAV，供网页试听）",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *voiceIDReq) (*struct {
		Body struct {
			AudioB64 string `json:"audio_b64"`
		}
	}, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		raw, err := svc.VoiceAudio(ctx, input.ID)
		if errors.Is(err, ErrVoiceNotFound) {
			return nil, huma.Error404NotFound("音色不存在")
		}
		if err != nil {
			return nil, huma.Error500InternalServerError("读取录音失败")
		}
		out := &struct {
			Body struct {
				AudioB64 string `json:"audio_b64"`
			}
		}{}
		out.Body.AudioB64 = base64.StdEncoding.EncodeToString(raw)
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-voice",
		Method:      http.MethodDelete,
		Path:        "/api/gateway/voices/{id}",
		Summary:     "删除音色",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *voiceIDReq) (*voiceOKOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeleteVoice(ctx, input.ID); err != nil {
			if errors.Is(err, ErrVoiceNotFound) {
				return nil, huma.Error404NotFound("音色不存在")
			}
			return nil, huma.Error500InternalServerError("删除音色失败")
		}
		out := &voiceOKOut{}
		out.Body.OK = true
		out.Body.Message = "音色已删除"
		return out, nil
	})

	type keyCreateReq struct {
		Authorization string                `header:"Authorization" doc:"管理员会话令牌"`
		Body          GatewayKeyCreateInput `json:"body"`
	}
	type keyCreateOut struct {
		Body GatewayKeyCreateResult
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-gateway-keys",
		Method:        http.MethodPost,
		Path:          "/api/gateway/keys",
		DefaultStatus: http.StatusCreated,
		Summary:       "签发新的统一网关接口密钥（静态加密落盘并支持管理态回显）",
		Tags:          []string{"统一多协议网关"},
	}, func(ctx context.Context, input *keyCreateReq) (*keyCreateOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.CreateKey(ctx, input.Body)
		if err != nil {
			if errors.Is(err, ErrInvalidRequest) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("签发网关密钥失败")
		}
		return &keyCreateOut{Body: res}, nil
	})

	type keyPatchReq struct {
		Authorization      string               `header:"Authorization" doc:"管理员会话令牌"`
		ID                 string               `path:"id" doc:"密钥编号"`
		ExpectedBinding    string               `query:"expected_binding" enum:"fixed,independent" doc:"确认时的绑定状态，状态有变化则拒绝本次操作"`
		ExpectedKeyVersion string               `query:"expected_key_version" doc:"确认时的凭据版本，已轮换则拒绝本次操作"`
		Body               GatewayKeyPatchInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-gateway-key",
		Method:      http.MethodPatch,
		Path:        "/api/gateway/keys/{id}",
		Summary:     "更新网关密钥，或解除无活跃部署的固定密钥并停用",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *keyPatchReq) (*struct{ Body GatewayKey }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		updated, err := svc.updateKey(ctx, input.ID, input.Body, keyConfirmation{input.ExpectedBinding, input.ExpectedKeyVersion})
		if err != nil {
			if errors.Is(err, ErrKeyBindingChanged) {
				return nil, huma.Error409Conflict(ErrKeyBindingChanged.Error())
			}
			if errors.Is(err, ErrKeyNotFound) {
				return nil, huma.Error404NotFound(err.Error())
			}
			if errors.Is(err, ErrInvalidRequest) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("更新网关密钥失败")
		}
		return &struct{ Body GatewayKey }{Body: updated}, nil
	})

	type keyIDReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		ID            string `path:"id" doc:"资源编号"`
	}
	type okMsgOut struct {
		Body struct {
			OK      bool   `json:"ok" doc:"操作是否成功"`
			Message string `json:"message" doc:"中文操作回执"`
		}
	}
	type purgeKeysOut struct {
		Body struct {
			OK                 bool   `json:"ok" doc:"操作是否成功"`
			DeletedCount       int    `json:"deleted_count" doc:"本次清理的已停用密钥数量"`
			SkippedActiveCount int    `json:"skipped_active_count" doc:"因仍被活跃部署（含跨运行模式）引用而跳过保留的已停用非固定密钥数量"`
			Message            string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-gateway-keys-disabled",
		Method:      http.MethodDelete,
		Path:        "/api/gateway/keys/disabled",
		Summary:     "批量清理已停用的非固定网关密钥",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *authOnlyInput) (*purgeKeysOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		deleted, skipped, err := svc.PurgeDisabledKeysDetailed(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("清理已停用网关密钥失败")
		}
		out := &purgeKeysOut{}
		out.Body.OK = true
		out.Body.DeletedCount = deleted
		out.Body.SkippedActiveCount = skipped
		switch {
		case skipped > 0 && deleted > 0:
			out.Body.Message = fmt.Sprintf("已安全清理 %d 条已停用网关密钥，另有 %d 条仍被在线部署引用已跳过保留", deleted, skipped)
		case skipped > 0:
			out.Body.Message = fmt.Sprintf("未清理可删除密钥，%d 条已停用密钥仍被在线部署引用已跳过保留", skipped)
		default:
			out.Body.Message = fmt.Sprintf("已安全清理 %d 条已停用网关密钥", deleted)
		}
		return out, nil
	})

	type keyMutationReq struct {
		Authorization      string `header:"Authorization" doc:"管理员会话令牌"`
		ID                 string `path:"id" doc:"密钥编号"`
		ExpectedBinding    string `query:"expected_binding" enum:"fixed,independent" doc:"确认时的绑定状态，状态有变化则拒绝本次操作"`
		ExpectedKeyVersion string `query:"expected_key_version" doc:"确认时的凭据版本，已轮换则拒绝本次操作"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-gateway-key-rotate",
		Method:      http.MethodPost,
		Path:        "/api/gateway/keys/{id}/rotate",
		Summary:     "原地轮换指定网关密钥并一次性返回新明文（旧密钥即刻失效）",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *keyMutationReq) (*keyCreateOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.rotateKey(ctx, input.ID, keyConfirmation{input.ExpectedBinding, input.ExpectedKeyVersion})
		if err != nil {
			if errors.Is(err, ErrKeyBindingChanged) {
				return nil, huma.Error409Conflict(ErrKeyBindingChanged.Error())
			}
			if errors.Is(err, ErrKeyNotFound) {
				return nil, huma.Error404NotFound(err.Error())
			}
			if errors.Is(err, ErrInvalidRequest) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("轮换网关密钥失败")
		}
		return &keyCreateOut{Body: res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-gateway-key",
		Method:      http.MethodDelete,
		Path:        "/api/gateway/keys/{id}",
		Summary:     "永久删除网关密钥（固定密钥须已停用且无活跃部署）",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *keyMutationReq) (*okMsgOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.deleteKey(ctx, input.ID, keyConfirmation{input.ExpectedBinding, input.ExpectedKeyVersion}); err != nil {
			if errors.Is(err, ErrKeyBindingChanged) {
				return nil, huma.Error409Conflict(ErrKeyBindingChanged.Error())
			}
			if errors.Is(err, ErrKeyNotFound) {
				return nil, huma.Error404NotFound(err.Error())
			}
			if errors.Is(err, ErrInvalidRequest) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("删除网关密钥失败")
		}
		out := &okMsgOut{}
		out.Body.OK = true
		out.Body.Message = "已永久吊销并删除网关接口密钥"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-gateway-config",
		Method:      http.MethodGet,
		Path:        "/api/gateway/config",
		Summary:     "查询网关全局路由策略与超时配置",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *authOnlyInput) (*struct{ Body GatewayConfig }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		cfg, err := svc.GetConfig(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("读取网关配置失败")
		}
		return &struct{ Body GatewayConfig }{Body: cfg}, nil
	})

	type cfgPatchReq struct {
		Authorization string                  `header:"Authorization" doc:"管理员会话令牌"`
		Body          GatewayConfigPatchInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-gateway-config",
		Method:      http.MethodPatch,
		Path:        "/api/gateway/config",
		Summary:     "更新网关全局路由策略、熔断参数与超时秒数",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *cfgPatchReq) (*struct{ Body GatewayConfig }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		cfg, err := svc.UpdateConfig(ctx, input.Body)
		if err != nil {
			if errors.Is(err, ErrInvalidConfig) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("保存网关配置失败")
		}
		return &struct{ Body GatewayConfig }{Body: cfg}, nil
	})

	type statsReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		Hours         int    `query:"hours" default:"24" minimum:"1" maximum:"720" doc:"统计窗口小时数"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-gateway-stats",
		Method:      http.MethodGet,
		Path:        "/api/gateway/stats",
		Summary:     "查询统一网关调用量、词元计量与熔断态势",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *statsReq) (*struct{ Body GatewayUsageStats }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		st, err := svc.GetUsageStats(ctx, input.Hours)
		if err != nil {
			return nil, huma.Error500InternalServerError("聚合网关统计指标失败")
		}
		return &struct{ Body GatewayUsageStats }{Body: st}, nil
	})

	type reqListReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		Limit         int    `query:"limit" default:"50" minimum:"1" maximum:"200" doc:"返回条数上限"`
		Offset        int    `query:"offset" default:"0" minimum:"0" maximum:"100000" doc:"分页偏移量（上限 100000 防深分页扫描）"`
		Model         string `query:"model" doc:"可选模型名称模糊过滤"`
		Protocol      string `query:"protocol" doc:"可选协议精确过滤"`
		StatusGroup   string `query:"status_group" doc:"可选状态分组过滤（2xx/429/4xx/5xx/error）"`
		KeyID         string `query:"key_id" doc:"可选密钥编号精确过滤"`
		Hours         int    `query:"hours" default:"0" minimum:"0" maximum:"2160" doc:"可选时间窗口小时数（0 为不限）"`
	}
	type reqListOut struct {
		Body struct {
			Items        []GatewayRequestLog `json:"items" doc:"网关请求流水列表"`
			Total        int                 `json:"total" doc:"本页返回条数"`
			TotalMatched int                 `json:"total_matched" doc:"符合条件的总流水条数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-gateway-requests",
		Method:      http.MethodGet,
		Path:        "/api/gateway/requests",
		Summary:     "多维筛选分页查询最近网关调用请求流水",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *reqListReq) (*reqListOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, totalMatched, err := svc.ListRequestsFiltered(ctx, GatewayRequestQuery{
			Limit:       input.Limit,
			Offset:      input.Offset,
			Model:       input.Model,
			Protocol:    input.Protocol,
			StatusGroup: input.StatusGroup,
			KeyID:       input.KeyID,
			Hours:       input.Hours,
		})
		if err != nil {
			return nil, huma.Error500InternalServerError("查询网关请求流水失败")
		}
		out := &reqListOut{}
		out.Body.Items = items
		out.Body.Total = len(items)
		out.Body.TotalMatched = totalMatched
		return out, nil
	})

	type reqPruneReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		OlderThanDays int    `query:"older_than_days" default:"30" minimum:"1" maximum:"3650" doc:"清理早于指定天数的历史流水"`
	}
	type reqPruneOut struct {
		Body struct {
			OK            bool   `json:"ok" doc:"操作是否成功"`
			DeletedCount  int    `json:"deleted_count" doc:"本次清理流水条数"`
			OlderThanDays int    `json:"older_than_days" doc:"清理天数阈值"`
			Message       string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-gateway-requests-prune",
		Method:      http.MethodDelete,
		Path:        "/api/gateway/requests/prune",
		Summary:     "按天数清理超期网关请求历史流水",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *reqPruneReq) (*reqPruneOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		deleted, err := svc.PruneRequests(ctx, input.OlderThanDays)
		if err != nil {
			if errors.Is(err, ErrInvalidRequest) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("清理网关请求流水失败")
		}
		out := &reqPruneOut{}
		out.Body.OK = true
		out.Body.DeletedCount = deleted
		out.Body.OlderThanDays = input.OlderThanDays
		out.Body.Message = fmt.Sprintf("已清理 %d 条早于 %d 天的历史网关请求流水", deleted, input.OlderThanDays)
		return out, nil
	})

	type cbResetReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		Body          struct {
			NodeID string `json:"node_id,omitempty" doc:"可选指定节点编号（留空则复位全池熔断器）"`
		}
	}
	type cbResetOut struct {
		Body struct {
			OK                 bool     `json:"ok" doc:"操作是否成功"`
			ClearedCount       int      `json:"cleared_count" doc:"本次复位节点数"`
			OpenCircuitNodeIDs []string `json:"open_circuit_node_ids" doc:"复位后仍处于熔断状态的节点清单"`
			Message            string   `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-gateway-circuit-breakers-reset",
		Method:      http.MethodPost,
		Path:        "/api/gateway/circuit-breakers/reset",
		Summary:     "手动复位单卡或全池节点网关熔断状态",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *cbResetReq) (*cbResetOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		cleared, remaining := svc.ResetCircuitBreakers(input.Body.NodeID)
		out := &cbResetOut{}
		out.Body.OK = true
		out.Body.ClearedCount = cleared
		out.Body.OpenCircuitNodeIDs = remaining
		out.Body.Message = fmt.Sprintf("已复位 %d 个节点的熔断状态", cleared)
		return out, nil
	})

	type metricsReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		Hours         int    `query:"hours" default:"24" minimum:"1" maximum:"720" doc:"统计窗口小时数"`
		Limit         int    `query:"limit" default:"20" minimum:"1" maximum:"100" doc:"返回模型条目上限"`
	}
	type metricsOut struct {
		Body struct {
			Mode        string               `json:"mode" doc:"统计口径运行模式"`
			WindowHours int                  `json:"window_hours" doc:"统计窗口小时数"`
			Items       []GatewayModelMetric `json:"items" doc:"按模型聚合指标列表"`
			Total       int                  `json:"total" doc:"条目数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-gateway-models-metrics",
		Method:      http.MethodGet,
		Path:        "/api/gateway/models/metrics",
		Summary:     "按模型与协议维度聚合调用量、成功率、延迟与词元指标",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *metricsReq) (*metricsOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.GetModelMetrics(ctx, input.Hours, input.Limit)
		if err != nil {
			return nil, huma.Error500InternalServerError("聚合模型调用指标失败")
		}
		out := &metricsOut{}
		out.Body.Mode = string(svc.RuntimeMode(ctx))
		out.Body.WindowHours = input.Hours
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-gateway-status-breakdown",
		Method:      http.MethodGet,
		Path:        "/api/gateway/status-breakdown",
		Summary:     "查询指定时间窗口内网关状态码分布（2xx/429/4xx/5xx）",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *statsReq) (*struct{ Body GatewayStatusBreakdown }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		br, err := svc.GetStatusBreakdown(ctx, input.Hours)
		if err != nil {
			return nil, huma.Error500InternalServerError("统计网关状态码分布失败")
		}
		return &struct{ Body GatewayStatusBreakdown }{Body: br}, nil
	})

	type pingReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		Body          struct {
			Model    string `json:"model,omitempty" doc:"可选指定模型（命中即定向快检单节点，不扫全池）"`
			Protocol string `json:"protocol,omitempty" doc:"可选协议类型"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-gateway-ping",
		Method:      http.MethodPost,
		Path:        "/api/gateway/ping",
		Summary:     "网关定向连通快检（指定模型时不扫描全池）",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *pingReq) (*struct{ Body GatewayPingResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.PingGateway(ctx, input.Body.Model, input.Body.Protocol)
		if err != nil {
			return nil, huma.Error500InternalServerError("执行网关连通探测失败")
		}
		return &struct{ Body GatewayPingResult }{Body: res}, nil
	})

	type pgListReq struct {
		Authorization    string `header:"Authorization" doc:"管理员会话令牌"`
		TaskType         string `query:"task_type" default:"all" doc:"任务类型筛选"`
		Limit            int    `query:"limit" default:"30" minimum:"1" maximum:"200" doc:"返回条数上限"`
		IncludeArtifacts bool   `query:"include_artifacts" default:"false" doc:"是否包含超过 4KB 的完整内联媒体数据"`
	}
	type pgListOut struct {
		Body struct {
			Items []PlaygroundTask `json:"items" doc:"试验场历史任务列表"`
			Total int              `json:"total" doc:"条数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-playground-tasks",
		Method:      http.MethodGet,
		Path:        "/api/gateway/playground/tasks",
		Summary:     "查询多模态试验场历史任务与产物列表",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *pgListReq) (*pgListOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListPlaygroundTasks(ctx, input.TaskType, input.Limit, input.IncludeArtifacts)
		if err != nil {
			return nil, huma.Error500InternalServerError("查询试验场任务历史失败")
		}
		out := &pgListOut{}
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type pgCreateReq struct {
		Authorization string                    `header:"Authorization" doc:"管理员会话令牌"`
		Body          PlaygroundTaskCreateInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-playground-tasks",
		Method:        http.MethodPost,
		Path:          "/api/gateway/playground/tasks",
		DefaultStatus: http.StatusCreated,
		MaxBodyBytes:  16 << 20, // 显式放宽至 16 MiB，避免大图/音频产物归档撞上 Huma 默认 1 MB 413 上限
		Summary:       "归档保存一条试验场测试产物记录",
		Tags:          []string{"统一多协议网关"},
	}, func(ctx context.Context, input *pgCreateReq) (*struct{ Body PlaygroundTask }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		task, err := svc.CreatePlaygroundTask(ctx, input.Body)
		if err != nil {
			if errors.Is(err, ErrInvalidRequest) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("保存试验场任务失败")
		}
		return &struct{ Body PlaygroundTask }{Body: task}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-playground-task",
		Method:      http.MethodDelete,
		Path:        "/api/gateway/playground/tasks/{id}",
		Summary:     "删除指定试验场历史任务记录",
		Tags:        []string{"统一多协议网关"},
	}, func(ctx context.Context, input *keyIDReq) (*okMsgOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeletePlaygroundTask(ctx, input.ID); err != nil {
			if errors.Is(err, ErrPlaygroundNotFound) {
				return nil, huma.Error404NotFound(err.Error())
			}
			return nil, huma.Error500InternalServerError("删除试验场任务失败")
		}
		out := &okMsgOut{}
		out.Body.OK = true
		out.Body.Message = "已删除试验场历史任务记录"
		return out, nil
	})
}
