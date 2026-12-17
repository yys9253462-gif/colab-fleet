package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type s54P118InfraExecutor struct {
	err error
}

func (e *s54P118InfraExecutor) Exec(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
	if e.err != nil {
		return ExecOutput{ExitCode: 1, Stderr: e.err.Error()}, e.err
	}
	return ExecOutput{ExitCode: 0}, nil
}

func (e *s54P118InfraExecutor) ExecPythonInput(context.Context, NodeTarget, string, io.Reader, time.Duration) (ExecOutput, error) {
	if e.err != nil {
		return ExecOutput{ExitCode: 1, Stderr: e.err.Error()}, e.err
	}
	return ExecOutput{ExitCode: 0}, nil
}

// TestS54P118RemoteFileChineseInfraErrorsReturn503 验证 P1-18：
// 远端文件五类接口遇真实执行器的纯中文隧道鉴权、缺令牌、无 CLI 会话及含 NOT_FOUND 的运行时失联错误统一返回 503 ErrRemoteUnavailable，
// 且不将底层路径或数据库报错透出至响应体。
func TestS54P118RemoteFileChineseInfraErrorsReturn503(t *testing.T) {
	infraCases := []struct {
		name      string
		err       error
		forbidSub string
	}{
		{
			name: "纯中文缺实时隧道令牌",
			err:  errors.New("节点缺少实时隧道连接令牌"),
		},
		{
			name: "纯中文无官方CLI会话",
			err:  errors.New("此实例没有可连接的官方 CLI 会话"),
		},
		{
			name: "纯中文隧道鉴权与令牌刷新失败",
			err:  errors.New("远端隧道鉴权失败（刷新运行时代理令牌失败: 谷歌返回的运行时代理令牌为空）"),
		},
		{
			name: "含NOT_FOUND字样的云端运行时失联不误报404",
			err:  errors.New("谷歌云端未找到活跃运行时 m-s-abc123: NOT_FOUND"),
		},
		{
			name:      "底层参数库错误返回503且不透出SQL原文",
			err:       errors.New("未找到算力节点 node-r45-a 隧道参数: sql: no rows in result set"),
			forbidSub: "sql:",
		},
	}

	execStub := &s54P118InfraExecutor{}
	_, _, svc, router, token := newR45TestEnv(t, core.ModeLive, execStub)
	ctx := t.Context()

	for _, tc := range infraCases {
		t.Run(tc.name, func(t *testing.T) {
			execStub.err = tc.err

			// 1. 服务层五类方法全部应命中 ErrRemoteUnavailable（绝不落入 ErrFileNotFound 或 ErrRemoteFileIO）。
			if _, err := svc.ListFiles(ctx, "node-r45-a", ""); !errors.Is(err, ErrRemoteUnavailable) {
				t.Fatalf("ListFiles 期望 ErrRemoteUnavailable，实际 err=%v", err)
			}
			if _, err := svc.ReadFileContent(ctx, "node-r45-a", "demo.txt"); !errors.Is(err, ErrRemoteUnavailable) {
				t.Fatalf("ReadFileContent 期望 ErrRemoteUnavailable，实际 err=%v", err)
			}
			if _, err := svc.WriteFileContent(ctx, "node-r45-a", RemoteFileWriteInput{Path: "demo.txt", Content: "hello"}); !errors.Is(err, ErrRemoteUnavailable) {
				t.Fatalf("WriteFileContent 期望 ErrRemoteUnavailable，实际 err=%v", err)
			}
			if _, err := svc.MakeDir(ctx, "node-r45-a", "sub"); !errors.Is(err, ErrRemoteUnavailable) {
				t.Fatalf("MakeDir 期望 ErrRemoteUnavailable，实际 err=%v", err)
			}
			if _, err := svc.DeletePath(ctx, "node-r45-a", "demo.txt"); !errors.Is(err, ErrRemoteUnavailable) {
				t.Fatalf("DeletePath 期望 ErrRemoteUnavailable，实际 err=%v", err)
			}

			// 2. HTTP 五类接口全部应返回 503 Service Unavailable。
			writeBody, _ := json.Marshal(RemoteFileWriteInput{Path: "demo.txt", Content: "hello"})
			mkdirBody, _ := json.Marshal(RemoteFileMkdirInput{Path: "sub"})
			reqs := []struct {
				label  string
				method string
				url    string
				body   []byte
			}{
				{"ListFiles", http.MethodGet, "/api/workbench/node-r45-a/files", nil},
				{"ReadFileContent", http.MethodGet, "/api/workbench/node-r45-a/files/content?path=demo.txt", nil},
				{"WriteFileContent", http.MethodPut, "/api/workbench/node-r45-a/files/content", writeBody},
				{"MakeDir", http.MethodPost, "/api/workbench/node-r45-a/files/mkdir", mkdirBody},
				{"DeletePath", http.MethodDelete, "/api/workbench/node-r45-a/files?path=demo.txt", nil},
			}
			for _, rq := range reqs {
				var bodyReader io.Reader
				if rq.body != nil {
					bodyReader = bytes.NewReader(rq.body)
				}
				req := httptest.NewRequest(rq.method, rq.url, bodyReader)
				req.Header.Set("Authorization", "Bearer "+token)
				if rq.body != nil {
					req.Header.Set("Content-Type", "application/json")
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusServiceUnavailable {
					t.Fatalf("%s HTTP 状态码期望 503，实际 %d body=%s", rq.label, rec.Code, rec.Body.String())
				}
				if tc.forbidSub != "" && strings.Contains(rec.Body.String(), tc.forbidSub) {
					t.Fatalf("%s 503 响应体不应泄露 %q: %s", rq.label, tc.forbidSub, rec.Body.String())
				}
			}
		})
	}

	// 3. 回归护栏：正常远端脚本非零退出（execErr == nil）仍按业务关键字准确映射 404 / 409 / 400。
	if err := classifyRemoteFileError("读取远端文件", ExecOutput{ExitCode: 1, Stderr: "FILE_NOT_FOUND"}, nil); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("正常脚本 FILE_NOT_FOUND 应保持 ErrFileNotFound，实际 %v", err)
	}
	if err := classifyRemoteFileError("写入远端文件", ExecOutput{ExitCode: 1, Stderr: "VERSION_CONFLICT"}, nil); !errors.Is(err, ErrFileConflict) {
		t.Fatalf("正常脚本 VERSION_CONFLICT 应保持 ErrFileConflict，实际 %v", err)
	}
	if err := classifyRemoteFileError("读取远端目录", ExecOutput{ExitCode: 1, Stderr: "NOT_DIR"}, nil); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("正常脚本 NOT_DIR 应保持 ErrInvalidInput，实际 %v", err)
	}
}
