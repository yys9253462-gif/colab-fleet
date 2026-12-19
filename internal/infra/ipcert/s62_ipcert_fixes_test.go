// 本文件为 S62 专题 5 回归测试：覆盖 R2-P1-2（Caddy 撤回失败向上透传、会话连接复用防反复锁毁 OS 线程、禁用重定向）、
// R1-P2-10/R2-P2-7（Docker 容器发现支持 [::]:80/443 与单容器退出降级容错）、
// R1-P2-12（443 诊断独立超时与区分超时/拒连/握手错）、R2-P2-7（证书最小剩余有效期 24h 与超 128 配置不截断）、
// R1-OPT-7（webroot 禁用 opt/colab-nexus）。
package ipcert

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"errors"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestS62CaddyClientReuseBlocksRedirectsAndReportsCleanupFailure 验证 Caddy 管理客户端禁重定向、
// 会话内复用连接减少 OS 线程重建，且正式签发撤回持续失败时不得静默吞错。
func TestS62CaddyClientReuseBlocksRedirectsAndReportsCleanupFailure(t *testing.T) {
	origDelay := caddyCleanupRetryDelay
	caddyCleanupRetryDelay = time.Millisecond
	t.Cleanup(func() { caddyCleanupRetryDelay = origDelay })

	// 1. 禁止跟随 307 重定向转发配置请求。
	var redirectedHit atomic.Bool
	evilDest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		redirectedHit.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer evilDest.Close()

	redirAdmin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, evilDest.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redirAdmin.Close()

	targetRedir := caddyTarget{label: "重定向测试", httpPort: "80", adminBase: redirAdmin.URL}
	if _, err := targetRedir.inspectServers(t.Context()); err == nil {
		t.Fatal("Caddy 管理接口返回 307 重定向时必须报错拒绝")
	}
	if redirectedHit.Load() {
		t.Fatal("Caddy 管理客户端跟随了 HTTP 重定向，存在配置转发风险")
	}

	// 2. 会话内复用连接：一次 inject + cleanup 含至少 3 次 HTTP 交互，复用长连接时建连次数应 <= 2（理想 1 次）。
	fcReuse := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":443"}},
	})
	var dialCount atomic.Int32
	adminAddr := fcReuse.admin.Listener.Addr().String()
	targetReuse := caddyTarget{
		label:     "连接复用测试",
		httpPort:  "80",
		adminBase: "http://" + adminAddr,
		dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			dialCount.Add(1)
			return new(net.Dialer).DialContext(ctx, network, adminAddr)
		},
	}
	cleanupReuse, err := targetReuse.inject(t.Context(), testIP, "tok-reuse-12345678", "proof-reuse")
	if err != nil {
		t.Fatalf("inject 失败：%v", err)
	}
	cleanupReuse()
	if got := dialCount.Load(); got > 2 {
		t.Fatalf("Caddy 协作会话未复用 Keep-Alive 连接（每次请求都重建/销毁 OS 线程）：dialCount=%d（期望 <= 2）", got)
	}

	// 3. 正式签发流程中若 Caddy 撤回持续失败，issue 绝不能静默返回 nil 错误掩盖共享反代配置残留。
	fcFail := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":443"}},
	})
	i, ca := mockIssuer(t, "")
	i.opts.Method = "caddy"
	i.caddyDiscover = func(ctx context.Context, ip string, _ []dockerContainerInfo) (*caddyBridge, error) {
		return discoverCaddyWithTargets(ctx, ip, []caddyTarget{{
			label:     "撤回失败测试 Caddy",
			httpPort:  "80",
			adminBase: fcFail.admin.URL,
		}}, []localSite{{httpAddr: fcFail.httpSrv.Listener.Addr().String()}})
	}
	ca.addr = fcFail.httpSrv.Listener.Addr().String()
	// 在 CA 验收挑战期间触发后续撤回全部报 500：借助包装 httpSrv 在正式 token 被验证时开启 failDeleteCount。
	origHandler := fcFail.httpSrv.Config.Handler
	fcFail.httpSrv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, testChallenge) {
			fcFail.mu.Lock()
			fcFail.failDeleteCount = 10
			fcFail.mu.Unlock()
		}
		origHandler.ServeHTTP(w, r)
	})
	dir := privateDir(t)
	_, issueErr := i.issue(t.Context(), testIP, dir, testKey(t))
	if issueErr == nil {
		t.Fatal("共享 Caddy 临时验证服务撤回持续失败时，issue 不得静默成功吞错，必须向上返回残留告警错误")
	}
}

// TestS62DockerDiscoveryIPv6DualStackAndPartialInspectResilience 验证支持 [::]:80/443 双栈与单容器退出降级容错。
func TestS62DockerDiscoveryIPv6DualStackAndPartialInspectResilience(t *testing.T) {
	idA := strings.Repeat("a", 64)
	idB := strings.Repeat("b", 64)

	t.Run("支持IPv6双栈[::]:80与[::]:443映射", func(t *testing.T) {
		pub := new(dockerPublication)
		roots := pub.discoverContainers(t.Context(), testIP, func(ctx context.Context, args ...string) ([]byte, error) {
			if args[5] == "ls" {
				return []byte(idA + " [::]:80->8080/tcp, [::]:443->8443/tcp\n"), nil
			}
			return []byte(`{"name":"/edge-v6","pid":23456,"ports":{"8080/tcp":[{"HostIp":"::","HostPort":"80"}]},"mounts":[{"Type":"bind","Source":"/srv/v6site/html","Destination":"/var/www/html"}]}`), nil
		}, func(string) bool { return true })
		if !pub.http || !pub.https {
			t.Fatalf("未识别 IPv6 双栈 [::]:80 / [::]:443 映射：http=%v https=%v", pub.http, pub.https)
		}
		if len(pub.httpTargets) != 1 || pub.httpTargets[0].ContainerPort != "8080" || len(roots) != 1 {
			t.Fatalf("IPv6 双栈容器发现不完整：targets=%+v roots=%v", pub.httpTargets, roots)
		}
	})

	t.Run("批量inspect因短命容器退出失败时自动降级逐容器容错", func(t *testing.T) {
		pub := new(dockerPublication)
		roots := pub.discoverContainers(t.Context(), testIP, func(ctx context.Context, args ...string) ([]byte, error) {
			if args[5] == "ls" {
				return []byte(idA + " 0.0.0.0:80->80/tcp\n" + idB + " 0.0.0.0:80->8080/tcp\n"), nil
			}
			// 批量 inspect 包含已退出的 idA，模拟 docker 返回非零退出码；单查 idB 时成功。
			if len(args) > 9 {
				return nil, errors.New("Error: No such container: " + idA)
			}
			if args[len(args)-1] == idA {
				return nil, errors.New("Error: No such container: " + idA)
			}
			return []byte(`{"name":"/healthy-caddy","pid":34567,"ports":{"8080/tcp":[{"HostIp":"0.0.0.0","HostPort":"80"}]},"mounts":[{"Type":"bind","Source":"/srv/caddy/html","Destination":"/usr/share/caddy"}]}`), nil
		}, func(string) bool { return true })
		if len(pub.httpTargets) != 1 || pub.httpTargets[0].Name != "healthy-caddy" || len(roots) != 1 {
			t.Fatalf("一个短命容器退出不应丢弃其余健康容器：targets=%+v roots=%v", pub.httpTargets, roots)
		}
	})
}

// TestS62Diagnose443IndependentTimeoutAndDistinctErrors 验证 443 诊断使用独立上下文并区分拒绝连接、超时与 TLS 握手错。
func TestS62Diagnose443IndependentTimeoutAndDistinctErrors(t *testing.T) {
	// 1. 443 端口拒绝连接（已关闭端口）不应误报“加密握手失败”，而应明确提示拒绝连接。
	closedLn, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedLn.Addr().String()
	_ = closedLn.Close()

	httpRedirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "Caddy")
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusFound)
	}))
	defer httpRedirect.Close()

	gotRefused := probePort80Symptom(t.Context(), testIP, []localSite{{
		httpAddr:  httpRedirect.Listener.Addr().String(),
		httpsAddr: closedAddr,
	}})
	if !strings.Contains(gotRefused, "拒绝连接") {
		t.Fatalf("443 拒绝连接时不应笼统误报加密握手失败，实际：%q", gotRefused)
	}

	// 2. 80 端口慢响应 1.6s 后重定向，443 正常接受 TLS 并在 600ms 内完成：独立 2s 上下文不应因复用已耗尽 probeCtx 而误报失败。
	slowRedirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(1600 * time.Millisecond)
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
	}))
	defer slowRedirect.Close()

	slowTLS := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(600 * time.Millisecond)
		w.WriteHeader(http.StatusNotFound)
	}))
	defer slowTLS.Close()

	gotSlow := probePort80Symptom(t.Context(), testIP, []localSite{{
		httpAddr:  slowRedirect.Listener.Addr().String(),
		httpsAddr: slowTLS.Listener.Addr().String(),
	}})
	if strings.Contains(gotSlow, "握手失败") || strings.Contains(gotSlow, "超时") {
		t.Fatalf("443 探测复用了已近耗尽的 80 上下文导致误诊：%q", gotSlow)
	}
}

// TestS62VerifyChainRejectsShortRemainingValidity 验证 verifyChain 拒绝剩余有效期不足 24 小时的即将过期证书。
func TestS62VerifyChainRejectsShortRemainingValidity(t *testing.T) {
	rootKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	rootTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
		NotBefore:             now.Add(-time.Hour),
		NotAfter:              now.Add(14 * 24 * time.Hour),
	}
	rootDER, err := x509.CreateCertificate(rand.Reader, rootTmpl, rootTmpl, rootKey.Public(), rootKey)
	if err != nil {
		t.Fatal(err)
	}
	rootCert, _ := x509.ParseCertificate(rootDER)
	roots := x509.NewCertPool()
	roots.AddCert(rootCert)

	leafKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	shortLeaf := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		NotBefore:    now.Add(-time.Hour),
		NotAfter:     now.Add(2 * time.Hour), // 仅剩 2 小时，应被拒绝
		IPAddresses:  []net.IP{net.ParseIP(testIP)},
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, shortLeaf, rootCert, leafKey.Public(), rootKey)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := verifyChain([][]byte{leafDER}, testIP, leafKey.Public(), roots); err == nil {
		t.Fatal("剩余有效期仅 2 小时的即将过期证书应被 verifyChain 拒绝")
	}
}

// TestS62DiscoverHostOver128ConfigsAndWebrootColabNexus 验证超 128 配置文件不漏默认/IP 站点，且 webroot 拦截 /opt/colab-nexus。
func TestS62DiscoverHostOver128ConfigsAndWebrootColabNexus(t *testing.T) {
	files := make(map[string]string, 165)
	for idx := 0; idx < 160; idx++ {
		files[fmt.Sprintf("etc/nginx/conf.d/a_%03d_unrelated.conf", idx)] = "server { listen 80; server_name other.invalid; root /var/www/other; }"
	}
	files["etc/nginx/conf.d/z_"+hostTestIP+".conf"] = "server { listen 80; server_name " + hostTestIP + "; root /var/www/target-ip; }"
	root := hostFixture(t, []string{"var/www/other", "var/www/target-ip"}, files)

	got := discoverHostRootsAt(t.Context(), hostTestIP, root)
	found := false
	for _, r := range got {
		if r == "/var/www/target-ip" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("超过 128 个配置文件时遗漏了目标 IP 站点 /var/www/target-ip，实际发现：%v", got)
	}

	if _, _, err := webrootParts("/opt/colab-nexus/public"); err == nil {
		t.Fatal("webrootParts 必须拦截 /opt/colab-nexus 及其子目录")
	}
}

// TestS62DockerListFilterHandlesOver64KiBOutput 验证流式端口过滤器在容器密集宿主机输出超过 64 KiB 时仍准确保留 80/443 容器行。
func TestS62DockerListFilterHandlesOver64KiBOutput(t *testing.T) {
	var f dockerListFilter
	noiseID := strings.Repeat("d", 64)
	noiseLine := []byte(noiseID + " 0.0.0.0:9000->9000/tcp, 127.0.0.1:6379->6379/tcp\n")
	for i := 0; i < 1600; i++ {
		if _, err := f.Write(noiseLine); err != nil {
			t.Fatalf("写入第 %d 行无关容器触发意外截断：%v", i, err)
		}
	}
	targetID := strings.Repeat("e", 64)
	if _, err := f.Write([]byte(targetID + " 0.0.0.0:80->8080/tcp\n")); err != nil {
		t.Fatalf("写入 80 端口目标容器行失败：%v", err)
	}
	out, err := f.bytes()
	if err != nil {
		t.Fatalf("提取流式过滤结果失败：%v", err)
	}
	if !strings.Contains(string(out), targetID) || strings.Contains(string(out), noiseID) {
		t.Fatalf("流式过滤结果异常：got=%q", string(out))
	}
}

// TestS62AccountDirLockRejectsConcurrentAccess 验证同一证书账号目录并发持锁时第二个调用被非阻塞互斥拒绝，解锁后可立即再次获取。
func TestS62AccountDirLockRejectsConcurrentAccess(t *testing.T) {
	dir := privateDir(t)
	unlock1, err := lockAccountDir(dir)
	if err != nil {
		t.Fatalf("首次获取账号目录互斥锁失败：%v", err)
	}
	if unlock2, err2 := lockAccountDir(dir); err2 == nil {
		unlock2()
		unlock1()
		t.Fatal("同一账号目录并发获取互斥锁必须被拒绝")
	}
	unlock1()

	unlock3, err3 := lockAccountDir(dir)
	if err3 != nil {
		t.Fatalf("释锁后再次获取互斥锁失败：%v", err3)
	}
	unlock3()
}

// TestS62CaddyDiscoverBudgetAllowsLateHealthyTarget 验证前序不可达/慢容器不会耗尽总预算饿死末尾健康 Caddy。
func TestS62CaddyDiscoverBudgetAllowsLateHealthyTarget(t *testing.T) {
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer slowSrv.Close()

	fcGood := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":80"}},
	})
	targets := []caddyTarget{
		{label: "慢容器1", httpPort: "80", adminBase: slowSrv.URL},
		{label: "慢容器2", httpPort: "80", adminBase: slowSrv.URL},
		{label: "健康宿主Caddy", httpPort: "80", adminBase: fcGood.admin.URL},
	}
	bridge, err := discoverCaddyWithTargets(t.Context(), testIP, targets, []localSite{{httpAddr: fcGood.httpSrv.Listener.Addr().String()}})
	if err != nil {
		t.Fatalf("前序慢容器不应拖垮后续健康 Caddy 发现：%v", err)
	}
	if bridge.target.label != "健康宿主Caddy" {
		t.Fatalf("期望命中健康宿主 Caddy，实际：%s", bridge.target.label)
	}
}
