// 本文件验证：扫描发现的本站未登记运行时直接纳管为正常运行卡（开启保活、真实开卡时间、按机房标注区域），
// 历史遗留的游离卡也会被升级为正常卡；只扫描指定账号时不触碰其他账号。
package pool

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestR15ScanAdoptsUntrackedRuntimeAsNormalRunningCard(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "acc-a7", "original-node", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
	grabbed := time.Now().UTC().Add(-2 * time.Hour).Format("2006-01-02T15:04:05Z")
	env.op.orphans["acc-a7"] = []RemoteAssignment{{
		ColabEndpoint: "gpu-g4-s-use5a3-fixture", CLISessionName: "nexus-fixture", GPUType: "G4-Blackwell-96GB",
		VRAMTotalGB: 96, CUPerHour: 12.35, CreatedAt: grabbed,
	}}
	out, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-a7"}, "test")
	if err != nil || out.OrphansFound != 1 {
		t.Fatalf("扫描结果异常: %+v err=%v", out, err)
	}
	var id, status, region, created, session string
	var keepAlive int
	if err := env.store.SQL.QueryRow(`SELECT id, status, keep_alive_enabled, COALESCE(allocated_region,''), created_at, COALESCE(cli_session_name,'')
		FROM pool_nodes WHERE colab_endpoint='gpu-g4-s-use5a3-fixture'`).Scan(&id, &status, &keepAlive, &region, &created, &session); err != nil {
		t.Fatal(err)
	}
	if status != "running" || keepAlive != 1 || region != "🇺🇸 美国" || created != grabbed || session != "nexus-fixture" || id[:11] != "node-adopt-" {
		t.Fatalf("未纳管为正常卡: id=%s status=%s keepAlive=%d region=%q created=%s session=%s", id, status, keepAlive, region, created, session)
	}
}

func TestR15ExistingOrphanUpgradedToNormalCard(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "acc-a7", "original-node", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
	now := time.Now().UTC().Format("2006-01-02T15:04:05Z")
	if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes (id,name,note,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
		VALUES ('node-orphan-old','游离实例 G4-Blackwell-96GB（A7）','云端游离实例巡检自动发现，请及时核实或释放停费','colab','acc-a7','G4-Blackwell-96GB',96,12.35,'orphan','gpu-g4-s-use5a3-old','live',?,?,?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	grabbed := time.Now().UTC().Add(-90 * time.Minute).Format("2006-01-02T15:04:05Z")
	env.op.orphans["acc-a7"] = []RemoteAssignment{{ColabEndpoint: "gpu-g4-s-use5a3-old", CLISessionName: "nexus-old", GPUType: "G4-Blackwell-96GB", VRAMTotalGB: 96, CUPerHour: 12.35, CreatedAt: grabbed}}
	out, err := env.svc.ScanOrphans(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Items) != 1 || out.Items[0].RegisteredID != "node-orphan-old" {
		t.Errorf("升级回执没有指向保留下来的原节点")
	}
	var count int
	var status, name, note, created string
	var keepAlive int
	_ = env.store.SQL.QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='gpu-g4-s-use5a3-old'`).Scan(&count)
	if err := env.store.SQL.QueryRow(`SELECT status, name, note, keep_alive_enabled, created_at FROM pool_nodes WHERE id='node-orphan-old'`).Scan(&status, &name, &note, &keepAlive, &created); err != nil {
		t.Fatal(err)
	}
	if count != 1 || status != "running" || keepAlive != 1 || note != "" || !strings.HasPrefix(name, "自动纳管 G4-Blackwell-96GB") || created != grabbed {
		t.Fatalf("游离卡未升级: count=%d status=%s keepAlive=%d name=%s note=%q created=%s", count, status, keepAlive, name, note, created)
	}
}

func TestR15ScopedScanSkipsOtherAccounts(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Now().UTC().Format(time.RFC3339)
	seedAccountAndColabNode(t, env.store, "acc-a7", "n1", 100, 3, now, "")
	seedAccountAndColabNode(t, env.store, "acc-other", "n2", 100, 3, now, "")
	env.op.orphans["acc-other"] = []RemoteAssignment{{ColabEndpoint: "gpu-other", CUPerHour: 4}}
	out, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-a7"}, "test")
	if err != nil || out.ScannedAccounts != 1 || out.OrphansFound != 0 {
		t.Fatalf("只应扫描指定账号: %+v err=%v", out, err)
	}
}
