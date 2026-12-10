package proxies

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestProxyPanelReadsCommittedNodesWhileWriterIsBusy(t *testing.T) {
	env := newPhase2ProxyEnv(t)
	if _, err := env.store.SQL.Exec(`INSERT INTO proxy_subscriptions (id,name,created_at,updated_at)
		VALUES ('s1','当地测试订阅',CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec(`INSERT INTO proxy_nodes
		(id,subscription_id,name,protocol,region_code,enabled,last_test_ok,created_at,updated_at)
		VALUES ('p1','s1','测试节点','http','JP',1,1,CURRENT_TIMESTAMP,CURRENT_TIMESTAMP)`); err != nil {
		t.Fatal(err)
	}
	tx, err := env.store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE proxy_nodes SET enabled=0 WHERE id='p1'`); err != nil {
		t.Fatal(err)
	}

	get := func(t *testing.T, path string, dest any) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		defer cancel()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+env.token)
		response := httptest.NewRecorder()
		start := time.Now()
		env.router.ServeHTTP(response, req)
		t.Logf("HTTP %d，用时 %s", response.Code, time.Since(start))
		if response.Code != http.StatusOK {
			t.Fatalf("写事务未提交时读取 %s 返回 %d", path, response.Code)
		}
		if err := json.Unmarshal(response.Body.Bytes(), dest); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("概览", func(t *testing.T) {
		var panel OverviewOut
		get(t, "/api/proxies/overview", &panel)
		if panel.TotalSubscriptions != 1 || panel.TotalNodes != 1 || panel.HealthyNodes != 1 ||
			len(panel.Subscriptions) != 1 || panel.Subscriptions[0].HealthyNodeCount != 1 ||
			len(panel.Regions) != 1 || panel.Regions[0].EnabledNodes != 1 {
			t.Errorf("概览未读到已提交的订阅、节点和地区统计")
		}
	})
	t.Run("订阅", func(t *testing.T) {
		var result subscriptionsListOutput
		get(t, "/api/proxies/subscriptions", &result.Body)
		if result.Body.Total != 1 || len(result.Body.Items) != 1 || result.Body.Items[0].HealthyNodeCount != 1 {
			t.Errorf("订阅应有一个健康节点")
		}
	})
	t.Run("节点筛选", func(t *testing.T) {
		var result listNodesHTTPOutput
		get(t, "/api/proxies/nodes?region_code=jp&enabled_only=true&healthy_only=true", &result.Body)
		if result.Body.Total != 1 || len(result.Body.Items) != 1 || result.Body.Items[0].ID != "p1" {
			t.Errorf("筛选后应返回已提交的启用节点")
		}
	})
}
