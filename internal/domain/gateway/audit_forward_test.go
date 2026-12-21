package gateway_test

import (
	"encoding/json"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAuditSpeechInternalFields(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	key := createTestAPIKey(t, h)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil {
			t.Error("缺少音频请求")
		}
		for _, field := range []string{"lora_id", "reference_audio_b64", "reference_text"} {
			if _, ok := body[field]; ok {
				t.Errorf("不应透传内部字段 %s", field)
			}
		}
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testWAV(1, 16000))
	}))
	defer srv.Close()
	h.seedDeployment(t, "node-vox", "G4", srv.URL, "openbmb/VoxCPM2", "openai-audio", "live", "", 12, 800)
	req := httptest.NewRequest("POST", "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"示例","lora_id":"unused","reference_audio_b64":"placeholder","reference_text":"示例"}`))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatal(rec.Code)
	}
}
func TestAuditModelIdentity(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	h.seedDeployment(t, "a", "G4", "http://127.0.0.1:1", "teamA/example", "openai-chat", "live", "", 12, 800)
	h.seedDeployment(t, "b", "G4", "http://127.0.0.1:2", "teamB/example", "openai-chat", "live", "", 12, 800)
	h.seedDeployment(t, "c", "G4", "http://127.0.0.1:3", "example", "openai-chat", "live", "", 12, 800)
	targets, _, err := h.gwSvc.ResolveModelTargets(t.Context(), "teamB/example", "chat")
	if err != nil || len(targets) != 1 || targets[0].ModelName != "teamB/example" {
		t.Fatalf("指定全名时路由候选混入其他模型：%d %v", len(targets), err)
	}
}

func TestAuditStreamFrames(t *testing.T) {
	for _, protocol := range []string{"messages", "chat/completions"} {
		t.Run(protocol, func(t *testing.T) {
			h := newGatewayHarness(t, core.ModeLive)
			key := createTestAPIKey(t, h)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if protocol == "messages" {
					_, _ = w.Write([]byte(`data: {"choices":[{"delta":{"tool_calls":[{"index":0,"id":"a","function":{"name":"weather","arguments":"{"}}]}}]}

data: {"choices":[{"delta":{"content":"稍候"}}]}

data: {"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]},"finish_reason":"tool_calls"}]}

`))
				} else {
					_, _ = w.Write([]byte(":" + strings.Repeat("a", 9<<20) + "\n\ndata: {\"choices\":[{\"delta\":{\"content\":\"oversize_accepted\"}}]}\n\n"))
				}
				_, _ = w.Write([]byte("data: [DONE]\n\n"))
			}))
			defer srv.Close()
			h.seedDeployment(t, "a", "G4", srv.URL, "org/example", "openai-chat", "live", "", 12, 800)
			req := httptest.NewRequest("POST", "/v1/"+protocol, strings.NewReader(`{"model":"org/example","stream":true,"messages":[{"role":"user","content":"示例"}]}`))
			req.Header.Set("Authorization", "Bearer "+key)
			rec := httptest.NewRecorder()
			h.router.ServeHTTP(rec, req)
			result := rec.Body.String()
			if protocol == "messages" {
				if rec.Code != 200 {
					t.Fatal(rec.Code)
				}
				if strings.Count(result, `"type":"tool_use"`) != 1 || strings.Count(result, "input_json_delta") != 2 {
					t.Fatalf("工具调用被拆分或丢失，工具块 %d，增量 %d", strings.Count(result, `"type":"tool_use"`), strings.Count(result, "input_json_delta"))
				}
			} else {
				// 首有效帧前遇超长事件行直接以真实 502 拒绝（不伪装假 200），且不得接受后续 oversize_accepted。
				if rec.Code != http.StatusBadGateway {
					t.Fatalf("首帧前超长事件行期望返回 502，实际 %d", rec.Code)
				}
				if strings.Contains(result, "oversize_accepted") || !strings.Contains(result, "error") {
					t.Error("未拒绝过长事件行")
				}
			}
		})
	}
}

func TestAuditRotatedPrefix(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	key := createTestAPIKey(t, h)
	k, e := h.gwSvc.VerifyGatewayKey(t.Context(), key, "chat")
	if e != nil {
		t.Fatal(e)
	}
	h.seedDeployment(t, "rotate", "G4", "http://127.0.0.1:2", "org/test", "openai-chat", "live", "", 12, 800)
	if _, e = h.store.SQL.Exec("UPDATE recipe_deployments SET api_key_id=?,api_key_prefix=?", k.ID, k.KeyPrefix); e != nil {
		t.Fatal(e)
	}
	res, e := h.gwSvc.RotateKey(t.Context(), k.ID)
	if e != nil {
		t.Fatal(e)
	}
	var current string
	if e = h.store.Reader().QueryRow("SELECT api_key_prefix FROM recipe_deployments WHERE api_key_id=?", k.ID).Scan(&current); e != nil || current != res.Key.KeyPrefix {
		t.Error("部署前缀没有随网关同步轮换")
	}
}
