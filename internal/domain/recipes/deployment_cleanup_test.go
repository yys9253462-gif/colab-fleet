package recipes

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 只统计单连接的业务语句，不计 BEGIN、COMMIT 和夹具准备，不保存参数。
type cleanupCounter struct {
	base  driver.Driver
	dsn   string
	calls int
}

func (c *cleanupCounter) Driver() driver.Driver { return c.base }

func (c *cleanupCounter) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &cleanupConn{conn, c}, nil
}

type cleanupConn struct {
	driver.Conn
	counter *cleanupCounter
}

func (c *cleanupConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	c.counter.calls++
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}

func (c *cleanupConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	c.counter.calls++
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
}

func TestDeploymentCleanupBatch(t *testing.T) {
	for _, path := range []string{"节点级联", "替换回写"} {
		t.Run(path, func(t *testing.T) {
			ctx := context.Background()
			_, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
			insertTestNode(t, store, "batch", "测试卡", "G4", 96, 236, "simulation", core.UTCNowISO())
			counter := &cleanupCounter{base: store.SQL.Driver(), dsn: store.DSN}
			conn := sql.OpenDB(counter)
			conn.SetMaxOpenConns(1)
			defer conn.Close()
			svc := &Service{store: &db.Store{SQL: conn}}
			const size = 60
			for i := 0; i < size; i++ {
				id := fmt.Sprintf("batch-%03d", i)
				if _, err := conn.Exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,created_at) VALUES (?, 'test', ?, '', '["chat"]', '["Qwen/Qwen3-8B"]', '')`, id, id); err != nil {
					t.Fatal(err)
				}
				if _, err := conn.Exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,mode,created_at) VALUES (?, 'r', 'test', 'batch', 'Qwen/Qwen3-8B', ?, ?, 'simulation', '')`, id, core.ActiveDeploymentStatuses[i%6], id); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := conn.Exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,status,api_key_id,created_at) VALUES ('other','r','test','elsewhere','loading','batch-000','')`); err != nil {
				t.Fatal(err)
			}
			deps, err := svc.listNodeActiveDeployments(ctx, "batch", "simulation")
			if err != nil || len(deps) != size {
				t.Fatalf("部署数=%d, err=%v", len(deps), err)
			}
			counter.calls = 0
			if path == "节点级联" {
				tx, err := conn.Begin()
				if err != nil {
					t.Fatal(err)
				}
				defer tx.Rollback()
				if n, err := pool.CascadeStopNodeDeploymentsInTx(ctx, tx, "batch", "test", "now"); err != nil || n != size {
					t.Fatalf("停止数=%d, err=%v", n, err)
				}
				if err := tx.Commit(); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := svc.settleGPUChange(ctx, "batch", "simulation", deps); err != nil {
					t.Fatal(err)
				}
			}
			t.Logf("%d 个部署，回写 SQL %d 条", size, counter.calls)
			if counter.calls > 3 {
				t.Errorf("回写 SQL 超过 3 条")
			}
			var stopped, disabled int
			if err := conn.QueryRow(`SELECT COUNT(*),SUM(CASE WHEN k.enabled=0 AND k.id<>'batch-000' THEN 1 ELSE 0 END) FROM recipe_deployments d JOIN gateway_keys k ON k.id=d.api_key_id WHERE d.node_id='batch' AND d.status='stopped' AND (k.id<>'batch-000' OR k.enabled=1)`).Scan(&stopped, &disabled); err != nil || stopped != size || disabled != size-1 {
				t.Fatalf("停止=%d, 停用=%d, err=%v", stopped, disabled, err)
			}
		})
	}
}

func TestReplacementCleanupUsesCommittedBindings(t *testing.T) {
	svc, store, deployed := runningStopFixture(t, 9111, 9112)
	ctx := context.Background()
	deps, err := svc.listNodeActiveDeployments(ctx, "node-stop-receipt", "live")
	if err != nil || len(deps) != 2 {
		t.Fatalf("部署数=%d, err=%v", len(deps), err)
	}
	// 远端回执晚到：第一条已换绑新的同模型部署专属密钥，第二条已经失败。旧绑定和已结束的记录都不应被本次回执修改。
	allowedJSON, err := json.Marshal([]string{deployed[0].ModelName})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,created_at) VALUES ('new-binding','test','fake','','["chat"]',?,'')`, string(allowedJSON)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`UPDATE recipe_deployments SET api_key_id='new-binding' WHERE id=?`, deps[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`UPDATE recipe_deployments SET status='failed' WHERE id=?`, deps[1].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.settleGPUChange(ctx, "node-stop-receipt", "live", deps); err != nil {
		t.Fatal(err)
	}
	var enabled, otherDisabled int
	var status string
	if err := store.SQL.QueryRow(`SELECT (SELECT enabled FROM gateway_keys WHERE id='new-binding'), (SELECT COUNT(*) FROM gateway_keys WHERE enabled=0 AND id<>'new-binding'), status FROM recipe_deployments WHERE id=?`, deps[1].ID).Scan(&enabled, &otherDisabled, &status); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 || otherDisabled != 0 || status != "failed" {
		t.Fatalf("当前绑定启用=%d，无关停用=%d，已结束状态=%s", enabled, otherDisabled, status)
	}
}
