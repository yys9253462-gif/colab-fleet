package proxies_test

import (
	"encoding/json"
	"fmt"
	"testing"
)

const failedNodesRoute = "/api/proxies/nodes/failed"

func TestFailedBatchProtectsNewHealth(t *testing.T) {
	for _, action := range []string{"disable", "delete"} {
		t.Run(action, func(t *testing.T) {
			env := setupTestEnv(t)
			sql := env.store.SQL
			if _, err := sql.Exec(`INSERT INTO proxy_subscriptions(id,name,source_type,created_at,updated_at,node_count,region_count)
    VALUES('batch','合成订阅','raw','','',4,2)`); err != nil {
				t.Fatal(err)
			}
			if _, err := sql.Exec(`INSERT INTO proxy_nodes(id,subscription_id,name,protocol,server,port,enabled,last_test_ok,region_code,created_at,updated_at) VALUES
    ('a','batch','甲','http','127.0.0.1',18080,1,1,'JP','',''),
    ('b','batch','乙','http','127.0.0.1',18081,1,0,'US','',''),
    ('c','batch','丙','http','127.0.0.1',18082,1,NULL,'JP','',''),
    ('d','batch','丁','http','127.0.0.1',18083,1,0,'JP','','')`); err != nil {
				t.Fatal(err)
			}
			body := map[string]any{"action": action, "node_ids": []string{"a", "b", "b", "c", "gone"}}
			for pass := 1; pass <= 2; pass++ {
				result := env.doJSON(t, "POST", failedNodesRoute, body, true)
				if result.Code != 200 {
					t.Fatalf("未返回批次处理回执，HTTP %d", result.Code)
				}
				var receipt struct {
					Changed int `json:"updated_count"`
					Skipped int `json:"skipped_count"`
				}
				if err := json.Unmarshal(result.Body.Bytes(), &receipt); err != nil {
					t.Fatal(err)
				}
				if receipt.Changed != 2-pass || receipt.Skipped != 2+pass {
					t.Fatalf("第 %d 次回执不符，更新 %d 跳过 %d", pass, receipt.Changed, receipt.Skipped)
				}
			}
			var untouched, stale, remaining, regions int
			if err := sql.QueryRow(`SELECT (SELECT count(*) FROM proxy_nodes WHERE id IN ('a','c','d') AND enabled=1),
    (SELECT count(*) FROM proxy_nodes WHERE id='b' AND enabled=1), node_count,region_count FROM proxy_subscriptions WHERE id='batch'`).Scan(&untouched, &stale, &remaining, &regions); err != nil {
				t.Fatal(err)
			}
			expected, areas := 4, 2
			if action == "delete" {
				expected, areas = 3, 1
			}
			if untouched != 3 || stale != 0 || remaining != expected || regions != areas {
				t.Fatalf("保护 %d，未处理 %d，订阅 %d 个节点 %d 个地区", untouched, stale, remaining, regions)
			}
		})
	}
}

func TestFailedBatchAtomicAcrossChunks(t *testing.T) {
	env := setupTestEnv(t)
	db := env.store.SQL
	if _, err := db.Exec(`INSERT INTO proxy_subscriptions(id,name,source_type,created_at,updated_at,node_count,region_count) VALUES('many','同一订阅','raw','','',601,1)`); err != nil {
		t.Fatal(err)
	}
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	ids := make([]string, 601)
	for i := range ids {
		ids[i] = fmt.Sprintf("row-%03d", i)
		if _, err := tx.Exec(`INSERT INTO proxy_nodes(id,subscription_id,name,protocol,server,port,enabled,last_test_ok,region_code,created_at,updated_at)
    VALUES(?,'many','演练','http','127.0.0.1',?,1,0,'JP','','')`, ids[i], 18080+i); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TRIGGER fail_final BEFORE DELETE ON proxy_nodes WHEN OLD.id='row-600' BEGIN SELECT RAISE(ABORT,'fixture'); END`); err != nil {
		t.Fatal(err)
	}
	body := map[string]any{"action": "delete", "node_ids": ids}
	if code := env.doJSON(t, "POST", failedNodesRoute, body, true).Code; code != 500 {
		t.Fatalf("后段写入失败应明确报错，HTTP %d", code)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM proxy_nodes").Scan(&n); err != nil || n != len(ids) {
		t.Fatalf("失败后节点残留数 %d，%v", n, err)
	}
	if _, err = db.Exec("DROP TRIGGER fail_final"); err != nil {
		t.Fatal(err)
	}
	if code := env.doJSON(t, "POST", failedNodesRoute, body, true).Code; code != 200 {
		t.Fatalf("重试失败 HTTP %d", code)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM proxy_nodes").Scan(&n); err != nil || n != 0 {
		t.Fatalf("重试后残留数 %d，%v", n, err)
	}
}
