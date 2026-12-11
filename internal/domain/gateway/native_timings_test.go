package gateway_test

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func TestGatewayRecordsOnlyCompletedEngineTimings(t *testing.T) {
	const both = `"timings":{"prompt_n":20,"prompt_ms":10,"prompt_per_second":2000,"predicted_n":25,"predicted_ms":500,"predicted_per_second":50}`
	const invalid = `"timings":{"prompt_n":1,"prompt_ms":0,"prompt_per_second":300,"predicted_n":3,"predicted_ms":7,"predicted_per_second":"无效"}`
	const first = "data: " + `{"choices":[{"delta":{"content":"好"}}]}` + "\n\n"
	const stop = "data: " + `{"choices":[{"delta":{},"finish_reason":"stop"}]}` + "\n\n"
	const finalTimings = "data: " + `{"choices":[{"delta":{},"finish_reason":"stop"}],` + both + "}\n\n"
	const done = "data: [DONE]\n\n"
	type fixture struct {
		name               string
		stream             bool
		body               string
		prompt, generation float64
		status             int
	}
	cases := []fixture{
		{"完整回执", false, `{"choices":[{"message":{"content":"好"}}],` + both + `}`, 2000, 50, 200},
		{"结束分片", true, first + finalTimings + done, 2000, 50, 200},
		{"计量尾帧", true, first + stop + "data: " + `{"choices":[],"usage":{},` + both + "}\n\n" + done, 2000, 50, 200},
		{"输入全部命中缓存", false, `{"choices":[{"message":{}}],"timings":{"prompt_n":0,"prompt_ms":10,"predicted_n":5,"predicted_ms":50}}`, 0, 100, 200},
		{"无引擎计时", false, `{"choices":[{"message":{"content":"好"}}],"usage":{"prompt_tokens":30,"completion_tokens":2}}`, 0, 0, 200},
		{"无效数值", false, `{"choices":[{"message":{}}],` + invalid + `}`, 0, 0, 200},
		{"逐词元中间帧", true, "data: " + `{"choices":[{"delta":{"content":"好"}}],` + both + "}\n\n" + stop + done, 0, 0, 200},
		{"结束标记缺失", true, first + finalTimings, 0, 0, 502},
	}
	var current atomic.Pointer[fixture]
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tc := current.Load()
		if tc.stream {
			w.Header().Set("Content-Type", "text/event-stream")
		} else {
			w.Header().Set("Content-Type", "application/json")
		}
		_, _ = io.WriteString(w, tc.body)
	}))
	defer up.Close()

	// 同步用于单机测试，生产使用异步批量写入，两条路径应产出相同数据。
	for _, async := range []bool{false, true} {
		h := newGatewayHarness(t, core.ModeLive)
		h.seedDeployment(t, "timings", "GPU", up.URL, "test/native-model", "openai-chat", "live", "{}", 1, 10)
		key := createTestAPIKey(t, h)
		router := h.router
		if async {
			h.gwSvc = gateway.NewService(h.store, gateway.WithDefaultMode(core.ModeLive), gateway.WithAsyncRequestLog())
			router = chi.NewRouter()
			gateway.MountV1Routes(router, h.gwSvc)
		}
		for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
			for i := range cases {
				tc := &cases[i]
				current.Store(tc)
				body := fmt.Sprintf(`{"model":"native-model","messages":[{"role":"user","content":"测试"}],"max_tokens":8,"stream":%t}`, tc.stream)
				req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer "+key)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Fatalf("%s %s 返回 %d", path, tc.name, rec.Code)
				}
			}
		}
		h.gwSvc.FlushRequestLogs(5 * time.Second)
		rows, err := h.store.Reader().Query(`SELECT protocol, status_code, timings_deployment_id, timings_prompt_tps,
			timings_generation_tps, timings_observed_at FROM gateway_requests ORDER BY rowid`)
		if err != nil {
			t.Fatal(err)
		}
		for _, protocol := range []string{"openai-chat", "anthropic"} {
			for _, tc := range cases {
				var gotProtocol string
				var status int
				var dep, at sql.NullString
				var prefill, decode sql.NullFloat64
				if !rows.Next() {
					t.Fatalf("缺少 %s %s 的计量记录: %v", protocol, tc.name, rows.Err())
				}
				if err := rows.Scan(&gotProtocol, &status, &dep, &prefill, &decode, &at); err != nil {
					t.Fatal(err)
				}
				sampled := tc.prompt > 0 || tc.generation > 0
				if gotProtocol != protocol || status != tc.status || dep.Valid != sampled || at.Valid != sampled ||
					prefill.Valid != (tc.prompt > 0) || prefill.Float64 != tc.prompt ||
					decode.Valid != (tc.generation > 0) || decode.Float64 != tc.generation {
					t.Fatalf("%s %s 计量异常: %s %d, 部署 %v, 输入 %v, 输出 %v, 时间 %v", protocol, tc.name, gotProtocol, status, dep, prefill, decode, at)
				}
				if sampled {
					if _, err := time.Parse("2006-01-02T15:04:05.000000000Z", at.String); err != nil || dep.String != "dep-timings-openai-chat" {
						t.Fatalf("%s %s 的采样时间或部署错误: %v %v", protocol, tc.name, at, dep)
					}
				}
			}
		}
		if rows.Next() || rows.Err() != nil {
			t.Fatalf("计量行数有误: %v", rows.Err())
		}
		rows.Close()
	}
}
