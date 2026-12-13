package proxies_test

import (
	"context"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
	"net/netip"
	"testing"
)

type cancelInDNS struct{ stop func() }

func (c *cancelInDNS) LookupNetIP(context.Context, string, string) ([]netip.Addr, error) {
	c.stop()
	return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
}
func TestProxyRegistrationAndSubscriptionChange(t *testing.T) {
	for _, method := range []string{"subscription", "pick", "by-id"} {
		t.Run(method, func(t *testing.T) {
			ctx := t.Context()
			r := &cancelInDNS{stop: func() {}}
			svc := setupTestEnv(t, proxies.WithDialerOptions(proxycore.WithDNSResolver(r))).proxySvc
			created, err := svc.CreateSubscription(ctx, proxies.CreateSubscriptionInput{Name: "fixture", Content: "http://example.org:8080#US-Test"}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			sub := created.Subscription.ID
			nodes, err := svc.ListNodes(ctx, proxies.NodeFilter{SubscriptionID: sub})
			if err != nil || len(nodes) != 1 {
				t.Fatalf("节点加载 %v", err)
			}
			id := nodes[0].ID
			if method != "subscription" {
				r.stop = func() {
					if _, err := svc.ToggleRegionNodes(ctx, "US", false, "test"); err != nil {
						t.Error(err)
					}
				}
			}
			var d *proxies.RegionDialer
			if method == "pick" {
				d, err = svc.PickRegionDialer(ctx, "US")
			} else {
				d, err = svc.DialNodeByID(ctx, id)
			}
			if d != nil {
				defer d.Close()
			}
			if method == "subscription" {
				if err != nil {
					t.Fatal(err)
				}
				if _, err := svc.UpdateSubscriptionContent(ctx, sub, "http://fixture:demo@example.org:8080#US-Test", "test"); err != nil {
					t.Fatal(err)
				}
			} else if err == nil {
				t.Error("地区停用后返回了已失效的拨号器")
			}
			if n := svc.LiveDialerCountForTest(id); n != 0 {
				t.Errorf("残留拨号器 %d", n)
			}
		})
	}
}
