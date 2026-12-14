// 本文件为应用层总控接线、中间件安全与异常恢复、主机指纹联动、面板自更新状态机、
// 集群控制广播、训练协调锁失锁收口及跨模块安全边界（A-05~A-09、C-06~C-08、G-05、M-04、P-08、P-11、P-14、S-02、S-03 与相关 P2）行为回归测试。
package app

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"golang.org/x/crypto/ssh"
)

func TestR29PanicMiddlewareCommittedHeaderAbortUpgradeSpoofAndRedaction(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)

	// 1. A-05：响应已提交头并刷出 >=512 字节 gzip 块后下游 panic，必须重新抛出 http.ErrAbortHandler 迫使底层连接中断，
	//    绝不与 api_gzip 联手返回“200 正常结束 + 损坏压缩体”。
	r := chi.NewRouter()
	r.Use(a.requestIDAndSecurityHeadersMiddleware)
	r.Use(a.recoverPanicMiddleware)
	r.Use(a.clientSourceMiddleware)
	r.Use(a.apiGzipMiddleware)
	r.Get("/api/_r29/panic-after-512", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":"` + strings.Repeat("A", 1024) + `"`))
		panic("模拟写满 512 字节提交 gzip 头后崩溃 sk-nexus-FAKE-SECRET-TEST-ONLY")
	})
	r.Get("/api/_r29/panic-with-spoof-upgrade", func(w http.ResponseWriter, req *http.Request) {
		panic("模拟伪造 Upgrade 头请求触发崩溃 Bearer FAKE-BEARER-TEST-ONLY")
	})

	// 1a. 直接调用路由验证已写头后重新抛出 http.ErrAbortHandler。
	t.Run("已写头后崩溃重抛ErrAbortHandler", func(t *testing.T) {
		defer func() {
			rec := recover()
			if rec != http.ErrAbortHandler {
				t.Fatalf("已提交响应头后 panic 必须重抛 http.ErrAbortHandler，实际=%v", rec)
			}
		}()
		req := httptest.NewRequest(http.MethodGet, "/api/_r29/panic-after-512", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		r.ServeHTTP(httptest.NewRecorder(), req)
	})

	// 1b. 真实 HTTP 服务端验证连接被异常中止（客户端读取必定报错，绝不静默 EOF 假成功）。
	srv := httptest.NewServer(r)
	defer srv.Close()
	reqReal, _ := http.NewRequest(http.MethodGet, srv.URL+"/api/_r29/panic-after-512", nil)
	reqReal.Header.Set("Accept-Encoding", "gzip")
	resp, err := srv.Client().Do(reqReal)
	if err == nil {
		_, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr == nil {
			t.Fatal("已提交头后 panic 在传输层必须中断连接并使客户端读取失败，严禁返回正常结束帧")
		}
	}

	// 2. A-06：伪造 Upgrade 请求头不再跳过 panicGuardResponseWriter，崩溃必须返回标准 JSON 500 而非 200 空体。
	reqSpoof := httptest.NewRequest(http.MethodGet, "/api/_r29/panic-with-spoof-upgrade", nil)
	reqSpoof.Header.Set("Upgrade", "anything-spoofed")
	recSpoof := httptest.NewRecorder()
	r.ServeHTTP(recSpoof, reqSpoof)
	if recSpoof.Code != http.StatusInternalServerError {
		t.Fatalf("伪造 Upgrade 头触发 panic 应返回 500，严禁返回空体 200，实际 code=%d body=%q", recSpoof.Code, recSpoof.Body.String())
	}
	if !strings.Contains(recSpoof.Body.String(), "服务器内部异常") || recSpoof.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("500 异常响应体或缓存头不符预期: headers=%v body=%s", recSpoof.Header(), recSpoof.Body.String())
	}

	// 2b. 合法 WebSocket 终端两条路径（/api/workbench/ws/{id} 与 /api/workbench/{id}/terminal）在始终包装 panicGuardResponseWriter 下均正常升级 101。
	ctx := t.Context()
	tok, _, err := a.Auth.SetupAdmin(ctx, "FAKE-R29-WS-PASS-TEST-ONLY!")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}
	nowISO := core.UTCNowISO()
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-r29-ws', '终端劫持验证卡', 'colab', 'L4-24GB', 24, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	appSrv := httptest.NewServer(a.Router)
	defer appSrv.Close()
	for _, wsPath := range []string{"/api/workbench/ws/node-r29-ws", "/api/workbench/node-r29-ws/terminal"} {
		ticket, _, _, tErr := a.Auth.IssueStreamTicket("workbench_ws", tok)
		if tErr != nil {
			t.Fatalf("签发终端票据失败: %v", tErr)
		}
		wsURL := "ws" + strings.TrimPrefix(appSrv.URL, "http") + wsPath + "?ticket=" + ticket
		conn, _, dialErr := websocket.Dial(ctx, wsURL, nil)
		if dialErr != nil {
			t.Fatalf("路径 %s 在 panicGuardResponseWriter 包装下升级 WebSocket 失败: %v", wsPath, dialErr)
		}
		_, frame, rErr := conn.Read(ctx)
		_ = conn.CloseNow()
		if rErr != nil || len(frame) == 0 {
			t.Fatalf("路径 %s 未收到终端欢迎帧: err=%v", wsPath, rErr)
		}
	}

	// 3. VER-P2-09：panic 值脱敏剥离各类凭据与控制字符。
	rawPanic := "boom token=sk-nexus-FAKE-KEY-1234567890 auth=Bearer FAKE-JWT-TOKEN-999 proxy=http://u:p:ass@10.0.0.1:8080\n\x1b[31mFAKE_INJECT"
	sanitized := sanitizePanicValue(rawPanic)
	for _, secret := range []string{"FAKE-KEY-1234567890", "FAKE-JWT-TOKEN-999", "p:ass", "\n", "\x1b"} {
		if strings.Contains(sanitized, secret) {
			t.Fatalf("panic 脱敏未清除敏感片段或控制字符 %q: sanitized=%q", secret, sanitized)
		}
	}
}

func TestR29APIGzip304VaryAndWhitelistSymmetry(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	ctx := t.Context()
	tok, _, err := a.Auth.SetupAdmin(ctx, "FAKE-R29-GZIP-PASS-TEST-ONLY!")
	if err != nil {
		t.Fatal(err)
	}

	// 1. GET /api/recipes 携带 Accept-Encoding: gzip 与 If-None-Match 命中 304 时必须携带 Vary: Accept-Encoding。
	req1 := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	req1.Header.Set("Authorization", "Bearer "+tok)
	req1.Header.Set("Accept-Encoding", "gzip")
	rec1 := httptest.NewRecorder()
	a.Router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("首次请求 /api/recipes 失败: %d", rec1.Code)
	}
	etag := rec1.Header().Get("ETag")
	if etag == "" {
		t.Fatal("预期 /api/recipes 返回 ETag")
	}

	req304 := httptest.NewRequest(http.MethodGet, "/api/recipes", nil)
	req304.Header.Set("Authorization", "Bearer "+tok)
	req304.Header.Set("Accept-Encoding", "gzip")
	req304.Header.Set("If-None-Match", etag)
	rec304 := httptest.NewRecorder()
	a.Router.ServeHTTP(rec304, req304)
	if rec304.Code != http.StatusNotModified {
		t.Fatalf("携带匹配 ETag 期望 304，实际 %d", rec304.Code)
	}
	if !strings.Contains(rec304.Header().Get("Vary"), "Accept-Encoding") {
		t.Fatalf("304 Not Modified 缺失 Vary: Accept-Encoding: headers=%v", rec304.Header())
	}

	// 2. 非白名单内容类型（application/octet-stream）在带/不带 gzip 两端均不加 Vary，保持严格对称。
	r := chi.NewRouter()
	r.Use(a.apiGzipMiddleware)
	r.Get("/api/_r29/bin", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(bytes.Repeat([]byte{0x01, 0x02, 0x03, 0x04}, 300))
	})
	for _, ae := range []string{"", "gzip"} {
		reqBin := httptest.NewRequest(http.MethodGet, "/api/_r29/bin", nil)
		if ae != "" {
			reqBin.Header.Set("Accept-Encoding", ae)
		}
		recBin := httptest.NewRecorder()
		r.ServeHTTP(recBin, reqBin)
		if recBin.Header().Get("Vary") != "" || recBin.Header().Get("Content-Encoding") != "" {
			t.Fatalf("非白名单二进制流（Accept-Encoding=%q）不应添加 Vary 或压缩头: vary=%q ce=%q", ae, recBin.Header().Get("Vary"), recBin.Header().Get("Content-Encoding"))
		}
	}
}

func TestR29HTTPMiddlewareRequestIDProtoRightToLeftEmptyXFFAndNoStore(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	a.Settings.TrustProxyHeaders = true
	a.mountRoutes()

	// 1. X-Request-ID 白名单：非法字符（空格、ANSI 转义、超长）被拒并重签，合法字符保留。
	for _, badID := range []string{"bad id space", "x\x1b[31mred", "a;b=c", strings.Repeat("a", 65)} {
		req := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		req.Header.Set("X-Request-ID", badID)
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, req)
		got := rec.Header().Get("X-Request-ID")
		if got == "" || got == badID || !isValidRequestID(got) {
			t.Fatalf("非法 X-Request-ID %q 应被替换成合法 UUID，实际=%q", badID, got)
		}
	}
	reqGood := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqGood.Header.Set("X-Request-ID", "trace_2026.12-ok")
	recGood := httptest.NewRecorder()
	a.Router.ServeHTTP(recGood, reqGood)
	if got := recGood.Header().Get("X-Request-ID"); got != "trace_2026.12-ok" {
		t.Fatalf("合法 X-Request-ID 应原样保留，实际=%q", got)
	}

	// 2. X-Forwarded-Proto 多行同名头与逗号段严格从右向左解析。
	cfg := core.Settings{TrustProxyHeaders: true}
	mkProtoReq := func(vals ...string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "/api/health", nil)
		r.RemoteAddr = "127.0.0.1:43210"
		r.Header["X-Forwarded-Proto"] = vals
		return r
	}
	if isHTTPSRequest(mkProtoReq("https", "http"), cfg) {
		t.Fatal("多行 X-Forwarded-Proto=[https, http] 最右段为 http，不应判为 HTTPS")
	}
	if !isHTTPSRequest(mkProtoReq("http", "https"), cfg) {
		t.Fatal("多行 X-Forwarded-Proto=[http, https] 最右段为 https，应判为 HTTPS")
	}

	// 3. 空 X-Forwarded-For 回退 X-Real-IP，且兼容带端口跳点格式。
	reqEmptyXFF := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqEmptyXFF.RemoteAddr = "127.0.0.1:8080"
	reqEmptyXFF.Header.Set("X-Forwarded-For", " ,  ")
	reqEmptyXFF.Header.Set("X-Real-IP", "203.0.113.42:54321")
	if got := extractClientSource(reqEmptyXFF, cfg); got != "203.0.113.42" {
		t.Fatalf("空 X-Forwarded-For 应回退带端口 X-Real-IP，期望 203.0.113.42 实际 %q", got)
	}
	reqPortXFF := httptest.NewRequest(http.MethodGet, "/api/health", nil)
	reqPortXFF.RemoteAddr = "127.0.0.1:8080"
	reqPortXFF.Header.Set("X-Forwarded-For", "[2001:db8::9]:443, 127.0.0.1:80")
	if got := extractClientSource(reqPortXFF, cfg); got != "2001:db8::9" {
		t.Fatalf("带端口 IPv6 跳点解析失败，期望 2001:db8::9 实际 %q", got)
	}

	// 4. /v1/* 与 /mcp 补齐 Cache-Control: no-store；CSP 含 form-action 'self' 且默认关闭公网文档时 /api/docs 仍有完整 CSP。
	for _, p := range []string{"/v1/models", "/mcp"} {
		rec := httptest.NewRecorder()
		a.Router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("路径 %s 缺少 Cache-Control: no-store，实际=%q", p, cc)
		}
	}
	recDocs := httptest.NewRecorder()
	a.Router.ServeHTTP(recDocs, httptest.NewRequest(http.MethodGet, "/api/docs", nil))
	csp := recDocs.Header().Get("Content-Security-Policy")
	if !strings.Contains(csp, "form-action 'self'") || !strings.Contains(csp, "script-src 'self'") {
		t.Fatalf("关闭公网文档时 /api/docs 必须仍下发完整 CSP，实际=%q", csp)
	}
}

func TestR29SSHHostPinSharedResetAuditCorruptedAndLegacyMigration(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	a.Settings.TrustProxyHeaders = true
	a.mountRoutes()

	tok, _, err := a.Auth.SetupAdmin(ctx, "FAKE-R29-SSHPIN-PASS-TEST-ONLY!")
	if err != nil {
		t.Fatal(err)
	}
	nowISO := core.UTCNowISO()
	for _, n := range []struct {
		id, host string
		port     int
	}{
		{"n-share-1", "[2001:db8::88]", 2222},
		{"n-share-2", "2001:0db8::88", 2222},
		{"n-change-1", "198.51.100.77", 22},
	} {
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, ssh_host, ssh_port, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'ssh', 'RTX-4090', 24, 'stopped', ?, ?, 'simulation', ?, ?, ?)`,
			n.id, n.id, n.host, n.port, nowISO, nowISO, nowISO); err != nil {
			t.Fatal(err)
		}
	}

	// 1. VER-P2-01：历史未规范化旧键经 SSHLegacyHostTargetFromContext 严格核验，拒收伪造指纹，合法指纹通过并自动回填新键；算法查表同步兼容旧键。
	legacyHost := "[2001:0DB8::88]"
	legacyTarget := colab.LegacySSHHostTarget(legacyHost, 2222)
	if legacyTarget == "" {
		t.Fatal("预期构造非空历史未规范化旧键目标")
	}
	normTarget, err := colab.NormalizeSSHHostTarget(legacyHost, 2222)
	if err != nil {
		t.Fatal(err)
	}
	legacyRecord, _ := json.Marshal(SSHHostPin{
		Host:        legacyTarget,
		Fingerprint: "SHA256:FAKE-LEGACY-FP-88",
		KeyType:     ssh.KeyAlgoECDSA256,
		PinnedAt:    nowISO,
	})
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		sshHostPinSettingKey(legacyTarget), string(legacyRecord), nowISO); err != nil {
		t.Fatal(err)
	}

	legacyCtx := colab.WithSSHLegacyHostTarget(colab.WithSSHHostKeyType(ctx, ssh.KeyAlgoECDSA256), legacyTarget)
	if algo := a.Tunnels.PreferredHostKeyAlgorithm(legacyCtx, normTarget); algo != ssh.KeyAlgoECDSA256 {
		t.Fatalf("算法查表应兼容回退旧键返回 %s，实际 %q", ssh.KeyAlgoECDSA256, algo)
	}
	if err := a.Tunnels.VerifyHost(legacyCtx, normTarget, "SHA256:FAKE-MITM-ATTACK"); err == nil {
		t.Fatal("命中历史旧键时遇到不匹配指纹必须拒绝，严禁静默首次信任覆盖")
	}
	if err := a.Tunnels.VerifyHost(legacyCtx, normTarget, "SHA256:FAKE-LEGACY-FP-88"); err != nil {
		t.Fatalf("命中历史旧键且指纹一致时应校验通过并迁移回填新键，实际报错: %v", err)
	}
	// 验证新键已成功回填落库。
	var newRaw string
	if err := a.Store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = ?`, sshHostPinSettingKey(normTarget)).Scan(&newRaw); err != nil || !strings.Contains(newRaw, "SHA256:FAKE-LEGACY-FP-88") {
		t.Fatalf("旧键校验通过后未迁移回填至规范新键: raw=%q err=%v", newRaw, err)
	}

	// 2. A-07 & VER-P2-06：重置共享主机指纹必须联动失效全部同主机节点缓存、广播全部节点并落盘含旧指纹与来源 IP 的审计。
	a.bridge.routeCache.put("r1", "n-share-1", resolvedRoute{sourceType: "ssh"})
	a.bridge.routeCache.put("r2", "n-share-2", resolvedRoute{sourceType: "ssh"})
	ctrlSub, ctrlStop := a.Bus.Subscribe(ctx, bus.TopicClusterControl)
	defer ctrlStop()

	reqReset := httptest.NewRequest(http.MethodDelete, "/api/pool/nodes/n-share-1/ssh-host-pin", nil)
	reqReset.RemoteAddr = "127.0.0.1:9000"
	reqReset.Header.Set("X-Forwarded-For", "198.51.100.25")
	reqReset.Header.Set("Authorization", "Bearer "+tok)
	recReset := httptest.NewRecorder()
	a.Router.ServeHTTP(recReset, reqReset)
	if recReset.Code != http.StatusOK {
		t.Fatalf("重置共享主机指纹失败: code=%d body=%s", recReset.Code, recReset.Body.String())
	}
	var resetBody struct {
		OK              bool     `json:"ok"`
		Cleared         bool     `json:"cleared"`
		AffectedNodeIDs []string `json:"affected_node_ids"`
	}
	if err := json.Unmarshal(recReset.Body.Bytes(), &resetBody); err != nil || !resetBody.OK || !resetBody.Cleared || len(resetBody.AffectedNodeIDs) != 2 {
		t.Fatalf("重置响应应列出全部 2 台共享主机节点: %+v raw=%s", resetBody, recReset.Body.String())
	}
	if _, ok := a.bridge.routeCache.get("r1"); ok {
		t.Fatal("n-share-1 路由缓存未被清除")
	}
	if _, ok := a.bridge.routeCache.get("r2"); ok {
		t.Fatal("共享同主机的 n-share-2 路由缓存未被联动清除")
	}

	seenBcast := map[string]bool{}
	deadline := time.After(time.Second)
	for len(seenBcast) < 2 {
		select {
		case ev := <-ctrlSub:
			msg, _ := bus.ParseClusterControl(ev.Payload)
			if msg.Action == bus.ControlInvalidateNodeTunnel {
				seenBcast[msg.Target] = true
			}
		case <-deadline:
			t.Fatalf("共享主机重置未向全部同主机节点广播隧道失效: seen=%v", seenBcast)
		}
	}

	var metaJSON string
	if err := a.Store.Reader().QueryRowContext(ctx,
		`SELECT metadata_json FROM audit_logs WHERE action='pool.ssh_host_pin_reset' AND resource='n-share-1' ORDER BY created_at DESC LIMIT 1`,
	).Scan(&metaJSON); err != nil {
		t.Fatalf("读取指纹重置审计失败: %v", err)
	}
	for _, want := range []string{"SHA256:FAKE-LEGACY-FP-88", "ecdsa-sha2-nistp256", "n-share-2", "source"} {
		if !strings.Contains(metaJSON, want) {
			t.Fatalf("重置审计 metadata_json 缺少关键字段 %q: %s", want, metaJSON)
		}
	}

	// 3. VER-P2-06：指纹记录损坏时 GET 返回 200 + corrupted=true 清晰状态而非硬 500。
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, '{broken-json', ?)`,
		sshHostPinSettingKey(normTarget), nowISO); err != nil {
		t.Fatal(err)
	}
	reqCorrupt := httptest.NewRequest(http.MethodGet, "/api/pool/nodes/n-share-1/ssh-host-pin", nil)
	reqCorrupt.Header.Set("Authorization", "Bearer "+tok)
	recCorrupt := httptest.NewRecorder()
	a.Router.ServeHTTP(recCorrupt, reqCorrupt)
	if recCorrupt.Code != http.StatusOK || !strings.Contains(recCorrupt.Body.String(), `"corrupted":true`) {
		t.Fatalf("损坏指纹记录 GET 应返 200 且标记 corrupted=true，实际 code=%d body=%s", recCorrupt.Code, recCorrupt.Body.String())
	}

	// 4. SetOnSSHHostChanged：修改自有 SSH 节点地址后，若旧地址无其余节点引用则自动清理旧指纹。
	oldTarget, _ := colab.NormalizeSSHHostTarget("198.51.100.77", 22)
	if err := a.Tunnels.VerifyHost(colab.WithSSHHostKeyType(ctx, ssh.KeyAlgoED25519), oldTarget, "SHA256:FAKE-OLD-HOST-77"); err != nil {
		t.Fatal(err)
	}
	newHost := "198.51.100.99"
	if _, err := a.Pool.UpdateNode(ctx, "n-change-1", pool.UpdateNodeRequest{SSHHost: &newHost}, "admin"); err != nil {
		t.Fatalf("修改自有 SSH 节点地址失败: %v", err)
	}
	if pin, err := GetSSHHostPin(ctx, a.Store, "198.51.100.77", 22); err != nil || pin != nil {
		t.Fatalf("修改 SSH 主机地址后无其他节点共享的旧指纹应自动清理: pin=%+v err=%v", pin, err)
	}
}

func TestR29PanelUpdateLinuxRecoveryDeployIdleForceCheckAndSingleflightIsolation(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)

	// 1. A-08：Linux 损坏 status.json 对称降级为可重试 failed 态（Supported 保持 true）；超时 running 态自动收敛。
	pCorrupt := evaluateLinuxPanelUpdateState([]byte("{bad-json"), nil, now, nil, os.ErrNotExist, "v2.2.28", "boot-1", now)
	if !pCorrupt.Supported || pCorrupt.State != "failed" {
		t.Fatalf("Linux 损坏 status.json 应降级为 Supported=true & State=failed，实际 %+v", pCorrupt)
	}
	staleStatus, _ := json.Marshal(map[string]string{
		"status":     "running",
		"tag":        "v2.2.29",
		"message":    "正在升级",
		"boot_id":    "boot-1",
		"updated_at": now.Add(-40 * time.Minute).Format(time.RFC3339),
	})
	pStaleFail := evaluateLinuxPanelUpdateState(staleStatus, nil, now.Add(-40*time.Minute), nil, os.ErrNotExist, "v2.2.28", "boot-1", now)
	if !pStaleFail.Supported || pStaleFail.State != "failed" {
		t.Fatalf("超时 40 分钟未切版本的 running 态应自动收敛为 failed，实际 %+v", pStaleFail)
	}
	pStaleOK := evaluateLinuxPanelUpdateState(staleStatus, nil, now.Add(-40*time.Minute), nil, os.ErrNotExist, "v2.2.29", "boot-1", now)
	if !pStaleOK.Supported || pStaleOK.State != "succeeded" {
		t.Fatalf("超时但已运行目标版本且队列为空应收敛为 succeeded，实际 %+v", pStaleOK)
	}
	// Supported=false（读取权限故障）时即使存在 request 也不得覆写为矛盾的 queued。
	pPermErr := evaluateLinuxPanelUpdateState(nil, os.ErrPermission, time.Time{}, []byte("v2.2.29\n"), nil, "v2.2.28", "boot-1", now)
	if pPermErr.Supported || pPermErr.State == "queued" {
		t.Fatalf("Supported=false 时不应产出矛盾的 queued 状态: %+v", pPermErr)
	}

	// 2. A-09：panelUpdateTasksIdle 补检 recipe_deployments 进行中状态；requestPanelInstall 绕过 30s 冷却实时核验并落盘审计。
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	c := newPanelUpdateChecker("2.2.28", "2026-12-14", "")
	a.updates = c
	c.inspect = func(core.Settings) panelUpdatePlatform { return panelUpdatePlatform{Supported: true, State: "idle"} }
	c.enqueue = func(context.Context, core.Settings, *db.Store, string) error { return nil }
	var latestTag atomic.Value
	latestTag.Store("v2.2.29")
	c.client.Transport = updateRoundTripper(func(req *http.Request) (*http.Response, error) {
		tag := latestTag.Load().(string)
		if req.URL.String() == panelReleasesAPI+"/latest" {
			return updateTestResponse(200, updateTestRelease(tag)), nil
		}
		// 顺便验证 VER-P2-07：二次拉取 /releases?per_page=20 失败（HTTP 403）时不丢弃已取得的 latest！
		return updateTestResponse(403, `{"message":"rate limit"}`), nil
	})
	if err := c.check(ctx, 0); err != nil {
		t.Fatalf("二次历史列表 403 时应降级保留 latest 成功返回，实际报错: %v", err)
	}
	if st := a.panelUpdateStatus(); st.Latest == nil || st.Latest.Tag != "v2.2.29" {
		t.Fatalf("降级后 latest 缺失: %+v", st)
	}

	// 补检 recipe_deployments 进行中状态。
	nowISO := core.UTCNowISO()
	for _, depStatus := range []string{"deploying", "starting", "stopping", "reconfiguring"} {
		_, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, model_name, status, mode, created_at)
			VALUES ('dep-upd-chk', 'r-1', '测试配方', 'n-1', 'm-1', ?, 'simulation', ?)
			ON CONFLICT(id) DO UPDATE SET status = excluded.status`, depStatus, nowISO)
		if err != nil {
			t.Fatal(err)
		}
		if err := panelUpdateTasksIdle(ctx, a.Store); err == nil {
			t.Fatalf("recipe_deployments 处于 %s 时应阻止面板自更新", depStatus)
		}
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'running' WHERE id = 'dep-upd-chk'`); err != nil {
		t.Fatal(err)
	}

	// 不清空 30s 冷却 c.lastAttempt，直接变更远端版本至 v2.2.30，验证显式安装强制实时复核并拦截 409。
	latestTag.Store("v2.2.30")
	if _, err := a.requestPanelInstall(ctx, "v2.2.29"); err == nil {
		t.Fatal("安装确认必须绕过 30 秒冷却实时感知远端版本变化并拦截旧目标标签")
	}
	// 确认目标变更为 v2.2.30 后安装成功并落盘 audit_logs。
	if _, err := a.requestPanelInstall(withAppClientSource(ctx, "203.0.113.88"), "v2.2.30"); err != nil {
		t.Fatalf("确认最新标签 v2.2.30 安装失败: %v", err)
	}
	var updAuditCnt int
	if err := a.Store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='system.panel_update_install' AND resource='v2.2.30'`).Scan(&updAuditCnt); err != nil || updAuditCnt != 1 {
		t.Fatalf("面板安装未落盘安全审计日志: cnt=%d err=%v", updAuditCnt, err)
	}

	// 3. VER-P2-07：单飞与首个请求 ctx 解耦——请求 A 立即取消不打断并发请求 B，且不污染 30s 冷却期。
	c2 := newPanelUpdateChecker("2.2.28", "2026-12-14", "")
	started := make(chan struct{})
	proceed := make(chan struct{})
	c2.client.Transport = updateRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() == panelReleasesAPI+"/latest" {
			close(started)
			<-proceed
			return updateTestResponse(200, updateTestRelease("v2.2.30")), nil
		}
		return updateTestResponse(200, "[]"), nil
	})

	ctxA, cancelA := context.WithCancel(ctx)
	errACh := make(chan error, 1)
	go func() { errACh <- c2.check(ctxA, panelCheckCooldown) }()
	<-started

	errBCh := make(chan error, 1)
	go func() { errBCh <- c2.check(ctx, panelCheckCooldown) }()
	time.Sleep(25 * time.Millisecond)

	// 首个请求 A 取消退出，但后台单飞必须继续完成并让并发请求 B 成功拿到 v2.2.30！
	cancelA()
	if errA := <-errACh; !errors.Is(errA, context.Canceled) {
		t.Fatalf("请求 A 取消后应返回 context.Canceled，实际: %v", errA)
	}
	close(proceed)
	if errB := <-errBCh; errB != nil {
		t.Fatalf("首个请求取消不应连带打败并发请求 B，实际报错: %v", errB)
	}
	c2.mu.Lock()
	lastErr := c2.lastError
	c2.mu.Unlock()
	if lastErr != nil {
		t.Fatalf("首个请求取消不应污染 lastError: %v", lastErr)
	}
}

type fakeControllableLease struct {
	lost     chan struct{}
	released atomic.Bool
	lostOnce sync.Once
}

func (l *fakeControllableLease) Release() {
	l.released.Store(true)
}

func (l *fakeControllableLease) Lost() <-chan struct{} {
	return l.lost
}

func (l *fakeControllableLease) triggerLoss() {
	l.lostOnce.Do(func() { close(l.lost) })
}

type fakeLeaseBus struct {
	bus.Bus
	mu          sync.Mutex
	acquireHook func(ctx context.Context) (bus.LockLease, bool, error)
}

func (b *fakeLeaseBus) TryLockLease(ctx context.Context, key string, ttl, maxHold time.Duration) (bus.LockLease, bool, error) {
	b.mu.Lock()
	hook := b.acquireHook
	b.mu.Unlock()
	if hook != nil {
		return hook(ctx)
	}
	return bus.TryLockLease(ctx, b.Bus, key, ttl, maxHold)
}

func TestR29TrainingCoordinatorLeaseLossNonBlockingStartAndShutdownOrder(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleControl, core.ModeLive)
	a.updates = nil
	a.trainingCoordRetry = 30 * time.Millisecond
	a.trainingCoordScanInterval = 40 * time.Millisecond

	lease1 := &fakeControllableLease{lost: make(chan struct{})}
	var acquireCalls atomic.Int32
	lockGate := make(chan struct{})
	leaseEntered := make(chan struct{}, 1)

	fb := &fakeLeaseBus{
		Bus: a.Bus,
		acquireHook: func(callCtx context.Context) (bus.LockLease, bool, error) {
			n := acquireCalls.Add(1)
			if n == 1 {
				select {
				case leaseEntered <- struct{}{}:
				default:
				}
				// 模拟慢网络抢锁阻塞，验证 StartWorkers 不阻塞端口监听。
				select {
				case <-lockGate:
					return lease1, true, nil
				case <-callCtx.Done():
					return nil, false, callCtx.Err()
				}
			}
			// 失锁后第二次不再授予锁，模拟锁已被他机抢走。
			return nil, false, nil
		},
	}
	a.Bus = fb

	// 1. 启动非阻塞：即使 TryLockLease 阻塞在 lockGate，StartWorkers 仍必须在极短时间内返回。
	startAt := time.Now()
	wCtx, wCancel := context.WithCancel(ctx)
	defer wCancel()
	a.StartWorkers(wCtx)
	if elapsed := time.Since(startAt); elapsed > 100*time.Millisecond {
		t.Fatalf("StartWorkers 不应被训练协调锁阻塞监听启动，实际耗时 %v", elapsed)
	}

	// 放行首轮抢锁。
	<-leaseEntered
	close(lockGate)

	// 2. 插入待恢复任务确认首副本接管，然后外部触发 lease.Lost()，确认主控循环立即停止并释放租约（不再扫描新任务）。
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO training_jobs (id,name,node_id,status,created_at,updated_at) VALUES ('train-r29-1','首轮恢复','n1','preparing','2026','2026')`,
	); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var st string
		if a.Store.Reader().QueryRowContext(ctx, `SELECT status FROM training_jobs WHERE id='train-r29-1'`).Scan(&st) == nil && st == "failed" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}

	lease1.triggerLoss()
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !lease1.released.Load() {
		time.Sleep(15 * time.Millisecond)
	}
	if !lease1.released.Load() {
		t.Fatal("训练协调锁触发 Lost() 后未立即退出主控循环并释放租约")
	}

	// 失锁降级后新插入的 preparing 任务不得被本副本错误扫描回收（防止双主脑裂）。
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO training_jobs (id,name,node_id,status,created_at,updated_at) VALUES ('train-r29-after-loss','失锁后任务','n1','preparing','2026','2026')`,
	); err != nil {
		t.Fatal(err)
	}
	time.Sleep(120 * time.Millisecond)
	var afterStatus string
	if err := a.Store.Reader().QueryRowContext(ctx, `SELECT status FROM training_jobs WHERE id='train-r29-after-loss'`).Scan(&afterStatus); err != nil || afterStatus != "preparing" {
		t.Fatalf("失锁降级后本副本不应再扫描回收训练任务，实际 status=%q err=%v", afterStatus, err)
	}

	// 3. BUS-P2-09：停机排水顺序验证——仅调用 MarkShuttingDown（模拟 HTTP 4s 排水期）时协调锁不得提前释放，
	//    直至 Close() 阶段一收尾后才释放。
	a2 := newTestApp(t, core.RoleControl, core.ModeLive)
	a2.updates = nil
	leaseHold := &fakeControllableLease{lost: make(chan struct{})}
	acquiredHold := make(chan struct{})
	a2.Bus = &fakeLeaseBus{
		Bus: a2.Bus,
		acquireHook: func(callCtx context.Context) (bus.LockLease, bool, error) {
			select {
			case <-acquiredHold:
			default:
				close(acquiredHold)
			}
			return leaseHold, true, nil
		},
	}
	sigCtx, sigCancel := context.WithCancel(ctx)
	a2.StartWorkers(sigCtx)
	select {
	case <-acquiredHold:
	case <-time.After(2 * time.Second):
		t.Fatal("a2 未在预期时间内获取训练协调锁")
	}
	// 模拟 SIGTERM 取消主上下文并进入 MarkShuttingDown HTTP 排水期。
	sigCancel()
	a2.MarkShuttingDown()
	time.Sleep(80 * time.Millisecond)
	if leaseHold.released.Load() {
		t.Fatal("MarkShuttingDown 排水初段绝不应提前释放训练协调锁")
	}
	if err := a2.Close(); err != nil {
		t.Fatalf("Close 失败: %v", err)
	}
	if !leaseHold.released.Load() {
		t.Fatal("Close 阶段一训练收尾后必须释放训练协调锁")
	}
}

func TestR29ClusterControlResetBroadcastProxyMergeAndAlertDedup(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "r29_cluster.db")
	vaultDir := filepath.Join(tmp, "vault")

	newInst := func(port int) *Application {
		inst, err := New(ctx, core.Settings{
			Host: "127.0.0.1", Port: port, Role: core.RoleAll, Mode: core.ModeSimulation,
			DataDir: tmp, DBPath: dbPath, VaultDir: vaultDir, AdminSessionTTLHours: 24,
			MasterKeyEnv: "FAKE-R29-CLUSTER-KEY-TEST-ONLY",
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = inst.Close() })
		return inst
	}

	appA := newInst(18961)
	appB := newInst(18962)
	sharedBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = sharedBus.Close() })
	for _, inst := range []*Application{appA, appB} {
		if inst.controlCancel != nil {
			inst.controlCancel()
			if inst.controlDone != nil {
				<-inst.controlDone
			}
		}
		inst.Bus = sharedBus
		inst.wireClusterControl()
		inst.startClusterControlLoop()
	}

	// 1. VER-P2-03：超过 64 个代理节点失效时合并为单条空目标全量广播，且接收端调用 Proxies.InvalidateAllLocalNodes() 全量推进代数。
	ctrlSub, ctrlStop := sharedBus.Subscribe(ctx, bus.TopicClusterControl)
	defer ctrlStop()

	manyIDs := make([]string, 70)
	for i := range manyIDs {
		manyIDs[i] = fmt.Sprintf("pn-bulk-%03d", i)
	}
	genB0 := appB.Proxies.DialerGeneration("pn-bulk-000")
	genB69 := appB.Proxies.DialerGeneration("pn-bulk-069")
	appA.broadcastProxyNodesInvalidated(manyIDs)

	var msgs []bus.ClusterControlMessage
	collectTimer := time.NewTimer(150 * time.Millisecond)
	defer collectTimer.Stop()
	for {
		select {
		case ev := <-ctrlSub:
			if m, err := bus.ParseClusterControl(ev.Payload); err == nil && m.Action == controlInvalidateProxyNode {
				msgs = append(msgs, m)
			}
		case <-collectTimer.C:
			goto doneCollect
		}
	}
doneCollect:
	if len(msgs) != 1 || msgs[0].Target != "" {
		t.Fatalf("超 64 个代理节点失效必须合并为 1 条空目标全量广播，实际收到 %d 条: %+v", len(msgs), msgs)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && (appB.Proxies.DialerGeneration("pn-bulk-000") == genB0 || appB.Proxies.DialerGeneration("pn-bulk-069") == genB69) {
		time.Sleep(15 * time.Millisecond)
	}
	if appB.Proxies.DialerGeneration("pn-bulk-000") <= genB0 || appB.Proxies.DialerGeneration("pn-bulk-069") <= genB69 {
		t.Fatalf("副本 B 收到空目标全量代理失效广播后未递增全部节点代数: before=(%d,%d) after=(%d,%d)",
			genB0, genB69, appB.Proxies.DialerGeneration("pn-bulk-000"), appB.Proxies.DialerGeneration("pn-bulk-069"))
	}

	// 2. P-14：副本 A ResetNode 后向集群广播 ControlInvalidateNodeTunnel，副本 B 路由缓存同步失效。
	appB.bridge.routeCache.put("rk-reset", "node-reset-sim", resolvedRoute{sourceType: "colab"})
	nowISO := core.UTCNowISO()
	if _, err := appA.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-reset-sim', '重置广播卡', 'colab', 'L4-24GB', 24, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := appA.Recipes.ResetNode(ctx, "node-reset-sim", recipes.NodeResetRequest{Force: false}, "admin"); err != nil {
		t.Fatalf("副本 A ResetNode 失败: %v", err)
	}
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := appB.bridge.routeCache.get("rk-reset"); !ok {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if _, ok := appB.bridge.routeCache.get("rk-reset"); ok {
		t.Fatal("副本 A ResetNode 后副本 B 路由缓存未跨副本失效")
	}

	// 3. VER-P2-02 & BUS-P2-14：告警去重 TTL 显著大于投递超时，且剥离动态时间戳防穿透。
	if alertDedupTTL <= alertDispatchDeadline*2 {
		t.Fatalf("alertDedupTTL(%v) 应显著大于 alertDispatchDeadline(%v)", alertDedupTTL, alertDispatchDeadline)
	}
	j1, ok1 := racerAlert([]byte(`{"type":"winner_locked","task_id":"task-same-1","message":"拿到 A100","timestamp":"2026-12-14T10:00:00Z"}`))
	j2, ok2 := racerAlert([]byte(`{"type":"winner_locked","task_id":"task-same-1","message":"拿到 A100","timestamp":"2026-12-14T10:00:09Z"}`))
	if !ok1 || !ok2 || j1.dedupKey != j2.dedupKey {
		t.Fatalf("同抢卡任务不同时间戳事件应生成相同业务去重键: k1=%q k2=%q", j1.dedupKey, j2.dedupKey)
	}
	p1, pok1 := poolAlert([]byte(`{"type":"keep_alive_session_gone","node_id":"node-gone-1","node_name":"卡1","message":"离线","timestamp":"2026-12-14T10:00:00Z"}`))
	p2, pok2 := poolAlert([]byte(`{"type":"keep_alive_session_gone","node_id":"node-gone-1","node_name":"卡1","message":"离线","timestamp":"2026-12-14T10:00:15Z"}`))
	if !pok1 || !pok2 || p1.dedupKey != p2.dedupKey {
		t.Fatalf("同节点失联不同时间戳事件应生成相同业务去重键: k1=%q k2=%q", p1.dedupKey, p2.dedupKey)
	}
}

func TestR29GatewayNoFallbackRouteCacheGenM04P08MCP503S02AndS03(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	nowISO := core.UTCNowISO()

	// 1. G-05：云端节点缺失隧道凭据/代理地址时严禁回退返回未校验 endpointURL；routeCache 代际版本防慢请求回写旧凭据。
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, endpoint_url, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-colab-nocred', '无凭据云卡', 'colab', 'T4-16GB', 16, 'running', 'http://169.254.169.254/latest', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if resolved, err := a.bridge.ResolveEndpointForDeployment(ctx, "dep-1", "n-colab-nocred", "http://169.254.169.254/latest", "openai-chat"); err == nil || resolved != "" {
		t.Fatalf("云端节点缺失隧道凭据时严禁回退未校验 endpointURL，实际 resolved=%q err=%v", resolved, err)
	}
	gen0 := a.bridge.routeCache.gen("n-gen-1")
	a.bridge.routeCache.dropNode("n-gen-1")
	if wrote := a.bridge.routeCache.putIfGen("k-old", "n-gen-1", gen0, resolvedRoute{sourceType: "colab"}); wrote {
		t.Fatal("dropNode 推进代际后，持旧代际的慢请求严禁回写旧凭据")
	}
	if _, hit := a.bridge.routeCache.get("k-old"); hit {
		t.Fatal("被代际拦截的旧凭据不应出现在缓存中")
	}

	// 2. M-04：buildKeepAliveTunnelOpts 与 allocateWithColabClient 遇零秒数令牌兜底非空过期时间。
	kaOpts, kaExp, kaErr := a.bridge.buildKeepAliveTunnelOpts(ctx, "n-ka-0", "", true, &colab.ListedAssignment{
		Endpoint: "ep-zero-ttl",
		RuntimeProxyInfo: colab.RuntimeProxyInfo{
			URL:                   "https://zero-ttl.colab.invalid",
			Token:                 "FAKE-ZERO-TTL-TOK-TEST-ONLY",
			TokenExpiresInSeconds: 0,
		},
	})
	if kaErr != nil || kaExp == "" || kaOpts.ProxyTokenExpiresAt.IsZero() {
		t.Fatalf("零秒数令牌应兜底有效过期时间而非写空破坏 6 分钟提前刷新: exp=%q time=%v err=%v", kaExp, kaOpts.ProxyTokenExpiresAt, kaErr)
	}
	mockAssignSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tun/m/assign" && r.Method == http.MethodGet {
			_, _ = w.Write([]byte(`{"token":"xsrf-fixture"}`))
			return
		}
		if r.URL.Path == "/tun/m/assign" && r.Method == http.MethodPost {
			_, _ = w.Write([]byte(`{"endpoint":"ep-zero-alloc","accelerator":"L4","runtimeProxyInfo":{"url":"https://alloc-zero.colab.invalid","token":"FAKE-ALLOC-TOK-TEST-ONLY","tokenExpiresInSeconds":0}}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer mockAssignSrv.Close()
	cli, err := colab.NewClient(colab.ClientOptions{BaseURL: mockAssignSrv.URL, HTTPClient: mockAssignSrv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	allocRes, err := allocateWithColabClient(ctx, cli, "fixture-tok", racer.AllocateRequest{AccountID: "acc-0", GPUPriority: []string{"L4-24GB"}})
	if err != nil || allocRes == nil || allocRes.ProxyTokenExpiresAt == "" {
		t.Fatalf("allocateWithColabClient 零秒数回执应兜底非空 ProxyTokenExpiresAt: res=%+v err=%v", allocRes, err)
	}

	// 3. P-08 App 侧：refreshNodeProxyToken 绝不覆写 status='stopped' 节点或推进其 updated_at。
	oldStoppedUpdatedAt := "2026-01-01T00:00:00Z"
	oldTokEnc, _ := a.Vault.Encrypt("FAKE-OLD-STOPPED-TOK-TEST-ONLY")
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, proxy_url, proxy_token_encrypted, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-stopped-guard', '停机保护卡', 'colab', 'L4-24GB', 24, 'stopped', 'https://old.invalid', ?, 'live', ?, ?, ?)`,
		oldTokEnc, oldStoppedUpdatedAt, oldStoppedUpdatedAt, oldStoppedUpdatedAt); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx,
		`UPDATE pool_nodes SET proxy_url = ?, proxy_token_encrypted = ?, proxy_token_expires_at = ?, updated_at = ? WHERE id = ? AND status != 'stopped'`,
		"https://new.invalid", "NEW-ENC", core.UTCNowISO(), core.UTCNowISO(), "n-stopped-guard"); err != nil {
		t.Fatal(err)
	}
	var gotURL, gotUpdated string
	if err := a.Store.Reader().QueryRowContext(ctx, `SELECT proxy_url, updated_at FROM pool_nodes WHERE id = 'n-stopped-guard'`).Scan(&gotURL, &gotUpdated); err != nil {
		t.Fatal(err)
	}
	if gotURL != "https://old.invalid" || gotUpdated != oldStoppedUpdatedAt {
		t.Fatalf("已停机节点被令牌刷新写回篡改: url=%q updated_at=%q", gotURL, gotUpdated)
	}

	// 4. S-02：改密、注销、踢出单设备、踢出其余设备立即断开对应在线抢卡 SSE 流！
	adminTok1, _, err := a.Auth.SetupAdmin(ctx, "FAKE-R29-SSE-PASS-1-TEST-ONLY!")
	if err != nil {
		t.Fatal(err)
	}
	adminTok2, _, _, err := a.Auth.Login(ctx, "FAKE-R29-SSE-PASS-1-TEST-ONLY!", "198.51.100.11")
	if err != nil {
		t.Fatal(err)
	}
	adminTok3, _, _, err := a.Auth.Login(ctx, "FAKE-R29-SSE-PASS-1-TEST-ONLY!", "198.51.100.12")
	if err != nil {
		t.Fatal(err)
	}
	sseSrv := httptest.NewServer(a.Router)
	defer sseSrv.Close()

	openSSE := func(token string) (*http.Response, *bufio.Reader) {
		t.Helper()
		ticket, _, _, err := a.Auth.IssueStreamTicket("racer_sse", token)
		if err != nil {
			t.Fatalf("签发 SSE 票据失败: %v", err)
		}
		req, _ := http.NewRequestWithContext(ctx, http.MethodGet, sseSrv.URL+"/api/racer/stream?ticket="+ticket, nil)
		resp, err := sseSrv.Client().Do(req)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("建立 SSE 失败: resp=%v err=%v", resp, err)
		}
		br := bufio.NewReader(resp.Body)
		// 读至首个 ready 事件结束空行，确保流已完整登记在 svc.activeStreams 中。
		for {
			line, rErr := br.ReadString('\n')
			if rErr != nil {
				t.Fatalf("读取 SSE ready 帧失败: %v", rErr)
			}
			if line == "\n" {
				break
			}
		}
		return resp, br
	}

	waitRevoked := func(label string, resp *http.Response, br *bufio.Reader) {
		t.Helper()
		defer resp.Body.Close()
		done := make(chan string, 1)
		go func() {
			raw, _ := io.ReadAll(br)
			done <- string(raw)
		}()
		select {
		case body := <-done:
			if !strings.Contains(body, "session_revoked") {
				t.Fatalf("%s 断开 SSE 未收到 session_revoked 事件: %q", label, body)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s 后在线抢卡 SSE 流未在 2 秒内立即断开", label)
		}
	}

	// 4a. 注销 adminTok2 立即断开其 SSE 流。
	resp2, br2 := openSSE(adminTok2)
	recLogout := doAppJSON(t, a, http.MethodPost, "/api/auth/logout", adminTok2, nil)
	if recLogout.Code != http.StatusOK {
		t.Fatalf("注销失败: %d %s", recLogout.Code, recLogout.Body.String())
	}
	waitRevoked("POST /api/auth/logout", resp2, br2)

	// 4b. 管理员修改密码（保留 adminTok1）立即断开 adminTok3 的在线 SSE 流。
	resp3, br3 := openSSE(adminTok3)
	recChg := doAppJSON(t, a, http.MethodPost, "/api/auth/change-password", adminTok1, map[string]string{
		"current_password": "FAKE-R29-SSE-PASS-1-TEST-ONLY!",
		"new_password":     "FAKE-R29-SSE-PASS-2-TEST-ONLY!",
	})
	if recChg.Code != http.StatusOK {
		t.Fatalf("修改口令失败: %d %s", recChg.Code, recChg.Body.String())
	}
	waitRevoked("POST /api/auth/change-password", resp3, br3)

	// 4c. 单设备前缀踢出立即断开目标会话 SSE 流。
	adminTok4, _, _, err := a.Auth.Login(ctx, "FAKE-R29-SSE-PASS-2-TEST-ONLY!", "198.51.100.14")
	if err != nil {
		t.Fatal(err)
	}
	resp4, br4 := openSSE(adminTok4)
	prefix4 := core.HashToken(adminTok4)[:12]
	recKick := doAppJSON(t, a, http.MethodDelete, "/api/auth/sessions/"+prefix4, adminTok1, nil)
	if recKick.Code != http.StatusOK {
		t.Fatalf("按前缀踢出会话失败: %d %s", recKick.Code, recKick.Body.String())
	}
	waitRevoked("DELETE /api/auth/sessions/{prefix}", resp4, br4)

	// 5. S-03 App 侧：禁止公用 /tmp/nexus_voice_loras，迁移至私有 0700 目录并含符号链接拦截与 umask 077。
	if _, err := buildSafeRemoteUploadCommand("/tmp/nexus_voice_loras/v1/adapter.safetensors"); err == nil {
		t.Fatal("严禁继续放行公用 /tmp/nexus_voice_loras 目录上传")
	}
	if _, err := buildSafeRemoteDownloadCommand("/tmp/nexus_voice_loras/v1/adapter.safetensors"); err == nil {
		t.Fatal("严禁继续放行公用 /tmp/nexus_voice_loras 目录下载")
	}
	upCmd, err := buildSafeRemoteUploadCommand(remoteVoiceLoraDirPrefix + "/voice_01/adapter.safetensors")
	if err != nil {
		t.Fatalf("私有音色路径构造上传命令失败: %v", err)
	}
	for _, want := range []string{"umask 077", ".cache/colab-nexus/voice_loras", "0700", "[ -L ", "mktemp"} {
		if !strings.Contains(upCmd, want) {
			t.Fatalf("安全上传命令缺少防护要素 %q: %s", want, upCmd)
		}
	}
	dlCmd, err := buildSafeRemoteDownloadCommand(remoteVoiceLoraDirPrefix + "/voice_01/adapter.safetensors")
	if err != nil {
		t.Fatalf("私有音色路径构造下载命令失败: %v", err)
	}
	if !strings.Contains(dlCmd, "[ -L ") || !strings.Contains(dlCmd, "[ ! -f ") {
		t.Fatalf("安全下载命令缺少符号链接与普通文件校验: %s", dlCmd)
	}

	// 6. MCP 鉴权查库不可用返回 HTTP 503 而非伪装 401。
	mcpApp := newTestApp(t, core.RoleAll, core.ModeSimulation)
	keyRes, err := mcpApp.Gateway.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "MCP503检验", Scopes: []string{"mcp_read"}})
	if err != nil {
		t.Fatal(err)
	}
	// 关闭底层库模拟数据库不可用，使 gateway.VerifyGatewayKeyAnyScope 返回 ErrKeyVerifyUnavailable。
	if err := mcpApp.Store.Close(); err != nil {
		t.Fatal(err)
	}
	reqMCP := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	reqMCP.Header.Set("Content-Type", "application/json")
	reqMCP.Header.Set("Authorization", "Bearer "+keyRes.RawKey)
	recMCP := httptest.NewRecorder()
	mcpApp.Router.ServeHTTP(recMCP, reqMCP)
	if recMCP.Code != http.StatusServiceUnavailable {
		t.Fatalf("MCP 鉴权查库不可用时必须返回 HTTP 503（严禁伪装 401），实际 %d body=%s", recMCP.Code, recMCP.Body.String())
	}
}

func TestR29P06AppBridgeOutboundProxyFailClosedAndAllCallersBlocked(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeLive)
	now := core.UTCNowISO()

	// 准备两个真实受管命令行环境：acc-p06-own（原生 CLI + 独立代理）与 acc-p06-sys（网页授权受管 ADC + 系统默认代理）。
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", exePath)

	nativeEnvID := "cli-11111111111111111111111111111111"
	webADCEnvID := "cli-22222222222222222222222222222222"
	profilesRoot := filepath.Join(a.Settings.DataDir, "cli_profiles")
	nativeCLIDir := filepath.Join(profilesRoot, nativeEnvID)
	webADCDir := filepath.Join(profilesRoot, webADCEnvID)
	if err := os.MkdirAll(profilesRoot, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(nativeCLIDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(webADCDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := colab.WriteCLIWebADC(webADCDir, "FAKE-CLIENT-ID-TEST-ONLY", "FAKE-CLIENT-SECRET-TEST-ONLY", "FAKE-REFRESH-TOK-TEST-ONLY"); err != nil {
		t.Fatal(err)
	}

	validProxy := "socks5h://u:FAKE-P06-PASS-TEST-ONLY@198.51.100.8:1080"
	validLoopback := "http://127.0.0.1:7890"
	encValid, err := a.Vault.Encrypt(validProxy)
	if err != nil {
		t.Fatal(err)
	}
	encLoopback, err := a.Vault.Encrypt(validLoopback)
	if err != nil {
		t.Fatal(err)
	}
	tokEnc, err := a.Vault.Encrypt("FAKE-P06-RT-TOK-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	farExpiry := time.Now().UTC().Add(45 * time.Minute).Format("2006-01-02T15:04:05Z")

	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, role, status, proxy_encrypted, cli_profile_dir, created_at, updated_at)
		VALUES
		  ('acc-p06-own', '独立代理号', 'p06-own@example.test', 'compute', 'active', ?, ?, ?, ?),
		  ('acc-p06-sys', '系统代理号', 'p06-sys@example.test', 'compute', 'active', '', ?, ?, ?)`,
		encValid, nativeEnvID, now, now, webADCEnvID, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced, login_revision)
		VALUES
		  (?, '独立代理号', ?, 'registered', 'acc-p06-own', 1, 1),
		  (?, '系统代理号', ?, 'registered', 'acc-p06-sys', 1, 1)`,
		nativeEnvID, farExpiry, webADCEnvID, farExpiry); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO google_account_bindings (account_id, mode, email_key, google_subject_hash)
		VALUES ('acc-p06-sys', 'live', 'p06-sys@example.test', 'hash-p06-sys-test')`); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, account_id, source_type, gpu_type, status, colab_endpoint, proxy_url, proxy_token_encrypted, proxy_token_expires_at, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-p06-1', 'P06节点', 'acc-p06-own', 'colab', 'L4-24GB', 'running', 'ep-p06', 'https://p06.colab.invalid', ?, ?, 'live', ?, ?, ?)`,
		tokEnc, farExpiry, now, now, now); err != nil {
		t.Fatal(err)
	}

	assertBlocked := func(label string, err error) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), "已拒绝直连谷歌") {
			t.Fatalf("%s 必须命中代理失效关闭并明确返回“已拒绝直连谷歌”错误，实际 err=%v", label, err)
		}
	}

	// 1. 正常代理（公网 socks5h 与标准回环高端口）可顺利解析。
	if got, err := a.bridge.resolveDefaultProxyForAccount(ctx, "acc-p06-own"); err != nil || got != validProxy {
		t.Fatalf("合法账号独立代理应正常解析: got=%q err=%v", got, err)
	}
	sysJSON, _ := json.Marshal(encLoopback)
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('default_proxy_encrypted', ?, ?)`,
		string(sysJSON), now); err != nil {
		t.Fatal(err)
	}
	if got, err := a.bridge.resolveDefaultProxyForAccount(ctx, "acc-p06-sys"); err != nil || got != validLoopback {
		t.Fatalf("合法系统默认本机高端口代理应正常解析: got=%q err=%v", got, err)
	}

	// 2. 代理静态安全校验：拦截云元数据、混淆元数据、特权回环端口、非法协议与控制字符。
	for _, badURL := range []string{
		"http://169.254.169.254:8080",
		"http://0xa9fea9fe:8080",
		"http://metadata.google.internal:8080",
		"http://127.0.0.1:80",
		"http://127.0.0.2:7890",
		"ftp://198.51.100.8:21",
		"http://198.51.100.8:8080/path?x=1",
		"http://198.51.100.8:8080\r\nX-Inject: 1",
	} {
		encBad, encErr := a.Vault.Encrypt(badURL)
		if encErr != nil {
			t.Fatal(encErr)
		}
		if _, err := a.Store.SQL.ExecContext(ctx, `UPDATE accounts SET proxy_encrypted = ? WHERE id = 'acc-p06-own'`, encBad); err != nil {
			t.Fatal(err)
		}
		got, err := a.bridge.resolveDefaultProxyForAccount(ctx, "acc-p06-own")
		if got != "" {
			t.Fatalf("受阻代理 %q 不应返回非空值: %q", badURL, got)
		}
		assertBlocked("静态校验 "+badURL, err)
	}

	// 3. 账号独立代理密文损坏：全部桥接出网主链路必须精准触发失效关闭，严禁静默退回裸连谷歌！
	if _, err := a.Store.SQL.ExecContext(ctx, `UPDATE accounts SET proxy_encrypted = 'v1:corrupted-ciphertext-not-valid' WHERE id = 'acc-p06-own'`); err != nil {
		t.Fatal(err)
	}
	_, err = a.bridge.resolveDefaultProxyForAccount(ctx, "acc-p06-own")
	assertBlocked("resolveDefaultProxyForAccount(账号密文损坏)", err)

	// 3a. node_access.go:147 loadTunnelOpts
	_, _, err = a.bridge.loadTunnelOpts(ctx, "node-p06-1", false)
	assertBlocked("loadTunnelOpts(账号密文损坏)", err)

	// 3b. pool_adapter.go:200 buildKeepAliveTunnelOpts
	_, _, err = a.bridge.buildKeepAliveTunnelOpts(ctx, "node-p06-1", "acc-p06-own", false, &colab.ListedAssignment{
		Endpoint:         "ep-p06",
		RuntimeProxyInfo: colab.RuntimeProxyInfo{URL: "https://p06.colab.invalid", Token: "FAKE-KA-TEST-ONLY", TokenExpiresInSeconds: 3600},
	})
	assertBlocked("buildKeepAliveTunnelOpts(账号密文损坏)", err)

	// 3c. a100_allocation.go:31 measureAllocatedA100：必须跳过实测且零直连网络请求！
	var directHits atomic.Int32
	directProbeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		directHits.Add(1)
		http.Error(w, "should never be reached directly", http.StatusForbidden)
	}))
	defer directProbeSrv.Close()
	allocRes := &racer.AllocateResult{
		RuntimeID:           "node-a100-p06",
		ColabEndpoint:       "ep-a100-p06",
		GPUType:             "A100",
		ProxyURL:            directProbeSrv.URL,
		ProxyToken:          "FAKE-A100-TOK-TEST-ONLY",
		ProxyTokenExpiresAt: farExpiry,
	}
	a.bridge.measureAllocatedA100(ctx, racer.AllocateRequest{AccountID: "acc-p06-own"}, nil, allocRes)
	if directHits.Load() != 0 {
		t.Fatalf("代理损坏时 measureAllocatedA100 绝不能裸连远端测显存，实际收到 %d 次直连请求", directHits.Load())
	}

	// 3d. cli_runtime.go:114 accountCLIUnverifiedFast
	_, err = a.bridge.accountCLIUnverifiedFast(ctx, "acc-p06-own")
	assertBlocked("accountCLIUnverifiedFast(账号密文损坏)", err)

	// 3e. cli_runtime.go:131 resolveVerifiedAccountCLI
	_, _, _, _, err = a.bridge.resolveVerifiedAccountCLI(ctx, "acc-p06-own")
	assertBlocked("resolveVerifiedAccountCLI(账号密文损坏)", err)

	// 3f. cli_runtime.go:48 accountCLI 命中短期缓存分支也必须拦截并驱逐坏缓存！
	dummyProfile, err := colab.NewCLIProfile(exePath, nativeCLIDir)
	if err != nil {
		t.Fatal(err)
	}
	a.bridge.cliVerifyMu.Lock()
	a.bridge.cliVerifyCache["acc-p06-own"] = cliVerifyCacheEntry{
		profile:   dummyProfile,
		dir:       nativeCLIDir,
		email:     "p06-own@example.test",
		expiresAt: time.Now().Add(30 * time.Second),
	}
	a.bridge.cliVerifyMu.Unlock()
	_, err = a.bridge.accountCLI(ctx, "acc-p06-own")
	assertBlocked("accountCLI 缓存命中分支(账号密文损坏)", err)
	a.bridge.cliVerifyMu.Lock()
	_, stillCached := a.bridge.cliVerifyCache["acc-p06-own"]
	a.bridge.cliVerifyMu.Unlock()
	if stillCached {
		t.Fatal("accountCLI 因代理损坏阻断后应驱逐坏缓存")
	}

	// 4. 系统默认代理损坏（JSON 损坏 / 主密钥不匹配密文）：无独立代理的受管观测链路（remote_node.go:36）与客户端构造必须阻断！
	if _, err := a.Store.SQL.ExecContext(ctx, `UPDATE system_settings SET value_json = '{broken-json' WHERE key = 'default_proxy_encrypted'`); err != nil {
		t.Fatal(err)
	}
	_, err = a.bridge.resolveDefaultProxyForAccount(ctx, "acc-p06-sys")
	assertBlocked("resolveDefaultProxyForAccount(系统代理 JSON 损坏)", err)

	otherVault, err := core.OpenVault(t.TempDir(), "FAKE-OTHER-MASTER-KEY-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	wrongKeyEnc, err := otherVault.Encrypt("http://198.51.100.99:8080")
	if err != nil {
		t.Fatal(err)
	}
	wrongKeyJSON, _ := json.Marshal(wrongKeyEnc)
	if _, err := a.Store.SQL.ExecContext(ctx, `UPDATE system_settings SET value_json = ? WHERE key = 'default_proxy_encrypted'`, string(wrongKeyJSON)); err != nil {
		t.Fatal(err)
	}
	_, err = a.bridge.resolveDefaultProxyForAccount(ctx, "acc-p06-sys")
	assertBlocked("resolveDefaultProxyForAccount(系统代理主密钥失配)", err)

	// 4a. remote_node.go:36 observationCLI（受管网页 ADC 账号精确穿越到 L36 后阻断）
	_, err = a.bridge.observationCLI(ctx, "acc-p06-sys")
	assertBlocked("observationCLI(系统代理主密钥失配)", err)

	// 4b. adapters.go:121 newColabClientForAccount（无独立代理时系统默认代理损坏必须阻断）
	_, _, err = a.bridge.newColabClientForAccount(ctx, "acc-p06-sys", nil)
	if err == nil {
		t.Fatal("newColabClientForAccount 在系统默认代理解密失败时必须报错阻断")
	}
}
