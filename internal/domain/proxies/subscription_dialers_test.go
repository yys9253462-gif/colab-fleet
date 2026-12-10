package proxies_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func TestSubscriptionRefreshClosesOnlyRemovedNodeDialers(t *testing.T) {
	const keep = "http://93.184.216.34:8080#US-Keep"
	const initial = keep + "\nhttp://93.184.216.35:8080#JP-Drop"

	for _, source := range []string{"content", "url"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			svc := setupTestEnv(t, proxies.WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true})).proxySvc
			input := proxies.CreateSubscriptionInput{Name: "拨号器回收测试", Content: initial}
			var body atomic.Value
			body.Store(initial)
			if source == "url" {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					fmt.Fprint(w, body.Load().(string))
				}))
				defer server.Close()
				input.URL, input.Content = server.URL, ""
			}
			created, err := svc.CreateSubscription(ctx, input, "admin")
			if err != nil {
				t.Fatal(err)
			}
			subID := created.Subscription.ID
			filter := proxies.NodeFilter{SubscriptionID: subID}
			nodes, err := svc.ListNodes(ctx, filter)
			if err != nil || len(nodes) != 2 {
				t.Fatalf("导入后应有两个节点，实际 %d，错误 %v", len(nodes), err)
			}
			ids := make(map[string]string)
			for _, node := range nodes {
				rd, err := svc.DialNodeByID(ctx, node.ID)
				if err != nil {
					t.Fatal(err)
				}
				defer rd.Close()
				ids[node.Name] = node.ID
				if n := svc.LiveDialerCountForTest(node.ID); n != 1 {
					t.Fatalf("节点 %s 更新前应有一个活动拨号器，实际 %d", node.Name, n)
				}
			}
			if source == "url" {
				body.Store(keep)
				_, err = svc.SyncSubscription(ctx, subID, "admin")
			} else {
				_, err = svc.UpdateSubscriptionContent(ctx, subID, keep, "admin")
			}
			if err != nil {
				t.Fatal(err)
			}
			nodes, err = svc.ListNodes(ctx, filter)
			if err != nil || len(nodes) != 1 || nodes[0].ID != ids["US-Keep"] {
				t.Fatalf("更新后应仅保留原 US-Keep 节点，实际 %+v，错误 %v", nodes, err)
			}
			if n := svc.LiveDialerCountForTest(ids["US-Keep"]); n != 1 {
				t.Errorf("保留节点的拨号器应继续工作，实际登记 %d 个", n)
			}
			if n := svc.LiveDialerCountForTest(ids["JP-Drop"]); n != 0 {
				t.Errorf("已移除节点的拨号器应全部回收，实际仍登记 %d 个", n)
			}
		})
	}
}
