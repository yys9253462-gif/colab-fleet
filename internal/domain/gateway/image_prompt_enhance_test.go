package gateway_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func TestImagePromptEnhanceTuningAndGracefulFallback(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	var lastImgPayload map[string]any
	var chatCalls int
	chatFail := false

	chatSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		chatCalls++
		if chatFail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = io.WriteString(w, `{"error":{"message":"mock chat error"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id": "enh-1",
			"choices": []any{
				map[string]any{
					"index": 0,
					"message": map[string]any{
						"role":    "assistant",
						"content": "<think>构思中</think> 雨夜江南古镇青石板倒映暖黄灯笼，木质招牌清晰书写「星穹算力」，电影级中景实拍光影。",
					},
				},
			},
		})
	}))
	defer chatSrv.Close()

	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var p map[string]any
		_ = json.Unmarshal(raw, &p)
		lastImgPayload = p
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"created": 1734567890,
			"data": []any{
				map[string]any{"b64_json": "iVBORw0KGgo=", "revised_prompt": p["prompt"]},
			},
		})
	}))
	defer imgSrv.Close()

	h.seedDeployment(t, "node-chat-enh", "G4-Blackwell-96GB", chatSrv.URL, "OpenUncensored/Qwen4-35B-A3B-Uncensored", "openai-chat", "live", "{}", 12.35, 500.0)
	h.seedDeployment(t, "node-img-flag", "G4-Blackwell-96GB", imgSrv.URL, "black-forest-labs/FLUX.2-dev", "openai-image", "live", `{"negative_prompt":"模糊,低画质","guidance_scale":4.2}`, 12.35, 500.0)
	h.seedDeployment(t, "node-img-ernie", "L4-24GB", imgSrv.URL, "baidu/ERNIE-Image", "openai-image", "live", `{}`, 4.82, 500.0)

	// 1. 开启 enhance_prompt：调用站内对话模型扩写并剥离 <think> 标签，同时热调注入 negative_prompt 与 guidance_scale
	req1 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewBufferString(`{
		"model": "black-forest-labs/FLUX.2-dev",
		"prompt": "古镇雨夜",
		"enhance_prompt": true
	}`))
	req1.Header.Set("Authorization", "Bearer "+apiKey)
	rec1 := httptest.NewRecorder()
	h.router.ServeHTTP(rec1, req1)
	if rec1.Code != http.StatusOK {
		t.Fatalf("扩写生图请求失败: status=%d body=%s", rec1.Code, rec1.Body.String())
	}
	if chatCalls != 1 {
		t.Fatalf("预期调用一次站内对话模型扩写，实际 %d 次", chatCalls)
	}
	gotPrompt, _ := lastImgPayload["prompt"].(string)
	if !strings.Contains(gotPrompt, "星穹算力") || strings.Contains(gotPrompt, "<think>") {
		t.Fatalf("送往生图引擎的提示词未正确清洗或扩写: %q", gotPrompt)
	}
	if lastImgPayload["negative_prompt"] != "模糊,低画质" || lastImgPayload["guidance_scale"] != 4.2 {
		t.Fatalf("热调 negative_prompt / guidance_scale 未注入: %+v", lastImgPayload)
	}
	var resp1 map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	meta, _ := resp1["x_nexus_prompt_enhancer"].(map[string]any)
	if meta == nil || meta["original_prompt"] != "古镇雨夜" || meta["enhancer_model"] != "OpenUncensored/Qwen4-35B-A3B-Uncensored" {
		t.Fatalf("响应缺少扩写元数据: %+v", resp1)
	}

	// 2. 自带原厂扩写器的 ERNIE-Image 未指定外部对话模型时跳过重复扩写
	req2 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewBufferString(`{
		"model": "baidu/ERNIE-Image",
		"prompt": "长安灯会",
		"enhance_prompt": true
	}`))
	req2.Header.Set("Authorization", "Bearer "+apiKey)
	rec2 := httptest.NewRecorder()
	h.router.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK || chatCalls != 1 {
		t.Fatalf("自带扩写器模型不应触发重复外部扩写: code=%d chatCalls=%d", rec2.Code, chatCalls)
	}

	// 3. 对话扩写节点异常时必须优雅回退原始提示词，绝不拖垮生图
	chatFail = true
	req3 := httptest.NewRequest(http.MethodPost, "/v1/images/generations", bytes.NewBufferString(`{
		"model": "black-forest-labs/FLUX.2-dev",
		"prompt": "孤舟蓑笠翁",
		"enhance_prompt": true
	}`))
	req3.Header.Set("Authorization", "Bearer "+apiKey)
	rec3 := httptest.NewRecorder()
	h.router.ServeHTTP(rec3, req3)
	if rec3.Code != http.StatusOK || lastImgPayload["prompt"] != "孤舟蓑笠翁" {
		t.Fatalf("扩写失败未优雅回退原文: code=%d prompt=%v", rec3.Code, lastImgPayload["prompt"])
	}

	// 4. 单元测试 ApplyTuningToImagePayload 透传 enhance_prompt 与 negative_prompt
	en := true
	pl := map[string]any{"prompt": "hi"}
	gateway.ApplyTuningToImagePayload(pl, &gateway.RuntimeTuning{NegativePrompt: "水印", EnhancePrompt: &en})
	if pl["negative_prompt"] != "水印" || pl["enhance_prompt"] != true {
		t.Fatalf("ApplyTuningToImagePayload 未正确注入新字段: %+v", pl)
	}
}
