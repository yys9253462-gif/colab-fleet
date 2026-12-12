package mcp_test

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMCPRequestIDPrecision(t *testing.T) {
	svc := mcp.NewService(nil)
	for _, method := range []string{"ping", "unknown/op", "tools/list"} {
		for _, id := range []string{"9007199254740993", "9223372036854775807", "-9007199254740993", `"0001"`, "null"} {
			body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%s,"method":%q}`, id, method)
			raw, notification := svc.HandleJSONRPC(t.Context(), []byte(body))
			var reply struct {
				ID json.RawMessage `json:"id"`
			}
			if notification || json.Unmarshal(raw, &reply) != nil || string(reply.ID) != id {
				t.Errorf("%s 的请求编号 %s 回显为 %s", method, id, string(reply.ID))
			}
		}
	}
	if out, notify := svc.HandleJSONRPC(t.Context(), []byte(`{"jsonrpc":"2.0","method":"ping"}`)); !notify || out != nil {
		t.Fatal("无编号通知不应回包")
	}
}

func callReadTool(t *testing.T, svc *mcp.Service, name, args string) (map[string]any, bool) {
	t.Helper()
	request := fmt.Sprintf(`{"jsonrpc":"2.0","id":12,"method":"tools/call","params":{"name":%q,"arguments":%s}}`, name, args)
	raw, notification := svc.HandleJSONRPC(mcp.WithReadOnlyScope(t.Context(), true), []byte(request))
	var reply struct {
		Result struct {
			Failed bool           `json:"isError"`
			Data   map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if notification || json.Unmarshal(raw, &reply) != nil {
		t.Fatalf("%s 回执格式错误", name)
	}
	return reply.Result.Data, reply.Result.Failed
}

func mcpReadFixture(t *testing.T) (*db.Store, *mcp.Service) {
	t.Helper()
	st, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "read-tool.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st, mcp.NewService(st, mcp.WithDefaultMode(core.ModeSimulation))
}

func TestMCPModeReadFailure(t *testing.T) {
	st, svc := mcpReadFixture(t)
	names := []string{"pool_overview", "list_nodes", "list_models", "get_billing_summary"}
	if _, err := st.SQL.Exec("DELETE FROM system_settings WHERE key IN ('runtime_mode','mode')"); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if data, failed := callReadTool(t, svc, name, "{}"); failed || data["mode"] != "simulation" {
			t.Fatalf("%s 缺键时应采用启动模式", name)
		}
	}
	if _, err := st.SQL.Exec("ALTER TABLE system_settings RENAME TO fixture_unavailable"); err != nil {
		t.Fatal(err)
	}
	for _, name := range names {
		if data, failed := callReadTool(t, svc, name, "{}"); !failed || data != nil {
			t.Errorf("%s 模式读取失败却仍返回 %v 数据", name, data["mode"])
		}
	}
	if data, failed := callReadTool(t, svc, "list_accounts", "{}"); failed || data == nil {
		t.Fatal("账号汇总不依赖模式，不应被阻断")
	}
}

func TestMCPBillingDayBounds(t *testing.T) {
	_, svc := mcpReadFixture(t)
	for _, days := range []string{"0", "366", "-1", "1.5", `"30"`, "true", "null"} {
		if data, failed := callReadTool(t, svc, "get_billing_summary", `{"days":`+days+`}`); !failed || data != nil {
			t.Errorf("无效窗口 %s 被静默替换为 %v 天", days, data["window_days"])
		}
	}
	for args, want := range map[string]float64{"{}": 30, `{"days":1}`: 1, `{"days":365}`: 365} {
		if data, failed := callReadTool(t, svc, "get_billing_summary", args); failed || data["window_days"] != want {
			t.Errorf("合法窗口 %s 不可用", args)
		}
	}
}

func TestMCPModelAvailability(t *testing.T) {
	st, svc := mcpReadFixture(t)
	for _, row := range []struct{ id, model, status string }{
		{"ready", "在线", "running"}, {"warm", "预热", "warm"}, {"stale", "已离线", "stopped"}, {"orphan", "已游离", "orphan"}, {"blank", "   ", "running"},
	} {
		if _, err := st.SQL.Exec(`INSERT INTO pool_nodes(id,name,gpu_type,mode,status,endpoint_url,last_heartbeat_at,created_at,updated_at)
       VALUES(?,?,'T4','simulation',?,'http://example.invalid','','','')`, row.id, row.id, row.status); err != nil {
			t.Fatal(err)
		}
		if _, err := st.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,status,gateway_protocol,mode,created_at)
       VALUES(?,'test','演练配方',?,?,'running','openai-chat','simulation','')`, row.id, row.id, row.model); err != nil {
			t.Fatal(err)
		}
	}
	gw := gateway.NewService(st, gateway.WithDefaultMode(core.ModeSimulation))
	models, err := gw.ListAvailableModels(t.Context())
	if err != nil || len(models) != 2 {
		t.Fatalf("合成网关应可选两个模型，实际 %d，%v", len(models), err)
	}
	summary, failed := callReadTool(t, svc, "pool_overview", "{}")
	if failed || summary["online_models_count"] != float64(2) {
		t.Errorf("在线计数 %v，网关实际 2", summary["online_models_count"])
	}
	for _, args := range []string{"{}", `{"offset":1,"limit":1,"protocol":"openai-chat"}`} {
		listing, failed := callReadTool(t, svc, "list_models", args)
		if failed || listing["total"] != float64(2) {
			t.Errorf("%s 列表总量 %v，网关实际 2", args, listing["total"])
		}
	}
}

func TestMCPModelNodeModeMismatch(t *testing.T) {
	st, svc := mcpReadFixture(t)
	if _, err := st.SQL.Exec(`INSERT INTO pool_nodes(id,name,gpu_type,mode,status,endpoint_url,last_heartbeat_at,created_at,updated_at)
		VALUES('attached','临时节点','T4','live','running','http://model.example.invalid','','','')`); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,status,gateway_protocol,mode,created_at)
		VALUES('old','sample','历史配方','attached','历史模型','running','openai-chat','simulation','')`); err != nil {
		t.Fatal(err)
	}
	gw := gateway.NewService(st, gateway.WithDefaultMode(core.ModeSimulation))
	for i, want := range []int{0, 1} {
		if i == 1 {
			if _, err := st.SQL.Exec("UPDATE pool_nodes SET mode='simulation' WHERE id='attached'"); err != nil {
				t.Fatal(err)
			}
		}
		models, err := gw.ListAvailableModels(t.Context())
		if err != nil || len(models) != want {
			t.Errorf("网关应有 %d 个同模式模型，实际 %d，err=%v", want, len(models), err)
		}
		for name, field := range map[string]string{"pool_overview": "online_models_count", "list_models": "total"} {
			result, failed := callReadTool(t, svc, name, "{}")
			if failed || result[field] != float64(want) {
				t.Errorf("%s 应有 %d 个同模式模型，实际 %v", name, want, result[field])
			}
		}
	}
}
