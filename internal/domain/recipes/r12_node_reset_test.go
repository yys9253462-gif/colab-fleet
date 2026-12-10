// 本文件验证一键重置显卡节点：下线全部部署、停用专属密钥、回写显存，且自有主机不会下发"结束全部显卡进程"。
package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

func TestR12ResetNodeStopsDeploymentsAndFreesVRAM(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	insertTestNode(t, store, "node-r12", "G4-R12", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "admin")
	if err != nil {
		t.Fatalf("部署失败: %v", err)
	}
	res, err := svc.ResetNode(ctx, "node-r12", NodeResetRequest{ClearCache: true}, "admin")
	if err != nil {
		t.Fatalf("重置失败: %v", err)
	}
	if !res.OK || res.StoppedDeployments != 1 || res.KilledProcesses != 3 || !res.ClearedCache {
		t.Fatalf("重置结果异常: %+v", res)
	}
	if res.VRAMUsedGB == nil || *res.VRAMUsedGB > 1 {
		t.Fatalf("显存回写异常: %+v", res.VRAMUsedGB)
	}
	var status string
	var keyEnabled int
	if err := store.SQL.QueryRowContext(ctx, `SELECT d.status, COALESCE(k.enabled,0) FROM recipe_deployments d LEFT JOIN gateway_keys k ON k.id=d.api_key_id WHERE d.id=?`, dep.ID).Scan(&status, &keyEnabled); err != nil {
		t.Fatal(err)
	}
	if status != "stopped" || keyEnabled != 0 {
		t.Fatalf("部署应下线且密钥停用: status=%s key=%d", status, keyEnabled)
	}
	executor.mu.Lock()
	last := executor.calls[len(executor.calls)-1]
	executor.mu.Unlock()
	if !strings.Contains(last, `NEXUS_KILL_ALL_GPU="1"`) || !strings.Contains(last, `NEXUS_CLEAR_CACHE="1"`) {
		t.Fatalf("Colab 节点重置应结束全部显卡进程并清理缓存")
	}
}

func TestR12SSHHostResetOnlyKillsOwnProcesses(t *testing.T) {
	script := runtimes.RenderNodeReset(false, false)
	if !strings.Contains(script, `NEXUS_KILL_ALL_GPU="0"`) || !strings.Contains(script, `NEXUS_CLEAR_CACHE="0"`) {
		t.Fatal("自有主机不得结束非本站的显卡进程")
	}
	p := parseNodeResetOutput("x\n__NEXUS_RESET_GPU__:2048, 24576\n__NEXUS_RESET_REMAINING__:2\n__NEXUS_RESET_KILLED__:1\n__NEXUS_RESET_DONE__\n")
	if p.KilledProcesses != 1 || p.RemainingGPUProcess != 2 || p.VRAMTotalGB == nil || *p.VRAMTotalGB != 24 {
		t.Fatalf("输出解析异常: %+v", p)
	}
}

func TestR12ResetRejectsOfflineNode(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	insertTestNode(t, store, "node-r12-off", "G4-R12B", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
	if _, err := store.SQL.Exec(`UPDATE pool_nodes SET status='stopped' WHERE id='node-r12-off'`); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.ResetNode(context.Background(), "node-r12-off", NodeResetRequest{}, "admin"); err == nil {
		t.Fatal("已停止的节点不应允许重置")
	}
}
