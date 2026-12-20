package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS65_P0_03_ReviewCLIPooledAsyncCardNotDestroyedOrDeadlocked 验证 P0-03（S64-A10-01）：
// 1）已提前纳管入池（位于 out.Registered）但不在 Baseline 的卡，reviewCLIWithOpChecker 绝不可纳入 out.Owned；
// 2）已入池且位于 Baseline 的异步卡，清单跳过时必须消费对应线索或由 checkOp 识别已入池端点，绝不置 Uncertain 死锁；
// 3）端到端 ReviewAllocation 中谷歌省略 connectionInfo.endpoint（仅 URL/Token 与清单匹配）且本地无 sessions.json 时，
//
//	绝不把 nexus- 化名放进 out.Owned，也不得绕过 ErrInPool 触发 DELETE 物理销毁在池真卡。
func TestS65_P0_03_ReviewCLIPooledAsyncCardNotDestroyedOrDeadlocked(t *testing.T) {
	t.Run("路径1与路径2_reviewCLIWithOpChecker排除已入池卡且不死锁", func(t *testing.T) {
		const pooledEP = "gpu-g4-s-s65inpool01"
		const rtID = "nexus-s65-rt-inpool01"
		now := time.Now().UTC()
		info := &colab.CCUInfo{CurrentBalance: 500, ConsumptionRateHourly: 12.35, AssignmentsCount: 1}
		rows := []colab.CLIListedSession{
			{Name: "nexus-s65-sess01", Endpoint: pooledEP, Accelerator: "G4"},
		}
		claim := racer.ReviewClaim{
			Kind:        "cli",
			Name:        "nexus-s65-sess01",
			Endpoint:    rtID,
			Operation:   "operations/op-s65-inpool01",
			Accelerator: "G4",
			ObservedAt:  now,
		}

		// 子路径 1：位于 out.Registered 但不在 Baseline
		out1 := racer.ReviewSnapshot{Kind: "cli", Registered: []string{pooledEP}}
		req1 := racer.ReviewRequest{
			AccountID: "acc-s65-p003",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims:    []racer.ReviewClaim{claim},
		}
		var opCalls1 int
		err1 := reviewCLIWithOpChecker(t.Context(), req1, &out1, rows, info, cliPublicOpChecker{
			checkOp: func(ctx context.Context, opName, runtimeID string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				opCalls1++
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        pooledEP,
					Accelerator:     "G4",
					PublicRuntimeID: rtID,
				}, nil
			},
		})
		if err1 != nil {
			t.Fatalf("路径 1 不应报错：%v", err1)
		}
		if len(out1.Owned) != 0 {
			t.Fatalf("P0-03 路径 1 复现：已入池卡被误纳入 out.Owned=%+v", out1.Owned)
		}
		if out1.Uncertain {
			t.Fatalf("路径 1 不应置 Uncertain=true")
		}
		if opCalls1 != 0 {
			t.Fatalf("路径 1 清单已按会话名匹配并消费线索，不应重复调 checkOp：opCalls1=%d", opCalls1)
		}

		// 子路径 2：位于 out.Registered 且同时位于 Baseline
		out2 := racer.ReviewSnapshot{Kind: "cli", Registered: []string{pooledEP}}
		req2 := racer.ReviewRequest{
			AccountID: "acc-s65-p003",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli", Endpoints: []string{pooledEP}},
			Claims:    []racer.ReviewClaim{claim},
		}
		var opCalls2 int
		err2 := reviewCLIWithOpChecker(t.Context(), req2, &out2, rows, info, cliPublicOpChecker{
			checkOp: func(ctx context.Context, opName, runtimeID string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
				opCalls2++
				return colab.PublicOperationStatusSucceeded, &colab.ListedAssignment{
					Endpoint:        pooledEP,
					Accelerator:     "G4",
					PublicRuntimeID: rtID,
				}, nil
			},
		})
		if err2 != nil {
			t.Fatalf("路径 2 不应报错：%v", err2)
		}
		if len(out2.Owned) != 0 {
			t.Fatalf("路径 2 已入池卡不得进入 out.Owned：%+v", out2.Owned)
		}
		if out2.Uncertain {
			t.Fatalf("P0-03 路径 2 复现：已入池卡位于 Baseline 时触发永久 Uncertain 死锁")
		}
		if opCalls2 != 0 {
			t.Fatalf("路径 2 清单已消费对应线索，不应再调 checkOp：opCalls2=%d", opCalls2)
		}
	})

	t.Run("路径3_端到端无本地会话且省略endpoint时不伪造nexus卡入Owned且Release拦截ErrInPool", func(t *testing.T) {
		const pooledEP = "gpu-g4-s-s65livepool"
		const rtID = "nexus-s65-rt-livepool"
		const proxyURL = "https://8080-s65-inpool.prod.colab.dev"
		const proxyTok = "FAKE-S65-INPOOL-TOK-TEST-ONLY"

		var deleteHits atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/tokeninfo":
				_, _ = w.Write([]byte(`{"email":"cli-fixture@example.invalid","scope":"https://www.googleapis.com/auth/colaboratory https://www.googleapis.com/auth/userinfo.email"}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/assignments":
				_, _ = w.Write([]byte(")]}'\n" + `{"assignments":[{"endpoint":"` + pooledEP + `","accelerator":"G4","runtimeProxyInfo":{"url":"` + proxyURL + `","token":"` + proxyTok + `","tokenExpiresInSeconds":3600}}]}`))
			case r.Method == http.MethodGet && r.URL.Path == "/tun/m/ccu-info":
				_, _ = w.Write([]byte(")]}'\n" + `{"currentBalance":500,"consumptionRateHourly":12.35,"assignmentsCount":1}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1/operations/op-s65-livepool":
				_, _ = w.Write([]byte(`{"name":"operations/op-s65-livepool","done":true}`))
			case r.Method == http.MethodGet && r.URL.Path == "/v1beta/runtimes/"+rtID:
				// 省略 connectionInfo.endpoint，贴合谷歌真实响应
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name":        "runtimes/" + rtID,
					"runtimeSpec": map[string]any{"variant": "VARIANT_GPU", "accelerator": "G4", "shape": "SHAPE_STANDARD"},
					"connectionInfo": map[string]any{
						"url":        proxyURL,
						"token":      proxyTok,
						"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
					},
				})
			case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/"):
				deleteHits.Add(1)
				_, _ = w.Write([]byte(`{}`))
			default:
				http.NotFound(w, r)
			}
		}))
		defer srv.Close()

		colab.OverrideNativeEndpointsForTest(t, srv.URL)

		app, dir := cliRuntimeFixture(t)
		// 写入原生明文钥匙串使该账号走原生 HTTP/2 通道，且本地无 sessions.json（模拟超时前未落盘，后由游离扫描入池）
		keyringDir := filepath.Join(dir, ".local", "share", "python_keyring")
		if err := os.MkdirAll(keyringDir, 0700); err != nil {
			t.Fatal(err)
		}
		tokJSON, _ := json.Marshal(map[string]any{
			"token":         "FAKE-S65-APP-TOK-TEST-ONLY",
			"refresh_token": "FAKE-S65-APP-RT-TEST-ONLY",
			"token_uri":     colab.DefaultGoogleTokenURL,
			"client_id":     "FAKE-S65-APP-CID-TEST-ONLY",
			"expiry":        time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		})
		if err := os.WriteFile(filepath.Join(dir, ".config", "colab-cli", "token.json"), tokJSON, 0600); err != nil {
			// 若 .config/colab-cli 目录不存在则先创建
			if mkErr := os.MkdirAll(filepath.Join(dir, ".config", "colab-cli"), 0700); mkErr != nil {
				t.Fatal(mkErr)
			}
			if wErr := os.WriteFile(filepath.Join(dir, ".config", "colab-cli", "token.json"), tokJSON, 0600); wErr != nil {
				t.Fatal(wErr)
			}
		}
		nowISO := time.Now().UTC().Format(time.RFC3339)
		if _, err := app.Store.SQL.ExecContext(t.Context(), `
			INSERT INTO pool_nodes (id, mode, name, source_type, account_id, colab_endpoint, gpu_type, status, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-s65-livepool', 'live', '在池生产G4', 'colab', 'acc-cli-rt', ?, 'G4', 'running', ?, ?, ?)
		`, pooledEP, nowISO, nowISO, nowISO); err != nil {
			t.Fatal(err)
		}
		if _, err := app.Store.SQL.ExecContext(t.Context(), `
			UPDATE accounts SET colab_entitlements = ? WHERE id = 'acc-cli-rt'
		`, `{"async_api_status":"ready","async_quota_project":"colab-nexus-s65pool"}`); err != nil {
			t.Fatal(err)
		}

		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		snap, err := bridge.ReviewAllocation(t.Context(), racer.ReviewRequest{
			AccountID: "acc-cli-rt",
			Mode:      "live",
			Baseline:  &racer.ReviewSnapshot{Kind: "cli"},
			Claims: []racer.ReviewClaim{{
				Kind:        "cli",
				Name:        "nexus-s65-orphan01",
				Endpoint:    rtID,
				Operation:   "operations/op-s65-livepool",
				Accelerator: "G4",
				ObservedAt:  time.Now().UTC(),
			}},
		})
		if err != nil {
			t.Fatalf("ReviewAllocation 不应报错：%v", err)
		}
		if len(snap.Owned) != 0 {
			t.Fatalf("P0-03 端到端复现：已入池卡被误当未纳管卡放入 Owned=%+v", snap.Owned)
		}
		if snap.Uncertain {
			t.Fatalf("P0-03 端到端复现：已入池卡误置 Uncertain=true 死锁")
		}
		if gotPub := bridge.lookupPublicRuntimeID(t.Context(), "acc-cli-rt", pooledEP); gotPub != rtID {
			t.Fatalf("期望反查补齐在池卡旁路映射 %s -> %s，实际=%q", pooledEP, rtID, gotPub)
		}
		// 纵深防线：即使外部拿着 nexus- 化名调用 Release，也必须命中 ErrInPool 拦截，严禁物理 DELETE
		_, relErr := bridge.Release(t.Context(), racer.ReleaseRequest{
			Reviewed:           true,
			Mode:               "live",
			AccountID:          "acc-cli-rt",
			ColabEndpoint:      rtID,
			EnforceDoubleCheck: true,
		})
		if !errors.Is(relErr, racer.ErrInPool) {
			t.Fatalf("持在池卡对应的 nexus- 化名调用 Release 必须触发 ErrInPool，实际 relErr=%v", relErr)
		}
		if deleteHits.Load() != 0 {
			t.Fatalf("在池卡保护被绕过：mock 服务端收到 %d 次 DELETE", deleteHits.Load())
		}
	})
}
