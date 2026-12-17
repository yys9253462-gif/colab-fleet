package deployments

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestStopActiveBatchesAndRollback(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "test.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := store.SQL.Exec(q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,created_at) VALUES
		('shared','','a','','["chat"]','["Qwen/Qwen3-8B"]',''),
		('manual','','b','','["chat"]','["Qwen/Qwen3-8B"]',''),
		('history','','c','','["chat"]','["Qwen/Qwen3-8B"]','')`)
	exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,created_at)
		VALUES ('history','','','n','Qwen/Qwen3-8B','failed','history','')`)
	targets := make([]StopTarget, 301)
	for i := range targets {
		id := fmt.Sprintf("d-%d", i)
		targets[i] = StopTarget{ID: id, LogsJSON: fmt.Sprintf(`["%s"]`, id)}
		exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,created_at)
			VALUES (?,'','','n','Qwen/Qwen3-8B','running','shared','')`, id)
	}
	// 所有批次都已更新后，最后一个活跃引用消失时才应停用共享密钥。
	exec(`CREATE TRIGGER block_disable BEFORE UPDATE ON gateway_keys BEGIN SELECT RAISE(ABORT, 'blocked'); END`)
	for _, blocked := range []bool{true, false} {
		tx, err := store.SQL.Begin()
		if err != nil {
			t.Fatal(err)
		}
		count, err := StopActiveInTx(ctx, tx, targets)
		want, enabled := len(targets), 0
		if blocked {
			if err == nil {
				tx.Rollback()
				t.Fatal("回收失败未返回错误")
			}
			if err := tx.Rollback(); err != nil {
				t.Fatal(err)
			}
			want, enabled = 0, 1
			exec("DROP TRIGGER block_disable")
		} else if err != nil {
			tx.Rollback()
			t.Fatal(err)
		} else if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var stopped, shared, unrelated int
		err = store.SQL.QueryRow(`SELECT
			(SELECT COUNT(*) FROM recipe_deployments WHERE status='stopped' AND logs_json='["'||id||'"]'),
			(SELECT enabled FROM gateway_keys WHERE id='shared'),
			(SELECT SUM(enabled) FROM gateway_keys WHERE id IN ('manual','history'))`).Scan(&stopped, &shared, &unrelated)
		if err != nil || count != want || stopped != want || shared != enabled || unrelated != 2 {
			t.Fatalf("回滚=%t，返回=%d，已停=%d，共享=%d，无关=%d，err=%v", blocked, count, stopped, shared, unrelated, err)
		}
	}
}
