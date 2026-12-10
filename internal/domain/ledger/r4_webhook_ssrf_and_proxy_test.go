// 本文件验证第 4 轮红队 P0-1 告警 Webhook 四重 SSRF 防护、全局代理云元数据拉黑与 CSV 导出下线 ?token= 查询参数。
package ledger

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
)

type stubWebhookDNS struct {
	addrs map[string][]netip.Addr
}

func (s stubWebhookDNS) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if list, ok := s.addrs[strings.ToLower(strings.TrimSuffix(host, "."))]; ok {
		return list, nil
	}
	return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
}

func TestR4WebhookSSRFRedirectBlockPrivateRangesAndCSVQueryTokenRemoved(t *testing.T) {
	env := newLedgerTestEnv(t)
	MountCSVExport(env.router, env.svc, env.authSvc)
	ctx := context.Background()

	// 1. 强验证 CheckRedirect：即使在离线单测放行本机地址（allowPrivateHooks=true），302 跳转至内网靶机也必须 100% 拦死！
	var targetHits atomic.Int32
	internalTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("SECRET-METADATA-SHOULD-NEVER-LEAK"))
	}))
	t.Cleanup(internalTarget.Close)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, internalTarget.URL+"/latest/meta-data/", http.StatusFound)
	}))
	t.Cleanup(redirector.Close)

	env.svc.SetAllowPrivateWebhooksForTest(true)
	res, err := env.svc.TestWebhook(ctx, WebhookTestRequest{
		Name:    "恶意跳转测试",
		Channel: "generic",
		URL:     redirector.URL,
	}, "admin")
	if err != nil {
		t.Fatalf("调用 TestWebhook 发生意外内部错误: %v", err)
	}
	if res.OK || targetHits.Load() != 0 || !strings.Contains(res.Message, "重定向") {
		t.Fatalf("302 重定向 SSRF 未被拦截: ok=%v targetHits=%d msg=%q", res.OK, targetHits.Load(), res.Message)
	}

	// 2. 切回生产安全模式（allowPrivateHooks=false），验证扩展保留网段、尾点主机名与 DNS 重绑定全拦截。
	env.svc.SetAllowPrivateWebhooksForTest(false)
	env.svc.SetWebhookDNSResolverForTest(stubWebhookDNS{
		addrs: map[string][]netip.Addr{
			"rebind-meta.example.org": {netip.MustParseAddr("100.100.100.200")},
			"rebind-zero.example.org": {netip.MustParseAddr("0.0.0.1")},
		},
	})

	blockedURLs := []string{
		"http://100.100.100.200/latest/meta-data/",
		"http://169.254.169.254/latest/meta-data/",
		"http://0.0.0.1/hook",
		"http://[64:ff9b::127.0.0.1]/hook",
		"http://[::ffff:127.0.0.1]/hook",
		"http://localhost./hook",
		"https://rebind-meta.example.org/hook",
		"https://rebind-zero.example.org/hook",
	}
	for _, u := range blockedURLs {
		if _, err := env.svc.TestWebhook(ctx, WebhookTestRequest{Name: "ssrf", URL: u}, "admin"); err == nil {
			t.Fatalf("生产模式必须拦截恶意 Webhook 地址 %s，实际放行", u)
		}
	}

	// 3. 验证 isPrivateOrLoopbackIP 已覆封 100.64.0.0/10、0.0.0.0/8 与 64:ff9b::/96。
	for _, rawIP := range []string{"100.100.100.200", "0.0.0.1", "64:ff9b::7f00:1", "169.254.169.254"} {
		if !isPrivateOrLoopbackIP(net.ParseIP(rawIP)) {
			t.Fatalf("isPrivateOrLoopbackIP 漏放行危险地址 %s", rawIP)
		}
	}
	if isPrivateOrLoopbackIP(net.ParseIP("93.184.216.34")) {
		t.Fatal("合法公网 IP 93.184.216.34 被误拦")
	}

	// 4. 验证全局默认代理拉黑云元数据地址（含混淆数值写法），同时放行本机合法代理。
	for _, badProxy := range []string{
		"http://169.254.169.254:80",
		"http://100.100.100.200:80",
		"http://metadata.google.internal:80",
		"http://0xa9fea9fe:80",
	} {
		if err := validateProxyURL(badProxy); err == nil {
			t.Fatalf("默认出口代理必须拉黑云元数据地址 %s", badProxy)
		}
	}
	if err := validateProxyURL("http://127.0.0.1:7890"); err != nil {
		t.Fatalf("本机合法自建代理不应被误拦: %v", err)
	}

	// 5. 验证 /api/ledger/export.csv 已下线 ?token= 查询参数鉴权，仅认 Authorization 头。
	recQuery := env.doJSON(t, http.MethodGet, "/api/ledger/export.csv?token="+env.token, nil, false)
	if recQuery.Code != http.StatusUnauthorized {
		t.Fatalf("导出 CSV 必须拒绝 ?token= 查询参数防令牌落日志，预期 401 实际 %d", recQuery.Code)
	}
	recHeader := env.doJSON(t, http.MethodGet, "/api/ledger/export.csv", nil, true)
	if recHeader.Code != http.StatusOK {
		t.Fatalf("使用标准 Authorization 头导出 CSV 应返回 200，实际 %d", recHeader.Code)
	}
}
