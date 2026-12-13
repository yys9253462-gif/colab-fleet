// 包 proxycore 第 6 轮专项单元测试：覆盖 SS 加号无损、Clash YAML 解析增强、多协议高频字段、地区归属 5 类防误判与重定向总预算超时。
package proxycore

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

// TestR6ShadowsocksPlusPreservedAndFetchFilenamePlus 验证 SS SIP002 含加号凭据、备注及拉取文件名解码均不篡改加号。
func TestR6ShadowsocksPlusPreservedAndFetchFilenamePlus(t *testing.T) {
	// 1. SIP002 Base64 凭据中含多个 '+' 字符（典型 AES-256-GCM 或随机密钥）以及 URI 备注含 '+'
	rawUserInfo := "aes-256-gcm:FAKE+PASS+2026+ONLY"
	b64 := base64.StdEncoding.EncodeToString([]byte(rawUserInfo))
	if !strings.Contains(b64, "+") {
		// 构造确保 Base64 密文本身也包含 '+' 字符的凭据
		rawUserInfo = "aes-256-gcm:FAKE>>>?PASS+PLUS"
		b64 = base64.StdEncoding.EncodeToString([]byte(rawUserInfo))
	}
	if !strings.Contains(b64, "+") {
		t.Fatalf("测试夹具构造异常：Base64 字符串应包含加号，实际=%s", b64)
	}

	uri := "ss://" + b64 + "@93.184.216.34:8388#US+01%2BPlus%20Node"
	res := ParseSubscription(uri)
	if len(res.Nodes) != 1 {
		t.Fatalf("期望解析出 1 个 SS 节点，实际=%d（跳过=%d）", len(res.Nodes), res.SkippedTotal)
	}
	n := res.Nodes[0]
	if n.Config.Method != "aes-256-gcm" || n.Config.Password != "FAKE>>>?PASS+PLUS" {
		t.Fatalf("SS 凭据中的加号被静默破坏：method=%q password=%q", n.Config.Method, n.Config.Password)
	}
	if n.Name != "US+01+Plus Node" {
		t.Fatalf("SS 备注中的加号应无损保留，期望 %q，实际 %q", "US+01+Plus Node", n.Name)
	}

	// 2. 明文 method:pass@host:port 场景中密码含字面 '+' 与 '%2B' 均不得变空格
	plainURI := "ss://aes-128-gcm:FAKE+LITERAL%2BPASS@93.184.216.35:8389#JP+Direct"
	resPlain := ParseSubscription(plainURI)
	if len(resPlain.Nodes) != 1 {
		t.Fatalf("解析明文含加号 SS URI 失败：len=%d skipped=%d", len(resPlain.Nodes), resPlain.SkippedTotal)
	}
	if resPlain.Nodes[0].Config.Password != "FAKE+LITERAL+PASS" || resPlain.Nodes[0].Name != "JP+Direct" {
		t.Fatalf("明文 SS 密码或备注加号受损：pass=%q name=%q", resPlain.Nodes[0].Config.Password, resPlain.Nodes[0].Name)
	}

	// 3. 拉取响应头 RFC 5987 filename*=UTF-8'' 含加号与 %2B 保留无损
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Disposition", "attachment; filename*=UTF-8''Air+Line%2BPro.yaml")
		_, _ = w.Write([]byte(uri + "\n"))
	}))
	defer srv.Close()

	_, suggestedName, err := FetchSubscription(context.Background(), srv.URL, FetchOptions{
		AllowPrivateForTest: true,
		Timeout:             3 * time.Second,
	})
	if err != nil {
		t.Fatalf("拉取测试订阅失败：%v", err)
	}
	if suggestedName != "Air+Line+Pro.yaml" {
		t.Fatalf("响应头建议名称中的加号被篡改，期望 %q，实际 %q", "Air+Line+Pro.yaml", suggestedName)
	}
}

// TestR6ClashYAMLTopLevelProxiesSameIndentListAndMultilineFlow 验证 Clash YAML 三类核心缺陷修复。
func TestR6ClashYAMLTopLevelProxiesSameIndentListAndMultilineFlow(t *testing.T) {
	clashYAML := `
port: 7890
proxy-groups:
  - name: "自动选择"
    type: url-test
    proxies:
      - "🇺🇸 美东-VMess"
      - "🇯🇵 东京-Hy2"
  - name: "节点选择"
    type: select
    proxies:
      - "自动选择"
      - "DIRECT"

proxies:
  - name: "🇺🇸 美东-VMess"
    type: vmess
    server: 93.184.216.34
    port: 443
    uuid: 11111111-2222-3333-4444-555555555555
    alterId: 0
    cipher: auto
    tls: true
    servername: vmess.example.org
    client-fingerprint: chrome
    alpn:
    - h2
    - http/1.1
    network: httpupgrade
    httpupgrade-opts: {
      path: "/upgrade",
      host: "edge.example.org"
    }
  - name: "🇯🇵 东京-Hy2"
    type: hysteria2
    server: 93.184.216.35
    port: 8443
    mport: 20000-30000,35000
    hop-interval: 45s
    auth-str: FAKE-HY2-AUTH-STR-ONLY
    sni: hy2.example.org
    alpn:
    - h3
  - name: "🇸🇬 新加坡-Trojan"
    type: trojan
    server: 93.184.216.36
    port: 443
    password: FAKE-TROJAN-PASS-ONLY
    sni: tj.example.org
    client-fingerprint: firefox
    network: ws
    ws-opts: {
      path: "/ws",
      headers: {
        Host: "ws.example.org"
      }
    }
  - name: "🇩🇪 德国-AnyTLS"
    type: anytls
    server: 93.184.216.37
    port: 443
    password: FAKE-ANYTLS-PASS-ONLY
    sni: any.example.org
    client-fingerprint: safari
`
	res := ParseSubscription(clashYAML)
	if !strings.Contains(strings.ToLower(res.DetectedFormat), "clash") {
		t.Fatalf("格式应识别为 Clash YAML，实际=%q", res.DetectedFormat)
	}
	if len(res.Nodes) != 4 {
		t.Fatalf("顶层 proxies 应完整解析 4 个节点（不得被 proxy-groups 劫持），实际=%d", len(res.Nodes))
	}

	// 验证节点 1：VMess 同缩进 alpn、client-fingerprint、跨行流式 httpupgrade-opts
	vm := res.Nodes[0].Config
	if vm.Protocol != "vmess" || vm.Fingerprint != "chrome" {
		t.Fatalf("Clash VMess 协议或指纹错误：proto=%q fp=%q", vm.Protocol, vm.Fingerprint)
	}
	if !reflect.DeepEqual(vm.ALPN, []string{"h2", "http/1.1"}) {
		t.Fatalf("同缩进 alpn 列表解析丢失：实际=%v", vm.ALPN)
	}
	if vm.Network != "httpupgrade" || vm.HTTPUpgradePath != "/upgrade" || vm.HTTPUpgradeHost != "edge.example.org" {
		t.Fatalf("跨行流式 httpupgrade-opts 解析失败：net=%q path=%q host=%q", vm.Network, vm.HTTPUpgradePath, vm.HTTPUpgradeHost)
	}

	// 验证节点 2：Hysteria2 的 mport、hop-interval、auth-str 与同缩进 alpn（sing-box 单端口规范为 35000:35000）
	hy := res.Nodes[1].Config
	if hy.Protocol != "hysteria2" || hy.Password != "FAKE-HY2-AUTH-STR-ONLY" {
		t.Fatalf("Clash Hysteria2 auth-str 未生效：proto=%q pass=%q", hy.Protocol, hy.Password)
	}
	if !reflect.DeepEqual(hy.HopPorts, []string{"20000:30000", "35000:35000"}) {
		t.Fatalf("Clash Hysteria2 mport 解析错误：实际=%v", hy.HopPorts)
	}
	if hy.HopInterval != "45s" || !reflect.DeepEqual(hy.ALPN, []string{"h3"}) {
		t.Fatalf("Clash Hysteria2 hop-interval 或 alpn 解析错误：hop=%q alpn=%v", hy.HopInterval, hy.ALPN)
	}

	// 验证节点 3：Trojan 的 client-fingerprint 与嵌套跨行流式 ws-opts
	tj := res.Nodes[2].Config
	if tj.Protocol != "trojan" || tj.Fingerprint != "firefox" || tj.WSPath != "/ws" || tj.WSHost != "ws.example.org" {
		t.Fatalf("Clash Trojan 指纹或跨行 ws-opts 异常：%+v", tj)
	}

	// 验证节点 4：AnyTLS 的 client-fingerprint
	at := res.Nodes[3].Config
	if at.Protocol != "anytls" || at.Fingerprint != "safari" {
		t.Fatalf("Clash AnyTLS 指纹异常：%+v", at)
	}

	// 补充验证 Clash 同缩进 h2-opts.host 列表与非加密 VMess 绝不误填 SNI
	plainVMessYAML := `
proxies:
  - name: "US-Plain-VMess"
    type: vmess
    server: 93.184.216.38
    port: 80
    uuid: 11111111-2222-3333-4444-555555555555
    tls: false
    servername: should-not-fill.example.org
    network: h2
    h2-opts:
      path: /h2
      host:
      - h2a.example.org
      - h2b.example.org
`
	plainRes := ParseSubscription(plainVMessYAML)
	if len(plainRes.Nodes) != 1 {
		t.Fatalf("解析非加密 Clash VMess 失败：len=%d skipped=%d", len(plainRes.Nodes), plainRes.SkippedTotal)
	}
	if plainRes.Nodes[0].Config.TLS || plainRes.Nodes[0].Config.SNI != "" {
		t.Fatalf("非加密 Clash VMess 不应误填 SNI：tls=%v sni=%q", plainRes.Nodes[0].Config.TLS, plainRes.Nodes[0].Config.SNI)
	}
	if !reflect.DeepEqual(plainRes.Nodes[0].Config.HTTPHosts, []string{"h2a.example.org", "h2b.example.org"}) {
		t.Fatalf("同缩进 h2-opts.host 列表解析丢失：实际=%v", plainRes.Nodes[0].Config.HTTPHosts)
	}
}

// TestR6MultiProtocolURIFieldsCoverage 验证 Hy2 主机位端口跳跃范围、TUIC 高频参数与 VMess URI 扩展字段。
func TestR6MultiProtocolURIFieldsCoverage(t *testing.T) {
	// 1. Hy2 主机位端口跳跃范围 hy2://pass@host:20000-30000?hop-interval=30s
	hyURI := "hy2://FAKE-HY2-PASS@93.184.216.34:20000-30000?sni=hy2.example.org&hop-interval=30s&insecure=1#US-Hy2-Hop"
	// 2. TUIC URI 全量高频参数
	tuicURI := "tuic://11111111-2222-3333-4444-555555555555:FAKE-TUIC-PASS@93.184.216.35:443?peer=peer.example.org&allowInsecure=1&congestion-controller=cubic&udp-relay-mode=quic&reduce-rtt=true&alpn=h3#JP-TUIC-Full"
	// 3. VMess URI（TLS + alpn + fp + allowInsecure + httpupgrade + #fragment 备注回退）
	vmessTLSObj := map[string]any{
		"v":             "2",
		"ps":            "",
		"add":           "93.184.216.36",
		"port":          "443",
		"id":            "11111111-2222-3333-4444-555555555555",
		"aid":           "0",
		"net":           "httpupgrade",
		"host":          "hu.example.org",
		"path":          "/hu",
		"tls":           "tls",
		"sni":           "sni.example.org",
		"alpn":          "h2,http/1.1",
		"fp":            "chrome",
		"allowInsecure": "1",
	}
	vmessTLSRaw, _ := json.Marshal(vmessTLSObj)
	vmessTLSURI := "vmess://" + base64.StdEncoding.EncodeToString(vmessTLSRaw) + "#SG-VMess-Fragment"

	// 4. VMess URI 非加密 + h2 传输：绝不误填 SNI
	vmessPlainObj := map[string]any{
		"v":    "2",
		"ps":   "DE-VMess-Plain",
		"add":  "93.184.216.37",
		"port": "80",
		"id":   "11111111-2222-3333-4444-555555555555",
		"net":  "h2",
		"host": "plain-h2.example.org",
		"path": "/h2",
		"tls":  "",
		"sni":  "must-stay-empty.example.org",
	}
	vmessPlainRaw, _ := json.Marshal(vmessPlainObj)
	vmessPlainURI := "vmess://" + base64.StdEncoding.EncodeToString(vmessPlainRaw)

	subText := strings.Join([]string{hyURI, tuicURI, vmessTLSURI, vmessPlainURI}, "\n")
	res := ParseSubscription(subText)
	if len(res.Nodes) != 4 {
		t.Fatalf("期望解析 4 个节点，实际=%d（skipped=%d）", len(res.Nodes), res.SkippedTotal)
	}

	// 校验 Hy2
	hy := res.Nodes[0].Config
	if hy.Protocol != "hysteria2" || hy.Port != 20000 || !reflect.DeepEqual(hy.HopPorts, []string{"20000:30000"}) || hy.HopInterval != "30s" || !hy.Insecure {
		t.Fatalf("Hy2 主机位端口范围与跳跃参数解析异常：%+v", hy)
	}

	// 校验 TUIC
	tu := res.Nodes[1].Config
	if tu.Protocol != "tuic" || tu.SNI != "peer.example.org" || !tu.Insecure || tu.CongestionControl != "cubic" || tu.UDPRelayMode != "quic" || !tu.ZeroRTTHandshake || !reflect.DeepEqual(tu.ALPN, []string{"h3"}) {
		t.Fatalf("TUIC 高频参数解析异常：%+v", tu)
	}

	// 校验 TLS VMess + fragment 备注回退
	v1Node := res.Nodes[2]
	v1 := v1Node.Config
	if v1Node.Name != "SG-VMess-Fragment" || !v1.TLS || v1.SNI != "sni.example.org" || v1.Fingerprint != "chrome" || !v1.Insecure || v1.Network != "httpupgrade" || !reflect.DeepEqual(v1.ALPN, []string{"h2", "http/1.1"}) {
		t.Fatalf("TLS VMess 扩展字段或 fragment 回退异常：name=%q cfg=%+v", v1Node.Name, v1)
	}

	// 校验非加密 VMess 不误填 SNI 且支持 h2
	v2 := res.Nodes[3].Config
	if v2.TLS || v2.SNI != "" || v2.Network != "http" || !reflect.DeepEqual(v2.HTTPHosts, []string{"plain-h2.example.org"}) || v2.HTTPPath != "/h2" {
		t.Fatalf("非加密 VMess 不得误填 SNI 且应规范化 h2 传输：%+v", v2)
	}
}

// TestR6RegionDetectionFiveMisclassificationsAndFakeFilter 验证 5 类地区归属误判彻底根治、35 国元数据与假节点防误杀。
func TestR6RegionDetectionFiveMisclassificationsAndFakeFilter(t *testing.T) {
	cases := []struct {
		name     string
		wantCode string
		wantRec  bool
	}{
		// 1. 中转前缀不抢命中 CN，优先显式国旗与非 CN 目的地
		{"上海-US01", "US", true},
		{"深圳-JP02", "JP", true},
		{"🇨🇳上海中转-🇺🇸洛杉矶01", "US", true},
		{"北京联通-01", "CN", false},

		// 2. 兼容字母紧接数字编号，防 HK01 变 UN 绕过受限区屏蔽
		{"HK01", "HK", false},
		{"US01", "US", true},
		{"JP02", "JP", true},
		{"SG_03", "SG", true},

		// 3. 复合词最长优先（印度尼西亚>印度、白俄罗斯>俄罗斯、north korea/朝鲜>korea）
		{"印度尼西亚-01", "ID", true},
		{"白俄罗斯-01", "BY", false},
		{"North Korea 01", "KP", false},
		{"朝鲜专线01", "KP", false},
		{"South Korea 01", "KR", true},

		// 4. 清除 6 类常见英文词误命中
		{"Chrome-Fast-01", "UN", false},
		{"New England-01", "US", true},
		{"Indiana-01", "US", true},
		{"高速 100 GB", "UN", false},
		{"Powered by Cloud", "UN", false},
		{"My-Node-01", "UN", false},

		// 5. 补全受限地区 MO（澳门）与 SY（叙利亚）
		{"澳门-高速01", "MO", false},
		{"MO01", "MO", false},
		{"叙利亚-01", "SY", false},
		{"SY01", "SY", false},
	}

	for _, tc := range cases {
		got := DetectRegion(tc.name)
		if got.Code != tc.wantCode || got.ColabRecommended != tc.wantRec {
			t.Errorf("节点 %q 地区识别错误：期望 (%s, rec=%v)，实际 (%s, rec=%v, label=%s)",
				tc.name, tc.wantCode, tc.wantRec, got.Code, got.ColabRecommended, got.Label)
		}
	}

	// 验证 35 国完整齐备（含新增受限区 MO 与 SY）
	for _, code := range []string{"MO", "SY", "HK", "CN", "RU", "BY", "IR", "KP", "CU"} {
		meta := RegionMetaByCode(code)
		if meta.Code != code || meta.ColabRecommended {
			t.Fatalf("受限地区 %s 元数据异常：%+v", code, meta)
		}
	}

	// 验证假节点过滤器不再误杀普通英文词节点，仍精准拦截真实公告节点
	realNames := []string{"US-Support-01", "JP-Channel-02", "SG-Traffic-Fast", "DE-Telegram-01"}
	for _, rn := range realNames {
		if IsFakeInfoNode(rn, "93.184.216.34") {
			t.Errorf("真实业务节点 %q 不应被假节点规则误杀", rn)
		}
	}
	fakeNames := []string{"剩余流量: 50GB", "过期时间: 2026-12-31", "Traffic Remaining: 100GB", "Expire: 2026-12-01", "官网地址: air.test"}
	for _, fn := range fakeNames {
		if !IsFakeInfoNode(fn, "93.184.216.34") {
			t.Errorf("机场公告伪节点 %q 应被精准拦截", fn)
		}
	}
}

// TestR6FetchSubscriptionRedirectTotalTimeoutBudget 验证多跳慢重定向严守总超时预算，避免每跳乘法放大。
func TestR6FetchSubscriptionRedirectTotalTimeoutBudget(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(180 * time.Millisecond)
		switch r.URL.Path {
		case "/hop0":
			http.Redirect(w, r, "/hop1", http.StatusFound)
		case "/hop1":
			http.Redirect(w, r, "/hop2", http.StatusFound)
		case "/hop2":
			http.Redirect(w, r, "/hop3", http.StatusFound)
		default:
			_, _ = w.Write([]byte("http://93.184.216.34:8080#US01\n"))
		}
	}))
	defer srv.Close()

	// 4 跳总耗时约 720ms，给 320ms 总预算必须在预算附近及时中止，绝不允许放大为 4*320ms=1.28s
	start := time.Now()
	_, _, err := FetchSubscription(context.Background(), srv.URL+"/hop0", FetchOptions{
		AllowPrivateForTest: true,
		Timeout:             320 * time.Millisecond,
	})
	elapsed := time.Since(start)
	if err == nil {
		t.Fatalf("慢重定向超出总超时预算时必须报错，实际却成功返回（耗时 %v）", elapsed)
	}
	if elapsed > 700*time.Millisecond {
		t.Fatalf("多跳重定向耗时 %v 超出总预算保护上限（疑似按跳乘法放大超时）", elapsed)
	}
}
