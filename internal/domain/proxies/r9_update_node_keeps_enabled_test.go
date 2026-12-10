// 本文件验证只改节点名称时不会把并发停用的节点重新启用。
package proxies_test

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
)

func TestR9RenameDoesNotReEnableDisabledNode(t *testing.T) {
	env := setupTestEnv(t)
	ctx := context.Background()
	now := core.UTCNowISO()
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO proxy_subscriptions (id, name, source_type, enabled, created_at, updated_at) VALUES ('sub-r9', 'r9', 'content', 1, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, server, port, config_encrypted, enabled, created_at, updated_at)
		VALUES ('pn-r9', 'sub-r9', 'JP-01', 'http', 'JP', '日本', '🇯🇵', '203.0.113.9', 8080, 'enc', 1, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	// 模拟改名请求读取之后、写回之前，节点被地区批量停用。
	if _, err := env.proxySvc.ToggleRegionNodes(ctx, "JP", false, "admin"); err != nil {
		t.Fatal(err)
	}
	name := "JP-renamed"
	if _, err := env.proxySvc.UpdateNode(ctx, "pn-r9", proxies.UpdateNodeInput{Name: &name}, "admin"); err != nil {
		t.Fatal(err)
	}
	var enabled int
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT enabled FROM proxy_nodes WHERE id = 'pn-r9'`).Scan(&enabled); err != nil {
		t.Fatal(err)
	}
	if enabled != 0 {
		t.Fatal("只改名称不应把已停用节点重新启用")
	}
}
