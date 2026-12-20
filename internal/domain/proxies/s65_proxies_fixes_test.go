// 本文件为 S65 代理节点更新自环标注（S64-A30-07）与禁直连强约束（P2-019/s64-a-5-04）的先红后绿回归测试。
package proxies

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestS65A3007UpdateNodeAnnotatesSelfLoop(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dir, "s65_proxies_loop.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	vault := core.NewVaultWithSecret(dir, "S65-PROXIES-TEST-MASTER-KEY-ONLY")
	// 注入宿主机自环地址 198.51.100.77，确保测试离线且确定性命中自环检测。
	svc := NewService(store, vault, WithHostPublicIPs("198.51.100.77"))

	encCfg, err := vault.Encrypt(`{"protocol":"trojan","server":"198.51.100.77","port":443,"password":"FAKE-PASS-TEST-ONLY","tls":true}`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions(id, name, source_type, url_encrypted, enabled, node_count, region_count, created_at, updated_at)
		VALUES('psub-s65', '自环测试订阅', 'manual', '', 1, 1, 1, '2026-12-20T00:00:00Z', '2026-12-20T00:00:00Z');
		INSERT INTO proxy_nodes(id, subscription_id, name, protocol, server, port, config_encrypted, region_code, region_label, region_flag, colab_recommended, enabled, created_at, updated_at)
		VALUES('pnode-s65-loop', 'psub-s65', 'SE-Loop-Old', 'trojan', '198.51.100.77', 443, ?, 'SE', '瑞典', '🇸🇪', 1, 1, '2026-12-20T00:00:00Z', '2026-12-20T00:00:00Z');
	`, encCfg); err != nil {
		t.Fatal(err)
	}

	newName := "SE-Loop-Renamed"
	updated, err := svc.UpdateNode(ctx, "pnode-s65-loop", UpdateNodeInput{Name: &newName}, "admin")
	if err != nil {
		t.Fatalf("UpdateNode 失败: %v", err)
	}
	if !updated.SelfLoop {
		t.Fatalf("S64-A30-07 UpdateNode 返回未标注 self_loop=true: %+v", updated)
	}
	// 无变更分支也必须保留真实 self_loop=true。
	noop, err := svc.UpdateNode(ctx, "pnode-s65-loop", UpdateNodeInput{Name: &newName}, "admin")
	if err != nil {
		t.Fatalf("UpdateNode noop 失败: %v", err)
	}
	if !noop.SelfLoop {
		t.Fatalf("S64-A30-07 UpdateNode 无变更分支返回未标注 self_loop=true: %+v", noop)
	}
}

func TestS65P2019ListRegionCandidatesForbidsDirectWhenIncludeDirectFalse(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(dir, "s65_proxies_direct.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	vault := core.NewVaultWithSecret(dir, "S65-PROXIES-DIRECT-TEST-KEY-ONLY")
	svc := NewService(store, vault)

	slots, err := svc.ListRegionCandidates(ctx, []string{"DIRECT", "US"}, false)
	if err != nil {
		t.Fatalf("ListRegionCandidates 失败: %v", err)
	}
	for _, slot := range slots {
		if slot.IsDirect || slot.RegionCode == "DIRECT" {
			t.Fatalf("P2-019 includeDirect=false 时即使 regionCodes 含 DIRECT 也绝不可放行直连槽位: %+v", slots)
		}
	}
}
