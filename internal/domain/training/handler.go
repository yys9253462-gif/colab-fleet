package training

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

var (
	trainWinPathRe   = regexp.MustCompile(`(?i)\b[a-z]:\\[^\s"'<>]+`)
	trainPosixPathRe = regexp.MustCompile(`/(?:var|home|root|etc|opt|usr|tmp|mnt|Users)/[^\s"'<>]+`)
)

var trainDBErrIndicators = []string{
	"sql:",
	"sql logic error",
	"sqlite",
	"sqlite_busy",
	"sqlite_locked",
	"sqlite_corrupt",
	"sqlite_constraint",
	"pq:",
	"pgconn",
	"pgx",
	"sqlstate",
	"database is locked",
	"database table is locked",
	"database is closed",
	"no such table",
	"no such column",
	"syntax error at or near",
	"duplicate key value violates",
	"unique constraint failed",
	"foreign key constraint",
	"not null constraint failed",
	"deadlock detected",
	"could not serialize access",
	"too many connections",
	"remaining connection slots",
}

func isTrainingInternalStorageOrFSErr(err error, redacted string) bool {
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) ||
			errors.Is(err, sql.ErrConnDone) ||
			errors.Is(err, sql.ErrTxDone) ||
			errors.Is(err, driver.ErrBadConn) {
			return true
		}
		var pathErr *os.PathError
		var linkErr *os.LinkError
		var sysErr *os.SyscallError
		if errors.As(err, &pathErr) || errors.As(err, &linkErr) || errors.As(err, &sysErr) {
			return true
		}
	}
	low := strings.ToLower(redacted)
	for _, needle := range trainDBErrIndicators {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return trainWinPathRe.MatchString(redacted) || trainPosixPathRe.MatchString(redacted)
}

func sanitizeTrainingPublicText(raw string, maxRunes int) string {
	clean := strings.ReplaceAll(strings.ToValidUTF8(strings.TrimSpace(raw), ""), "\x00", "")
	if clean == "" {
		return ""
	}
	clean = core.RedactSecrets(clean)
	clean = trainWinPathRe.ReplaceAllString(clean, "[已隐藏路径]")
	clean = trainPosixPathRe.ReplaceAllString(clean, "[已隐藏路径]")
	if isTrainingInternalStorageOrFSErr(nil, clean) {
		return "内部存储或文件处理异常，请稍后重试"
	}
	if maxRunes > 0 {
		r := []rune(clean)
		if len(r) > maxRunes {
			clean = string(r[:maxRunes])
		}
	}
	return strings.TrimSpace(clean)
}

func sanitizeTrainingPersistedError(err error) string {
	if err == nil {
		return ""
	}
	redacted := core.RedactSecrets(strings.ReplaceAll(strings.ToValidUTF8(strings.TrimSpace(err.Error()), ""), "\x00", ""))
	if isTrainingInternalStorageOrFSErr(err, redacted) {
		slog.Warn("训练任务内部存储异常（已脱敏）", "error", redacted)
		return "数据库写入暂时不可用，请稍后重试"
	}
	return sanitizeTrainingPublicText(redacted, 400)
}

func mapErr(err error) error {
	if err == nil {
		return nil
	}
	rawMsg := err.Error()
	msg := rawMsg
	for _, p := range []string{ErrInvalid.Error() + ": ", ErrConflict.Error() + ": "} {
		msg = strings.TrimPrefix(msg, p)
	}
	switch {
	case errors.Is(err, ErrNotFound):
		return huma.Error404NotFound("训练任务不存在")
	case errors.Is(err, ErrConflict):
		safe := sanitizeTrainingPublicText(msg, 300)
		if safe == "" {
			safe = ErrConflict.Error()
		}
		return huma.Error409Conflict(safe)
	case errors.Is(err, ErrInvalid):
		safe := sanitizeTrainingPublicText(msg, 300)
		if safe == "" {
			safe = ErrInvalid.Error()
		}
		return huma.Error400BadRequest(safe)
	default:
		redacted := core.RedactSecrets(strings.ReplaceAll(strings.ToValidUTF8(strings.TrimSpace(rawMsg), ""), "\x00", ""))
		slog.Warn("训练接口返回未分类异常（已脱敏）", "error", redacted)
		if isTrainingInternalStorageOrFSErr(err, redacted) {
			return huma.Error500InternalServerError("训练服务内部存储或文件处理异常，请稍后重试")
		}
		safe := sanitizeTrainingPublicText(redacted, 300)
		if safe == "" {
			safe = "连接或调用训练显卡失败，请稍后重试"
		}
		return huma.Error502BadGateway(safe)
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

	// 限制大体积录音上传并发数，避免多路 64 MiB 请求同时解码引发低配容器内存峰值抖动。
	largeUploadSem := make(chan struct{}, 2)
	type largeTrainUploadHeldCtxKey struct{}

	type createIn struct {
		Authorization string      `header:"Authorization" doc:"管理员会话令牌"`
		Body          CreateInput `json:"body"`
	}
	huma.Register(api, huma.Operation{OperationID: "create-training-job", Method: http.MethodPost, Path: "/api/training/jobs", DefaultStatus: http.StatusCreated,
		MaxBodyBytes: 64 << 20, Summary: "上传 1～15 分钟录音新建专属音色训练任务（自动切句并识别文字）", Tags: tags,
		Middlewares: huma.Middlewares{
			func(ctx huma.Context, next func(huma.Context)) {
				// B08-06：在 Huma 读取并反序列化最大 64 MiB 录音请求体前先完成管理员鉴权与大包并发限流，
				// 彻底阻断未认证大包内存放大与并发反序列化峰值抖动。
				if err := must(ctx.Context(), ctx.Header("Authorization")); err != nil {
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
					select {
					case largeUploadSem <- struct{}{}:
						defer func() { <-largeUploadSem }()
						ctx = huma.WithValue(ctx, largeTrainUploadHeldCtxKey{}, true)
					default:
						ctx.SetHeader("Retry-After", "5")
						_ = huma.WriteErr(api, ctx, http.StatusTooManyRequests, "当前大体积录音上传并发已满，请稍后重试")
						return
					}
				}
				next(ctx)
			},
		}},
		func(ctx context.Context, in *createIn) (*struct{ Body Job }, error) {
			if err := must(ctx, in.Authorization); err != nil {
				return nil, err
			}
			if held, _ := ctx.Value(largeTrainUploadHeldCtxKey{}).(bool); !held && len(in.Body.AudioB64) > 1<<20 {
				select {
				case largeUploadSem <- struct{}{}:
					defer func() { <-largeUploadSem }()
				default:
					return nil, huma.ErrorWithHeaders(
						huma.NewError(http.StatusTooManyRequests, "当前大体积录音上传并发已满，请稍后重试"),
						http.Header{"Retry-After": []string{"5"}},
					)
				}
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
		if authSvc == nil {
			fail(http.StatusInternalServerError, "认证服务未初始化")
			return
		}
		ok, err := authSvc.VerifySession(req.Context(), auth.ExtractBearerToken(req.Header.Get("Authorization")))
		if err != nil {
			slog.Warn("训练权重下载核验管理员会话失败", "error", core.RedactSecrets(err.Error()))
			fail(http.StatusInternalServerError, "核验管理员会话失败，请稍后重试")
			return
		}
		if !ok {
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
