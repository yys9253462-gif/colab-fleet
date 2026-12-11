package proxies

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// 较晚发起的刷新已成功后，较早的返回不能改写节点或重新挂上失败状态。
func TestSubscriptionRefreshKeepsNewerResult(t *testing.T) {
	for _, kind := range []string{"旧清单", "旧下载失败", "旧解析失败"} {
		t.Run(kind, func(t *testing.T) {
			started, finish := make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(finish) }) }
			var calls atomic.Int32
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch calls.Add(1) {
				case 1:
					fmt.Fprintln(w, "http://1.2.3.4:8080#original")
				case 2:
					close(started)
					select {
					case <-finish:
					case <-r.Context().Done():
						return
					}
					switch kind {
					case "旧下载失败":
						http.Error(w, "gone", http.StatusGone)
					case "旧解析失败":
						fmt.Fprintln(w, "empty list")
					default:
						fmt.Fprintln(w, "http://1.2.3.4:8081#stale")
					}
				default:
					fmt.Fprintln(w, "http://1.2.3.4:8082#newest")
				}
			}))
			defer upstream.Close()
			defer release()
			opt := WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true})
			env := newPhase2ProxyEnv(t, opt)
			other := NewService(env.store, env.svc.vault, opt)
			initial, err := env.svc.CreateSubscription(t.Context(), CreateSubscriptionInput{Name: "顺序测试", URL: upstream.URL}, "test")
			if err != nil {
				t.Fatal(err)
			}
			id := initial.Subscription.ID
			oldDone := make(chan error, 1)
			go func() { _, err := env.svc.SyncSubscription(t.Context(), id, "test"); oldDone <- err }()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("较早的刷新没有开始下载")
			}
			if _, err := other.SyncSubscription(t.Context(), id, "test"); err != nil {
				t.Fatal(err)
			}
			release()
			oldErr := <-oldDone
			nodes, err := other.ListNodes(t.Context(), NodeFilter{SubscriptionID: id})
			if err != nil {
				t.Fatal(err)
			}
			sub, err := other.getSubscriptionByID(t.Context(), id)
			if err != nil {
				t.Fatal(err)
			}
			if len(nodes) != 1 || nodes[0].Name != "newest" || sub.LastError != nil {
				server := ""
				if len(nodes) > 0 {
					server = nodes[0].Name
				}
				t.Errorf("旧结果覆盖了已成功的新刷新：节点=%s，失败提示=%t", server, sub.LastError != nil)
			}
			if !errors.Is(oldErr, errSyncSuperseded) {
				t.Errorf("迟到的刷新应返回冲突，实际 %v", oldErr)
			}
		})
	}
}
