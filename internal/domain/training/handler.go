package training

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

func mapErr(err error) error {
	msg := err.Error()
	for _, p := range []string{ErrInvalid.Error() + ": ", ErrConflict.Error() + ": "} {
		msg = strings.TrimPrefix(msg, p)
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return huma.Error404NotFound("训练任务不存在")
	case errors.Is(err, ErrConflict):
		return huma.Error409Conflict(msg)
	case errors.Is(err, ErrInvalid):
		return huma.Error400BadRequest(msg)
	default:
		return huma.Error502BadGateway(msg)
	}
}

type authIn struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌"`
}
type idIn struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌"`
	ID            string `path:"id" doc:"训练任务编号"`
}
type nodeIn struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌"`
	NodeID        string `path:"node_id" doc:"显卡节点编号"`
}
type audioOut struct {
	Body struct {
		AudioB64 string `json:"audio_b64"`
	}
}
type okOut struct {
	Body struct {
		OK bool `json:"ok"`
	}
}

// RegisterRoutes 注册「模型训练」接口。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	tags := []string{"模型训练"}
	must := func(ctx context.Context, tok string) error {
		_, err := auth.MustAuth(ctx, authSvc, tok)
		return err
	}
	huma.Register(api, huma.Operation{OperationID: "list-training-jobs", Method: http.MethodGet, Path: "/api/training/jobs", Summary: "训练任务列表", Tags: tags},
		func(ctx context.Context, in *authIn) (*struct {
			Body struct {
				Items []Job `json:"items"`
			}
		}, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			items, err := svc.List(ctx)
			if err != nil {
				return nil, huma.Error500InternalServerError("查询训练任务失败")
			}
			out := &struct {
				Body struct {
					Items []Job `json:"items"`
				}
			}{}
			out.Body.Items = items
			return out, nil
		})

	type createIn struct {
		Authorization string      `header:"Authorization" doc:"管理员会话令牌"`
		Body          CreateInput `json:"body"`
	}
	huma.Register(api, huma.Operation{OperationID: "create-training-job", Method: http.MethodPost, Path: "/api/training/jobs", DefaultStatus: http.StatusCreated,
		MaxBodyBytes: 64 << 20, Summary: "上传 1～15 分钟录音新建专属音色训练任务（自动切句并识别文字）", Tags: tags},
		func(ctx context.Context, in *createIn) (*struct{ Body Job }, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			j, err := svc.Create(ctx, in.Body)
			if err != nil {
				return nil, mapErr(err)
			}
			return &struct{ Body Job }{Body: j}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "get-training-job", Method: http.MethodGet, Path: "/api/training/jobs/{id}", Summary: "训练任务详情（含切句与文字）", Tags: tags},
		func(ctx context.Context, in *idIn) (*struct{ Body Job }, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			j, err := svc.Get(ctx, in.ID)
			if err != nil {
				return nil, mapErr(err)
			}
			return &struct{ Body Job }{Body: j}, nil
		})

	type startIn struct {
		Authorization string     `header:"Authorization" doc:"管理员会话令牌"`
		ID            string     `path:"id"`
		Body          StartInput `json:"body"`
	}
	huma.Register(api, huma.Operation{OperationID: "start-training-job", Method: http.MethodPost, Path: "/api/training/jobs/{id}/start", MaxBodyBytes: 2 << 20,
		Summary: "按修改后的文字开始训练", Tags: tags},
		func(ctx context.Context, in *startIn) (*struct{ Body Job }, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			j, err := svc.StartTraining(ctx, in.ID, in.Body)
			if err != nil {
				return nil, mapErr(err)
			}
			return &struct{ Body Job }{Body: j}, nil
		})

	huma.Register(api, huma.Operation{OperationID: "cancel-training-job", Method: http.MethodPost, Path: "/api/training/jobs/{id}/cancel", Summary: "停止训练", Tags: tags},
		func(ctx context.Context, in *idIn) (*okOut, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			if err := svc.Cancel(ctx, in.ID); err != nil {
				return nil, mapErr(err)
			}
			out := &okOut{}
			out.Body.OK = true
			return out, nil
		})

	huma.Register(api, huma.Operation{OperationID: "delete-training-job", Method: http.MethodDelete, Path: "/api/training/jobs/{id}", Summary: "删除训练任务（已登记的音色保留）", Tags: tags},
		func(ctx context.Context, in *idIn) (*okOut, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			if err := svc.Delete(ctx, in.ID); err != nil {
				return nil, mapErr(err)
			}
			out := &okOut{}
			out.Body.OK = true
			return out, nil
		})

	type segIn struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌"`
		ID            string `path:"id"`
		Idx           int    `path:"idx" minimum:"0" maximum:"5000"`
	}
	huma.Register(api, huma.Operation{OperationID: "get-training-segment-audio", Method: http.MethodGet, Path: "/api/training/jobs/{id}/segments/{idx}/audio", Summary: "试听某一句切片", Tags: tags},
		func(ctx context.Context, in *segIn) (*audioOut, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			b, err := svc.SegmentAudio(ctx, in.ID, in.Idx)
			if err != nil {
				return nil, mapErr(err)
			}
			out := &audioOut{}
			out.Body.AudioB64 = base64.StdEncoding.EncodeToString(b)
			return out, nil
		})

	huma.Register(api, huma.Operation{OperationID: "get-training-sample", Method: http.MethodGet, Path: "/api/training/jobs/{id}/sample", Summary: "训练完成后的试听录音", Tags: tags},
		func(ctx context.Context, in *idIn) (*audioOut, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			b, err := svc.Sample(ctx, in.ID)
			if err != nil {
				return nil, mapErr(err)
			}
			out := &audioOut{}
			out.Body.AudioB64 = base64.StdEncoding.EncodeToString(b)
			return out, nil
		})

	huma.Register(api, huma.Operation{OperationID: "get-node-drive", Method: http.MethodGet, Path: "/api/training/nodes/{node_id}/drive", Summary: "查询这张卡是否已挂载谷歌云盘", Tags: tags},
		func(ctx context.Context, in *nodeIn) (*struct{ Body DriveStatus }, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			return &struct{ Body DriveStatus }{Body: svc.DriveState(ctx, in.NodeID)}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "begin-node-drive", Method: http.MethodPost, Path: "/api/training/nodes/{node_id}/drive/begin", Summary: "开始挂载谷歌云盘（返回授权链接）", Tags: tags},
		func(ctx context.Context, in *nodeIn) (*struct{ Body DriveStatus }, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			st, err := svc.BeginDrive(ctx, in.NodeID)
			if err != nil {
				return nil, mapErr(err)
			}
			return &struct{ Body DriveStatus }{Body: st}, nil
		})
	huma.Register(api, huma.Operation{OperationID: "finish-node-drive", Method: http.MethodPost, Path: "/api/training/nodes/{node_id}/drive/finish", Summary: "完成授权后继续挂载谷歌云盘", Tags: tags},
		func(ctx context.Context, in *nodeIn) (*struct{ Body DriveStatus }, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			st, err := svc.FinishDrive(ctx, in.NodeID)
			if err != nil {
				return nil, mapErr(err)
			}
			return &struct{ Body DriveStatus }{Body: st}, nil
		})
}

// MountDownloads 挂载训练结果文件下载（二进制流，避免大文件走 JSON）。
func MountDownloads(r chi.Router, svc *Service, authSvc *auth.Service) {
	r.Get("/api/training/jobs/{id}/lora", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		fail := func(code int, detail string) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(code)
			_ = json.NewEncoder(w).Encode(map[string]string{"detail": detail})
		}
		ok, err := authSvc.VerifySession(req.Context(), auth.ExtractBearerToken(req.Header.Get("Authorization")))
		if err != nil || !ok {
			fail(http.StatusUnauthorized, "会话无效或已过期，请重新登录")
			return
		}
		archive, err := svc.openWeightDownload(req.Context(), chi.URLParam(req, "id"))
		switch {
		case errors.Is(err, ErrNotFound):
			fail(http.StatusNotFound, "训练结果不存在（只有保存到服务器的结果可以下载）")
			return
		case errors.Is(err, errIncompleteWeight):
			fail(http.StatusConflict, err.Error())
			return
		case err != nil:
			fail(http.StatusInternalServerError, "读取训练结果失败")
			return
		}
		defer archive.file.Close()
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="voice.safetensors"; filename*=UTF-8''%s`, url.PathEscape(archive.name)))
		http.ServeContent(w, req, "voice.safetensors", archive.info.ModTime(), io.NewSectionReader(archive.file, 0, archive.info.Size()))
	})
}
