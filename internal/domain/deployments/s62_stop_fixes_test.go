package deployments

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS62DeploymentsStopCoverageAndGuards 验证 S62 批次 1 的 deployments 包加固与盲区单测：
// 1. SingleModelAllowedNormalized 规范化及含引号/反斜杠模型名安全转义；
// 2. UpgradedKeyConditionSQL 兼容换行/制表空白与大小写不敏感 scopes_json；
// 3. StopActiveInTx 在 LogsJSON 为空时保留原日志、混合已结束行幂等计数；
// 4. DisableEndedKeysInTx 空参数快返与 placeholders(0) 不 panic。
func TestS62DeploymentsStopCoverageAndGuards(t *testing.T) {
	t.Run("placeholders零值与负数安全返回空串", func(t *testing.T) {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("placeholders(0) 发生 panic: %v", r)
			}
		}()
		if got := placeholders(0); got != "" {
			t.Errorf("placeholders(0) 期望空串，实际 %q", got)
		}
		if got := placeholders(-3); got != "" {
			t.Errorf("placeholders(-3) 期望空串，实际 %q", got)
		}
		if got := placeholders(3); got != "?,?,?" {
			t.Errorf("placeholders(3) 期望 ?,?,?，实际 %q", got)
		}
	})

	t.Run("SingleModelAllowedNormalized规范化与特殊字符转义", func(t *testing.T) {
		if got := SingleModelAllowedNormalized(" Qwen/Qwen3-8B "); got != `["qwen/qwen3-8b"]` {
			t.Errorf("标准模型名归一化异常: %q", got)
		}
		// 含双引号的模型名必须产出合法 JSON 字符串转义，避免破坏数组格式
		gotQuoted := SingleModelAllowedNormalized(`org/model"v1`)
		if gotQuoted != `["org/model\"v1"]` {
			t.Errorf("含双引号模型名应做 JSON 转义，实际 %q", gotQuoted)
		}
	})

	t.Run("多行格式化白名单与大写MCP权限在停服时受保护且LogsJSON为空保留原日志", func(t *testing.T) {
		ctx := context.Background()
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s62_stop.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		exec := func(q string, args ...any) {
			t.Helper()
			if _, err := store.SQL.Exec(q, args...); err != nil {
				t.Fatal(err)
			}
		}
		// k-multiline：多行格式化双模型白名单；k-upper-mcp：含大写 MCP 权限；k-plain：普通单模型专属密钥
		exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,created_at) VALUES
			('k-multiline','','h1','','["chat"]','[
  "org/model-a",
  "org/model-b"
]',''),
			('k-upper-mcp','','h2','','["CHAT","MCP"]','["org/model-a"]',''),
			('k-plain','','h3','','["chat"]','["org/model-a"]','')`)
		exec(`INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,model_name,status,api_key_id,logs_json,created_at) VALUES
			('d-multi','','','n','org/model-a','running','k-multiline','["keep-me"]',''),
			('d-mcp','','','n','org/model-a','running','k-upper-mcp','["orig-mcp"]',''),
			('d-plain','','','n','org/model-a','running','k-plain','["orig-plain"]',''),
			('d-ended','','','n','org/model-a','stopped','k-plain','["already-stopped"]','')`)

		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// 验证 DisableEndedKeysInTx 空参快返不报错
		if err := DisableEndedKeysInTx(ctx, tx); err != nil {
			_ = tx.Rollback()
			t.Fatalf("DisableEndedKeysInTx 空参数不应报错: %v", err)
		}
		stoppedCount, err := StopActiveInTx(ctx, tx, []StopTarget{
			{ID: "d-multi", LogsJSON: ""}, // 为空应保留原日志
			{ID: "d-mcp", LogsJSON: `["updated-mcp"]`},
			{ID: "d-plain", LogsJSON: ""},
			{ID: "d-ended", LogsJSON: `["should-not-overwrite"]`}, // 已结束行不应被计入或覆写
		})
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("StopActiveInTx 失败: %v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if stoppedCount != 3 {
			t.Errorf("混合已结束行时停服计数应为 3，实际 %d", stoppedCount)
		}
		var keepLog, endedLog string
		if err := store.SQL.QueryRow(`SELECT logs_json FROM recipe_deployments WHERE id='d-multi'`).Scan(&keepLog); err != nil || keepLog != `["keep-me"]` {
			t.Errorf("LogsJSON 为空时应保留原日志 [\"keep-me\"]，实际 %q err=%v", keepLog, err)
		}
		if err := store.SQL.QueryRow(`SELECT logs_json FROM recipe_deployments WHERE id='d-ended'`).Scan(&endedLog); err != nil || endedLog != `["already-stopped"]` {
			t.Errorf("已结束部署不应被覆写日志，实际 %q err=%v", endedLog, err)
		}
		var multiEnabled, mcpEnabled, plainEnabled int
		if err := store.SQL.QueryRow(`SELECT
			(SELECT enabled FROM gateway_keys WHERE id='k-multiline'),
			(SELECT enabled FROM gateway_keys WHERE id='k-upper-mcp'),
			(SELECT enabled FROM gateway_keys WHERE id='k-plain')`).Scan(&multiEnabled, &mcpEnabled, &plainEnabled); err != nil {
			t.Fatal(err)
		}
		if multiEnabled != 1 {
			t.Errorf("多行格式化多模型升级密钥停服时不应被停用，实际 enabled=%d", multiEnabled)
		}
		if mcpEnabled != 1 {
			t.Errorf("含大写 MCP 权限的升级密钥停服时不应被停用，实际 enabled=%d", mcpEnabled)
		}
		if plainEnabled != 0 {
			t.Errorf("普通单模型专属密钥在全部活跃引用停服后应被停用，实际 enabled=%d", plainEnabled)
		}

		// 直接检验 UpgradedKeyConditionSQL 独立命中多行空白、制表符空数组与大写 MCP 权限（兼顾 PostgreSQL LOWER 语义）
		exec(`INSERT INTO gateway_keys (id,name,key_hash,key_prefix,scopes_json,allowed_models_json,created_at) VALUES
			('k-tab-empty','','h4','','["chat"]',?,'')`, "[\t\r\n ]")
		var upgradedCount int
		if err := store.SQL.QueryRow(`SELECT COUNT(*) FROM gateway_keys WHERE id IN ('k-multiline','k-upper-mcp','k-tab-empty') AND ` + UpgradedKeyConditionSQL).Scan(&upgradedCount); err != nil {
			t.Fatalf("执行 UpgradedKeyConditionSQL 失败: %v", err)
		}
		if upgradedCount != 3 {
			t.Errorf("UpgradedKeyConditionSQL 应命中全部 3 把升级密钥（含换行/制表符/大写权限），实际命中 %d", upgradedCount)
		}
	})
}
