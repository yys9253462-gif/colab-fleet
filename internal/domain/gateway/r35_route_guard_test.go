package gateway

import (
	"context"
	"net/http"
	"testing"
)

func TestR35InferenceDialGuard(t *testing.T) {
	s := NewService(openGatewayInternalTestStore(t, "offline.db"))
	for _, host := range []string{"metadata.nic.google", "metadata.platformequinix.com", "metadata.aliyuncs.com", "metadata.packet.net"} {
		if _, err := s.resolveEndpoint(t.Context(), RouteTarget{EndpointURL: "https://" + host}); err == nil {
			t.Errorf("应拒绝保留主机 %s", host)
		}
	}
	for _, host := range []string{"127.0.0.1:1234", "[::1]:4567", "192.168.90.4:5000"} {
		if _, err := s.resolveEndpoint(t.Context(), RouteTarget{EndpointURL: "http://" + host}); err != nil {
			t.Error("合法入口被误拦", err)
		}
	}
	dial := s.httpClient.Transport.(*http.Transport).DialContext
	if dial == nil {
		t.Fatal("出站未挂载地址校验拨号器")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if c, err := dial(ctx, "tcp", "metadata.nic.google:443"); c != nil || err == nil || err == context.Canceled {
		t.Error("静态检查未先执行")
	}
}
