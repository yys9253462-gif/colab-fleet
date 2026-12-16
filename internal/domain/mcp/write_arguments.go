package mcp

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// validateToolArguments 按公布的工具契约检查客户端传入的每个字段（覆盖全部只读与写工具）。
// 不得把参数拼错或类型异常静默解释为默认值；只读工具严格拒绝 null，写工具保留旧版可选字段传 null 等同省略的兼容契约。
func validateToolArguments(name string, args map[string]any) error {
	isWrite := IsWriteTool(name)
	for _, tool := range ToolsSchema() {
		if tool.Name != name {
			continue
		}
		properties, _ := tool.InputSchema["properties"].(map[string]any)
		required, _ := tool.InputSchema["required"].([]string)
		for key, value := range args {
			schema, ok := properties[key].(map[string]any)
			if !ok {
				return fmt.Errorf("%s 包含未声明的参数", name)
			}
			// 写工具的可选参数传 null 等同省略；只读工具保留对 days/limit/offset 及过滤参数传 null 拒绝的严格契约。
			if isWrite && !slices.Contains(required, key) {
				if value == nil {
					delete(args, key)
					continue
				}
				if enum, ok := schema["enum"].([]string); ok && len(enum) > 0 {
					if text, ok := value.(string); ok {
						text = strings.ToLower(strings.TrimSpace(text))
						if text == "" {
							delete(args, key)
							continue
						}
						value = text
						args[key] = text
					}
				}
			}
			if !matchesArgument(schema, value) {
				return fmt.Errorf("%s 的 %s 参数类型或取值不符合工具声明", name, key)
			}
		}
		return nil
	}
	// 未注册工具统一由分发器返回 JSON-RPC 参数错误。
	return nil
}

// validateWriteArguments 保留原有校验入口以兼容内部调用与测试。
func validateWriteArguments(name string, args map[string]any) error {
	return validateToolArguments(name, args)
}
func matchesArgument(schema map[string]any, value any) bool {
	switch schema["type"] {
	case "string":
		text, ok := value.(string)
		values, _ := schema["enum"].([]string)
		return ok && (len(values) == 0 || slices.Contains(values, text))
	case "integer", "number":
		v, ok := value.(float64)
		if !ok || math.IsInf(v, 0) || math.IsNaN(v) || schema["type"] == "integer" && v != math.Trunc(v) {
			return false
		}
		if min, ok := schema["minimum"].(int); ok && v < float64(min) {
			return false
		}
		if max, ok := schema["maximum"].(int); ok && v > float64(max) {
			return false
		}
		return true
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "array":
		values, ok := value.([]any)
		if !ok {
			return false
		}
		if maxItems, ok := schema["maxItems"].(int); ok && maxItems >= 0 && len(values) > maxItems {
			return false
		}
		itemMaxLen := 0
		if itemsSchema, ok := schema["items"].(map[string]any); ok {
			if ml, ok := itemsSchema["maxLength"].(int); ok && ml > 0 {
				itemMaxLen = ml
			}
		}
		for _, elem := range values {
			text, ok := elem.(string)
			if !ok {
				return false
			}
			trimmed := strings.TrimSpace(text)
			if trimmed == "" {
				return false
			}
			if itemMaxLen > 0 && (utf8.RuneCountInString(trimmed) > itemMaxLen || len(text) > itemMaxLen*4) {
				return false
			}
		}
		return true
	}
	return false
}
