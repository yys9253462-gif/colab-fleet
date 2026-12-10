package workbench_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
)

func TestPhase2WorkbenchChineseCategoriesTemplatesFilesAndCD(t *testing.T) {
	_, authSvc, wbSvc, router, tok := setupWorkbenchTest(t, core.ModeSimulation, nil)
	ctx := context.Background()
	_ = authSvc

	doJSON := func(method, path string, body any) *httptest.ResponseRecorder {
		var r *bytes.Reader
		if body != nil {
			b, _ := json.Marshal(body)
			r = bytes.NewReader(b)
		} else {
			r = bytes.NewReader(nil)
		}
		req := httptest.NewRequest(method, path, r)
		req.Header.Set("Authorization", "Bearer "+tok)
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}

	// 1. 中文书签分类自动映射（正向）与非法分类拦截（负向）。
	for _, tc := range []struct {
		input string
		want  string
	}{
		{"运维诊断", "general"},
		{"显卡监控", "gpu"},
		{"磁盘清理", "cleanup"},
	} {
		rec := doJSON(http.MethodPost, "/api/workbench/snippets", map[string]any{
			"title":    "书签-" + tc.input,
			"command":  "nvidia-smi",
			"category": tc.input,
		})
		if rec.Code != http.StatusCreated {
			t.Fatalf("中文分类 %q 创建书签失败: %d %s", tc.input, rec.Code, rec.Body.String())
		}
		var snp workbench.Snippet
		if err := json.Unmarshal(rec.Body.Bytes(), &snp); err != nil || snp.Category != tc.want {
			t.Fatalf("中文分类 %q 期望映射为 %q，实际 %+v", tc.input, tc.want, snp)
		}
	}
	if bad := doJSON(http.MethodPost, "/api/workbench/snippets", map[string]any{
		"title": "非法书签", "command": "echo hi", "category": "火星外星分类",
	}); bad.Code != http.StatusBadRequest {
		t.Fatalf("非法书签分类应返 400，实际 %d %s", bad.Code, bad.Body.String())
	}

	// 2. 执行超时上限放宽至 600 秒（正向）与 601 秒拦截（负向）。
	if ok600 := doJSON(http.MethodPost, "/api/workbench/node-wb-run/exec", map[string]any{
		"language": "bash", "code": "df -h / /tmp", "timeout_seconds": 600,
	}); ok600.Code != http.StatusOK {
		t.Fatalf("600 秒超时应放行，实际 %d %s", ok600.Code, ok600.Body.String())
	}
	if bad601 := doJSON(http.MethodPost, "/api/workbench/node-wb-run/exec", map[string]any{
		"language": "bash", "code": "pwd", "timeout_seconds": 601,
	}); bad601.Code != http.StatusUnprocessableEntity {
		t.Fatalf("601 秒超时应被 Huma 422 拦截，实际 %d %s", bad601.Code, bad601.Body.String())
	}

	// 3. 内置排障模板接口。
	tplRec := doJSON(http.MethodGet, "/api/workbench/templates", nil)
	if tplRec.Code != http.StatusOK || !strings.Contains(tplRec.Body.String(), `"cuda-check"`) {
		t.Fatalf("内置运维模板查询异常: %d %s", tplRec.Code, tplRec.Body.String())
	}

	// 4. 远端文件管理全链路（mkdir -> write -> list -> read -> delete）+ 路径穿越负向拦截。
	if w := doJSON(http.MethodPost, "/api/workbench/node-wb-run/files/mkdir", map[string]any{"path": "demo/sub"}); w.Code != http.StatusOK {
		t.Fatalf("新建目录失败: %d %s", w.Code, w.Body.String())
	}
	if w := doJSON(http.MethodPut, "/api/workbench/node-wb-run/files/content", map[string]any{"path": "demo/sub/hello.txt", "content": "星穹算力台测试文本"}); w.Code != http.StatusOK {
		t.Fatalf("写入文件失败: %d %s", w.Code, w.Body.String())
	}
	listW := doJSON(http.MethodGet, "/api/workbench/node-wb-run/files?path=demo/sub", nil)
	if listW.Code != http.StatusOK || !strings.Contains(listW.Body.String(), "hello.txt") {
		t.Fatalf("列出目录未含新建文件: %d %s", listW.Code, listW.Body.String())
	}
	readW := doJSON(http.MethodGet, "/api/workbench/node-wb-run/files/content?path=demo/sub/hello.txt", nil)
	if readW.Code != http.StatusOK || !strings.Contains(readW.Body.String(), "星穹算力台测试文本") {
		t.Fatalf("读取文件内容异常: %d %s", readW.Code, readW.Body.String())
	}
	if delW := doJSON(http.MethodDelete, "/api/workbench/node-wb-run/files?path=demo/sub/hello.txt", nil); delW.Code != http.StatusOK {
		t.Fatalf("删除文件失败: %d %s", delW.Code, delW.Body.String())
	}
	// 反向防路径穿越校验。
	for _, evil := range []string{"../etc/passwd", "demo/../../secret.txt"} {
		if badPath := doJSON(http.MethodGet, "/api/workbench/node-wb-run/files/content?path="+evil, nil); badPath.Code != http.StatusBadRequest {
			t.Fatalf("路径穿越 %q 未被 400 拦截: %d %s", evil, badPath.Code, badPath.Body.String())
		}
	}

	// 5. WebSocket 终端会话级 cd 目录保持与 CloseStreams 主动退出。
	srv := httptest.NewServer(router)
	defer srv.Close()
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/workbench/ws/node-wb-run"
	conn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": []string{"Bearer " + tok}},
	})
	if err != nil {
		t.Fatalf("连接 WS 终端失败: %v", err)
	}
	defer conn.CloseNow()
	_, _, _ = conn.Read(ctx) // welcome

	_ = conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"cd /tmp"}`))
	_, cdResp, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(cdResp), "/tmp") {
		t.Fatalf("cd /tmp 响应异常: err=%v body=%s", err, string(cdResp))
	}

	// 触发优雅关闭广播，连接应在 1 秒内收到断开。
	wbSvc.CloseStreams()
	readCtx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	if _, _, err := conn.Read(readCtx); err == nil {
		t.Fatal("CloseStreams 后 WebSocket 连接应立即断开")
	}
}
