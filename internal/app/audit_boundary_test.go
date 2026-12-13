package app

import (
	"encoding/json"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuditRoleBoundary(t *testing.T) {
	for _, role := range []core.ProcessRole{core.RoleGateway, core.RoleWorker} {
		a := newTestApp(t, role, core.ModeSimulation)
		r := doAppJSON(t, a, "GET", "/api/auth/status", "", nil)
		if r.Code != 404 {
			t.Errorf("%s 不应提供管理鉴权，得到 %d", role, r.Code)
		}
		var h struct {
			ID string `json:"instance_id"`
		}
		r = doAppJSON(t, a, "GET", "/api/health", "", nil)
		if json.Unmarshal(r.Body.Bytes(), &h) != nil || h.ID != a.instanceID || h.ID == "" {
			t.Error("探针和集群实例标识应一致")
		}
	}
}
func TestAuditTrustedHeaders(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	r := httptest.NewRequest("GET", "/api/health", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	w := httptest.NewRecorder()
	a.Router.ServeHTTP(w, r)
	if w.Header().Get("Strict-Transport-Security") != "" {
		t.Error("非代理来源不应下发 HSTS")
	}
	if strings.Contains(w.Header().Get("Content-Security-Policy"), "script-src 'self' 'unsafe-inline'") {
		t.Error("不可放开任意内联脚本")
	}
	r.RemoteAddr = "127.0.0.1:1234"
	cfg := core.Settings{TrustProxyHeaders: true}
	r.Header["X-Forwarded-For"] = []string{"192.0.2.1", "192.0.2.2"}
	if extractClientSource(r, cfg) != "192.0.2.2" {
		t.Error("多行转发来源未取最近地址")
	}
	r.Header.Set("X-Forwarded-For", "192.0.2.1, invalid")
	if extractClientSource(r, cfg) != "127.0.0.1" {
		t.Error("异常转发来源应回退对端")
	}
}
