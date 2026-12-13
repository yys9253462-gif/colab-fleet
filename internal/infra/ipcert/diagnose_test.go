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
