package app

import (
	"os"
	"strings"
	"testing"
)

func TestAuditComposeProxyDefaults(t *testing.T) {
	for _, spec := range []struct{ f, need string }{{"docker-compose.yml", "COLAB_NEXUS_TRUST_PROXY_HEADERS:-false"}, {"gateway.Caddyfile", "trusted_proxies_strict"}, {"gateway.Caddyfile", "/v1/*"}} {
		b, e := os.ReadFile("../../deploy/" + spec.f)
		if e != nil {
			t.Fatal(e)
		}
		if !strings.Contains(string(b), spec.need) {
			t.Errorf("%s 未声明 %s", spec.f, spec.need)
		}
	}
}
