package mcp_test

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestPoolOverviewReportsIncompleteReads(t *testing.T) {
	for _, tt := range []struct{ name, change string }{
		{"账号游标中途失败", `ALTER TABLE accounts RENAME TO source_accounts;
			CREATE VIEW accounts AS SELECT id, role, cu_balance, cli_profile_dir,
				CASE WHEN rowid = (SELECT MAX(rowid) FROM source_accounts)
				THEN abs(-9223372036854775808) ELSE status END AS status FROM source_accounts`},
		{"显卡游标中途失败", `ALTER TABLE pool_nodes RENAME TO source_nodes;
			CREATE VIEW pool_nodes AS SELECT id, status, verified_stopped, vram_used_gb, vram_used_observed, lock_holder, cu_per_hour, source_type, mode,
				CASE WHEN rowid = (SELECT MAX(rowid) FROM source_nodes)
				THEN abs(-9223372036854775808) ELSE vram_total_gb END AS vram_total_gb FROM source_nodes`},
		{"在线模型计数失败", `ALTER TABLE recipe_deployments RENAME TO unavailable_deployments`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			store, router, _, key, _ := setupMCPTest(t)
			if _, err := store.SQL.Exec(tt.change); err != nil {
				t.Fatal(err)
			}
			rec := postRPC(router, key, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"pool_overview","arguments":{}}}`)
			var reply struct {
				Result struct {
					IsError  bool           `json:"isError"`
					Overview map[string]any `json:"structuredContent"`
				} `json:"result"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || rec.Code != http.StatusOK {
				t.Fatalf("读取 MCP 响应失败，HTTP %d，%v", rec.Code, err)
			}
			if !reply.Result.IsError || reply.Result.Overview != nil {
				t.Errorf("数据读取不全仍返回成功概览")
			}
		})
	}
}
