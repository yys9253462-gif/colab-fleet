package pool

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type fakeSSHAndOrphanOperator struct {
	pingedNodes []string
	orphans     []RemoteAssignment
}

func (f *fakeSSHAndOrphanOperator) ReleaseRuntime(_ context.Context, _ ReleaseRuntimeRequest) (bool, error) {
	return true, nil
}

func (f *fakeSSHAndOrphanOperator) PingKeepAlive(_ context.Context, req KeepAliveRequest) (KeepAliveResult, error) {
	f.pingedNodes = append(f.pingedNodes, req.NodeID)
	temp := 51.2
	return KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB:     24,
			VRAMUsedGB:      6.5,
			GPUUtilPercent:  34,
			GPUTemperatureC: &temp,
			DiskTotalGB:     200,
			DiskUsedGB:      45,
		},
	}, nil
}

func (f *fakeSSHAndOrphanOperator) ScanRemoteAssignments(_ context.Context, _ string) ([]RemoteAssignment, error) {
	return f.orphans, nil
}

func TestPhase2CascadeStopDisablesDeploymentKeysOnly(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "pool_cascade_keys.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	evBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = evBus.Close() })
	svc := NewService(store, core.NewVaultWithSecret(tmp, "FAKE-POOL-KEY-TEST-ONLY"), evBus, evBus, core.ModeSimulation, nil)

	now := core.UTCNowISO()
	// 写入两台节点、3 把密钥（专属、复用、手工通用）与 3 个部署。
	stmts := []string{
		`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		 VALUES ('node-c1', '主卡1', 'colab', 'L4-24GB', 24, 'running', 'simulation', '` + now + `', '` + now + `', '` + now + `'),
		        ('node-c2', '主卡2', 'colab', 'L4-24GB', 24, 'running', 'simulation', '` + now + `', '` + now + `', '` + now + `')`,
		`INSERT INTO gateway_keys (id, name, key_prefix, key_hash, allowed_models_json, scopes_json, rate_limit_rpm, enabled, created_at)
		 VALUES ('gwk-only', '部署专属密钥', 'sk-only', 'hash-only', '["model-a"]', '["chat"]', 60, 1, '` + now + `'),
		        ('gwk-shared', '跨部署共享密钥', 'sk-shd', 'hash-shd', '["model-b"]', '["chat"]', 60, 1, '` + now + `'),
		        ('gwk-manual', '手工通用密钥', 'sk-man', 'hash-man', '[]', '["*"]', 60, 1, '` + now + `')`,
		`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, model_name, node_id, node_name, status, api_key_id, logs_json, mode, created_at)
		 VALUES ('dep-only', 'r1', '模型A', 'model-a', 'node-c1', '主卡1', 'running', 'gwk-only', '[]', 'simulation', '` + now + `'),
		        ('dep-shd-1', 'r1', '模型B', 'model-b', 'node-c1', '主卡1', 'running', 'gwk-shared', '[]', 'simulation', '` + now + `'),
		        ('dep-shd-2', 'r1', '模型C', 'model-b', 'node-c2', '主卡2', 'running', 'gwk-shared', '[]', 'simulation', '` + now + `')`,
	}
	for _, s := range stmts {
		if _, err := store.SQL.ExecContext(ctx, s); err != nil {
			t.Fatalf("写入前置夹具失败: %v", err)
		}
	}

	res, err := svc.StopNode(ctx, "node-c1", StopNodeRequest{Reason: "测试级联停服密钥清理"}, "admin")
	if err != nil || !res.OK || res.CascadedDeployments != 2 {
		t.Fatalf("停机应级联下线 2 个部署: res=%+v err=%v", res, err)
	}

	checkKeyEnabled := func(id string, want int) {
		t.Helper()
		var got int
		if err := store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = ?`, id).Scan(&got); err != nil {
			t.Fatalf("查询密钥 %s 失败: %v", id, err)
		}
		if got != want {
			t.Fatalf("密钥 %s enabled 期望 %d，实际 %d", id, want, got)
		}
	}
	checkKeyEnabled("gwk-only", 0)   // 仅属已停服部署的专属密钥必须被停用
	checkKeyEnabled("gwk-shared", 1) // 仍被另一活跃部署复用的密钥必须保留
	checkKeyEnabled("gwk-manual", 1) // 手工通用密钥严禁误伤
}

func TestPhase2SSHKeepAliveTickAndOrphanCLISessionName(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "pool_ssh_ka.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	op := &fakeSSHAndOrphanOperator{
		orphans: []RemoteAssignment{
			{ColabEndpoint: "m-s-orphan-cli", CLISessionName: "nexus-cli-orphan-1", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 4.82},
		},
	}
	evBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = evBus.Close() })
	svc := NewService(store, core.NewVaultWithSecret(tmp, "FAKE-POOL-SSH-KEY"), evBus, evBus, core.ModeLive, op)

	oldTime := time.Now().UTC().Add(-10 * time.Minute).Format("2006-01-02T15:04:05Z")
	now := core.UTCNowISO()
	// 写入系统默认保活周期 180 秒、一个活跃账号、一台开启保活的 SSH 主机。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO system_settings (key, value_json, updated_at) VALUES ('keep_alive_default_interval_seconds', '180', ?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
		VALUES ('acc-o1', '游离测试号', 'o1@example.test', 'pro', 'compute', 'active', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-ssh-ka', '工作室4090', 'ssh', 'RTX-4090-24GB', 24, 'running', 1, 60, ?, 'live', ?, ?, ?)`, oldTime, oldTime, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	// 1. 后台保活巡检必须涵盖 source_type='ssh' 自有主机。
	processed, err := svc.RunKeepAliveTick(ctx)
	if err != nil || processed != 1 || len(op.pingedNodes) != 1 || op.pingedNodes[0] != "node-ssh-ka" {
		t.Fatalf("自有 SSH 节点保活巡检未触发: processed=%d pinged=%v err=%v", processed, op.pingedNodes, err)
	}

	// 2. 验证 ToggleKeepAlive 读取系统默认保活周期 180 秒。
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET keep_alive_interval_seconds = 0 WHERE id = 'node-ssh-ka'`); err != nil {
		t.Fatal(err)
	}
	kaRes, err := svc.ToggleKeepAlive(ctx, "node-ssh-ka", KeepAliveToggleRequest{Enabled: true}, "admin")
	if err != nil || kaRes.Node.KeepAliveIntervalSeconds != 180 {
		t.Fatalf("应热继承系统默认保活周期 180 秒: res=%+v err=%v", kaRes, err)
	}

	// 3. 验证游离卡扫描正确落库 cli_session_name。
	scanRes, err := svc.ScanOrphans(ctx, "admin")
	if err != nil || scanRes.OrphansFound != 1 {
		t.Fatalf("游离卡扫描失败: res=%+v err=%v", scanRes, err)
	}
	var savedSess string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(cli_session_name, '') FROM pool_nodes WHERE id = ?`, scanRes.Items[0].RegisteredID).Scan(&savedSess); err != nil || savedSess != "nexus-cli-orphan-1" {
		t.Fatalf("游离卡扫描未落库 cli_session_name: got=%q err=%v", savedSess, err)
	}
}
