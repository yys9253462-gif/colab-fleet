package gateway

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P241EmbeddingsInputValidationAndCircuitSafety 验证 S53-P2-41：
// 1) /v1/embeddings 入口严格校验 input，拦截空数组、空子数组及非法类型返 400 invalid_input；
// 2) 演练模式不再为非法或空数组伪造单条向量；
// 3) 实机模式下不再将空数组透传上游导致 200 空 data 回执误判 502 并熔断健康节点；
// 4) 四种合法 OpenAI input 形态正常放行 200。
func TestS54S53P241EmbeddingsInputValidationAndCircuitSafety(t *testing.T) {
	// 1. 演练模式：非法 input 一律返 400 invalid_input，绝不伪造单条向量
	simSvc, _, simR, _, simKey := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, simSvc, "node-sim-emb", "http://example.test", "BAAI/bge-m3", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)

	invalidCases := []struct {
		name      string
		inputJSON string
		wantCode  string
	}{
		{"空值null", `null`, "missing_input"},
		{"空数组", `[]`, "invalid_input"},
		{"嵌套空数组", `[[]]`, "invalid_input"},
		{"含空子数组", `[[1,2],[]]`, "invalid_input"},
		{"布尔值", `true`, "invalid_input"},
		{"数字标量", `12345`, "invalid_input"},
		{"对象", `{"text":"hello"}`, "invalid_input"},
		{"字符串与数字混合", `["hello", 123]`, "invalid_input"},
		{"字符串与空值混合", `["hello", null]`, "invalid_input"},
		{"负数词元", `[-1, 2]`, "invalid_input"},
		{"小数词元", `[1.5, 2]`, "invalid_input"},
		{"二维含负数词元", `[[1, -2]]`, "invalid_input"},
		{"二维混合字符串", `[[1, 2], "text"]`, "invalid_input"},
		{"超安全整数词元", `[9007199254740992]`, "invalid_input"},
	}

	for _, tc := range invalidCases {
		t.Run("演练_"+tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewBufferString(`{"model":"BAAI/bge-m3","input":`+tc.inputJSON+`}`))
			req.Header.Set("Authorization", "Bearer "+simKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			simR.ServeHTTP(rec, req)
			if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantCode) {
				t.Fatalf("演练非法输入 %s 应返 400 %s，实际 %d body=%s", tc.name, tc.wantCode, rec.Code, rec.Body.String())
			}
		})
	}

	// 2. 实机模式：连发 5 次空数组 input:[]，必须由入口直接 400 拒绝、零上游请求、不触发 502 也不熔断健康节点
	var upstreamCalls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamCalls.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		if arr, ok := body["input"].([]any); ok {
			if len(arr) == 0 {
				_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
				return
			}
			// 仅字符串数组与二维词元数组视为多条批量输入；一维词元整数数组对应单条输入。
			count := 1
			if _, isNum := arr[0].(float64); !isNum {
				count = len(arr)
			}
			items := make([]map[string]any, 0, count)
			for idx := 0; idx < count; idx++ {
				items = append(items, map[string]any{
					"object":    "embedding",
					"index":     idx,
					"embedding": []float64{0.1, 0.2},
				})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"object": "list",
				"data":   items,
				"usage":  map[string]any{"prompt_tokens": count * 2, "total_tokens": count * 2},
			})
			return
		}
		_, _ = w.Write([]byte(`{"object":"list","data":[{"object":"embedding","index":0,"embedding":[0.1,0.2]}],"usage":{"prompt_tokens":2,"total_tokens":2}}`))
	}))
	defer up.Close()

	liveSvc, _, liveR, _, liveKey := openPhase2GatewayEnv(t, core.ModeLive)
	seedR29NodeAndDep(t, liveSvc, "node-live-emb", up.URL, "BAAI/bge-m3", "openai-chat", "live", "{}", core.UTCNowISO(), false)

	for i := 0; i < 5; i++ {
		req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewBufferString(`{"model":"BAAI/bge-m3","input":[]}`))
		req.Header.Set("Authorization", "Bearer "+liveKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		liveR.ServeHTTP(rec, req)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), "invalid_input") {
			t.Fatalf("第 %d 次空数组请求应由入口直拒 400 invalid_input，实际 %d body=%s", i+1, rec.Code, rec.Body.String())
		}
	}
	if upstreamCalls.Load() != 0 {
		t.Fatalf("非法空数组输入不应穿透至上游，实际穿透 %d 次", upstreamCalls.Load())
	}
	if liveSvc.IsCircuitOpen("node-live-emb") {
		t.Fatal("非法空数组输入绝不应触发健康向量节点熔断")
	}

	// 3. 四种合法 input 形态在演练与实机均正常通过 200
	validCases := []string{
		`"星穹向量测试"`,
		`""`,
		`["第一句","第二句"]`,
		`[0, 101, 202]`,
		`[[101, 202], [303]]`,
	}
	for _, inputJSON := range validCases {
		for _, env := range []struct {
			name   string
			router http.Handler
			key    string
		}{{"演练", simR, simKey}, {"实机", liveR, liveKey}} {
			req := httptest.NewRequest(http.MethodPost, "/v1/embeddings", bytes.NewBufferString(`{"model":"BAAI/bge-m3","input":`+inputJSON+`}`))
			req.Header.Set("Authorization", "Bearer "+env.key)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			env.router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("%s合法输入 %s 应返 200，实际 %d body=%s", env.name, inputJSON, rec.Code, rec.Body.String())
			}
		}
	}
}
