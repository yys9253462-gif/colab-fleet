// 本文件为代理节点池主从强一致读、全量本地拨号器失效、并发测活防乱序与跨地区改名驱逐的专项回归单测。
package proxies_test

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// TestR29PrimaryReadConsistencyUnderReplicaLag 验证 M-03：
// 模拟只读从库（ReadSQL）存在主从复制延迟：
// 1. 主库刚写入的新节点从库尚未可见时，DialNodeByID 与 PickRegionDialer 仍可正常建连，不再误报节点不存在；
// 2. 主库已停用的节点从库仍显示 enabled=1 时，DialNodeByID 与准入复核强制拦截，消除停用绕过；
// 3. 同步写入后返回结果直读主写库，不回显陈旧节点数。
func TestR29PrimaryReadConsistencyUnderReplicaLag(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)

	// 打开第二份独立的滞后只读数据库挂到 ReadSQL，模拟主从复制延迟窗口。
	staleStore, err := db.Open(ctx, filepath.Join(t.TempDir(), "stale_replica.db"), "")
	if err != nil {
		t.Fatalf("打开模拟滞后从库失败：%v", err)
	}
	t.Cleanup(func() { _ = staleStore.Close() })

	origReadSQL := env.store.ReadSQL
	env.store.ReadSQL = staleStore.SQL
	t.Cleanup(func() { env.store.ReadSQL = origReadSQL })

	// 1. 仅向主库导入订阅（滞后从库中该表为空），验证选槽、按 ID 拨号、按地区优选与同步写后即读均读取主库。
	created, err := env.proxySvc.CreateSubscription(ctx, proxies.CreateSubscriptionInput{
		Name:    "主从延迟强一致测试",
		Content: "http://user1:FAKE-LAG-PASS-1@93.184.216.34:8080#US-Primary-Only",
	}, "admin")
	if err != nil {
		t.Fatalf("导入主库订阅失败：%v", err)
	}
	subID := created.Subscription.ID

	slots, err := env.proxySvc.ListRegionCandidates(ctx, []string{"US"}, false)
	if err != nil || len(slots) != 1 || len(slots[0].Candidates) != 1 {
		t.Fatalf("主库选槽失败：slots=%+v err=%v", slots, err)
	}
	nodeID := slots[0].Candidates[0].NodeID

	rd, err := env.proxySvc.DialNodeByID(ctx, nodeID)
	if err != nil {
		t.Fatalf("从库未同步时 DialNodeByID 必须读取主库成功，实际失败：%v", err)
	}
	_ = rd.Close()

	rdPicked, err := env.proxySvc.PickRegionDialer(ctx, "US")
	if err != nil {
		t.Fatalf("从库未同步时 PickRegionDialer 必须读取主库成功，实际失败：%v", err)
	}
	_ = rdPicked.Close()

	// 写后即读：覆盖订阅正文后应直接从主库返回最新 2 节点，而非滞后从库的 0 节点或旧记录。
	updatedSub, err := env.proxySvc.UpdateSubscriptionContent(ctx, subID,
		"http://user1:FAKE-LAG-PASS-1@93.184.216.34:8080#US-Primary-Only\nhttp://user2:FAKE-LAG-PASS-2@93.184.216.35:8080#JP-Primary-Only",
		"admin")
	if err != nil {
		t.Fatalf("原位更新粘贴订阅失败：%v", err)
	}
	if updatedSub.NodeCount != 2 || updatedSub.RegionCount != 2 {
		t.Fatalf("写后即读未命中主写库：期望 2 节点 2 地区，实际 %+v", updatedSub)
	}

	// 2. 反向模拟“主库已停用、从库仍滞后显示启用”：向滞后从库植入同名 enabled=1 假旧行，同时在主库停用该节点。
	var cfgEnc, createdAt, updatedAt string
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT config_encrypted, created_at, updated_at FROM proxy_nodes WHERE id = ?`, nodeID).Scan(&cfgEnc, &createdAt, &updatedAt); err != nil {
		t.Fatalf("读取主库节点快照失败：%v", err)
	}
	_, _ = staleStore.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		VALUES (?, '滞后旧订阅', 'content', '', 1, 1, 1, ?, ?)
	`, subID, createdAt, updatedAt)
	_, _ = staleStore.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended,
			server, port, config_encrypted, enabled, created_at, updated_at
		) VALUES (?, ?, 'US-Primary-Only', 'http', 'US', '美国', '🇺🇸', 1, '93.184.216.34', 8080, ?, 1, ?, ?)
	`, nodeID, subID, cfgEnc, createdAt, updatedAt)

	disabled := false
	if _, err := env.proxySvc.UpdateNode(ctx, nodeID, proxies.UpdateNodeInput{Enabled: &disabled}, "admin"); err != nil {
		t.Fatalf("主库停用节点失败：%v", err)
	}
	if _, err := env.proxySvc.DialNodeByID(ctx, nodeID); !errors.Is(err, proxies.ErrNoAvailableNode) {
		t.Fatalf("主库停用后即使从库滞后为 enabled=1，DialNodeByID 也必须拒绝并返回 ErrNoAvailableNode，实际：%v", err)
	}
}

// TestR29InvalidateAllLocalNodesBumpsGlobalGenWithoutCallbackLoop 验证 VER-P2-03 / M-03：
// InvalidateAllLocalNodes 关闭本机全部活跃拨号器、推进所有节点（含未知 ID）的全局代数，且不触发对外广播回调。
func TestR29InvalidateAllLocalNodesBumpsGlobalGenWithoutCallbackLoop(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	svc := env.proxySvc

	var cbCount atomic.Int32
	svc.SetOnNodesInvalidated(func(_ []string) {
		cbCount.Add(1)
	})

	created, err := svc.CreateSubscription(ctx, proxies.CreateSubscriptionInput{
		Name:    "全量本机失效测试",
		Content: "http://93.184.216.34:8080#US-All-1\nhttp://93.184.216.35:8080#JP-All-2",
	}, "admin")
	if err != nil {
		t.Fatalf("导入订阅失败：%v", err)
	}
	nodes, err := svc.ListNodes(ctx, proxies.NodeFilter{SubscriptionID: created.Subscription.ID})
	if err != nil || len(nodes) != 2 {
		t.Fatalf("查询节点失败：len=%d err=%v", len(nodes), err)
	}

	rd1, err := svc.DialNodeByID(ctx, nodes[0].ID)
	if err != nil {
		t.Fatalf("打开节点 1 失败：%v", err)
	}
	defer rd1.Close()
	rd2, err := svc.DialNodeByID(ctx, nodes[1].ID)
	if err != nil {
		t.Fatalf("打开节点 2 失败：%v", err)
	}
	defer rd2.Close()

	beforeUnknown := svc.DialerGeneration("pnode-never-seen-yet")
	closed := svc.InvalidateAllLocalNodes()
	if closed != 2 {
		t.Fatalf("期望关闭 2 个活跃拨号器，实际=%d", closed)
	}
	if !rd1.IsClosed() || !rd2.IsClosed() {
		t.Fatalf("全量失效后所有活跃拨号器必须立即关闭：rd1=%v rd2=%v", rd1.IsClosed(), rd2.IsClosed())
	}
	if svc.DialerGeneration(nodes[0].ID) != 1 || svc.DialerGeneration(nodes[1].ID) != 1 {
		t.Fatalf("全量失效后节点代数必须递增至 1：g1=%d g2=%d", svc.DialerGeneration(nodes[0].ID), svc.DialerGeneration(nodes[1].ID))
	}
	if afterUnknown := svc.DialerGeneration("pnode-never-seen-yet"); afterUnknown <= beforeUnknown {
		t.Fatalf("全局代数递增后未知节点 ID 也必须单调递增：before=%d after=%d", beforeUnknown, afterUnknown)
	}
	if cbCount.Load() != 0 {
		t.Fatalf("InvalidateAllLocalNodes 绝不能触发对外广播回调，实际调用=%d", cbCount.Load())
	}
}

// TestR29ConcurrentTestNodesPreventsOutOfOrderOverwrite 验证 P2-07：
// 慢速失败测活先启动、快速成功测活后启动并先完成，慢测活晚到绝不能用旧失败结果覆写新健康态；
// 随后串行发起的新一次失败测活仍可正常落库更新。
func TestR29ConcurrentTestNodesPreventsOutOfOrderOverwrite(t *testing.T) {
	ctx := context.Background()
	proxyAddr, closeProxy := startLocalHTTPProxy(t)
	defer closeProxy()

	var reqSeq atomic.Int32
	slowStarted := make(chan struct{})
	releaseSlow := make(chan struct{})

	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := reqSeq.Add(1)
		switch n {
		case 1:
			// 第 1 次测活（先启动的慢失败）：先阻塞等待第 2 次测活完成，再返回 500。
			close(slowStarted)
			<-releaseSlow
			w.WriteHeader(http.StatusInternalServerError)
		case 2:
			// 第 2 次测活（后启动的快成功）：立刻返回 200。
			w.WriteHeader(http.StatusOK)
		default:
			// 第 3 次测活（串行更新）：返回 503 验证非乱序更新正常生效。
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer targetSrv.Close()

	env := setupTestEnv(
		t,
		proxies.WithTestTargetURL(targetSrv.URL),
		proxies.WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)
	pHost, pPortStr, err := net.SplitHostPort(proxyAddr)
	if err != nil {
		t.Fatalf("拆分本地代理地址失败：%v", err)
	}
	pPort, _ := strconv.Atoi(pPortStr)
	nowISO := core.UTCNowISO()
	cfgEnc, err := env.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	if err != nil {
		t.Fatalf("加密本地测试代理配置失败：%v", err)
	}
	const nodeID = "pnode-race-01"
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, node_count, region_count, enabled, created_at, updated_at)
		VALUES ('psub-race', '并发测活乱序防护', 'content', '', 1, 1, 1, ?, ?)
	`, nowISO, nowISO); err != nil {
		t.Fatalf("写入测试订阅失败：%v", err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended,
			server, port, config_encrypted, enabled, created_at, updated_at
		) VALUES (?, 'psub-race', 'US-Race-Node', 'http', 'US', '美国', '🇺🇸', 1, ?, ?, ?, 1, ?, ?)
	`, nodeID, pHost, pPort, cfgEnc, nowISO, nowISO); err != nil {
		t.Fatalf("写入测试节点失败：%v", err)
	}

	var slowWg sync.WaitGroup
	var slowErr error
	slowWg.Add(1)
	go func() {
		defer slowWg.Done()
		_, slowErr = env.proxySvc.TestNodes(ctx, proxies.TestNodesInput{NodeIDs: []string{nodeID}, TimeoutSeconds: 5}, "admin")
	}()

	select {
	case <-slowStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("等待慢测活启动超时")
	}

	// 启动第 2 次快测活并等待其写库完成。
	fastRes, err := env.proxySvc.TestNodes(ctx, proxies.TestNodesInput{NodeIDs: []string{nodeID}, TimeoutSeconds: 5}, "admin")
	if err != nil || fastRes.Healthy != 1 {
		t.Fatalf("后启动的快测活应成功：res=%+v err=%v", fastRes, err)
	}

	// 放行先启动的慢失败测活并等待完成。
	close(releaseSlow)
	slowWg.Wait()
	if slowErr != nil {
		t.Fatalf("慢测活执行本身不应返回系统错误：%v", slowErr)
	}

	// 核验数据库：健康状态必须依然保持 last_test_ok=1，绝不能被旧慢失败反杀覆写！
	var okVal int
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(last_test_ok, -1) FROM proxy_nodes WHERE id = ?`, nodeID).Scan(&okVal); err != nil {
		t.Fatalf("查询节点健康态失败：%v", err)
	}
	if okVal != 1 {
		t.Fatalf("并发慢失败旧测活竟覆写了更新的健康状态：期望 last_test_ok=1，实际 %d", okVal)
	}

	// 反向验证：此后新发起的串行失败测活（代际更大）必须正常写入 last_test_ok=0。
	serialRes, err := env.proxySvc.TestNodes(ctx, proxies.TestNodesInput{NodeIDs: []string{nodeID}, TimeoutSeconds: 5}, "admin")
	if err != nil || serialRes.Failed != 1 {
		t.Fatalf("串行新测活预期失败结果：res=%+v err=%v", serialRes, err)
	}
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(last_test_ok, -1) FROM proxy_nodes WHERE id = ?`, nodeID).Scan(&okVal); err != nil {
		t.Fatalf("查询串行测活后健康态失败：%v", err)
	}
	if okVal != 0 {
		t.Fatalf("串行新测活应正常更新为不健康（0），实际 %d", okVal)
	}
}

// TestR29InplaceRegionChangeEvictsOldDialer 验证 P2-07：
// 订阅原位改名跨地区（如 US 改为受限区 HK，凭据不变）时，必须关闭既有 US 拨号器并推进节点代数。
func TestR29InplaceRegionChangeEvictsOldDialer(t *testing.T) {
	ctx := context.Background()
	env := setupTestEnv(t)
	svc := env.proxySvc

	created, err := svc.CreateSubscription(ctx, proxies.CreateSubscriptionInput{
		Name:    "跨地区原位改名驱逐",
		Content: "http://user1:FAKE-KEEP-PASS@93.184.216.34:8080#US-Edge-01",
	}, "admin")
	if err != nil {
		t.Fatalf("导入初始订阅失败：%v", err)
	}
	nodes, err := svc.ListNodes(ctx, proxies.NodeFilter{SubscriptionID: created.Subscription.ID})
	if err != nil || len(nodes) != 1 {
		t.Fatalf("查询节点失败：len=%d err=%v", len(nodes), err)
	}
	nodeID := nodes[0].ID

	rd, err := svc.DialNodeByID(ctx, nodeID)
	if err != nil {
		t.Fatalf("打开 US 拨号器失败：%v", err)
	}
	defer rd.Close()

	// 凭据不变，仅原位改名为香港受限区。
	if _, err := svc.UpdateSubscriptionContent(ctx, created.Subscription.ID, "http://user1:FAKE-KEEP-PASS@93.184.216.34:8080#HK-Edge-01", "admin"); err != nil {
		t.Fatalf("原位跨地区改名同步失败：%v", err)
	}
	if !rd.IsClosed() || svc.DialerGeneration(nodeID) != 1 {
		t.Fatalf("原位跨地区改名后必须驱逐旧拨号器并递增代数：closed=%v gen=%d", rd.IsClosed(), svc.DialerGeneration(nodeID))
	}
}
