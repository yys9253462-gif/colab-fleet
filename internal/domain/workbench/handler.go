// 包 workbench 的控制面 Huma 强类型 OpenAPI 3.1 路由注册实现。
package workbench

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

type largePutHeldCtxKey struct{}

// RegisterRoutes 注册远程节点执行、历史记录、内置模板、远程文件管理与命令书签库全部 Huma 控制面接口。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	type authOnlyReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
	}
	type templatesOut struct {
		Body struct {
			Items []OpsTemplate `json:"items" doc:"内置高频排障运维脚本模板列表"`
			Total int           `json:"total" doc:"模板总数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-workbench-templates",
		Method:      http.MethodGet,
		Path:        "/api/workbench/templates",
		Summary:     "获取内置一键排障与显卡体检运维脚本模板",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *authOnlyReq) (*templatesOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items := svc.ListTemplates()
		out := &templatesOut{}
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type snippetListReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		Category      string `query:"category" default:"all" doc:"按分类筛选（all/general/gpu/model/network/cleanup）"`
	}
	type snippetListOut struct {
		Body struct {
			Items []Snippet `json:"items" doc:"常用命令书签列表"`
			Total int       `json:"total" doc:"书签总数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-workbench-snippets",
		Method:      http.MethodGet,
		Path:        "/api/workbench/snippets",
		Summary:     "查询远程工作台自定义常用命令书签列表",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *snippetListReq) (*snippetListOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListSnippets(ctx, input.Category)
		if err != nil {
			if errors.Is(err, ErrInvalidInput) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("查询命令书签列表失败")
		}
		out := &snippetListOut{}
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type snippetCreateReq struct {
		Authorization string             `header:"Authorization" doc:"管理员会话令牌"`
		Body          SnippetCreateInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-workbench-snippets",
		Method:        http.MethodPost,
		Path:          "/api/workbench/snippets",
		DefaultStatus: http.StatusCreated,
		Summary:       "保存新的远程工作台常用命令书签",
		Tags:          []string{"远程节点工作台"},
	}, func(ctx context.Context, input *snippetCreateReq) (*struct{ Body Snippet }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		item, err := svc.CreateSnippet(ctx, input.Body)
		if err != nil {
			if errors.Is(err, ErrInvalidInput) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			if errors.Is(err, ErrSnippetLimitReached) {
				return nil, huma.Error409Conflict(err.Error())
			}
			return nil, huma.Error500InternalServerError("创建命令书签失败")
		}
		return &struct{ Body Snippet }{Body: item}, nil
	})

	type snippetPatchReq struct {
		Authorization string            `header:"Authorization" doc:"管理员会话令牌"`
		ID            string            `path:"id" doc:"书签编号"`
		Body          SnippetPatchInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-workbench-snippet",
		Method:      http.MethodPatch,
		Path:        "/api/workbench/snippets/{id}",
		Summary:     "在线局部编辑常用命令书签",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *snippetPatchReq) (*struct{ Body Snippet }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		item, err := svc.UpdateSnippet(ctx, input.ID, input.Body)
		if errors.Is(err, ErrSnippetConflict) {
			return nil, huma.Error409Conflict(err.Error())
		}
		if err != nil {
			if errors.Is(err, ErrSnippetNotFound) {
				return nil, huma.Error404NotFound(err.Error())
			}
			if errors.Is(err, ErrInvalidInput) {
				return nil, huma.Error400BadRequest(err.Error())
			}
			return nil, huma.Error500InternalServerError("更新命令书签失败")
		}
		return &struct{ Body Snippet }{Body: item}, nil
	})

	type snippetDeleteReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		ID            string `path:"id" doc:"书签编号"`
	}
	type okOut struct {
		Body struct {
			OK      bool   `json:"ok" doc:"操作是否成功"`
			Message string `json:"message" doc:"中文操作回执"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-workbench-snippet",
		Method:      http.MethodDelete,
		Path:        "/api/workbench/snippets/{id}",
		Summary:     "删除指定常用命令书签",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *snippetDeleteReq) (*okOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if err := svc.DeleteSnippet(ctx, input.ID); err != nil {
			if errors.Is(err, ErrSnippetNotFound) {
				return nil, huma.Error404NotFound(err.Error())
			}
			return nil, huma.Error500InternalServerError("删除命令书签失败")
		}
		out := &okOut{}
		out.Body.OK = true
		out.Body.Message = "已删除常用命令书签"
		return out, nil
	})

	type execReqInput struct {
		Authorization string      `header:"Authorization" doc:"管理员会话令牌"`
		NodeID        string      `path:"node_id" doc:"目标节点编号"`
		Body          ExecRequest `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-workbench-exec",
		Method:      http.MethodPost,
		Path:        "/api/workbench/{node_id}/exec",
		Summary:     "在指定算力节点执行命令或脚本并落盘历史记录",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *execReqInput) (*struct{ Body ExecutionRecord }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		rec, err := svc.ExecCode(ctx, input.NodeID, input.Body)
		if err != nil {
			switch {
			case errors.Is(err, ErrNodeNotFound):
				return nil, huma.Error404NotFound(err.Error())
			case errors.Is(err, ErrNodeStopped), errors.Is(err, ErrSimulationNode):
				return nil, huma.Error409Conflict(err.Error())
			case errors.Is(err, ErrInvalidInput):
				return nil, huma.Error400BadRequest(err.Error())
			case errors.Is(err, ErrNodeExecBusy):
				return nil, huma.NewError(http.StatusTooManyRequests, err.Error())
			case errors.Is(err, ErrExecutorUnavailable), errors.Is(err, ErrRemoteUnavailable):
				return nil, huma.Error503ServiceUnavailable(err.Error())
			default:
				return nil, huma.Error500InternalServerError("执行远程命令失败")
			}
		}
		return &struct{ Body ExecutionRecord }{Body: rec}, nil
	})

	type historyReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		NodeID        string `path:"node_id" doc:"目标节点编号"`
		Limit         int    `query:"limit" default:"30" minimum:"1" maximum:"200" doc:"返回条数上限"`
	}
	type historyOut struct {
		Body struct {
			Items []ExecutionRecord `json:"items" doc:"历史执行记录列表"`
			Total int               `json:"total" doc:"记录条数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-workbench-exec-history",
		Method:      http.MethodGet,
		Path:        "/api/workbench/{node_id}/exec/history",
		Summary:     "查询指定节点的历史命令与代码执行记录",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *historyReq) (*historyOut, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		items, err := svc.ListExecHistory(ctx, input.NodeID, input.Limit)
		if err != nil {
			if errors.Is(err, ErrNodeNotFound) {
				return nil, huma.Error404NotFound(err.Error())
			}
			return nil, huma.Error500InternalServerError("查询执行历史失败")
		}
		out := &historyOut{}
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type fileListReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		NodeID        string `path:"node_id" doc:"目标节点编号"`
		Path          string `query:"path" doc:"相对工作区目录路径（留空为根目录）"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-workbench-files",
		Method:      http.MethodGet,
		Path:        "/api/workbench/{node_id}/files",
		Summary:     "列出目标节点远端工作区内的文件与子目录",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *fileListReq) (*struct{ Body RemoteFileListResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ListFiles(ctx, input.NodeID, input.Path)
		if err != nil {
			return nil, mapWorkbenchError(err, "读取远端文件列表失败")
		}
		return &struct{ Body RemoteFileListResult }{Body: res}, nil
	})

	type fileContentGetReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		NodeID        string `path:"node_id" doc:"目标节点编号"`
		Path          string `query:"path" minLength:"1" doc:"文件相对路径"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-workbench-file-content",
		Method:      http.MethodGet,
		Path:        "/api/workbench/{node_id}/files/content",
		Summary:     "读取目标节点远端文本文件内容",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *fileContentGetReq) (*struct{ Body RemoteFileContentResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ReadFileContent(ctx, input.NodeID, input.Path)
		if err != nil {
			return nil, mapWorkbenchError(err, "读取远端文件内容失败")
		}
		return &struct{ Body RemoteFileContentResult }{Body: res}, nil
	})

	type fileContentPutReq struct {
		Authorization string               `header:"Authorization" doc:"管理员会话令牌"`
		NodeID        string               `path:"node_id" doc:"目标节点编号"`
		Body          RemoteFileWriteInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID:  "put-workbench-file-content",
		Method:       http.MethodPut,
		Path:         "/api/workbench/{node_id}/files/content",
		Summary:      "在线编辑或新建目标节点远端文本文件",
		Tags:         []string{"远程节点工作台"},
		MaxBodyBytes: 32 * 1024 * 1024, // 放宽至 32 MB 以覆盖 10 MB 文本在 JSON 大量换行/引号/反斜杠转义后的请求体预算
		Middlewares: huma.Middlewares{
			func(ctx huma.Context, next func(huma.Context)) {
				// S64-A28-01：必须在 Huma 读取并解码最大 32 MiB 请求体之前完成管理员鉴权与大包并发闸门校验，
				// 彻底阻断未认证大包内存放大与未鉴权返回 400 畸形 JSON 错码。
				if _, err := auth.MustAuth(ctx.Context(), authSvc, ctx.Header("Authorization")); err != nil {
					status := http.StatusUnauthorized
					detail := "会话无效或已过期，请重新登录"
					var statusErr huma.StatusError
					if errors.As(err, &statusErr) {
						status = statusErr.GetStatus()
						if msg := statusErr.Error(); msg != "" {
							detail = msg
						}
					}
					_ = huma.WriteErr(api, ctx, status, detail)
					return
				}
				clStr := strings.TrimSpace(ctx.Header("Content-Length"))
				needSlot := clStr == ""
				if clStr != "" {
					if cl, parseErr := strconv.ParseInt(clStr, 10, 64); parseErr != nil || cl > 1<<20 {
						needSlot = true
					}
				}
				if needSlot {
					ok, release := svc.acquireLargePutSlot()
					if !ok {
						ctx.SetHeader("Retry-After", "5")
						_ = huma.WriteErr(api, ctx, http.StatusTooManyRequests, "当前大体积文件写入并发已达上限，请稍后重试")
						return
					}
					defer release()
					ctx = huma.WithValue(ctx, largePutHeldCtxKey{}, true)
				}
				next(ctx)
			},
		},
	}, func(ctx context.Context, input *fileContentPutReq) (*struct{ Body RemoteFileMutationResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		if held, _ := ctx.Value(largePutHeldCtxKey{}).(bool); !held && len(input.Body.Content) > 1<<20 {
			ok, release := svc.acquireLargePutSlot()
			if !ok {
				return nil, huma.ErrorWithHeaders(
					huma.NewError(http.StatusTooManyRequests, "当前大体积文件写入并发已达上限，请稍后重试"),
					http.Header{"Retry-After": []string{"5"}},
				)
			}
			defer release()
		}
		res, err := svc.WriteFileContent(ctx, input.NodeID, input.Body)
		if err != nil {
			return nil, mapWorkbenchError(err, "写入远端文件失败")
		}
		return &struct{ Body RemoteFileMutationResult }{Body: res}, nil
	})

	type fileMkdirReq struct {
		Authorization string               `header:"Authorization" doc:"管理员会话令牌"`
		NodeID        string               `path:"node_id" doc:"目标节点编号"`
		Body          RemoteFileMkdirInput `json:"body"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-workbench-file-mkdir",
		Method:      http.MethodPost,
		Path:        "/api/workbench/{node_id}/files/mkdir",
		Summary:     "在目标节点远端工作区新建目录",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *fileMkdirReq) (*struct{ Body RemoteFileMutationResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.MakeDir(ctx, input.NodeID, input.Body.Path)
		if err != nil {
			return nil, mapWorkbenchError(err, "创建远端目录失败")
		}
		return &struct{ Body RemoteFileMutationResult }{Body: res}, nil
	})

	type fileDeleteReq struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		NodeID        string `path:"node_id" doc:"目标节点编号"`
		Path          string `query:"path" minLength:"1" doc:"待删除文件或目录相对路径"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-workbench-file",
		Method:      http.MethodDelete,
		Path:        "/api/workbench/{node_id}/files",
		Summary:     "删除目标节点远端工作区指定文件或目录",
		Tags:        []string{"远程节点工作台"},
	}, func(ctx context.Context, input *fileDeleteReq) (*struct{ Body RemoteFileMutationResult }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.DeletePath(ctx, input.NodeID, input.Path)
		if err != nil {
			return nil, mapWorkbenchError(err, "删除远端路径失败")
		}
		return &struct{ Body RemoteFileMutationResult }{Body: res}, nil
	})
}

func mapWorkbenchError(err error, fallback string) error {
	switch {
	case errors.Is(err, ErrNodeNotFound), errors.Is(err, ErrFileNotFound):
		return huma.Error404NotFound(err.Error())
	case errors.Is(err, ErrNodeStopped), errors.Is(err, ErrSimulationNode), errors.Is(err, ErrFileConflict):
		return huma.Error409Conflict(err.Error())
	case errors.Is(err, ErrFileTooLarge):
		return huma.NewError(http.StatusRequestEntityTooLarge, err.Error())
	case errors.Is(err, ErrNodeExecBusy):
		return huma.NewError(http.StatusTooManyRequests, err.Error())
	case errors.Is(err, ErrInvalidInput):
		return huma.Error400BadRequest(err.Error())
	case errors.Is(err, ErrExecutorUnavailable), errors.Is(err, ErrRemoteUnavailable):
		return huma.Error503ServiceUnavailable(err.Error())
	case errors.Is(err, ErrRemoteFileIO):
		return huma.Error500InternalServerError(err.Error())
	default:
		return huma.Error500InternalServerError(fallback)
	}
}
