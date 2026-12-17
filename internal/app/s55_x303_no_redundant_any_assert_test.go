package app

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

// TestS55X303DirectSingleLockStopAndWorkbenchPrune 验证 S55-P2-78（X3-03）：
// 1）releaseCLIVerified 必须直接走强类型单锁停卡 StopEndpointVerified，彻底移除 any(cli) 装箱断言与旧双锁回退；
// 2）pruneWorkbenchOrphans 必须直接强类型调用 a.Workbench.PruneOrphanExecutions，彻底移除 any 断言与全局测试钩子；
// 3）使用真实 *colab.CLIProfile 与真实 Application.Workbench 端到端实测单锁停卡与孤儿执行历史清理。
func TestS55X303DirectSingleLockStopAndWorkbenchPrune(t *testing.T) {
	t.Run("生产源码不再包含冗余any动态断言与全局工作台钩子", func(t *testing.T) {
		cliSrc, err := os.ReadFile("cli_runtime.go")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(cliSrc), "any(cli).(verifiedCLIEndpointStopper)") {
			t.Fatal("cli_runtime.go 仍存在对强类型 *colab.CLIProfile 的 any 装箱动态断言")
		}
		if strings.Contains(string(cliSrc), "cli.FindSessionVerified(") || strings.Contains(string(cliSrc), "cli.StopVerified(") {
			t.Fatal("cli_runtime.go 仍残留旧双锁 FindSessionVerified/StopVerified 回退路径")
		}

		workersSrc, err := os.ReadFile("workers.go")
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(workersSrc), "testWorkbenchOrphanPruner") {
			t.Fatal("workers.go 仍残留包级全局测试钩子 testWorkbenchOrphanPruner")
		}
		if strings.Contains(string(workersSrc), "wb.(workbenchOrphanPruner)") {
			t.Fatal("workers.go 仍存在对强类型 *workbench.Service 的 any 装箱动态断言")
		}
	})

	t.Run("真实CLIProfile经releaseCLIVerified执行单锁停卡仅调用1次whoami", func(t *testing.T) {
		a, dir := cliRuntimeFixture(t)
		if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[nexus-x303] m-s-x303 | Hardware: L4 | Shape: STANDARD | Variant: GPU\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "fixture-command-log"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(a.Store, a.Vault, a.Accounts, a.Tunnels)
		profile, err := bridge.accountCLIForVerifiedOp(t.Context(), "acc-cli-rt")
		if err != nil || profile == nil {
			t.Fatalf("加载真实 CLIProfile 失败：profile=%v err=%v", profile, err)
		}
		email, err := bridge.registeredCLIEmail(t.Context(), "acc-cli-rt")
		if err != nil {
			t.Fatal(err)
		}
		verified, err := releaseCLIVerified(t.Context(), profile, email, pool.ReleaseRuntimeRequest{
			ColabEndpoint:      "m-s-x303",
			CLISessionName:     "nexus-x303",
			EnforceDoubleCheck: true,
		})
		if err != nil || !verified {
			t.Fatalf("真实 CLIProfile 单锁停卡失败：verified=%v err=%v", verified, err)
		}
		cmdLog, err := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(string(cmdLog), "whoami\n"); got != 1 {
			t.Fatalf("单锁合并停卡必须仅执行 1 次 whoami，实际 %d 次，命令流：\n%s", got, string(cmdLog))
		}
	})

	t.Run("真实Application.Workbench在runStorageMaintenanceOnce中清理孤儿并保留存活节点记录", func(t *testing.T) {
		ctx := t.Context()
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		now := core.UTCNowISO()
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, disk_total_gb, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-x303-alive', '存活节点', 'colab', 'L4-24GB', 24, 150, 0, 'running', 'simulation', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := a.Store.SQL.ExecContext(ctx, `
			INSERT INTO workbench_executions (id, node_id, language, code, exit_code, stdout, stderr, duration_ms, mode, created_at)
			VALUES
				('exec-x303-orphan', 'node-x303-deleted', 'python', 'print(1)', 0, '1', '', 10, 'simulation', ?),
				('exec-x303-alive', 'node-x303-alive', 'python', 'print(2)', 0, '2', '', 10, 'simulation', ?)`,
			now, now); err != nil {
			t.Fatal(err)
		}

		if ok := a.runStorageMaintenanceOnce(ctx); !ok {
			t.Fatal("单轮存储维护应成功获取维护锁并执行")
		}
		var orphanCnt, aliveCnt int
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM workbench_executions WHERE id = 'exec-x303-orphan'`).Scan(&orphanCnt); err != nil {
			t.Fatal(err)
		}
		if err := a.Store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM workbench_executions WHERE id = 'exec-x303-alive'`).Scan(&aliveCnt); err != nil {
			t.Fatal(err)
		}
		if orphanCnt != 0 || aliveCnt != 1 {
			t.Fatalf("工作台孤儿清理结果异常：期望 orphan=0 alive=1，实际 orphan=%d alive=%d", orphanCnt, aliveCnt)
		}
	})
}
