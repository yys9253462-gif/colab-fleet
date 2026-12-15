package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestAnthropicDisableParallelOnResponse(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	// 上游刻意忽略 parallel_tool_calls=false。先送一条白名单外调用，随后交错送两个有效调用。
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Stream bool `json:"stream"`
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			t.Error(err)
			return
		}
		if !in.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"x","function":{"name":"ghost","arguments":"{}"}},{"id":"a","function":{"name":"read","arguments":"{\"n\":1}"}},{"id":"b","function":{"name":"read","arguments":"{\"n\":2}"}}]},"finish_reason":"tool_calls"}]}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, data := range []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"x","function":{"name":"ghost","arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"a","function":{"name":"read","arguments":"{\"n\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":2,"id":"b","function":{"name":"read","arguments":"{\"n\":2}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"1}"}}]},"finish_reason":"tool_calls"}]}`,
			"[DONE]",
		} {
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-single", upstream.URL, "org/single", "openai-chat", "live", "", "", false)
	for _, stream := range []bool{false, true} {
		for _, disable := range []bool{true, false} {
			t.Run(fmt.Sprintf("stream=%t/disable=%t", stream, disable), func(t *testing.T) {
				body := fmt.Sprintf(`{"model":"org/single","messages":[{"role":"user","content":"go"}],"tools":[{"name":"read","input_schema":{"type":"object","properties":{"n":{"type":"integer"}}}}],"tool_choice":{"type":"auto","disable_parallel_tool_use":%t},"stream":%t}`, disable, stream)
				req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
				req.Header.Set("x-api-key", apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				if rec.Code != 200 {
					t.Fatalf("请求失败 %d", rec.Code)
				}
				ids := []string{}
				var stop string
				if stream {
					got := parseAndVerifyAnthropicSSE(t, rec.Body.String())
					stop = got.stopReason
					for _, block := range got.blocks {
						if block.kind == "tool_use" {
							ids = append(ids, block.id+"="+block.jsonArgs.String())
						}
					}
				} else {
					var got struct {
						Content []struct {
							Type, ID string
							Input    json.RawMessage
						}
						Stop string `json:"stop_reason"`
					}
					if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
						t.Fatal(err)
					}
					stop = got.Stop
					for _, block := range got.Content {
						if block.Type == "tool_use" {
							ids = append(ids, block.ID+"="+string(block.Input))
						}
					}
				}
				want := `a={"n":1}`
				if !disable {
					want += `,b={"n":2}`
				}
				if strings.Join(ids, ",") != want || stop != "tool_use" {
					t.Fatalf("期望 %s，收到 %v，结束原因 %s", want, ids, stop)
				}
			})
		}
	}
}
