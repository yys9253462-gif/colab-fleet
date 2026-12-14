package app

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
	"golang.org/x/crypto/ssh"
)

// TestV27SSHHostPinLifecycleAndNormalization 验证自有 SSH 主机指纹全生命周期闭环：
// 规范化键一致、防空串写库、兼容历史纯字符串格式、多算法变更提示、查询/重置、删节点引用保护及算法查表置顶握手。
func TestV27SSHHostPinLifecycleAndNormalization(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "ssh_pin_lifecycle.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	verifier := sshHostVerifier(store)

	// 1. 防御性校验：空存储、空主机、空指纹均直接拦截且不写入空占位行。
	if err := sshHostVerifier(nil)(ctx, "10.0.0.8:22", "SHA256:abc"); err == nil {
		t.Fatal("nil store 必须返回错误")
	}
	if err := verifier(ctx, "10.0.0.8:22", "   "); err == nil {
		t.Fatal("空指纹必须被拦截")
	}
	if pin, err := GetSSHHostPin(ctx, store, "10.0.0.8", 22); err != nil || pin != nil {
		t.Fatalf("空指纹被拦截后绝不应写入占位记录: pin=%+v err=%v", pin, err)
	}

	// 2. 首次握手写入（带 IPv6 展开形式与公钥算法上下文），等价写法可命中同一钉扎记录。
	ctxED := colab.WithSSHHostKeyType(ctx, ssh.KeyAlgoED25519)
	if err := verifier(ctxED, "[2001:0DB8:0000::1]:22", "SHA256:fp-ed25519-v1"); err != nil {
		t.Fatalf("首次钉扎 IPv6 主机指纹失败: %v", err)
	}
	if err := verifier(ctxED, "[2001:db8::1]:22", "SHA256:fp-ed25519-v1"); err != nil {
		t.Fatalf("等价规范化 IPv6 写法应命中同一指纹: %v", err)
	}
	pin, err := GetSSHHostPin(ctx, store, "2001:db8::1", 22)
	if err != nil || pin == nil {
		t.Fatalf("GetSSHHostPin 查询失败: pin=%+v err=%v", pin, err)
	}
	if pin.Host != "[2001:db8::1]:22" || pin.Fingerprint != "SHA256:fp-ed25519-v1" || pin.KeyType != ssh.KeyAlgoED25519 || pin.PinnedAt == "" {
		t.Fatalf("GetSSHHostPin 返回字段不完整: %+v", pin)
	}

	// 3. 多算法漂移报错必须明确指出已钉扎算法与本次协商算法并给出重置指引。
	ctxEC := colab.WithSSHHostKeyType(ctx, ssh.KeyAlgoECDSA256)
	mismatchErr := verifier(ctxEC, "[2001:db8::1]:22", "SHA256:fp-ecdsa-v2")
	if mismatchErr == nil || !strings.Contains(mismatchErr.Error(), ssh.KeyAlgoED25519) || !strings.Contains(mismatchErr.Error(), ssh.KeyAlgoECDSA256) {
		t.Fatalf("多算法变更错误应包含新旧算法说明与重置指引，实际: %v", mismatchErr)
	}

	// 4. ResetSSHHostPin 显式重置后可重新完成首次信任钉扎，重复重置返回 false。
	deleted, err := ResetSSHHostPin(ctx, store, "[2001:db8::1]", 22)
	if err != nil || !deleted {
		t.Fatalf("ResetSSHHostPin 应成功删除已有指纹: deleted=%v err=%v", deleted, err)
	}
	if pinAfter, err := GetSSHHostPin(ctx, store, "2001:db8::1", 22); err != nil || pinAfter != nil {
		t.Fatalf("重置后 GetSSHHostPin 应返回 nil: pin=%+v err=%v", pinAfter, err)
	}
	if deletedAgain, err := ResetSSHHostPin(ctx, store, "2001:db8::1", 22); err != nil || deletedAgain {
		t.Fatalf("重复重置不存在指纹应返回 (false, nil): deleted=%v err=%v", deletedAgain, err)
	}
	if err := verifier(ctxEC, "[2001:db8::1]:22", "SHA256:fp-ecdsa-v2"); err != nil {
		t.Fatalf("重置后应允许新指纹完成首次信任钉扎: %v", err)
	}

	// 5. DeleteSSHHostPinForHost 删节点联动保护：仍有其他 SSH 节点指向同目标时保留共享指纹，无引用后彻底清除。
	now := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, status, ssh_host, ssh_port, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('ssh-keep-ref', '共享主机备节点', 'ssh', 'RTX-4090', 'running', '[2001:0db8::1]', 22, 'live', ?, ?, ?)`, now, now, now)
	if err != nil {
		t.Fatalf("写入共享主机引用节点失败: %v", err)
	}
	if removed, err := DeleteSSHHostPinForHost(ctx, store, "2001:db8::1", 22); err != nil || removed {
		t.Fatalf("仍有其他节点引用同一主机时不应误删共享指纹: removed=%v err=%v", removed, err)
	}
	if stillPin, err := GetSSHHostPin(ctx, store, "2001:db8::1", 22); err != nil || stillPin == nil {
		t.Fatalf("共享主机指纹应继续保留: pin=%+v err=%v", stillPin, err)
	}
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id = 'ssh-keep-ref'`); err != nil {
		t.Fatal(err)
	}
	if removed, err := DeleteSSHHostPinForHost(ctx, store, "2001:db8::1", 22); err != nil || !removed {
		t.Fatalf("最后一台引用节点删除后应清理对应指纹: removed=%v err=%v", removed, err)
	}
	if gonePin, err := GetSSHHostPin(ctx, store, "2001:db8::1", 22); err != nil || gonePin != nil {
		t.Fatalf("清理后指纹应不存在: pin=%+v err=%v", gonePin, err)
	}

	// 6. 向后兼容旧版纯 JSON 字符串格式记录。
	legacyTarget := "legacy-gpu.internal:22"
	legacyVal, _ := json.Marshal("SHA256:legacy-string-pin")
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
		sshHostPinSettingKey(legacyTarget), string(legacyVal), now); err != nil {
		t.Fatal(err)
	}
	if err := verifier(ctx, legacyTarget, "SHA256:legacy-string-pin"); err != nil {
		t.Fatalf("旧版纯字符串指纹应完全兼容放行: %v", err)
	}
	if err := verifier(ctx, legacyTarget, "SHA256:tampered"); err == nil {
		t.Fatal("旧版纯字符串指纹遭篡改时必须拦截")
	}

	// 7. 端到端联调 SSHHostKeyAlgorithmLookup + TunnelManager 对双密钥服务器稳定协商历史已钉扎算法。
	_, edPriv, _ := ed25519.GenerateKey(rand.Reader)
	edSigner, _ := ssh.NewSignerFromKey(edPriv)
	ecPriv, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	ecSigner, _ := ssh.NewSignerFromKey(ecPriv)

	srvCfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == "gpuops" && string(pass) == "FAKE-PIN-LOOP-PASS-TEST-ONLY" {
				return &ssh.Permissions{}, nil
			}
			return nil, errors.New("denied")
		},
	}
	srvCfg.AddHostKey(edSigner)
	srvCfg.AddHostKey(ecSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		for {
			rc, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				sc, chans, reqs, sErr := ssh.NewServerConn(raw, srvCfg)
				if sErr != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					_ = nc.Reject(ssh.UnknownChannelType, "probe only")
				}
			}(rc)
		}
	}()
	srvPort := ln.Addr().(*net.TCPAddr).Port
	// 预先将 ECDSA 指纹钉扎到数据库，验证即使服务端也提供 ED25519，握手仍按历史算法置顶成功通过。
	targetStr, _ := colab.NormalizeSSHHostTarget("127.0.0.1", srvPort)
	if err := verifier(colab.WithSSHHostKeyType(ctx, ssh.KeyAlgoECDSA256), targetStr, ssh.FingerprintSHA256(ecSigner.PublicKey())); err != nil {
		t.Fatalf("预钉扎 ECDSA 指纹失败: %v", err)
	}
	if algo := SSHHostKeyAlgorithmLookup(store)(ctx, targetStr); algo != ssh.KeyAlgoECDSA256 {
		t.Fatalf("SSHHostKeyAlgorithmLookup 返回算法异常: got=%q want=%q", algo, ssh.KeyAlgoECDSA256)
	}
	mgr := colab.NewTunnelManager()
	mgr.SetAllowLoopbackSSHForTest(true)
	mgr.VerifyHost = verifier
	mgr.PreferredHostKeyAlgorithm = SSHHostKeyAlgorithmLookup(store)
	t.Cleanup(func() { mgr.CloseAll() })
	if err := mgr.ProbeSSHReachable(ctx, colab.SSHDirectOptions{
		NodeID:     "node-e2e-pin",
		Host:       "127.0.0.1",
		Port:       srvPort,
		User:       "gpuops",
		AuthType:   "password",
		Credential: "FAKE-PIN-LOOP-PASS-TEST-ONLY",
	}); err != nil {
		t.Fatalf("按历史钉扎 ECDSA 算法重连双密钥服务器失败: %v", err)
	}
}

// TestV27LoadTunnelOptsProxyRefreshWindowAndErrors 验证：
// 1) loadTunnelOpts 按「账号专属代理 > 系统默认代理」填充 OutboundProxyURL；
// 2) 提前 6 分钟主动刷新消除 5 分 01 秒 ~ 5 分 20 秒真空窗；
// 3) 非 PublicV1Beta 模式下刷新令牌失败不再静默吞错；
// 4) PublicV1Beta 冷启遥测超时放宽至 25 秒，热隧道与传统隧道保持 8 秒；
// 5) confirmedAssignment 兼容端点首尾空白与大小写差异。
func TestV27LoadTunnelOptsProxyRefreshWindowAndErrors(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "tunnel_opts_v27.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-TUNNEL-OPTS-KEY-TEST-ONLY")
	evBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = evBus.Close() })
	accSvc := accounts.NewService(store, vault, evBus, core.Settings{Mode: core.ModeLive})
	tunnels := colab.NewTunnelManager()
	t.Cleanup(func() { tunnels.CloseAll() })
	bridge := newColabRuntimeBridge(store, vault, accSvc, tunnels)

	now := core.UTCNowISO()
	sysProxy := "http://sys-u:FAKE-SYS-PASS-TEST-ONLY@198.51.100.10:8080"
	accProxy := "http://acc-u:FAKE-ACC-PASS-TEST-ONLY@198.51.100.20:8080"
	sysEnc, _ := vault.Encrypt(sysProxy)
	sysJSON, _ := json.Marshal(sysEnc)
	accEnc, _ := vault.Encrypt(accProxy)
	tokEnc, _ := vault.Encrypt("FAKE-RUNTIME-PROXY-TOKEN-TEST-ONLY")

	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('default_proxy_encrypted', ?, ?)`,
		string(sysJSON), now); err != nil {
		t.Fatal(err)
	}
	// 账号 A 无专属代理（应回退系统默认代理），账号 B 有专属代理（应优先使用专属代理）。
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, role, status, proxy_encrypted, created_at, updated_at)
		VALUES
		  ('acc-sys', '系统代理号', 'sys@example.invalid', 'compute', 'active', '', ?, ?),
		  ('acc-own', '专属代理号', 'own@example.invalid', 'compute', 'active', ?, ?, ?)`,
		now, now, accEnc, now, now)
	if err != nil {
		t.Fatal(err)
	}

	// 距离过期 20 分钟（不触发刷新）的两个节点，校验 OutboundProxyURL 优先级。
	farExpiry := time.Now().UTC().Add(20 * time.Minute).Format("2006-01-02T15:04:05Z")
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, account_id, source_type, gpu_type, status, colab_endpoint, proxy_url, proxy_token_encrypted, proxy_token_expires_at, mode, last_heartbeat_at, created_at, updated_at)
		VALUES
		  ('node-sys-proxy', '系统代理卡', 'acc-sys', 'colab', 'L4-24GB', 'running', 'ep-sys', 'https://sys.colab.invalid', ?, ?, 'live', ?, ?, ?),
		  ('node-own-proxy', '专属代理卡', 'acc-own', 'colab', 'L4-24GB', 'running', 'ep-own', 'https://own.colab.invalid', ?, ?, 'live', ?, ?, ?)`,
		tokEnc, farExpiry, now, now, now, tokEnc, farExpiry, now, now, now)
	if err != nil {
		t.Fatal(err)
	}

	optsSys, src, err := bridge.loadTunnelOpts(ctx, "node-sys-proxy", false)
	if err != nil || src != "colab" || optsSys.OutboundProxyURL != sysProxy {
		t.Fatalf("账号无专属代理时 loadTunnelOpts 必须回退系统默认代理: opts=%+v err=%v", optsSys, err)
	}
	optsOwn, src, err := bridge.loadTunnelOpts(ctx, "node-own-proxy", false)
	if err != nil || src != "colab" || optsOwn.OutboundProxyURL != accProxy {
		t.Fatalf("账号有专属代理时 loadTunnelOpts 必须优先采用专属代理: opts=%+v err=%v", optsOwn, err)
	}

	// 验证 6 分钟主动刷新窗口与非 PublicV1Beta 不再静默吞错：
	// 把剩余时间设为 5 分 10 秒（恰好落在原 5 分钟刷新线与 5 分 20 秒 CLI 强拒线之间的真空窗！），
	// 因账号无有效 OAuth 凭据，触发刷新后会明确返回错误，既实证已提前刷新又实证非 PublicV1Beta 绝不静默吞错。
	vacuumExpiry := time.Now().UTC().Add(5*time.Minute + 10*time.Second).Format("2006-01-02T15:04:05Z")
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, account_id, source_type, gpu_type, status, colab_endpoint, proxy_url, proxy_token_encrypted, proxy_token_expires_at, mode, last_heartbeat_at, created_at, updated_at)
		VALUES
		  ('node-vacuum-legacy', '临期传统卡', 'acc-sys', 'colab', 'T4-16GB', 'running', 'ep-vac', 'https://vac.colab.invalid', ?, ?, 'live', ?, ?, ?),
		  ('node-empty-legacy', '空令牌传统卡', 'acc-sys', 'colab', 'T4-16GB', 'running', 'ep-empty', 'https://empty.colab.invalid', '', ?, 'live', ?, ?, ?)`,
		tokEnc, vacuumExpiry, now, now, now, farExpiry, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := bridge.loadTunnelOpts(ctx, "node-vacuum-legacy", false); err == nil {
		t.Fatal("剩余 5 分 10 秒处于 6 分钟提前刷新线内，必须触发刷新并在失败时返回错误（不能停在 5 分钟漏刷或静默吞错）")
	}
	if _, _, err := bridge.loadTunnelOpts(ctx, "node-empty-legacy", false); err == nil {
		t.Fatal("非 PublicV1Beta 节点缺失代理令牌刷新失败时绝不能静默吞错")
	}

	// 验证超过 6 分钟（如 7 分钟）不会误触发提前刷新。
	safeExpiry := time.Now().UTC().Add(7 * time.Minute).Format("2006-01-02T15:04:05Z")
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET proxy_token_expires_at = ? WHERE id = 'node-vacuum-legacy'`, safeExpiry); err != nil {
		t.Fatal(err)
	}
	if safeOpts, _, err := bridge.loadTunnelOpts(ctx, "node-vacuum-legacy", false); err != nil || safeOpts.ProxyToken != "FAKE-RUNTIME-PROXY-TOKEN-TEST-ONLY" {
		t.Fatalf("剩余 7 分钟有效令牌不应误触发刷新: opts=%+v err=%v", safeOpts, err)
	}

	// 验证 PublicV1Beta 与原生 CLI 冷启遥测超时放宽至 25 秒，热隧道与传统隧道保持 8 秒。
	if got := colabTelemetryTimeout(colab.TunnelConnectOptions{PublicV1Beta: true}, false); got != 25*time.Second {
		t.Fatalf("PublicV1Beta 首次冷启遥测超时期望 25s，实际 %v", got)
	}
	if got := colabTelemetryTimeout(colab.TunnelConnectOptions{PublicV1Beta: true}, true); got != 8*time.Second {
		t.Fatalf("PublicV1Beta 已有存活隧道时遥测超时期望 8s，实际 %v", got)
	}
	if got := colabTelemetryTimeout(colab.TunnelConnectOptions{CLIProfile: &colab.CLIProfile{}}, false); got != 25*time.Second {
		t.Fatalf("原生 CLI 首次冷启遥测超时期望 25s，实际 %v", got)
	}
	if got := colabTelemetryTimeout(colab.TunnelConnectOptions{PublicV1Beta: false}, false); got != 8*time.Second {
		t.Fatalf("传统 WebSocket 隧道遥测超时期望 8s，实际 %v", got)
	}

	// 验证 confirmedAssignment 对端点首尾空白与大小写不敏感。
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tun/m/assignments" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"assignments": []map[string]string{{"endpoint": "  M-S-CaseEp  ", "accelerator": "G4"}},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	cli, err := colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
	if err != nil {
		t.Fatal(err)
	}
	found, err := confirmedAssignment(ctx, cli, "fixture", " m-s-caseep ")
	if err != nil || found == nil {
		t.Fatalf("confirmedAssignment 应兼容端点空白与大小写差异: found=%+v err=%v", found, err)
	}

	// 验证 countingWriter 精确计数以支撑流式下载未写字节时允许重试、写出后禁止重复写入。
	var dst bytes.Buffer
	cw := &countingWriter{dst: &dst}
	if cw.written != 0 {
		t.Fatal("初始写入字节数应为 0")
	}
	n, err := cw.Write([]byte("hello"))
	if err != nil || n != 5 || cw.written != 5 || dst.String() != "hello" {
		t.Fatalf("countingWriter 统计异常: n=%d written=%d buf=%q err=%v", n, cw.written, dst.String(), err)
	}

	// 验证 PingKeepAlive 构造隧道参数补齐账号/系统出口代理，并真实经由该出口代理向远端发起 CONNECT 握手。
	var proxyHitCount atomic.Int32
	var proxySeenTarget atomic.Value
	mockProxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHitCount.Add(1)
		proxySeenTarget.Store(r.Method + " " + r.Host)
		http.Error(w, "test proxy intercept", http.StatusBadGateway)
	}))
	defer mockProxy.Close()

	// 非官方来源必须在 CONNECT 前拒绝。实际握手仅指向本地测试端点。
	if _, err := colab.BuildSSHWSURL("https://runtime-keepalive.colab.invalid", "fixture"); err == nil {
		t.Fatal("非官方运行时来源未被拦截")
	}
	localRuntime := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("隧道绕过专属代理直连运行时") }))
	defer localRuntime.Close()
	liveProxyEnc, _ := vault.Encrypt(mockProxy.URL)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET proxy_encrypted = ? WHERE id = 'acc-own'`, liveProxyEnc); err != nil {
		t.Fatal(err)
	}
	kaOpts, kaExp, kaErr := bridge.buildKeepAliveTunnelOpts(ctx, "node-own-proxy", "acc-own", false, &colab.ListedAssignment{
		Endpoint: "ep-own",
		RuntimeProxyInfo: colab.RuntimeProxyInfo{
			URL:                   localRuntime.URL,
			Token:                 "FAKE-KA-TOK-TEST-ONLY",
			TokenExpiresInSeconds: 3600,
		},
	})
	if kaErr != nil || kaOpts.OutboundProxyURL != mockProxy.URL || kaExp == "" {
		t.Fatalf("PingKeepAlive 构造的隧道选项未透传账号专属代理: opts=%+v exp=%q err=%v", kaOpts, kaExp, kaErr)
	}
	kaOpts.HandshakeTimeout = 2 * time.Second
	_, _ = tunnels.ExecCommand(ctx, kaOpts, "echo probe")
	if proxyHitCount.Load() < 1 {
		t.Fatal("PingKeepAlive 数据面隧道未走配置的账号出口代理")
	}
	if seen, _ := proxySeenTarget.Load().(string); seen != "CONNECT "+localRuntime.Listener.Addr().String() {
		t.Fatalf("出口代理收到的目标地址不符预期: %q", seen)
	}

	// 验证 execNodeIO 在流式下载遇到 401/ErrTunnelAuth 且尚未吐出任何字节时触发路由清理与刷新重试（且严格受 timeout 约束）。
	var authHits atomic.Int32
	ws401 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/colab/ssh" {
			authHits.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.NotFound(w, r)
	}))
	defer ws401.Close()

	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, account_id, source_type, gpu_type, status, colab_endpoint, proxy_url, proxy_token_encrypted, proxy_token_expires_at, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-dl-retry', '流式下载重试卡', 'acc-sys', 'colab', 'T4-16GB', 'running', 'ep-dl', ?, ?, ?, 'live', ?, ?, ?)`,
		ws401.URL, tokEnc, farExpiry, now, now, now); err != nil {
		t.Fatal(err)
	}
	// 清空系统默认代理避免本地 127.0.0.1 测试服务器被发往不可达假代理。
	if _, err := store.SQL.ExecContext(ctx, `DELETE FROM system_settings WHERE key = 'default_proxy_encrypted'`); err != nil {
		t.Fatal(err)
	}
	bridge.routeCache.put("cache-dl-test", "node-dl-retry", resolvedRoute{sourceType: "colab", remotePort: 8000})
	var dlBuf bytes.Buffer
	_, _, _, dlErr := bridge.execNodeIO(ctx, "node-dl-retry", "cat '/content/nexus_train/a.bin'", 2*time.Second, nil, &dlBuf)
	if dlErr == nil || !errors.Is(dlErr, colab.ErrTunnelAuth) || !strings.Contains(dlErr.Error(), "刷新运行时代理令牌失败") {
		t.Fatalf("流式下载 0 字节遇 ErrTunnelAuth 应触发令牌刷新重试并透出错误链，实际: %v", dlErr)
	}
	if _, stillCached := bridge.routeCache.get("cache-dl-test"); stillCached {
		t.Fatal("遇 ErrTunnelAuth 失效时必须先清空 routeCache 中对应节点缓存")
	}
	if authHits.Load() < 1 {
		t.Fatal("预期至少触达一次测试 WebSocket 端点返回 401")
	}
}

// TestV27ProxyRegionAdapterEvictAndAutoRebuild 验证抢卡拨号器池：
// 1) 按节点编号主动驱逐关闭旧实例并按新代数重建；
// 2) 未触发主动驱逐、底层拨号器已被订阅刷新静默关闭时自动感知僵尸并单次重建；
// 3) 节点已停用/删除后重建失败不再死循环卡在已关闭报错；
// 4) 并发撞击失效拨号器单飞重建，且任务 Close 后零活跃泄漏、不再重建。
func TestV27ProxyRegionAdapterEvictAndAutoRebuild(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "racer_adapter_evict.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-RACER-ADAPTER-KEY-TEST-ONLY")
	now := core.UTCNowISO()
	subEnc, _ := vault.Encrypt("https://sub.example.invalid/feed")
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, enabled, created_at, updated_at)
		VALUES ('sub-racer-1', '测试订阅', 'url', ?, 1, ?, ?)`, subEnc, now, now)
	if err != nil {
		t.Fatal(err)
	}
	cfgEnc, _ := vault.EncryptJSON(proxycore.NodeConfig{Protocol: "socks", Server: "203.0.113.55", Port: 1080})
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, config_encrypted, enabled, latency_ms, last_test_ok, created_at, updated_at)
		VALUES ('pn-evict-1', 'sub-racer-1', '美国测试节点', 'socks', 'US', '美国', '🇺🇸', 1, ?, 1, 35, 1, ?, ?)`,
		cfgEnc, now, now)
	if err != nil {
		t.Fatal(err)
	}

	proxySvc := proxies.NewService(store, vault)
	adapter := NewProxyRegionAdapter(proxySvc)

	var (
		mu          sync.Mutex
		openCalls   int
		dialHits    = make(map[int]int)
		zombieGen   = make(map[int]bool)
		disableNode bool
	)
	adapter.openNodeOverride = func(_ context.Context, nodeID string) (*proxies.RegionDialer, error) {
		mu.Lock()
		defer mu.Unlock()
		if disableNode {
			return nil, proxies.ErrNoAvailableNode
		}
		openCalls++
		gen := openCalls
		rd := &proxies.RegionDialer{
			NodeID: nodeID,
			DialContext: func(_ context.Context, _, _ string) (net.Conn, error) {
				mu.Lock()
				isZombie := zombieGen[gen]
				if !isZombie {
					dialHits[gen]++
				}
				mu.Unlock()
				if isZombie {
					if gen%2 == 0 {
						return nil, proxycore.ErrDialerClosed
					}
					return nil, errors.New("代理拨号器已关闭")
				}
				a, b := net.Pipe()
				_ = b.Close()
				return a, nil
			},
		}
		return rd, nil
	}

	slots, err := adapter.ResolveRegionSlots(ctx, []string{"US"}, false)
	if err != nil || len(slots) != 1 || len(slots[0].Candidates) != 1 {
		t.Fatalf("ResolveRegionSlots 返回异常: slots=%+v err=%v", slots, err)
	}
	cand := slots[0].Candidates[0]
	if cand.OpenDialer == nil {
		t.Fatal("期望按需懒建连 OpenDialer 非空")
	}

	dialFn, closeFn, err := cand.OpenDialer(ctx)
	if err != nil {
		t.Fatalf("懒打开拨号器失败: %v", err)
	}
	if got := adapter.ActiveDialerCount("pn-evict-1"); got != 1 {
		t.Fatalf("活跃托管拨号器计数期望 1，实际 %d", got)
	}

	// 1. 第 1 代拨号成功。
	c1, err := dialFn(ctx, "tcp", "colab.research.google.com:443")
	if err != nil {
		t.Fatalf("第 1 代拨号失败: %v", err)
	}
	_ = c1.Close()

	// 2. 主动按节点 ID 驱逐 -> 应关闭旧实例并推进代数，下一次拨号自动重建第 2 代实例。
	if evicted := adapter.EvictProxyNodes("pn-evict-1"); evicted != 1 {
		t.Fatalf("主动驱逐期望关闭 1 个活跃拨号器，实际 %d", evicted)
	}
	c2, err := dialFn(ctx, "tcp", "colab.research.google.com:443")
	if err != nil {
		t.Fatalf("主动驱逐后自动重建第 2 代拨号失败: %v", err)
	}
	_ = c2.Close()

	// 3. 模拟订阅同步在未调用主动驱逐的情况下直接关闭底层拨号器（僵尸态），单次拨号应自动感知并透明重建到第 3 代。
	mu.Lock()
	zombieGen[2] = true
	mu.Unlock()
	c3, err := dialFn(ctx, "tcp", "colab.research.google.com:443")
	if err != nil {
		t.Fatalf("僵尸拨号器自动探测并重建第 3 代失败: %v", err)
	}
	_ = c3.Close()

	// 4. 并发 8 协程同时撞击失效的第 3 代拨号器，应单飞合并仅触发 1 次重建（第 4 代）。
	mu.Lock()
	zombieGen[3] = true
	beforeOpen := openCalls
	mu.Unlock()
	var wg sync.WaitGroup
	var concurrentErrs atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			conn, dErr := dialFn(ctx, "tcp", "colab.research.google.com:443")
			if dErr != nil {
				concurrentErrs.Add(1)
				return
			}
			_ = conn.Close()
		}()
	}
	wg.Wait()
	mu.Lock()
	afterOpen := openCalls
	mu.Unlock()
	if concurrentErrs.Load() != 0 || afterOpen-beforeOpen != 1 {
		t.Fatalf("并发失效重建期望 0 错误且仅单飞重建 1 次，实际 errs=%d rebuilds=%d", concurrentErrs.Load(), afterOpen-beforeOpen)
	}

	// 4.5 验证代理池侧推进节点代数（InvalidateLocalNodes）即使未显式调 EvictProxyNodes 也能触发自动重建。
	mu.Lock()
	beforeSvcGenOpen := openCalls
	mu.Unlock()
	proxySvc.InvalidateLocalNodes("pn-evict-1")
	cSvcGen, err := dialFn(ctx, "tcp", "colab.research.google.com:443")
	if err != nil {
		t.Fatalf("代理池代数递增后自动重建失败: %v", err)
	}
	_ = cSvcGen.Close()
	mu.Lock()
	afterSvcGenOpen := openCalls
	mu.Unlock()
	if afterSvcGenOpen-beforeSvcGenOpen != 1 {
		t.Fatalf("代理池代数递增后应自动重建 1 次，实际新增 %d 次 (svcGen=%d curGen=%d before=%d after=%d)",
			afterSvcGenOpen-beforeSvcGenOpen, proxySvc.DialerGeneration("pn-evict-1"), adapter.currentGen("pn-evict-1"), beforeSvcGenOpen, afterSvcGenOpen)
	}

	// 5. 模拟节点被停用/删除后主动驱逐，重建必须返回 ErrNoAvailableNode 而非循环报“已关闭”。
	mu.Lock()
	disableNode = true
	mu.Unlock()
	adapter.EvictProxyNodes("pn-evict-1")
	if _, err := dialFn(ctx, "tcp", "colab.research.google.com:443"); !errors.Is(err, proxies.ErrNoAvailableNode) {
		t.Fatalf("节点停用后应透出 ErrNoAvailableNode 触发热切备胎，实际: %v", err)
	}

	// 6. 任务结束 Close 后注销句柄归零，且后续误调绝不偷偷重建泄漏。
	mu.Lock()
	disableNode = false
	finalOpens := openCalls
	mu.Unlock()
	if err := closeFn(); err != nil {
		t.Fatalf("关闭托管拨号器失败: %v", err)
	}
	if got := adapter.ActiveDialerCount("pn-evict-1"); got != 0 {
		t.Fatalf("关闭后活跃托管拨号器计数应归零，实际 %d", got)
	}
	if _, err := dialFn(ctx, "tcp", "colab.research.google.com:443"); !errors.Is(err, errManagedDialerOwnerClosed) {
		t.Fatalf("任务已关闭后拨号应返回关闭错误，实际: %v", err)
	}
	mu.Lock()
	leakedOpens := openCalls - finalOpens
	mu.Unlock()
	if leakedOpens != 0 {
		t.Fatalf("任务关闭后绝不应触发新拨号器重建，实际新增 %d 次", leakedOpens)
	}
}
