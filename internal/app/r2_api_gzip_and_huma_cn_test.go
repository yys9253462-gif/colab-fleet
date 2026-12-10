// 本文件验证第 2 轮控制面 API 白名单 Gzip 中间件（压缩大 JSON、严禁破坏 SSE 与 WebSocket）及端到端中文 422 校验响应。
package app

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestR2APIGzipCompressesLargeJSONAndBypassesSSEAndWS(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Role:         core.RoleAll,
		Mode:         core.ModeSimulation,
		DBPath:       filepath.Join(tmp, "r2_gzip.db"),
		VaultDir:     filepath.Join(tmp, "vault"),
		MasterKeyEnv: "FAKE-R2-GZIP-KEY-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() { _ = application.Close() })

	tok, _, err := application.Auth.SetupAdmin(ctx, "FAKE-R2-GZIP-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}

	// 1. 不带 gzip 请求 GET /api/recipes（约 80KB 大 JSON），记录原始字节。
	reqPlain := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	reqPlain.Header.Set("Authorization", "Bearer "+tok)
	recPlain := httptest.NewRecorder()
	application.Router.ServeHTTP(recPlain, reqPlain)
	if recPlain.Code != http.StatusOK {
		t.Fatalf("明文请求配方列表失败: %d", recPlain.Code)
	}
	plainBytes := recPlain.Body.Bytes()
	if len(plainBytes) < 20000 {
		t.Fatalf("配方列表原始载荷偏小: %d", len(plainBytes))
	}

	// 2. 带 Accept-Encoding: gzip 请求 GET /api/recipes：必须返回 Content-Encoding: gzip，体积缩减 >70% 且解压逐字节相等。
	reqGzip := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	reqGzip.Header.Set("Authorization", "Bearer "+tok)
	reqGzip.Header.Set("Accept-Encoding", "gzip, deflate")
	recGzip := httptest.NewRecorder()
	application.Router.ServeHTTP(recGzip, reqGzip)
	if recGzip.Code != http.StatusOK {
		t.Fatalf("压缩请求配方列表失败: %d", recGzip.Code)
	}
	if recGzip.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("大 JSON API 应启用 gzip 压缩，实际 Content-Encoding=%q", recGzip.Header().Get("Content-Encoding"))
	}
	if !strings.Contains(recGzip.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("压缩响应缺少 Vary: Accept-Encoding: %q", recGzip.Header().Get("Vary"))
	}
	if recGzip.Body.Len() >= len(plainBytes)/3 {
		t.Fatalf("大 JSON Gzip 压缩效果不足: gz=%d plain=%d", recGzip.Body.Len(), len(plainBytes))
	}
	gr, err := gzip.NewReader(bytes.NewReader(recGzip.Body.Bytes()))
	if err != nil {
		t.Fatalf("构造 gzip 解压器失败: %v", err)
	}
	decoded, err := io.ReadAll(gr)
	_ = gr.Close()
	if err != nil || !bytes.Equal(decoded, plainBytes) {
		t.Fatalf("API gzip 解压后与明文不一致: err=%v dec=%d plain=%d", err, len(decoded), len(plainBytes))
	}

	// 3. 小 JSON 响应（<512B，如 /api/health）不得强压。
	reqSmall := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqSmall.Header.Set("Accept-Encoding", "gzip")
	recSmall := httptest.NewRecorder()
	application.Router.ServeHTTP(recSmall, reqSmall)
	if recSmall.Code != http.StatusOK || recSmall.Header().Get("Content-Encoding") != "" {
		t.Fatalf("小于 512 字节的小接口不应被 gzip 压缩: code=%d enc=%q len=%d", recSmall.Code, recSmall.Header().Get("Content-Encoding"), recSmall.Body.Len())
	}

	// 4. 真实 HTTP 服务器验证 SSE (/api/racer/stream) 与 WebSocket (/api/workbench/ws/{id}) 即使客户端携带 Accept-Encoding: gzip 也绝不被拦截或破坏 Hijacker。
	nowISO := core.UTCNowISO()
	_, _ = application.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-r2-ws', '压缩绕行校验卡', 'colab', 'L4-24GB', 24, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO)

	srv := httptest.NewServer(application.Router)
	defer srv.Close()

	// 4a. SSE 流绕开 gzip：不带 Content-Encoding: gzip 且能立收首帧。
	sseTicket, _, _, _ := application.Auth.IssueStreamTicket("racer_sse", tok)
	sseCtx, sseCancel := context.WithTimeout(ctx, 2*time.Second)
	defer sseCancel()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, srv.URL+"/api/racer/stream?ticket="+sseTicket, nil)
	sseReq.Header.Set("Accept-Encoding", "gzip")
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatalf("连接 SSE 失败: %v", err)
	}
	if sseResp.StatusCode != http.StatusOK || sseResp.Header.Get("Content-Encoding") != "" || !strings.Contains(sseResp.Header.Get("Content-Type"), "text/event-stream") {
		_ = sseResp.Body.Close()
		t.Fatalf("SSE 必须绕开 gzip 压缩: status=%d enc=%q ct=%q", sseResp.StatusCode, sseResp.Header.Get("Content-Encoding"), sseResp.Header.Get("Content-Type"))
	}
	_ = sseResp.Body.Close()

	// 4b. WebSocket 终端绕开 gzip：成功升级 HTTP 101 并读回欢迎帧（证明 http.Hijacker 未被破坏）。
	wsTicket, _, _, _ := application.Auth.IssueStreamTicket("workbench_ws", tok)
	wsURL := "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/workbench/ws/node-r2-ws?ticket=" + wsTicket
	wsConn, _, err := websocket.Dial(ctx, wsURL, &websocket.DialOptions{
		HTTPHeader: http.Header{"Accept-Encoding": []string{"gzip"}},
	})
	if err != nil {
		t.Fatalf("携带 Accept-Encoding: gzip 升级 WebSocket 失败（中间件破坏了 Hijacker）: %v", err)
	}
	_, welcome, readErr := wsConn.Read(ctx)
	_ = wsConn.CloseNow()
	if readErr != nil || len(welcome) == 0 {
		t.Fatalf("WebSocket 欢迎帧读取失败: err=%v", readErr)
	}

	// 5. 端到端中文 422 校验验证：提交 65 字超长别名给 POST /api/accounts，响应体必须为纯中文且不含裸英文 validation failed / expected length。
	longAlias := strings.Repeat("超", 65)
	bodyJSON, _ := json.Marshal(map[string]any{"alias": longAlias, "email": "long@example.invalid"})
	req422 := httptest.NewRequest(http.MethodPost, "/api/accounts", bytes.NewReader(bodyJSON))
	req422.Header.Set("Content-Type", "application/json")
	req422.Header.Set("Authorization", "Bearer "+tok)
	rec422 := httptest.NewRecorder()
	application.Router.ServeHTTP(rec422, req422)
	if rec422.Code != http.StatusUnprocessableEntity {
		t.Fatalf("超长别名应返 422，实际 %d body=%s", rec422.Code, rec422.Body.String())
	}
	bodyText := rec422.Body.String()
	if strings.Contains(strings.ToLower(bodyText), "validation failed") || strings.Contains(bodyText, "expected length") {
		t.Fatalf("422 响应体仍暴露裸英文校验文案: %s", bodyText)
	}
	if !strings.Contains(bodyText, "不能超过 60 个字符") {
		t.Fatalf("422 响应体未包含预期中文提示: %s", bodyText)
	}
}
