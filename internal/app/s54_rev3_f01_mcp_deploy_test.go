package app

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54REV3F01MCPDeployRecipeLockedNodeConfirm 验证 REV3-F01：
// 1. 指定已被独占认领的节点且未传 confirm_locked_node/force_override 时拒绝误部署；
// 2. 非布尔 confirm_locked_node 被模式校验拦截；
// 3. 显式传 confirm_locked_node=true（无需关闭显存防爆）放行部署。
func TestS54REV3F01MCPDeployRecipeLockedNodeConfirm(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Role:         core.RoleAll,
		Mode:         core.ModeSimulation,
		DBPath:       filepath.Join(tmp, "s54_rev3_f01.db"),
		VaultDir:     filepath.Join(tmp, "vault"),
		MasterKeyEnv: "FAKE-S54-REV3-F01-KEY-TEST-ONLY",
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	t.Cleanup(func() {
		_ = application.Store.Close()
		_ = application.Bus.Close()
	})

	nowISO := core.UTCNowISO()
	_, err = application.Store.SQL.ExecContext(ctx, `
INSERT INTO pool_nodes (
	id, name, source_type, gpu_type, vram_total_gb, disk_total_gb,
	cu_per_hour, status, mode, lock_holder, last_heartbeat_at, created_at, updated_at
) VALUES (
	'node-mcp-locked', 'MCP独占卡G4', 'colab', 'G4-Blackwell-96GB', 96.0, 200.0,
	12.35, 'running', 'simulation', 'mcp-owner-bot', ?, ?, ?
)`, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("写入模拟独占节点失败: %v", err)
	}

	recs, err := application.Recipes.ListRecipes(ctx, "")
	if err != nil || len(recs) == 0 {
		t.Fatalf("读取内置配方失败: %v", err)
	}
	recipeID := recs[0].ID
	for _, r := range recs {
		if r.EstimatedVRAMGB > 0 && r.EstimatedVRAMGB <= 24 {
			recipeID = r.ID
			break
		}
	}

	callRaw := func(args map[string]any) map[string]any {
		t.Helper()
		payload, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      "req-rev3-f01",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "deploy_recipe",
				"arguments": args,
			},
		})
		respBytes, isNotif := application.MCP.HandleJSONRPC(ctx, payload)
		if isNotif {
			t.Fatalf("deploy_recipe 不应判定为通知报文")
		}
		var out map[string]any
		if err := json.Unmarshal(respBytes, &out); err != nil {
			t.Fatalf("解析响应失败: %v", err)
		}
		return out
	}

	// 1. 未传确认参数必须被独占锁拦截
	resp := callRaw(map[string]any{
		"recipe_id": recipeID,
		"node_id":   "node-mcp-locked",
	})
	res, _ := resp["result"].(map[string]any)
	if res["isError"] != true {
		t.Fatalf("未传 confirm_locked_node/force_override 应被独占锁拒绝，实际: %+v", res)
	}
	if rawText, _ := json.Marshal(res["content"]); !strings.Contains(string(rawText), "mcp-owner-bot") {
		t.Fatalf("拒绝信息应提示独占持有人 mcp-owner-bot，实际: %s", string(rawText))
	}

	// 2. 非布尔 confirm_locked_node 必须被模式校验拦截
	badResp := callRaw(map[string]any{
		"recipe_id":           recipeID,
		"node_id":             "node-mcp-locked",
		"confirm_locked_node": "true",
	})
	badRes, _ := badResp["result"].(map[string]any)
	if badRes["isError"] != true {
		t.Fatalf("非布尔 confirm_locked_node 应被参数模式校验拒绝，实际: %+v", badResp)
	}
	if badText, _ := json.Marshal(badRes["content"]); !strings.Contains(string(badText), "confirm_locked_node") {
		t.Fatalf("参数模式校验报错应指明 confirm_locked_node，实际: %s", string(badText))
	}

	// 3. 显式 confirm_locked_node=true 且 force_override=false 成功放行
	okResp := callRaw(map[string]any{
		"recipe_id":           recipeID,
		"node_id":             "node-mcp-locked",
		"confirm_locked_node": true,
		"force_override":      false,
	})
	okRes, _ := okResp["result"].(map[string]any)
	if okRes["isError"] == true {
		t.Fatalf("confirm_locked_node=true 应放行独占节点部署，实际失败: %+v", okRes)
	}
	sc, _ := okRes["structuredContent"].(map[string]any)
	if sc["node_id"] != "node-mcp-locked" || sc["deployment_id"] == "" {
		t.Fatalf("部署返回结构异常: %+v", sc)
	}
}
