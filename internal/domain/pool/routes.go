// 本文件向 Huma 注册显卡池全部强类型控制面接口。
package pool

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

// RegisterRoutes 向 Huma 注册显卡池节点列表、自有 SSH 节点管理、停机释放、保活与游离扫描路由。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	type listNodesInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		SourceType    string `query:"source_type" doc:"按来源过滤：colab 或 ssh"`
		Status        string `query:"status" doc:"按状态过滤：running/warm/stopped/orphan/error"`
	}
	type listNodesOutput struct {
		Body struct {
			UnlocatedWinners   []UnlocatedWinner          `json:"unlocated_winners,omitempty" doc:"未完成登记的胜卡端点（兼容旧字段），不计为在用节点"`
			CloudVerifications []AccountVerificationGroup `json:"cloud_verifications,omitempty" doc:"按账号聚合的云端实例全自动核对状态与待处理实例"`
			Items              []NodeOut                  `json:"items" doc:"显卡池节点列表"`
			Total              int                        `json:"total" doc:"符合条件的节点数量"`
			Stats              PoolStats                  `json:"stats" doc:"全局显卡池规模与燃烧率汇总"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-pool-nodes",
		Method:      http.MethodGet,
		Path:        "/api/pool/nodes",
		Summary:     "查询显卡池节点与实时显卡遥测",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *listNodesInput) (*listNodesOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, stats, err := svc.ListNodes(ctx, input.SourceType, input.Status)
		if err != nil {
			return nil, huma.Error500InternalServerError("读取显卡池节点失败")
		}
		out := &listNodesOutput{}
		out.Body.Items = items
		out.Body.Total = len(items)
		out.Body.Stats = stats
		if input.SourceType == "" && input.Status == "" {
			winners, err := svc.unlocatedWinners(ctx, items)
			if err != nil {
				return nil, huma.Error500InternalServerError("读取待核对胜卡失败")
			}
			groups, err := svc.ListCloudVerifications(ctx, items, winners)
			if err != nil {
				return nil, huma.Error500InternalServerError("读取云端自动核对状态失败")
			}
			out.Body.UnlocatedWinners = winners
			out.Body.CloudVerifications = groups
		}
		return out, nil
	})

	type acknowledgeWinnerInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" maxLength:"128" doc:"未定位实例提示编号"`
	}
	type acknowledgeWinnerOutput struct {
		Body struct {
			OK bool `json:"ok"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "acknowledge-unlocated-winner", Method: http.MethodPost,
		Path:    "/api/pool/unlocated-winners/{id}/acknowledge",
		Summary: "确认已核对并关闭未定位实例提示，不执行云端停机", Tags: []string{"显卡池"},
	}, func(ctx context.Context, input *acknowledgeWinnerInput) (*acknowledgeWinnerOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.acknowledgeWinner(ctx, input.ID); err != nil {
			return nil, mapPoolError(err)
		}
		out := &acknowledgeWinnerOutput{}
		out.Body.OK = true
		return out, nil
	})

	type createSSHInput struct {
		Authorization string               `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          CreateSSHNodeRequest `json:"body"`
	}
	type nodeOutput struct {
		Body NodeOut
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-pool-ssh-nodes",
		Method:        http.MethodPost,
		Path:          "/api/pool/ssh-nodes",
		DefaultStatus: http.StatusCreated,
		Summary:       "纳管自有安全外壳显卡节点",
		Tags:          []string{"显卡池"},
	}, func(ctx context.Context, input *createSSHInput) (*nodeOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		node, err := svc.CreateSSHNode(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &nodeOutput{Body: node}, nil
	})

	type updateNodeInput struct {
		Authorization string            `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string            `path:"id" doc:"算力节点编号"`
		Body          UpdateNodeRequest `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-pool-node",
		Method:      http.MethodPatch,
		Path:        "/api/pool/nodes/{id}",
		Summary:     "更新算力节点属性、自有服务器凭据或实时遥测",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *updateNodeInput) (*nodeOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		node, err := svc.UpdateNode(ctx, input.ID, input.Body, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &nodeOutput{Body: node}, nil
	})

	type deleteNodeInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" doc:"算力节点编号"`
		Force         bool   `query:"force" doc:"是否仅强制移除本地节点记录（用于云端已销毁或所属账号已删除/失联而无法复核的云端显卡，不向云端发送停卡请求）"`
	}
	type deleteNodeOutput struct {
		Body struct {
			OK      bool   `json:"ok" doc:"是否删除成功"`
			NodeID  string `json:"node_id" doc:"已删除节点编号"`
			Message string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-pool-node",
		Method:      http.MethodDelete,
		Path:        "/api/pool/nodes/{id}",
		Summary:     "移除自有安全外壳节点、已停机历史节点记录或显式强制移除本地云卡记录",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *deleteNodeInput) (*deleteNodeOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		var err error
		if input.Force {
			err = svc.ForceDeleteNode(ctx, input.ID, "admin")
		} else {
			err = svc.DeleteNode(ctx, input.ID, "admin")
		}
		if err != nil {
			return nil, mapPoolError(err)
		}
		out := &deleteNodeOutput{}
		out.Body.OK = true
		out.Body.NodeID = input.ID
		if input.Force {
			out.Body.Message = "已强制移除本地算力节点记录（未向云端发送停卡请求，如云端实例尚未确认停机可能仍在计费，请核对官方会话或待核对提示）"
		} else {
			out.Body.Message = "已安全移除算力节点记录"
		}
		return out, nil
	})

	type clearStoppedNodesInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          ClearStoppedNodesRequest
	}
	type clearStoppedNodesOutput struct {
		Body ClearStoppedNodesResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-clear-stopped-nodes",
		Method:      http.MethodPost,
		Path:        "/api/pool/nodes/clear-stopped",
		Summary:     "批量清除已确认停止的云端显卡记录",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *clearStoppedNodesInput) (*clearStoppedNodesOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		result, err := svc.ClearStoppedNodes(ctx, input.Body.NodeIDs, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &clearStoppedNodesOutput{Body: result}, nil
	})

	type reconcileNodeInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" doc:"算力节点编号"`
	}
	type reconcileOutput struct {
		Body ReconcileNodeResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-node-reconcile",
		Method:      http.MethodPost,
		Path:        "/api/pool/nodes/{id}/reconcile",
		Summary:     "核对单张云卡，仅清理已确认消失的本地记录，不发起停机",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *reconcileNodeInput) (*reconcileOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		result, err := svc.ReconcileNode(ctx, input.ID, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &reconcileOutput{Body: result}, nil
	})

	type stopNodeInput struct {
		Authorization string          `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string          `path:"id" doc:"算力节点编号"`
		Body          StopNodeRequest `json:"body"`
	}
	type stopNodeOutput struct {
		Body StopNodeResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-node-stop",
		Method:      http.MethodPost,
		Path:        "/api/pool/nodes/{id}/stop",
		Summary:     "停止释放节点并执行防双重记账结算与停费二次复核",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *stopNodeInput) (*stopNodeOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.StopNode(ctx, input.ID, input.Body, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &stopNodeOutput{Body: res}, nil
	})

	type startNodeInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" doc:"自有安全外壳节点编号"`
	}
	type startNodeOutput struct {
		Body NodeOut
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-node-start",
		Method:      http.MethodPost,
		Path:        "/api/pool/nodes/{id}/start",
		Summary:     "重新启用已停用的自有安全外壳显卡节点（实机模式先做短超时探活）",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *startNodeInput) (*startNodeOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.StartNode(ctx, input.ID, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &startNodeOutput{Body: res}, nil
	})

	type keepAliveInput struct {
		Authorization string                 `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string                 `path:"id" doc:"算力节点编号"`
		Body          KeepAliveToggleRequest `json:"body"`
	}
	type keepAliveOutput struct {
		Body KeepAliveToggleResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-node-keep-alive",
		Method:      http.MethodPost,
		Path:        "/api/pool/nodes/{id}/keep-alive",
		Summary:     "切换节点自动保活开关与心跳周期",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *keepAliveInput) (*keepAliveOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ToggleKeepAlive(ctx, input.ID, input.Body, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &keepAliveOutput{Body: res}, nil
	})

	type heartbeatInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		NodeID        string `path:"node_id" doc:"算力节点编号"`
	}
	type heartbeatOutput struct {
		Body HeartbeatResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-node-heartbeat",
		Method:      http.MethodPost,
		Path:        "/api/pool/nodes/{node_id}/heartbeat",
		Summary:     "立即执行单次真实保活心跳并刷新代理令牌与显卡遥测",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *heartbeatInput) (*heartbeatOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.HeartbeatNode(ctx, input.NodeID, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &heartbeatOutput{Body: res}, nil
	})

	type scanOrphansInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	}
	type scanOrphansOutput struct {
		Body OrphanScanResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-scan-orphans",
		Method:      http.MethodPost,
		Path:        "/api/pool/scan-orphans",
		Summary:     "跨活跃账号扫描云端游离计费实例",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *scanOrphansInput) (*scanOrphansOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ScanOrphans(ctx, "admin")
		if err != nil {
			return nil, huma.Error500InternalServerError("游离卡扫描执行失败")
		}
		return &scanOrphansOutput{Body: res}, nil
	})

	type recheckVerificationInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		AccountID     string `path:"account_id" maxLength:"128" doc:"目标谷歌账号编号"`
	}
	type recheckVerificationOutput struct {
		Body AccountVerificationGroup
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-cloud-verification-recheck",
		Method:      http.MethodPost,
		Path:        "/api/pool/cloud-verifications/{account_id}/recheck",
		Summary:     "立即打破退避并执行指定账号一次去重云端自动核对",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *recheckVerificationInput) (*recheckVerificationOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		group, err := svc.RecheckAccountVerification(ctx, input.AccountID)
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &recheckVerificationOutput{Body: group}, nil
	})

	type stopDiscoveredInput struct {
		Authorization string                         `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		AccountID     string                         `path:"account_id" maxLength:"128" doc:"目标谷歌账号编号"`
		Body          CloudVerifyStopInstanceRequest `json:"body"`
	}
	type stopDiscoveredOutput struct {
		Body CloudVerifyStopInstanceResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-cloud-verification-stop-instance",
		Method:      http.MethodPost,
		Path:        "/api/pool/cloud-verifications/{account_id}/stop-instance",
		Summary:     "对自动核对发现的云端未入池计费实例执行一键双查停机止费",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *stopDiscoveredInput) (*stopDiscoveredOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.StopDiscoveredCloudInstance(ctx, input.AccountID, input.Body, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &stopDiscoveredOutput{Body: res}, nil
	})

	type adoptDiscoveredInput struct {
		Authorization string                          `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		AccountID     string                          `path:"account_id" maxLength:"128" doc:"目标谷歌账号编号"`
		Body          CloudVerifyAdoptInstanceRequest `json:"body"`
	}
	type adoptDiscoveredOutput struct {
		Body CloudVerifyAdoptInstanceResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-pool-cloud-verification-adopt-instance",
		Method:      http.MethodPost,
		Path:        "/api/pool/cloud-verifications/{account_id}/adopt-instance",
		Summary:     "将自动核对发现的云端运行中实例一键纳管进显卡池",
		Tags:        []string{"显卡池"},
	}, func(ctx context.Context, input *adoptDiscoveredInput) (*adoptDiscoveredOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.AdoptDiscoveredCloudInstance(ctx, input.AccountID, input.Body, "admin")
		if err != nil {
			return nil, mapPoolError(err)
		}
		return &adoptDiscoveredOutput{Body: res}, nil
	})
}

func mapPoolError(err error) error {
	switch {
	case errors.Is(err, ErrNodeNotFound):
		return huma.Error404NotFound(err.Error())
	case errors.Is(err, ErrInvalidInput):
		return huma.Error400BadRequest(err.Error())
	case errors.Is(err, ErrNodeStateConflict):
		return huma.Error409Conflict(err.Error())
	case errors.Is(err, ErrStopNotVerified):
		return huma.Error502BadGateway(err.Error())
	default:
		return huma.Error500InternalServerError(core.HumanizeInternalError("显卡池操作失败，请稍后重试", err))
	}
}
