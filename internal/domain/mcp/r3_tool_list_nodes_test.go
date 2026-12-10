// 本文件攻克第 3 轮 MCP 服务 toolListNodes 全量查询与多条件组合筛选路径。
package mcp_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestR3MCPToolListNodesFullAndFiltered(t *testing.T) {
	store, r, _, mcpKey, _ := setupMCPTest(t)
	nowISO := core.UTCNowISO()

	_, err := store.SQL.Exec(`
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb,
			gpu_util_percent, cu_per_hour, status, lock_holder, mode, last_heartbeat_at, created_at, updated_at
		) VALUES
			('n-mcp-1', '主卡G4', 'colab', 'acc-1', 'G4-Blackwell-96GB', 96, 20, 35, 12.35, 'running', 'dep-1', 'live', ?, ?, ?),
			('n-mcp-2', '自有SSH', 'ssh', '', 'RTX-4090-24GB', 24, 4, 10, 0, 'warm', '', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("写入 MCP 测试节点失败: %v", err)
	}

	callListNodes := func(args map[string]any) map[string]any {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      "req-r3-nodes",
			"method":  "tools/call",
			"params": map[string]any{
				"name":      "list_nodes",
				"arguments": args,
			},
		}
		raw, _ := json.Marshal(payload)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer "+mcpKey)
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("POST /mcp list_nodes 失败: %d %s", rec.Code, rec.Body.String())
		}
		var env struct {
			Result struct {
				IsError bool `json:"isError"`
				Content []struct {
					Text string `json:"text"`
				} `json:"content"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("解析 MCP 响应失败: %v body=%s", err, rec.Body.String())
		}
		if env.Result.IsError || len(env.Result.Content) == 0 {
			t.Fatalf("list_nodes 工具返回异常: %s", rec.Body.String())
		}
		var data map[string]any
		if err := json.Unmarshal([]byte(env.Result.Content[0].Text), &data); err != nil {
			t.Fatalf("解析 list_nodes 数据负载失败: %v text=%q", err, env.Result.Content[0].Text)
		}
		return data
	}

	// 1. 无筛选应返回全部 4 台 live 节点（setupMCPTest 预置 2 台 + 本用例新增 2 台）。
	allData := callListNodes(map[string]any{})
	if got := int(allData["total"].(float64)); got != 4 {
		t.Fatalf("list_nodes 全量查询预期 4 台节点，实际 %d (%v)", got, allData)
	}

	// 2. status + source_type + gpu_type 三条件组合筛选应精准命中 1 台 SSH 节点。
	filtered := callListNodes(map[string]any{
		"status":      "warm",
		"source_type": "ssh",
		"gpu_type":    "RTX-4090-24GB",
	})
	if got := int(filtered["total"].(float64)); got != 1 {
		t.Fatalf("list_nodes 三条件组合筛选预期 1 台，实际 %d (%v)", got, filtered)
	}
	items := filtered["items"].([]any)
	first := items[0].(map[string]any)
	if !strings.EqualFold(first["id"].(string), "n-mcp-2") {
		t.Fatalf("list_nodes 筛选命中节点不符，预期 n-mcp-2 实际 %v", first["id"])
	}
}
