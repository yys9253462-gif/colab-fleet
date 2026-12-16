// 克劳德协议（/v1/messages）工具调用全链路加固回归测试：覆盖请求转译、非流式响应、严格单活块流式状态机与 O(1) 参数进度追踪。
package gateway

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

var anthropicToolIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]+$`)

type verifiedAnthropicBlock struct {
	index     int
	kind      string
	id        string
	name      string
	signature string
	hasSig    bool
	sigDeltas int
	starts    int
	stops     int
	text      strings.Builder
	thinking  strings.Builder
	jsonArgs  strings.Builder
	argDeltas int
}

type verifiedAnthropicStream struct {
	blocks     []*verifiedAnthropicBlock
	stopReason string
	inTokens   int
	outTokens  int
	hasUsage   bool
	hasStop    bool
}

// parseAndVerifyAnthropicSSE 严格校验克劳德 SSE 流式协议：连续索引、严格单活块串行闭合、工具编号合规且唯一、每个工具入参为合法 JSON 对象。
func parseAndVerifyAnthropicSSE(t *testing.T, body string) verifiedAnthropicStream {
	t.Helper()
	var res verifiedAnthropicStream
	activeIdx := -1
	expectedNextIdx := 0
	seenToolIDs := make(map[string]struct{})

	scanner := bufio.NewScanner(strings.NewReader(body))
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024)
	var curEvent string
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "event:") {
			curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		raw := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var ev map[string]any
		if err := json.Unmarshal([]byte(raw), &ev); err != nil {
			t.Fatalf("SSE 事件 data 不是合法 JSON: %v raw=%q", err, raw)
		}
		switch curEvent {
		case "error":
			t.Fatalf("预期正常完成，却收到 SSE error 事件: %s", raw)
		case "content_block_start":
			if activeIdx != -1 {
				t.Fatalf("违反单活块串行规范：旧块 index=%d 尚未闭合就开启新块: %s", activeIdx, raw)
			}
			idx := int(ev["index"].(float64))
			if idx != expectedNextIdx {
				t.Fatalf("内容块索引不连续：期望 %d，实际 %d", expectedNextIdx, idx)
			}
			expectedNextIdx++
			activeIdx = idx
			cb, _ := ev["content_block"].(map[string]any)
			blk := &verifiedAnthropicBlock{
				index:  idx,
				kind:   anthropicStringField(cb, "type"),
				id:     anthropicStringField(cb, "id"),
				name:   anthropicStringField(cb, "name"),
				starts: 1,
			}
			if sig, ok := cb["signature"].(string); ok {
				blk.hasSig = true
				blk.signature = sig
			}
			if blk.kind == "tool_use" {
				if blk.id == "" || !anthropicToolIDPattern.MatchString(blk.id) {
					t.Fatalf("工具块 id 不符合克劳德正则规范: %q", blk.id)
				}
				if _, dup := seenToolIDs[blk.id]; dup {
					t.Fatalf("单条响应中出现重复的 tool_use.id: %q", blk.id)
				}
				seenToolIDs[blk.id] = struct{}{}
				if strings.TrimSpace(blk.name) == "" {
					t.Fatalf("发出了空函数名的 tool_use 块: %s", raw)
				}
			}
			res.blocks = append(res.blocks, blk)
		case "content_block_delta":
			idx := int(ev["index"].(float64))
			if idx != activeIdx || idx < 0 || idx >= len(res.blocks) {
				t.Fatalf("收到非当前活跃块的增量事件：delta index=%d，当前活跃块=%d", idx, activeIdx)
			}
			blk := res.blocks[idx]
			delta, _ := ev["delta"].(map[string]any)
			switch anthropicStringField(delta, "type") {
			case "text_delta":
				blk.text.WriteString(anthropicStringField(delta, "text"))
			case "thinking_delta":
				blk.thinking.WriteString(anthropicStringField(delta, "thinking"))
			case "signature_delta":
				blk.sigDeltas++
			case "input_json_delta":
				blk.argDeltas++
				blk.jsonArgs.WriteString(anthropicStringField(delta, "partial_json"))
			}
		case "content_block_stop":
			idx := int(ev["index"].(float64))
			if idx != activeIdx {
				t.Fatalf("关闭了非当前活跃块：stop index=%d，当前活跃块=%d", idx, activeIdx)
			}
			blk := res.blocks[idx]
			blk.stops++
			activeIdx = -1
		case "message_delta":
			if activeIdx != -1 {
				t.Fatalf("发送 message_delta 时仍有未闭合内容块 index=%d", activeIdx)
			}
			if delta, ok := ev["delta"].(map[string]any); ok {
				res.stopReason = anthropicStringField(delta, "stop_reason")
			}
			if usage, ok := ev["usage"].(map[string]any); ok {
				res.hasUsage = true
				if v, ok := usage["input_tokens"].(float64); ok {
					res.inTokens = int(v)
				}
				if v, ok := usage["output_tokens"].(float64); ok {
					res.outTokens = int(v)
				}
			}
		case "message_stop":
			res.hasStop = true
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("扫描 SSE 流失败: %v", err)
	}
	if !res.hasStop {
		t.Fatalf("SSE 流缺少结束事件 message_stop")
	}
	for _, blk := range res.blocks {
		if blk.starts != 1 || blk.stops != 1 {
			t.Fatalf("块 index=%d 生命周期计数异常: starts=%d stops=%d", blk.index, blk.starts, blk.stops)
		}
		if blk.kind == "thinking" && blk.sigDeltas < 1 {
			t.Fatalf("思考块 index=%d 闭合前未补发 signature_delta", blk.index)
		}
		if blk.kind == "tool_use" && res.stopReason != "max_tokens" {
			if blk.argDeltas == 0 {
				t.Fatalf("工具块 %s(%s) 未发出任何 input_json_delta 分片", blk.name, blk.id)
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(blk.jsonArgs.String()), &parsed); err != nil || parsed == nil {
				t.Fatalf("工具块 %s(%s) 参数 JSON 非法或非对象: raw=%q err=%v", blk.name, blk.id, blk.jsonArgs.String(), err)
			}
		}
	}
	return res
}

func TestR35ToolArgumentProgressO1StateMachine(t *testing.T) {
	var p toolArgumentProgress
	p.add(0, `{"code":"if (x) { return \"}\" }","nested":{"k":1`)
	if p.complete([]int{0}) {
		t.Fatal("未闭合嵌套对象不应判定完成")
	}
	p.add(0, `}}`)
	if !p.complete([]int{0}) {
		t.Fatal("包含字符串花括号与转义引号的完整对象应判定完成")
	}

	// 验证超过 2 MiB 的大文件写入参数仍可在 O(1) 内存下准确判定完成（彻底突破旧 1 MiB 限制）。
	var big toolArgumentProgress
	big.add(0, `{"path":"large.txt","content":"`)
	chunk := strings.Repeat("a", 128*1024)
	for range 18 {
		big.add(0, chunk)
	}
	if big.complete([]int{0}) {
		t.Fatal("大参数尚未闭合时不应判定完成")
	}
	big.add(0, `"}`)
	if !big.complete([]int{0}) {
		t.Fatal("超过 2 MiB 的大参数正常闭合后必须判定完成")
	}

	// 非法前缀与尾随双对象绝不误判完成。
	var bad1 toolArgumentProgress
	bad1.add(0, `[1,2,3]`)
	if bad1.complete([]int{0}) {
		t.Fatal("非对象数组不应判定完成")
	}
	var bad2 toolArgumentProgress
	bad2.add(0, `{"a":1}{"b":2}`)
	if bad2.complete([]int{0}) {
		t.Fatal("闭合对象后跟随多余 JSON 不应判定完成")
	}
}

func TestR35AnthropicToolsRequestTranslation(t *testing.T) {
	// 1. 工具模式补齐、内置工具支持、纯服务端托管工具跳过、并行禁用映射、多系统块换行分隔与空 stop_sequences 过滤。
	in := map[string]any{
		"model": "Qwen/Qwen3-32B",
		"system": []any{
			map[string]any{"type": "text", "text": "你是编程助手"},
			map[string]any{"type": "text", "text": "遵循项目规范"},
		},
		"stop_sequences": []any{},
		"tools": []any{
			map[string]any{"name": "  ping  "},
			map[string]any{"type": "custom", "name": "empty_schema", "input_schema": map[string]any{}},
			map[string]any{"name": "no_props", "input_schema": map[string]any{"type": "object"}},
			map[string]any{"type": "bash_20250124", "name": "bash"},
			map[string]any{"type": "text_editor_20250429", "name": "str_replace_based_edit_tool"},
			map[string]any{"type": "web_search_20250305", "name": "web_search"},
		},
		"tool_choice": map[string]any{
			"type":                      "any",
			"disable_parallel_tool_use": true,
		},
		"messages": []any{map[string]any{"role": "user", "content": "测试"}},
	}
	out := translateAnthropicToOpenAI(in, false)

	msgs := out["messages"].([]any)
	if sysMsg := msgs[0].(map[string]any); sysMsg["content"] != "你是编程助手\n\n遵循项目规范" {
		t.Fatalf("系统提示数组未使用双换行分隔: %q", sysMsg["content"])
	}
	if _, hasStop := out["stop"]; hasStop {
		t.Fatalf("空 stop_sequences 不应透传空 stop 数组: %+v", out["stop"])
	}
	if out["tool_choice"] != "required" {
		t.Fatalf("tool_choice=any 应转为 required，实际 %v", out["tool_choice"])
	}
	if out["parallel_tool_calls"] != false {
		t.Fatalf("disable_parallel_tool_use=true 必须转为 parallel_tool_calls=false，实际 %v", out["parallel_tool_calls"])
	}

	oaiTools := out["tools"].([]any)
	if len(oaiTools) != 5 {
		t.Fatalf("跳过 web_search 后应保留 5 个有效工具，实际 %d: %+v", len(oaiTools), oaiTools)
	}
	byName := make(map[string]map[string]any)
	for _, item := range oaiTools {
		fn := item.(map[string]any)["function"].(map[string]any)
		byName[fn["name"].(string)] = fn
	}
	if _, ok := byName["web_search"]; ok {
		t.Fatal("纯服务端托管工具 web_search 不应转发为空壳函数")
	}
	for _, name := range []string{"ping", "empty_schema", "no_props", "bash", "str_replace_based_edit_tool"} {
		fn, ok := byName[name]
		if !ok {
			t.Fatalf("缺少规范化后的工具 %q", name)
		}
		if _, hasDesc := fn["description"]; !hasDesc {
			t.Fatalf("工具 %q 缺少 description 键", name)
		}
		params, ok := fn["parameters"].(map[string]any)
		if !ok || params["type"] != "object" {
			t.Fatalf("工具 %q parameters 缺少 type=object: %+v", name, fn["parameters"])
		}
		if _, ok := params["properties"].(map[string]any); !ok {
			t.Fatalf("工具 %q parameters 缺少 properties 对象: %+v", name, params)
		}
	}
	bashProps := byName["bash"]["parameters"].(map[string]any)["properties"].(map[string]any)
	if _, ok := bashProps["command"]; !ok {
		t.Fatalf("bash 内置工具未补全 command 参数定义: %+v", bashProps)
	}

	// 2. 无有效工具（空数组或全被过滤）时，即使传入 tool_choice 也不得下发 tool_choice 与 parallel_tool_calls。
	for _, toolsVal := range []any{nil, []any{}, []any{map[string]any{"type": "web_search_20250305", "name": "web_search"}}} {
		outNoTools := translateAnthropicToOpenAI(map[string]any{
			"model":       "Qwen/Qwen3-32B",
			"tools":       toolsVal,
			"tool_choice": map[string]any{"type": "auto", "disable_parallel_tool_use": true},
			"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
		}, false)
		if _, hasTools := outNoTools["tools"]; hasTools {
			t.Fatalf("无有效工具时不应出现 tools 字段: %+v", outNoTools["tools"])
		}
		if _, hasTC := outNoTools["tool_choice"]; hasTC {
			t.Fatalf("无有效工具时严禁下发 tool_choice: %+v", outNoTools["tool_choice"])
		}
		if _, hasParallel := outNoTools["parallel_tool_calls"]; hasParallel {
			t.Fatalf("无有效工具时严禁下发 parallel_tool_calls: %+v", outNoTools["parallel_tool_calls"])
		}
	}

	// 3. tool_choice 指定工具名时必须裁剪空白并校验存在性；type=none 不应附带 parallel_tool_calls。
	outSpecific := translateAnthropicToOpenAI(map[string]any{
		"model":       "Qwen/Qwen3-32B",
		"tools":       []any{map[string]any{"name": "read_file", "input_schema": map[string]any{"type": "object"}}},
		"tool_choice": map[string]any{"type": "tool", "name": " read_file ", "disable_parallel_tool_use": true},
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
	}, false)
	tcObj := outSpecific["tool_choice"].(map[string]any)["function"].(map[string]any)
	if tcObj["name"] != "read_file" || outSpecific["parallel_tool_calls"] != false {
		t.Fatalf("指定工具选择转译异常: %+v", outSpecific)
	}
	_, errUnknownChoice := translateAnthropicRequest(map[string]any{
		"model":       "Qwen/Qwen3-32B",
		"tools":       []any{map[string]any{"name": "read_file"}},
		"tool_choice": map[string]any{"type": "tool", "name": "not_declared"},
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
	}, false, false)
	if errUnknownChoice == nil {
		t.Fatal("tool_choice 指向未声明工具时必须报错返回 400")
	}
	outNoneChoice := translateAnthropicToOpenAI(map[string]any{
		"model":       "Qwen/Qwen3-32B",
		"tools":       []any{map[string]any{"name": "read_file"}},
		"tool_choice": map[string]any{"type": "none", "disable_parallel_tool_use": true},
		"messages":    []any{map[string]any{"role": "user", "content": "hi"}},
	}, false)
	if _, hasTools := outNoneChoice["tools"]; hasTools {
		t.Fatalf("无工具历史且 tool_choice=none 时应剥离 tools 避免空回复黑洞: %+v", outNoneChoice["tools"])
	}
	if _, hasTC := outNoneChoice["tool_choice"]; hasTC {
		t.Fatalf("无工具历史且 tool_choice=none 时不应下发 tool_choice: %+v", outNoneChoice["tool_choice"])
	}
	if _, hasParallel := outNoneChoice["parallel_tool_calls"]; hasParallel {
		t.Fatalf("tool_choice=none 不应附带 parallel_tool_calls: %+v", outNoneChoice["parallel_tool_calls"])
	}
}

func TestR35AnthropicMessagesToolPairingAndMultimodal(t *testing.T) {
	in := map[string]any{
		"model": "Qwen/Qwen3-VL",
		"messages": []any{
			// 开头孤儿 tool_result：前无对应 assistant.tool_calls，不得原样发 role:tool。
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_orphan", "content": "旧记录"},
					map[string]any{"type": "text", "text": "继续排查"},
				},
			},
			// assistant 混排 thinking + text + 多个 tool_use（双编码串、null、标量、空名脏项）。
			map[string]any{
				"role": "assistant",
				"content": []any{
					map[string]any{"type": "thinking", "thinking": "先查日志并截图"},
					map[string]any{"type": "text", "text": "第一行"},
					map[string]any{"type": "text", "text": "第二行"},
					map[string]any{"type": "tool_use", "id": "call_a", "name": "read_log", "input": `"{\"path\":\"app.log\"}"`},
					map[string]any{"type": "tool_use", "id": "call_b", "name": "screenshot", "input": nil},
					map[string]any{"type": "tool_use", "id": "call_c", "name": "check_env", "input": 123},
					map[string]any{"type": "tool_use", "id": "call_bad", "name": "   ", "input": map[string]any{"x": 1}},
				},
			},
			// user 仅回传 call_a（含 is_error:true）与 call_b（含数组图片+嵌套对象），故意漏回 call_c 且混入重复 call_a。
			map[string]any{
				"role": "user",
				"content": []any{
					map[string]any{"type": "tool_result", "tool_use_id": "call_a", "is_error": true, "content": "权限不足"},
					map[string]any{
						"type":        "tool_result",
						"tool_use_id": "call_b",
						"content": []any{
							map[string]any{"type": "text", "text": "已截屏"},
							map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AQID"}},
							map[string]any{"type": "document", "title": "diag.txt"},
						},
					},
					map[string]any{"type": "tool_result", "tool_use_id": "call_a", "content": "重复回传"},
					map[string]any{"type": "text", "text": "请分析结果"},
				},
			},
		},
	}

	out := translateAnthropicToOpenAI(in, false)
	msgs := out["messages"].([]any)

	// 1. 开头消息应已将孤儿 tool_result 合并为 user 上下文文本，而非孤儿 role:tool。
	first := msgs[0].(map[string]any)
	if first["role"] != "user" || !strings.Contains(first["content"].(string), "call_orphan") || !strings.Contains(first["content"].(string), "继续排查") {
		t.Fatalf("开头孤儿 tool_result 未安全降级合并至 user 消息: %+v", first)
	}

	// 2. 第二条应为 assistant，保留 reasoning_content、换行正文与 3 个合法 tool_calls（空名被跳过）。
	asst := msgs[1].(map[string]any)
	if asst["role"] != "assistant" || asst["reasoning_content"] != "先查日志并截图" || asst["content"] != "第一行\n第二行" {
		t.Fatalf("assistant 思考与正文转译异常: %+v", asst)
	}
	tcs := asst["tool_calls"].([]any)
	if len(tcs) != 3 {
		t.Fatalf("应过滤空名 tool_use 后保留 3 个工具调用，实际 %d: %+v", len(tcs), tcs)
	}
	argsA := tcs[0].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	argsB := tcs[1].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	argsC := tcs[2].(map[string]any)["function"].(map[string]any)["arguments"].(string)
	if argsA != `{"path":"app.log"}` || argsB != `{}` || argsC != `{}` {
		t.Fatalf("历史 tool_use 入参规范化异常: a=%q b=%q c=%q", argsA, argsB, argsC)
	}

	// 3. 紧随其后必须有且仅有 call_a、call_b、自动补齐的 call_c 三条 role:tool。
	toolA := msgs[2].(map[string]any)
	toolB := msgs[3].(map[string]any)
	toolC := msgs[4].(map[string]any)
	if toolA["role"] != "tool" || toolA["tool_call_id"] != "call_a" || !strings.Contains(toolA["content"].(string), "[工具执行错误]") || !strings.Contains(toolA["content"].(string), "权限不足") {
		t.Fatalf("call_a 错误标记与正文丢失: %+v", toolA)
	}
	if toolB["role"] != "tool" || toolB["tool_call_id"] != "call_b" {
		t.Fatalf("call_b 工具结果位置异常: %+v", toolB)
	}
	bText := toolB["content"].(string)
	if !strings.Contains(bText, "已截屏") || !strings.Contains(bText, "diag.txt") || !strings.Contains(bText, "图片") {
		t.Fatalf("call_b 嵌套块或图片提示丢失: %q", bText)
	}
	if toolC["role"] != "tool" || toolC["tool_call_id"] != "call_c" || !strings.Contains(toolC["content"].(string), "未返回结果") {
		t.Fatalf("缺失的 call_c 未自动补齐合成 tool 结果: %+v", toolC)
	}

	// 4. 末尾应为多模态 user 消息，同时保留工具附带图片、降级后的重复工具结果文本与用户附言。
	lastUser := msgs[5].(map[string]any)
	if lastUser["role"] != "user" {
		t.Fatalf("末尾应为 user 多模态消息，实际 %+v", lastUser)
	}
	parts, ok := lastUser["content"].([]any)
	if !ok {
		t.Fatalf("工具附带图片未保留为多模态 content 数组: %+v", lastUser)
	}
	rawParts, _ := json.Marshal(parts)
	if !strings.Contains(string(rawParts), "data:image/png;base64,AQID") || !strings.Contains(string(rawParts), "重复回传") || !strings.Contains(string(rawParts), "请分析结果") {
		t.Fatalf("多模态 user 消息内容不完整: %s", rawParts)
	}
}

func TestR35AnthropicTrailingMissingToolResults(t *testing.T) {
	t.Run("末尾纯tool_result缺少第二个工具结果时必须补齐", func(t *testing.T) {
		in := map[string]any{
			"model": "Qwen/Qwen3-32B",
			"messages": []any{
				map[string]any{
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "tool_use", "id": "call_a", "name": "read_file", "input": map[string]any{"path": "a.go"}},
						map[string]any{"type": "tool_use", "id": "call_b", "name": "read_file", "input": map[string]any{"path": "b.go"}},
					},
				},
				map[string]any{
					"role": "user",
					"content": []any{
						map[string]any{"type": "tool_result", "tool_use_id": "call_a", "content": "ok-a"},
					},
				},
			},
		}
		out := translateAnthropicToOpenAI(in, false)
		msgs := out["messages"].([]any)
		if len(msgs) != 3 {
			t.Fatalf("预期产出 3 条消息（assistant + call_a + 自动补齐的 call_b），实际 %d: %+v", len(msgs), msgs)
		}
		toolA := msgs[1].(map[string]any)
		toolB := msgs[2].(map[string]any)
		if toolA["role"] != "tool" || toolA["tool_call_id"] != "call_a" || toolA["content"] != "ok-a" {
			t.Fatalf("第一条 tool 结果异常: %+v", toolA)
		}
		if toolB["role"] != "tool" || toolB["tool_call_id"] != "call_b" || !strings.Contains(toolB["content"].(string), "未返回结果") {
			t.Fatalf("末尾缺失的 call_b 未自动补齐占位 tool 结果: %+v", toolB)
		}
	})

	t.Run("末尾直接停在assistant工具调用时必须补齐占位tool结果", func(t *testing.T) {
		in := map[string]any{
			"model": "Qwen/Qwen3-32B",
			"messages": []any{
				map[string]any{"role": "user", "content": "帮我检查状态"},
				map[string]any{
					"role": "assistant",
					"content": []any{
						map[string]any{"type": "tool_use", "id": "call_tail_1", "name": "get_status", "input": map[string]any{}},
						map[string]any{"type": "tool_use", "id": "call_tail_2", "name": "get_time", "input": map[string]any{}},
					},
				},
			},
		}
		out := translateAnthropicToOpenAI(in, false)
		msgs := out["messages"].([]any)
		if len(msgs) != 4 {
			t.Fatalf("预期产出 4 条消息（user + assistant + 2 条补齐的 tool），实际 %d: %+v", len(msgs), msgs)
		}
		t1 := msgs[2].(map[string]any)
		t2 := msgs[3].(map[string]any)
		if t1["role"] != "tool" || t1["tool_call_id"] != "call_tail_1" || !strings.Contains(t1["content"].(string), "未返回结果") {
			t.Fatalf("末尾缺失的 call_tail_1 未自动补齐: %+v", t1)
		}
		if t2["role"] != "tool" || t2["tool_call_id"] != "call_tail_2" || !strings.Contains(t2["content"].(string), "未返回结果") {
			t.Fatalf("末尾缺失的 call_tail_2 未自动补齐: %+v", t2)
		}
	})
}

func TestR35AnthropicUnaryResponseToolHardening(t *testing.T) {
	// 1. 合法/非法/缺失/重复 ID、空 name 过滤、null/双编码/对象/截断参数、length 误返覆写为 tool_use、thinking 补 signature。
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	mode := "mixed"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch mode {
		case "mixed":
			_, _ = w.Write([]byte(`{
				"id":"chat-r35-1",
				"choices":[{
					"index":0,
					"finish_reason":"tool_calls",
					"message":{
						"role":"assistant",
						"reasoning_content":"先校验工具参数",
						"content":[{"type":"text","text":"准备执行"},{"type":"text","text":"三个工具"}],
						"tool_calls":[
							{"id":"","type":"function","function":{"name":"tool_null","arguments":"null"}},
							{"id":"call:0/bad.id","type":"function","function":{"name":"tool_double","arguments":"\"{\\\"city\\\":\\\"Tokyo\\\"}\""}},
							{"id":"call_dup","type":"function","function":{"name":"tool_obj","arguments":{"n":42}}},
							{"id":"call_dup","type":"function","function":{"name":"tool_broken","arguments":"{broken"}},
							{"id":"call_empty_name","type":"function","function":{"name":"  ","arguments":"{}"}}
						]
					}
				}],
				"usage":{"prompt_tokens":18,"completion_tokens":11}
			}`))
		case "length_complete":
			_, _ = w.Write([]byte(`{
				"id":"chat-r35-len-ok",
				"choices":[{
					"index":0,
					"finish_reason":"length",
					"message":{
						"role":"assistant",
						"tool_calls":[
							{"id":"call_ok","type":"function","function":{"name":"tool_ok","arguments":"{\"city\":\"Tokyo\"}"}}
						]
					}
				}]
			}`))
		case "all_invalid":
			_, _ = w.Write([]byte(`{
				"id":"chat-r35-2",
				"choices":[{
					"index":0,
					"finish_reason":"tool_calls",
					"message":{
						"role":"assistant",
						"content":"降级文本回答",
						"tool_calls":[{"id":"x","type":"function","function":{"name":"","arguments":""}}]
					}
				}]
			}`))
		case "legacy_fn":
			_, _ = w.Write([]byte(`{
				"id":"chat-r35-3",
				"choices":[{
					"index":0,
					"finish_reason":"function_call",
					"message":{
						"role":"assistant",
						"function_call":{"name":"legacy_sum","arguments":"{\"x\":7}"}
					}
				}]
			}`))
		case "error_code":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"message":"maximum context length is 4096 tokens, however you requested 8192 tokens"}}`))
		}
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-r35-u", upstream.URL, "org/r35-model", "openai-chat", "live", "", "", false)

	callUnary := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"org/r35-model","max_tokens":128,"messages":[{"role":"user","content":"go"}]}`))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 场景 1：混合异常工具调用
	rec := callUnary()
	if rec.Code != http.StatusOK {
		t.Fatalf("非流式混合工具应返 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if strings.Contains(rec.Body.String(), `"input":null`) {
		t.Fatalf("严禁向克劳德客户端返回 input:null: %s", rec.Body.String())
	}
	var resp map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("响应不是合法 JSON: %v", err)
	}
	if resp["stop_reason"] != "tool_use" {
		t.Fatalf("产出有效工具调用时必须返 tool_use，实际 %v", resp["stop_reason"])
	}
	blocks := resp["content"].([]any)
	// 1 thinking + 1 text + 4 valid tool_use（空名工具已过滤）
	if len(blocks) != 6 {
		t.Fatalf("预期 6 个内容块（1 思考 + 1 文本 + 4 工具），实际 %d: %+v", len(blocks), blocks)
	}
	thinkBlk := blocks[0].(map[string]any)
	if _, hasSig := thinkBlk["signature"]; !hasSig {
		t.Fatalf("非流式 thinking 块缺少 signature 字段: %+v", thinkBlk)
	}
	if textBlk := blocks[1].(map[string]any); textBlk["text"] != "准备执行\n三个工具" {
		t.Fatalf("数组型正文未正确提取: %+v", textBlk)
	}
	seenIDs := make(map[string]struct{})
	for _, rawBlk := range blocks[2:] {
		tb := rawBlk.(map[string]any)
		id := tb["id"].(string)
		if id == "" || !anthropicToolIDPattern.MatchString(id) {
			t.Fatalf("非流式工具编号不合法: %q", id)
		}
		if _, dup := seenIDs[id]; dup {
			t.Fatalf("非流式工具编号未去重: %q", id)
		}
		seenIDs[id] = struct{}{}
		if _, ok := tb["input"].(map[string]any); !ok {
			t.Fatalf("工具 %s 的 input 不是对象: %+v", tb["name"], tb["input"])
		}
	}
	if blocks[3].(map[string]any)["input"].(map[string]any)["city"] != "Tokyo" {
		t.Fatalf("双编码 JSON 参数未正确解包: %+v", blocks[3])
	}
	if blocks[4].(map[string]any)["input"].(map[string]any)["n"].(float64) != 42 {
		t.Fatalf("对象型直出参数丢失: %+v", blocks[4])
	}

	// 场景 1b：全部工具参数完整合法时，即使上游 finish_reason=length 仍返回 tool_use。
	mode = "length_complete"
	recLenOK := callUnary()
	var respLenOK map[string]any
	_ = json.Unmarshal(recLenOK.Body.Bytes(), &respLenOK)
	if respLenOK["stop_reason"] != "tool_use" {
		t.Fatalf("全部工具参数完整时即使上游 finish_reason=length 也应返 tool_use，实际 %v", respLenOK["stop_reason"])
	}

	// 场景 2：全无效工具项时绝不返回 stop_reason=tool_use
	mode = "all_invalid"
	rec2 := callUnary()
	var resp2 map[string]any
	_ = json.Unmarshal(rec2.Body.Bytes(), &resp2)
	if resp2["stop_reason"] != "end_turn" {
		t.Fatalf("无有效工具块时不应返回 tool_use，实际 %v", resp2["stop_reason"])
	}
	if strings.Contains(rec2.Body.String(), `"type":"tool_use"`) {
		t.Fatalf("空名工具项不应产出 tool_use 块: %s", rec2.Body.String())
	}

	// 场景 3：兼容旧式 function_call
	mode = "legacy_fn"
	rec3 := callUnary()
	var resp3 map[string]any
	_ = json.Unmarshal(rec3.Body.Bytes(), &resp3)
	if resp3["stop_reason"] != "tool_use" || !strings.Contains(rec3.Body.String(), `"name":"legacy_sum"`) {
		t.Fatalf("旧式 function_call 未正确转译为 tool_use: %s", rec3.Body.String())
	}

	// 场景 4：透传上游分类错误码（P1-8）
	mode = "error_code"
	rec4 := callUnary()
	if rec4.Code != http.StatusBadRequest {
		t.Fatalf("预期 400，实际 %d body=%s", rec4.Code, rec4.Body.String())
	}
	var errResp map[string]any
	_ = json.Unmarshal(rec4.Body.Bytes(), &errResp)
	errObj := errResp["error"].(map[string]any)
	if errObj["code"] != "context_length_exceeded" {
		t.Fatalf("未通过 writeAnthropicErrorWithCode 透传 error.code: %s", rec4.Body.String())
	}
}

func TestR35AnthropicStreamToolStateMachineHardening(t *testing.T) {
	runStreamCase := func(t *testing.T, frames []string) verifiedAnthropicStream {
		t.Helper()
		var sse strings.Builder
		for _, f := range frames {
			sse.WriteString("data: " + f + "\n\n")
		}
		sse.WriteString("data: [DONE]\n\n")
		w, err := r35Forward(t, true, sse.String(), "never")
		if err != nil {
			t.Fatalf("流式转译返回错误: %v body=%s", err, w.Body.String())
		}
		return parseAndVerifyAnthropicSSE(t, w.Body.String())
	}

	t.Run("多工具复用index0换新id并清洗非法字符", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call:1/a","function":{"name":"read_file","arguments":"{\"path\":\"a.go\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call:2/b","function":{"name":"read_file","arguments":"{\"path\":\"b.go\"}"}}]},"finish_reason":"tool_calls"}]}`,
		})
		if len(res.blocks) != 2 || res.stopReason != "tool_use" {
			t.Fatalf("复用 index:0 换新 id 未拆分为 2 个工具块: len=%d stop=%s", len(res.blocks), res.stopReason)
		}
		if res.blocks[0].id != "call_1_a" || res.blocks[1].id != "call_2_b" {
			t.Fatalf("非法工具编号未清洗: %q / %q", res.blocks[0].id, res.blocks[1].id)
		}
		if res.blocks[0].jsonArgs.String() != `{"path":"a.go"}` || res.blocks[1].jsonArgs.String() != `{"path":"b.go"}` {
			t.Fatalf("工具参数发生串写: %q / %q", res.blocks[0].jsonArgs.String(), res.blocks[1].jsonArgs.String())
		}
	})

	t.Run("跳号index后接缺失index新工具绝不撞槽", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":2,"id":"call_first","function":{"name":"first","arguments":"{\"v\":1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"id":"call_second","function":{"name":"second","arguments":"{\"v\":2}"}}]},"finish_reason":"tool_calls"}]}`,
		})
		if len(res.blocks) != 2 || res.blocks[0].name != "first" || res.blocks[1].name != "second" {
			t.Fatalf("跳号后缺 index 工具发生撞槽: %+v", res.blocks)
		}
	})

	t.Run("延迟开块兼容id与name分帧到达且过滤全程无名脏块", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_delayed","type":"function","function":{"name":"","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read_file","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"path\":\"main.go\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_ghost","function":{"name":"","arguments":""}}]},"finish_reason":"tool_calls"}]}`,
		})
		if len(res.blocks) != 1 || res.blocks[0].name != "read_file" || res.blocks[0].jsonArgs.String() != `{"path":"main.go"}` {
			t.Fatalf("延迟开块或空名脏块过滤失败: %+v", res.blocks)
		}
	})

	t.Run("无参工具全程空arguments自动补发合法空对象", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_t1","function":{"name":"get_time","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_t2","function":{"name":"get_date","arguments":""}}]},"finish_reason":"tool_calls"}]}`,
		})
		if len(res.blocks) != 2 || res.blocks[0].jsonArgs.String() != "{}" || res.blocks[1].jsonArgs.String() != "{}" {
			t.Fatalf("无参工具未补发合法空对象分片: %+v", res.blocks)
		}
	})

	t.Run("有效工具后尾帧finish_reason=length不覆写为max_tokens", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_ok","function":{"name":"run_cmd","arguments":"{\"cmd\":\"ls\"}"}}]}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"length"}]}`,
		})
		if res.stopReason != "tool_use" || len(res.blocks) != 1 {
			t.Fatalf("有效工具被尾帧 length 覆写: stop=%s blocks=%d", res.stopReason, len(res.blocks))
		}
	})

	t.Run("全空tool_calls帧绝不误报stop_reason=tool_use", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"content":"普通回答"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"","arguments":""}}]},"finish_reason":"tool_calls"}]}`,
		})
		if res.stopReason != "end_turn" || len(res.blocks) != 1 || res.blocks[0].kind != "text" {
			t.Fatalf("全空 tool_calls 误报了 tool_use: stop=%s blocks=%+v", res.stopReason, res.blocks)
		}
	})

	t.Run("工具完成后夹文本再重发同id头帧不产生重复幽灵块", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_once","function":{"name":"write_file","arguments":"{\"path\":\"a.txt\"}"}}]}}]}`,
			`{"choices":[{"delta":{"content":"\n"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_once","function":{"name":"write_file","arguments":""}}]},"finish_reason":"tool_calls"}]}`,
		})
		toolCount := 0
		for _, blk := range res.blocks {
			if blk.kind == "tool_use" {
				toolCount++
			}
		}
		if toolCount != 1 {
			t.Fatalf("闭合后重发头帧导致重复幽灵工具块: toolCount=%d blocks=%+v", toolCount, res.blocks)
		}
	})

	t.Run("超过1MiB大参数工具完成后流式输出超1MiB长文本绝不502", func(t *testing.T) {
		bigVal := strings.Repeat("x", 1200*1024)
		chunk1, _ := json.Marshal(map[string]any{
			"choices": []any{map[string]any{
				"delta": map[string]any{
					"tool_calls": []any{map[string]any{
						"index": 0, "id": "call_bigwrite",
						"function": map[string]any{"name": "write_file", "arguments": `{"content":"` + bigVal + `"}`},
					}},
				},
			}},
		})
		frames := []string{string(chunk1)}
		for range 20 {
			tc, _ := json.Marshal(map[string]any{
				"choices": []any{map[string]any{"delta": map[string]any{"content": strings.Repeat("文", 25000)}}},
			})
			frames = append(frames, string(tc))
		}
		res := runStreamCase(t, frames)
		if len(res.blocks) != 2 || res.blocks[0].kind != "tool_use" || res.blocks[1].kind != "text" || res.stopReason != "tool_use" {
			t.Fatalf("超大参数工具后长文本流式转发异常: len=%d stop=%s", len(res.blocks), res.stopReason)
		}
	})

	t.Run("并行交错多工具严格单活块串行闭合不串写", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_w","function":{"name":"get_weather","arguments":"{\"city\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_t","function":{"name":"get_time","arguments":"{\"tz\":"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"\"Shanghai\"}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"function":{"arguments":"\"Asia/Shanghai\"}"}}]},"finish_reason":"tool_calls"}]}`,
		})
		if len(res.blocks) != 2 {
			t.Fatalf("预期 2 个工具块，实际 %d", len(res.blocks))
		}
		if res.blocks[0].jsonArgs.String() != `{"city":"Shanghai"}` || res.blocks[1].jsonArgs.String() != `{"tz":"Asia/Shanghai"}` {
			t.Fatalf("并行交错工具参数异常: %q / %q", res.blocks[0].jsonArgs.String(), res.blocks[1].jsonArgs.String())
		}
	})

	t.Run("思考signature与旧式function_call对象参数及尾帧精确零用量", func(t *testing.T) {
		res := runStreamCase(t, []string{
			`{"choices":[{"delta":{"reasoning_content":"先分析"}}]}`,
			`{"choices":[{"delta":{"function_call":{"name":"calc","arguments":{"a":1,"b":2}}},"finish_reason":"function_call"}]}`,
			`{"choices":[],"usage":{"prompt_tokens":123,"completion_tokens":0}}`,
		})
		if len(res.blocks) != 2 || res.blocks[0].kind != "thinking" || !res.blocks[0].hasSig {
			t.Fatalf("thinking 块缺少 signature 字段: %+v", res.blocks)
		}
		if res.blocks[1].kind != "tool_use" || res.blocks[1].name != "calc" || res.stopReason != "tool_use" {
			t.Fatalf("旧式 function_call 与对象参数流式转译失败: %+v stop=%s", res.blocks, res.stopReason)
		}
		if !res.hasUsage || res.inTokens != 123 || res.outTokens != 0 {
			t.Fatalf("尾帧真实用量未同步或精确零被估算覆盖: has=%v in=%d out=%d", res.hasUsage, res.inTokens, res.outTokens)
		}
	})
}

func TestR35AnthropicL1StrictValidationErrors(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	upstreamHits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamHits++
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"已通过"}}]}`))
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-l1", upstream.URL, "org/l1-model", "openai-chat", "live", "", "", false)

	post := func(body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// stream: null 必须视为 false 正常放行。
	recNullStream := post(`{"model":"org/l1-model","stream":null,"messages":[{"role":"user","content":"hi"}]}`)
	if recNullStream.Code != http.StatusOK || upstreamHits != 1 {
		t.Fatalf("stream:null 应按 false 正常放行，实际 code=%d hits=%d body=%s", recNullStream.Code, upstreamHits, recNullStream.Body.String())
	}

	// 各类非法请求均须在网关本地拦截返回 400 及精确中文错误码，绝不触达上游。
	invalidCases := []struct {
		name     string
		body     string
		wantCode string
	}{
		{"stream为字符串", `{"model":"org/l1-model","stream":"true","messages":[{"role":"user","content":"hi"}]}`, "invalid_request"},
		{"stream为数字", `{"model":"org/l1-model","stream":1,"messages":[{"role":"user","content":"hi"}]}`, "invalid_request"},
		{"无工具传tool_choice=any", `{"model":"org/l1-model","tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`, "invalid_tool_choice"},
		{"空工具数组传tool_choice=any", `{"model":"org/l1-model","tools":[],"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`, "invalid_tool_choice"},
		{"仅托管工具被过滤后传tool_choice=any", `{"model":"org/l1-model","tools":[{"type":"web_search_20250305","name":"web_search"}],"tool_choice":{"type":"any"},"messages":[{"role":"user","content":"hi"}]}`, "invalid_tool_choice"},
		{"无工具传tool_choice=tool", `{"model":"org/l1-model","tool_choice":{"type":"tool","name":"read_file"},"messages":[{"role":"user","content":"hi"}]}`, "invalid_tool_choice"},
		{"tool_choice=tool缺函数名", `{"model":"org/l1-model","tools":[{"name":"read_file"}],"tool_choice":{"type":"tool","name":"   "},"messages":[{"role":"user","content":"hi"}]}`, "invalid_tool_choice"},
		{"tool_choice=tool未声明函数", `{"model":"org/l1-model","tools":[{"name":"read_file"}],"tool_choice":{"type":"tool","name":"unknown_fn"},"messages":[{"role":"user","content":"hi"}]}`, "invalid_tool_choice"},
		{"tool_choice.type非法值", `{"model":"org/l1-model","tools":[{"name":"read_file"}],"tool_choice":{"type":"required"},"messages":[{"role":"user","content":"hi"}]}`, "invalid_tool_choice"},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			before := upstreamHits
			rec := post(tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("预期 HTTP 400，实际 %d body=%s", rec.Code, rec.Body.String())
			}
			if upstreamHits != before {
				t.Fatalf("非法请求不应转发至上游，hits 从 %d 增至 %d", before, upstreamHits)
			}
			var resp map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
				t.Fatalf("错误响应不是合法 JSON: %v", err)
			}
			errObj := resp["error"].(map[string]any)
			if errObj["code"] != tc.wantCode || errObj["type"] != "invalid_request_error" {
				t.Fatalf("错误码或类型不匹配: wantCode=%s got=%+v", tc.wantCode, errObj)
			}
		})
	}
}

func TestR35AnthropicL2ToolChoiceNoneNoEmptyHole(t *testing.T) {
	// 1. 历史不含工具交互：直接剥离 tools / tool_choice / parallel_tool_calls。
	resNoHist, err := translateAnthropicRequest(map[string]any{
		"model":       "Qwen/Qwen3-32B",
		"tools":       []any{map[string]any{"name": "get_weather", "input_schema": map[string]any{"type": "object"}}},
		"tool_choice": map[string]any{"type": "none"},
		"messages":    []any{map[string]any{"role": "user", "content": "用一句话介绍你自己"}},
	}, false, false)
	if err != nil {
		t.Fatalf("合法 tool_choice=none 不应报错: %v", err)
	}
	if _, hasTools := resNoHist.payload["tools"]; hasTools {
		t.Fatalf("无工具历史时应移除 tools: %+v", resNoHist.payload["tools"])
	}
	if _, hasTC := resNoHist.payload["tool_choice"]; hasTC {
		t.Fatalf("无工具历史时应移除 tool_choice: %+v", resNoHist.payload["tool_choice"])
	}

	// 2. 历史含工具交互：保留 tools 与 tool_choice=none，并附加克制系统提示。
	resWithHist, err := translateAnthropicRequest(map[string]any{
		"model":       "Qwen/Qwen3-32B",
		"system":      "你是资深工程师",
		"tools":       []any{map[string]any{"name": "get_weather", "input_schema": map[string]any{"type": "object"}}},
		"tool_choice": map[string]any{"type": "none"},
		"messages": []any{
			map[string]any{"role": "user", "content": "查北京天气"},
			map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "call_1", "name": "get_weather", "input": map[string]any{}}}},
			map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "call_1", "content": "晴 24C"}}},
		},
	}, false, false)
	if err != nil {
		t.Fatalf("含工具历史 tool_choice=none 不应报错: %v", err)
	}
	if resWithHist.payload["tool_choice"] != "none" || resWithHist.payload["tools"] == nil {
		t.Fatalf("含工具历史时应保留 tools 与 tool_choice=none: %+v", resWithHist.payload)
	}
	sysMsg := resWithHist.payload["messages"].([]any)[0].(map[string]any)
	if sysMsg["role"] != "system" || !strings.Contains(sysMsg["content"].(string), "禁止调用任何工具") {
		t.Fatalf("含工具历史时未附加禁止调用工具系统提示: %+v", sysMsg)
	}
}

func TestR35AnthropicL4WhitelistAndLengthTruncation(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	mode := "unary_ghost"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch mode {
		case "unary_ghost":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"u1","choices":[{"index":0,"finish_reason":"tool_calls","message":{"role":"assistant","content":"已处理","tool_calls":[{"id":"c1","type":"function","function":{"name":"write","arguments":"{}"}},{"id":"c2","type":"function","function":{"name":"f","arguments":"{}"}}]}}]}`))
		case "stream_ghost":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"cg","function":{"name":"write","arguments":"{\"a\":1}"}}]}}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: "+`{"choices":[{"delta":{"content":"普通回复"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
		case "stream_length_partial":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"cp","function":{"name":"read_file","arguments":"{\"path\":\"a.go"}}]}}]}`+"\n\n")
			_, _ = io.WriteString(w, "data: "+`{"choices":[{"delta":{},"finish_reason":"length"}]}`+"\n\ndata: [DONE]\n\n")
		case "stream_length_empty":
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"ce","function":{"name":"read_file","arguments":""}}]},"finish_reason":"length"}]}`+"\n\ndata: [DONE]\n\n")
		}
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-l4", upstream.URL, "org/l4-model", "openai-chat", "live", "", "", false)

	callAPI := func(stream bool) *httptest.ResponseRecorder {
		reqBody := `{"model":"org/l4-model","stream":false,"tools":[{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}],"messages":[{"role":"user","content":"go"}]}`
		if stream {
			reqBody = strings.Replace(reqBody, `"stream":false`, `"stream":true`, 1)
		}
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody))
		req.Header.Set("x-api-key", apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 非流式过滤未声明幽灵工具，且无有效工具剩余时不再误返 tool_use。
	mode = "unary_ghost"
	rec1 := callAPI(false)
	var resp1 map[string]any
	_ = json.Unmarshal(rec1.Body.Bytes(), &resp1)
	if resp1["stop_reason"] != "end_turn" || strings.Contains(rec1.Body.String(), `"type":"tool_use"`) {
		t.Fatalf("非流式未过滤幽灵工具或错判 stop_reason: %s", rec1.Body.String())
	}

	// 2. 流式静默丢弃白名单外幽灵工具，正常透出后续文本且 stop_reason=end_turn。
	mode = "stream_ghost"
	rec2 := callAPI(true)
	res2 := parseAndVerifyAnthropicSSE(t, rec2.Body.String())
	if len(res2.blocks) != 1 || res2.blocks[0].kind != "text" || res2.stopReason != "end_turn" {
		t.Fatalf("流式幽灵工具未静默丢弃: blocks=%+v stop=%s", res2.blocks, res2.stopReason)
	}

	// 3. 流式 length 截断且工具参数未闭合：绝不补 "{}"，stop_reason 必须为 max_tokens。
	mode = "stream_length_partial"
	rec3 := callAPI(true)
	res3 := parseAndVerifyAnthropicSSE(t, rec3.Body.String())
	if res3.stopReason != "max_tokens" {
		t.Fatalf("未闭合截断工具不应覆写 stop_reason 为 tool_use，实际 %s", res3.stopReason)
	}
	if strings.Contains(rec3.Body.String(), `"partial_json":"{}"`) {
		t.Fatalf("length 截断残缺工具严禁伪造补发 {}: %s", rec3.Body.String())
	}

	// 4. 流式 length 截断且仅收到空参数工具名：直接丢弃不开块，stop_reason=max_tokens。
	mode = "stream_length_empty"
	rec4 := callAPI(true)
	res4 := parseAndVerifyAnthropicSSE(t, rec4.Body.String())
	if len(res4.blocks) != 0 || res4.stopReason != "max_tokens" {
		t.Fatalf("length 截断空参数工具应丢弃且返 max_tokens: blocks=%d stop=%s", len(res4.blocks), res4.stopReason)
	}
}

func TestR35AnthropicL5SchemaRefInlineAndUnwrap(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	var capturedUpstream map[string]any
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &capturedUpstream)
		w.Header().Set("Content-Type", "application/json")
		// 上游将嵌套对象 config 与数组 tags 误编码为字符串。
		_, _ = w.Write([]byte(`{
			"id":"l5-1",
			"choices":[{
				"index":0,
				"finish_reason":"tool_calls",
				"message":{
					"role":"assistant",
					"tool_calls":[{
						"id":"call_l5",
						"type":"function",
						"function":{
							"name":"deploy_app",
							"arguments":"{\"config\":\"{\\\"replicas\\\":3,\\\"canary\\\":true}\",\"tags\":\"[\\\"prod\\\",\\\"v35\\\"]\"}"
						}
					}]
				}
			}]
		}`))
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-l5", upstream.URL, "org/l5-model", "openai-chat", "live", "", "", false)

	reqBody := `{
		"model":"org/l5-model",
		"tools":[{
			"name":"deploy_app",
			"input_schema":{
				"type":"object",
				"$defs":{
					"DeployCfg":{
						"type":"object",
						"properties":{"replicas":{"type":"integer"},"canary":{"type":"boolean"}}
					}
				},
				"properties":{
					"config":{"$ref":"#/$defs/DeployCfg"},
					"tags":{"type":"array","items":{"type":"string"}}
				}
			}
		}],
		"messages":[{"role":"user","content":"部署应用"}]
	}`
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(reqBody))
	req.Header.Set("x-api-key", apiKey)
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("L5 请求失败: code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 1. 验证发往上游的 schema 已展开 $ref。
	upToolsBytes, _ := json.Marshal(capturedUpstream["tools"])
	if strings.Contains(string(upToolsBytes), `"$ref"`) {
		t.Fatalf("工具参数中的局部 $ref 未内联展开: %s", upToolsBytes)
	}
	if !strings.Contains(string(upToolsBytes), `"replicas"`) {
		t.Fatalf("展开后的 schema 缺少 DeployCfg 属性: %s", upToolsBytes)
	}

	// 2. 验证非流式响应已自动解包字符串化的嵌套对象与数组。
	var resp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &resp)
	toolBlk := resp["content"].([]any)[0].(map[string]any)
	inp := toolBlk["input"].(map[string]any)
	cfgObj, okCfg := inp["config"].(map[string]any)
	if !okCfg || cfgObj["replicas"].(float64) != 3 || cfgObj["canary"] != true {
		t.Fatalf("字符串化嵌套对象 config 未自动解包: %+v", inp)
	}
	tagsArr, okTags := inp["tags"].([]any)
	if !okTags || len(tagsArr) != 2 || tagsArr[0] != "prod" {
		t.Fatalf("字符串化数组字段 tags 未自动解包: %+v", inp)
	}
}

func TestR35AnthropicL6ZeroParamSanitizationAndDSML(t *testing.T) {
	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	mode := "unary"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		if mode == "unary" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"id":"l6-u",
				"choices":[{
					"index":0,
					"finish_reason":"tool_calls",
					"message":{
						"role":"assistant",
						"tool_calls":[
							{"id":"c1","type":"function","function":{"name":"get_time","arguments":"{\"get_time\":\"<｜DSML｜invoke>\"}"}},
							{"id":"c2","type":"function","function":{"name":"strict_ping","arguments":"{\"unexpected\":123}"}}
						]
					}
				}]
			}`))
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, frame := range []map[string]any{
			{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "cs1", "function": map[string]any{"name": "get_time", "arguments": `{"get_time":"<｜DSML｜`}}}}}}},
			{"choices": []any{map[string]any{"delta": map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": `bad>"}`}}}}}}},
			{"choices": []any{map[string]any{"finish_reason": "tool_calls", "delta": map[string]any{"tool_calls": []any{map[string]any{"index": 1, "id": "cs2", "function": map[string]any{"name": "strict_ping", "arguments": `{"extra":"<|DSML|x>"}`}}}}}}},
		} {
			b, _ := json.Marshal(frame)
			_, _ = io.WriteString(w, "data: "+string(b)+"\n\n")
		}
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer upstream.Close()
	seedR29NodeAndDep(t, svc, "node-l6", upstream.URL, "org/l6-model", "openai-chat", "live", "", "", false)

	reqTemplate := `{
		"model":"org/l6-model",
		"stream":%v,
		"tools":[
			{"name":"get_time","input_schema":{"type":"object","properties":{}}},
			{"name":"strict_ping","input_schema":{"type":"object","properties":{},"additionalProperties":false}}
		],
		"tool_choice":{"type":"any"},
		"messages":[{"role":"user","content":"查时间"}]
	}`

	// 1. 非流式：同名垃圾键、DSML 标签与 additionalProperties=false 多余键全部归一为 {}。
	reqU := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(strings.Replace(reqTemplate, "%v", "false", 1)))
	reqU.Header.Set("x-api-key", apiKey)
	recU := httptest.NewRecorder()
	router.ServeHTTP(recU, reqU)
	if recU.Code != http.StatusOK {
		t.Fatalf("L6 非流式失败: code=%d body=%s", recU.Code, recU.Body.String())
	}
	var respU map[string]any
	_ = json.Unmarshal(recU.Body.Bytes(), &respU)
	for _, rawBlk := range respU["content"].([]any) {
		inp := rawBlk.(map[string]any)["input"].(map[string]any)
		if len(inp) != 0 {
			t.Fatalf("零参数工具非流式未清洗为空对象: %+v", rawBlk)
		}
	}

	// 2. 流式：严格无参工具延迟清洗，不向客户端泄漏 DSML 或同名垃圾键，统一输出干净 {}。
	mode = "stream"
	reqS := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(strings.Replace(reqTemplate, "%v", "true", 1)))
	reqS.Header.Set("x-api-key", apiKey)
	recS := httptest.NewRecorder()
	router.ServeHTTP(recS, reqS)
	if recS.Code != http.StatusOK {
		t.Fatalf("L6 流式失败: code=%d body=%s", recS.Code, recS.Body.String())
	}
	if strings.Contains(recS.Body.String(), "DSML") {
		t.Fatalf("流式响应泄漏了内部 DSML 标签: %s", recS.Body.String())
	}
	resS := parseAndVerifyAnthropicSSE(t, recS.Body.String())
	if len(resS.blocks) != 2 || resS.blocks[0].jsonArgs.String() != "{}" || resS.blocks[1].jsonArgs.String() != "{}" {
		t.Fatalf("流式零参数工具未全部输出干净 {}: %+v", resS.blocks)
	}
}

func TestR35AnthropicL7ToolResultImageFallbackRetry(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "非流式"
		if stream {
			name = "流式"
		}
		t.Run(name+"纯文本上游拒图400自动降级文本占位重试且不熔断", func(t *testing.T) {
			svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
			attempts := 0
			var secondBody string
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				attempts++
				raw, _ := io.ReadAll(r.Body)
				bodyStr := string(raw)
				if strings.Contains(bodyStr, `"image_url"`) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"message":"At most 0 image(s) may be provided in one request."}}`))
					return
				}
				secondBody = bodyStr
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = io.WriteString(w, "data: "+`{"choices":[{"delta":{"content":"已按文本降级继续完成"},"finish_reason":"stop"}]}`+"\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"ok-fb","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"已按文本降级继续完成"}}]}`))
			}))
			defer upstream.Close()
			seedR29NodeAndDep(t, svc, "node-l7", upstream.URL, "org/text-only-model", "openai-chat", "live", "", "", false)

			reqPayload := map[string]any{
				"model":  "org/text-only-model",
				"stream": stream,
				"messages": []any{
					map[string]any{"role": "user", "content": "截个屏"},
					map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "call_shot", "name": "screenshot", "input": map[string]any{}}}},
					map[string]any{
						"role": "user",
						"content": []any{
							map[string]any{
								"type":        "tool_result",
								"tool_use_id": "call_shot",
								"content": []any{
									map[string]any{"type": "text", "text": "截图完成"},
									map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": "image/png", "data": "AQID"}},
								},
							},
						},
					},
				},
			}
			rawReq, _ := json.Marshal(reqPayload)
			req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(string(rawReq)))
			req.Header.Set("x-api-key", apiKey)
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)

			if rec.Code != http.StatusOK || attempts != 2 {
				t.Fatalf("预期自动降级重试 1 次后返 200，实际 code=%d attempts=%d body=%s", rec.Code, attempts, rec.Body.String())
			}
			if !strings.Contains(secondBody, "已自动降级为文本占位继续执行") || strings.Contains(secondBody, `"image_url"`) {
				t.Fatalf("降级重试载荷未移除图片或缺少中文降级占位: %s", secondBody)
			}
			if !strings.Contains(rec.Body.String(), "已按文本降级继续完成") {
				t.Fatalf("降级重试响应正文异常: %s", rec.Body.String())
			}
			if svc.IsCircuitOpen("node-l7") {
				t.Fatal("纯文本模型拒图降级重试成功，绝不应计入节点熔断")
			}
		})
	}
}

func TestR35AnthropicL9ToolDedupAndThinkingSignatureDelta(t *testing.T) {
	// 1. 工具定义同名去重（按裁剪后名称，后者覆盖前者且保留原顺序）。
	res, err := translateAnthropicRequest(map[string]any{
		"model": "Qwen/Qwen3-32B",
		"tools": []any{
			map[string]any{"name": "alpha", "description": "旧alpha", "input_schema": map[string]any{"type": "object", "properties": map[string]any{"old": map[string]any{"type": "string"}}}},
			map[string]any{"name": "beta", "description": "唯一beta", "input_schema": map[string]any{"type": "object"}},
			map[string]any{"name": " alpha ", "description": "新alpha", "input_schema": map[string]any{"type": "object", "properties": map[string]any{"new": map[string]any{"type": "integer"}}}},
		},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}},
	}, false, false)
	if err != nil {
		t.Fatalf("同名去重不应报错: %v", err)
	}
	oaiTools := res.payload["tools"].([]any)
	if len(oaiTools) != 2 {
		t.Fatalf("同名去重后应剩 2 个工具，实际 %d: %+v", len(oaiTools), oaiTools)
	}
	fn0 := oaiTools[0].(map[string]any)["function"].(map[string]any)
	fn1 := oaiTools[1].(map[string]any)["function"].(map[string]any)
	if fn0["name"] != "alpha" || fn0["description"] != "新alpha" || fn1["name"] != "beta" {
		t.Fatalf("同名去重未按后者覆盖前者保序: fn0=%+v fn1=%+v", fn0, fn1)
	}

	// 2. 流式 thinking 块闭合前必补发 signature_delta。
	sse := "data: " + `{"choices":[{"delta":{"reasoning_content":"深度推理中"}}]}` + "\n\n" +
		"data: " + `{"choices":[{"delta":{"content":"最终结论"},"finish_reason":"stop"}]}` + "\n\n" +
		"data: [DONE]\n\n"
	w, fErr := r35Forward(t, true, sse, "never")
	if fErr != nil {
		t.Fatalf("流式思考转译失败: %v", fErr)
	}
	parsed := parseAndVerifyAnthropicSSE(t, w.Body.String())
	if len(parsed.blocks) != 2 || parsed.blocks[0].kind != "thinking" || parsed.blocks[0].sigDeltas != 1 {
		t.Fatalf("流式 thinking 块未精确补发 1 帧 signature_delta: %+v", parsed.blocks)
	}
}
