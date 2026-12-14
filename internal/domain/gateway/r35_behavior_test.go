package gateway

import (
	"encoding/json"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestR35MediaFieldSemantics(t *testing.T) {
	s, _, router, _, key := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, s, "demo", "http://example.test", "demo", "openai-chat", "simulation", "", "", false)
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"describe","parameters":{"type":"object","properties":{"image_url":{"type":"string"},"audio_url":{"type":"string"}}}}}],"model":"demo"}`,
		`{"model":"demo","messages":[{"role":"assistant","tool_calls":[{"function":{"arguments":{"video_url":"display"}}}]},{"role":"user","content":"ok"}]}`,
		`{"model":"demo","messages":[{"role":"user","content":[{"type":"text","text":"yes","image_url":null}]}]}`,
		`{"model":"demo","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"DATA:image/png;base64,QQ=="}}]}]}`,
	} {
		if got := r33Post(router, key, "/v1/chat/completions", body); got.Code != 200 {
			t.Errorf("正常工具声明或可选值被拒绝 %d", got.Code)
		}
	}
	for _, b := range []string{`{"messages":[{"content":[{"type":"tool_result","content":[{"image_url":"https://example.test/x"}]}]}]}`, `{"video_url":"https://example.test/x"}`} {
		if _, err := readJSONMap(httptest.NewRecorder(), httptest.NewRequest("POST", "/", strings.NewReader(b))); err == nil {
			t.Error("未限制真实媒体地址")
		}
	}
}
func TestR35NoContradictoryDenial(t *testing.T) {
	s, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	seedR29NodeAndDep(t, s, "alias", "http://example.test", "demo", "openai-chat", "simulation", "", "", false)
	for _, mc := range [][2]string{{"org/demo", "chat"}, {"demo", "image"}} {
		_, _, err := s.resolveModelTargetsWithConfig(t.Context(), GatewayConfig{}, mc[0], mc[1], []string{"org/demo"})
		if !errors.Is(err, ErrModelNotFound) {
			t.Errorf("未命中同组织同模态时不应返回授权错误 %v", err)
		}
	}
}

type r35Writer struct {
	*httptest.ResponseRecorder
	breakAt string
}

func (w *r35Writer) FlushError() error {
	if strings.Contains(w.Body.String(), w.breakAt) {
		return errors.New("模拟客户端断开")
	}
	return nil
}
func r35Forward(t *testing.T, anthropic bool, body, stop string) (*r35Writer, error) {
	t.Helper()
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()
	service := NewService(openGatewayInternalTestStore(t, "stream.db"))
	w := &r35Writer{httptest.NewRecorder(), stop}
	target := RouteTarget{EndpointURL: upstream.URL, NodeID: "nd", ModelName: "fixture"}
	req := httptest.NewRequest("POST", "/", nil)
	payload := map[string]any{"model": "fixture", "stream": true}
	var err error
	if anthropic {
		_, err = service.forwardAnthropicStream(w, req, GatewayKey{}, target, "", "fixture", payload, 3*time.Second, 3*time.Second, time.Now())
	} else {
		_, err = service.forwardChatStream(w, req, GatewayKey{}, target, "", payload, 3*time.Second, 3*time.Second, time.Now())
	}
	return w, err
}
func TestR35FlushFailureAtFinalFrame(t *testing.T) {
	for _, anthropic := range []bool{false, true} {
		stop := "[DONE]"
		if anthropic {
			stop = "message_stop"
		}
		_, err := r35Forward(t, anthropic, "data: "+`{"choices":[{"delta":{"content":"ok"}}]}`+"\n\ndata: [DONE]\n\n", stop)
		var status *UpstreamStatusError
		if !errors.As(err, &status) || status.StatusCode != 499 || status.ShouldTripCircuit {
			t.Errorf("末帧刷新失败未正确归为下游断开，messages=%t err=%v", anthropic, err)
		}
	}
}
func TestR35CompletedToolStreamsLongText(t *testing.T) {
	var b strings.Builder
	b.WriteString("data: " + `{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"f","function":{"name":"fixture","arguments":"{}"}}]}}]}` + "\n\n")
	for range 18 {
		chunk, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{"content": strings.Repeat("a", 60000)}}}})
		b.WriteString("data: " + string(chunk) + "\n\n")
	}
	b.WriteString("data: [DONE]\n\n")
	w, err := r35Forward(t, true, b.String(), "never")
	if err != nil || !strings.Contains(w.Body.String(), "message_stop") || strings.Count(w.Body.String(), "text_delta") != 18 {
		t.Errorf("完整工具之后的文本没逐段发出 %v", err)
	}
}
