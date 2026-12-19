// 包 proxies 注册多国家节点订阅代理池全部 12 条强类型 OpenAPI 3.1 管理员治理路由。
package proxies

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

type authOnlyInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
}

type overviewOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         OverviewOut
}

type subscriptionsListOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Total int               `json:"total" doc:"订阅源总数"`
		Items []SubscriptionOut `json:"items" doc:"订阅源列表"`
	}
}

type createSubscriptionHTTPInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	Body          CreateSubscriptionInput
}

type createSubscriptionHTTPOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         CreateSubscriptionResult
}

type subIDInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	ID            string `path:"id" minLength:"1" maxLength:"64" doc:"订阅源唯一标识"`
}

type updateSubscriptionContentHTTPInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	ID            string `path:"id" minLength:"1" maxLength:"64" doc:"粘贴型订阅源唯一标识"`
	Body          struct {
		Content    string `json:"content,omitempty" doc:"覆盖后的订阅正文（兼容 Clash YAML、Base64、分享链接、sing-box/Xray JSON）"`
		RawContent string `json:"raw_content,omitempty" doc:"content 兼容别名字段"`
	}
}

type subscriptionSingleOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         SubscriptionOut
}

type simpleDeleteOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		OK      bool   `json:"ok" doc:"删除操作是否成功"`
		Message string `json:"message" doc:"中文操作回执"`
	}
}

type listNodesHTTPInput struct {
	Authorization  string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	SubscriptionID string `query:"subscription_id" doc:"按所属订阅源标识筛选"`
	RegionCode     string `query:"region_code" doc:"按国家或地区代码筛选（如 US/JP/SG）"`
	Protocol       string `query:"protocol" doc:"按代理协议筛选（如 vless/hysteria2/trojan）"`
	EnabledOnly    bool   `query:"enabled_only" doc:"是否仅返回已启用节点"`
	HealthyOnly    bool   `query:"healthy_only" doc:"是否仅返回最近测活通过节点"`
}

type listNodesHTTPOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         struct {
		Total int       `json:"total" doc:"符合条件的节点总数"`
		Items []NodeOut `json:"items" doc:"代理节点列表"`
	}
}

type testNodesHTTPInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	Body          TestNodesInput
}

type testNodesHTTPOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         TestNodesResult
}

type failedNodeBatchHTTPInput struct {
	Authorization string `header:"Authorization"`
	Body          FailedNodeBatchInput
}

type failedNodeBatchHTTPOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         FailedNodeBatchResult
}

type updateNodeHTTPInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	ID            string `path:"id" minLength:"1" maxLength:"64" doc:"代理节点唯一标识"`
	Body          UpdateNodeInput
}

type nodeSingleOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         NodeOut
}

type deleteNodeHTTPInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	ID            string `path:"id" minLength:"1" maxLength:"64" doc:"代理节点唯一标识"`
}

// RegisterRoutes 向 Huma 注册多国家代理池 12 条管理员鉴权路由。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	tags := []string{"多国家节点订阅代理池"}

	huma.Register(api, huma.Operation{
		OperationID: "get-proxies-overview",
		Method:      http.MethodGet,
		Path:        "/api/proxies/overview",
		Summary:     "获取多国家代理池与原生内核全景概览",
		Tags:        tags,
	}, func(ctx context.Context, input *authOnlyInput) (*overviewOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		ov, err := svc.Overview(ctx)
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &overviewOutput{Body: *ov}
		out.CacheControl = "no-store"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-proxies-subscriptions",
		Method:      http.MethodGet,
		Path:        "/api/proxies/subscriptions",
		Summary:     "查询已托管的代理订阅源列表",
		Tags:        tags,
	}, func(ctx context.Context, input *authOnlyInput) (*subscriptionsListOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListSubscriptions(ctx)
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &subscriptionsListOutput{}
		out.CacheControl = "no-store"
		out.Body.Total = len(items)
		out.Body.Items = items
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID:   "post-proxies-subscriptions",
		Method:        http.MethodPost,
		Path:          "/api/proxies/subscriptions",
		DefaultStatus: http.StatusCreated,
		MaxBodyBytes:  5 << 20, // 兼容最大 4 MiB 粘贴正文及 JSON 包装
		Summary:       "导入远程订阅链接或粘贴节点正文",
		Tags:          tags,
	}, func(ctx context.Context, input *createSubscriptionHTTPInput) (*createSubscriptionHTTPOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.CreateSubscription(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &createSubscriptionHTTPOutput{Body: *res}
		out.CacheControl = "no-store"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID:  "put-proxies-subscription-content",
		Method:       http.MethodPut,
		Path:         "/api/proxies/subscriptions/{id}/content",
		MaxBodyBytes: 5 << 20, // 兼容最大 4 MiB 粘贴正文及 JSON 包装
		Summary:      "原位覆盖粘贴型订阅正文（保留节点 ID 与手工停用态）",
		Tags:         tags,
	}, func(ctx context.Context, input *updateSubscriptionContentHTTPInput) (*subscriptionSingleOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		content := input.Body.Content
		if strings.TrimSpace(content) == "" {
			content = input.Body.RawContent
		}
		sub, err := svc.UpdateSubscriptionContent(ctx, input.ID, content, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &subscriptionSingleOutput{Body: *sub}
		out.CacheControl = "no-store"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "post-proxies-subscription-sync",
		Method:      http.MethodPost,
		Path:        "/api/proxies/subscriptions/{id}/sync",
		Summary:     "重新安全拉取并刷新指定远程订阅源节点",
		Tags:        tags,
	}, func(ctx context.Context, input *subIDInput) (*subscriptionSingleOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		sub, err := svc.SyncSubscription(ctx, input.ID, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &subscriptionSingleOutput{Body: *sub}
		out.CacheControl = "no-store"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-proxies-subscription",
		Method:      http.MethodDelete,
		Path:        "/api/proxies/subscriptions/{id}",
		Summary:     "删除指定代理订阅源及其旗下全部节点",
		Tags:        tags,
	}, func(ctx context.Context, input *subIDInput) (*simpleDeleteOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeleteSubscription(ctx, input.ID, "admin"); err != nil {
			return nil, mapServiceError(err)
		}
		out := &simpleDeleteOutput{}
		out.CacheControl = "no-store"
		out.Body.OK = true
		out.Body.Message = "已安全删除代理订阅源及其旗下全部节点"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-proxies-nodes",
		Method:      http.MethodGet,
		Path:        "/api/proxies/nodes",
		Summary:     "按条件筛选查询代理节点列表",
		Tags:        tags,
	}, func(ctx context.Context, input *listNodesHTTPInput) (*listNodesHTTPOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListNodes(ctx, NodeFilter{
			SubscriptionID: input.SubscriptionID,
			RegionCode:     input.RegionCode,
			Protocol:       input.Protocol,
			EnabledOnly:    input.EnabledOnly,
			HealthyOnly:    input.HealthyOnly,
		})
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &listNodesHTTPOutput{}
		out.CacheControl = "no-store"
		out.Body.Total = len(items)
		out.Body.Items = items
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "post-proxies-nodes-test",
		Method:      http.MethodPost,
		Path:        "/api/proxies/nodes/test",
		Summary:     "并发批量测活代理节点延迟与可用性",
		Tags:        tags,
	}, func(ctx context.Context, input *testNodesHTTPInput) (*testNodesHTTPOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.TestNodes(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &testNodesHTTPOutput{Body: *res}
		out.CacheControl = "no-store"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "post-proxies-nodes-failed",
		Method:      http.MethodPost,
		Path:        "/api/proxies/nodes/failed",
		Summary:     "批量停用或删除仍然测活失败的指定节点",
		Tags:        tags,
	}, func(ctx context.Context, input *failedNodeBatchHTTPInput) (*failedNodeBatchHTTPOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ApplyFailedNodeBatch(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &failedNodeBatchHTTPOutput{CacheControl: "no-store", Body: res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "patch-proxies-node",
		Method:      http.MethodPatch,
		Path:        "/api/proxies/nodes/{id}",
		Summary:     "启用、停用或重命名单个代理节点",
		Tags:        tags,
	}, func(ctx context.Context, input *updateNodeHTTPInput) (*nodeSingleOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		node, err := svc.UpdateNode(ctx, input.ID, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		out := &nodeSingleOutput{Body: *node}
		out.CacheControl = "no-store"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-proxies-node",
		Method:      http.MethodDelete,
		Path:        "/api/proxies/nodes/{id}",
		Summary:     "删除单个代理节点",
		Tags:        tags,
	}, func(ctx context.Context, input *deleteNodeHTTPInput) (*simpleDeleteOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeleteNode(ctx, input.ID, "admin"); err != nil {
			return nil, mapServiceError(err)
		}
		out := &simpleDeleteOutput{}
		out.CacheControl = "no-store"
		out.Body.OK = true
		out.Body.Message = "已安全删除指定代理节点"
		return out, nil
	})

	type toggleRegionInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		RegionCode    string `path:"region_code" minLength:"1" maxLength:"16" doc:"国家或地区代码（如 US/JP/SG）"`
		Body          struct {
			Enabled bool `json:"enabled" doc:"是否批量启用该地区全部节点"`
		}
	}
	type toggleRegionOutput struct {
		CacheControl string `header:"Cache-Control"`
		Body         struct {
			OK           bool   `json:"ok" doc:"操作是否成功"`
			RegionCode   string `json:"region_code" doc:"目标国家或地区代码"`
			Enabled      bool   `json:"enabled" doc:"切换后的启用状态"`
			UpdatedCount int64  `json:"updated_count" doc:"受影响的代理节点数量"`
			Message      string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-proxies-region-toggle",
		Method:      http.MethodPost,
		Path:        "/api/proxies/regions/{region_code}/toggle",
		Summary:     "按国家或地区一键批量启用或停用代理节点",
		Tags:        tags,
	}, func(ctx context.Context, input *toggleRegionInput) (*toggleRegionOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		code := strings.ToUpper(strings.TrimSpace(input.RegionCode))
		n, err := svc.ToggleRegionNodes(ctx, code, input.Body.Enabled, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		verb := "停用"
		if input.Body.Enabled {
			verb = "启用"
		}
		out := &toggleRegionOutput{}
		out.CacheControl = "no-store"
		out.Body.OK = true
		out.Body.RegionCode = code
		out.Body.Enabled = input.Body.Enabled
		out.Body.UpdatedCount = n
		out.Body.Message = fmt.Sprintf("已批量%s地区 %s 下 %d 个代理节点", verb, code, n)
		return out, nil
	})
}

func mapServiceError(err error) error {
	switch {
	case errors.Is(err, ErrNotFound):
		return huma.Error404NotFound(err.Error())
	case errors.Is(err, ErrConflict), errors.Is(err, errSyncSuperseded):
		return huma.Error409Conflict(err.Error())
	case errors.Is(err, ErrInvalidInput), errors.Is(err, ErrLimitExceeded):
		return huma.Error400BadRequest(err.Error())
	default:
		return huma.Error500InternalServerError("代理池服务处理失败，请稍后重试")
	}
}
