package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS62_ToolScannerUnclosedLinearNoQuadraticAlloc 验证未闭合 <tool_call> 标签流式分片呈线性 O(N) 分配，不发生二次方内存拷贝退化。
func TestS62_ToolScannerUnclosedLinearNoQuadraticAlloc(t *testing.T) {
	allowed := map[string]struct{}{"get_weather": {}}

	measure := func(name string, fn func(delta string)) {
		t.Helper()
		runtime.GC()
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		fn("<tool_call>")
		// 200 KiB，每片 32 字节（6400 次追加）：现状二次方拷贝 ~640 MiB，修复后应 < 16 MiB
		chunk := strings.Repeat("abcd1234", 4)
		for i := 0; i < 6400; i++ {
			fn(chunk)
		}
		elapsed := time.Since(start)
		runtime.ReadMemStats(&after)
		allocMB := float64(after.TotalAlloc-before.TotalAlloc) / (1024 * 1024)
		if allocMB > 32 || elapsed > 500*time.Millisecond {
			t.Fatalf("%s 未闭合标签存在二次方退化: alloc=%.2f MiB elapsed=%v", name, allocMB, elapsed)
		}
	}

	var sc1 streamToolCallTagScanner
	measure("feed", func(delta string) {
		_, _, _ = sc1.feed(delta, allowed, nil)
	})

	var sc2 streamToolCallTagScanner
	measure("feedCaptureFirstCall", func(delta string) {
		_, _, _ = sc2.feedCaptureFirstCall(delta, allowed, nil)
	})
}

// TestS62_ToolScannerNestedRepeatedTagsNoReDoS 验证闭合 <tool_call> 嵌套海量重复标签在非流式与流式均呈线性耗时，且不破坏合法嵌套。
func TestS62_ToolScannerNestedRepeatedTagsNoReDoS(t *testing.T) {
	allowed := map[string]struct{}{"get_weather": {}}

	// 1. 非流式纯重复嵌套 8000 个（约 86 KiB）：现状 ~2s+，线性快筛应 < 100ms
	dosPlain := strings.Repeat("<tool_call>", 8000) + "x</tool_call>"
	t0 := time.Now()
	_, calls := extractToolCallTagsFromText(dosPlain, allowed, nil)
	if len(calls) != 0 {
		t.Fatalf("无效嵌套标签不应提取出调用，实际 %+v", calls)
	}
	if d := time.Since(t0); d > 150*time.Millisecond {
		t.Fatalf("非流式纯重复嵌套 <tool_call> 耗时过长（存在 CPU DoS）: %v", d)
	}

	// 2. 非流式嵌套携带未授权 <function=...>（绕过简单 Contains("<function=") 缓存）
	dosXML := strings.Repeat("<tool_call>", 6000) + "<function=unallowed><parameter=a>1</parameter></function></tool_call>"
	t1 := time.Now()
	_, calls = extractToolCallTagsFromText(dosXML, allowed, nil)
	if len(calls) != 0 {
		t.Fatalf("未授权嵌套 XML 不应提取出调用，实际 %+v", calls)
	}
	if d := time.Since(t1); d > 150*time.Millisecond {
		t.Fatalf("非流式嵌套未授权 XML 耗时过长（存在 CPU DoS）: %v", d)
	}

	// 3. 非流式嵌套残缺 JSON 起始 `{"` 变体
	dosBrokenJSON := strings.Repeat(`<tool_call>{"`, 4000) + "</tool_call>"
	t2 := time.Now()
	_, calls = extractToolCallTagsFromText(dosBrokenJSON, allowed, nil)
	if len(calls) != 0 {
		t.Fatalf("残缺 JSON 嵌套不应提取出调用，实际 %+v", calls)
	}
	if d := time.Since(t2); d > 150*time.Millisecond {
		t.Fatalf("非流式嵌套残缺 JSON 耗时过长（存在 CPU DoS）: %v", d)
	}

	// 4. 流式 256 KiB 限额内闭合嵌套标签
	dosStream := strings.Repeat("<tool_call>", 10000) + "x</tool_call>"
	var scFeed streamToolCallTagScanner
	t3 := time.Now()
	_, fCalls, _ := scFeed.feed(dosStream, allowed, nil)
	if len(fCalls) != 0 {
		t.Fatalf("流式 feed 不应提取无效调用")
	}
	if d := time.Since(t3); d > 150*time.Millisecond {
		t.Fatalf("流式 feed 嵌套重复标签耗时过长: %v", d)
	}

	var scCap streamToolCallTagScanner
	t4 := time.Now()
	_, _, matched := scCap.feedCaptureFirstCall(dosStream, allowed, nil)
	if matched {
		t.Fatalf("流式 feedCaptureFirstCall 不应匹配无效调用")
	}
	if d := time.Since(t4); d > 150*time.Millisecond {
		t.Fatalf("流式 feedCaptureFirstCall 嵌套重复标签耗时过长: %v", d)
	}

	// 5. 阳性对照：前置字面 <tool_call> + 合法 JSON / XML 调用，以及 JSON 参数值内嵌 <tool_call> 均必须准确提取
	rem1, ok1 := extractToolCallTagsFromText(`说明 <tool_call> 示例 <tool_call>{"name":"get_weather","arguments":{"city":"成都"}}</tool_call>`, allowed, nil)
	if len(ok1) != 1 || ok1[0].name != "get_weather" || !strings.Contains(rem1, "说明 <tool_call> 示例") {
		t.Fatalf("前置字面 + 合法 JSON 提取异常: rem=%q calls=%+v", rem1, ok1)
	}
	_, ok2 := extractToolCallTagsFromText(`<tool_call>{"name":"get_weather","arguments":{"city":"<tool_call>成都"}}</tool_call>`, allowed, nil)
	if len(ok2) != 1 || !strings.Contains(ok2[0].args, "<tool_call>成都") {
		t.Fatalf("参数值内嵌 <tool_call> 被破坏: %+v", ok2)
	}
	rem3, ok3 := extractToolCallTagsFromText(`前置 <tool_call> <tool_call><function=get_weather><parameter=city>北京</parameter></function></tool_call>`, allowed, nil)
	if len(ok3) != 1 || ok3[0].name != "get_weather" || !strings.Contains(rem3, "前置") {
		t.Fatalf("前置字面 + Qwen XML 提取异常: rem=%q calls=%+v", rem3, ok3)
	}
}

// TestS62_OpenAIStreamThinkingFallbackExtraction 验证 OpenAI 流式补齐思考流 <tool_call> 兜底提取，且正文非空时不误触发。
func TestS62_OpenAIStreamThinkingFallbackExtraction(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:               true,
		allowFallbackTextParse: true,
		allowedNames:           map[string]struct{}{"get_weather": {}},
		toolSchemas: map[string]map[string]any{
			"get_weather": {"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
		},
	}

	run := func(chunks []map[string]any) (finish string, toolNames []string, toolArgs []string, reasoningOut string, contentOut string) {
		norm := newOpenAIStreamToolNormalizer(policy)
		var emitted []map[string]any
		for _, ch := range chunks {
			pre, _, sup := norm.processChunk(ch)
			emitted = append(emitted, pre...)
			if !sup {
				emitted = append(emitted, ch)
			}
		}
		emitted = append(emitted, norm.flushBeforeDone()...)
		for _, ev := range emitted {
			choices, _ := ev["choices"].([]any)
			for _, ci := range choices {
				c, _ := ci.(map[string]any)
				if fr, _ := c["finish_reason"].(string); fr != "" {
					finish = fr
				}
				d, _ := c["delta"].(map[string]any)
				if d == nil {
					continue
				}
				if r, _ := d["reasoning_content"].(string); r != "" {
					reasoningOut += r
				} else if r, _ := d["reasoning"].(string); r != "" {
					reasoningOut += r
				}
				if s, _ := d["content"].(string); s != "" {
					contentOut += s
				}
				if tcs, ok := d["tool_calls"].([]any); ok {
					for _, tci := range tcs {
						tcm, _ := tci.(map[string]any)
						fn, _ := tcm["function"].(map[string]any)
						if n := asString(fn["name"]); n != "" {
							toolNames = append(toolNames, n)
						}
						if a := asString(fn["arguments"]); a != "" {
							toolArgs = append(toolArgs, a)
						}
					}
				}
			}
		}
		return
	}

	t.Run("reasoning_content跨帧标签与空正文提取成功", func(t *testing.T) {
		fr, names, args, rOut, _ := run([]map[string]any{
			{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"reasoning_content": "先查天气。<tool_"}}}},
			{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"reasoning_content": `call>{"name":"get_weather","arguments":{"city":"成都"}}</tool_call>`}}}},
			{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "  \n"}}}},
			{"id": "c1", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
		})
		if fr != "tool_calls" || len(names) != 1 || names[0] != "get_weather" || !strings.Contains(strings.Join(args, ""), "成都") {
			t.Fatalf("OpenAI 流式思考兜底未提取工具: fr=%q names=%v args=%v rOut=%q", fr, names, args, rOut)
		}
		if strings.Contains(rOut, "<tool_call>") {
			t.Fatalf("已提取的 <tool_call> 不应残留在思考文本中: %q", rOut)
		}
	})

	t.Run("思考出现草稿标签后又输出非空正文时必须作废不误触发", func(t *testing.T) {
		fr, names, _, rOut, cOut := run([]map[string]any{
			{"id": "c2", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"reasoning": `草稿 <tool_call>{"name":"get_weather","arguments":{"city":"上海"}}</tool_call>`}}}},
			{"id": "c2", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": "直接文字回答即可"}}}},
			{"id": "c2", "choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "stop"}}},
		})
		if fr != "stop" || len(names) != 0 {
			t.Fatalf("出现非空正文后不应误触发思考草稿工具: fr=%q names=%v", fr, names)
		}
		if !strings.Contains(rOut, "<tool_call>") || cOut != "直接文字回答即可" {
			t.Fatalf("作废后应完整还原思考原文与正文: rOut=%q cOut=%q", rOut, cOut)
		}
	})
}

// TestS62_AnthropicThinkingHeldOverflowDisablesFallback 验证 Anthropic 思考暂存超 256 KiB 释放后禁用后续兜底捕获。
func TestS62_AnthropicThinkingHeldOverflowDisablesFallback(t *testing.T) {
	toolsJSON := `[{"name":"get_weather","input_schema":{"type":"object","properties":{"city":{"type":"string"}}}}]`
	bigPad := strings.Repeat("a", maxStreamToolTagBufferBytes+64)
	pBig, _ := json.Marshal(bigPad)
	got := runAnthropicStreamFixture(t, toolsJSON, []string{
		`{"choices":[{"delta":{"reasoning_content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"A\"}}</tool_call>"}}]}`,
		fmt.Sprintf(`{"choices":[{"delta":{"reasoning_content":%s}}]}`, string(pBig)),
		`{"choices":[{"delta":{"reasoning_content":"<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"B\"}}</tool_call>"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
	})
	for _, blk := range got.blocks {
		if blk.kind == "tool_use" {
			t.Fatalf("thinkingHeldRaw 超 256 KiB 释放后不应再次捕获后续 <tool_call> 为 tool_use: stop=%q blocks=%+v", got.stopReason, got.blocks)
		}
	}
}

// TestS62_ZeroParamFreeObjectSchemaAndDSMLConsistency 验证自由对象不被误判零参、DSML 阈值前后口径一致、Anthropic 零参清洗对齐。
func TestS62_ZeroParamFreeObjectSchemaAndDSMLConsistency(t *testing.T) {
	// 1. 省略 properties 的自由对象 {"type":"object"} 不应判为零参工具
	freeObjSchema := map[string]any{"type": "object"}
	if isZeroParamToolSchema(freeObjSchema) {
		t.Fatal(`{"type":"object"} 省略 properties 属于自由对象，不应判为零参工具`)
	}
	// 显式 additionalProperties:false 的 {"type":"object","additionalProperties":false} 仍属于零参工具
	if !isZeroParamToolSchema(map[string]any{"type": "object", "additionalProperties": false}) {
		t.Fatal(`{"type":"object","additionalProperties":false} 应判为零参工具`)
	}
	// OpenAI 与 Anthropic 请求归一化后均不应把自由对象收入 zeroParamTools
	oaiReq := map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "run_cmd", "parameters": map[string]any{"type": "object"}}},
		},
	}
	_, policy, _, errMsg := prepareChatRequestPayload(oaiReq)
	if errMsg != "" {
		t.Fatalf("prepareChatRequestPayload 失败: %s", errMsg)
	}
	if policy.isZeroParamTool("run_cmd") {
		t.Fatal("OpenAI 路径将省略 properties 的自由对象误标为 zeroParamTools")
	}
	anthRes, err := translateAnthropicRequest(map[string]any{
		"model":    "m",
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
		"tools": []any{
			map[string]any{"name": "run_cmd", "input_schema": map[string]any{"type": "object"}},
		},
	}, false, false)
	if err != nil {
		t.Fatalf("translateAnthropicRequest 失败: %v", err)
	}
	if _, isZero := anthRes.zeroParamTools["run_cmd"]; isZero {
		t.Fatal("Anthropic 路径将省略 properties 的自由对象误标为 zeroParamTools")
	}

	// 2. DSML 判定口径在 4KiB 阈值前后统一：普通字面 "|DSML|" 不得触发 containsDSMLAcrossBoundary
	plainDoc := `{"doc":"DeepSeek 格式示例 |DSML| 表格"}`
	if containsDSMLInternalTag(plainDoc) {
		t.Fatal("普通字面 |DSML| 不应命中 containsDSMLInternalTag")
	}
	if containsDSMLAcrossBoundary(plainDoc, "") || containsDSMLAcrossBoundary("", plainDoc) {
		t.Fatal("普通字面 |DSML| 命中 containsDSMLAcrossBoundary，导致 4KiB/16KiB 阈值前后行为矛盾")
	}

	// 3. Anthropic 零参清洗补齐：全空字符串、全 null 与含 <tool_call> 的字符串值
	zeroSchema := map[string]any{"type": "object", "properties": map[string]any{}}
	if got := sanitizeZeroParamToolInput("ping", map[string]any{"arg": ""}, zeroSchema); len(got) != 0 {
		t.Fatalf("Anthropic 零参全空字段未清洗为 {}: %+v", got)
	}
	if got := sanitizeZeroParamToolInput("ping", map[string]any{"unused": nil}, zeroSchema); len(got) != 0 {
		t.Fatalf("Anthropic 零参全 null 字段未清洗为 {}: %+v", got)
	}
	if got := sanitizeZeroParamToolInput("ping", map[string]any{"raw": "<tool_call>x"}, zeroSchema); len(got) != 0 {
		t.Fatalf("Anthropic 零参含 <tool_call> 值未清洗为 {}: %+v", got)
	}
}

// TestS62_AnthropicSchemaCombinatorsAndQwenXMLIndent 验证 Anthropic 组合 Schema 保留与 Qwen XML 字符串缩进保留。
func TestS62_AnthropicSchemaCombinatorsAndQwenXMLIndent(t *testing.T) {
	// 1. 顶层含 oneOf 不强塞 type:object 与 properties:{}
	norm := normalizeAnthropicToolParametersSchema(map[string]any{
		"oneOf": []any{
			map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}},
			map[string]any{"type": "object", "properties": map[string]any{"b": map[string]any{"type": "integer"}}},
		},
	})
	if _, hasType := norm["type"]; hasType {
		t.Fatalf("顶层含 oneOf 时不应强塞 type: %+v", norm)
	}
	if _, hasProps := norm["properties"]; hasProps {
		t.Fatalf("顶层含 oneOf 时不应强塞空 properties: %+v", norm)
	}

	// 2. Qwen XML string 参数保留前导缩进空格
	allowed := map[string]struct{}{"write_file": {}}
	schemas := map[string]map[string]any{
		"write_file": {
			"type": "object",
			"properties": map[string]any{
				"content": map[string]any{"type": "string"},
				"lines":   map[string]any{"type": "integer"},
			},
		},
	}
	call, ok := parseQwenXMLToolCallMatch("write_file", "<parameter=content>\n    def f():\n        return 1\n</parameter><parameter=lines> 42 </parameter>", allowed, schemas)
	if !ok {
		t.Fatal("Qwen XML 解析失败")
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(call.args), &parsed); err != nil {
		t.Fatalf("参数 JSON 非法: %v raw=%s", err, call.args)
	}
	wantCode := "    def f():\n        return 1"
	if got, _ := parsed["content"].(string); got != wantCode {
		t.Fatalf("Qwen XML 字符串参数缩进被破坏: got=%q want=%q", got, wantCode)
	}
	if got, _ := parsed["lines"].(float64); got != 42 {
		t.Fatalf("Qwen XML 非字符串参数未正确解整数: got=%v", parsed["lines"])
	}
}

// TestS62_AllowRPMRingBufferZeroAllocAndShardedContention 验证 allowRPM O(1) 环形缓冲稳态零堆分配、32 分片防跨密钥阻塞与旧字段兼容。
func TestS62_AllowRPMRingBufferZeroAllocAndShardedContention(t *testing.T) {
	store := openGatewayInternalTestStore(t, "s62_rpm_ring.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))

	const limit = 5000
	keyID := "gwk-s62-ring-hot"
	for i := 0; i < limit; i++ {
		if ok, _ := svc.allowRPM(keyID, limit); !ok {
			t.Fatalf("填充第 %d 次不应限流", i)
		}
	}
	// 1. 环形缓冲稳态滑出：把环首 200 条拨早至 2 分钟前，随后连续 200 次 cut=1 滑出并推入，严格验证 0 B 堆分配。
	sh := &svc.rpmShards[rpmShardIndex(keyID)]
	expiredNano := time.Now().Add(-2 * time.Minute).UnixNano()
	sh.mu.Lock()
	ring := sh.windows[keyID]
	if ring == nil || ring.count != limit {
		sh.mu.Unlock()
		t.Fatalf("环形缓冲状态异常: %+v", ring)
	}
	for i := 0; i < 200; i++ {
		idx := ring.head + i
		if idx >= len(ring.buf) {
			idx -= len(ring.buf)
		}
		ring.buf[idx] = expiredNano
	}
	sh.mu.Unlock()

	runtime.GC()
	var mBefore, mAfter runtime.MemStats
	runtime.ReadMemStats(&mBefore)
	for i := 0; i < 200; i++ {
		ok, _ := svc.allowRPM(keyID, limit)
		if !ok {
			t.Fatalf("第 %d 次过期滑出应放行", i)
		}
	}
	runtime.ReadMemStats(&mAfter)
	allocDelta := mAfter.TotalAlloc - mBefore.TotalAlloc
	if allocDelta > 1024 {
		t.Fatalf("allowRPM 环形缓冲稳态 200 次 cut=1 不应再整段拷贝堆分配: allocDelta=%d B", allocDelta)
	}

	// 2. 分片锁隔离：人工锁住 keyA 所在分片，寻找另一分片的 keyB，验证 keyB 立即放行不受阻塞。
	keyA := "gwk-shard-a"
	shardA := rpmShardIndex(keyA)
	keyB := ""
	for i := 0; i < 128; i++ {
		cand := fmt.Sprintf("gwk-shard-b-%d", i)
		if rpmShardIndex(cand) != shardA {
			keyB = cand
			break
		}
	}
	if keyB == "" {
		t.Fatal("未找到落入不同分片的密钥")
	}
	svc.rpmShards[shardA].mu.Lock()
	done := make(chan bool, 1)
	go func() {
		ok, _ := svc.allowRPM(keyB, 100)
		done <- ok
	}()
	select {
	case ok := <-done:
		svc.rpmShards[shardA].mu.Unlock()
		if !ok {
			t.Fatal("不同分片密钥应放行")
		}
	case <-time.After(200 * time.Millisecond):
		svc.rpmShards[shardA].mu.Unlock()
		t.Fatal("分片 A 持锁阻塞了分片 B 的 allowRPM")
	}

	// 3. 兼容旧白盒测试直接写 svc.rpmWindows 的迁移路径。
	legacyKey := "gwk-s62-legacy-inject"
	svc.rpmMu.Lock()
	svc.rpmWindows[legacyKey] = []time.Time{time.Now().Add(-2 * time.Minute), time.Now().Add(-5 * time.Second)}
	svc.rpmMu.Unlock()
	if ok, _ := svc.allowRPM(legacyKey, 2); !ok {
		t.Fatal("兼容迁移旧 rpmWindows 首条过期后应放行")
	}
}

// TestS62_CircuitBreakerHalfOpenLateSuccessAndResetRace 验证晚到成功不抹熔断、半开态单探针防惊群、首探针失败立即重开、Reset 不被旧失败撤销。
func TestS62_CircuitBreakerHalfOpenLateSuccessAndResetRace(t *testing.T) {
	ctx := t.Context()

	t.Run("晚到慢请求成功不得抹除已打开的熔断器", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		threshold, cooldown, retries := 1, 30, 0
		if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
			CircuitBreakerThreshold:       &threshold,
			CircuitBreakerCooldownSeconds: &cooldown,
			MaxRetries:                    &retries,
		}); err != nil {
			t.Fatal(err)
		}

		slowEntered := make(chan struct{})
		releaseSlow := make(chan struct{})
		var modeFlag atomic.Int32 // 0=slow ok, 1=502
		var hits atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			msgs, _ := body["messages"].([]any)
			txt := ""
			if len(msgs) > 0 {
				txt, _ = msgs[0].(map[string]any)["content"].(string)
			}
			if txt == "slow" {
				close(slowEntered)
				<-releaseSlow
				w.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"slow-ok"}}]}`)
				return
			}
			if modeFlag.Load() == 1 {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, `{"error":"bad gateway"}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`)
		}))
		defer up.Close()

		seedS54RecipeDeployment(t, svc, "node-s62-late", up.URL, "rcp-late", "chat", 0, `{"engine":"vllm"}`, "org/s62-late", "openai-chat", "{}")

		post := func(msg string) *httptest.ResponseRecorder {
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"org/s62-late","messages":[{"role":"user","content":%q}]}`, msg)))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			return rec
		}

		var wg sync.WaitGroup
		var slowRec *httptest.ResponseRecorder
		wg.Add(1)
		go func() {
			defer wg.Done()
			slowRec = post("slow")
		}()
		<-slowEntered

		// 短请求撞 502 触发熔断
		modeFlag.Store(1)
		failRec := post("fast-fail")
		if failRec.Code != http.StatusBadGateway || !svc.IsCircuitOpen("node-s62-late") {
			t.Fatalf("短请求失败应打开熔断: code=%d open=%v", failRec.Code, svc.IsCircuitOpen("node-s62-late"))
		}

		// 释放慢请求并成功完成
		close(releaseSlow)
		wg.Wait()
		if slowRec.Code != http.StatusOK {
			t.Fatalf("慢请求本身应成功 200，实际 %d", slowRec.Code)
		}
		if !svc.IsCircuitOpen("node-s62-late") {
			t.Fatal("晚到的旧慢请求成功抹除了已打开的熔断冷却期！")
		}
	})

	t.Run("冷却到期半开态仅放行单探针且探针失败立即重开熔断", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		threshold, cooldown, retries := 3, 30, 0
		if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
			CircuitBreakerThreshold:       &threshold,
			CircuitBreakerCooldownSeconds: &cooldown,
			MaxRetries:                    &retries,
		}); err != nil {
			t.Fatal(err)
		}

		probeStarted := make(chan struct{}, 20)
		releaseProbe := make(chan struct{})
		var upstreamHits atomic.Int32
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamHits.Add(1)
			select {
			case probeStarted <- struct{}{}:
			default:
			}
			<-releaseProbe
			w.WriteHeader(http.StatusBadGateway)
			_, _ = io.WriteString(w, `{"error":"still broken"}`)
		}))
		defer up.Close()

		seedS54RecipeDeployment(t, svc, "node-s62-ho", up.URL, "rcp-ho", "chat", 0, `{"engine":"vllm"}`, "org/s62-ho", "openai-chat", "{}")

		// 手动打满 3 次失败进入熔断，然后模拟冷却刚好到期
		for i := 0; i < 3; i++ {
			svc.RecordNodeFailure(ctx, "node-s62-ho", "init-fail")
		}
		if !svc.IsCircuitOpen("node-s62-ho") {
			t.Fatal("应已进入熔断")
		}
		svc.circuitMu.Lock()
		svc.circuits["node-s62-ho"].openUntil = time.Now().Add(-10 * time.Millisecond)
		svc.circuitMu.Unlock()

		// 12 并发请求在冷却到期瞬间同时涌入
		const workers = 12
		startCh := make(chan struct{})
		var wg sync.WaitGroup
		codes := make([]int, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-startCh
				req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/s62-ho","messages":[{"role":"user","content":"probe"}]}`))
				req.Header.Set("Authorization", "Bearer "+apiKey)
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, req)
				codes[idx] = rec.Code
			}(i)
		}
		close(startCh)
		select {
		case <-probeStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("未观察到半开探针到达上游")
		}
		time.Sleep(60 * time.Millisecond)
		if got := upstreamHits.Load(); got != 1 {
			close(releaseProbe)
			wg.Wait()
			t.Fatalf("冷却到期半开态惊群！期望仅放行 1 个探针，实际 %d 个同时击中上游", got)
		}
		close(releaseProbe)
		wg.Wait()

		// 首探针失败后必须立即重新打开熔断，无需再失败 2 次
		if !svc.IsCircuitOpen("node-s62-ho") {
			t.Fatalf("半开首探针失败后必须立即重开熔断，实际仍为未打开（codes=%v）", codes)
		}
	})

	t.Run("ResetCircuitBreakers不得被飞行中旧失败撤销", func(t *testing.T) {
		store := openGatewayInternalTestStore(t, "s62_cb_reset_race.db")
		svc := NewService(store, WithDefaultMode(core.ModeLive))
		threshold, cooldown := 1, 60
		if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{
			CircuitBreakerThreshold:       &threshold,
			CircuitBreakerCooldownSeconds: &cooldown,
		}); err != nil {
			t.Fatal(err)
		}

		// 模拟请求在复位之前已开始（持有复位前快照），复位之后才上报失败
		for round := 0; round < 30; round++ {
			svc.InvalidateConfigCache()
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				svc.RecordNodeFailure(ctx, "node-s62-reset", "inflight-fail")
			}()
			// 稍等让 RecordNodeFailure 进入 GetConfig 查库，再手动复位
			time.Sleep(50 * time.Microsecond)
			svc.ResetCircuitBreakers("node-s62-reset")
			wg.Wait()
			// 若 Reset 发生在 RecordNodeFailure 之后，复位后应为关闭；如果先 Reset 后进入 RecordNodeFailure 则另当别论，
			// 因此核心校验放在确定性串行代际测试中（待修复后提供 token 验证）。
		}
		// 确定性验证：请求发起后发生 Reset，随后请求失败不得重新熔断（端到端 HTTP）
		svc2, _, router2, _, apiKey2 := openPhase2GatewayEnv(t, core.ModeLive)
		if _, err := svc2.UpdateConfig(ctx, GatewayConfigPatchInput{
			CircuitBreakerThreshold:       &threshold,
			CircuitBreakerCooldownSeconds: &cooldown,
		}); err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{})
		release := make(chan struct{})
		up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-release
			w.WriteHeader(http.StatusBadGateway)
		}))
		defer up2.Close()
		seedS54RecipeDeployment(t, svc2, "node-s62-reset-http", up2.URL, "rcp-rh", "chat", 0, `{"engine":"vllm"}`, "org/s62-rh", "openai-chat", "{}")

		var wg2 sync.WaitGroup
		wg2.Add(1)
		go func() {
			defer wg2.Done()
			req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/s62-rh","messages":[{"role":"user","content":"go"}]}`))
			req.Header.Set("Authorization", "Bearer "+apiKey2)
			rec := httptest.NewRecorder()
			router2.ServeHTTP(rec, req)
		}()
		<-entered
		svc2.ResetCircuitBreakers("node-s62-reset-http")
		close(release)
		wg2.Wait()
		if svc2.IsCircuitOpen("node-s62-reset-http") {
			t.Fatal("管理员手动 ResetCircuitBreakers 后，复位前发出的飞行中旧失败仍把节点重新熔断了！")
		}
	})
}

// TestS62_CacheAwareAffinityAndOverflowFixes 验证 Anthropic 顶层 system、独立预算、user 降级、Top-2 溢出与 truncateUTF8Bytes 契约。
func TestS62_CacheAwareAffinityAndOverflowFixes(t *testing.T) {
	// 1. Anthropic 顶层 system（字符串与数组块）纳入亲和键
	anthKeys := map[string]struct{}{}
	for i := 0; i < 5; i++ {
		p := map[string]any{
			"system":   fmt.Sprintf("你是专属助手编号-%d，规则完全不同", i),
			"messages": []any{map[string]any{"role": "user", "content": "继续"}},
		}
		k := extractChatAffinityKey(nil, p)
		if k == "" {
			t.Fatal("Anthropic 亲和键不应为空")
		}
		anthKeys[k] = struct{}{}
	}
	if len(anthKeys) != 5 {
		t.Fatalf("Anthropic 不同顶层 system 撞键：期望 5 个独立键，实际 %d", len(anthKeys))
	}
	// 数组形态顶层 system 同样区分
	kArr1 := extractChatAffinityKey(nil, map[string]any{
		"system":   []any{map[string]any{"type": "text", "text": "系统模板甲"}},
		"messages": []any{map[string]any{"role": "user", "content": "继续"}},
	})
	kArr2 := extractChatAffinityKey(nil, map[string]any{
		"system":   []any{map[string]any{"type": "text", "text": "系统模板乙"}},
		"messages": []any{map[string]any{"role": "user", "content": "继续"}},
	})
	if kArr1 == kArr2 {
		t.Fatal("Anthropic 数组形态顶层 system 不同内容算出相同亲和键")
	}

	// 2. >4KB 共享 system + 不同首轮 user 不撞键
	longSys := strings.Repeat("系统规则模板-", 900) // ~14 KB
	userKeys := map[string]struct{}{}
	for i := 0; i < 10; i++ {
		p := map[string]any{
			"messages": []any{
				map[string]any{"role": "system", "content": longSys},
				map[string]any{"role": "user", "content": fmt.Sprintf("帮我分析独立项目 #%d 的代码", i)},
			},
		}
		userKeys[extractChatAffinityKey(nil, p)] = struct{}{}
	}
	if len(userKeys) != 10 {
		t.Fatalf("超过 4KB 共享 system 丢弃首轮 user 导致撞键：期望 10，实际 %d", len(userKeys))
	}

	// 3. 安全分隔符：system 含 "\nuser:hi" 不应与独立 user 消息撞键
	kInject1 := extractChatAffinityKey(nil, map[string]any{
		"messages": []any{map[string]any{"role": "system", "content": "A\nuser:B"}},
	})
	kInject2 := extractChatAffinityKey(nil, map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "A"},
			map[string]any{"role": "user", "content": "B"},
		},
	})
	if kInject1 == kInject2 {
		t.Fatal("缺少安全分隔符导致 system 换行伪造 user 撞键")
	}

	// 4. user 字段降级至消息前缀指纹之后（同 user 不同对话不撞键；无消息文本时 user 兜底）
	kSameUser1 := extractChatAffinityKey(nil, map[string]any{
		"user":     "fixed-user-01",
		"messages": []any{map[string]any{"role": "user", "content": "话题一：写 Go 测试"}},
	})
	kSameUser2 := extractChatAffinityKey(nil, map[string]any{
		"user":     "fixed-user-01",
		"messages": []any{map[string]any{"role": "user", "content": "话题二：分析数据库索引"}},
	})
	if kSameUser1 == kSameUser2 {
		t.Fatal("user 字段优先级仍高于消息前缀指纹，同用户多会话撞键")
	}
	kFallbackUser := extractChatAffinityKey(nil, map[string]any{
		"user":     "fixed-user-01",
		"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url"}}}},
	})
	if kFallbackUser == "" {
		t.Fatal("无法提取消息文本时应由 user 字段兜底返回非空亲和键")
	}

	// 5. 溢出选卡收敛到 Rendezvous Top-2（不轮询散射全池）
	store := openGatewayInternalTestStore(t, "s62_top2.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))
	targets := make([]RouteTarget, 8)
	for i := range targets {
		targets[i] = RouteTarget{NodeID: fmt.Sprintf("node-%d", i), ModelName: "org/m"}
	}
	affKey := extractChatAffinityKey(nil, map[string]any{"prompt_cache_key": "hot-session-s62"})
	top1 := svc.orderTargetsWithAffinity(targets, "cache_aware", affKey)[0].NodeID
	r1 := svc.beginNodeInFlight(top1)
	r2 := svc.beginNodeInFlight(top1)
	defer r1()
	defer r2()

	overflowNodes := map[string]struct{}{}
	for range 8 {
		chosen := svc.orderTargetsWithAffinity(targets, "cache_aware", affKey)[0].NodeID
		if chosen == top1 {
			t.Fatalf("亲和卡已满 2 仍未溢出")
		}
		overflowNodes[chosen] = struct{}{}
	}
	if len(overflowNodes) != 1 {
		t.Fatalf("溢出选卡未收敛到 Rendezvous Top-2，散射到了 %d 张卡: %v", len(overflowNodes), overflowNodes)
	}

	// 6. truncateUTF8Bytes maxBytes <= 0 必须返回空串
	if got := truncateUTF8Bytes("hello", 0); got != "" {
		t.Fatalf("truncateUTF8Bytes(maxBytes=0) 期望空串，实际 %q", got)
	}
	if got := truncateUTF8Bytes("hello", -5); got != "" {
		t.Fatalf("truncateUTF8Bytes(maxBytes=-5) 期望空串，实际 %q", got)
	}
}

// TestS62_InlineMediaOnlyBlocksAudioPathsAndReferences 验证 inlineMediaOnlyCtx 拦截 references[].audio_path / ref_audio / spk_audio_prompt。
func TestS62_InlineMediaOnlyBlocksAudioPathsAndReferences(t *testing.T) {
	blocked := []struct {
		name    string
		payload map[string]any
	}{
		{"references_http", map[string]any{"model": "fishaudio/drama-3-int4", "input": "hi", "references": []any{map[string]any{"audio_path": "http://169.254.169.254/latest/meta-data/"}}}},
		{"references_local", map[string]any{"model": "fishaudio/drama-3-int4", "input": "hi", "references": []any{map[string]any{"audio_path": "/etc/passwd"}}}},
		{"references_file_uri", map[string]any{"model": "fishaudio/drama-3-int4", "input": "hi", "references": []any{map[string]any{"audio_path": "file:///etc/passwd"}}}},
		{"references_not_array", map[string]any{"model": "fishaudio/drama-3-int4", "input": "hi", "references": "http://evil.local/a.wav"}},
		{"ref_audio_http", map[string]any{"model": "m", "input": "hi", "ref_audio": "http://127.0.0.1:8080/a.wav"}},
		{"spk_audio_prompt_local", map[string]any{"model": "m", "input": "hi", "spk_audio_prompt": "/content/secret.wav"}},
	}
	for _, tc := range blocked {
		if inlineMediaOnly(tc.payload) {
			t.Errorf("用例 %s 绕过了 inlineMediaOnly 防线", tc.name)
		}
	}

	// 阳性对照：合法 data:audio/... 与 tool_use.input 豁免均必须放行
	allowed := []struct {
		name    string
		payload map[string]any
	}{
		{"references_data_uri", map[string]any{"model": "fishaudio/drama-3-int4", "input": "hi", "references": []any{map[string]any{"audio_path": "data:audio/wav;base64,UklGRg==", "text": "ref"}}}},
		{"ref_audio_data_uri", map[string]any{"model": "m", "input": "hi", "ref_audio": "DATA:audio/wav;base64,UklGRg=="}},
		{"tool_use_input_exempt", map[string]any{"messages": []any{map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "name": "play", "input": map[string]any{"audio_path": "/tmp/demo.wav"}}}}}}},
	}
	for _, tc := range allowed {
		if !inlineMediaOnly(tc.payload) {
			t.Errorf("合法用例 %s 被 inlineMediaOnly 误拦", tc.name)
		}
	}
}

// TestS62_ConfigTxReadCacheVersionAndAdminFixes 验证 UpdateConfig 事务读、缓存版本防旧快照覆盖、大小写 data: 裁剪、密钥名称长度上限与 Ping 跳过熔断卡。
func TestS62_ConfigTxReadCacheVersionAndAdminFixes(t *testing.T) {
	ctx := t.Context()
	store := openGatewayInternalTestStore(t, "s62_cfg_admin.db")
	svc := NewService(store, WithDefaultMode(core.ModeLive))

	// 1. UpdateConfig 在事务内回源读：先预热缓存，再直改库中 timeout_seconds=777，随后仅 PATCH routing_strategy
	if _, err := svc.GetConfig(ctx); err != nil {
		t.Fatal(err)
	}
	_, err := store.SQL.ExecContext(ctx, `INSERT INTO gateway_config (id, routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at)
		VALUES (1, 'cache_aware', 3, 60, 2, 777, '2026-12-19T00:00:00Z')
		ON CONFLICT(id) DO UPDATE SET timeout_seconds = 777`)
	if err != nil {
		t.Fatal(err)
	}
	strat := "round_robin"
	updated, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{RoutingStrategy: &strat})
	if err != nil {
		t.Fatal(err)
	}
	if updated.TimeoutSeconds != 777 || updated.RoutingStrategy != "round_robin" {
		t.Fatalf("UpdateConfig 使用过期内存缓存覆盖了数据库已变更的 timeout_seconds: got=%+v", updated)
	}

	// 2. isLargeDataURI 大小写不敏感
	upperURI := "DATA:image/png;base64," + strings.Repeat("A", PlaygroundArtifactTrimBytes+100)
	if !isLargeDataURI(upperURI) {
		t.Fatal("isLargeDataURI 未识别大写 DATA: 前缀内联媒体")
	}

	// 3. UpdateKey 校验名称长度 <= 80 rune
	kRes, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "正常密钥", Scopes: []string{"chat"}})
	if err != nil {
		t.Fatal(err)
	}
	tooLong := strings.Repeat("名", 81)
	if _, err := svc.UpdateKey(ctx, kRes.Key.ID, GatewayKeyPatchInput{Name: &tooLong}); err == nil {
		t.Fatal("UpdateKey 未拦截超过 80 字符的密钥名称")
	}

	// 4. PingGateway 指定模型时跳过已熔断坏卡探测健康卡
	goodUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer goodUp.Close()
	badUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer badUp.Close()

	// 先建健康卡（较早 created_at），再建坏卡（较新 created_at，ORDER BY created_at DESC 排第一）
	now1 := time.Now().UTC().Add(-2 * time.Minute).Format("2006-01-02T15:04:05Z")
	now2 := time.Now().UTC().Add(-1 * time.Minute).Format("2006-01-02T15:04:05Z")
	for _, item := range []struct{ id, url, ts string }{
		{"n-ping-good", goodUp.URL, now1},
		{"n-ping-bad", badUp.URL, now2},
	} {
		_, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes (
			id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
			gpu_util_percent, cu_per_hour, status, mode, verified_stopped, endpoint_url, last_heartbeat_at, created_at, updated_at
		) VALUES (?, ?, 'colab', 'L4', 24, 1, 100, 10, 1, 1.9, 'running', 'live', 0, ?, ?, ?, ?)`,
			item.id, item.id, item.url, item.ts, item.ts, item.ts)
		if err != nil {
			t.Fatal(err)
		}
		_, err = store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments (
			id, recipe_id, recipe_name, node_id, node_name, status, access_url, model_name,
			gateway_base_url, gateway_endpoint_url, gateway_protocol, mode, created_at
		) VALUES (?, 'r-p', 'PingModel', ?, ?, 'running', ?, 'org/PingDual', ?, ?, 'openai-chat', 'live', ?)`,
			"dep-"+item.id, item.id, item.id, item.url, item.url, item.url, item.ts)
		if err != nil {
			t.Fatal(err)
		}
	}
	th := 1
	_, _ = svc.UpdateConfig(ctx, GatewayConfigPatchInput{CircuitBreakerThreshold: &th})
	svc.RecordNodeFailure(ctx, "n-ping-bad", "模拟坏卡熔断")
	if !svc.IsCircuitOpen("n-ping-bad") {
		t.Fatal("n-ping-bad 应已熔断")
	}
	pingRes, err := svc.PingGateway(ctx, "org/PingDual", "auto")
	if err != nil || !pingRes.OK || pingRes.MatchedNodeID != "n-ping-good" || pingRes.ProbedNodesCount != 1 {
		t.Fatalf("PingGateway 指定模型未跳过已熔断坏卡: res=%+v err=%v", pingRes, err)
	}
}

// TestS62_ProtocolEdgesTimingsUsageBigIntAndErrors 验证协议边界、大整数精度、用量/速率与错误码规范。
func TestS62_ProtocolEdgesTimingsUsageBigIntAndErrors(t *testing.T) {
	// 1. native_timings: predicted_per_second: null 不得覆盖已算速率丢样本
	var timingsResp map[string]any
	_ = json.Unmarshal([]byte(`{"timings":{"predicted_n":100,"predicted_ms":1000,"predicted_per_second":null}}`), &timingsResp)
	nt := engineTimings("dep-1", timingsResp)
	if nt.generationTPS == nil || *nt.generationTPS != 100 {
		t.Fatalf("predicted_per_second=null 覆盖了有效计算速率: got=%+v", nt)
	}

	// 2. estimateChatPromptTokens 计入 reasoning_content 与图片块
	imgOnlyPrompt := map[string]any{
		"messages": []any{
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,AA=="}},
				},
			},
		},
	}
	if tok := estimateChatPromptTokens(imgOnlyPrompt); tok <= 0 {
		t.Fatalf("纯图片提示词估算词元数不应为 0，实际 %d", tok)
	}
	thinkPrompt := map[string]any{
		"messages": []any{
			map[string]any{"role": "assistant", "content": "", "reasoning_content": strings.Repeat("深度思考过程", 30)},
		},
	}
	if tok := estimateChatPromptTokens(thinkPrompt); tok < 30 {
		t.Fatalf("历史思考内容未被计入提示词词元估算，实际 %d", tok)
	}

	// 3. extractAnthropicStreamToolIndex 拒绝小数、负数、超大浮点
	for _, bad := range []any{1.5, -1.0, 1e30, -3} {
		if idx, ok := extractAnthropicStreamToolIndex(map[string]any{"index": bad}); ok {
			t.Fatalf("非法索引 %v 未被拦截，返回 idx=%d", bad, idx)
		}
	}

	// 4. OpenAI 流式大写 "LENGTH" 不应误补发 "{}"
	norm := newOpenAIStreamToolNormalizer(chatToolPolicy{
		hasTools:     true,
		allowedNames: map[string]struct{}{"write_file": {}},
	})
	_, _, _ = norm.processChunk(map[string]any{
		"choices": []any{map[string]any{
			"index": 0,
			"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "c1", "type": "function", "function": map[string]any{"name": "write_file", "arguments": ""}}}},
		}},
	})
	pre, _, _ := norm.processChunk(map[string]any{
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "LENGTH"}},
	})
	if len(pre) != 0 {
		t.Fatalf("大写 LENGTH 截断不应补发 {} 参数帧: %+v", pre)
	}

	// 5. translateAnthropicImageBlock 拒绝非法 media_type
	if _, ok := translateAnthropicImageBlock(map[string]any{
		"type":   "image",
		"source": map[string]any{"type": "base64", "media_type": "image/png;charset=utf-8", "data": "AAAA"},
	}); ok {
		t.Fatal("含分号注入的 media_type 未被拒绝")
	}
	if _, ok := translateAnthropicImageBlock(map[string]any{
		"type":   "image",
		"source": map[string]any{"type": "base64", "media_type": "text/html", "data": "AAAA"},
	}); ok {
		t.Fatal("非 image/* 的 media_type 未被拒绝")
	}

	// 6. ClassifyUpstreamHTTPStatus 422 识别超上下文且不因二次截断丢尾部根因
	longTail := "UNIQUE_TAIL_ROOT_CAUSE_998877"
	raw422 := fmt.Sprintf(`{"detail":"maximum context length exceeded: %s %s"}`, strings.Repeat("x", 320), longTail)
	upErr := ClassifyUpstreamHTTPStatus("对话推理引擎", 422, []byte(raw422))
	if upErr.ErrorCode != "context_length_exceeded" {
		t.Fatalf("422 超上下文未识别，实际 code=%q", upErr.ErrorCode)
	}
	recErr := httptest.NewRecorder()
	writeOpenAIError(recErr, upErr.StatusCode, upErr.Message, upErr.ErrorType, upErr.ErrorCode)
	if !strings.Contains(recErr.Body.String(), longTail) {
		t.Fatalf("二次 400 字符截断裁掉了上游尾部根因 %q: body=%s", longTail, recErr.Body.String())
	}

	// 7. 64 位雪花大整数经 /v1/messages 请求与响应对象形态保真不丢精度
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	const snowflake = "9007199254740993"
	var gotUpstreamBody string
	upSnow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		gotUpstreamBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"tool_calls","message":{"role":"assistant","content":"","tool_calls":[{"id":"c_sf","type":"function","function":{"name":"lookup","arguments":{"order_id":`+snowflake+`}}}]}}]}`)
	}))
	defer upSnow.Close()
	seedS54RecipeDeployment(t, svc, "n-snow", upSnow.URL, "rcp-sf", "chat", 0, `{"engine":"vllm"}`, "org/snow-m", "openai-chat", "{}")

	reqBody := `{"model":"org/snow-m","max_tokens":64,"tools":[{"name":"lookup","input_schema":{"type":"object","properties":{"order_id":{"type":"integer"}}}}],"messages":[{"role":"user","content":"查"},{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"lookup","input":{"order_id":` + snowflake + `}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]}]}`
	reqSF := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody))
	reqSF.Header.Set("x-api-key", apiKey)
	recSF := httptest.NewRecorder()
	router.ServeHTTP(recSF, reqSF)
	if recSF.Code != http.StatusOK {
		t.Fatalf("雪花大整数请求失败: %d %s", recSF.Code, recSF.Body.String())
	}
	if !strings.Contains(gotUpstreamBody, snowflake) {
		t.Fatalf("请求入参雪花大整数 %s 经 float64 丢失精度: upstream=%s", snowflake, gotUpstreamBody)
	}
	if !strings.Contains(recSF.Body.String(), snowflake) {
		t.Fatalf("响应对象形态 arguments 雪花大整数 %s 丢失精度: resp=%s", snowflake, recSF.Body.String())
	}

	// 8. handleRetrieveModel 短名多组织歧义返回 400 ambiguous_model
	seedS54RecipeDeployment(t, svc, "n-amb-1", upSnow.URL, "rcp-a1", "chat", 0, `{"engine":"vllm"}`, "orgA/SharedModel", "openai-chat", "{}")
	seedS54RecipeDeployment(t, svc, "n-amb-2", upSnow.URL, "rcp-a2", "chat", 0, `{"engine":"vllm"}`, "orgB/SharedModel", "openai-chat", "{}")
	reqAmb := httptest.NewRequest(http.MethodGet, "/v1/models/SharedModel", nil)
	reqAmb.Header.Set("Authorization", "Bearer "+apiKey)
	recAmb := httptest.NewRecorder()
	router.ServeHTTP(recAmb, reqAmb)
	if recAmb.Code != http.StatusBadRequest || !strings.Contains(recAmb.Body.String(), "ambiguous_model") {
		t.Fatalf("模型详情短名多组织歧义应返 400 ambiguous_model，实际 %d %s", recAmb.Code, recAmb.Body.String())
	}

	// 9. Anthropic 流式中间帧 completion_tokens: 0 但实际吐字时最终输出词元不为 0
	upZeroUsage := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\"}}],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":0,\"total_tokens\":10}}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"这是一段真实输出的中文回复文本\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upZeroUsage.Close()
	seedS54RecipeDeployment(t, svc, "n-zusage", upZeroUsage.URL, "rcp-zu", "chat", 0, `{"engine":"vllm"}`, "org/zusage", "openai-chat", "{}")
	reqZU := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/zusage","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
	reqZU.Header.Set("x-api-key", apiKey)
	recZU := httptest.NewRecorder()
	router.ServeHTTP(recZU, reqZU)
	if !strings.Contains(recZU.Body.String(), `"output_tokens":`) || strings.Contains(recZU.Body.String(), `"stop_reason":"end_turn","stop_sequence":null},"usage":{"input_tokens":10,"output_tokens":0}`) {
		t.Fatalf("流式中间帧 completion_tokens:0 钉死了最终输出用量: %s", recZU.Body.String())
	}

	// 10. Anthropic 流式未闭合 <tool_call> 遇 finish_reason=length 保留 stop_reason=max_tokens
	toolsJSON := `[{"name":"tool_a","input_schema":{"type":"object","properties":{"x":{"type":"string"}}}},{"name":"tool_b","input_schema":{"type":"object","properties":{"y":{"type":"string"}}}}]`
	gotLenTag := runAnthropicStreamFixture(t, toolsJSON, []string{
		`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"tool_a\",\"arguments\":{\"x\":\"1\"}}</tool_call><tool_call>{\"name\":\"tool_b\",\"arguments\":{\"y\":\"截断"}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
	})
	if gotLenTag.stopReason != "max_tokens" {
		t.Fatalf("兜底 <tool_call> 尾部未闭合遇 length 应保留 max_tokens，实际 %q", gotLenTag.stopReason)
	}

	// 11. Anthropic 流式函数名前缀暂存期遇纯空白参数不误杀，后续补全函数名正常发射
	toolsWriteJSON := `[{"name":"write_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
	gotPrefixWS := runAnthropicStreamFixture(t, toolsWriteJSON, []string{
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_pws","function":{"name":"write_","arguments":" "}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c_pws","function":{"name":"file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
	})
	if len(gotPrefixWS.blocks) != 1 || gotPrefixWS.blocks[0].name != "write_file" {
		t.Fatalf("函数名前缀暂存期遇纯空白参数被误杀: blocks=%+v", gotPrefixWS.blocks)
	}

	// 12. Anthropic 错误响应必须携带 code 字段（invalid_json / missing_model / model_not_found）
	rOnly := chi.NewRouter()
	MountV1Routes(rOnly, svc)
	reqBadJSON := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString("{bad"))
	reqBadJSON.Header.Set("x-api-key", apiKey)
	recBadJSON := httptest.NewRecorder()
	rOnly.ServeHTTP(recBadJSON, reqBadJSON)
	if !strings.Contains(recBadJSON.Body.String(), `"code":"invalid_json"`) {
		t.Fatalf("Anthropic invalid_json 丢失 code 字段: %s", recBadJSON.Body.String())
	}
	reqNoModel := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewBufferString(`{"messages":[{"role":"user","content":"hi"}]}`))
	reqNoModel.Header.Set("x-api-key", apiKey)
	recNoModel := httptest.NewRecorder()
	rOnly.ServeHTTP(recNoModel, reqNoModel)
	if !strings.Contains(recNoModel.Body.String(), `"code":"missing_model"`) {
		t.Fatalf("Anthropic missing_model 丢失 code 字段: %s", recNoModel.Body.String())
	}

	// 13. repairAnthropicOpenAIToolMessages 对乱序到达的 tool_result 按前序 tool_calls 顺序对齐重排
	repaired := repairAnthropicOpenAIToolMessages([]any{
		map[string]any{
			"role":    "assistant",
			"content": "",
			"tool_calls": []any{
				map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "a", "arguments": "{}"}},
				map[string]any{"id": "call_2", "type": "function", "function": map[string]any{"name": "b", "arguments": "{}"}},
			},
		},
		map[string]any{"role": "tool", "tool_call_id": "call_2", "content": "res2"},
		map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "res1"},
	})
	if len(repaired) != 3 {
		t.Fatalf("期望 3 条消息，实际 %d", len(repaired))
	}
	t1ID := repaired[1].(map[string]any)["tool_call_id"]
	t2ID := repaired[2].(map[string]any)["tool_call_id"]
	if t1ID != "call_1" || t2ID != "call_2" {
		t.Fatalf("乱序 tool_result 未按前序 tool_calls 顺序重排: got=%v,%v", t1ID, t2ID)
	}
}

// s62FailAfterHeaderWriter 模拟发送 SSE 头与首帧后客户端断开连接，验证写 error 帧失败转 499 不误熔断。
type s62FailAfterHeaderWriter struct {
	header     http.Header
	status     int
	writes     int
	failAfterN int
}

func (w *s62FailAfterHeaderWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *s62FailAfterHeaderWriter) WriteHeader(code int) {
	w.status = code
}

func (w *s62FailAfterHeaderWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > w.failAfterN {
		return 0, errors.New("broken pipe")
	}
	return len(p), nil
}

// TestS62_AsyncLastUsedLogDropPruneSanitizeAndSlotCap 验证异步 last_used_at 批刷、日志丢弃计数、节点状态清理、上游地址脱敏、流式槽位上限与写错转 499。
func TestS62_AsyncLastUsedLogDropPruneSanitizeAndSlotCap(t *testing.T) {
	ctx := t.Context()

	t.Run("异步last_used_at脱离同步写锁并在Flush批量落库", func(t *testing.T) {
		store := openGatewayInternalTestStore(t, "s62_async_lastused.db")
		svc := NewService(store, WithDefaultMode(core.ModeLive), WithAsyncRequestLog())
		defer svc.FlushRequestLogs(3 * time.Second)

		keyRes, err := svc.CreateKey(ctx, GatewayKeyCreateInput{Name: "异步落盘钥匙", Scopes: []string{"chat"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svc.VerifyGatewayKey(ctx, keyRes.RawKey, "chat"); err != nil {
			t.Fatalf("鉴权失败: %v", err)
		}
		// 验证已入脏集并经 FlushRequestLogs 批量刷入 DB
		svc.FlushRequestLogs(3 * time.Second)
		var lastUsed string
		if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(last_used_at, '') FROM gateway_keys WHERE id = ?`, keyRes.Key.ID).Scan(&lastUsed); err != nil {
			t.Fatal(err)
		}
		if strings.TrimSpace(lastUsed) == "" {
			t.Fatal("FlushRequestLogs 后异步 last_used_at 未落库")
		}
	})

	t.Run("日志队列满丢弃透出DroppedRequestLogs", func(t *testing.T) {
		store := openGatewayInternalTestStore(t, "s62_log_drop.db")
		svc := NewService(store, WithDefaultMode(core.ModeLive))
		// 构造不启动后台消费的满队列 writer 以确定性触发丢弃
		w := &requestLogWriter{
			ch: make(chan GatewayRequestLog, 1),
		}
		svc.logWriter = w
		w.enqueue(GatewayRequestLog{Protocol: "openai-chat", Model: "m1", StatusCode: 200})
		w.enqueue(GatewayRequestLog{Protocol: "openai-chat", Model: "m2", StatusCode: 200})
		stats, err := svc.GetUsageStats(ctx, 24)
		if err != nil {
			t.Fatal(err)
		}
		if stats.DroppedRequestLogs < 1 {
			t.Fatalf("队列满丢弃后 GetUsageStats 应透出 DroppedRequestLogs >= 1，实际 %d", stats.DroppedRequestLogs)
		}
	})

	t.Run("PruneStaleNodeStates回收下线节点不误伤活跃节点", func(t *testing.T) {
		store := openGatewayInternalTestStore(t, "s62_prune_nodes.db")
		svc := NewService(store, WithDefaultMode(core.ModeLive))
		now := time.Now()

		// 下线归零节点（15 分钟前使用）+ 在途活跃节点
		relOld := svc.beginNodeInFlight("node-dead-zero")
		relOld()
		if v, ok := svc.inflight.Load("node-dead-zero"); ok {
			v.(*inFlightCounterEntry).lastIdleUnix.Store(now.Add(-15 * time.Minute).Unix())
		}

		relBusy := svc.beginNodeInFlight("node-busy")
		defer relBusy()

		// 过期旧熔断（2 小时前失败）+ 有效熔断中节点
		svc.circuitMu.Lock()
		svc.circuits["node-dead-cb"] = &circuitState{failures: 2, lastFailureAt: now.Add(-2 * time.Hour)}
		svc.circuits["node-open-cb"] = &circuitState{failures: 3, lastFailureAt: now, openUntil: now.Add(time.Minute)}
		svc.circuitMu.Unlock()

		pIF, pCB := svc.PruneStaleNodeStates(map[string]struct{}{}, now)
		if pIF != 1 || pCB != 1 {
			t.Fatalf("期望回收 inFlight=1 circuit=1，实际 %d / %d", pIF, pCB)
		}
		if svc.NodeInFlightCount("node-busy") != 1 {
			t.Fatal("活跃在途节点被误清理")
		}
		if !svc.IsCircuitOpen("node-open-cb") {
			t.Fatal("熔断冷却中节点被误清理")
		}
	})

	t.Run("formatUpstreamConnError隐藏内网IP端口与临时隧道域名", func(t *testing.T) {
		rawErr := &url.Error{
			Op:  "Post",
			URL: "https://secret-tunnel-abc.trycloudflare.com:8443/v1/chat/completions",
			Err: &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("dial tcp 10.128.0.5:8000: connect: connection refused")},
		}
		safe := formatUpstreamConnError("上游推理节点", rawErr)
		for _, leaked := range []string{"10.128.0.5", "8000", "trycloudflare.com", "8443"} {
			if strings.Contains(safe, leaked) {
				t.Fatalf("对外错误泄露了内部地址碎片 %q: %s", leaked, safe)
			}
		}
	})

	t.Run("流式工具槽位超过256返回422不熔断节点", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		th := 1
		_, _ = svc.UpdateConfig(ctx, GatewayConfigPatchInput{CircuitBreakerThreshold: &th})

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for i := 0; i <= maxStreamToolSlots+5; i++ {
				fmt.Fprintf(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":%d,\"id\":\"c_%d\",\"type\":\"function\",\"function\":{\"name\":\"ping\",\"arguments\":\"{}\"}}]}}]}\n\n", i, i)
			}
			_, _ = io.WriteString(w, "data: [DONE]\n\n")
		}))
		defer up.Close()
		seedS54RecipeDeployment(t, svc, "n-slotcap", up.URL, "rcp-sc", "chat", 0, `{"engine":"vllm"}`, "org/slotcap", "openai-chat", "{}")

		// OpenAI 流式
		reqO := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"org/slotcap","stream":true,"tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object","properties":{}}}}],"messages":[{"role":"user","content":"hi"}]}`))
		reqO.Header.Set("Authorization", "Bearer "+apiKey)
		recO := httptest.NewRecorder()
		router.ServeHTTP(recO, reqO)
		if !strings.Contains(recO.Body.String(), "tool_arguments_too_large") {
			t.Fatalf("OpenAI 流式超 256 槽位应输出 tool_arguments_too_large，实际 %s", recO.Body.String())
		}
		if svc.IsCircuitOpen("n-slotcap") {
			t.Fatal("OpenAI 流式 422 槽位超限不得触发节点熔断")
		}

		// Anthropic 流式
		reqA := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/slotcap","stream":true,"max_tokens":64,"tools":[{"name":"ping","input_schema":{"type":"object","properties":{}}}],"messages":[{"role":"user","content":"hi"}]}`))
		reqA.Header.Set("x-api-key", apiKey)
		recA := httptest.NewRecorder()
		router.ServeHTTP(recA, reqA)
		if !strings.Contains(recA.Body.String(), "tool_arguments_too_large") {
			t.Fatalf("Anthropic 流式超 256 槽位应输出 tool_arguments_too_large，实际 %s", recA.Body.String())
		}
		if svc.IsCircuitOpen("n-slotcap") {
			t.Fatal("Anthropic 流式 422 槽位超限不得触发节点熔断")
		}
	})

	t.Run("Anthropic流式写error帧客户端断开转499不误熔断", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		th := 1
		_, _ = svc.UpdateConfig(ctx, GatewayConfigPatchInput{CircuitBreakerThreshold: &th})

		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// 不发 [DONE] 直接 EOF 触发上游流中断，但在网关写 error 帧时客户端连接已断
			_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		}))
		defer up.Close()
		seedS54RecipeDeployment(t, svc, "n-anth-499", up.URL, "rcp-a499", "chat", 0, `{"engine":"vllm"}`, "org/anth499", "openai-chat", "{}")

		// 第 1 次写 message_start，第 2 次 content_block_start，第 3 次 content_block_delta，第 4 次 error 帧失败
		fw := &s62FailAfterHeaderWriter{failAfterN: 3}
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/anth499","stream":true,"max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("x-api-key", apiKey)
		router.ServeHTTP(fw, req)
		if svc.IsCircuitOpen("n-anth-499") {
			t.Fatal("Anthropic 写 error 帧失败转 499 时不应误触发节点熔断")
		}
		logs, err := svc.ListRequests(ctx, 5)
		if err != nil || len(logs) == 0 || logs[0].StatusCode != 499 {
			t.Fatalf("Anthropic 写 error 帧失败应记录 499，实际 %+v err=%v", logs, err)
		}
	})
}
