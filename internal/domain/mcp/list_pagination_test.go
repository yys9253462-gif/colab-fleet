package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMCPReadListPagination(t *testing.T) {
	ctx := t.Context()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "pages.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	gw := gateway.NewService(store, gateway.WithDefaultMode(core.ModeSimulation))
	key, err := gw.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "演练分页", Scopes: []string{"mcp_read"}})
	if err != nil {
		t.Fatal(err)
	}
	svc := mcp.NewService(store, mcp.WithDefaultMode(core.ModeSimulation), mcp.WithScopedKeyVerifier(func(ctx context.Context, raw string) (string, bool, int, error) {
		k, err := gw.VerifyGatewayKey(ctx, raw, "mcp_read")
		if err != nil {
			return "", false, http.StatusUnauthorized, err
		}
		return k.ID, true, http.StatusOK, nil
	}))
	router := chi.NewRouter()
	mcp.MountMCP(router, svc)
	type page struct {
		Items []map[string]any
		Total int
		Mode  string
	}
	call := func(t *testing.T, name string, args map[string]any) (page, bool) {
		t.Helper()
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "tools/call", "id": 1, "params": map[string]any{"name": name, "arguments": args}})
		if err != nil {
			t.Fatal(err)
		}
		rec := postRPC(router, key.RawKey, string(body))
		var result struct {
			Result struct {
				Error bool `json:"isError"`
				Page  page `json:"structuredContent"`
			}
		}
		if rec.Code != 200 || json.Unmarshal(rec.Body.Bytes(), &result) != nil {
			t.Fatalf("%s 返回异常：HTTP %d", name, rec.Code)
		}
		return result.Result.Page, result.Result.Error
	}
	check := func(t *testing.T, name string, args map[string]any, wantTotal, first, number int) {
		t.Helper()
		result, failed := call(t, name, args)
		if failed || result.Items == nil || result.Total != wantTotal || len(result.Items) != number || result.Mode != "simulation" {
			t.Errorf("%s %v：返回 %d 条，总数 %d；应返回 %d 条、总数 %d、非空数组，错误=%v", name, args, len(result.Items), result.Total, number, wantTotal, failed)
			return
		}
		idKey := "id"
		if name == "list_models" {
			idKey = "deployment_id"
		}
		for i, item := range result.Items {
			want := fmt.Sprintf("fixture-%03d", first-i)
			if item[idKey] != want {
				t.Errorf("%s 同秒第 %d 条为 %v，期望 %s", name, i, item[idKey], want)
				return
			}
		}
	}
	for _, name := range []string{"list_nodes", "list_models"} {
		check(t, name, nil, 0, 0, 0)
	}
	tx, err := store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	const stamp = "2027-01-02T03:04:05Z"
	for i := 0; i < 202; i++ {

		id := fmt.Sprintf("fixture-%03d", i)
		mode, source, status, gpu, protocol := "simulation", "colab", "running", "T4-16GB", "openai-chat"
		if i == 0 {
			source, status, gpu, protocol = "ssh", "warm", "L4-24GB", "openai-audio"
		}
		if i == 1 {
			protocol = "audio-speech"
		}
		if i == 2 {
			protocol = "audio-transcriptions"
		}
		if i == 201 {
			mode = "live"
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,source_type,gpu_type,status,mode,last_heartbeat_at,created_at,updated_at)
			VALUES(?,?,?,?,?,?,?,?,?)`, id, id, source, gpu, status, mode, stamp, stamp, stamp); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,model_name,status,gateway_protocol,mode,created_at)
			VALUES(?,'fixture','演练模型',?,?,'running',?,?,?)`, id, id, id, protocol, mode, stamp); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO recipe_deployments(id,recipe_id,recipe_name,node_id,status,mode,created_at)
		VALUES('stopped-model','fixture','演练模型','fixture-000','stopped','simulation',?)`, stamp); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	for _, name := range []string{"list_nodes", "list_models"} {
		t.Run(name, func(t *testing.T) {
			check(t, name, nil, 201, 200, 200)
			check(t, name, map[string]any{"offset": 200}, 201, 0, 1)
			check(t, name, map[string]any{"offset": 201, "limit": 5}, 201, 0, 0)
			check(t, name, map[string]any{"offset": 9999, "limit": 1}, 201, 0, 0)
			check(t, name, map[string]any{"offset": 12, "limit": 3}, 201, 188, 3)
			if name == "list_nodes" {
				check(t, name, map[string]any{"status": "warm", "source_type": "ssh", "gpu_type": "L4-24GB", "limit": 1}, 1, 0, 1)
				check(t, name, map[string]any{"gpu_type": "Other"}, 0, 0, 0)
			} else {
				check(t, name, map[string]any{"protocol": "openai-audio", "limit": 1}, 3, 2, 1)
				speech, failed := call(t, name, map[string]any{"protocol": "audio-speech"})
				if failed || len(speech.Items) != 1 || speech.Items[0]["endpoint_url"] != "http://example.com/v1/audio/speech" {
					t.Error("未使用请求源址生成当前语音端点")
				}
				check(t, name, map[string]any{"protocol": "openai-video"}, 0, 0, 0)
			}
			for _, bad := range []map[string]any{{"limit": 0}, {"limit": 201}, {"offset": -1}, {"offset": 1.5}} {
				if _, failed := call(t, name, bad); !failed {
					t.Errorf("%s 对无效页参数 %v 未返回错误", name, bad)
				}
			}
		})
	}
	doc := postRPC(router, key.RawKey, `{"jsonrpc":"2.0","method":"tools/list","id":2}`)
	var schema struct {
		Result struct {
			Tools []struct {
				Name  string
				Input struct {
					Properties map[string]struct {
						Type                      string
						Default, Minimum, Maximum int
					}
				} `json:"inputSchema"`
			}
		}
	}
	if err := json.Unmarshal(doc.Body.Bytes(), &schema); err != nil {
		t.Fatal(err)
	}
	matched := 0
	for _, tool := range schema.Result.Tools {
		if tool.Name != "list_nodes" && tool.Name != "list_models" {
			continue
		}
		matched++
		limit, offset := tool.Input.Properties["limit"], tool.Input.Properties["offset"]
		if limit.Type != "integer" || limit.Minimum != 1 || limit.Maximum != 200 || limit.Default != 200 || offset.Type != "integer" || offset.Minimum != 0 || offset.Default != 0 {
			t.Errorf("%s tools/list 缺少正确的可选分页参数", tool.Name)
		}
	}
	if matched != 2 {
		t.Errorf("只读工具文档缺少目标列表")
	}
}
