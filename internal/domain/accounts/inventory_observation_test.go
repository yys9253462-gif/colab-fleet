package accounts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestReconcileWithoutNodesKeepsOfficialRate(t *testing.T) {
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	for _, tc := range []struct {
		alias, status string
		rate          float64
		want          bool
	}{
		{"missing", "active", 2.73, true}, {"clean", "active", 0, false}, {"paused", "paused", 2.73, false},
	} {
		id := seedReconcileNode(t, svc, store, tc.alias, "colab", "live", "running", tc.status)
		if _, err := store.SQL.Exec("DELETE FROM pool_nodes WHERE account_id=?", id); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec("UPDATE accounts SET last_cu_observed_rate=?,last_cu_observed_at=?,burn_rate_per_hour=0 WHERE id=?", tc.rate, core.UTCNowISO(), id); err != nil {
			t.Fatal(err)
		}
		ids, err := svc.ListActiveColabAccountIDsForReconcile(t.Context())
		if err != nil || slices.Contains(ids, id) != tc.want {
			t.Errorf("%s 本地无卡且官方燃速 %.2f，应调度 %t，实际 %t，异常 %v", tc.alias, tc.rate, tc.want, slices.Contains(ids, id), err)
		}
	}
}

func TestUnlocatedOfficialInventoryPersistsUntilConfirmed(t *testing.T) {
	for _, tc := range []struct {
		name  string
		count int
		rate  float64
	}{
		{"计费中", 1, 2.73}, {"只有实例数", 1, 0}, {"只有费率", 0, 2.73},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cleared atomic.Bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/tun/m/ccu-info":
					count, rate := tc.count, tc.rate
					if cleared.Load() {
						count, rate = 0, 0
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"currentBalance": 90, "assignmentsCount": count, "consumptionRateHourly": rate})
				case "/tun/m/assignments":
					_ = json.NewEncoder(w).Encode(map[string]any{"assignments": []any{}})
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			svc, store, vault, b := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) {
				return colab.NewClient(colab.ClientOptions{BaseURL: srv.URL, HTTPClient: srv.Client()})
			}))
			ctx := t.Context()
			id := seedReconcileNode(t, svc, store, "gone", "colab", "live", "running", "active")
			if _, err := store.SQL.Exec("DELETE FROM pool_nodes WHERE account_id=?", id); err != nil {
				t.Fatal(err)
			}
			events, stop := b.Subscribe(ctx, pool.TopicPoolEvents)
			defer stop()
			if _, err := svc.SyncAccount(ctx, id, "test"); err == nil {
				t.Fatal("不完整的清单不应覆盖上次有效对账")
			}
			if state := readSyncedState(t, store, id); state.nodes != 0 || state.entries != 0 || state.balance != 100 {
				t.Fatal("不能伪造显卡、扣费或改写原余额")
			}
			fresh := NewService(store, vault, b, core.Settings{Mode: core.ModeLive})
			ids, err := fresh.ListActiveColabAccountIDsForReconcile(ctx)
			if err != nil || !slices.Contains(ids, id) {
				t.Errorf("服务重建后未调度未定位账号，错误 %v", err)
			}
			check := func(want bool) {
				t.Helper()
				a, err := fresh.GetAccount(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				list, err := fresh.ListAccounts(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, item := range []AccountOut{*a, list.Items[0]} {
					raw, err := json.Marshal(item)
					if err != nil {
						t.Fatal(err)
					}
					var data struct {
						Warning string `json:"inventory_warning"`
					}
					if err := json.Unmarshal(raw, &data); err != nil {
						t.Fatal(err)
					}
					if (data.Warning != "") != want || want && (!strings.Contains(data.Warning, "无法自动定位") || !strings.Contains(data.Warning, "人工终止")) {
						t.Errorf("持续告警预期 %t，实际 %q", want, data.Warning)
					}
				}
			}
			check(true)
			select {
			case ev := <-events:
				if !strings.Contains(string(ev.Payload), "unlocated_assignment") {
					t.Error("告警事件类型错误")
				}
			case <-time.After(150 * time.Millisecond):
				t.Error("未收到重要告警")
			}
			run, next, err := svc.runReconcile(ctx, 15*time.Minute)
			if err != nil || run.Checked != 1 || run.Failed != 1 || next <= 0 {
				t.Errorf("异常账号未执行周期性复核，%v", err)
			}
			run, next, err = svc.runReconcile(ctx, 15*time.Minute)
			if err != nil || run.Checked != 0 || next < 14*time.Minute {
				t.Error("未按失败重试间隔限频")
			}
			select {
			case <-events:
				t.Error("同一未消除的告警不应连续推送")
			default:
			}
			check(true)
			cleared.Store(true)
			if _, err := svc.SyncAccount(ctx, id, "test"); err != nil {
				t.Fatal(err)
			}
			check(false)
			ids, err = svc.ListActiveColabAccountIDsForReconcile(ctx)
			if err != nil || len(ids) != 0 {
				t.Error("官方确认无卡无燃速后应退出对账")
			}
		})
	}
}
