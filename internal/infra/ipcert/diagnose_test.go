package ipcert

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAutoFailureDiagnosisReportsContainerAndRedirect(t *testing.T) {
	// 模拟 443 直接断开握手（如 Caddy 未给公网 IP 配置证书时的 TLS alert）。
	badTLS, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer badTLS.Close()
	go func() {
		for {
			c, acceptErr := badTLS.Accept()
			if acceptErr != nil {
				return
			}
			_ = c.Close()
		}
	}()

	httpRedirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "Caddy")
		http.Redirect(w, r, "https://"+r.Host+r.URL.RequestURI(), http.StatusPermanentRedirect)
	}))
	defer httpRedirect.Close()

	ports := dockerPublication{
		http:  true,
		https: true,
		httpTargets: []dockerContainerInfo{{
			Name:          "edge-caddy",
			PID:           12345,
			ContainerPort: "80",
			Gateways:      []string{"172.18.0.1"},
		}},
	}
	sites := []localSite{{
		httpAddr:  httpRedirect.Listener.Addr().String(),
		httpsAddr: badTLS.Addr().String(),
	}}
	got := buildAutoFailureError(t.Context(), testIP, ports, sites).Error()
	for _, want := range []string{"edge-caddy", "HTTP 308", "443 端口加密握手失败", "172.18.0.1:18080", "反代转发协作"} {
		if !strings.Contains(got, want) {
			t.Errorf("自动模式失败诊断缺少关键提示 %q，完整文本：%s", want, got)
		}
	}
}

func TestLocalLoopbackSitesKeepsLoopbackFallbackOnDirectNIC(t *testing.T) {
	directAddrs := func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("127.0.0.1"), Mask: net.CIDRMask(8, 32)},
			&net.IPNet{IP: net.ParseIP(testIP), Mask: net.CIDRMask(24, 32)},
		}, nil
	}
	sites := localLoopbackSitesFrom(testIP, directAddrs)
	if len(sites) != 2 || sites[0].httpAddr != testIP+":80" || sites[1].httpAddr != "127.0.0.1:80" {
		t.Fatalf("直连公网网卡主机必须保留 127.0.0.1 回退探测，实际：%#v", sites)
	}

	natAddrs := func() ([]net.Addr, error) {
		return []net.Addr{
			&net.IPNet{IP: net.ParseIP("10.0.0.8"), Mask: net.CIDRMask(24, 32)},
		}, nil
	}
	natSites := localLoopbackSitesFrom(testIP, natAddrs)
	if len(natSites) != 1 || natSites[0].httpAddr != "127.0.0.1:80" {
		t.Fatalf("NAT 主机应使用 127.0.0.1 探测，实际：%#v", natSites)
	}
}

func TestProbePort80SymptomFallsBackToSecondSite(t *testing.T) {
	// 构造一个已关闭端口作为首个不可达地址，第二个地址为可达回环服务，验证诊断回退。
	dead, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := dead.Addr().String()
	_ = dead.Close()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Server", "nginx")
		w.WriteHeader(http.StatusNotFound)
	}))
	defer srv.Close()

	got := probePort80Symptom(t.Context(), testIP, []localSite{
		{httpAddr: deadAddr},
		{httpAddr: srv.Listener.Addr().String()},
	})
	if !strings.Contains(got, "nginx") || !strings.Contains(got, "HTTP 404") {
		t.Fatalf("首个候选不可达时未回退至第二个回环探测点，实际：%q", got)
	}
}
