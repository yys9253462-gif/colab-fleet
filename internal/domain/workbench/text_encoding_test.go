package workbench_test

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
)

// 远端读取器以 base64 原样传回文件字节；JSON 文本接口必须在编码响应前检查字符编码。
func TestWorkbenchTextReadRejectsNonUTF8AndPreservesUTF8(t *testing.T) {
	var data []byte
	executor := workbench.NodeExecutorFunc(func(context.Context, workbench.NodeTarget, string, string, time.Duration) (workbench.ExecOutput, error) {
		raw, _ := json.Marshal(map[string]string{"b64": base64.StdEncoding.EncodeToString(data), "etag": fmt.Sprintf("%x", sha256.Sum256(data))})
		return workbench.ExecOutput{Stdout: string(raw)}, nil
	})
	_, _, _, router, token := setupWorkbenchTest(t, core.ModeLive, executor)
	for _, tc := range []struct {
		name       string
		data       []byte
		wantStatus int
	}{
		{"GBK中文", []byte{0xd6, 0xd0, 0xce, 0xc4, '\n'}, http.StatusBadRequest},
		{"UTF-8中文和合法替换字符", []byte("中文\uFFFD\r\n"), http.StatusOK},
		{"空文件", nil, http.StatusOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data = tc.data
			req := httptest.NewRequest(http.MethodGet, "/api/workbench/node-wb-run/files/content?path=notes.txt", nil)
			req.Header.Set("Authorization", "Bearer "+token)
			res := httptest.NewRecorder()
			router.ServeHTTP(res, req)
			if res.Code != tc.wantStatus {
				t.Fatalf("文本读取应返回 HTTP %d，实际 %d", tc.wantStatus, res.Code)
			}
			if res.Code == http.StatusBadRequest {
				var problem struct {
					Detail string `json:"detail"`
				}
				if err := json.Unmarshal(res.Body.Bytes(), &problem); err != nil || !strings.Contains(problem.Detail, "UTF-8") {
					t.Fatalf("读取无法识别的编码时应明确提示 UTF-8：%q，错误 %v", problem.Detail, err)
				}
				return
			}
			var out workbench.RemoteFileContentResult
			if err := json.Unmarshal(res.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if out.Content != string(data) || out.Size != len(data) {
				t.Fatalf("文本往返错误：内容 %q、字节数 %d", out.Content, out.Size)
			}
		})
	}
}
