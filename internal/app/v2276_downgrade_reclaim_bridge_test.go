package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestV2276BridgeReleaseDowngradeReclaimSafety 验证应用层桥接器 colabRuntimeBridge.Release：
// 1）当 DowngradeReclaim=true 且匹配到本轮抢卡窗口内刚被同步抢先入池、满足六项安全条件的 node-colab-* 节点时，
//    允许穿透 ErrInPool 并向云端发送 DELETE 停机请求完成双重核验释放；
// 2）非降级释放（DowngradeReclaim=false）、人工加锁、活跃部署、本轮前存量老卡四类场景仍严格返回 ErrInPool，
//    绝不触发云端 DELETE。
func TestV2276BridgeReleaseDowngradeReclaimSafety(t *testing.T) {
	const pooledEP = "gpu-a100-s-v2276reclaim"
	const rtID = "nexus-v2276-rt-reclaim"

	newBridgeEnv := func(t *testing.T) (*colabRuntimeBridge, *Application, *atomic.Int32) {
		t.Helper()
		var deleteHits atomic.Int32
		var deleted atomic.Bool
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"cli-fixture@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				if deleted.Load() {
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[]}`))
				} else {
					_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + pooledEP + `","accelerator":"A100"}]}`))
				}
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":0,"assignmentsCount":0}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+rtID:
				if deleted.Load() {
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"runtime deleted"}}`))
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/" + rtID,
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "A100", "shape": "SHAPE_STANDARD"},
					"connectionInfo": map[string]any{
						"endpoint":   pooledEP,
						"url":        "https://8080-v2276.prod.colab.dev",
						"token":      "FAKE-V2276-BRIDGE-TOK-TEST-ONLY",
						"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				})
			case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/runtimes/"+rtID:
				deleteHits.Add(1)
				deleted.Store(true)
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		}))
		t.Cleanup(srv.Close)
		colab.OverrideNativeEndpointsForTest(t, srv.URL)

		app, dir := cliRuntimeFixture(t)
		if err := os.MkdirAll(filepath.Join(dir, ".config", "colab-cli"), 0700); err != nil {
			t.Fatal(err)
		}
		tokJSON, _ := json.Marshal(map[string]any{
			"token":         "FAKE-V2276-APP-TOK-TEST-ONLY",
			"refresh_token": "FAKE-V2276-APP-RT-TEST-ONLY",
			"token_uri":     colab.DefaultGoogleTokenURL,
			"client_id":     "FAKE-V2276-APP-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(dir, ".config", "colab-cli", "token.json"), tokJSON, 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := app.Store.SQL.ExecContext(t.Context(), `
			UPDATE accounts SET colab_entitlements = ? WHERE id = 'acc-cli-rt'
		`, `{"async_api_status":"ready","async_quota_project":"colab-nexus-v2276"}`); err != nil {
			t.Fatal(err)
		}
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		if err := bridge.rememberPublicRuntimeID(t.Context(), "acc-cli-rt", pooledEP, rtID); err != nil {
			t.Fatal(err)
		}
		return bridge, app, &deleteHits
	}

	t.Run("本轮同步误纳管40G降级卡允许安全穿透并停机", func(t *testing.T) {
		bridge, app, deleteHits := newBridgeEnv(t)
		roundStarted := time.Now().UTC().Add(-8 * time.Second)
		createdISO := time.Now().UTC().Add(-2 * time.Second).Format(time.RFC3339Nano)
		if _, err := app.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-colab-v2276-40g', 'live', '抢先入池40G', 'colab', 'acc-cli-rt', ?, 'A100-40GB', 'running', ?, ?, ?)
		`, pooledEP, createdISO, createdISO, createdISO); err != nil {
			t.Fatal(err)
		}

		verified, err := bridge.Release(t.Context(), racer.ReleaseRequest{
			Reviewed:           true,
			Mode:               "live",
			AccountID:          "acc-cli-rt",
			RuntimeID:          rtID,
			ColabEndpoint:      rtID,
			ManagedCLI:         true,
			EnforceDoubleCheck: true,
			DowngradeReclaim:   true,
			RoundStarted:       roundStarted,
		})
		if err != nil || !verified {
			t.Fatalf("满足六项条件的同轮误纳管降级卡应放行释放并双查确认：verified=%v err=%v", verified, err)
		}
		if deleteHits.Load() != 1 {
			t.Fatalf("期望向云端发送 1 次 DELETE 停机，实得=%d", deleteHits.Load())
		}
	})

	t.Run("非降级释放或受保护在池卡仍严格返回ErrInPool且不发DELETE", func(t *testing.T) {
		cases := []struct {
			name             string
			downgradeReclaim bool
			setup            func(t *testing.T, app *Application, roundStarted time.Time)
		}{
			{
				name:             "普通重复卡释放不开启DowngradeReclaim",
				downgradeReclaim: false,
				setup: func(t *testing.T, app *Application, roundStarted time.Time) {
					ts := roundStarted.Add(time.Second).Format(time.RFC3339)
					_, err := app.Store.SQL.ExecContext(t.Context(), `
						INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, last_heartbeat_at, created_at, updated_at)
						VALUES ('node-colab-v2276-dup', 'live', '同轮自动卡', 'colab', 'acc-cli-rt', ?, 'A100-40GB', 'running', ?, ?, ?)
					`, pooledEP, ts, ts, ts)
					if err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:             "存在人工锁定lock_holder",
				downgradeReclaim: true,
				setup: func(t *testing.T, app *Application, roundStarted time.Time) {
					ts := roundStarted.Add(time.Second).Format(time.RFC3339)
					_, err := app.Store.SQL.ExecContext(t.Context(), `
						INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, lock_holder, last_heartbeat_at, created_at, updated_at)
						VALUES ('node-colab-v2276-lk', 'live', '加锁卡', 'colab', 'acc-cli-rt', ?, 'A100-40GB', 'running', 'admin', ?, ?, ?)
					`, pooledEP, ts, ts, ts)
					if err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:             "存在活跃模型部署",
				downgradeReclaim: true,
				setup: func(t *testing.T, app *Application, roundStarted time.Time) {
					ts := roundStarted.Add(time.Second).Format(time.RFC3339)
					_, err := app.Store.SQL.ExecContext(t.Context(), `
						INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, last_heartbeat_at, created_at, updated_at)
						VALUES ('node-colab-v2276-dp', 'live', '有模型卡', 'colab', 'acc-cli-rt', ?, 'A100-40GB', 'running', ?, ?, ?)
					`, pooledEP, ts, ts, ts)
					if err != nil {
						t.Fatal(err)
					}
					_, err = app.Store.SQL.ExecContext(t.Context(), `
						INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, status, created_at)
						VALUES ('dep-v2276-live', 'r1', '线上模型', 'node-colab-v2276-dp', 'running', ?)
					`, ts)
					if err != nil {
						t.Fatal(err)
					}
				},
			},
			{
				name:             "本轮开始前已存在的旧卡",
				downgradeReclaim: true,
				setup: func(t *testing.T, app *Application, roundStarted time.Time) {
					oldTS := roundStarted.Add(-2 * time.Minute).Format(time.RFC3339)
					_, err := app.Store.SQL.ExecContext(t.Context(), `
						INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, last_heartbeat_at, created_at, updated_at)
						VALUES ('node-colab-v2276-old', 'live', '旧卡', 'colab', 'acc-cli-rt', ?, 'A100-40GB', 'running', ?, ?, ?)
					`, pooledEP, oldTS, oldTS, oldTS)
					if err != nil {
						t.Fatal(err)
					}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				bridge, app, deleteHits := newBridgeEnv(t)
				roundStarted := time.Now().UTC().Add(-8 * time.Second)
				tc.setup(t, app, roundStarted)

				_, err := bridge.Release(t.Context(), racer.ReleaseRequest{
					Reviewed:           true,
					Mode:               "live",
					AccountID:          "acc-cli-rt",
					RuntimeID:          rtID,
					ColabEndpoint:      rtID,
					ManagedCLI:         true,
					EnforceDoubleCheck: true,
					DowngradeReclaim:   tc.downgradeReclaim,
					RoundStarted:       roundStarted,
				})
				if !errors.Is(err, racer.ErrInPool) {
					t.Fatalf("%s 必须返回 ErrInPool，实得 err=%v", tc.name, err)
				}
				if deleteHits.Load() != 0 {
					t.Fatalf("%s 严禁向云端发 DELETE，实得=%d", tc.name, deleteHits.Load())
				}
			})
		}
	})
}
