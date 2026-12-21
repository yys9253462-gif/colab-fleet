// 包 gateway S68 回归测试：覆盖上游 HTTP 500 分级故障转移与部署级熔断、流式首有效帧前延迟发头、
// 全六条数据面错误响应头补齐、cache_aware 软降权/单槽溢出/异构速度感知，以及统一思考链归一化与 Muse Glimmer 防 500 护栏。
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func seedS68NodeAndDep(
	t *testing.T,
	svc *Service,
	nodeID, endpoint, depID, modelName, protocol, paramsJSON, workflowJSON, tuningJSON string,
	cuBalance float64,
	createdAt string,
) {
	t.Helper()
	now := core.UTCNowISO()
	if createdAt == "" {
		createdAt = now
	}
	if strings.TrimSpace(paramsJSON) == "" {
		paramsJSON = "{}"
	}
	if strings.TrimSpace(workflowJSON) == "" {
		workflowJSON = "{}"
	}
	if strings.TrimSpace(tuningJSON) == "" {
		tuningJSON = "{}"
	}
	_, err := svc.store.SQL.Exec(`
INSERT OR IGNORE INTO pool_nodes (
	id, name, source_type, gpu_type, vram_total_gb, vram_used_gb,
	disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
	endpoint_url, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
) VALUES (?, ?, 'colab', 'G4-Blackwell-96GB', 96.0, 20.0, 195.0, 30.0, 20.0, 12.35, 'running', ?, 'live', 0, ?, ?, ?)`,
		nodeID, "节点-"+nodeID, endpoint, now, now, now)
	if err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}
	recipeID := "rec-" + depID
	_, err = svc.store.SQL.Exec(`
INSERT OR IGNORE INTO recipes (
	id, name, category, description, builtin, workflow_json, extracted_params_json, created_at, updated_at
) VALUES (?, ?, 'llm', 'S68 测试配方', 0, ?, '[]', ?, ?)`,
		recipeID, "配方-"+depID, workflowJSON, now, now)
	if err != nil {
		t.Fatalf("写入测试配方失败: %v", err)
	}
	_, err = svc.store.SQL.Exec(`
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status, params_json,
	access_url, logs_json, model_name, gateway_base_url, gateway_endpoint_url,
	gateway_protocol, runtime_tuning_json, mode, created_at
) VALUES (?, ?, ?, ?, ?, 'running', ?, ?, '[]', ?, ?, ?, ?, ?, 'live', ?)`,
		depID, recipeID, "配方-"+depID, nodeID, "节点-"+nodeID, paramsJSON,
		endpoint, modelName, endpoint, endpoint, protocol, tuningJSON, createdAt)
	if err != nil {
		t.Fatalf("写入测试部署失败: %v", err)
	}
}

func TestS68_P0_01_HTTP500EngineCrashFailoverAndDeploymentCircuitIsolation(t *testing.T) {
	t.Run("peg-native与引擎崩溃500自动切健康节点并仅熔断故障部署不连坐同卡其他模型", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		ctx := context.Background()
		strat := "failover"
		thr := 2
		cd := 60
		retries := 2
		if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
			RoutingStrategy:               &strat,
			CircuitBreakerThreshold:       &thr,
			CircuitBreakerCooldownSeconds: &cd,
			MaxRetries:                    &retries,
		}); err != nil {
			t.Fatalf("更新网关配置失败: %v", err)
		}

		var badHits, okHits, siblingHits atomic.Int32
		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"code":500,"message":"The model produced output that does not match the expected peg-native format","type":"server_error"}}`))
		}))
		defer badSrv.Close()

		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			okHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok-backup","choices":[{"index":0,"message":{"role":"assistant","content":"健康备节点成功"},"finish_reason":"stop"}],"usage":{"prompt_tokens":8,"completion_tokens":6}}`))
		}))
		defer okSrv.Close()

		siblingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			siblingHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok-sibling","choices":[{"index":0,"message":{"role":"assistant","content":"同卡其他健康模型正常"},"finish_reason":"stop"}],"usage":{"prompt_tokens":4,"completion_tokens":4}}`))
		}))
		defer siblingSrv.Close()

		// 使用部署级端点解析器模拟同卡双部署（同一 node-bad 上挂坏部署 dep-bad 与健康模型 dep-sibling）
		WithDeploymentEndpointResolver(func(_ context.Context, depID, _, endpointURL, _ string) (string, error) {
			switch depID {
			case "dep-bad":
				return badSrv.URL, nil
			case "dep-sibling":
				return siblingSrv.URL, nil
			case "dep-ok":
				return okSrv.URL, nil
			default:
				return endpointURL, nil
			}
		})(svc)

		// failover 按 created_at 倒序，dep-bad 排在 dep-ok 之前
		seedS68NodeAndDep(t, svc, "node-ok", okSrv.URL, "dep-ok", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", `{"quant_tag":"Q4_K_M"}`, `{"engine":"llama-server"}`, "{}", 500, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "node-bad", badSrv.URL, "dep-bad", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", `{"quant_tag":"Q8_0"}`, `{"engine":"llama-server"}`, "{}", 1000, "2026-12-20T00:00:02Z")
		seedS68NodeAndDep(t, svc, "node-bad", siblingSrv.URL, "dep-sibling", "Qwen/Qwen4-35B", "openai-chat", `{}`, `{"engine":"vllm"}`, "{}", 1000, "2026-12-20T00:00:03Z")

		post := func(model string) *httptest.ResponseRecorder {
			body := fmt.Sprintf(`{"model":%q,"messages":[{"role":"user","content":"测试容错"}]}`, model)
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		// 第 1 次请求：主节点报 peg-native 500，必须立即无缝切到健康备节点返回 200
		rec1 := post("AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF")
		if rec1.Code != http.StatusOK || rec1.Header().Get("X-Nexus-Node-Id") != "node-ok" {
			t.Fatalf("第 1 次遇 peg-native 500 应自动故障转移到 node-ok 返回 200，实际 code=%d node=%q body=%s",
				rec1.Code, rec1.Header().Get("X-Nexus-Node-Id"), rec1.Body.String())
		}

		// 第 2、3、4 次请求：坏部署达到熔断阈值后必须被部署级熔断隔离，绝不重复 62/62 撞坏部署
		for i := 0; i < 3; i++ {
			rec := post("AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF")
			if rec.Code != http.StatusOK || rec.Header().Get("X-Nexus-Node-Id") != "node-ok" {
				t.Fatalf("第 %d 次后续请求应命中 node-ok，实际 code=%d node=%q", i+2, rec.Code, rec.Header().Get("X-Nexus-Node-Id"))
			}
		}
		if badHits.Load() > 2 {
			t.Fatalf("故障部署触发部署级熔断后不应继续挨打：badHits=%d（期望 <= 2）", badHits.Load())
		}
		if okHits.Load() != 4 {
			t.Fatalf("健康备节点应承接全部 4 次请求，实际 okHits=%d", okHits.Load())
		}

		// 关键隔离铁律：node-bad 的整卡节点级熔断必须保持关闭，同卡另一健康模型 dep-sibling 100% 正常响应！
		if svc.IsCircuitOpen("node-bad") {
			t.Fatal("违规连坐：单部署 peg-native 500 不得触发整张显卡节点熔断！")
		}
		recSib := post("Qwen/Qwen4-35B")
		if recSib.Code != http.StatusOK || recSib.Header().Get("X-Nexus-Node-Id") != "node-bad" || siblingHits.Load() != 1 {
			t.Fatalf("同卡其他健康模型部署被连坐影响：code=%d node=%q siblingHits=%d body=%s",
				recSib.Code, recSib.Header().Get("X-Nexus-Node-Id"), siblingHits.Load(), recSib.Body.String())
		}
	})

	t.Run("通用未知500连续达阈值在多节点池触发部署级熔断并切备节点", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		ctx := context.Background()
		strat := "failover"
		thr := 2
		retries := 2
		_, _ = svc.UpdateConfig(ctx, GatewayConfigPatchInput{
			RoutingStrategy:         &strat,
			CircuitBreakerThreshold: &thr,
			MaxRetries:              &retries,
		})

		var badHits, okHits atomic.Int32
		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			badHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"临时未知内部异常"}}`))
		}))
		defer badSrv.Close()
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			okHits.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok-2","choices":[{"index":0,"message":{"role":"assistant","content":"备节点正常"},"finish_reason":"stop"}]}`))
		}))
		defer okSrv.Close()

		seedS68NodeAndDep(t, svc, "node-g500-ok", okSrv.URL, "dep-g500-ok", "org/generic-500", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "node-g500-bad", badSrv.URL, "dep-g500-bad", "org/generic-500", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 200, "2026-12-20T00:00:02Z")

		send := func() *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/generic-500","messages":[{"role":"user","content":"测连续500"}]}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		// 第 1 次通用未知 500：遵守 BUG-87 首次温和透传 500（且携带 X-Nexus-Node-Id）
		r1 := send()
		if r1.Code != http.StatusInternalServerError || r1.Header().Get("X-Nexus-Node-Id") != "node-g500-bad" {
			t.Fatalf("第 1 次通用未知 500 应透传 500 并带节点头，实际 code=%d node=%q", r1.Code, r1.Header().Get("X-Nexus-Node-Id"))
		}
		// 第 2 次再撞同一部署触发连续 500 达阈值（thr=2）：必须立即故障转移至备节点返回 200 并熔断该坏部署！
		r2 := send()
		if r2.Code != http.StatusOK || r2.Header().Get("X-Nexus-Node-Id") != "node-g500-ok" {
			t.Fatalf("连续通用 500 达阈值后应自动切备节点返回 200，实际 code=%d node=%q body=%s", r2.Code, r2.Header().Get("X-Nexus-Node-Id"), r2.Body.String())
		}
		// 第 3 次直接命中健康备节点，不再撞坏部署
		r3 := send()
		if r3.Code != http.StatusOK || r3.Header().Get("X-Nexus-Node-Id") != "node-g500-ok" {
			t.Fatalf("熔断坏部署后第 3 次应直达健康节点，实际 code=%d node=%q", r3.Code, r3.Header().Get("X-Nexus-Node-Id"))
		}
		if badHits.Load() != 2 || okHits.Load() != 2 {
			t.Fatalf("期望 badHits=2 okHits=2，实际 badHits=%d okHits=%d", badHits.Load(), okHits.Load())
		}
		if svc.IsCircuitOpen("node-g500-bad") {
			t.Fatal("通用 500 仍严禁触发整卡节点级熔断")
		}
	})
}

func TestS68_P0_02_StreamDelayedHeadersAndPreFirstTokenFailover(t *testing.T) {
	t.Run("OpenAI与Anthropic流式首有效帧前遇peg-native500错帧无缝切备节点返回200", func(t *testing.T) {
		for _, tc := range []struct {
			name, path, hdrName, body, wantMarker string
		}{
			{
				name:       "OpenAI流式",
				path:       "/v1/chat/completions",
				hdrName:    "Authorization",
				body:       `{"model":"AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF","stream":true,"messages":[{"role":"user","content":"流式故障转移"}]}`,
				wantMarker: "健康流式回复",
			},
			{
				name:       "Anthropic流式",
				path:       "/v1/messages",
				hdrName:    "x-api-key",
				body:       `{"model":"AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF","stream":true,"max_tokens":128,"messages":[{"role":"user","content":"流式故障转移"}]}`,
				wantMarker: "健康流式回复",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
				strat := "failover"
				retries := 2
				_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
					RoutingStrategy: &strat,
					MaxRetries:      &retries,
				})

				var badHits, okHits atomic.Int32
				badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					badHits.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					// 还原 llama-server 现场：先发一帧空 role 块，随后发 peg-native 500 错误帧
					_, _ = io.WriteString(w, "data: {\"id\":\"cmpl-bad\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":null},\"finish_reason\":null}]}\n\n")
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
					_, _ = io.WriteString(w, "data: {\"error\":{\"code\":500,\"message\":\"The model produced output that does not match the expected peg-native format\",\"type\":\"server_error\"}}\n\n")
				}))
				defer badSrv.Close()

				okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					okHits.Add(1)
					w.Header().Set("Content-Type", "text/event-stream")
					w.WriteHeader(http.StatusOK)
					_, _ = io.WriteString(w, "data: {\"id\":\"cmpl-ok\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"\"},\"finish_reason\":null}]}\n\n")
					_, _ = io.WriteString(w, "data: {\"id\":\"cmpl-ok\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"健康流式回复\"},\"finish_reason\":\"stop\"}]}\n\n")
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
				}))
				defer okSrv.Close()

				seedS68NodeAndDep(t, svc, "node-stream-ok", okSrv.URL, "dep-s-ok", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "2026-12-20T00:00:01Z")
				seedS68NodeAndDep(t, svc, "node-stream-bad", badSrv.URL, "dep-s-bad", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 200, "2026-12-20T00:00:02Z")

				req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
				if tc.hdrName == "Authorization" {
					req.Header.Set("Authorization", "Bearer "+apiKey)
				} else {
					req.Header.Set(tc.hdrName, apiKey)
				}
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)

				if rec.Code != http.StatusOK {
					t.Fatalf("%s 应无缝切至备节点返回 200，实际 %d body=%s", tc.name, rec.Code, rec.Body.String())
				}
				if rec.Header().Get("X-Nexus-Node-Id") != "node-stream-ok" {
					t.Fatalf("%s 响应头 X-Nexus-Node-Id 应为备节点 node-stream-ok，实际 %q", tc.name, rec.Header().Get("X-Nexus-Node-Id"))
				}
				if !strings.Contains(rec.Body.String(), tc.wantMarker) {
					t.Fatalf("%s 响应体缺失备节点有效内容：%s", tc.name, rec.Body.String())
				}
				if strings.Contains(rec.Body.String(), "peg-native") {
					t.Fatalf("%s 响应体混入了主节点失败错误帧：%s", tc.name, rec.Body.String())
				}
				if badHits.Load() != 1 || okHits.Load() != 1 {
					t.Fatalf("%s 期望 badHits=1 okHits=1，实际 bad=%d ok=%d", tc.name, badHits.Load(), okHits.Load())
				}
			})
		}
	})

	t.Run("流式首有效帧前异常EOF断流立即切换备节点且首帧写出后不再重试", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		strat := "failover"
		retries := 2
		_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{
			RoutingStrategy: &strat,
			MaxRetries:      &retries,
		})

		var sendPartial atomic.Bool
		var backupHits atomic.Int32
		primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			if sendPartial.Load() {
				_, _ = io.WriteString(w, "data: {\"id\":\"p1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"半截首字\"}}]}\n\n")
				return // 首有效帧已发出后断流
			}
			// 仅发空角色帧后立即 EOF 断流（尚未发出任何有效词元）
			_, _ = io.WriteString(w, "data: {\"id\":\"p0\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		}))
		defer primarySrv.Close()

		backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			backupHits.Add(1)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"b1\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"备卡兜底\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer backupSrv.Close()

		seedS68NodeAndDep(t, svc, "node-eof-ok", backupSrv.URL, "dep-eof-ok", "org/eof-test", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "node-eof-bad", primarySrv.URL, "dep-eof-bad", "org/eof-test", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 200, "2026-12-20T00:00:02Z")

		// 1. 首有效帧前 EOF 必须无缝切到备卡
		req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/eof-test","stream":true,"messages":[{"role":"user","content":"eof1"}]}`))
		req1.Header.Set("Authorization", "Bearer "+apiKey)
		rec1 := httptest.NewRecorder()
		router.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusOK || rec1.Header().Get("X-Nexus-Node-Id") != "node-eof-ok" || backupHits.Load() != 1 {
			t.Fatalf("首有效帧前 EOF 未无缝切备卡：code=%d node=%q backupHits=%d body=%s",
				rec1.Code, rec1.Header().Get("X-Nexus-Node-Id"), backupHits.Load(), rec1.Body.String())
		}

		// 2. 重置熔断后，一旦主节点写出首有效词元再断流，绝不能再重试备卡
		svc.ResetCircuitBreakers("")
		sendPartial.Store(true)
		req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/eof-test","stream":true,"messages":[{"role":"user","content":"eof2"}]}`))
		req2.Header.Set("Authorization", "Bearer "+apiKey)
		rec2 := httptest.NewRecorder()
		router.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK || !strings.Contains(rec2.Body.String(), "半截首字") || backupHits.Load() != 1 {
			t.Fatalf("写出首有效帧后不应重试备卡：code=%d backupHits=%d body=%s", rec2.Code, backupHits.Load(), rec2.Body.String())
		}
	})

	t.Run("全候选流式首有效帧前均报500时返回真实HTTP500而非假200并带节点头", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":500,\"message\":\"The model produced output that does not match the expected peg-native format\",\"type\":\"server_error\"}}\n\n")
		}))
		defer badSrv.Close()

		seedS68NodeAndDep(t, svc, "node-only-500", badSrv.URL, "dep-only-500", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "")

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF","stream":true,"messages":[{"role":"user","content":"单点500"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("首有效帧前流内 500 不应伪装成假 200，期望 500，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		if rec.Header().Get("X-Nexus-Node-Id") != "node-only-500" || rec.Header().Get("X-Nexus-Mode") != "live" {
			t.Fatalf("流式真实 500 缺失追踪响应头：node=%q mode=%q", rec.Header().Get("X-Nexus-Node-Id"), rec.Header().Get("X-Nexus-Mode"))
		}
	})
}

func TestS68_P0_03_AllSixDataPlaneErrorResponseHeaders(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	zero := 0
	_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{MaxRetries: &zero})

	var statusToReturn atomic.Int32
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code := int(statusToReturn.Load())
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = fmt.Fprintf(w, `{"error":{"message":"上游模拟返回 %d"}}`, code)
	}))
	defer errSrv.Close()

	seedS68NodeAndDep(t, svc, "n-chat", errSrv.URL, "d-chat", "org/hdr-chat", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 100, "")
	seedS68NodeAndDep(t, svc, "n-img", errSrv.URL, "d-img", "org/hdr-img", "openai-image", "{}", `{"engine":"diffusers-image"}`, "{}", 100, "")
	seedS68NodeAndDep(t, svc, "n-vid", errSrv.URL, "d-vid", "org/hdr-vid", "openai-video", "{}", `{"engine":"diffusers-video"}`, "{}", 100, "")
	seedS68NodeAndDep(t, svc, "n-tts", errSrv.URL, "d-tts", "org/hdr-tts", "audio-speech", "{}", `{"engine":"tts-server"}`, "{}", 100, "")
	seedS68NodeAndDep(t, svc, "n-asr", errSrv.URL, "d-asr", "org/hdr-asr", "audio-transcriptions", "{}", `{"engine":"transformers-audio"}`, "{}", 100, "")

	callJSON := func(path, hdrName, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		if hdrName == "Authorization" {
			req.Header.Set("Authorization", "Bearer "+apiKey)
		} else {
			req.Header.Set(hdrName, apiKey)
		}
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}
	callASR := func() *httptest.ResponseRecorder {
		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		_ = mw.WriteField("model", "org/hdr-asr")
		fw, _ := mw.CreateFormFile("file", "clip.wav")
		_, _ = fw.Write([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00"))
		_ = mw.Close()
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mp)
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	for _, upstreamCode := range []int{http.StatusBadRequest, http.StatusInternalServerError, http.StatusBadGateway} {
		statusToReturn.Store(int32(upstreamCode))
		svc.ResetCircuitBreakers("")
		wantHTTP := upstreamCode

		cases := []struct {
			name     string
			wantNode string
			run      func() *httptest.ResponseRecorder
		}{
			{"对话", "n-chat", func() *httptest.ResponseRecorder {
				return callJSON("/v1/chat/completions", "Authorization", `{"model":"org/hdr-chat","messages":[{"role":"user","content":"hi"}]}`)
			}},
			{"Anthropic", "n-chat", func() *httptest.ResponseRecorder {
				return callJSON("/v1/messages", "x-api-key", `{"model":"org/hdr-chat","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`)
			}},
			{"向量", "n-chat", func() *httptest.ResponseRecorder {
				return callJSON("/v1/embeddings", "Authorization", `{"model":"org/hdr-chat","input":"hello"}`)
			}},
			{"图像", "n-img", func() *httptest.ResponseRecorder {
				return callJSON("/v1/images/generations", "Authorization", `{"model":"org/hdr-img","prompt":"cat"}`)
			}},
			{"视频", "n-vid", func() *httptest.ResponseRecorder {
				return callJSON("/v1/videos/generations", "Authorization", `{"model":"org/hdr-vid","prompt":"wave"}`)
			}},
			{"语音合成", "n-tts", func() *httptest.ResponseRecorder {
				return callJSON("/v1/audio/speech", "Authorization", `{"model":"org/hdr-tts","input":"hello"}`)
			}},
			{"语音转写", "n-asr", callASR},
		}

		for _, tc := range cases {
			svc.ResetCircuitBreakers("")
			rec := tc.run()
			if rec.Code != wantHTTP {
				t.Fatalf("%s 上游 %d 期望 HTTP %d，实际 %d body=%s", tc.name, upstreamCode, wantHTTP, rec.Code, rec.Body.String())
			}
			if rec.Header().Get("X-Nexus-Node-Id") != tc.wantNode || rec.Header().Get("X-Nexus-Mode") != "live" {
				t.Fatalf("%s 上游 %d 缺失错误追踪头：X-Nexus-Node-Id=%q（期望 %q）X-Nexus-Mode=%q",
					tc.name, upstreamCode, rec.Header().Get("X-Nexus-Node-Id"), tc.wantNode, rec.Header().Get("X-Nexus-Mode"))
			}
		}
	}

	// 前置 404 未命中任何节点，不应携带 X-Nexus-Node-Id
	rec404 := callJSON("/v1/chat/completions", "Authorization", `{"model":"org/nonexistent","messages":[{"role":"user","content":"hi"}]}`)
	if rec404.Code != http.StatusNotFound || rec404.Header().Get("X-Nexus-Node-Id") != "" {
		t.Fatalf("未命中节点的前置 404 不应带节点头：code=%d node=%q", rec404.Code, rec404.Header().Get("X-Nexus-Node-Id"))
	}
}

func TestS68_P0_04_CacheAwareSoftPenaltySingleSlotOverflowAndSpeedAwareness(t *testing.T) {
	t.Run("亲和节点报500后进入软降权同前缀重试立刻避开不锁死", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		ctx := context.Background()
		strat := "cache_aware"
		thr := 3
		retries := 0 // 即使禁用单请求内重试，客户端二次重试同一道题也必须自动绕过刚报 500 的坏卡！
		_, _ = svc.UpdateConfig(ctx, GatewayConfigPatchInput{
			RoutingStrategy:         &strat,
			CircuitBreakerThreshold: &thr,
			MaxRetries:              &retries,
		})

		srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"The model produced output that does not match the expected peg-native format"}}`))
		}))
		defer srvA.Close()
		srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok-b","choices":[{"index":0,"message":{"role":"assistant","content":"节点B正常"},"finish_reason":"stop"}]}`))
		}))
		defer srvB.Close()

		seedS68NodeAndDep(t, svc, "node-aff-a", srvA.URL, "dep-aff-a", "org/aff-model", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "")
		seedS68NodeAndDep(t, svc, "node-aff-b", srvB.URL, "dep-aff-b", "org/aff-model", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "")

		// 找一个确定哈希命中 node-aff-a 的系统提示词
		var pinnedSys string
		for i := 0; i < 100; i++ {
			cand := fmt.Sprintf("固定系统提示词-%d", i)
			k := extractChatAffinityKey(nil, map[string]any{
				"messages": []any{
					map[string]any{"role": "system", "content": cand},
					map[string]any{"role": "user", "content": "题目"},
				},
			})
			ord := svc.orderTargetsWithAffinity([]RouteTarget{
				{DeploymentID: "dep-aff-a", NodeID: "node-aff-a", ModelName: "org/aff-model"},
				{DeploymentID: "dep-aff-b", NodeID: "node-aff-b", ModelName: "org/aff-model"},
			}, "cache_aware", k)
			if ord[0].NodeID == "node-aff-a" {
				pinnedSys = cand
				break
			}
		}
		if pinnedSys == "" {
			t.Fatal("未能构造命中 node-aff-a 的亲和前缀")
		}

		body := fmt.Sprintf(`{"model":"org/aff-model","messages":[{"role":"system","content":%q},{"role":"user","content":"题目"}]}`, pinnedSys)
		req1 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req1.Header.Set("Authorization", "Bearer "+apiKey)
		rec1 := httptest.NewRecorder()
		router.ServeHTTP(rec1, req1)
		if rec1.Code != http.StatusInternalServerError || rec1.Header().Get("X-Nexus-Node-Id") != "node-aff-a" {
			t.Fatalf("首次请求预期命中坏卡 node-aff-a 返回 500，实际 code=%d node=%q", rec1.Code, rec1.Header().Get("X-Nexus-Node-Id"))
		}

		// 客户端使用完全相同的 system+user 重试：node-aff-a 已软降权，必须立刻切往 node-aff-b！
		req2 := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req2.Header.Set("Authorization", "Bearer "+apiKey)
		rec2 := httptest.NewRecorder()
		router.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusOK || rec2.Header().Get("X-Nexus-Node-Id") != "node-aff-b" {
			t.Fatalf("同前缀二次重试仍锁死在坏卡！期望 node-aff-b 返回 200，实际 code=%d node=%q body=%s",
				rec2.Code, rec2.Header().Get("X-Nexus-Node-Id"), rec2.Body.String())
		}
	})

	t.Run("单槽模型并发差1立即溢出到空闲备节点且异构速差优先调度空闲快节点", func(t *testing.T) {
		svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
		ctx := context.Background()

		seedS68NodeAndDep(t, svc, "node-fast-g4", "http://127.0.0.1:19101", "dep-fast-g4", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", `{"quant_tag":"Q8_0"}`, `{"engine":"llama-server"}`, "{}", 100, "")
		seedS68NodeAndDep(t, svc, "node-slow-l4", "http://127.0.0.1:19102", "dep-slow-l4", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", `{"quant_tag":"Q4_K_M"}`, `{"engine":"llama-server"}`, "{}", 100, "")

		// 写入实测解码速率样本：快卡 47.6 tok/s vs 慢卡 14.5 tok/s（3.28 倍速差）
		fastTPS := 47.6
		slowTPS := 14.5
		nowObs := time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")
		svc.LogRequest(ctx, GatewayRequestLog{
			Protocol: "openai-chat", Model: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			NodeID: "node-fast-g4", StatusCode: 200, Mode: "live", LatencyMS: 1200,
			timings: nativeTimings{deploymentID: "dep-fast-g4", generationTPS: &fastTPS, observedAt: nowObs},
		})
		svc.LogRequest(ctx, GatewayRequestLog{
			Protocol: "openai-chat", Model: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			NodeID: "node-slow-l4", StatusCode: 200, Mode: "live", LatencyMS: 3800,
			timings: nativeTimings{deploymentID: "dep-slow-l4", generationTPS: &slowTPS, observedAt: nowObs},
		})
		svc.InvalidateLatencyCache()

		cfg, _ := svc.GetConfig(ctx)
		// 1. 低并发全空闲态：即使随机 20 个不同亲和键，有 >=1.5x 速差且快卡空闲时应 100% 优先命中快卡！
		for i := 0; i < 20; i++ {
			aff := extractChatAffinityKey(nil, map[string]any{"prompt_cache_key": fmt.Sprintf("probe-speed-%d", i)})
			targets, _, err := svc.resolveModelTargetsWithAffinity(ctx, cfg, "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "chat", nil, aff)
			if err != nil || len(targets) != 2 {
				t.Fatalf("解析异构目标失败: len=%d err=%v", len(targets), err)
			}
			if targets[0].NodeID != "node-fast-g4" {
				t.Fatalf("第 %d 轮空闲态异构速差(47.6 vs 14.5)未优先调度快卡，实际命中 %s", i, targets[0].NodeID)
			}
		}

		// 2. 单槽（llama-server 默认 -np 1）快卡在途=1 时，第 2 路并发必须立即溢出到空闲慢卡，不硬挤单槽排队！
		rel := svc.beginNodeInFlight("node-fast-g4")
		defer rel()
		aff := extractChatAffinityKey(nil, map[string]any{"prompt_cache_key": "single-slot-overflow"})
		targets, _, err := svc.resolveModelTargetsWithAffinity(ctx, cfg, "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "chat", nil, aff)
		if err != nil || len(targets) != 2 {
			t.Fatalf("解析单槽溢出目标失败: %v", err)
		}
		if targets[0].NodeID != "node-slow-l4" {
			t.Fatalf("单槽主卡在途=1 时应立即溢出至空闲备卡 node-slow-l4，实际仍打给 %s", targets[0].NodeID)
		}
	})
}

func TestS68_P1_05_UnifiedThinkingNormalizeAndMuseGlimmerSafety(t *testing.T) {
	t.Run("Muse-Glimmer关闭思考严禁下发chat_template_kwargs.reasoning_effort=none并安全注入low与ReasoningStrength0", func(t *testing.T) {
		const museModel = "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"

		// 1. 必拆暗雷：管理员热调 thinking_mode=off 绝不能写出 chat_template_kwargs.reasoning_effort="none"
		pTuningOff := map[string]any{
			"model":    museModel,
			"messages": []any{map[string]any{"role": "user", "content": "13加8等于几？"}},
		}
		ApplyTuningToChatPayload(pTuningOff, &RuntimeTuning{ThinkingMode: "off"})
		if ctk, ok := pTuningOff["chat_template_kwargs"].(map[string]any); ok {
			if re, _ := ctk["reasoning_effort"].(string); strings.EqualFold(re, "none") {
				t.Fatalf("严重回归：Muse-Glimmer 仍下发了必炸 Jinja 500 的 chat_template_kwargs.reasoning_effort=none: %+v", pTuningOff)
			}
		}
		if pTuningOff["reasoning_effort"] != "low" {
			t.Fatalf("Muse-Glimmer 热调关思考应映射为顶层 reasoning_effort=low，实际 %+v", pTuningOff)
		}

		// 2. 五种客户端关思考入参统一归一化，且不破坏用户系统指令
		cases := []struct {
			name    string
			payload map[string]any
		}{
			{"顶层enable_thinking=false", map[string]any{
				"model": museModel, "enable_thinking": false,
				"messages": []any{map[string]any{"role": "system", "content": "你是严谨助手"}, map[string]any{"role": "user", "content": "你好"}},
			}},
			{"ctk.enable_thinking=false", map[string]any{
				"model": museModel, "chat_template_kwargs": map[string]any{"enable_thinking": false, "reasoning_effort": "none"},
				"messages": []any{map[string]any{"role": "user", "content": "你好"}},
			}},
			{"顶层reasoning_effort=none", map[string]any{
				"model": museModel, "reasoning_effort": "none",
				"messages": []any{map[string]any{"role": "user", "content": "你好"}},
			}},
			{"reasoning_budget=0", map[string]any{
				"model": museModel, "reasoning_budget": 0,
				"messages": []any{map[string]any{"role": "user", "content": "你好"}},
			}},
			{"Anthropic风格thinking.disabled", map[string]any{
				"model": museModel, "thinking": map[string]any{"type": "disabled"},
				"messages": []any{map[string]any{"role": "user", "content": "你好"}},
			}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				ApplyTuningToChatPayload(tc.payload, &RuntimeTuning{ThinkingMode: "auto"})
				if tc.payload["reasoning_effort"] != "low" {
					t.Fatalf("%s 期望顶层 reasoning_effort=low，实际 %+v", tc.name, tc.payload)
				}
				if ctk, ok := tc.payload["chat_template_kwargs"].(map[string]any); ok {
					if re, _ := ctk["reasoning_effort"].(string); strings.EqualFold(re, "none") {
						t.Fatalf("%s 残留了会炸 500 的 chat_template_kwargs.reasoning_effort=none: %+v", tc.name, ctk)
					}
				}
				if _, hasThinking := tc.payload["thinking"]; hasThinking {
					t.Fatalf("%s 应清理上游不识别的顶层 thinking 对象：%v", tc.name, tc.payload)
				}
				msgs, _ := tc.payload["messages"].([]any)
				if len(msgs) == 0 {
					t.Fatalf("%s messages 为空", tc.name)
				}
				firstSys, _ := msgs[0].(map[string]any)
				sysContent, _ := firstSys["content"].(string)
				if firstSys["role"] != "system" || !strings.Contains(sysContent, "Reasoning strength: 0.") {
					t.Fatalf("%s 应安全前置 Reasoning strength: 0.，实际首条消息=%+v", tc.name, firstSys)
				}
				if tc.name == "顶层enable_thinking=false" && !strings.Contains(sysContent, "你是严谨助手") {
					t.Fatalf("注入 Reasoning strength: 0. 破坏了用户原有 system 指令：%q", sysContent)
				}
			})
		}

		// 3. 正预算 reasoning_budget 映射为 llama-server 识别的 reasoning_budget_tokens
		pBudget := map[string]any{
			"model":            museModel,
			"reasoning_budget": 256,
			"messages":         []any{map[string]any{"role": "user", "content": "限额思考"}},
		}
		ApplyTuningToChatPayload(pBudget, &RuntimeTuning{ThinkingMode: "auto"})
		if pBudget["reasoning_budget_tokens"] != 256 {
			t.Fatalf("正预算 reasoning_budget 应同步映射为 reasoning_budget_tokens=256，实际 %+v", pBudget)
		}
	})

	t.Run("通用推理模型顶层enable_thinking与reasoning_budget受客户端优先保护且Anthropic预算透传", func(t *testing.T) {
		// 1. 顶层 enable_thinking=false 不得被热调 ThinkingMode="on" (OverrideClient=false) 覆写，并同步至 chat_template_kwargs
		pQwen := map[string]any{
			"model":           "Qwen/Qwen3-32B",
			"enable_thinking": false,
			"messages":        []any{map[string]any{"role": "user", "content": "简洁答"}},
		}
		ApplyTuningToChatPayload(pQwen, &RuntimeTuning{ThinkingMode: "on", OverrideClient: false})
		ctk, _ := pQwen["chat_template_kwargs"].(map[string]any)
		if ctk == nil || ctk["enable_thinking"] != false {
			t.Fatalf("顶层 enable_thinking=false 被热调误覆写或未映射到 chat_template_kwargs：%+v", pQwen)
		}

		// 2. reasoning_budget 同步映射 reasoning_budget_tokens 且受客户端优先保护
		pDS := map[string]any{
			"model":            "deepseek-ai/DeepSeek-R1-GGUF",
			"reasoning_budget": 512,
			"messages":         []any{map[string]any{"role": "user", "content": "推理"}},
		}
		ApplyTuningToChatPayload(pDS, &RuntimeTuning{ThinkingMode: "off", OverrideClient: false})
		if pDS["reasoning_budget_tokens"] != 512 {
			t.Fatalf("reasoning_budget 未映射为 reasoning_budget_tokens=512：%+v", pDS)
		}
		if ctkDS, ok := pDS["chat_template_kwargs"].(map[string]any); ok && ctkDS["enable_thinking"] == false {
			t.Fatalf("客户端传了正预算 reasoning_budget=512，热调 off 不应反向覆写关闭思考：%+v", pDS)
		}

		// 3. Anthropic thinking.budget_tokens 透传为 reasoning_budget 与 reasoning_budget_tokens
		anthOut := translateAnthropicToOpenAI(map[string]any{
			"model":    "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			"messages": []any{map[string]any{"role": "user", "content": "深度思考"}},
			"thinking": map[string]any{"type": "enabled", "budget_tokens": json.Number("1024")},
		}, false)
		if anthOut["reasoning_budget_tokens"] != 1024 || anthOut["reasoning_budget"] != 1024 {
			t.Fatalf("Anthropic thinking.budget_tokens 未透传为 reasoning_budget/reasoning_budget_tokens=1024：%+v", anthOut)
		}

		// 4. 端到端通过 /v1/messages 关闭 Muse-Glimmer 思考，验证上游收到的真实 JSON 绝不含 none 且含 low 与 Reasoning strength: 0.
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var captured map[string]any
		upSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &captured)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"ok-muse","choices":[{"index":0,"message":{"role":"assistant","content":"21"},"finish_reason":"stop"}],"usage":{"prompt_tokens":10,"completion_tokens":2}}`))
		}))
		defer upSrv.Close()
		seedS68NodeAndDep(t, svc, "n-muse", upSrv.URL, "d-muse", "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "openai-chat", `{"quant_tag":"Q4_K_M"}`, `{"engine":"llama-server"}`, `{"thinking_mode":"auto"}`, 100, "")

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{
			"model":"AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
			"max_tokens":64,
			"system":"只回答数字。",
			"thinking":{"type":"disabled"},
			"messages":[{"role":"user","content":"13+8=?"}]
		}`))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("Anthropic 关闭 Muse-Glimmer 思考端到端失败: code=%d body=%s", rec.Code, rec.Body.String())
		}
		if captured["reasoning_effort"] != "low" {
			t.Fatalf("上游应收到顶层 reasoning_effort=low，实际 %+v", captured)
		}
		if ctkCap, ok := captured["chat_template_kwargs"].(map[string]any); ok {
			if re, _ := ctkCap["reasoning_effort"].(string); strings.EqualFold(re, "none") {
				t.Fatalf("上游收到了致命 chat_template_kwargs.reasoning_effort=none：%+v", ctkCap)
			}
		}
		msgsCap, _ := captured["messages"].([]any)
		if len(msgsCap) == 0 || !strings.Contains(fmt.Sprint(msgsCap[0].(map[string]any)["content"]), "Reasoning strength: 0.") {
			t.Fatalf("上游未收到安全前置的 Reasoning strength: 0.：%+v", msgsCap)
		}
	})
}

func TestS68_EdgeCases_Fatal500Keywords_ResetPrune_Race_And_MuseGuards(t *testing.T) {
	t.Run("500引擎崩溃特征精确分类且不误伤常规英文词与422铁律", func(t *testing.T) {
		fatalBodies := []string{
			`{"error":{"message":"The model produced output that does not match the expected peg-native format"}}`,
			`{"error":{"message":"failed to parse assistant output"}}`,
			`{"error":{"type":"upstream_model_error","message":"runtime failure"}}`,
			`{"error":{"message":"logits contain NaN during sampling"}}`,
			`{"error":{"message":"GGML_ASSERT(a->ne[0] == b->ne[0]) failed"}}`,
			`{"error":{"message":"CUDA error: an illegal memory access was encountered"}}`,
		}
		for _, body := range fatalBodies {
			upErr := ClassifyUpstreamHTTPStatus("对话推理引擎", 500, []byte(body))
			if !upErr.ShouldFailover || !upErr.ShouldTripDeployment || upErr.ShouldTripCircuit {
				t.Fatalf("致命 500 分类异常 body=%s got=%+v", body, upErr)
			}
		}

		// 含 "nan" 子串的正常词汇与普通 OOM 绝不能误触发引擎崩溃部署熔断
		safe500Bodies := []string{
			`{"error":{"message":"financial report template missing"}}`,
			`{"error":{"message":"tenant quota lookup temporary error"}}`,
			`{"error":{"message":"显存瞬间 OOM，跳过此样本"}}`,
		}
		for _, body := range safe500Bodies {
			upErr := ClassifyUpstreamHTTPStatus("对话推理引擎", 500, []byte(body))
			if upErr.ShouldFailover || upErr.ShouldTripDeployment || upErr.ShouldTripCircuit {
				t.Fatalf("常规 500 不应误命中引擎崩溃分类 body=%s got=%+v", body, upErr)
			}
		}

		// 422 tool_arguments_too_large 与 4xx 绝不触发任何熔断或故障转移
		err422 := ClassifyUpstreamHTTPStatus("对话推理引擎", 422, []byte(`{"error":{"code":"tool_arguments_too_large","message":"NaN or peg-native text in 422"}}`))
		if err422.ShouldTripCircuit || err422.ShouldTripDeployment || err422.ShouldFailover {
			t.Fatalf("422 业务错误严禁触发任何熔断或故障转移: %+v", err422)
		}
	})

	t.Run("部署级熔断随节点复位与下线回收并抗高并发竞态", func(t *testing.T) {
		svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
		ctx := context.Background()
		thr := 2
		_, _ = svc.UpdateConfig(ctx, GatewayConfigPatchInput{CircuitBreakerThreshold: &thr})

		svc.recordDeploymentEngineFailure(ctx, "dep-race-1", "node-race-1", "peg-native #1")
		if svc.IsDeploymentCircuitOpen("dep-race-1") {
			t.Fatal("未达阈值 2 不应提前熔断部署")
		}
		if !svc.IsDeploymentSoftPenalized("dep-race-1") {
			t.Fatal("首次引擎 500 即应进入软降权退避窗口")
		}
		svc.recordDeploymentEngineFailure(ctx, "dep-race-1", "node-race-1", "peg-native #2")
		if !svc.IsDeploymentCircuitOpen("dep-race-1") {
			t.Fatal("达到阈值 2 后必须打开部署级熔断")
		}
		if svc.IsCircuitOpen("node-race-1") {
			t.Fatal("部署级熔断绝不得污染节点级熔断")
		}

		// 指定节点复位必须联动清空该节点下所有部署级熔断与软降权
		svc.ResetCircuitBreakers("node-race-1")
		if svc.IsDeploymentCircuitOpen("dep-race-1") || svc.IsDeploymentSoftPenalized("dep-race-1") {
			t.Fatal("ResetCircuitBreakers 未联动复位部署级熔断与软降权")
		}

		// 下线回收必须清理超期部署状态
		svc.recordDeploymentEngineFailure(ctx, "dep-dead", "node-dead", "peg-native")
		svc.PruneStaleNodeStates(map[string]struct{}{}, time.Now().Add(24*time.Hour))
		svc.circuitMu.RLock()
		leakedDep := len(svc.depCircuits) + len(svc.depSoftPenalty) + len(svc.dep500Streaks)
		svc.circuitMu.RUnlock()
		if leakedDep != 0 {
			t.Fatalf("PruneStaleNodeStates 未清理下线节点部署级状态，残留=%d", leakedDep)
		}

		// 并发竞态压测（配合 -race 检测）
		targets := []RouteTarget{
			{DeploymentID: "dep-c1", NodeID: "node-c1", ModelName: "org/m", ParallelSlots: 1, GenerationTPS: 48.0},
			{DeploymentID: "dep-c2", NodeID: "node-c2", ModelName: "org/m", ParallelSlots: 1, GenerationTPS: 15.0},
		}
		var wg sync.WaitGroup
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(id int) {
				defer wg.Done()
				for j := 0; j < 80; j++ {
					dk := fmt.Sprintf("dep-c%d", (id+j)%2+1)
					nid := fmt.Sprintf("node-c%d", (id+j)%2+1)
					switch j % 5 {
					case 0:
						svc.recordDeploymentEngineFailure(ctx, dk, nid, "peg-native")
					case 1:
						_ = svc.recordDeploymentGeneric500(ctx, dk, nid, "500", true)
					case 2:
						svc.recordDeploymentSuccess(dk)
					case 3:
						_ = svc.orderTargetsWithAffinity(targets, "cache_aware", fmt.Sprintf("k-%d", j))
					case 4:
						_ = svc.IsDeploymentCircuitOpen(dk)
						_ = svc.IsDeploymentSoftPenalized(dk)
					}
				}
			}(i)
		}
		wg.Wait()
	})

	t.Run("Anthropic流式首帧前EOF切备节点与全候选500返回真实500信封", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		strat := "failover"
		retries := 2
		_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &strat, MaxRetries: &retries})

		eofSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		}))
		defer eofSrv.Close()
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"克劳德备卡接管\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer okSrv.Close()

		seedS68NodeAndDep(t, svc, "n-anth-ok", okSrv.URL, "d-anth-ok", "org/anth-eof", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "n-anth-eof", eofSrv.URL, "d-anth-eof", "org/anth-eof", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 200, "2026-12-20T00:00:02Z")

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/anth-eof","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"测试"}]}`))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Nexus-Node-Id") != "n-anth-ok" || !strings.Contains(rec.Body.String(), "克劳德备卡接管") {
			t.Fatalf("Anthropic 流式首帧前 EOF 未无缝切备卡：code=%d node=%q body=%s", rec.Code, rec.Header().Get("X-Nexus-Node-Id"), rec.Body.String())
		}

		// 全候选首帧前流内 500：返回真实 HTTP 500 Anthropic JSON 错误信封 + 节点头
		err500Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"error\":{\"code\":500,\"message\":\"The model produced output that does not match the expected peg-native format\",\"type\":\"server_error\"}}\n\n")
		}))
		defer err500Srv.Close()
		seedS68NodeAndDep(t, svc, "n-anth-500", err500Srv.URL, "d-anth-500", "org/anth-500", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "")
		req2 := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/anth-500","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"单点"}]}`))
		req2.Header.Set("x-api-key", apiKey)
		rec2 := httptest.NewRecorder()
		router.ServeHTTP(rec2, req2)
		if rec2.Code != http.StatusInternalServerError || rec2.Header().Get("X-Nexus-Node-Id") != "n-anth-500" || !strings.Contains(rec2.Body.String(), `"type":"error"`) {
			t.Fatalf("Anthropic 单点流内 500 应返回真实 500 信封与节点头：code=%d node=%q body=%s", rec2.Code, rec2.Header().Get("X-Nexus-Node-Id"), rec2.Body.String())
		}
	})

	t.Run("Muse-Glimmer尊重用户自写ReasoningStrength不原地污染原切片且同构速差不破坏均衡", func(t *testing.T) {
		const museModel = "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"
		origMsgs := []any{
			map[string]any{"role": "system", "content": "原有指令"},
			map[string]any{"role": "user", "content": "测试"},
		}
		payload := map[string]any{
			"model":           museModel,
			"enable_thinking": false,
			"messages":        origMsgs,
		}
		ApplyTuningToChatPayload(payload, &RuntimeTuning{ThinkingMode: "auto"})
		if origMsgs[0].(map[string]any)["content"] != "原有指令" {
			t.Fatalf("normalizeChatThinkingPayload 原地污染了调用方原 messages 切片：%v", origMsgs[0])
		}

		// 用户已自行声明 Reasoning strength 时绝不重复覆盖
		userCustom := map[string]any{
			"model":            museModel,
			"reasoning_effort": "none",
			"messages": []any{
				map[string]any{"role": "system", "content": "Reasoning strength: 32.\n保持严谨"},
				map[string]any{"role": "user", "content": "hi"},
			},
		}
		ApplyTuningToChatPayload(userCustom, &RuntimeTuning{ThinkingMode: "auto"})
		gotSys := userCustom["messages"].([]any)[0].(map[string]any)["content"].(string)
		if strings.Contains(gotSys, "Reasoning strength: 0.") || !strings.Contains(gotSys, "Reasoning strength: 32.") {
			t.Fatalf("不应覆盖用户自行声明的 Reasoning strength：%q", gotSys)
		}

		// 非法档位 minimal / max 安全矫正
		pMin := map[string]any{"model": museModel, "reasoning_effort": "minimal", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		ApplyTuningToChatPayload(pMin, &RuntimeTuning{ThinkingMode: "auto"})
		if pMin["reasoning_effort"] != "low" {
			t.Fatalf("Muse-Glimmer minimal 应安全矫正为 low，实际 %v", pMin["reasoning_effort"])
		}

		// 热调增量扩展字段 reasoning_effort + reasoning_budget 与配方端对齐生效
		b256 := 256
		pRtExt := map[string]any{"model": museModel, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		ApplyTuningToChatPayloadWithEngine(pRtExt, &RuntimeTuning{
			ThinkingMode:    "auto",
			ReasoningEffort: "medium",
			ReasoningBudget: &b256,
		}, "llama-server")
		if pRtExt["reasoning_effort"] != "medium" || pRtExt["reasoning_budget_tokens"] != 256 {
			t.Fatalf("热调扩展 reasoning_effort/reasoning_budget 未正确注入归一化：%+v", pRtExt)
		}

		// 同构相近速度（48 vs 45，差距 1.07x < 1.5x）应保持轮转均衡，不把全量压向单卡
		svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
		sameTier := []RouteTarget{
			{DeploymentID: "d1", NodeID: "n1", ModelName: "org/m", GenerationTPS: 48.0},
			{DeploymentID: "d2", NodeID: "n2", ModelName: "org/m", GenerationTPS: 45.0},
		}
		seen := map[string]int{}
		for range 6 {
			seen[svc.orderTargetsWithAffinity(sameTier, "least_inflight", "")[0].NodeID]++
		}
		if seen["n1"] != 3 || seen["n2"] != 3 {
			t.Fatalf("同构相近速度(<1.5x)应保持 3:3 均衡轮转，实际 %+v", seen)
		}
	})
}

func TestS68_Polish_ThinkingBoundary_Hints_Embedded500_And_LastUpErr(t *testing.T) {
	t.Run("P1_2_热调reasoning_budget负1解除预算限制及冲突仲裁与override_client彻底清场", func(t *testing.T) {
		const museModel = "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"
		const qwenModel = "Qwen/Qwen3-32B"
		negOne := -1
		zero := 0
		pos256 := 256

		// 1. reasoning_budget = -1 在 override_client=true 时覆盖客户端原有 0/正预算与关闭开关，并透传 -1 到 reasoning_budget_tokens
		pMuseUnlimit := map[string]any{
			"model":                   museModel,
			"enable_thinking":         false,
			"reasoning_effort":        "none",
			"reasoning_budget":        0,
			"reasoning_budget_tokens": 0,
			"chat_template_kwargs":    map[string]any{"enable_thinking": false, "reasoning_effort": "none", "keep_flag": true},
			"messages":                []any{map[string]any{"role": "user", "content": "放开思考"}},
		}
		ApplyTuningToChatPayloadWithEngine(pMuseUnlimit, &RuntimeTuning{
			ThinkingMode:    "auto",
			OverrideClient:  true,
			ReasoningBudget: &negOne,
		}, "llama-server")
		if pMuseUnlimit["reasoning_budget"] != -1 || pMuseUnlimit["reasoning_budget_tokens"] != -1 {
			t.Fatalf("Muse-Glimmer 热调 reasoning_budget=-1 未覆盖客户端 0 预算并透传：%+v", pMuseUnlimit)
		}
		if _, hasET := pMuseUnlimit["enable_thinking"]; hasET {
			t.Fatalf("override_client=true 未清理客户端旧 enable_thinking：%+v", pMuseUnlimit)
		}
		if ctk, _ := pMuseUnlimit["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["keep_flag"] != true || ctk["enable_thinking"] != nil || ctk["reasoning_effort"] != nil {
			t.Fatalf("override_client=true 应仅清思考键并保留其他 chat_template_kwargs 字段：%+v", ctk)
		}
		if msgs := pMuseUnlimit["messages"].([]any); len(msgs) != 1 {
			t.Fatalf("reasoning_budget=-1 解除限制不应误注入 Reasoning strength: 0.：%+v", msgs)
		}

		// 通用模型同样支持 reasoning_budget=-1 覆盖客户端正预算
		pQwenUnlimit := map[string]any{
			"model":                   qwenModel,
			"reasoning_budget":        64,
			"reasoning_budget_tokens": 64,
			"messages":                []any{map[string]any{"role": "user", "content": "放开思考"}},
		}
		ApplyTuningToChatPayloadWithEngine(pQwenUnlimit, &RuntimeTuning{
			ThinkingMode:    "auto",
			OverrideClient:  true,
			ReasoningBudget: &negOne,
		}, "llama-server")
		if pQwenUnlimit["reasoning_budget"] != -1 || pQwenUnlimit["reasoning_budget_tokens"] != -1 {
			t.Fatalf("通用模型热调 reasoning_budget=-1 未覆盖并透传：%+v", pQwenUnlimit)
		}

		// 2. thinking_mode="on" + reasoning_effort="low"/"medium"：顶层与 ctk["reasoning_effort"] 统一，不再写死 "high"
		for _, mdl := range []string{museModel, qwenModel} {
			for _, eff := range []string{"low", "medium"} {
				p := map[string]any{"model": mdl, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
				ApplyTuningToChatPayloadWithEngine(p, &RuntimeTuning{
					ThinkingMode:    "on",
					ReasoningEffort: eff,
				}, "llama-server")
				ctk, _ := p["chat_template_kwargs"].(map[string]any)
				if p["reasoning_effort"] != eff || ctk == nil || ctk["reasoning_effort"] != eff || ctk["enable_thinking"] != true {
					t.Fatalf("模型 %s thinking_mode=on + reasoning_effort=%s 发生打架或未统一：payload=%+v", mdl, eff, p)
				}
			}
		}

		// 3. 矛盾热调组合：thinking_mode="off" + reasoning_effort="high" 以及 thinking_mode="on" + reasoning_budget=0 均按关闭优先仲裁
		pOffHighQwen := map[string]any{"model": qwenModel, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		ApplyTuningToChatPayloadWithEngine(pOffHighQwen, &RuntimeTuning{
			ThinkingMode:    "off",
			ReasoningEffort: "high",
			ReasoningBudget: &pos256,
		}, "llama-server")
		if ctk, _ := pOffHighQwen["chat_template_kwargs"].(map[string]any); ctk == nil || ctk["enable_thinking"] != false || ctk["reasoning_effort"] != "none" {
			t.Fatalf("Qwen thinking_mode=off + reasoning_effort=high 应以关闭为准：%+v", pOffHighQwen)
		}
		if _, hasTopEff := pOffHighQwen["reasoning_effort"]; hasTopEff {
			t.Fatalf("thinking_mode=off 不应下发矛盾顶层 reasoning_effort=high：%+v", pOffHighQwen)
		}
		if _, hasBud := pOffHighQwen["reasoning_budget"]; hasBud {
			t.Fatalf("thinking_mode=off 不应下发矛盾正预算：%+v", pOffHighQwen)
		}

		pOnZeroMuse := map[string]any{"model": museModel, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}
		ApplyTuningToChatPayloadWithEngine(pOnZeroMuse, &RuntimeTuning{
			ThinkingMode:    "on",
			ReasoningEffort: "high",
			ReasoningBudget: &zero,
		}, "llama-server")
		if pOnZeroMuse["reasoning_effort"] != "low" || pOnZeroMuse["reasoning_budget"] != 0 || pOnZeroMuse["reasoning_budget_tokens"] != 0 {
			t.Fatalf("Muse thinking_mode=on + reasoning_budget=0 应按关闭优先仲裁：%+v", pOnZeroMuse)
		}
		if ctk, ok := pOnZeroMuse["chat_template_kwargs"].(map[string]any); ok && (ctk["enable_thinking"] != nil || ctk["reasoning_effort"] != nil) {
			t.Fatalf("Muse 关闭优先后不应残留冲突 ctk 开关：%+v", ctk)
		}

		// 4. thinking_mode="auto" + override_client=true + reasoning_budget=0（非 Muse 模型）清理客户端 enable_thinking=true 可靠关闭
		pQwenOverrideOff := map[string]any{
			"model":                qwenModel,
			"enable_thinking":      true,
			"reasoning_effort":     "high",
			"chat_template_kwargs": map[string]any{"enable_thinking": true, "reasoning_effort": "high"},
			"messages":             []any{map[string]any{"role": "user", "content": "关闭思考"}},
		}
		ApplyTuningToChatPayloadWithEngine(pQwenOverrideOff, &RuntimeTuning{
			ThinkingMode:    "auto",
			OverrideClient:  true,
			ReasoningBudget: &zero,
		}, "llama-server")
		ctkOff, _ := pQwenOverrideOff["chat_template_kwargs"].(map[string]any)
		if ctkOff == nil || ctkOff["enable_thinking"] != false || ctkOff["reasoning_effort"] != "none" {
			t.Fatalf("Qwen override_client=true + reasoning_budget=0 关闭失效：%+v", pQwenOverrideOff)
		}
		if _, hasET := pQwenOverrideOff["enable_thinking"]; hasET {
			t.Fatalf("应清理客户端冲突顶层 enable_thinking：%+v", pQwenOverrideOff)
		}
		if _, hasEff := pQwenOverrideOff["reasoning_effort"]; hasEff {
			t.Fatalf("应清理客户端冲突顶层 reasoning_effort：%+v", pQwenOverrideOff)
		}
		if pQwenOverrideOff["reasoning_budget"] != 0 || pQwenOverrideOff["reasoning_budget_tokens"] != 0 {
			t.Fatalf("应透传 0 预算：%+v", pQwenOverrideOff)
		}

		// 5. thinking_mode="auto" + override_client=true + reasoning_effort="medium"（非 Muse 模型）清理客户端 enable_thinking=false
		pQwenOverrideMed := map[string]any{
			"model":                qwenModel,
			"enable_thinking":      false,
			"chat_template_kwargs": map[string]any{"enable_thinking": false, "reasoning_effort": "none"},
			"messages":             []any{map[string]any{"role": "user", "content": "中等思考"}},
		}
		ApplyTuningToChatPayloadWithEngine(pQwenOverrideMed, &RuntimeTuning{
			ThinkingMode:    "auto",
			OverrideClient:  true,
			ReasoningEffort: "medium",
		}, "llama-server")
		if pQwenOverrideMed["reasoning_effort"] != "medium" {
			t.Fatalf("override_client=true + reasoning_effort=medium 未生效：%+v", pQwenOverrideMed)
		}
		if _, hasET := pQwenOverrideMed["enable_thinking"]; hasET {
			t.Fatalf("应清理客户端残留 enable_thinking=false：%+v", pQwenOverrideMed)
		}
		if _, hasCTK := pQwenOverrideMed["chat_template_kwargs"]; hasCTK {
			t.Fatalf("清空冲突键后空 chat_template_kwargs 应移除：%+v", pQwenOverrideMed)
		}

		// 6. 客户端直传顶层与 ctk 冲突 effort 经 normalizeChatThinkingPayload 统一消解
		pDirectConflict := map[string]any{
			"model":                museModel,
			"reasoning_effort":     "low",
			"chat_template_kwargs": map[string]any{"reasoning_effort": "high", "enable_thinking": true},
			"messages":             []any{map[string]any{"role": "user", "content": "hi"}},
		}
		ApplyTuningToChatPayloadWithEngine(pDirectConflict, &RuntimeTuning{ThinkingMode: "auto"}, "llama-server")
		if pDirectConflict["reasoning_effort"] != "low" || pDirectConflict["chat_template_kwargs"].(map[string]any)["reasoning_effort"] != "low" {
			t.Fatalf("Muse 直传冲突 effort 未统一为顶层 low：%+v", pDirectConflict)
		}

		// 7. override_client=false 且存在强制 tool_choice 时，reasoning_effort / reasoning_budget 不强注开启思考
		pForcedTool := map[string]any{
			"model":       qwenModel,
			"tools":       []any{map[string]any{"type": "function", "function": map[string]any{"name": "run"}}},
			"tool_choice": "required",
			"messages":    []any{map[string]any{"role": "user", "content": "call tool"}},
		}
		ApplyTuningToChatPayloadWithEngine(pForcedTool, &RuntimeTuning{
			ThinkingMode:    "auto",
			OverrideClient:  false,
			ReasoningEffort: "high",
			ReasoningBudget: &pos256,
		}, "llama-server")
		if pForcedTool["reasoning_effort"] != nil || pForcedTool["reasoning_budget"] != nil {
			t.Fatalf("强制 tool_choice 且未 override_client 时不应强注思考参数：%+v", pForcedTool)
		}
	})

	t.Run("P2_4_parseDeploymentRuntimeHints兼容回退workflow_json并行槽位", func(t *testing.T) {
		eng, slots := parseDeploymentRuntimeHints("org/m-gguf", `{"quant_tag":"Q4_K_M"}`, `{"engine":"llama-server","parallel_slots":2}`, nil)
		if eng != "llama-server" || slots != 2 {
			t.Fatalf("params 缺失时应回退读取 workflow_json.parallel_slots=2，实际 eng=%q slots=%d", eng, slots)
		}
		engAuto, slotsAuto := parseDeploymentRuntimeHints("org/m-gguf", `{"parallel_slots":"auto"}`, `{"engine":"llama-server","parallel_slots":4}`, nil)
		if engAuto != "llama-server" || slotsAuto != 1 {
			t.Fatalf("params 显式声明 auto 时不应误继承 workflow 固定槽位，期望保守单槽 1，实际 eng=%q slots=%d", engAuto, slotsAuto)
		}
		engParams, slotsParams := parseDeploymentRuntimeHints("org/m-gguf", `{"np":"3"}`, `{"engine":"llama-server","parallel_slots":2}`, nil)
		if engParams != "llama-server" || slotsParams != 3 {
			t.Fatalf("params 显式声明 np=3 应优先于 workflow_json，实际 eng=%q slots=%d", engParams, slotsParams)
		}
	})

	t.Run("P2_5a_无code与type的SSE内嵌peg-native错帧归类部署级500不连坐整卡", func(t *testing.T) {
		upErr := classifyEmbeddedUpstreamClientError("对话推理引擎", map[string]any{
			"message": "The model produced output that does not match the expected peg-native format",
		})
		if upErr == nil || upErr.StatusCode != http.StatusInternalServerError || !upErr.ShouldTripDeployment || !upErr.ShouldFailover || upErr.ShouldTripCircuit {
			t.Fatalf("无 code/type 的内嵌 peg-native 错帧应归类为部署级 500 且不熔断整卡，实际 %+v", upErr)
		}

		// 端到端流式验证：主节点发无 code/type 的 SSE 内嵌 peg-native 错帧，自动切备节点且不熔断主节点整卡
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		strat := "failover"
		retries := 2
		_, _ = svc.UpdateConfig(context.Background(), GatewayConfigPatchInput{RoutingStrategy: &strat, MaxRetries: &retries})

		badSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"error\":{\"message\":\"The model produced output that does not match the expected peg-native format\"}}\n\n")
		}))
		defer badSrv.Close()
		okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"id\":\"ok\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"备卡接管\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		}))
		defer okSrv.Close()

		seedS68NodeAndDep(t, svc, "n-emb-ok", okSrv.URL, "d-emb-ok", "org/emb-peg", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "n-emb-bad", badSrv.URL, "d-emb-bad", "org/emb-peg", "openai-chat", "{}", `{"engine":"llama-server"}`, "{}", 200, "2026-12-20T00:00:02Z")

		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/emb-peg","stream":true,"messages":[{"role":"user","content":"测内嵌"}]}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || rec.Header().Get("X-Nexus-Node-Id") != "n-emb-ok" {
			t.Fatalf("无 code/type 的 SSE 内嵌 peg-native 应无缝切备卡返回 200，实际 code=%d node=%q body=%s", rec.Code, rec.Header().Get("X-Nexus-Node-Id"), rec.Body.String())
		}
		if svc.IsCircuitOpen("n-emb-bad") {
			t.Fatal("无 code/type 的 SSE 内嵌 peg-native 不得触发整卡节点级熔断")
		}
	})

	t.Run("P2_5b_非对话路由lastUpErr尾兜底透传真实500并带节点追踪头", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		ctx := context.Background()
		strat := "failover"
		retries := 2
		thr := 1
		cd := 60
		_, _ = svc.UpdateConfig(ctx, GatewayConfigPatchInput{
			RoutingStrategy:               &strat,
			MaxRetries:                    &retries,
			CircuitBreakerThreshold:       &thr,
			CircuitBreakerCooldownSeconds: &cd,
		})

		fatal500Srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"CUDA error: illegal memory access"}}`))
		}))
		defer fatal500Srv.Close()

		// 构造两候选：候选 1（较新）返引擎致命 500 触发 continue，候选 2（较旧）处于整卡节点熔断被 tryAcquireCircuitAttempt 跳过，
		// 从而命中循环结束后的 lastUpErr 尾兜底，验证必须返回真实 500 + X-Nexus-Node-Id 而非退化为 502。
		tripNode := func(nodeID string) {
			tok, ok := svc.tryAcquireCircuitAttempt(nodeID, time.Second)
			if ok {
				svc.recordNodeFailureWithToken(ctx, tok, "503 unavailable")
			}
		}

		seedS68NodeAndDep(t, svc, "n-emb2-trip", fatal500Srv.URL, "d-emb2-trip", "org/l-emb", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "n-emb2-500", fatal500Srv.URL, "d-emb2-500", "org/l-emb", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 200, "2026-12-20T00:00:02Z")
		seedS68NodeAndDep(t, svc, "n-img2-trip", fatal500Srv.URL, "d-img2-trip", "org/l-img", "openai-image", "{}", `{"engine":"diffusers-image"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "n-img2-500", fatal500Srv.URL, "d-img2-500", "org/l-img", "openai-image", "{}", `{"engine":"diffusers-image"}`, "{}", 200, "2026-12-20T00:00:02Z")
		seedS68NodeAndDep(t, svc, "n-tts2-trip", fatal500Srv.URL, "d-tts2-trip", "org/l-tts", "audio-speech", "{}", `{"engine":"tts-server"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "n-tts2-500", fatal500Srv.URL, "d-tts2-500", "org/l-tts", "audio-speech", "{}", `{"engine":"tts-server"}`, "{}", 200, "2026-12-20T00:00:02Z")
		seedS68NodeAndDep(t, svc, "n-asr2-trip", fatal500Srv.URL, "d-asr2-trip", "org/l-asr", "audio-transcriptions", "{}", `{"engine":"transformers-audio"}`, "{}", 100, "2026-12-20T00:00:01Z")
		seedS68NodeAndDep(t, svc, "n-asr2-500", fatal500Srv.URL, "d-asr2-500", "org/l-asr", "audio-transcriptions", "{}", `{"engine":"transformers-audio"}`, "{}", 200, "2026-12-20T00:00:02Z")

		for _, nid := range []string{"n-emb2-trip", "n-img2-trip", "n-tts2-trip", "n-asr2-trip"} {
			tripNode(nid)
		}

		checkJSON := func(name, path, body, wantNode string) {
			t.Helper()
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Nexus-Node-Id") != wantNode || rec.Header().Get("X-Nexus-Mode") != "live" {
				t.Fatalf("%s lastUpErr 尾兜底期望 500 + node=%q，实际 code=%d node=%q mode=%q body=%s",
					name, wantNode, rec.Code, rec.Header().Get("X-Nexus-Node-Id"), rec.Header().Get("X-Nexus-Mode"), rec.Body.String())
			}
		}

		checkJSON("向量", "/v1/embeddings", `{"model":"org/l-emb","input":"hello"}`, "n-emb2-500")
		checkJSON("图像", "/v1/images/generations", `{"model":"org/l-img","prompt":"cat"}`, "n-img2-500")
		checkJSON("语音合成", "/v1/audio/speech", `{"model":"org/l-tts","input":"hello"}`, "n-tts2-500")

		var mp bytes.Buffer
		mw := multipart.NewWriter(&mp)
		_ = mw.WriteField("model", "org/l-asr")
		fw, _ := mw.CreateFormFile("file", "clip.wav")
		_, _ = fw.Write([]byte("RIFF\x24\x00\x00\x00WAVEfmt \x10\x00\x00\x00\x01\x00\x01\x00\x80\x3e\x00\x00\x00\x7d\x00\x00\x02\x00\x10\x00data\x00\x00\x00\x00"))
		_ = mw.Close()
		reqASR := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", &mp)
		reqASR.Header.Set("Authorization", "Bearer "+apiKey)
		reqASR.Header.Set("Content-Type", mw.FormDataContentType())
		recASR := httptest.NewRecorder()
		router.ServeHTTP(recASR, reqASR)
		if recASR.Code != http.StatusInternalServerError || recASR.Header().Get("X-Nexus-Node-Id") != "n-asr2-500" || recASR.Header().Get("X-Nexus-Mode") != "live" {
			t.Fatalf("语音转写 lastUpErr 尾兜底期望 500 + node=n-asr2-500，实际 code=%d node=%q mode=%q body=%s",
				recASR.Code, recASR.Header().Get("X-Nexus-Node-Id"), recASR.Header().Get("X-Nexus-Mode"), recASR.Body.String())
		}
	})
}

func TestS68_MuseGlimmerDefaultMediumThinkingGuard(t *testing.T) {
	const museModel = "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF"
	const museVLLM = "AtomicChat/Muse-Glimmer-1.5-30B"
	const qwenModel = "Qwen/Qwen3-32B"

	t.Run("客户端未传思考参数时对Muse自动注入medium兜底且非Muse严格零干预", func(t *testing.T) {
		for _, mdl := range []string{museModel, museVLLM} {
			p := map[string]any{
				"model":    mdl,
				"messages": []any{map[string]any{"role": "user", "content": "你好"}},
			}
			ApplyTuningToChatPayload(p, &RuntimeTuning{ThinkingMode: "auto"})
			if p["reasoning_effort"] != "medium" {
				t.Fatalf("模型 %s 无思考参数时应自动注入 reasoning_effort=medium 防跌回 xhigh(512)，实际 %+v", mdl, p)
			}
		}

		// 通用非 Muse 模型严格零干预
		pQwen := map[string]any{
			"model":    qwenModel,
			"messages": []any{map[string]any{"role": "user", "content": "你好"}},
		}
		ApplyTuningToChatPayload(pQwen, &RuntimeTuning{ThinkingMode: "auto"})
		if pQwen["reasoning_effort"] != nil || pQwen["chat_template_kwargs"] != nil {
			t.Fatalf("通用非 Muse 模型在无思考参数时必须严格零干预，实际 %+v", pQwen)
		}
	})

	t.Run("客户端显式传思考参数或系统指令自写强度及部署热调生效时100%尊重不覆盖", func(t *testing.T) {
		// 1. 显式 low / high / xhigh 绝不覆写
		for _, eff := range []string{"low", "high", "xhigh"} {
			p := map[string]any{
				"model":            museModel,
				"reasoning_effort": eff,
				"messages":         []any{map[string]any{"role": "user", "content": "测试"}},
			}
			ApplyTuningToChatPayload(p, &RuntimeTuning{ThinkingMode: "auto"})
			if p["reasoning_effort"] != eff {
				t.Fatalf("客户端显式传 reasoning_effort=%s 被误覆写为 %v", eff, p["reasoning_effort"])
			}
		}

		// 2. 显式 reasoning_budget=256 不强塞 reasoning_effort=medium
		pBud := map[string]any{
			"model":            museModel,
			"reasoning_budget": 256,
			"messages":         []any{map[string]any{"role": "user", "content": "测试"}},
		}
		ApplyTuningToChatPayload(pBud, &RuntimeTuning{ThinkingMode: "auto"})
		if pBud["reasoning_effort"] != nil || pBud["reasoning_budget_tokens"] != 256 {
			t.Fatalf("客户端已传 reasoning_budget=256 时不应强注 reasoning_effort=medium：%+v", pBud)
		}

		// 3. 显式 enable_thinking=true 不强塞 reasoning_effort=medium
		pET := map[string]any{
			"model":           museModel,
			"enable_thinking": true,
			"messages":        []any{map[string]any{"role": "user", "content": "测试"}},
		}
		ApplyTuningToChatPayload(pET, &RuntimeTuning{ThinkingMode: "auto"})
		if pET["reasoning_effort"] != nil {
			t.Fatalf("客户端已传 enable_thinking=true 时不应强注 reasoning_effort=medium：%+v", pET)
		}

		// 4. 首条 system 消息自写 Reasoning strength / Reasoning effort（含字符串与多段数组）绝不注入 medium
		pSysStr := map[string]any{
			"model": museModel,
			"messages": []any{
				map[string]any{"role": "system", "content": "Reasoning strength: 128.\n认真推理"},
				map[string]any{"role": "user", "content": "hi"},
			},
		}
		ApplyTuningToChatPayload(pSysStr, &RuntimeTuning{ThinkingMode: "auto"})
		if pSysStr["reasoning_effort"] != nil {
			t.Fatalf("系统指令已自写 Reasoning strength 时不得覆盖注入 medium：%+v", pSysStr)
		}

		pSysArr := map[string]any{
			"model": museModel,
			"messages": []any{
				map[string]any{
					"role": "developer",
					"content": []any{
						map[string]any{"type": "text", "text": "Reasoning effort: high"},
					},
				},
				map[string]any{"role": "user", "content": "hi"},
			},
		}
		ApplyTuningToChatPayload(pSysArr, &RuntimeTuning{ThinkingMode: "auto"})
		if pSysArr["reasoning_effort"] != nil {
			t.Fatalf("多段 developer 指令已自写 Reasoning effort 时不得覆盖注入 medium：%+v", pSysArr)
		}

		// 5. 部署热调生效（ThinkingMode=on, ReasoningEffort=xhigh）时 100% 尊重热调
		pTune := map[string]any{
			"model":    museModel,
			"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		}
		ApplyTuningToChatPayloadWithEngine(pTune, &RuntimeTuning{
			ThinkingMode:    "on",
			ReasoningEffort: "xhigh",
		}, "llama-server")
		if pTune["reasoning_effort"] != "xhigh" {
			t.Fatalf("部署热调设定 xhigh 时必须 100%% 尊重热调，实际 %+v", pTune)
		}
	})
}

func TestS68_HighestBalanceRoutingEffectiveBalanceGuard(t *testing.T) {
	svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := context.Background()
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339)
	pastExp := now.Add(-24 * time.Hour).Format(time.RFC3339)
	futureExp := now.Add(72 * time.Hour).Format(time.RFC3339)

	// 账号 1：裸字段 cu_balance=500，但唯一批次已确认过期（有效余额为 0）
	// 账号 2：裸字段 cu_balance=80，有效未过期批次 80
	// 账号 3：裸字段 cu_balance=900，但 sync_balance_unavailable=1（余额未上报）
	_, err := svc.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, sync_balance_unavailable, created_at, updated_at) VALUES
		('acc-hb-exp', '过期虚高号', 'hb-exp@example.invalid', 'pro_plus', 'compute', 'active', 500.0, 500.0, 0, ?, ?),
		('acc-hb-ok',  '真实有效号', 'hb-ok@example.invalid',  'pro',      'compute', 'active', 80.0,  80.0,  0, ?, ?),
		('acc-hb-unv', '未上报脏号', 'hb-unv@example.invalid', 'pro_plus', 'compute', 'active', 900.0, 900.0, 1, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatal(err)
	}
	_, err = svc.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
		('b-hb-exp', 'acc-hb-exp', 500.0, 500.0, ?, ?, '已过期确认批', 1),
		('b-hb-ok',  'acc-hb-ok',  80.0,  80.0,  ?, ?, '有效确认批', 1)`,
		now.Add(-95*24*time.Hour).Format(time.RFC3339), pastExp,
		nowISO, futureExp)
	if err != nil {
		t.Fatal(err)
	}

	seedS68NodeAndDep(t, svc, "n-hb-exp", "http://127.0.0.1:18001", "d-hb-exp", "org/hb-model", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 500, "2026-12-20T00:00:01Z")
	seedS68NodeAndDep(t, svc, "n-hb-ok", "http://127.0.0.1:18002", "d-hb-ok", "org/hb-model", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 80, "2026-12-20T00:00:02Z")
	seedS68NodeAndDep(t, svc, "n-hb-unv", "http://127.0.0.1:18003", "d-hb-unv", "org/hb-model", "openai-chat", "{}", `{"engine":"vllm"}`, "{}", 900, "2026-12-20T00:00:03Z")
	_, _ = svc.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET account_id='acc-hb-exp' WHERE id='n-hb-exp'`)
	_, _ = svc.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET account_id='acc-hb-ok'  WHERE id='n-hb-ok'`)
	_, _ = svc.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET account_id='acc-hb-unv' WHERE id='n-hb-unv'`)

	strat := "highest_balance"
	cfg, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{RoutingStrategy: &strat})
	if err != nil {
		t.Fatal(err)
	}
	targets, _, err := svc.resolveModelTargetsWithAffinity(ctx, cfg, "org/hb-model", "chat", nil, "")
	if err != nil || len(targets) != 3 {
		t.Fatalf("解析 highest_balance 目标失败: len=%d err=%v", len(targets), err)
	}
	if targets[0].NodeID != "n-hb-ok" {
		t.Fatalf("highest_balance 必须按有效余额排序优先选 n-hb-ok（排除已过期确认批与未上报脏号），实际首位=%s (全部=%+v)", targets[0].NodeID, targets)
	}
}
