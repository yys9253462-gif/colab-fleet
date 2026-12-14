// 包 gateway 的 OpenAI 兼容协议工具定义、多轮工具历史及非流式/流式工具调用响应规范化实现。
package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"regexp"
	"sort"
	"strings"

	"github.com/google/uuid"
)

const maxStreamToolTagBufferBytes = 256 * 1024

// chatToolPolicy 记录单次 OpenAI 对话请求归一化后的工具调用策略与白名单。
type chatToolPolicy struct {
	hasTools               bool
	allowFallbackTextParse bool
	allowedNames           map[string]struct{}
	toolChoiceMode         string // auto / none / required / named / ""
	forcedToolName         string
	forcedAnyTool          bool
}

// marshalJSONNoEscape 序列化 JSON 且不转义尖括号与与号，保证工具参数与流式片段与上游一致。
func marshalJSONNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n")), nil
}

func newToolCallID() string {
	return "call_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
}

// validateChatRequestBase 在路由前校验 OpenAI 对话请求的基础必填字段与 stream 类型。
func validateChatRequestBase(payload map[string]any) (isStream bool, errCode, errMsg string) {
	rawMsgs, ok := payload["messages"].([]any)
	if !ok || len(rawMsgs) == 0 {
		return false, "missing_messages", "缺少必填字段 messages 或消息列表为空"
	}
	if rawStream, exists := payload["stream"]; exists && rawStream != nil {
		b, ok := rawStream.(bool)
		if !ok {
			return false, "invalid_stream", "字段 stream 必须为布尔类型"
		}
		isStream = b
	}
	return isStream, "", ""
}

// hasForcedToolChoice 判断请求载荷是否显式要求强制调用工具（required 或具名函数）。
func hasForcedToolChoice(payload map[string]any) bool {
	return extractChatToolPolicy(payload).forcedAnyTool
}

// extractChatToolPolicy 从已归一化或原始对话请求载荷中提取只读工具策略与允许函数白名单。
func extractChatToolPolicy(payload map[string]any) chatToolPolicy {
	policy := chatToolPolicy{allowedNames: make(map[string]struct{})}
	if payload == nil {
		return policy
	}
	if rawTools, ok := payload["tools"].([]any); ok && len(rawTools) > 0 {
		for _, item := range rawTools {
			tm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			var fnName string
			if fn, ok := tm["function"].(map[string]any); ok {
				fnName = strings.TrimSpace(asString(fn["name"]))
			} else {
				fnName = strings.TrimSpace(asString(tm["name"]))
			}
			if fnName != "" {
				policy.allowedNames[fnName] = struct{}{}
			}
		}
		if len(rawTools) > 0 {
			policy.hasTools = true
		}
	}
	if tc, exists := payload["tool_choice"]; exists && tc != nil {
		switch v := tc.(type) {
		case string:
			low := strings.ToLower(strings.TrimSpace(v))
			switch low {
			case "auto", "none":
				policy.toolChoiceMode = low
			case "required", "any":
				policy.toolChoiceMode = "required"
				policy.forcedAnyTool = true
			}
		case map[string]any:
			typ := strings.ToLower(strings.TrimSpace(asString(v["type"])))
			switch typ {
			case "auto", "none":
				policy.toolChoiceMode = typ
			case "required", "any":
				policy.toolChoiceMode = "required"
				policy.forcedAnyTool = true
			default:
				var fnName string
				if fn, ok := v["function"].(map[string]any); ok {
					fnName = strings.TrimSpace(asString(fn["name"]))
				}
				if fnName == "" {
					fnName = strings.TrimSpace(asString(v["name"]))
				}
				if fnName != "" {
					policy.toolChoiceMode = "named"
					policy.forcedToolName = fnName
					policy.forcedAnyTool = true
				}
			}
		}
	}
	policy.allowFallbackTextParse = policy.hasTools && policy.toolChoiceMode != "none" && len(policy.allowedNames) > 0
	return policy
}

// firstDeclaredToolName 返回请求 tools 列表中首个已声明的函数名（供离线演练模式强制工具调用回显使用）。
func firstDeclaredToolName(payload map[string]any) string {
	rawTools, ok := payload["tools"].([]any)
	if !ok {
		return ""
	}
	for _, item := range rawTools {
		tm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if fn, ok := tm["function"].(map[string]any); ok {
			if name := strings.TrimSpace(asString(fn["name"])); name != "" {
				return name
			}
		}
		if name := strings.TrimSpace(asString(tm["name"])); name != "" {
			return name
		}
	}
	return ""
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func cloneMapShallow(src map[string]any) map[string]any {
	dst := make(map[string]any, len(src))
	maps.Copy(dst, src)
	return dst
}

// prepareChatRequestPayload 对 OpenAI 对话请求副本执行工具定义、选择策略及多轮历史归一化，不修改调用方原对象。
func prepareChatRequestPayload(orig map[string]any) (map[string]any, chatToolPolicy, string, string) {
	out := cloneShallowMap(orig)
	policy := chatToolPolicy{allowedNames: make(map[string]struct{})}

	if raw, exists := out["stream"]; exists && raw == nil {
		delete(out, "stream")
	}

	// 清理显式 null 的工具相关字段，避免严格 C++ / Pydantic 上游按类型错误拒收。
	for _, k := range []string{"tools", "tool_choice", "parallel_tool_calls", "functions", "function_call"} {
		if raw, exists := out[k]; exists && raw == nil {
			delete(out, k)
		}
	}

	// 若未传 tools 但传了旧版 functions，自动升级为标准 tools。
	_, hasToolsKey := out["tools"]
	if !hasToolsKey {
		if rawFns, hasFns := out["functions"]; hasFns {
			fnSlice, ok := rawFns.([]any)
			if !ok {
				return nil, policy, "invalid_functions", "字段 functions 必须为数组类型"
			}
			converted := make([]any, 0, len(fnSlice))
			for _, item := range fnSlice {
				fm, ok := item.(map[string]any)
				if !ok {
					return nil, policy, "invalid_functions", "字段 functions 中的每一项必须为 JSON 对象"
				}
				converted = append(converted, map[string]any{
					"type":     "function",
					"function": cloneMapShallow(fm),
				})
			}
			out["tools"] = converted
			hasToolsKey = true
		}
	}
	delete(out, "functions")

	// 若未传 tool_choice 但传了旧版 function_call，转换为标准 tool_choice。
	if _, hasTC := out["tool_choice"]; !hasTC {
		if rawFC, hasFC := out["function_call"]; hasFC {
			switch v := rawFC.(type) {
			case string:
				low := strings.ToLower(strings.TrimSpace(v))
				switch low {
				case "auto", "none":
					out["tool_choice"] = low
				case "":
					// 忽略空串
				default:
					return nil, policy, "invalid_function_call", fmt.Sprintf("字段 function_call 取值不合法：%s", v)
				}
			case map[string]any:
				name := strings.TrimSpace(asString(v["name"]))
				if name == "" {
					return nil, policy, "invalid_function_call", "对象形态的 function_call 缺少必填函数名 name"
				}
				out["tool_choice"] = map[string]any{
					"type":     "function",
					"function": map[string]any{"name": name},
				}
			default:
				return nil, policy, "invalid_function_call", "字段 function_call 必须为字符串或包含 name 的对象"
			}
		}
	}
	delete(out, "function_call")

	// 规范化 tools 数组与工具函数定义。
	var normTools []any
	if hasToolsKey {
		rawTools, ok := out["tools"].([]any)
		if !ok {
			return nil, policy, "invalid_tools", "字段 tools 必须为数组类型"
		}
		normTools = make([]any, 0, len(rawTools))
		for i, item := range rawTools {
			tm, ok := item.(map[string]any)
			if !ok {
				return nil, policy, "invalid_tools", fmt.Sprintf("tools[%d] 必须为 JSON 对象", i)
			}
			normTool, fnName, errCode, errMsg := normalizeToolDefinition(tm, i)
			if errMsg != "" {
				return nil, policy, errCode, errMsg
			}
			if fnName != "" {
				policy.allowedNames[fnName] = struct{}{}
			}
			normTools = append(normTools, normTool)
		}
	}

	if len(normTools) == 0 {
		// 空 tools 时若显式要求必填或具名工具，直接返回可读中文 400；否则清除孤立字段避免触发上游 400。
		if rawTC, exists := out["tool_choice"]; exists {
			if tcMode, _, errCode, errMsg := normalizeToolChoiceValue(rawTC, nil); errMsg != "" {
				return nil, policy, errCode, errMsg
			} else if tcMode == "required" || tcMode == "named" {
				return nil, policy, "invalid_tool_choice", "未提供可用的工具定义（tools 为空），无法使用必填或指定函数模式的 tool_choice"
			}
		}
		delete(out, "tools")
		delete(out, "tool_choice")
		delete(out, "parallel_tool_calls")
	} else {
		out["tools"] = normTools
		policy.hasTools = true
		if rawPTC, exists := out["parallel_tool_calls"]; exists {
			if _, ok := rawPTC.(bool); !ok {
				return nil, policy, "invalid_parallel_tool_calls", "字段 parallel_tool_calls 必须为布尔类型"
			}
		}
		if rawTC, exists := out["tool_choice"]; exists {
			mode, normTC, errCode, errMsg := normalizeToolChoiceValue(rawTC, policy.allowedNames)
			if errMsg != "" {
				return nil, policy, errCode, errMsg
			}
			if normTC == nil {
				delete(out, "tool_choice")
			} else {
				out["tool_choice"] = normTC
			}
			policy.toolChoiceMode = mode
			if mode == "required" {
				policy.forcedAnyTool = true
			} else if mode == "named" {
				policy.forcedAnyTool = true
				if tcMap, ok := normTC.(map[string]any); ok {
					if fn, ok := tcMap["function"].(map[string]any); ok {
						policy.forcedToolName = strings.TrimSpace(asString(fn["name"]))
					}
				}
			}
		}
		policy.allowFallbackTextParse = policy.hasTools && policy.toolChoiceMode != "none" && len(policy.allowedNames) > 0
	}

	// 规范化多轮对话历史（兼容旧版 function 角色、补齐缺省字段、顺序对齐并自愈悬空/孤儿回执）。
	if rawMsgs, ok := out["messages"].([]any); ok {
		normMsgs, errCode, errMsg := normalizeChatHistoryMessages(rawMsgs)
		if errMsg != "" {
			return nil, policy, errCode, errMsg
		}
		out["messages"] = normMsgs
	}

	return out, policy, "", ""
}

// normalizeToolDefinition 归一化单条工具声明：补齐 type:"function"、空 parameters 对象及校验 strict 类型。
func normalizeToolDefinition(raw map[string]any, idx int) (map[string]any, string, string, string) {
	tool := cloneMapShallow(raw)
	typ := strings.ToLower(strings.TrimSpace(asString(tool["type"])))

	// 兼容未包裹 function 的扁平写法（仅当缺少 function 字段且顶层存在 name 且 type 为空或 function）。
	if _, hasFn := tool["function"]; !hasFn {
		if (typ == "" || typ == "function") && strings.TrimSpace(asString(tool["name"])) != "" {
			fn := make(map[string]any, 4)
			for _, k := range []string{"name", "description", "parameters", "strict"} {
				if v, exists := tool[k]; exists {
					fn[k] = v
					delete(tool, k)
				}
			}
			tool["type"] = "function"
			tool["function"] = fn
			typ = "function"
		}
	}

	if typ == "" {
		if _, hasFn := tool["function"]; hasFn {
			typ = "function"
			tool["type"] = "function"
		} else {
			return nil, "", "invalid_tools", fmt.Sprintf("tools[%d] 缺少必填字段 type 或 function", idx)
		}
	} else {
		tool["type"] = typ
	}

	// 非 function 扩展工具（如自定义内置工具）保持透传。
	if typ != "function" {
		return tool, "", "", ""
	}

	rawFn, ok := tool["function"].(map[string]any)
	if !ok || rawFn == nil {
		return nil, "", "invalid_tools", fmt.Sprintf("tools[%d].function 必须为 JSON 对象", idx)
	}
	fn := cloneMapShallow(rawFn)
	name := strings.TrimSpace(asString(fn["name"]))
	if name == "" {
		return nil, "", "invalid_tools", fmt.Sprintf("tools[%d].function.name 不能为空", idx)
	}
	fn["name"] = name

	if strictVal, exists := fn["strict"]; exists {
		if strictVal == nil {
			delete(fn, "strict")
		} else if _, ok := strictVal.(bool); !ok {
			return nil, "", "invalid_tools", fmt.Sprintf("tools[%d].function.strict 必须为布尔类型", idx)
		}
	}

	params, exists := fn["parameters"]
	if !exists || params == nil {
		fn["parameters"] = map[string]any{"type": "object", "properties": map[string]any{}}
	} else {
		pm, ok := params.(map[string]any)
		if !ok {
			return nil, "", "invalid_tools", fmt.Sprintf("tools[%d].function.parameters 必须为 JSON 对象", idx)
		}
		normParams := cloneMapShallow(pm)
		_, hasRef := normParams["$ref"]
		_, hasAnyOf := normParams["anyOf"]
		_, hasOneOf := normParams["oneOf"]
		_, hasAllOf := normParams["allOf"]
		if !hasRef && !hasAnyOf && !hasOneOf && !hasAllOf {
			if strings.TrimSpace(asString(normParams["type"])) == "" {
				normParams["type"] = "object"
			}
			if strings.EqualFold(strings.TrimSpace(asString(normParams["type"])), "object") {
				if normParams["properties"] == nil {
					normParams["properties"] = map[string]any{}
				}
			}
		}
		fn["parameters"] = normParams
	}

	tool["function"] = fn
	return tool, name, "", ""
}

// normalizeToolChoiceValue 校验并归一化字符串、标准对象及扁平/Anthropic 风格 tool_choice。
func normalizeToolChoiceValue(raw any, allowedNames map[string]struct{}) (mode string, normalized any, errCode, errMsg string) {
	switch v := raw.(type) {
	case string:
		low := strings.ToLower(strings.TrimSpace(v))
		switch low {
		case "":
			return "", nil, "", ""
		case "auto", "none", "required":
			return low, low, "", ""
		case "any":
			return "required", "required", "", ""
		default:
			return "", nil, "invalid_tool_choice", fmt.Sprintf("字段 tool_choice 取值不支持：%s（仅支持 auto、none、required 或具名函数对象）", v)
		}
	case map[string]any:
		typ := strings.ToLower(strings.TrimSpace(asString(v["type"])))
		switch typ {
		case "auto", "none", "required":
			return typ, typ, "", ""
		case "any":
			return "required", "required", "", ""
		case "", "function", "tool":
			var fnName string
			if fnMap, ok := v["function"].(map[string]any); ok {
				fnName = strings.TrimSpace(asString(fnMap["name"]))
			}
			if fnName == "" {
				fnName = strings.TrimSpace(asString(v["name"]))
			}
			if fnName == "" {
				return "", nil, "invalid_tool_choice", "对象形态的 tool_choice 缺少必填函数名 function.name"
			}
			if len(allowedNames) > 0 {
				if _, exists := allowedNames[fnName]; !exists {
					return "", nil, "invalid_tool_choice", fmt.Sprintf("tool_choice 指定的函数「%s」未在 tools 列表中声明", fnName)
				}
			}
			return "named", map[string]any{
				"type":     "function",
				"function": map[string]any{"name": fnName},
			}, "", ""
		default:
			return "", nil, "invalid_tool_choice", fmt.Sprintf("对象形态的 tool_choice.type 不支持：%s", typ)
		}
	default:
		return "", nil, "invalid_tool_choice", "字段 tool_choice 必须为字符串或 JSON 对象"
	}
}

type pendingToolCall struct {
	id   string
	name string
}

// normalizeChatHistoryMessages 规范化多轮对话历史并修复悬空调用、孤儿回执与乱序工具回执。
func normalizeChatHistoryMessages(rawMsgs []any) ([]any, string, string) {
	// 第一阶段：逐条克隆并做单消息字段归一化（旧版 function_call/role:function 升级、arguments 串化、content 兜底）。
	staged := make([]map[string]any, 0, len(rawMsgs))
	for i, item := range rawMsgs {
		mm, ok := item.(map[string]any)
		if !ok || mm == nil {
			return nil, "invalid_messages", fmt.Sprintf("messages[%d] 必须为 JSON 对象", i)
		}
		msg := cloneMapShallow(mm)
		role := strings.ToLower(strings.TrimSpace(asString(msg["role"])))
		if role != "" {
			msg["role"] = role
		}

		switch role {
		case "assistant":
			normalizeAssistantHistoryMessage(msg, i)
		case "function":
			msg["role"] = "tool"
			msg["content"] = normalizeToolResultContent(msg["content"])
		case "tool":
			msg["content"] = normalizeToolResultContent(msg["content"])
		}
		staged = append(staged, msg)
	}

	// 第二阶段：配对校验、按前序 assistant.tool_calls 顺序对齐回执，并自动闭环悬空调用与降级孤儿回执。
	out := make([]any, 0, len(staged)+2)
	var pending []pendingToolCall

	flushCancelledPending := func() {
		for _, p := range pending {
			out = append(out, map[string]any{
				"role":         "tool",
				"tool_call_id": p.id,
				"content":      "[工具调用已取消或未返回结果]",
			})
		}
		pending = nil
	}

	i := 0
	for i < len(staged) {
		msg := staged[i]
		role := asString(msg["role"])

		if role == "tool" {
			// 收集连续的一整段 tool 回执统一与当前 pending 配对排序。
			j := i
			for j < len(staged) && asString(staged[j]["role"]) == "tool" {
				j++
			}
			group := staged[i:j]
			if len(pending) == 0 {
				for _, orphan := range group {
					out = append(out, downgradeOrphanToolMessage(orphan))
				}
			} else {
				matched, remaining, extras := alignToolResponsesWithPending(group, pending)
				for _, m := range matched {
					out = append(out, m)
				}
				for _, p := range remaining {
					out = append(out, map[string]any{
						"role":         "tool",
						"tool_call_id": p.id,
						"content":      "[工具调用已取消或未返回结果]",
					})
				}
				for _, ex := range extras {
					out = append(out, downgradeOrphanToolMessage(ex))
				}
				pending = nil
			}
			i = j
			continue
		}

		if len(pending) > 0 {
			flushCancelledPending()
		}

		out = append(out, msg)
		if role == "assistant" {
			if tcs, ok := msg["tool_calls"].([]any); ok && len(tcs) > 0 {
				pending = extractPendingCalls(tcs)
			}
		}
		i++
	}

	if len(pending) > 0 {
		flushCancelledPending()
	}

	return out, "", ""
}

func normalizeAssistantHistoryMessage(msg map[string]any, msgIdx int) {
	// 旧版 assistant.function_call 升级为单元素 tool_calls（仅当未提供有效 tool_calls 时）。
	rawTCs, hasTCs := msg["tool_calls"].([]any)
	if (!hasTCs || len(rawTCs) == 0) && msg["function_call"] != nil {
		if fc, ok := msg["function_call"].(map[string]any); ok {
			name := strings.TrimSpace(asString(fc["name"]))
			args := normalizeHistoryToolArguments(fc["arguments"])
			rawTCs = []any{
				map[string]any{
					"id":   fmt.Sprintf("call_legacy_%d", msgIdx),
					"type": "function",
					"function": map[string]any{
						"name":      name,
						"arguments": args,
					},
				},
			}
			hasTCs = true
		}
		delete(msg, "function_call")
	}

	if hasTCs {
		if len(rawTCs) == 0 {
			delete(msg, "tool_calls")
		} else {
			normTCs := make([]any, 0, len(rawTCs))
			for callIdx, item := range rawTCs {
				tcm, ok := item.(map[string]any)
				if !ok || tcm == nil {
					continue
				}
				tc := cloneMapShallow(tcm)
				id := strings.TrimSpace(asString(tc["id"]))
				if id == "" {
					id = fmt.Sprintf("call_hist_%d_%d", msgIdx, callIdx)
				}
				tc["id"] = id
				if strings.TrimSpace(asString(tc["type"])) == "" {
					tc["type"] = "function"
				}
				if rawFn, ok := tc["function"].(map[string]any); ok && rawFn != nil {
					fn := cloneMapShallow(rawFn)
					if name := strings.TrimSpace(asString(fn["name"])); name != "" {
						fn["name"] = name
					}
					fn["arguments"] = normalizeHistoryToolArguments(fn["arguments"])
					tc["function"] = fn
				}
				normTCs = append(normTCs, tc)
			}
			if len(normTCs) == 0 {
				delete(msg, "tool_calls")
			} else {
				msg["tool_calls"] = normTCs
				// 带 tool_calls 的 assistant 若 content 为 null 或缺失，归一为空串防 Jinja 模板 None 拼接报错。
				if content, exists := msg["content"]; !exists || content == nil {
					msg["content"] = ""
				}
			}
		}
	}
}

// normalizeHistoryToolArguments 确保历史 tool_calls.function.arguments 恒为合法 JSON 对象字符串，防上游 Jinja fromjson 崩溃。
func normalizeHistoryToolArguments(raw any) string {
	norm := normalizeToolArgumentsJSON(raw)
	if json.Valid([]byte(norm)) {
		return norm
	}
	wrapped, err := marshalJSONNoEscape(map[string]any{"_raw": norm})
	if err != nil {
		return "{}"
	}
	return string(wrapped)
}

// normalizeToolResultContent 规范化 role:"tool" 的 content：null 转空串，纯文本数组展平，JSON 对象序列化，保留含图片等多模态数组。
func normalizeToolResultContent(raw any) any {
	switch v := raw.(type) {
	case nil:
		return ""
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, elem := range v {
			switch p := elem.(type) {
			case string:
				sb.WriteString(p)
			case map[string]any:
				typ := strings.ToLower(strings.TrimSpace(asString(p["type"])))
				if typ == "text" || (typ == "" && p["text"] != nil && p["image_url"] == nil && p["audio_url"] == nil && p["video_url"] == nil) {
					sb.WriteString(asString(p["text"]))
				} else {
					// 含有多模态内容块（如内联图片）时保留数组形态。
					return v
				}
			default:
				return v
			}
		}
		return sb.String()
	default:
		b, err := marshalJSONNoEscape(v)
		if err != nil {
			return fmt.Sprint(v)
		}
		return string(b)
	}
}

func extractPendingCalls(tcs []any) []pendingToolCall {
	out := make([]pendingToolCall, 0, len(tcs))
	for _, item := range tcs {
		tc, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := strings.TrimSpace(asString(tc["id"]))
		if id == "" {
			continue
		}
		name := ""
		if fn, ok := tc["function"].(map[string]any); ok {
			name = strings.TrimSpace(asString(fn["name"]))
		}
		out = append(out, pendingToolCall{id: id, name: name})
	}
	return out
}

func alignToolResponsesWithPending(group []map[string]any, pending []pendingToolCall) (matched []map[string]any, remaining []pendingToolCall, extras []map[string]any) {
	idIndex := make(map[string]int, len(pending))
	for i, p := range pending {
		idIndex[p.id] = i
	}
	assigned := make([]map[string]any, len(pending))
	unmatchedMsgs := make([]map[string]any, 0)

	// 先按显式 tool_call_id 精确落槽。
	for _, msg := range group {
		tid := strings.TrimSpace(asString(msg["tool_call_id"]))
		if idx, ok := idIndex[tid]; ok && tid != "" {
			if assigned[idx] == nil {
				msg["tool_call_id"] = tid
				assigned[idx] = msg
			} else {
				// 重复回执降级为上下文，避免同一 tool_call_id 重复触发上游校验失败。
				extras = append(extras, msg)
			}
			continue
		}
		unmatchedMsgs = append(unmatchedMsgs, msg)
	}

	// 再对缺少 tool_call_id 的回执按 name 或剩余顺序回填；带有未知非空 tool_call_id 的直接归为孤儿。
	for _, msg := range unmatchedMsgs {
		tid := strings.TrimSpace(asString(msg["tool_call_id"]))
		if tid != "" {
			extras = append(extras, msg)
			continue
		}
		msgName := strings.TrimSpace(asString(msg["name"]))
		targetIdx := -1
		if msgName != "" {
			for idx, p := range pending {
				if assigned[idx] == nil && strings.EqualFold(p.name, msgName) {
					targetIdx = idx
					break
				}
			}
		}
		if targetIdx < 0 {
			for idx := range pending {
				if assigned[idx] == nil {
					targetIdx = idx
					break
				}
			}
		}
		if targetIdx >= 0 {
			msg["tool_call_id"] = pending[targetIdx].id
			assigned[targetIdx] = msg
		} else {
			extras = append(extras, msg)
		}
	}

	for idx, p := range pending {
		if assigned[idx] != nil {
			matched = append(matched, assigned[idx])
		} else {
			remaining = append(remaining, p)
		}
	}
	return matched, remaining, extras
}

func downgradeOrphanToolMessage(msg map[string]any) map[string]any {
	label := strings.TrimSpace(asString(msg["name"]))
	if label == "" {
		label = strings.TrimSpace(asString(msg["tool_call_id"]))
	}
	prefix := "[历史工具回执]"
	if label != "" {
		prefix = fmt.Sprintf("[历史工具回执 %s]", label)
	}
	content := msg["content"]
	switch c := content.(type) {
	case string:
		if strings.TrimSpace(c) == "" {
			content = prefix
		} else {
			content = prefix + "\n" + c
		}
	case []any:
		parts := make([]any, 0, len(c)+1)
		parts = append(parts, map[string]any{"type": "text", "text": prefix})
		parts = append(parts, c...)
		content = parts
	default:
		content = prefix
	}
	return map[string]any{
		"role":    "user",
		"content": content,
	}
}

// ---------- 非流式与通用工具参数 JSON 规范化 ----------

// normalizeToolArgumentsJSON 修复空串/null/对象/双层转义/围栏/尾噪等畸形工具调用参数，保持合法 JSON 原样不动。
func normalizeToolArgumentsJSON(raw any) string {
	switch v := raw.(type) {
	case nil:
		return "{}"
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || trimmed == "null" {
			return "{}"
		}
		if json.Valid([]byte(trimmed)) {
			// 处理经典双层转义 JSON 对象字符串："{\"city\":\"北京\"}" -> {"city":"北京"}
			if strings.HasPrefix(trimmed, `"`) && strings.HasSuffix(trimmed, `"`) {
				var inner string
				if json.Unmarshal([]byte(trimmed), &inner) == nil {
					innerTrim := strings.TrimSpace(inner)
					if strings.HasPrefix(innerTrim, "{") && strings.HasSuffix(innerTrim, "}") && json.Valid([]byte(innerTrim)) {
						return innerTrim
					}
				}
			}
			return trimmed
		}
		cleaned := stripToolArgWrappers(trimmed)
		if cleaned == "" || cleaned == "null" {
			return "{}"
		}
		if json.Valid([]byte(cleaned)) {
			return cleaned
		}
		if extracted, ok := extractBalancedJSONObject(cleaned); ok {
			return extracted
		}
		return trimmed
	default:
		b, err := marshalJSONNoEscape(v)
		if err != nil || len(b) == 0 || string(b) == "null" {
			return "{}"
		}
		return string(b)
	}
}

func stripToolArgWrappers(s string) string {
	out := strings.TrimSpace(s)
	// 剥离常见 Markdown 代码围栏 ```json ... ```
	if strings.HasPrefix(out, "```") {
		if nl := strings.IndexByte(out, '\n'); nl >= 0 {
			out = strings.TrimSpace(out[nl+1:])
		}
		if idx := strings.LastIndex(out, "```"); idx >= 0 {
			out = strings.TrimSpace(out[:idx])
		}
	}
	// 剥离尾部常见推理特殊标记残留
	for _, suffix := range []string{"</tool_call>", "<|im_end|>", "<|eot_id|>", "</s>", "<|end|>"} {
		out = strings.TrimSpace(strings.TrimSuffix(out, suffix))
	}
	return out
}

// extractBalancedJSONObject 从含尾噪/多余闭合符的字符串中提取首个唯一合法顶层 JSON 对象。
func extractBalancedJSONObject(s string) (string, bool) {
	start := strings.IndexByte(s, '{')
	if start < 0 {
		return "", false
	}
	depth := 0
	inStr := false
	escaped := false
	end := -1
	for i := start; i < len(s); i++ {
		c := s[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch c {
		case '"':
			inStr = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				end = i + 1
				break
			}
		}
		if end > 0 {
			break
		}
	}
	if end <= start {
		return "", false
	}
	cand := strings.TrimSpace(s[start:end])
	if !json.Valid([]byte(cand)) {
		return "", false
	}
	// 若尾部还紧跟第二个完整 JSON 对象（如多工具拼接损坏），不贸然丢弃后半部分。
	rest := strings.TrimSpace(s[end:])
	if strings.HasPrefix(rest, "{") {
		return "", false
	}
	return cand, true
}

// normalizeChatCompletionToolCalls 规范化非流式对话响应中的 tool_calls、function_call 与 finish_reason。
func normalizeChatCompletionToolCalls(completion map[string]any) bool {
	choices, ok := completion["choices"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, item := range choices {
		ch, ok := item.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := ch["message"].(map[string]any)
		if !ok {
			continue
		}
		if rawTCs, ok := msg["tool_calls"].([]any); ok && len(rawTCs) > 0 {
			for _, tcItem := range rawTCs {
				tc, ok := tcItem.(map[string]any)
				if !ok {
					continue
				}
				if strings.TrimSpace(asString(tc["id"])) == "" {
					tc["id"] = newToolCallID()
					changed = true
				}
				if strings.TrimSpace(asString(tc["type"])) == "" {
					tc["type"] = "function"
					changed = true
				}
				if fn, ok := tc["function"].(map[string]any); ok && fn != nil {
					if name := asString(fn["name"]); strings.TrimSpace(name) != name {
						fn["name"] = strings.TrimSpace(name)
						changed = true
					}
					normArgs := normalizeToolArgumentsJSON(fn["arguments"])
					if curArgs, ok := fn["arguments"].(string); !ok || curArgs != normArgs {
						fn["arguments"] = normArgs
						changed = true
					}
				}
			}
			fr := strings.TrimSpace(asString(ch["finish_reason"]))
			if fr == "" || fr == "stop" {
				ch["finish_reason"] = "tool_calls"
				changed = true
			}
		} else if fc, ok := msg["function_call"].(map[string]any); ok && fc != nil {
			normArgs := normalizeToolArgumentsJSON(fc["arguments"])
			if curArgs, ok := fc["arguments"].(string); !ok || curArgs != normArgs {
				fc["arguments"] = normArgs
				changed = true
			}
			fr := strings.TrimSpace(asString(ch["finish_reason"]))
			if fr == "" || fr == "stop" {
				ch["finish_reason"] = "function_call"
				changed = true
			}
		}
	}
	return changed
}

// ---------- 正文/思考中泄露的 <tool_call>...</tool_call> 兜底解析 ----------

var (
	toolCallTagRe   = regexp.MustCompile(`(?s)<tool_call>\s*(.*?)\s*</tool_call>`)
	qwenXMLFuncRe   = regexp.MustCompile(`(?s)<function=([^>\s]+)>\s*(.*?)\s*</function>`)
	qwenXMLParamRe  = regexp.MustCompile(`(?s)<parameter=([^>\s]+)>(.*?)</parameter>`)
)

type parsedFallbackCall struct {
	name string
	args string
}

// parseSingleToolCallBody 解析单个 <tool_call> 标签体（支持 JSON 形态与 Qwen XML 形态），严格按白名单校验函数名。
func parseSingleToolCallBody(body string, allowedNames map[string]struct{}) (parsedFallbackCall, bool) {
	trimmed := stripToolArgWrappers(body)
	if trimmed == "" {
		return parsedFallbackCall{}, false
	}

	// 1. JSON 形态：{"name": "...", "arguments": {...}|"..."}
	if strings.HasPrefix(trimmed, "{") {
		cand := trimmed
		if !json.Valid([]byte(cand)) {
			if extracted, ok := extractBalancedJSONObject(cand); ok {
				cand = extracted
			}
		}
		var obj map[string]any
		if json.Unmarshal([]byte(cand), &obj) == nil && obj != nil {
			name := strings.TrimSpace(asString(obj["name"]))
			if name == "" {
				if fn, ok := obj["function"].(map[string]any); ok {
					name = strings.TrimSpace(asString(fn["name"]))
					if obj["arguments"] == nil {
						obj["arguments"] = fn["arguments"]
					}
				}
			}
			if name != "" {
				if _, allowed := allowedNames[name]; allowed {
					argsVal := obj["arguments"]
					if argsVal == nil && obj["parameters"] != nil {
						argsVal = obj["parameters"]
					}
					return parsedFallbackCall{
						name: name,
						args: normalizeToolArgumentsJSON(argsVal),
					}, true
				}
			}
		}
	}

	// 2. Qwen3/Qwen4 XML 形态：<function=name><parameter=k>v</parameter></function>
	if fm := qwenXMLFuncRe.FindStringSubmatch(trimmed); len(fm) == 3 {
		name := strings.TrimSpace(fm[1])
		if _, allowed := allowedNames[name]; allowed {
			paramsObj := make(map[string]any)
			for _, pm := range qwenXMLParamRe.FindAllStringSubmatch(fm[2], -1) {
				key := strings.TrimSpace(pm[1])
				valRaw := strings.TrimSpace(pm[2])
				if key == "" {
					continue
				}
				var decoded any
				if valRaw != "" && json.Valid([]byte(valRaw)) && json.Unmarshal([]byte(valRaw), &decoded) == nil {
					paramsObj[key] = decoded
				} else {
					paramsObj[key] = valRaw
				}
			}
			return parsedFallbackCall{
				name: name,
				args: normalizeToolArgumentsJSON(paramsObj),
			}, true
		}
	}

	return parsedFallbackCall{}, false
}

// extractToolCallTagsFromText 提取文本中命中白名单的 <tool_call> 块，返回剩余文本与调用列表。
func extractToolCallTagsFromText(text string, allowedNames map[string]struct{}) (remaining string, calls []parsedFallbackCall) {
	if !strings.Contains(text, "<tool_call>") {
		return text, nil
	}
	matches := toolCallTagRe.FindAllStringSubmatchIndex(text, -1)
	if len(matches) == 0 {
		return text, nil
	}
	var sb strings.Builder
	cursor := 0
	for _, loc := range matches {
		fullStart, fullEnd := loc[0], loc[1]
		bodyStart, bodyEnd := loc[2], loc[3]
		parsed, ok := parseSingleToolCallBody(text[bodyStart:bodyEnd], allowedNames)
		if !ok {
			continue
		}
		sb.WriteString(text[cursor:fullStart])
		cursor = fullEnd
		calls = append(calls, parsed)
	}
	if len(calls) == 0 {
		return text, nil
	}
	sb.WriteString(text[cursor:])
	return strings.TrimSpace(sb.String()), calls
}

// extractFallbackToolCallsFromCompletion 在上游未返回结构化 tool_calls 时，尝试从正文或思考尾部提取合规 <tool_call> 块。
func extractFallbackToolCallsFromCompletion(completion map[string]any, policy chatToolPolicy) bool {
	if !policy.allowFallbackTextParse || len(policy.allowedNames) == 0 {
		return false
	}
	choices, ok := completion["choices"].([]any)
	if !ok {
		return false
	}
	changed := false
	for _, item := range choices {
		ch, ok := item.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := ch["message"].(map[string]any)
		if !ok {
			continue
		}
		if existing, ok := msg["tool_calls"].([]any); ok && len(existing) > 0 {
			continue
		}
		if msg["function_call"] != nil {
			continue
		}

		content, _ := msg["content"].(string)
		remContent, calls := extractToolCallTagsFromText(content, policy.allowedNames)
		if len(calls) > 0 {
			msg["content"] = remContent
			msg["tool_calls"] = buildNormalizedToolCallSlice(calls)
			if fr := strings.TrimSpace(asString(ch["finish_reason"])); fr == "" || fr == "stop" {
				ch["finish_reason"] = "tool_calls"
			}
			changed = true
			continue
		}

		// 若正文为空而思考字段尾部泄露了 <tool_call>，仅在命中工具白名单时兜底提取。
		if strings.TrimSpace(content) == "" {
			reasoning := asString(msg["reasoning_content"])
			if reasoning == "" {
				reasoning = asString(msg["reasoning"])
			}
			remReasoning, rCalls := extractToolCallTagsFromText(reasoning, policy.allowedNames)
			if len(rCalls) > 0 {
				if _, ok := msg["reasoning_content"]; ok {
					msg["reasoning_content"] = remReasoning
				}
				if _, ok := msg["reasoning"]; ok {
					msg["reasoning"] = remReasoning
				}
				msg["tool_calls"] = buildNormalizedToolCallSlice(rCalls)
				if fr := strings.TrimSpace(asString(ch["finish_reason"])); fr == "" || fr == "stop" {
					ch["finish_reason"] = "tool_calls"
				}
				changed = true
			}
		}
	}
	return changed
}

func buildNormalizedToolCallSlice(calls []parsedFallbackCall) []any {
	out := make([]any, 0, len(calls))
	for _, c := range calls {
		out = append(out, map[string]any{
			"id":   newToolCallID(),
			"type": "function",
			"function": map[string]any{
				"name":      c.name,
				"arguments": c.args,
			},
		})
	}
	return out
}

// ---------- 流式 OpenAI tool_calls 规范化与 <tool_call> 状态机 ----------

const toolCallOpenTag = "<tool_call>"
const toolCallCloseTag = "</tool_call>"

type streamToolSlot struct {
	outIdx      int
	id          string
	name        string
	emittedID   bool
	emittedType bool
	emittedName bool
	hasArgs     bool
}

type streamChoiceToolState struct {
	sawToolCalls       bool
	sawNativeToolCalls bool
	sentFinishReason   bool
	slots              []*streamToolSlot
	rawIdxToSlot       map[int]*streamToolSlot
	idToSlot           map[string]*streamToolSlot
	lastSlot           *streamToolSlot

	inTag  bool
	tagBuf strings.Builder
}

type openAIStreamToolNormalizer struct {
	policy    chatToolPolicy
	choices   map[int]*streamChoiceToolState
	lastID    string
	lastModel string
	lastCreat any
}

func newOpenAIStreamToolNormalizer(policy chatToolPolicy) *openAIStreamToolNormalizer {
	return &openAIStreamToolNormalizer{
		policy:  policy,
		choices: make(map[int]*streamChoiceToolState),
	}
}

func (n *openAIStreamToolNormalizer) choiceState(idx int) *streamChoiceToolState {
	st, ok := n.choices[idx]
	if !ok {
		st = &streamChoiceToolState{
			rawIdxToSlot: make(map[int]*streamToolSlot),
			idToSlot:     make(map[string]*streamToolSlot),
		}
		n.choices[idx] = st
	}
	return st
}

// processChunk 规范化单个流式响应帧，返回需要前置补发帧、当前帧是否被改写、以及是否应跳过输出当前帧。
func (n *openAIStreamToolNormalizer) processChunk(chunk map[string]any) (preChunks []map[string]any, changed bool, suppressCurrent bool) {
	if id := asString(chunk["id"]); id != "" {
		n.lastID = id
	}
	if model := asString(chunk["model"]); model != "" {
		n.lastModel = model
	}
	if created, exists := chunk["created"]; exists {
		n.lastCreat = created
	}

	choices, ok := chunk["choices"].([]any)
	if !ok || len(choices) == 0 {
		return nil, false, false
	}

	allChoicesEmpty := true
	for _, item := range choices {
		ch, ok := item.(map[string]any)
		if !ok {
			allChoicesEmpty = false
			continue
		}
		chIdx, _ := toIntIndex(ch["index"])
		st := n.choiceState(chIdx)
		delta, _ := ch["delta"].(map[string]any)

		if delta != nil {
			// 1. 规范化原生 delta.tool_calls。
			if rawTCs, ok := delta["tool_calls"].([]any); ok && len(rawTCs) > 0 {
				// 若此前有未闭合的 <tool_call> 缓冲文本，先刷出文本帧避免丢字。
				if pendingText := st.drainPendingTagText(); pendingText != "" {
					preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": pendingText}, nil))
				}
				st.sawNativeToolCalls = true
				if n.normalizeStreamToolCalls(st, rawTCs) {
					changed = true
				}
			}

			// 2. 仅在启用兜底解析且上游尚未给出原生 tool_calls 时扫描正文 <tool_call> 标签（支持连续多块并行调用）。
			if n.policy.allowFallbackTextParse && !st.sawNativeToolCalls {
				if content, ok := delta["content"].(string); ok && content != "" {
					emitText, extractedCalls, modified := n.feedFallbackContent(st, content)
					if modified {
						changed = true
						if emitText != "" {
							delta["content"] = emitText
						} else {
							delete(delta, "content")
						}
						if len(extractedCalls) > 0 {
							tcChunks := n.emitExtractedStreamToolCalls(st, extractedCalls)
							delta["tool_calls"] = tcChunks
						}
					}
				}
			}
		}

		// 3. 终结帧处理：刷出未闭合文本、为无参工具补发 "{}"、并将误标的 "stop" 修正为 "tool_calls"。
		fr := strings.TrimSpace(asString(ch["finish_reason"]))
		if fr != "" {
			st.sentFinishReason = true
			if pendingText := st.drainPendingTagText(); pendingText != "" {
				preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": pendingText}, nil))
			}
			if st.sawToolCalls {
				if missingArgFrames := n.buildMissingArgsChunks(st, chIdx); len(missingArgFrames) > 0 {
					preChunks = append(preChunks, missingArgFrames...)
				}
				if fr == "stop" {
					ch["finish_reason"] = "tool_calls"
					changed = true
				}
			}
		}

		if fr != "" || len(delta) > 0 || chunk["usage"] != nil {
			allChoicesEmpty = false
		}
	}

	if changed && allChoicesEmpty && chunk["usage"] == nil {
		suppressCurrent = true
	}
	return preChunks, changed, suppressCurrent
}

// flushBeforeDone 在写出 data: [DONE] 前刷出未闭合缓冲、无参工具补参帧及缺失的 finish_reason 终结帧。
func (n *openAIStreamToolNormalizer) flushBeforeDone() []map[string]any {
	if len(n.choices) == 0 {
		return nil
	}
	indices := make([]int, 0, len(n.choices))
	for idx := range n.choices {
		indices = append(indices, idx)
	}
	sort.Ints(indices)

	var extra []map[string]any
	for _, chIdx := range indices {
		st := n.choices[chIdx]
		if pendingText := st.drainPendingTagText(); pendingText != "" {
			extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"content": pendingText}, nil))
		}
		if st.sawToolCalls {
			extra = append(extra, n.buildMissingArgsChunks(st, chIdx)...)
			if !st.sentFinishReason {
				extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{}, "tool_calls"))
				st.sentFinishReason = true
			}
		}
	}
	return extra
}

// drainPendingTagText 将尚未闭合的 <tool_call> 缓冲完整还原为普通文本，确保流结束时不丢字。
func (st *streamChoiceToolState) drainPendingTagText() string {
	if !st.inTag && st.tagBuf.Len() == 0 {
		return ""
	}
	var out string
	if st.inTag {
		out = toolCallOpenTag + st.tagBuf.String()
	} else {
		out = st.tagBuf.String()
	}
	st.tagBuf.Reset()
	st.inTag = false
	return out
}

func (n *openAIStreamToolNormalizer) makeDeltaChunk(choiceIdx int, delta map[string]any, finishReason any) map[string]any {
	ch := map[string]any{
		"index":         choiceIdx,
		"delta":         delta,
		"finish_reason": finishReason,
	}
	chunk := map[string]any{
		"object":  "chat.completion.chunk",
		"choices": []any{ch},
	}
	if n.lastID != "" {
		chunk["id"] = n.lastID
	}
	if n.lastModel != "" {
		chunk["model"] = n.lastModel
	}
	if n.lastCreat != nil {
		chunk["created"] = n.lastCreat
	}
	return chunk
}

func (n *openAIStreamToolNormalizer) buildMissingArgsChunks(st *streamChoiceToolState, chIdx int) []map[string]any {
	var missing []any
	for _, slot := range st.slots {
		if !slot.hasArgs {
			slot.hasArgs = true
			missing = append(missing, map[string]any{
				"index": slot.outIdx,
				"function": map[string]any{
					"arguments": "{}",
				},
			})
		}
	}
	if len(missing) == 0 {
		return nil
	}
	return []map[string]any{
		n.makeDeltaChunk(chIdx, map[string]any{"tool_calls": missing}, nil),
	}
}

func (n *openAIStreamToolNormalizer) normalizeStreamToolCalls(st *streamChoiceToolState, rawTCs []any) bool {
	st.sawToolCalls = true
	changed := false
	for _, item := range rawTCs {
		tcm, ok := item.(map[string]any)
		if !ok || tcm == nil {
			continue
		}
		rawIdx, hasRawIdx := toIntIndex(tcm["index"])
		tcID := strings.TrimSpace(asString(tcm["id"]))
		tcType := strings.TrimSpace(asString(tcm["type"]))
		fn, _ := tcm["function"].(map[string]any)
		tcName := ""
		if fn != nil {
			tcName = strings.TrimSpace(asString(fn["name"]))
		}

		// 匹配或开辟工具调用槽位：解决缺 index 与复用 index:0 换新 id 撞槽。
		var slot *streamToolSlot
		if tcID != "" {
			slot = st.idToSlot[tcID]
		}
		if slot == nil && hasRawIdx {
			if existing, ok := st.rawIdxToSlot[rawIdx]; ok {
				if tcID == "" || existing.id == "" || existing.id == tcID {
					slot = existing
				}
			}
		}
		if slot == nil && tcID == "" && tcName == "" && !hasRawIdx && st.lastSlot != nil {
			slot = st.lastSlot
		}
		isNew := false
		if slot == nil {
			isNew = true
			slot = &streamToolSlot{outIdx: len(st.slots)}
			st.slots = append(st.slots, slot)
		}
		if hasRawIdx {
			st.rawIdxToSlot[rawIdx] = slot
		}
		st.lastSlot = slot

		// 统一写入稳定单调递增的 index。
		if !hasRawIdx || rawIdx != slot.outIdx {
			tcm["index"] = slot.outIdx
			changed = true
		}

		if isNew {
			if tcID == "" {
				slot.id = newToolCallID()
				tcm["id"] = slot.id
				changed = true
			} else {
				slot.id = tcID
			}
			slot.emittedID = true
			st.idToSlot[slot.id] = slot

			if tcType == "" {
				tcm["type"] = "function"
				changed = true
			}
			slot.emittedType = true

			if tcName != "" {
				slot.name = tcName
				slot.emittedName = true
			}
		} else {
			// 已开槽后续帧：剥离重复的 id / type / 相同 name，严防 OpenAI 客户端增量 += 拼接损坏。
			if tcID != "" {
				if slot.emittedID {
					delete(tcm, "id")
					changed = true
				} else {
					slot.id = tcID
					slot.emittedID = true
					st.idToSlot[tcID] = slot
				}
			}
			if tcType != "" && slot.emittedType {
				delete(tcm, "type")
				changed = true
			}
			if fn != nil && tcName != "" {
				if slot.emittedName && tcName == slot.name {
					delete(fn, "name")
					changed = true
				} else if !slot.emittedName {
					slot.name = tcName
					slot.emittedName = true
				}
			}
		}

		// 流式参数字段规范化：null 转 ""，非字符串对象序列化为 JSON 串；非空增量记为已收到参数。
		if fn != nil {
			if argVal, exists := fn["arguments"]; exists {
				switch av := argVal.(type) {
				case nil:
					fn["arguments"] = ""
					changed = true
				case string:
					if av != "" {
						slot.hasArgs = true
					}
				default:
					norm := normalizeToolArgumentsJSON(av)
					fn["arguments"] = norm
					slot.hasArgs = true
					changed = true
				}
			}
		}
	}
	return changed
}

func (n *openAIStreamToolNormalizer) emitExtractedStreamToolCalls(st *streamChoiceToolState, calls []parsedFallbackCall) []any {
	st.sawToolCalls = true
	out := make([]any, 0, len(calls))
	for _, c := range calls {
		slot := &streamToolSlot{
			outIdx:      len(st.slots),
			id:          newToolCallID(),
			name:        c.name,
			emittedID:   true,
			emittedType: true,
			emittedName: true,
			hasArgs:     true,
		}
		st.slots = append(st.slots, slot)
		st.idToSlot[slot.id] = slot
		st.lastSlot = slot
		out = append(out, map[string]any{
			"index": slot.outIdx,
			"id":    slot.id,
			"type":  "function",
			"function": map[string]any{
				"name":      slot.name,
				"arguments": c.args,
			},
		})
	}
	return out
}

// feedFallbackContent 以零缓冲优先策略扫描流式文本增量：普通文本直接放行，仅在匹配 <tool_call> 前缀时局部缓冲标签体。
func (n *openAIStreamToolNormalizer) feedFallbackContent(st *streamChoiceToolState, delta string) (emitText string, calls []parsedFallbackCall, modified bool) {
	// 快速路径：不在标签态且增量不含 '<'，零分配零修改直接透传。
	if !st.inTag && st.tagBuf.Len() == 0 && !strings.ContainsRune(delta, '<') {
		return delta, nil, false
	}

	modified = true
	data := st.tagBuf.String() + delta
	st.tagBuf.Reset()

	var textOut strings.Builder
	for len(data) > 0 {
		if !st.inTag {
			idx := strings.Index(data, toolCallOpenTag)
			if idx >= 0 {
				textOut.WriteString(data[:idx])
				data = data[idx+len(toolCallOpenTag):]
				st.inTag = true
				continue
			}
			// 检查尾部是否存在 <tool_call> 的真前缀（最多 10 字节），暂存等待下一帧确认。
			prefixLen := trailingTagPrefixLen(data, toolCallOpenTag)
			if prefixLen > 0 {
				textOut.WriteString(data[:len(data)-prefixLen])
				st.tagBuf.WriteString(data[len(data)-prefixLen:])
				return textOut.String(), calls, true
			}
			textOut.WriteString(data)
			return textOut.String(), calls, true
		}

		// 标签态：寻找闭合 </tool_call>
		endIdx := strings.Index(data, toolCallCloseTag)
		if endIdx < 0 {
			if len(data) > maxStreamToolTagBufferBytes {
				// 超过缓冲安全上限，还原为普通正文输出防内存膨胀。
				textOut.WriteString(toolCallOpenTag)
				textOut.WriteString(data)
				st.inTag = false
				return textOut.String(), calls, true
			}
			st.tagBuf.WriteString(data)
			return textOut.String(), calls, true
		}

		body := data[:endIdx]
		data = data[endIdx+len(toolCallCloseTag):]
		st.inTag = false
		if parsed, ok := parseSingleToolCallBody(body, n.policy.allowedNames); ok {
			calls = append(calls, parsed)
		} else {
			textOut.WriteString(toolCallOpenTag)
			textOut.WriteString(body)
			textOut.WriteString(toolCallCloseTag)
		}
	}
	return textOut.String(), calls, true
}

func trailingTagPrefixLen(s, tag string) int {
	maxCheck := min(len(s), len(tag)-1)
	for l := maxCheck; l >= 1; l-- {
		if strings.HasSuffix(s, tag[:l]) {
			return l
		}
	}
	return 0
}

func toIntIndex(raw any) (int, bool) {
	switch v := raw.(type) {
	case float64:
		n := int(v)
		if float64(n) == v && n >= 0 {
			return n, true
		}
	case int:
		if v >= 0 {
			return v, true
		}
	case int64:
		if v >= 0 {
			return int(v), true
		}
	}
	return 0, false
}
