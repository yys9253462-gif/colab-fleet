package mcp

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMCPReadListCountUsesPageSnapshot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "snapshot.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	insert := func(id string) error {
		_, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,source_type,gpu_type,status,mode,last_heartbeat_at,created_at,updated_at)
			VALUES(?,?,'colab','T4-16GB','running','simulation','','','')`, id, id)
		return err
	}
	for _, id := range []string{"a", "b"} {
		if err := insert(id); err != nil {
			t.Fatal(err)
		}
	}
	svc := NewService(store)
	query := listQuery{columns: "id", from: " FROM pool_nodes WHERE mode=?", orderBy: "id DESC", args: []any{"simulation"}}
	result, err := svc.readListPage(ctx, "simulation", map[string]any{"limit": float64(1)}, query, func(rows *sql.Rows) (map[string]any, error) {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		// 第一行已在页查询中取得，再提交一条新记录。随后计数必须继续使用原先读视图。
		if err := insert("c"); err != nil {
			return nil, err
		}
		return map[string]any{"id": id}, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	items := result["items"].([]map[string]any)
	if result["total"] != int64(2) || len(items) != 1 || items[0]["id"] != "b" {
		t.Errorf("首行与总数来自不同提交：%v", result)
	}
	var latest int
	if err := store.Reader().QueryRowContext(ctx, "SELECT COUNT(*) FROM pool_nodes WHERE mode='simulation'").Scan(&latest); err != nil || latest != 3 {
		t.Fatalf("并发写入未生效：总数 %d，错误 %v", latest, err)
	}
}
