package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func buildSynthMultiDataWAV(sampleRate uint32, channels uint16, chunks ...[]int16) []byte {
	var dataBuf bytes.Buffer
	for _, ch := range chunks {
		dataBuf.WriteString("data")
		_ = binary.Write(&dataBuf, binary.LittleEndian, uint32(len(ch)*2))
		for _, s := range ch {
			_ = binary.Write(&dataBuf, binary.LittleEndian, s)
		}
	}
	blockAlign := channels * 2
	byteRate := sampleRate * uint32(blockAlign)
	var out bytes.Buffer
	out.WriteString("RIFF")
	_ = binary.Write(&out, binary.LittleEndian, uint32(4+24+dataBuf.Len()))
	out.WriteString("WAVE")
	out.WriteString("fmt ")
	_ = binary.Write(&out, binary.LittleEndian, uint32(16))
	_ = binary.Write(&out, binary.LittleEndian, uint16(1))
	_ = binary.Write(&out, binary.LittleEndian, channels)
	_ = binary.Write(&out, binary.LittleEndian, sampleRate)
	_ = binary.Write(&out, binary.LittleEndian, byteRate)
	_ = binary.Write(&out, binary.LittleEndian, blockAlign)
	_ = binary.Write(&out, binary.LittleEndian, uint16(16))
	out.Write(dataBuf.Bytes())
	return out.Bytes()
}

func make1x1PNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 1, 1))
	img.Set(0, 0, color.RGBA{R: 12, G: 34, B: 56, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("编码 1x1 PNG 失败: %v", err)
	}
	return buf.Bytes()
}

// TestS95V90GatewayProtocolAndMediaIssuesSuite 一次性覆盖 v2.2.90 网关全部 19 条议题回归（#40/#41/#44/#46/#52/#55/#56/#57/#60/#65/#69/#70/#74/#75/#79/#81/#82/#85/#90）。
func TestS95V90GatewayProtocolAndMediaIssuesSuite(t *testing.T) {
	t.Run("Issue40_流式total_tokens推导不回退覆盖已观测更高下界", func(t *testing.T) {
		tr := newStreamUsageTracker(10)
		tr.markOutput(2)
		tr.observe(map[string]any{"prompt_tokens": float64(10), "completion_tokens": float64(12)}, 2)
		tr.markOutput(3)
		tr.observe(map[string]any{"prompt_tokens": float64(10), "total_tokens": float64(15)}, 3)
		_, comp := tr.resolve(nil, 20)
		if comp < 12 {
			t.Fatalf("Issue #40 回归失败: total_tokens 回退覆盖了已观测下界 12，实际 comp=%d", comp)
		}
	})

	t.Run("Issue41_Anthropic普通tool_calls结束非法或缺失必填参数禁止标为tool_use", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var mode atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			if mode.Load() == 1 {
				w.Header().Set("Content-Type", "text/event-stream")
				fl, _ := w.(http.Flusher)
				lines := []string{
					`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call-fake-1","type":"function","function":{"name":"lookup","arguments":"{\"city\":"}}]}}]}`,
					`data: {"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"function":{"arguments":"}"}}]}}]}`,
					`data: {"choices":[{"index":0,"delta":{},"finish_reason":"tool_calls"}]}`,
					`data: [DONE]`,
				}
				for _, l := range lines {
					_, _ = w.Write([]byte(l + "\n\n"))
					if fl != nil {
						fl.Flush()
					}
				}
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"choices":[{"index":0,"message":{"role":"assistant","content":null,"tool_calls":[{"id":"call-fake-1","type":"function","function":{"name":"lookup","arguments":"{\"city\":}"}}]},"finish_reason":"tool_calls"}]}`))
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i41", upstream.URL, "org/i41-model", "openai-chat", "live", "", "", false)

		body := `{"model":"org/i41-model","max_tokens":30,"messages":[{"role":"user","content":"Test lookup"}],"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code == http.StatusOK && strings.Contains(rec.Body.String(), `"stop_reason":"tool_use"`) {
			t.Fatalf("Issue #41 非流式不得将非法参数标记为可执行 tool_use: code=%d body=%s", rec.Code, rec.Body.String())
		}

		mode.Store(1)
		sbody := `{"model":"org/i41-model","stream":true,"max_tokens":30,"messages":[{"role":"user","content":"Test lookup"}],"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
		sreq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(sbody))
		sreq.Header.Set("x-api-key", apiKey)
		srec := httptest.NewRecorder()
		router.ServeHTTP(srec, sreq)
		if strings.Contains(srec.Body.String(), `"stop_reason":"tool_use"`) {
			t.Fatalf("Issue #41 流式不得将非法参数以 tool_use 正常收尾: %s", srec.Body.String())
		}
	})

	t.Run("Issue44_精确部署锁定路由仅命中所选实例且拒绝越权或下线回退", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		var hitA, hitB atomic.Int32
		mkSrv := func(cnt *atomic.Int32, tag string) *httptest.Server {
			return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				cnt.Add(1)
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"chat-` + tag + `","choices":[{"index":0,"message":{"role":"assistant","content":"` + tag + `"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":2}}`))
			}))
		}
		srvA := mkSrv(&hitA, "from-A")
		defer srvA.Close()
		srvB := mkSrv(&hitB, "from-B")
		defer srvB.Close()
		seedR29NodeAndDep(t, svc, "node-i44-a", srvA.URL, "org/same-model", "openai-chat", "live", "", "", false)
		seedR29NodeAndDep(t, svc, "node-i44-b", srvB.URL, "org/same-model", "openai-chat", "live", "", "", false)
		depA, depB := "dep-node-i44-a", "dep-node-i44-b"

		for i := 0; i < 4; i++ {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/same-model","messages":[{"role":"user","content":"hi"}]}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set(HeaderNexusDeploymentID, depB)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from-B") {
				t.Fatalf("锁定 depB 必须始终命中 B，第 %d 次实际 code=%d body=%s", i, rec.Code, rec.Body.String())
			}
		}
		if hitA.Load() != 0 || hitB.Load() != 4 {
			t.Fatalf("锁定 depB 期间绝不允许命中 A，实际 hitA=%d hitB=%d", hitA.Load(), hitB.Load())
		}
		// 异模型/不存在 ID 必拒且不静默切备
		missReq := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/same-model","messages":[{"role":"user","content":"hi"}]}`))
		missReq.Header.Set("Authorization", "Bearer "+apiKey)
		missReq.Header.Set(HeaderNexusDeploymentID, "dep-does-not-exist")
		missRec := httptest.NewRecorder()
		router.ServeHTTP(missRec, missReq)
		if missRec.Code != http.StatusNotFound || hitA.Load() != 0 || depA == "" {
			t.Fatalf("不存在的部署 ID 必须返回 404 且禁止回退到同名池，实际 code=%d hitA=%d", missRec.Code, hitA.Load())
		}
	})

	t.Run("Issue46_52_60_65_74_90_工具规范化与Schema内联六大契约", func(t *testing.T) {
		// #46：缺 tool_call_id 的具名回执不得错误绑定到不同函数
		ordered, _ := alignToolResponsesWithPending(
			[]map[string]any{{"role": "tool", "name": "beta", "content": "beta-ok"}},
			[]pendingToolCall{{id: "call-alpha", name: "alpha"}, {id: "call-beta", name: "beta"}},
		)
		var boundIDs []string
		for _, mm := range ordered {
			if id, _ := mm["tool_call_id"].(string); id != "" {
				boundIDs = append(boundIDs, id+":"+strings.TrimSpace(asPlainString(mm["content"])))
			}
		}
		joined := strings.Join(boundIDs, "|")
		if strings.Contains(joined, "call-alpha:beta-ok") || !strings.Contains(joined, "call-beta:beta-ok") {
			t.Fatalf("Issue #46 缺 ID 具名回执误绑定到了不同函数: %s", joined)
		}

		// #52：响应侧显式具名 tool_choice 与 parallel_tool_calls=false 生效
		respObj := map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "tool_calls",
				"message": map[string]any{
					"role": "assistant",
					"tool_calls": []any{
						map[string]any{"id": "c1", "type": "function", "function": map[string]any{"name": "other_fn", "arguments": "{}"}},
						map[string]any{"id": "c2", "type": "function", "function": map[string]any{"name": "target_fn", "arguments": `{"a":1}`}},
						map[string]any{"id": "c3", "type": "function", "function": map[string]any{"name": "target_fn", "arguments": `{"a":2}`}},
					},
				},
			}},
		}
		_, _, toolUses, _, _ := extractOpenAIAssistantPartsChecked(respObj, anthropicTranslationResult{
			allowedToolNames: map[string]struct{}{"other_fn": {}, "target_fn": {}},
			toolChoiceMode:   "named",
			forcedToolName:   "target_fn",
			disableParallel:  true,
		})
		if len(toolUses) != 1 || toolUses[0]["name"] != "target_fn" {
			t.Fatalf("Issue #52 响应侧未约束具名 tool_choice 与禁止并行: %+v", toolUses)
		}

		// #60：联合类型允许 string 时不得自动解包合法 JSON 字符串
		unionSchema := map[string]any{
			"type": "object",
			"properties": map[string]any{
				"payload": map[string]any{"anyOf": []any{map[string]any{"type": "string"}, map[string]any{"type": "object"}}},
			},
		}
		unwrapped := unwrapStringifiedSchemaFields(map[string]any{"payload": `{"k":1}`}, unionSchema)
		if _, stillStr := unwrapped["payload"].(string); !stillStr {
			t.Fatalf("Issue #60 联合类型允许 string 时误将合法 JSON 字面量字符串解包: %#v", unwrapped["payload"])
		}

		// #74：minProperties > 0 的开放对象不得误判零参工具
		openObjSchema := map[string]any{"type": "object", "minProperties": float64(1), "additionalProperties": true}
		if isZeroParamToolSchema(openObjSchema) {
			t.Fatalf("Issue #74 minProperties=1 的开放对象不得判为零参工具")
		}

		// #65 & #90：$ref 兄弟约束不浅覆写、const/enum 中的 $ref 字面元数据不被改写
		rawSchema := map[string]any{
			"$defs": map[string]any{
				"Label": map[string]any{"type": "string", "minLength": float64(1)},
			},
			"type": "object",
			"properties": map[string]any{
				"meta_const": map[string]any{"const": map[string]any{"$ref": "#/$defs/Label"}},
				"meta_enum":  map[string]any{"enum": []any{map[string]any{"$ref": "#/$defs/Label"}, "plain"}},
				"tag":        map[string]any{"$ref": "#/$defs/Label", "maxLength": float64(10)},
			},
		}
		inlined := inlineLocalSchemaRefs(rawSchema)
		props := inlined["properties"].(map[string]any)
		mc := props["meta_const"].(map[string]any)["const"].(map[string]any)
		if mc["$ref"] != "#/$defs/Label" {
			t.Fatalf("Issue #90 const 中的字面 $ref 被误内联改写: %+v", mc)
		}
		me0 := props["meta_enum"].(map[string]any)["enum"].([]any)[0].(map[string]any)
		if me0["$ref"] != "#/$defs/Label" {
			t.Fatalf("Issue #90 enum 中的字面 $ref 被误内联改写: %+v", me0)
		}
		tagProp := props["tag"].(map[string]any)
		bTag, _ := json.Marshal(tagProp)
		if !strings.Contains(string(bTag), "minLength") || !strings.Contains(string(bTag), "maxLength") {
			t.Fatalf("Issue #65 $ref 兄弟约束丢失: %s", string(bTag))
		}
	})

	t.Run("Issue55_损坏Base64与非音频字节严禁放行及Issue82裸PNG接受", func(t *testing.T) {
		validPNG := make1x1PNG(t)
		if err := validateModelResponse("/v1/images/generations", "image/png", "", validPNG); err != nil {
			t.Fatalf("Issue #82 合法裸 PNG 必须被网关接受: %v", err)
		}
		badB64 := base64.StdEncoding.EncodeToString(validPNG) + "!!!NOT_BASE64!!!"
		badJSON, _ := json.Marshal(map[string]any{"data": []any{map[string]any{"b64_json": badB64}}})
		if err := validateModelResponse("/v1/images/generations", "application/json", "", badJSON); err == nil {
			t.Fatalf("Issue #55 含损坏 Base64 尾部的图片响应必须被拒绝")
		}
		if err := validateModelResponse("/v1/audio/speech", "audio/mpeg", "mp3", []byte("not-actually-an-mp3-plain-text")); err == nil {
			t.Fatalf("Issue #55 伪装为 audio/mpeg 的纯文本字节必须被拒绝")
		}
	})

	t.Run("Issue56_低并发ASR排队时不阻塞同节点高并发TTS立即放行", func(t *testing.T) {
		sched := newAudioScheduler(4, 2, 16)
		ctx := context.Background()
		relA, _, err := sched.acquireForDeployment(ctx, "node-i56", "dep-asr-1", "asr", 0, 1)
		if err != nil {
			t.Fatalf("ASR A 应立即成功: %v", err)
		}
		defer relA()
		// ASR B 进入等待队列（占用等待项）
		bCtx, bCancel := context.WithCancel(ctx)
		defer bCancel()
		bDone := make(chan error, 1)
		go func() {
			relB, _, bErr := sched.acquireForDeployment(bCtx, "node-i56", "dep-asr-1", "asr", 0, 1)
			if bErr == nil {
				relB()
			}
			bDone <- bErr
		}()
		// 等待 B 确实入队
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			sched.mu.Lock()
			wLen := len(sched.nodes["node-i56"].waiters)
			sched.mu.Unlock()
			if wLen == 1 {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		// 高并发 TTS（限额 16，共驻上限 8，当前节点 active=1）必须立即获得槽位而无需等 A 释放
		dCtx, dCancel := context.WithTimeout(ctx, 250*time.Millisecond)
		defer dCancel()
		relD, _, dErr := sched.acquireForDeployment(dCtx, "node-i56", "dep-tts-16", "tts", 10, 16)
		if dErr != nil {
			t.Fatalf("Issue #56 回归失败: ASR B 排队时高并发 TTS D 被队头阻塞: %v", dErr)
		}
		relD()
	})

	t.Run("Issue69_多data块WAV提取与拼接保留全部采样顺序", func(t *testing.T) {
		seg1 := buildSynthMultiDataWAV(16000, 1, []int16{101, 102}, []int16{201, 202})
		seg2 := buildSynthMultiDataWAV(16000, 1, []int16{301, 302})
		p1, ok := extractLinearWAVPCM(seg1)
		if !ok || len(p1.pcm) != 8 {
			t.Fatalf("Issue #69 多 data 块提取字节数应为 8，实际 ok=%v len=%d", ok, len(p1.pcm))
		}
		merged, ok := stitchWAVSegments([][]byte{seg1, seg2})
		if !ok || !validWAV(merged) {
			t.Fatalf("Issue #69 多段拼接失败或输出非法 WAV")
		}
		pm, ok := extractLinearWAVPCM(merged)
		if !ok || len(pm.pcm) != 12 {
			t.Fatalf("Issue #69 拼接后采样字节数应为 12，实际 %d", len(pm.pcm))
		}
		var got []int16
		for i := 0; i < len(pm.pcm); i += 2 {
			got = append(got, int16(binary.LittleEndian.Uint16(pm.pcm[i:i+2])))
		}
		want := []int16{101, 102, 201, 202, 301, 302}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("Issue #69 采样顺序或内容不符: got=%v want=%v", got, want)
			}
		}
	})

	t.Run("Issue70_Anthropic413错误类型与官方request_too_large契约一致", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)
		_ = svc
		huge := `{"model":"org/m","max_tokens":16,"messages":[{"role":"user","content":"` + strings.Repeat("a", maxV1JSONBodyBytes+64) + `"}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(huge))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge || !strings.Contains(rec.Body.String(), `"type":"request_too_large"`) {
			t.Fatalf("Issue #70 Anthropic 413 必须返回 request_too_large，实际 code=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Issue75_无语音合法verbose_json转写保留完整负载", func(t *testing.T) {
		emptyVerbose := []byte(`{"task":"transcribe","language":"zh","duration":1.5,"text":"","segments":[]}`)
		if err := validateModelResponse("/v1/audio/transcriptions", "application/json", "verbose_json", emptyVerbose); err != nil {
			t.Fatalf("Issue #75 无语音合法 verbose_json 响应必须通过校验: %v", err)
		}
	})

	t.Run("Issue79_SSE单事件多data行合并后再解码", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"choices\":[{\"index\":0,\n"))
			_, _ = w.Write([]byte("data: \"delta\":{\"content\":\"多行SSE正常\"},\"finish_reason\":\"stop\"}]}\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-i79", upstream.URL, "org/i79-model", "openai-chat", "live", "", "", false)

		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/i79-model","stream":true,"max_tokens":32,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "多行SSE正常") {
			t.Fatalf("Issue #79 多 data 行 SSE 事件未正确拼接解码: code=%d body=%s", rec.Code, rec.Body.String())
		}
	})

	t.Run("Issue81_流式原生速度尾帧单阶段上报保留另一阶段", func(t *testing.T) {
		var sample nativeTimings
		sample.observeChunk("dep-1", map[string]any{
			"choices": []any{map[string]any{"index": 0, "finish_reason": "stop"}},
			"timings": map[string]any{"prompt_per_second": 420.5},
		}, true)
		sample.observeChunk("dep-1", map[string]any{
			"choices": []any{},
			"usage":   map[string]any{"prompt_tokens": 10, "completion_tokens": 20},
			"timings": map[string]any{"predicted_per_second": 63.2},
		}, true)
		if sample.promptTPS == nil || *sample.promptTPS != 420.5 || sample.generationTPS == nil || *sample.generationTPS != 63.2 {
			t.Fatalf("Issue #81 单阶段尾帧覆盖了另一已观测阶段: prompt=%v gen=%v", sample.promptTPS, sample.generationTPS)
		}
	})

	t.Run("Issue85_流式回退估算不遗漏合法提示文本字段", func(t *testing.T) {
		payload := map[string]any{
			"messages": []any{
				map[string]any{"role": "system", "content": "系统说明文本"},
				map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_text", "text": "多模态合法提示输入文本"}}},
			},
		}
		got := estimateChatPromptTokens(payload)
		if got <= 0 {
			t.Fatalf("Issue #85 流式回退估算遗漏了 input_text 提示文本: got=%d", got)
		}
	})
}

func asPlainString(v any) string {
	s, _ := v.(string)
	return s
}
