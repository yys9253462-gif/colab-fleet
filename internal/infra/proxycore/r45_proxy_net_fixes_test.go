// 本文件为第 45 轮代理核心审计（#1660）专项回归测试（proxycore 包）。
package proxycore

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/sagernet/sing-box/adapter"
	M "github.com/sagernet/sing/common/metadata"
)

// TestR45FetchSubscriptionErrorStripsRawURLAndSanitizeURLRules 验证 P1-2：
// 1. fetchSingleHop 在连接拒绝（含重定向后连接拒绝）时剥离原始订阅 URL，严禁路径令牌与非标查询参数泄露；
// 2. SanitizeError 对任意残留在错误文案中的 HTTP(S) URL 执行路径/查询串/片段脱敏兜底。
func TestR45FetchSubscriptionErrorStripsRawURLAndSanitizeURLRules(t *testing.T) {
	// 1. 构造立即关闭的本地端口，稳定触发非超时网络错误（*url.Error）。
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("分配测试端口失败：%v", err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	const (
		pathTok  = "AbCdEf1234567890"
		subParam = "FAKE-SUB-SECRET-111"
		tParam   = "FAKE-T-SECRET-222"
	)
	directURL := "http://" + closedAddr + "/link/" + pathTok + "?sub=" + subParam + "&t=" + tParam
	_, _, fetchErr := FetchSubscription(context.Background(), directURL, FetchOptions{AllowPrivateForTest: true})
	if fetchErr == nil {
		t.Fatal("连接已关闭端口应返回错误")
	}
	for _, secret := range []string{pathTok, subParam, tParam} {
		if strings.Contains(fetchErr.Error(), secret) {
			t.Fatalf("直连报错泄露原始订阅令牌 %q：%s", secret, fetchErr.Error())
		}
	}

	// 2. 重定向场景：第 1 跳 302 跳转到携带新令牌的不可达地址，报错不得泄露任何一跳的令牌。
	const (
		redirPathTok = "RedirSecretPath9999"
		redirParam   = "FAKE-REDIR-PARAM-888"
	)
	redirSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://"+closedAddr+"/api/"+redirPathTok+"?k="+redirParam, http.StatusFound)
	}))
	defer redirSrv.Close()

	_, _, redirErr := FetchSubscription(context.Background(), redirSrv.URL+"/entry/"+pathTok+"?sub="+subParam, FetchOptions{AllowPrivateForTest: true})
	if redirErr == nil {
		t.Fatal("重定向到已关闭端口应返回错误")
	}
	for _, secret := range []string{pathTok, subParam, redirPathTok, redirParam} {
		if strings.Contains(redirErr.Error(), secret) {
			t.Fatalf("重定向报错泄露订阅令牌 %q：%s", secret, redirErr.Error())
		}
	}

	// 3. 通用 SanitizeError URL 脱敏兜底规则测试。
	cases := []struct {
		name      string
		raw       string
		mustAvoid []string
		mustHave  []string
	}{
		{
			name:      "路径令牌与非标查询串与片段",
			raw:       `Get "https://sub.example.invalid/link/AbCdEf1234567890?sub=FAKE-SUB-999&t=FAKE-T-888#fragSecret": dial tcp 93.184.216.34:443: connect: connection refused`,
			mustAvoid: []string{"AbCdEf1234567890", "FAKE-SUB-999", "FAKE-T-888", "fragSecret"},
			mustHave:  []string{"https://sub.example.invalid", "connection refused"},
		},
		{
			name:      "带端口与内嵌账密及多段路径",
			raw:       `request https://alice:FAKE-PASS-123@sub.example.invalid:8443/api/v1/sub/SecretSeg?k=ValSecret, failed`,
			mustAvoid: []string{"alice", "FAKE-PASS-123", "SecretSeg", "ValSecret"},
			mustHave:  []string{"sub.example.invalid:8443"},
		},
		{
			name:      "仅根路径带非标查询串",
			raw:       `fetch failed: http://sub.example.invalid/?t=OnlyQuerySecret123&x=abc`,
			mustAvoid: []string{"OnlyQuerySecret123", "x=abc"},
			mustHave:  []string{"http://sub.example.invalid"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeError(tc.raw, 220)
			for _, bad := range tc.mustAvoid {
				if strings.Contains(got, bad) {
					t.Errorf("SanitizeError 未脱敏敏感内容 %q，输出：%s", bad, got)
				}
			}
			for _, want := range tc.mustHave {
				if !strings.Contains(got, want) {
					t.Errorf("SanitizeError 过度裁剪期望保留内容 %q，输出：%s", want, got)
				}
			}
		})
	}
}

type r45FailOutbound struct {
	adapter.Outbound
	retErr error
}

func (m *r45FailOutbound) DialContext(_ context.Context, _ string, _ M.Socksaddr) (net.Conn, error) {
	return nil, m.retErr
}

type r45CancelDNSResolver struct {
	onLookup func()
	addrs    []netip.Addr
}

func (r r45CancelDNSResolver) LookupNetIP(_ context.Context, _, _ string) ([]netip.Addr, error) {
	if r.onLookup != nil {
		r.onLookup()
	}
	return r.addrs, nil
}

// TestR45ScrubSecretsMasksServerAndLockedIPs 验证 P2-3：
// 1. ScrubSecrets 主动擦除节点 IPv4、IPv6 与域名主机为 MaskServer 形式，不误伤无关前缀地址；
// 2. Dialer 统一保存原始域名与全部锁定公网 IP 清单，通用失败路径（DialContext / ProbeHTTP）绝不回显真实公网地址。
func TestR45ScrubSecretsMasksServerAndLockedIPs(t *testing.T) {
	// 1. 直接验证 ScrubSecrets 对 IPv4 / IPv6 / 大小写混合域名及边界的脱敏行为。
	errV4 := ScrubSecrets("dial tcp 93.184.216.34:443: connect: network is unreachable (other 193.184.216.34)", NodeConfig{
		Server:   "93.184.216.34",
		Password: "FAKE-NODE-PASS-1",
	})
	if strings.Contains(errV4, "93.184.216.34") && !strings.Contains(errV4, "193.184.216.34") {
		t.Fatalf("IPv4 服务器地址未被脱敏：%s", errV4)
	}
	if !strings.Contains(errV4, "93.184.*.*:443") || !strings.Contains(errV4, "193.184.216.34") {
		t.Fatalf("IPv4 服务器脱敏或边界处理异常：%s", errV4)
	}

	errV6 := ScrubSecrets("dial tcp [2606:2800:220:1:248:1893:25c8:1946]:443: no route to host", NodeConfig{
		Server: "2606:2800:220:1:248:1893:25c8:1946",
	})
	if strings.Contains(errV6, "2606:2800:220:1:248:1893:25c8:1946") || !strings.Contains(errV6, "2606:2800:****") {
		t.Fatalf("IPv6 服务器地址脱敏异常：%s", errV6)
	}

	errDom := ScrubSecrets("proxy protocol error on Edge-US.Example.Org:8443 password=FAKE-DOM-PASS", NodeConfig{
		Server:   "edge-us.example.org",
		Password: "FAKE-DOM-PASS",
	})
	if strings.Contains(strings.ToLower(errDom), "edge-us.example.org") || strings.Contains(errDom, "FAKE-DOM-PASS") {
		t.Fatalf("域名主机或密码未被擦除：%s", errDom)
	}
	if !strings.Contains(errDom, "ed***.example.org:8443") {
		t.Fatalf("域名脱敏格式不符合 MaskServer 约定：%s", errDom)
	}

	// 2. 经 NewDialer 创建带域名与多锁定公网 IP 的真实 Dialer，验证 DialContext 与 ProbeHTTP 失败路径全部擦除。
	const (
		origHost = "proxy-pool.example.org"
		ip1      = "93.184.216.34"
		ip2      = "93.184.216.35"
		ip6      = "2606:2800:220:1:248:1893:25c8:1946"
	)
	d, err := NewDialer(context.Background(), NodeConfig{
		Protocol: "http",
		Server:   origHost,
		Port:     3128,
		Password: "FAKE-DIALER-PASS-99",
	}, WithDNSResolver(r4MockResolver{
		addrs: map[string][]netip.Addr{
			origHost: {netip.MustParseAddr(ip6), netip.MustParseAddr(ip1), netip.MustParseAddr(ip2)},
		},
	}), WithAllowPrivateTargetForTest())
	if err != nil {
		t.Fatalf("构造多锁定公网 IP 拨号器失败：%v", err)
	}
	defer d.Close()

	// 将主出站替换为返回全部敏感公网地址的模拟失败出站（模拟网络不可达等非关键字通用错误）。
	d.mu.Lock()
	d.outbound = &r45FailOutbound{
		retErr: errors.New("network is unreachable via " + origHost + " (" + ip1 + ", " + ip2 + ", [" + ip6 + "]:3128) pass FAKE-DIALER-PASS-99"),
	}
	d.fallbacks = nil
	d.mu.Unlock()

	_, dialErr := d.DialContext(context.Background(), "tcp", "127.0.0.1:443")
	if dialErr == nil {
		t.Fatal("预期 DialContext 返回失败错误")
	}
	for _, secret := range []string{origHost, ip1, ip2, ip6, "FAKE-DIALER-PASS-99"} {
		if strings.Contains(dialErr.Error(), secret) {
			t.Fatalf("DialContext 错误泄露真实主机/公网 IP 或凭据 %q：%s", secret, dialErr.Error())
		}
	}

	_, _, probeErr := d.ProbeHTTP(context.Background(), "http://127.0.0.1:1/test", 2*time.Second)
	if probeErr == nil {
		t.Fatal("预期 ProbeHTTP 返回失败错误")
	}
	for _, secret := range []string{origHost, ip1, ip2, ip6, "FAKE-DIALER-PASS-99"} {
		if strings.Contains(probeErr.Error(), secret) {
			t.Fatalf("ProbeHTTP 错误泄露真实主机/公网 IP 或凭据 %q：%s", secret, probeErr.Error())
		}
	}
}

// TestR45NewDialerRespectsContextCancel 验证 P2-4：
// NewDialer 在入参上下文已取消或在 DNS 校验阶段被取消时，必须立即返回上下文错误，避免无谓启动 sing-box 实例。
func TestR45NewDialerRespectsContextCancel(t *testing.T) {
	// 1. 纯公网 IP 节点传入已取消上下文，立即返回 context.Canceled。
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	d, err := NewDialer(canceledCtx, NodeConfig{
		Protocol: "http",
		Server:   "93.184.216.34",
		Port:     8080,
	})
	if d != nil || !errors.Is(err, context.Canceled) {
		if d != nil {
			_ = d.Close()
		}
		t.Fatalf("纯 IP 节点在已取消上下文中应立即返回 context.Canceled，实际 d=%v err=%v", d != nil, err)
	}

	// 2. 域名节点在 DNS 解析返回前上下文恰好取消，必须在 box.New 之前拦截并返回 context.Canceled。
	dnsCtx, dnsCancel := context.WithCancel(context.Background())
	d2, err2 := NewDialer(dnsCtx, NodeConfig{
		Protocol: "http",
		Server:   "cancel-during-dns.example.org",
		Port:     8080,
	}, WithDNSResolver(r45CancelDNSResolver{
		onLookup: dnsCancel,
		addrs:    []netip.Addr{netip.MustParseAddr("93.184.216.34")},
	}))
	if d2 != nil || !errors.Is(err2, context.Canceled) {
		if d2 != nil {
			_ = d2.Close()
		}
		t.Fatalf("DNS 返回瞬间上下文取消时不得启动内核，期望 context.Canceled，实际 d=%v err=%v", d2 != nil, err2)
	}
}

// TestR45DetectRegionChinaTaiwanHKMO 验证 P2-5：
// 无国旗的「中国台湾」「中國台灣」「中國臺灣」正确识别为推荐区 TW；
// 「中国香港」「中国澳门」正确归为 HK / MO；同时所有含中国大陆或其他受限区的歧义组合严守非推荐底线。
func TestR45DetectRegionChinaTaiwanHKMO(t *testing.T) {
	cases := []struct {
		name     string
		wantCode string
		wantRec  bool
	}{
		{"中国台湾 01", "TW", true},
		{"中国台湾-IEPL", "TW", true},
		{"中國台灣 02", "TW", true},
		{"中國臺灣-BGP", "TW", true},
		{"台灣 03", "TW", true},
		{"臺灣 04", "TW", true},
		{"中国香港 01", "HK", false},
		{"中國香港-02", "HK", false},
		{"中国澳门 01", "MO", false},
		{"中國澳門-02", "MO", false},
		// 安全边界：独立出现受限区时必须保持非推荐，严禁绕过。
		{"中国", "CN", false},
		{"中国大陆 01", "CN", false},
		{"中国内地 02", "CN", false},
		{"中国-台湾", "CN", false},
		{"台湾中国", "CN", false},
		{"中国台湾-中国", "CN", false},
		{"中国台湾-中国大陆", "CN", false},
		{"中国台湾-香港", "HK", false},
		{"中国台湾-HK01", "HK", false},
		{"中国台湾-中国香港", "HK", false},
	}
	for _, tc := range cases {
		got := DetectRegion(tc.name)
		if got.Code != tc.wantCode || got.ColabRecommended != tc.wantRec {
			t.Errorf("节点 %q 地区归类不符：期望 (%s, rec=%v)，实际 (%s, rec=%v)",
				tc.name, tc.wantCode, tc.wantRec, got.Code, got.ColabRecommended)
		}
	}
}
