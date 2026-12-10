// 本文件攻克第 3 轮应用层 api_gzip.go（commitPlainHeader/Flush）与 adapters.go（6 处核心桥接）的剩余零覆盖路径。
package app

import (
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR3APIGzipCommitPlainHeaderAndFlushPaths(t *testing.T) {
	a := &Application{}

	// 1. 预设非白名单内容类型 image/png 触发 commitPlainHeader 直通不压缩。
	hImg := a.apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte(strings.Repeat("P", 1024)))
	}))
	reqImg := httptest.NewRequest(http.MethodGet, "/api/mock-image", nil)
	reqImg.Header.Set("Accept-Encoding", "gzip")
	recImg := httptest.NewRecorder()
	hImg.ServeHTTP(recImg, reqImg)
	if recImg.Header().Get("Content-Encoding") != "" || recImg.Body.Len() != 1024 {
		t.Fatalf("非白名单内容应直通不压缩: ce=%q len=%d", recImg.Header().Get("Content-Encoding"), recImg.Body.Len())
	}

	// 2. 预设已有 Content-Encoding: br 触发 commitPlainHeader 立即直通。
	hEnc := a.apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "br")
		_, _ = w.Write([]byte(`{"precompressed":true}`))
	}))
	reqEnc := httptest.NewRequest(http.MethodGet, "/api/mock-br", nil)
	reqEnc.Header.Set("Accept-Encoding", "gzip")
	recEnc := httptest.NewRecorder()
	hEnc.ServeHTTP(recEnc, reqEnc)
	if recEnc.Header().Get("Content-Encoding") != "br" || !strings.Contains(recEnc.Body.String(), "precompressed") {
		t.Fatalf("已压缩响应不应二次包装: ce=%q body=%q", recEnc.Header().Get("Content-Encoding"), recEnc.Body.String())
	}

	// 3. 覆盖 Flush()：先在缓冲未达阈值时调用 Flush，再在大体启用 gzip 后调用 Flush。
	hFlushSmall := a.apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	reqSmall := httptest.NewRequest(http.MethodGet, "/api/mock-flush-small", nil)
	reqSmall.Header.Set("Accept-Encoding", "gzip")
	recSmall := httptest.NewRecorder()
	hFlushSmall.ServeHTTP(recSmall, reqSmall)
	if !recSmall.Flushed || recSmall.Body.String() != `{"ok":true}` {
		t.Fatalf("小体 Flush 异常: flushed=%v body=%q", recSmall.Flushed, recSmall.Body.String())
	}

	hFlushLarge := a.apiGzipMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("Z", 900) + `"}`))
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
	}))
	reqLarge := httptest.NewRequest(http.MethodGet, "/api/mock-flush-large", nil)
	reqLarge.Header.Set("Accept-Encoding", "gzip")
	recLarge := httptest.NewRecorder()
	hFlushLarge.ServeHTTP(recLarge, reqLarge)
	if !recLarge.Flushed || recLarge.Header().Get("Content-Encoding") != "gzip" {
		t.Fatalf("大体 gzip Flush 异常: flushed=%v ce=%q", recLarge.Flushed, recLarge.Header().Get("Content-Encoding"))
	}
	gr, err := gzip.NewReader(recLarge.Body)
	if err != nil {
		t.Fatalf("解压 Flush 后的 gzip 响应失败: %v", err)
	}
	raw, _ := io.ReadAll(gr)
	_ = gr.Close()
	if !strings.Contains(string(raw), strings.Repeat("Z", 100)) {
		t.Fatalf("解压内容不完整: len=%d", len(raw))
	}
}

func TestR3AdaptersBridgeAndRegionDialerCoverage(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "app_r3.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-APP-R3-VAULT-KEY-TEST-ONLY")
	evBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = evBus.Close() })
	accSvc := accounts.NewService(store, vault, evBus, core.Settings{Mode: core.ModeLive})
	tunnels := colab.NewTunnelManager()
	t.Cleanup(func() { tunnels.CloseAll() })
	bridge := newColabRuntimeBridge(store, vault, accSvc, tunnels)

	// 1. 覆盖 parseRFC3339Flexible 四种输入格式。
	if ts, ok := parseRFC3339Flexible("2026-12-10T01:02:03.123456Z"); !ok || ts.Year() != 2026 {
		t.Fatalf("RFC3339Nano 解析失败: ok=%v ts=%v", ok, ts)
	}
	if ts, ok := parseRFC3339Flexible("2026-12-10T01:02:03+08:00"); !ok || ts.Location() != time.UTC {
		t.Fatalf("带时区 RFC3339 转 UTC 失败: ok=%v ts=%v", ok, ts)
	}
	if ts, ok := parseRFC3339Flexible("2026-12-10T01:02:03Z"); !ok || ts.Second() != 3 {
		t.Fatalf("紧凑 UTC Z 格式解析失败: ok=%v ts=%v", ok, ts)
	}
	if _, ok := parseRFC3339Flexible("not-a-timestamp"); ok {
		t.Fatal("非法时间字符串不应解析成功")
	}

	// 2. 覆盖 probeColabTelemetryQuick 卫语句与失败保护。
	if got := bridge.probeColabTelemetryQuick(ctx, colab.TunnelConnectOptions{}); got != nil {
		t.Fatalf("空 TunnelConnectOptions 应返回 nil，实际 %+v", got)
	}
	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if got := bridge.probeColabTelemetryQuick(cancelCtx, colab.TunnelConnectOptions{
		NodeID:     "n-cancel",
		ProxyURL:   "https://127.0.0.1:1",
		ProxyToken: "FAKE-TOK-TEST-ONLY",
	}); got != nil {
		t.Fatalf("已取消上下文探测应安全返回 nil，实际 %+v", got)
	}

	// 3. 覆盖 Release 桥接（演练直通 + 实机缺参返回 ErrStopNotVerified）。
	if ok, rErr := bridge.Release(ctx, racer.ReleaseRequest{RuntimeID: "n-sim", Mode: string(core.ModeSimulation)}); rErr != nil || !ok {
		t.Fatalf("演练态 Release 预期 true,nil 实际 ok=%v err=%v", ok, rErr)
	}
	if _, rErr := bridge.Release(ctx, racer.ReleaseRequest{RuntimeID: "n-live", Mode: string(core.ModeLive)}); !errors.Is(rErr, pool.ErrStopNotVerified) {
		t.Fatalf("实机态缺账号与端点 Release 预期 ErrStopNotVerified 实际 %v", rErr)
	}

	// 4. 覆盖 ScanRemoteAssignments 与 refreshNodeProxyToken 缺账号报错分支。
	if _, sErr := bridge.ScanRemoteAssignments(ctx, "acc-missing"); sErr == nil {
		t.Fatal("不存在账号 ScanRemoteAssignments 必须返回错误")
	}
	if _, _, _, refErr := bridge.refreshNodeProxyToken(ctx, "n-1", "acc-missing", "ep-1"); refErr == nil {
		t.Fatal("不存在账号 refreshNodeProxyToken 必须返回错误")
	}

	// 5. 覆盖 proxyRegionAdapter.PickRegionDialer（直连与未知地区回退/报错）。
	proxySvc := proxies.NewService(store, vault)
	adapter := &proxyRegionAdapter{svc: proxySvc}
	dialFn, cand, dErr := adapter.PickRegionDialer(ctx, "DIRECT")
	if dErr != nil || dialFn == nil || cand == nil || !cand.IsDirect || cand.RegionCode != "DIRECT" {
		t.Fatalf("PickRegionDialer(DIRECT) 返回异常: cand=%+v err=%v", cand, dErr)
	}
	if cand.Close != nil {
		_ = cand.Close()
	}
	if _, _, missErr := adapter.PickRegionDialer(ctx, "AQ"); missErr == nil {
		t.Fatal("空代理库查询不存在地区 AQ 应返回错误")
	}
}
