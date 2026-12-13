package proxycore

import (
	"net/netip"
	"testing"
)

func TestAmbiguousRegionNotRecommended(t *testing.T) {
	for _, name := range []string{"unknown route", "IR01", "CU02", "中国", "克里米亚", "Crimea", "新加坡-香港", "HK-01-SE", "CN-US", "SG-IR01"} {
		if got := DetectRegion(name); got.ColabRecommended {
			t.Errorf("%s 错误推荐为 %s", name, got.Code)
		}
	}
}
func TestProxyRetainsAllValidatedAddresses(t *testing.T) {
	const host = "proxy.example.org"
	d, err := NewDialer(t.Context(), NodeConfig{Protocol: "http", Server: host, Port: 3128}, WithDNSResolver(r4MockResolver{addrs: map[string][]netip.Addr{host: {netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"), netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("93.184.216.35")}}}))
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	for _, name := range []string{"proxy", "proxy-1", "proxy-2"} {
		if _, ok := d.instance.Outbound().Outbound(name); !ok {
			t.Errorf("丢失已校验的候补出口 %s", name)
		}
	}
}
