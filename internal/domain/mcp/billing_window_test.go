package mcp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestMCPBillingUsesUTCWindowIncludingYear(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		// 固定在 3 月 1 日中午，近七日跨越月份，并能区分自然日和滚动 24 小时。
		start := time.Now().UTC()
		now := time.Date(start.Year(), 3, 1, 12, 0, 0, 0, time.UTC)
		time.Sleep(now.Sub(start))
		store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "window.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		gw := gateway.NewService(store, gateway.WithDefaultMode(core.ModeLive))
		key, err := gw.CreateKey(t.Context(), gateway.GatewayKeyCreateInput{Name: "本地账单窗口", Scopes: []string{"mcp_read"}})
		if err != nil {
			t.Fatal("创建测试只读工具密钥失败")
		}
		svc := mcp.NewService(store, mcp.WithDefaultMode(core.ModeLive), mcp.WithScopedKeyVerifier(func(ctx context.Context, raw string) (string, bool, int, error) {
			k, err := gw.VerifyGatewayKey(ctx, raw, "mcp_read")
			if err != nil {
				return "", true, http.StatusUnauthorized, err
			}
			return k.ID, true, http.StatusOK, nil
		}))
		router := chi.NewRouter()
		mcp.MountMCP(router, svc)
		panel := ledger.NewService(store, nil, core.Settings{Mode: core.ModeLive})
		call := func(mode string, days int, today, window float64) {
			t.Helper()
			if _, err := store.SQL.Exec(`INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode',?,'')
				ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`, fmt.Sprintf("%q", mode)); err != nil {
				t.Fatal(err)
			}
			rec := postRPC(router, key.RawKey, fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_billing_summary","arguments":{"days":%d}}}`, days))
			var reply struct {
				Result struct {
					IsError bool `json:"isError"`
					Data    struct {
						Mode   string   `json:"mode"`
						Days   int      `json:"window_days"`
						Today  *float64 `json:"today_cu_spent"`
						Window *float64 `json:"window_cu_spent"`
					} `json:"structuredContent"`
				}
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil || rec.Code != http.StatusOK || reply.Result.IsError {
				t.Fatalf("只读账单调用未成功，HTTP %d", rec.Code)
			}
			data := reply.Result.Data
			if data.Mode != mode || data.Days != days || data.Today == nil || data.Window == nil {
				t.Fatalf("响应缺少所选模式、窗口或金额字段")
			}
			if *data.Today != today || *data.Window != window {
				t.Errorf("%s 近 %d 天：今日/窗口得到 %.0f/%.0f，期望 %.0f/%.0f", mode, days, *data.Today, *data.Window, today, window)
			}
			if days <= 90 {
				view, err := panel.GetSummary(t.Context(), mode, days)
				if err != nil {
					t.Fatal(err)
				}
				if view.TodayConsumedCU != *data.Today || view.WindowConsumedCU != *data.Window {
					t.Errorf("同库账本今日/窗口为 %.0f/%.0f，与 MCP 不一致", view.TodayConsumedCU, view.WindowConsumedCU)
				}
			}
		}
		call("live", 7, 0, 0)
		for _, row := range []struct {
			id, mode           string
			offset             int
			clock              string
			amount, adjustment int
		}{
			{"before-year", "live", -365, "T23:59:59Z", 512, 0},
			{"year-start", "live", -364, " 00:00:00", 1, 0},
			{"before-week", "live", -7, "T23:59:59Z", 2, 0},
			{"week-old-format", "live", -6, " 00:00:00", 4, 0},
			{"week-iso", "live", -6, "T00:00:00Z", 8, 0},
			{"yesterday", "live", -1, "T23:59:59Z", 16, 0},
			{"today-old-format", "live", 0, " 00:00:00", 32, 0},
			{"today-iso", "live", 0, "T00:00:00Z", 64, 0},
			{"tomorrow-old-format", "live", 1, " 00:00:00", 128, 0},
			{"tomorrow-iso", "live", 1, "T00:00:00Z", 256, 0},
			{"adjustment", "live", 0, "T01:00:00Z", 1024, 3},
			{"simulation", "simulation", 0, "T01:00:00Z", 10, 0},
		} {
			at := now.AddDate(0, 0, row.offset).Format(time.DateOnly) + row.clock
			if _, err := store.SQL.Exec(`INSERT INTO ledger_records(id,account_alias,gpu_type,cu_consumed,balance_adjustment_cu,mode,note,created_at)
				VALUES (?,'窗口账号','T4',?,?,?,'本地测试',?)`, row.id, row.amount, row.adjustment, row.mode, at); err != nil {
				t.Fatal(err)
			}
		}
		call("live", 1, 96, 96)
		call("live", 7, 96, 124)
		call("live", 365, 96, 127)
		call("simulation", 7, 10, 10)
	})
}
