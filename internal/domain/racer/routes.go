// 本文件向 Huma 注册并发抢卡控制与策略预设库强类型接口。
package racer

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

// RegisterRoutes 向 Huma 注册抢卡任务列表、启动、停止与策略预设库 CRUD 路由。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	registerTaskLogs(api, svc, authSvc)
	type listTasksInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Limit         int    `query:"limit" default:"50" minimum:"1" maximum:"200" doc:"返回历史条数上限"`
	}
	type listTasksOutput struct {
		Body struct {
			Items        []RacerTaskOut `json:"items" doc:"并发抢卡任务列表"`
			Total        int            `json:"total" doc:"当前运行模式全库累计抢卡任务总数（不受 limit 截断）"`
			WonCount     int            `json:"won_count" doc:"当前运行模式全库累计抢卡胜出次数（不受 limit 截断）"`
			RunningCount int            `json:"running_count" doc:"当前运行模式正在执行或排队中的抢卡任务数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-racer-tasks",
		Method:      http.MethodGet,
		Path:        "/api/racer/tasks",
		Summary:     "查询并发抢卡任务列表与状态",
		Tags:        []string{"并发抢卡"},
	}, func(ctx context.Context, input *listTasksInput) (*listTasksOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, counts, err := svc.taskPage(ctx, input.Limit)
		if err != nil {
			return nil, huma.Error500InternalServerError(core.HumanizeInternalError("读取抢卡任务列表失败", err))
		}
		out := &listTasksOutput{}
		out.Body.Items = items
		out.Body.Total = counts.Total
		out.Body.WonCount = counts.WonCount
		out.Body.RunningCount = counts.RunningCount
		return out, nil
	})

	type startInput struct {
		Authorization string            `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          StartRacerRequest `json:"body"`
	}
	type taskOutput struct {
		Body RacerTaskOut
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-racer-start",
		Method:        http.MethodPost,
		Path:          "/api/racer/start",
		DefaultStatus: http.StatusCreated,
		Summary:       "启动多账号多区域并发抢卡任务",
		Tags:          []string{"并发抢卡"},
	}, func(ctx context.Context, input *startInput) (*taskOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if input.Body.ExecuteSync && input.Body.MaxAttempts == 0 && !input.Body.ZeroCUT4 {
			return nil, huma.Error400BadRequest("同步抢卡必须指定最大轮数，持续抢卡请使用后台模式")
		}
		task, err := svc.StartTask(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapRacerError(err)
		}
		return &taskOutput{Body: task}, nil
	})

	type stopInput struct {
		Authorization string           `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          StopRacerRequest `json:"body"`
	}
	type stopOutput struct {
		Body StopRacerResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-racer-stop",
		Method:      http.MethodPost,
		Path:        "/api/racer/stop",
		Summary:     "立即停止指定或全部运行中抢卡任务",
		Tags:        []string{"并发抢卡"},
	}, func(ctx context.Context, input *stopInput) (*stopOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.StopTask(ctx, input.Body.TaskID, "admin")
		if err != nil {
			return nil, mapRacerError(err)
		}
		return &stopOutput{Body: res}, nil
	})

	type clearHistoryInput struct {
		Authorization string                   `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          ClearRacerHistoryRequest `json:"body"`
	}
	type clearHistoryOutput struct {
		Body ClearRacerHistoryResult
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-racer-clear-history",
		Method:      http.MethodPost,
		Path:        "/api/racer/history/clear",
		Summary:     "一键清空抢卡实时事件流与已结束历史竞速任务",
		Tags:        []string{"并发抢卡"},
	}, func(ctx context.Context, input *clearHistoryInput) (*clearHistoryOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ClearHistory(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapRacerError(err)
		}
		return &clearHistoryOutput{Body: res}, nil
	})

	type taskIDInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"抢卡任务编号"`
	}
	type abandonOutput struct {
		Body struct {
			OK      bool   `json:"ok" doc:"是否已结束补登记"`
			ID      string `json:"id" doc:"任务编号"`
			Message string `json:"message" doc:"处理结果"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-racer-abandon-winner", Method: http.MethodPost,
		Path: "/api/racer/tasks/{id}/abandon-winner", Summary: "放弃已停止任务的胜卡补登记，不执行云端停机", Tags: []string{"并发抢卡"},
	}, func(ctx context.Context, input *taskIDInput) (*abandonOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.endPendingWinner(ctx, input.ID, nil, "管理员已放弃补登记"); err != nil {
			return nil, mapRacerError(err)
		}
		out := &abandonOutput{}
		out.Body.OK = true
		out.Body.ID = input.ID
		out.Body.Message = "已放弃待登记，未停止云端实例。请到 Colab 管理会话核对计费。"
		return out, nil
	})

	type deleteTaskOutput struct {
		Body struct {
			OK      bool   `json:"ok" doc:"是否删除成功"`
			ID      string `json:"id" doc:"已删除任务编号"`
			Message string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-racer-task",
		Method:      http.MethodDelete,
		Path:        "/api/racer/tasks/{id}",
		Summary:     "删除单条已结束的抢卡历史任务",
		Tags:        []string{"并发抢卡"},
	}, func(ctx context.Context, input *taskIDInput) (*deleteTaskOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeleteTask(ctx, input.ID, "admin"); err != nil {
			return nil, mapRacerError(err)
		}
		out := &deleteTaskOutput{}
		out.Body.OK = true
		out.Body.ID = input.ID
		out.Body.Message = "已删除该条抢卡历史记录"
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID:   "post-racer-task-retry",
		Method:        http.MethodPost,
		Path:          "/api/racer/tasks/{id}/retry",
		DefaultStatus: http.StatusCreated,
		Summary:       "按原配置一键重新发起指定抢卡任务",
		Tags:          []string{"并发抢卡"},
	}, func(ctx context.Context, input *taskIDInput) (*taskOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		task, err := svc.RetryTask(ctx, input.ID, "admin")
		if err != nil {
			return nil, mapRacerError(err)
		}
		return &taskOutput{Body: task}, nil
	})

	type authHeaderInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	}
	type listPresetsOutput struct {
		Body struct {
			Items []PresetOut `json:"items" doc:"已保存抢卡策略预设列表"`
			Total int         `json:"total" doc:"预设总数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-racer-presets",
		Method:      http.MethodGet,
		Path:        "/api/racer/presets",
		Summary:     "列出抢卡策略方案预设库",
		Tags:        []string{"并发抢卡"},
	}, func(ctx context.Context, input *authHeaderInput) (*listPresetsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListPresets(ctx)
		if err != nil {
			return nil, huma.Error500InternalServerError("读取抢卡策略预设失败")
		}
		out := &listPresetsOutput{}
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type createPresetInput struct {
		Authorization string              `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		Body          CreatePresetRequest `json:"body"`
	}
	type presetOutput struct {
		Body PresetOut
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-racer-presets",
		Method:        http.MethodPost,
		Path:          "/api/racer/presets",
		DefaultStatus: http.StatusCreated,
		Summary:       "保存抢卡策略方案预设",
		Tags:          []string{"并发抢卡"},
	}, func(ctx context.Context, input *createPresetInput) (*presetOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		preset, err := svc.CreatePreset(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapRacerError(err)
		}
		return &presetOutput{Body: preset}, nil
	})

	type deletePresetInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" doc:"策略预设编号"`
	}
	type deletePresetOutput struct {
		Body struct {
			OK      bool   `json:"ok" doc:"是否删除成功"`
			ID      string `json:"id" doc:"已删除预设编号"`
			Message string `json:"message" doc:"中文回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-racer-preset",
		Method:      http.MethodDelete,
		Path:        "/api/racer/presets/{id}",
		Summary:     "删除指定抢卡策略方案预设",
		Tags:        []string{"并发抢卡"},
	}, func(ctx context.Context, input *deletePresetInput) (*deletePresetOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeletePreset(ctx, input.ID, "admin"); err != nil {
			return nil, mapRacerError(err)
		}
		out := &deletePresetOutput{}
		out.Body.OK = true
		out.Body.ID = input.ID
		out.Body.Message = "已删除抢卡策略方案预设"
		return out, nil
	})
}

func mapRacerError(err error) error {
	switch {
	case errors.Is(err, ErrTaskNotFound), errors.Is(err, ErrPresetNotFound):
		return huma.Error404NotFound(err.Error())
	case errors.Is(err, ErrPresetConflict), errors.Is(err, ErrTaskConflict):
		return huma.Error409Conflict(err.Error())
	case errors.Is(err, ErrPresetLimit), errors.Is(err, ErrInvalidRacerInput):
		return huma.Error400BadRequest(err.Error())
	default:
		return huma.Error500InternalServerError(core.HumanizeInternalError("抢卡任务处理失败，请稍后重试", err))
	}
}
