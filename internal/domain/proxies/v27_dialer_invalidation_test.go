// 本文件验证 v2.2.27 代理节点池拨号器失效代数、失效回调与本机失效防回环机制（P1-25 代理侧）。
package proxies_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// TestV27SubscriptionCredentialUpdateBumpsGenerationAndNotifiesCallback 验证订阅更新凭据时：
// 1. 仅受影响节点的拨号器代数递增、旧拨号器被关闭且返回 ErrDialerClosed；
// 2. SetOnNodesInvalidated 回调精准收到变更节点 ID，未变节点不受影响；
// 3. 重新通过 DialNodeByID 建立的新拨号器携带递增后的新代数且可正常工作。
func TestV27SubscriptionCredentialUpdateBumpsGenerationAndNotifiesCallback(t *testing.T) {
	const (
		node1V1 = "http://userA:FAKE-PASS-1@93.184.216.34:8080#US-Node-1"
		node1V2 = "http://userA:FAKE-PASS-2@93.184.216.34:8080#US-Node-1"
		node2   = "http://userB:FAKE-PASS-KEEP@93.184.216.35:8080#JP-Node-2"
	)

	for _, source := range []string{"content", "url"} {
		t.Run(source, func(t *testing.T) {
			ctx := context.Background()
			env := setupTestEnv(t, proxies.WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true}))
			svc := env.proxySvc

			var (
				cbMu      sync.Mutex
				cbBatches [][]string
			)
			svc.SetOnNodesInvalidated(func(nodeIDs []string) {
				cbMu.Lock()
				cbBatches = append(cbBatches, append([]string(nil), nodeIDs...))
				cbMu.Unlock()
			})

			input := proxies.CreateSubscriptionInput{
				Name:    "凭据更新代数测试",
				Content: node1V1 + "\n" + node2,
			}
			var body atomic.Value
			body.Store(input.Content)
			if source == "url" {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, body.Load().(string))
				}))
				defer srv.Close()
				input.URL, input.Content = srv.URL, ""
			}

			created, err := svc.CreateSubscription(ctx, input, "admin")
			if err != nil {
				t.Fatalf("创建测试订阅失败：%v", err)
			}
			subID := created.Subscription.ID
			nodes, err := svc.ListNodes(ctx, proxies.NodeFilter{SubscriptionID: subID})
			if err != nil || len(nodes) != 2 {
				t.Fatalf("期望 2 个节点，实际 %d，错误 %v", len(nodes), err)
			}
			idByName := make(map[string]string, 2)
			for _, n := range nodes {
				idByName[n.Name] = n.ID
			}
			id1 := idByName["US-Node-1"]
			id2 := idByName["JP-Node-2"]

			rd1, err := svc.DialNodeByID(ctx, id1)
			if err != nil {
				t.Fatalf("打开节点 1 拨号器失败：%v", err)
			}
			defer rd1.Close()
			rd2, err := svc.DialNodeByID(ctx, id2)
			if err != nil {
				t.Fatalf("打开节点 2 拨号器失败：%v", err)
			}
			defer rd2.Close()

			if rd1.Generation != 0 || svc.DialerGeneration(id1) != 0 || rd1.IsClosed() {
				t.Fatalf("节点 1 初始状态异常：gen=%d svcGen=%d closed=%v", rd1.Generation, svc.DialerGeneration(id1), rd1.IsClosed())
			}

			// 仅更新节点 1 密码，节点 2 保持不变。
			updatedBody := node1V2 + "\n" + node2
			if source == "url" {
				body.Store(updatedBody)
				_, err = svc.SyncSubscription(ctx, subID, "admin")
			} else {
				_, err = svc.UpdateSubscriptionContent(ctx, subID, updatedBody, "admin")
			}
			if err != nil {
				t.Fatalf("同步更新订阅失败：%v", err)
			}

			if !rd1.IsClosed() {
				t.Fatal("凭据变更后节点 1 旧拨号器必须被立即关闭")
			}
			if _, dialErr := rd1.DialContext(ctx, "tcp", "93.184.216.34:443"); !errors.Is(dialErr, proxycore.ErrDialerClosed) {
				t.Fatalf("旧拨号器继续拨号必须返回 ErrDialerClosed，实际：%v", dialErr)
			}
			if gotGen := svc.DialerGeneration(id1); gotGen != 1 || gotGen == rd1.Generation {
				t.Fatalf("节点 1 代数应从 0 递增至 1，实际 svcGen=%d oldGen=%d", gotGen, rd1.Generation)
			}
			if rd2.IsClosed() || svc.DialerGeneration(id2) != 0 {
				t.Fatalf("未变更节点 2 不应被关闭或递增代数：closed=%v gen=%d", rd2.IsClosed(), svc.DialerGeneration(id2))
			}

			cbMu.Lock()
			gotBatches := append([][]string(nil), cbBatches...)
			cbMu.Unlock()
			if len(gotBatches) != 1 || !reflect.DeepEqual(gotBatches[0], []string{id1}) {
				t.Fatalf("失效回调应精准通知节点 1 [%s]，实际收到=%v", id1, gotBatches)
			}

			// 上层驱逐僵尸句柄后按节点 ID 重建拨号器，应自动拿到新代数 1 且未关闭。
			rd1New, err := svc.DialNodeByID(ctx, id1)
			if err != nil {
				t.Fatalf("按新凭据重建节点 1 拨号器失败：%v", err)
			}
			defer rd1New.Close()
			if rd1New.IsClosed() || rd1New.Generation != 1 {
				t.Fatalf("重建后的新拨号器状态异常：closed=%v gen=%d", rd1New.IsClosed(), rd1New.Generation)
			}
		})
	}
}

// TestV27NodeMutationAndLocalInvalidationIsolation 验证节点停用/删除触发失效回调与代数递增，
// 同时验证跨副本收包调用 InvalidateLocalNodes 只做本机清理与递增代数，绝不再触发广播回调形成回环。
func TestV27NodeMutationAndLocalInvalidationIsolation(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	svc := env.proxySvc

	var (
		cbMu      sync.Mutex
		cbBatches [][]string
	)
	svc.SetOnNodesInvalidated(func(nodeIDs []string) {
		cbMu.Lock()
		cbBatches = append(cbBatches, append([]string(nil), nodeIDs...))
		cbMu.Unlock()
	})

	created, err := svc.CreateSubscription(ctx, proxies.CreateSubscriptionInput{
		Name:    "本机与广播隔离测试",
		Content: "http://93.184.216.34:8080#US-Alpha\nhttp://93.184.216.35:8080#JP-Beta",
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试订阅失败：%v", err)
	}
	nodes, err := svc.ListNodes(ctx, proxies.NodeFilter{SubscriptionID: created.Subscription.ID})
	if err != nil || len(nodes) != 2 {
		t.Fatalf("加载节点失败：len=%d err=%v", len(nodes), err)
	}
	idUS, idJP := nodes[0].ID, nodes[1].ID
	if nodes[0].RegionCode != "US" {
		idUS, idJP = nodes[1].ID, nodes[0].ID
	}

	// 1. 模拟收到跨副本广播，调用 InvalidateLocalNodes：必须关闭本机在用拨号器并递增代数，但不得再次触发 onNodesInvalidated 回调。
	rdUS, err := svc.DialNodeByID(ctx, idUS)
	if err != nil {
		t.Fatalf("打开 US 节点拨号器失败：%v", err)
	}
	defer rdUS.Close()

	closed := svc.InvalidateLocalNodes(idUS, " ", idUS)
	if closed != 1 {
		t.Fatalf("InvalidateLocalNodes 应关闭 1 个在用拨号器，实际=%d", closed)
	}
	if !rdUS.IsClosed() || svc.DialerGeneration(idUS) != 1 {
		t.Fatalf("InvalidateLocalNodes 后旧拨号器应关闭且代数递增为 1：closed=%v gen=%d", rdUS.IsClosed(), svc.DialerGeneration(idUS))
	}
	cbMu.Lock()
	if len(cbBatches) != 0 {
		cbMu.Unlock()
		t.Fatalf("InvalidateLocalNodes 严禁触发对外广播回调以防回环，实际收到=%v", cbBatches)
	}
	cbMu.Unlock()

	// 2. 本机主动停用 US 节点（即使此时本机没有在用拨号器），仍必须递增代数并触发对外回调供集群其他副本与抢卡池感知。
	disabled := false
	if _, err := svc.UpdateNode(ctx, idUS, proxies.UpdateNodeInput{Enabled: &disabled}, "admin"); err != nil {
		t.Fatalf("停用 US 节点失败：%v", err)
	}
	if svc.DialerGeneration(idUS) != 2 {
		t.Fatalf("停用 US 节点后代数应递增至 2，实际=%d", svc.DialerGeneration(idUS))
	}

	// 3. 本机按地区停用 JP 节点，同样应关闭在用拨号器、递增代数并触发回调。
	rdJP, err := svc.DialNodeByID(ctx, idJP)
	if err != nil {
		t.Fatalf("打开 JP 节点拨号器失败：%v", err)
	}
	defer rdJP.Close()
	if _, err := svc.ToggleRegionNodes(ctx, "JP", false, "admin"); err != nil {
		t.Fatalf("按地区停用 JP 失败：%v", err)
	}
	if !rdJP.IsClosed() || svc.DialerGeneration(idJP) != 1 {
		t.Fatalf("按地区停用后 JP 拨号器应关闭且代数递增为 1：closed=%v gen=%d", rdJP.IsClosed(), svc.DialerGeneration(idJP))
	}

	cbMu.Lock()
	got := append([][]string(nil), cbBatches...)
	cbMu.Unlock()
	want := [][]string{{idUS}, {idJP}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("本机主动停用触发的失效回调序列不符：期望 %v，实际 %v", want, got)
	}
}
