package proxies

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func TestExplicitDisableClosesLocalHandleAfterPeerAlreadyDisabled(t *testing.T) {
	e := newPhase2ProxyEnv(t)
	ctx := t.Context()
	if _, err := e.store.SQL.Exec("INSERT INTO proxy_subscriptions(id,name,created_at,updated_at) VALUES('fixture','演练订阅','','')"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("INSERT INTO proxy_nodes(id,subscription_id,name,protocol,enabled,created_at,updated_at) VALUES('node','fixture','演练节点','http',1,'','')"); err != nil {
		t.Fatal(err)
	}
	// 仅登记一个没有底层网络实例的句柄，模拟另一面板进程之前取得的本地资源。
	handle := e.svc.trackDialer(&RegionDialer{NodeID: "node", Dialer: &proxycore.Dialer{}})
	t.Cleanup(func() { _ = handle.Close() })
	if _, err := e.store.SQL.Exec("UPDATE proxy_nodes SET enabled=0 WHERE id='node'"); err != nil {
		t.Fatal(err)
	}
	disabled := false
	if _, err := e.svc.UpdateNode(ctx, "node", UpdateNodeInput{Enabled: &disabled}, "test"); err != nil {
		t.Fatal(err)
	}
	if n := e.svc.LiveDialerCountForTest("node"); n != 0 {
		t.Fatalf("节点已停用且再次明确要求停用，本地还留有 %d 个句柄", n)
	}
}
