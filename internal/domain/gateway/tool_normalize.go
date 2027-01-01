// 包 gateway 的 OpenAI 兼容协议工具定义、多轮工具历史及非流式/流式工具调用响应规范化实现。
package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	maxStreamToolTagBufferBytes   = 256 * 1024
	maxZeroParamArgBufferBytes    = 4 * 1024
	maxDeferredNameArgBufferBytes = 64 * 1024
	maxStreamChoices              = 32
	maxStreamToolSlots            = 256
	maxSchemaRecursionDepth       = 16
	maxSchemaRefExpansions        = 256
	maxSchemaExpandedNodes        = 4096
	maxSchemaExpandedBytes        = 512 * 1024
	maxRequestSchemaExpandedBytes = 1024 * 1024
	toolChoiceNoneSystemHint      = "当前请求已禁止调用任何工具（tool_choice=none），请直接用自然语言文本回复用户，严禁输出任何工具调用。"
)

// chatToolPolicy 记录单次 OpenAI 对话请求归一化后的工具调用策略、白名单、参数模式与旧版函数兼容标志。
type chatToolPolicy struct {
	hasTools               bool
	allowFallbackTextParse bool
	legacyFunctionMode     bool
	allowedNames           map[string]struct{}
	toolSchemas            map[string]map[string]any
	zeroParamTools         map[string]struct{}
	toolChoiceMode         string // auto / none / required / named / ""
	forcedToolName         string
	forcedAnyTool          bool
	disableParallel        bool
}

func (p chatToolPolicy) isZeroParamTool(name string) bool {
	if len(p.zeroParamTools) == 0 {
		return false
	}
	_, ok := p.zeroParamTools[strings.TrimSpace(name)]
	return ok
}

func (p chatToolPolicy) isAllowedName(name string) bool {
	if len(p.allowedNames) == 0 {
		return true
	}
	_, ok := p.allowedNames[strings.TrimSpace(name)]
	return ok
}

// isResponseToolAllowed 校验响应侧工具调用名称是否同时满足声明白名单与显式具名 tool_choice 约束。
func (p chatToolPolicy) isResponseToolAllowed(name string) bool {
	clean := strings.TrimSpace(name)
	if clean == "" || p.toolChoiceMode == "none" {
		return false
	}
	if p.toolChoiceMode == "named" && strings.TrimSpace(p.forcedToolName) != "" {
		return clean == strings.TrimSpace(p.forcedToolName)
	}
	return p.isAllowedName(clean)
}

// hasResponseAllowedConstraint 返回响应侧是否存在需要强约束的函数名集合（白名单或显式具名 tool_choice）。
func (p chatToolPolicy) hasResponseAllowedConstraint() bool {
	return len(p.allowedNames) > 0 || (p.toolChoiceMode == "named" && strings.TrimSpace(p.forcedToolName) != "")
}

// effectiveResponseAllowedNames 返回用于兜底标签提取与白名单约束的有效工具名集合。
func (p chatToolPolicy) effectiveResponseAllowedNames() map[string]struct{} {
	if p.toolChoiceMode == "named" && strings.TrimSpace(p.forcedToolName) != "" {
		return map[string]struct{}{strings.TrimSpace(p.forcedToolName): {}}
	}
	return p.allowedNames
}

func (p chatToolPolicy) hasAllowedNamePrefix(prefix string) bool {
	if prefix == "" {
		return false
	}
	if p.toolChoiceMode == "named" && strings.TrimSpace(p.forcedToolName) != "" {
		return strings.HasPrefix(strings.TrimSpace(p.forcedToolName), prefix)
	}
	if len(p.allowedNames) == 0 {
		return false
	}
	for name := range p.allowedNames {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// ---------- 同包共享的 JSON Schema 展开、零参判定、字符串化字段解包与拒图报错识别 ----------

// deepCloneJSONValue 深拷贝 JSON 解码后的基础值，确保归一化绝不污染调用方入参。
func deepCloneJSONValue(v any) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = deepCloneJSONValue(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, elem := range x {
			out[i] = deepCloneJSONValue(elem)
		}
		return out
	default:
		return v
	}
}

// schemaExpandBudget 在单次推理请求的全部工具之间共享 $ref 展开总字节预算，
// 防止多工具叠加将合法 <4 MiB 请求体线性放大至百兆级引发宿主机内存耗尽（OOM）。
type schemaExpandBudget struct {
	remainingBytes int
}

func newRequestSchemaExpandBudget() *schemaExpandBudget {
	return &schemaExpandBudget{remainingBytes: maxRequestSchemaExpandedBytes}
}

// estimateJSONEncodedStringBytes 按 JSON 转义规则精确估算字符串序列化后的字节占用，超 cap 立即短路返回。
func estimateJSONEncodedStringBytes(s string, cap int) int {
	n := 2 // 首尾双引号
	if n > cap {
		return cap + 1
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c < 0x20:
			// 控制字符会被转义为 \u00xx（最多 6 字节）
			n += 6
		case c == '"' || c == '\\':
			n += 2
		default:
			n++
		}
		if n > cap {
			return cap + 1
		}
	}
	return n
}

// estimateJSONNodeBytes 快速估算任意解码后 JSON 子树的序列化字节上限，超 cap 立即短路防深遍历开销。
func estimateJSONNodeBytes(node any, cap int, depth int) int {
	if cap < 0 || depth > maxSchemaRecursionDepth+8 {
		return cap + 1
	}
	switch v := node.(type) {
	case string:
		return estimateJSONEncodedStringBytes(v, cap)
	case json.Number:
		return len(v)
	case map[string]any:
		sum := 2
		if sum > cap {
			return cap + 1
		}
		for k, val := range v {
			sum += estimateJSONEncodedStringBytes(k, cap-sum) + 2
			if sum > cap {
				return cap + 1
			}
			sum += estimateJSONNodeBytes(val, cap-sum, depth+1)
			if sum > cap {
				return cap + 1
			}
		}
		return sum
	case []any:
		sum := 2
		if sum > cap {
			return cap + 1
		}
		for _, elem := range v {
			sum += 1 + estimateJSONNodeBytes(elem, cap-sum, depth+1)
			if sum > cap {
				return cap + 1
			}
		}
		return sum
	default:
		return 16
	}
}

// inlineLocalSchemaRefs 深拷贝并递归内联展开 #/$defs/... 与 #/definitions/... 局部引用，
// 同时受递归深度、总展开次数、节点数与展开字节预算上限约束，防止无环多叉 $ref 与大标量叶子引发内存放大 OOM。
func inlineLocalSchemaRefs(schema map[string]any) map[string]any {
	return inlineLocalSchemaRefsWithBudget(schema, nil)
}

func isSchemaAnnotationKeyword(k string) bool {
	switch k {
	case "title", "description", "default", "deprecated", "readOnly", "writeOnly", "examples", "$comment":
		return true
	default:
		return false
	}
}

func isSchemaLiteralDataKeyword(k string) bool {
	switch k {
	case "const", "enum", "default", "examples", "required", "dependentRequired":
		return true
	default:
		return false
	}
}

func isSchemaMapOfSubschemasKeyword(k string) bool {
	switch k {
	case "properties", "patternProperties", "dependentSchemas", "$defs", "definitions":
		return true
	default:
		return false
	}
}

func isSchemaArrayOfSubschemasKeyword(k string) bool {
	switch k {
	case "allOf", "anyOf", "oneOf", "prefixItems":
		return true
	default:
		return false
	}
}

func isSchemaSingleSubschemaKeyword(k string) bool {
	switch k {
	case "items", "additionalProperties", "unevaluatedProperties", "unevaluatedItems",
		"contains", "propertyNames", "not", "if", "then", "else", "contentSchema":
		return true
	default:
		return false
	}
}

func isSchemaCompositionSensitiveKeyword(k string) bool {
	switch k {
	case "additionalProperties", "unevaluatedProperties", "unevaluatedItems",
		"allOf", "anyOf", "oneOf", "not", "if", "then", "else", "$ref",
		"dependentSchemas", "dependentRequired", "dependencies",
		"patternProperties", "propertyNames", "contains":
		return true
	default:
		return false
	}
}

// mergeRefTargetWithSiblings 按 JSON Schema Draft 2020-12 语义合并 $ref 目标与兄弟关键字：
// 1）兄弟全为纯注释关键字，或与目标校验关键字互不重叠且双方不含组合敏感关键字时，安全扁平合并；
// 2）存在同名校验约束重叠（如 minLength/required）、组合敏感关键字或非对象目标时，采用语义等价的 allOf 合取，绝不浅覆写丢失原约束。
func mergeRefTargetWithSiblings(resolved any, siblings map[string]any) any {
	if len(siblings) == 0 {
		return resolved
	}
	resolvedMap, ok := resolved.(map[string]any)
	if !ok || resolvedMap == nil {
		return map[string]any{
			"allOf": []any{resolved, siblings},
		}
	}

	allAnnotations := true
	canFlatMerge := true
	for k := range resolvedMap {
		if isSchemaCompositionSensitiveKeyword(k) {
			canFlatMerge = false
			break
		}
	}
	for k := range siblings {
		if isSchemaAnnotationKeyword(k) {
			continue
		}
		allAnnotations = false
		if isSchemaCompositionSensitiveKeyword(k) {
			canFlatMerge = false
			continue
		}
		if _, conflict := resolvedMap[k]; conflict {
			canFlatMerge = false
		}
	}

	if allAnnotations || canFlatMerge {
		merged := cloneMapShallow(resolvedMap)
		for k, sv := range siblings {
			merged[k] = sv
		}
		return merged
	}
	return map[string]any{
		"allOf": []any{resolvedMap, siblings},
	}
}

func inlineLocalSchemaRefsWithBudget(schema map[string]any, reqBudget *schemaExpandBudget) map[string]any {
	if schema == nil {
		return nil
	}
	visiting := make(map[string]bool)
	hasUnresolvedOrCyclic := false
	refExpansions := 0
	expandedNodes := 0
	addedBytes := 0
	bytesLimit := maxSchemaExpandedBytes
	if reqBudget != nil {
		if reqBudget.remainingBytes < bytesLimit {
			bytesLimit = reqBudget.remainingBytes
		}
		if bytesLimit < 0 {
			bytesLimit = 0
		}
	}
	budgetExceeded := false

	var expandSchema func(node any, depth int, isRoot bool) any
	expandSchemaFields := func(src map[string]any, depth int, isRoot bool, skipRef bool) map[string]any {
		out := make(map[string]any, len(src))
		for k, val := range src {
			if skipRef && k == "$ref" {
				continue
			}
			// 仅顶层根节点跳过定义池，绝不误删 properties.definitions 等业务参数名。
			if isRoot && (k == "$defs" || k == "definitions") {
				continue
			}
			switch {
			case isSchemaLiteralDataKeyword(k):
				// JSON Schema 2020-12 §6.1.2/6.1.3：const/enum/default/examples 等为实例数据字面量，严禁当子 schema 改写。
				out[k] = deepCloneJSONValue(val)
			case isSchemaMapOfSubschemasKeyword(k):
				// properties / patternProperties / dependentSchemas 的键为业务属性名，仅对每个值做子 schema 展开，
				// 避免字面名为 "$ref" 的业务属性被误判为引用节点。
				if subMap, ok := val.(map[string]any); ok {
					expandedNodes++
					if budgetExceeded || expandedNodes > maxSchemaExpandedNodes {
						budgetExceeded = true
						hasUnresolvedOrCyclic = true
						out[k] = deepCloneJSONValue(subMap)
						continue
					}
					nextMap := make(map[string]any, len(subMap))
					for propName, propSchema := range subMap {
						nextMap[propName] = expandSchema(propSchema, depth, false)
					}
					out[k] = nextMap
				} else {
					out[k] = deepCloneJSONValue(val)
				}
			case k == "dependencies":
				// 兼容 Draft-07 dependencies：数组值为属性名列表深拷贝，对象/布尔值为子 schema 展开。
				if depMap, ok := val.(map[string]any); ok {
					expandedNodes++
					if budgetExceeded || expandedNodes > maxSchemaExpandedNodes {
						budgetExceeded = true
						hasUnresolvedOrCyclic = true
						out[k] = deepCloneJSONValue(depMap)
						continue
					}
					nextMap := make(map[string]any, len(depMap))
					for depKey, depVal := range depMap {
						if _, isArr := depVal.([]any); isArr {
							nextMap[depKey] = deepCloneJSONValue(depVal)
						} else {
							nextMap[depKey] = expandSchema(depVal, depth, false)
						}
					}
					out[k] = nextMap
				} else {
					out[k] = deepCloneJSONValue(val)
				}
			case isSchemaArrayOfSubschemasKeyword(k):
				if arr, ok := val.([]any); ok {
					expandedNodes++
					if budgetExceeded || expandedNodes > maxSchemaExpandedNodes {
						budgetExceeded = true
						hasUnresolvedOrCyclic = true
						out[k] = deepCloneJSONValue(arr)
						continue
					}
					nextArr := make([]any, len(arr))
					for i, elem := range arr {
						nextArr[i] = expandSchema(elem, depth, false)
					}
					out[k] = nextArr
				} else {
					out[k] = deepCloneJSONValue(val)
				}
			case isSchemaSingleSubschemaKeyword(k):
				if arr, ok := val.([]any); ok && k == "items" {
					// 兼容 Draft-07 tuple 形态 items: [subschema1, subschema2]。
					expandedNodes++
					if budgetExceeded || expandedNodes > maxSchemaExpandedNodes {
						budgetExceeded = true
						hasUnresolvedOrCyclic = true
						out[k] = deepCloneJSONValue(arr)
						continue
					}
					nextArr := make([]any, len(arr))
					for i, elem := range arr {
						nextArr[i] = expandSchema(elem, depth, false)
					}
					out[k] = nextArr
				} else {
					out[k] = expandSchema(val, depth, false)
				}
			default:
				// 其余非子 schema 关键字（如 type、minLength、format、description、自定义扩展注释）原样深拷贝保真。
				out[k] = deepCloneJSONValue(val)
			}
		}
		return out
	}

	expandSchema = func(node any, depth int, isRoot bool) any {
		v, ok := node.(map[string]any)
		if !ok {
			return deepCloneJSONValue(node)
		}
		expandedNodes++
		if budgetExceeded || expandedNodes > maxSchemaExpandedNodes {
			budgetExceeded = true
			hasUnresolvedOrCyclic = true
			return deepCloneJSONValue(v)
		}
		if refRaw, hasRef := v["$ref"]; hasRef {
			refStr, ok := refRaw.(string)
			refStr = strings.TrimSpace(refStr)
			if !ok || refStr == "" {
				hasUnresolvedOrCyclic = true
				return deepCloneJSONValue(v)
			}
			if !strings.HasPrefix(refStr, "#/$defs/") && !strings.HasPrefix(refStr, "#/definitions/") {
				hasUnresolvedOrCyclic = true
				return deepCloneJSONValue(v)
			}
			if visiting[refStr] || depth >= maxSchemaRecursionDepth || budgetExceeded || refExpansions >= maxSchemaRefExpansions || expandedNodes >= maxSchemaExpandedNodes {
				if refExpansions >= maxSchemaRefExpansions || expandedNodes >= maxSchemaExpandedNodes {
					budgetExceeded = true
				}
				hasUnresolvedOrCyclic = true
				return deepCloneJSONValue(v)
			}
			target, found := resolveLocalJSONPointer(schema, refStr)
			if !found {
				hasUnresolvedOrCyclic = true
				return deepCloneJSONValue(v)
			}
			remaining := bytesLimit - addedBytes
			est := estimateJSONNodeBytes(target, remaining, 0)
			if est > remaining {
				budgetExceeded = true
				hasUnresolvedOrCyclic = true
				return deepCloneJSONValue(v)
			}
			addedBytes += est
			refExpansions++
			visiting[refStr] = true
			resolved := expandSchema(target, depth+1, false)
			delete(visiting, refStr)

			if len(v) > 1 {
				siblings := expandSchemaFields(v, depth+1, isRoot, true)
				return mergeRefTargetWithSiblings(resolved, siblings)
			}
			return resolved
		}
		return expandSchemaFields(v, depth, isRoot, false)
	}

	expanded, ok := expandSchema(schema, 0, true).(map[string]any)
	if reqBudget != nil {
		reqBudget.remainingBytes -= addedBytes
		if reqBudget.remainingBytes < 0 {
			reqBudget.remainingBytes = 0
		}
	}
	if !ok || expanded == nil {
		return deepCloneJSONValue(schema).(map[string]any)
	}
	if hasUnresolvedOrCyclic {
		// 存在循环引用、预算超限或无法完全内联的引用时，保留顶层定义池以免上游校验器报指针失效。
		if defs, exists := schema["$defs"]; exists {
			expanded["$defs"] = deepCloneJSONValue(defs)
		}
		if definitions, exists := schema["definitions"]; exists {
			expanded["definitions"] = deepCloneJSONValue(definitions)
		}
	}
	return expanded
}

func resolveLocalJSONPointer(root map[string]any, ref string) (any, bool) {
	if !strings.HasPrefix(ref, "#/") {
		return nil, false
	}
	segs := strings.Split(ref[2:], "/")
	var cur any = root
	for _, seg := range segs {
		decoded := strings.ReplaceAll(strings.ReplaceAll(seg, "~1", "/"), "~0", "~")
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		next, exists := m[decoded]
		if !exists {
			return nil, false
		}
		cur = next
	}
	return cur, true
}

// isZeroParamToolSchema 判断工具参数模式是否声明为严格无参对象。
func isZeroParamToolSchema(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	for _, comb := range []string{"$ref", "anyOf", "oneOf", "allOf"} {
		if _, exists := schema[comb]; exists {
			return false
		}
	}
	if pp, ok := schema["patternProperties"].(map[string]any); ok && len(pp) > 0 {
		return false
	}
	typ := strings.ToLower(strings.TrimSpace(asString(schema["type"])))
	if typ != "" && typ != "object" {
		return false
	}
	if propsRaw, exists := schema["properties"]; exists && propsRaw != nil {
		props, ok := propsRaw.(map[string]any)
		if !ok || len(props) > 0 {
			return false
		}
	} else if !schemaForbidsAdditionalProperties(schema) {
		// 省略 properties 且未显式声明 additionalProperties: false 时（例如 {"type":"object"}），
		// 按 JSON Schema 规范代表允许任意键值对的自由动态对象，严禁误判为零参数工具。
		return false
	}
	if reqRaw, exists := schema["required"]; exists && reqRaw != nil {
		if reqs, ok := reqRaw.([]any); ok && len(reqs) > 0 {
			return false
		}
		if reqs, ok := reqRaw.([]string); ok && len(reqs) > 0 {
			return false
		}
	}
	// JSON Schema 2020-12 §6.5.2：声明正数 minProperties 的开放对象要求至少传入属性，绝不可归类为零参工具。
	if rawMinProps, exists := schema["minProperties"]; exists && rawMinProps != nil {
		if minProps, ok := jsonFloat64(rawMinProps); ok && !math.IsNaN(minProps) && !math.IsInf(minProps, 0) && minProps > 0 {
			return false
		}
	}
	if ap, exists := schema["additionalProperties"]; exists && ap != nil {
		switch v := ap.(type) {
		case bool:
			if v {
				return false
			}
		case map[string]any:
			// 对象形态（含空模式 {} 或具体字段模式）均表示允许额外属性，不属严格无参。
			return false
		default:
			return false
		}
	}
	return true
}

// schemaForbidsAdditionalProperties 判断工具参数模式是否显式声明 additionalProperties: false。
func schemaForbidsAdditionalProperties(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	ap, ok := schema["additionalProperties"].(bool)
	return ok && !ap
}

// schemaIsNullOnly 判断子模式是否仅表示 JSON null 类型（涵盖 type:"null"、const:null 或全 null 的 enum）。
func schemaIsNullOnly(schema map[string]any) bool {
	if schema == nil {
		return false
	}
	if _, hasProps := schema["properties"].(map[string]any); hasProps {
		return false
	}
	if schema["items"] != nil {
		return false
	}
	for _, comb := range []string{"anyOf", "oneOf", "allOf"} {
		if _, hasComb := schema[comb].([]any); hasComb {
			return false
		}
	}
	if rawType, hasType := schema["type"]; hasType && rawType != nil {
		switch t := rawType.(type) {
		case string:
			return strings.EqualFold(strings.TrimSpace(t), "null")
		case []any:
			if len(t) == 0 {
				return false
			}
			for _, item := range t {
				if !strings.EqualFold(strings.TrimSpace(asString(item)), "null") {
					return false
				}
			}
			return true
		case []string:
			if len(t) == 0 {
				return false
			}
			for _, item := range t {
				if !strings.EqualFold(strings.TrimSpace(item), "null") {
					return false
				}
			}
			return true
		default:
			return false
		}
	}
	if constVal, hasConst := schema["const"]; hasConst {
		return constVal == nil
	}
	if enumRaw, hasEnum := schema["enum"].([]any); hasEnum && len(enumRaw) > 0 {
		for _, item := range enumRaw {
			if item != nil {
				return false
			}
		}
		return true
	}
	return false
}

// schemaExpectsStringType 判断属性模式是否仅声明字符串类型（允许与 null 组合），用于 Qwen XML 保持字符串字面量不被误转型。
// 兼容 JSON Schema 2020-12 省略 type、仅通过字符串型 const 或全字符串（可含 null）enum 约束字段值的合法声明。
func schemaExpectsStringType(schema map[string]any, depth int) (wantString, allowsNull bool) {
	if schema == nil || depth >= maxSchemaRecursionDepth {
		return false, false
	}
	sawString := false
	sawNonString := false
	inspectTypeName := func(raw string) {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "":
		case "string":
			sawString = true
		case "null":
			allowsNull = true
		default:
			sawNonString = true
		}
	}
	switch t := schema["type"].(type) {
	case string:
		inspectTypeName(t)
	case []any:
		for _, item := range t {
			inspectTypeName(asString(item))
		}
	case []string:
		for _, item := range t {
			inspectTypeName(item)
		}
	}
	if constVal, hasConst := schema["const"]; hasConst {
		switch constVal.(type) {
		case string:
			sawString = true
		case nil:
			allowsNull = true
		default:
			sawNonString = true
		}
	}
	if enumRaw, hasEnum := schema["enum"]; hasEnum {
		switch ev := enumRaw.(type) {
		case []any:
			for _, item := range ev {
				switch item.(type) {
				case string:
					sawString = true
				case nil:
					allowsNull = true
				default:
					sawNonString = true
				}
			}
		case []string:
			if len(ev) > 0 {
				sawString = true
			}
		}
	}
	if _, ok := schema["properties"].(map[string]any); ok {
		sawNonString = true
	}
	if schema["items"] != nil {
		sawNonString = true
	}
	for _, comb := range []string{"anyOf", "oneOf", "allOf"} {
		if branches, ok := schema[comb].([]any); ok {
			for _, b := range branches {
				bm, ok := b.(map[string]any)
				if !ok {
					continue
				}
				if schemaIsNullOnly(bm) {
					allowsNull = true
					continue
				}
				bs, bn := schemaExpectsStringType(bm, depth+1)
				if bs {
					sawString = true
					allowsNull = allowsNull || bn
				} else {
					sawNonString = true
				}
			}
		}
	}
	return sawString && !sawNonString, allowsNull
}

// unwrapStringifiedSchemaFields 将被上游解析器错误输出为 JSON 字符串的 object/array 字段自动单层解包还原。
func unwrapStringifiedSchemaFields(obj map[string]any, schema map[string]any) map[string]any {
	out, _ := unwrapStringifiedSchemaFieldsChanged(obj, schema)
	return out
}

// unwrapStringifiedSchemaFieldsChanged 递归解包字符串化的 object/array 字段并返回是否实际发生变更，避免未变更时无谓重编码。
func unwrapStringifiedSchemaFieldsChanged(obj map[string]any, schema map[string]any) (map[string]any, bool) {
	return unwrapStringifiedSchemaFieldsDepth(obj, schema, 0)
}

func unwrapStringifiedSchemaFieldsDepth(obj map[string]any, schema map[string]any, depth int) (map[string]any, bool) {
	if obj == nil || schema == nil || depth >= maxSchemaRecursionDepth {
		return obj, false
	}
	props := extractMergedSchemaProperties(schema, depth)
	addPropSchema, _ := schema["additionalProperties"].(map[string]any)

	var out map[string]any
	changed := false
	for k, val := range obj {
		var propSchema map[string]any
		if ps, ok := props[k].(map[string]any); ok {
			propSchema = ps
		} else if addPropSchema != nil {
			propSchema = addPropSchema
		}
		if propSchema == nil {
			continue
		}
		nextVal, mod := unwrapValueBySchema(val, propSchema, depth+1)
		if mod {
			if !changed {
				out = cloneMapShallow(obj)
				changed = true
			}
			out[k] = nextVal
		}
	}
	if !changed {
		return obj, false
	}
	return out, true
}

func unwrapValueBySchema(val any, propSchema map[string]any, depth int) (any, bool) {
	if propSchema == nil || depth >= maxSchemaRecursionDepth {
		return val, false
	}
	wantObj, wantArr := schemaExpectsObjectOrArray(propSchema, 0)
	return unwrapValueBySchemaPrecomputed(val, propSchema, depth, wantObj, wantArr)
}

// collectSchemaRequiredFields 递归收集工具参数 schema（含顶层 allOf 合取分支）声明的全部必填属性名。
func collectSchemaRequiredFields(schema map[string]any, depth int) []string {
	if schema == nil || depth >= maxSchemaRecursionDepth {
		return nil
	}
	var out []string
	seen := make(map[string]struct{})
	addReq := func(k string) {
		if k == "" {
			return
		}
		if _, dup := seen[k]; !dup {
			seen[k] = struct{}{}
			out = append(out, k)
		}
	}
	if reqs, ok := schema["required"].([]any); ok {
		for _, item := range reqs {
			if s, ok := item.(string); ok {
				addReq(s)
			}
		}
	} else if reqs, ok := schema["required"].([]string); ok {
		for _, s := range reqs {
			addReq(s)
		}
	}
	if allOf, ok := schema["allOf"].([]any); ok {
		for _, branch := range allOf {
			if bm, ok := branch.(map[string]any); ok {
				for _, k := range collectSchemaRequiredFields(bm, depth+1) {
					addReq(k)
				}
			}
		}
	}
	return out
}

// missingRequiredSchemaFields 检查已解析的工具参数对象是否缺失 schema 声明的必填字段。
func missingRequiredSchemaFields(input map[string]any, schema map[string]any) []string {
	required := collectSchemaRequiredFields(schema, 0)
	if len(required) == 0 {
		return nil
	}
	var missing []string
	for _, k := range required {
		if input == nil {
			missing = append(missing, k)
			continue
		}
		if _, exists := input[k]; !exists {
			missing = append(missing, k)
		}
	}
	return missing
}

// schemaAcceptsStringValue 判断给定字符串值本身是否满足目标属性 schema 的有效分支（涵盖 type 联合、anyOf、oneOf、allOf、const、enum 与长度约束）。
// 当字符串本身已经合法时，严禁将其自动解包为对象或数组而破坏类型与 schema 契约。
func schemaAcceptsStringValue(val string, schema map[string]any, depth int) bool {
	if schema == nil || depth >= maxSchemaRecursionDepth {
		return false
	}
	if constVal, hasConst := schema["const"]; hasConst {
		cs, ok := constVal.(string)
		if !ok || cs != val {
			return false
		}
	}
	if enumRaw, hasEnum := schema["enum"].([]any); hasEnum {
		matched := false
		for _, item := range enumRaw {
			if es, ok := item.(string); ok && es == val {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if minLenRaw, hasMin := schema["minLength"]; hasMin && minLenRaw != nil {
		if minLen, ok := jsonFloat64(minLenRaw); ok && !math.IsNaN(minLen) && !math.IsInf(minLen, 0) {
			if float64(utf8.RuneCountInString(val)) < minLen {
				return false
			}
		}
	}
	if maxLenRaw, hasMax := schema["maxLength"]; hasMax && maxLenRaw != nil {
		if maxLen, ok := jsonFloat64(maxLenRaw); ok && !math.IsNaN(maxLen) && !math.IsInf(maxLen, 0) {
			if float64(utf8.RuneCountInString(val)) > maxLen {
				return false
			}
		}
	}

	hasExplicitType := false
	if rawType, exists := schema["type"]; exists && rawType != nil {
		hasExplicitType = true
		allowsString := false
		switch t := rawType.(type) {
		case string:
			allowsString = strings.EqualFold(strings.TrimSpace(t), "string")
		case []any:
			for _, item := range t {
				if strings.EqualFold(strings.TrimSpace(asString(item)), "string") {
					allowsString = true
					break
				}
			}
		case []string:
			for _, item := range t {
				if strings.EqualFold(strings.TrimSpace(item), "string") {
					allowsString = true
					break
				}
			}
		}
		if !allowsString {
			return false
		}
	}

	hasCombinator := false
	if allOf, ok := schema["allOf"].([]any); ok && len(allOf) > 0 {
		hasCombinator = true
		for _, branch := range allOf {
			bm, ok := branch.(map[string]any)
			if !ok || !schemaAcceptsStringValue(val, bm, depth+1) {
				return false
			}
		}
	}
	if anyOf, ok := schema["anyOf"].([]any); ok && len(anyOf) > 0 {
		hasCombinator = true
		matched := false
		for _, branch := range anyOf {
			if bm, ok := branch.(map[string]any); ok && schemaAcceptsStringValue(val, bm, depth+1) {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if oneOf, ok := schema["oneOf"].([]any); ok && len(oneOf) > 0 {
		hasCombinator = true
		matchedCount := 0
		for _, branch := range oneOf {
			if bm, ok := branch.(map[string]any); ok && schemaAcceptsStringValue(val, bm, depth+1) {
				matchedCount++
			}
		}
		if matchedCount == 0 {
			return false
		}
	}

	if hasExplicitType || hasCombinator {
		return true
	}
	if _, hasConst := schema["const"]; hasConst {
		return true
	}
	if _, hasEnum := schema["enum"]; hasEnum {
		return true
	}
	// 无显式 type 且无组合器时，若仅含对象或数组结构关键字（兼容省略 type 的对象/数组定义），不视为接受字符串。
	for _, k := range []string{"properties", "additionalProperties", "required", "minProperties", "maxProperties", "patternProperties", "items", "prefixItems", "minItems", "maxItems"} {
		if _, exists := schema[k]; exists {
			return false
		}
	}
	return true
}

func unwrapValueBySchemaPrecomputed(val any, propSchema map[string]any, depth int, wantObj, wantArr bool) (any, bool) {
	if propSchema == nil || depth >= maxSchemaRecursionDepth {
		return val, false
	}
	switch v := val.(type) {
	case string:
		if !wantObj && !wantArr {
			return val, false
		}
		// 若当前字符串值本身已经满足 schema 的有效分支（含联合 type、anyOf、oneOf 字符串分支），原样保留绝不解包篡改类型。
		if schemaAcceptsStringValue(v, propSchema, 0) {
			return val, false
		}
		trimmed := strings.TrimSpace(v)
		if wantObj && strings.HasPrefix(trimmed, "{") && strings.HasSuffix(trimmed, "}") {
			var decoded map[string]any
			if decodeJSONUseNumber(trimmed, &decoded) == nil && decoded != nil {
				nested, _ := unwrapStringifiedSchemaFieldsDepth(decoded, propSchema, depth+1)
				return nested, true
			}
		}
		if wantArr && strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			var decoded []any
			if decodeJSONUseNumber(trimmed, &decoded) == nil && decoded != nil {
				nested, _ := unwrapSliceBySchema(decoded, propSchema, depth+1)
				return nested, true
			}
		}
		return val, false
	case map[string]any:
		return unwrapStringifiedSchemaFieldsDepth(v, propSchema, depth+1)
	case []any:
		return unwrapSliceBySchema(v, propSchema, depth+1)
	default:
		return val, false
	}
}

func unwrapSliceBySchema(arr []any, arraySchema map[string]any, depth int) ([]any, bool) {
	itemSchema := extractArrayItemSchema(arraySchema, 0)
	if itemSchema == nil || depth >= maxSchemaRecursionDepth {
		return arr, false
	}
	wantObj, wantArr := schemaExpectsObjectOrArray(itemSchema, 0)
	var out []any
	changed := false
	for i, elem := range arr {
		nextElem, mod := unwrapValueBySchemaPrecomputed(elem, itemSchema, depth+1, wantObj, wantArr)
		if mod {
			if !changed {
				out = make([]any, len(arr))
				copy(out, arr)
				changed = true
			}
			out[i] = nextElem
		}
	}
	if !changed {
		return arr, false
	}
	return out, true
}

func extractMergedSchemaProperties(schema map[string]any, depth int) map[string]any {
	if schema == nil || depth >= maxSchemaRecursionDepth {
		return nil
	}
	var merged map[string]any
	addProps := func(p map[string]any) {
		if len(p) == 0 {
			return
		}
		if merged == nil {
			merged = make(map[string]any, len(p))
		}
		for k, v := range p {
			if _, exists := merged[k]; !exists {
				merged[k] = v
			}
		}
	}
	if props, ok := schema["properties"].(map[string]any); ok {
		addProps(props)
	}
	for _, comb := range []string{"anyOf", "oneOf", "allOf"} {
		if branches, ok := schema[comb].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok {
					addProps(extractMergedSchemaProperties(bm, depth+1))
				}
			}
		}
	}
	return merged
}

func extractArrayItemSchema(schema map[string]any, depth int) map[string]any {
	if schema == nil || depth >= maxSchemaRecursionDepth {
		return nil
	}
	if items, ok := schema["items"].(map[string]any); ok {
		return items
	}
	for _, comb := range []string{"anyOf", "oneOf", "allOf"} {
		if branches, ok := schema[comb].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok {
					if found := extractArrayItemSchema(bm, depth+1); found != nil {
						return found
					}
				}
			}
		}
	}
	return nil
}

func schemaExpectsObjectOrArray(schema map[string]any, depth int) (wantObj, wantArr bool) {
	if schema == nil || depth >= maxSchemaRecursionDepth {
		return false, false
	}
	switch t := schema["type"].(type) {
	case string:
		switch strings.ToLower(strings.TrimSpace(t)) {
		case "object":
			wantObj = true
		case "array":
			wantArr = true
		}
	case []any:
		for _, item := range t {
			switch strings.ToLower(strings.TrimSpace(asString(item))) {
			case "object":
				wantObj = true
			case "array":
				wantArr = true
			}
		}
	}
	if props, ok := schema["properties"].(map[string]any); ok && len(props) > 0 {
		wantObj = true
	}
	if _, ok := schema["additionalProperties"].(map[string]any); ok {
		wantObj = true
	}
	if schema["items"] != nil {
		wantArr = true
	}
	for _, comb := range []string{"anyOf", "oneOf", "allOf"} {
		if branches, ok := schema[comb].([]any); ok {
			for _, b := range branches {
				if bm, ok := b.(map[string]any); ok {
					bo, ba := schemaExpectsObjectOrArray(bm, depth+1)
					wantObj = wantObj || bo
					wantArr = wantArr || ba
				}
			}
		}
	}
	return wantObj, wantArr
}

// isUpstreamImageUnsupportedError 判断上游 400/422 报错是否明确表示模型仅支持纯文本、拒收图片输入。
func isUpstreamImageUnsupportedError(statusCode int, message string) bool {
	if statusCode != 400 && statusCode != 422 {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(message))
	if low == "" {
		return false
	}
	switch {
	case strings.Contains(low, "at most 0 image"),
		strings.Contains(low, "0 image(s)"),
		strings.Contains(low, "does not support image"),
		strings.Contains(low, "doesn't support image"),
		strings.Contains(low, "image input is not supported"),
		strings.Contains(low, "image inputs are not supported"),
		strings.Contains(low, "image content is not supported"),
		strings.Contains(low, "images are not supported"),
		strings.Contains(low, "unsupported content type"),
		strings.Contains(low, "not a multimodal model"),
		strings.Contains(low, "does not support multimodal"),
		strings.Contains(low, "vision is not supported"),
		strings.Contains(low, "does not support vision"):
		return true
	case strings.Contains(low, "mmproj") &&
		(strings.Contains(low, "image") || strings.Contains(low, "not loaded") || strings.Contains(low, "missing") || strings.Contains(low, "without")):
		return true
	case strings.Contains(low, "multimodal") &&
		(strings.Contains(low, "not supported") || strings.Contains(low, "disabled") || strings.Contains(low, "unsupported") || strings.Contains(low, "only text") || strings.Contains(low, "text-only")):
		return true
	case strings.Contains(low, "image_url") &&
		(strings.Contains(low, "not supported") || strings.Contains(low, "unsupported") || strings.Contains(low, "not allowed")):
		return true
	default:
		return false
	}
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

// extractChatToolPolicy 从已归一化或原始对话请求载荷中提取只读工具策略、参数模式与零参工具集合。
func extractChatToolPolicy(payload map[string]any) chatToolPolicy {
	policy := chatToolPolicy{
		allowedNames:   make(map[string]struct{}),
		toolSchemas:    make(map[string]map[string]any),
		zeroParamTools: make(map[string]struct{}),
	}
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
			var params map[string]any
			if fn, ok := tm["function"].(map[string]any); ok {
				fnName = strings.TrimSpace(asString(fn["name"]))
				params, _ = fn["parameters"].(map[string]any)
			} else {
				fnName = strings.TrimSpace(asString(tm["name"]))
				params, _ = tm["parameters"].(map[string]any)
			}
			if fnName != "" {
				policy.allowedNames[fnName] = struct{}{}
				if params != nil {
					policy.toolSchemas[fnName] = params
					if isZeroParamToolSchema(params) {
						policy.zeroParamTools[fnName] = struct{}{}
					}
				}
			}
		}
		if len(rawTools) > 0 {
			policy.hasTools = true
		}
	}
	if rawPTC, exists := payload["parallel_tool_calls"]; exists {
		if b, ok := rawPTC.(bool); ok && !b {
			policy.disableParallel = true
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
	} else if fcRaw, exists := payload["function_call"]; exists && fcRaw != nil {
		switch v := fcRaw.(type) {
		case string:
			low := strings.ToLower(strings.TrimSpace(v))
			if low == "auto" || low == "none" {
				policy.toolChoiceMode = low
			}
		case map[string]any:
			if fnName := strings.TrimSpace(asString(v["name"])); fnName != "" {
				policy.toolChoiceMode = "named"
				policy.forcedToolName = fnName
				policy.forcedAnyTool = true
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
	policy := chatToolPolicy{
		allowedNames:   make(map[string]struct{}),
		toolSchemas:    make(map[string]map[string]any),
		zeroParamTools: make(map[string]struct{}),
	}

	if raw, exists := out["stream"]; exists && raw == nil {
		delete(out, "stream")
	}

	// 记录原始请求是否采用旧版 functions/function_call 协议（且未同时提供标准 tools），供响应侧回写。
	_, origHasToolsKey := orig["tools"]
	origHasNonNilTools := origHasToolsKey && orig["tools"] != nil
	origHasLegacyFn := (orig["functions"] != nil || orig["function_call"] != nil) && !origHasNonNilTools
	if origHasLegacyFn {
		policy.legacyFunctionMode = true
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

	// 规范化 tools 数组与工具函数定义，并按裁剪后函数名做确定性去重（同名后者覆盖前者并保序）。
	var normTools []any
	if hasToolsKey {
		rawTools, ok := out["tools"].([]any)
		if !ok {
			return nil, policy, "invalid_tools", "字段 tools 必须为数组类型"
		}
		normTools = make([]any, 0, len(rawTools))
		seenFuncIdx := make(map[string]int, len(rawTools))
		reqSchemaBudget := newRequestSchemaExpandBudget()
		for i, item := range rawTools {
			tm, ok := item.(map[string]any)
			if !ok {
				return nil, policy, "invalid_tools", fmt.Sprintf("tools[%d] 必须为 JSON 对象", i)
			}
			normTool, fnName, fnSchema, isZeroParam, errCode, errMsg := normalizeToolDefinitionWithBudget(tm, i, reqSchemaBudget)
			if errMsg != "" {
				return nil, policy, errCode, errMsg
			}
			if fnName != "" {
				policy.allowedNames[fnName] = struct{}{}
				if fnSchema != nil {
					policy.toolSchemas[fnName] = fnSchema
					if isZeroParam {
						policy.zeroParamTools[fnName] = struct{}{}
					} else {
						delete(policy.zeroParamTools, fnName)
					}
				}
				if prevIdx, exists := seenFuncIdx[fnName]; exists {
					normTools[prevIdx] = normTool
					continue
				}
				seenFuncIdx[fnName] = len(normTools)
			}
			normTools = append(normTools, normTool)
		}
	}

	if len(normTools) == 0 {
		// 空 tools 时若显式要求必填或具名工具，直接返回可读中文 400；否则清除孤立字段，同时保留 toolChoiceMode（如 none）供响应侧防护。
		if rawTC, exists := out["tool_choice"]; exists {
			if tcMode, _, errCode, errMsg := normalizeToolChoiceValue(rawTC, nil); errMsg != "" {
				return nil, policy, errCode, errMsg
			} else if tcMode == "required" || tcMode == "named" {
				return nil, policy, "invalid_tool_choice", "未提供可用的工具定义（tools 为空），无法使用必填或指定函数模式的 tool_choice"
			} else if tcMode != "" {
				policy.toolChoiceMode = tcMode
			}
		}
		delete(out, "tools")
		delete(out, "tool_choice")
		delete(out, "parallel_tool_calls")
	} else {
		out["tools"] = normTools
		policy.hasTools = true
		if rawPTC, exists := out["parallel_tool_calls"]; exists {
			ptcBool, ok := rawPTC.(bool)
			if !ok {
				return nil, policy, "invalid_parallel_tool_calls", "字段 parallel_tool_calls 必须为布尔类型"
			}
			if !ptcBool {
				policy.disableParallel = true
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
	origMsgs, _ := orig["messages"].([]any)
	var normMsgs []any
	if rawMsgs, ok := out["messages"].([]any); ok {
		var errCode, errMsg string
		normMsgs, errCode, errMsg = normalizeChatHistoryMessages(rawMsgs)
		if errMsg != "" {
			return nil, policy, errCode, errMsg
		}
		out["messages"] = normMsgs
	}

	// L2：tool_choice="none"（含旧版 function_call="none"）防空回复黑洞与幽灵计费。
	if policy.toolChoiceMode == "none" {
		if !messagesContainToolInteraction(origMsgs) && !messagesContainToolInteraction(normMsgs) {
			delete(out, "tools")
			delete(out, "tool_choice")
			delete(out, "parallel_tool_calls")
		} else {
			out["messages"] = appendSystemConstraintMessage(normMsgs, toolChoiceNoneSystemHint)
		}
	}

	return out, policy, "", ""
}

func messagesContainToolInteraction(msgs []any) bool {
	for _, item := range msgs {
		mm, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role := strings.ToLower(strings.TrimSpace(asString(mm["role"])))
		if role == "tool" || role == "function" {
			return true
		}
		if tcs, ok := mm["tool_calls"].([]any); ok && len(tcs) > 0 {
			return true
		}
		if mm["function_call"] != nil {
			return true
		}
	}
	return false
}

func appendSystemConstraintMessage(msgs []any, constraint string) []any {
	out := make([]any, len(msgs))
	copy(out, msgs)
	lastSysIdx := -1
	for i, item := range out {
		if mm, ok := item.(map[string]any); ok {
			if strings.EqualFold(strings.TrimSpace(asString(mm["role"])), "system") {
				lastSysIdx = i
			}
		}
	}
	if lastSysIdx >= 0 {
		sysCopy := cloneMapShallow(out[lastSysIdx].(map[string]any))
		switch c := sysCopy["content"].(type) {
		case string:
			if !strings.Contains(c, constraint) {
				if strings.TrimSpace(c) == "" {
					sysCopy["content"] = constraint
				} else {
					sysCopy["content"] = c + "\n" + constraint
				}
			}
		case []any:
			parts := make([]any, len(c), len(c)+1)
			copy(parts, c)
			parts = append(parts, map[string]any{"type": "text", "text": "\n" + constraint})
			sysCopy["content"] = parts
		default:
			sysCopy["content"] = constraint
		}
		out[lastSysIdx] = sysCopy
		return out
	}
	prepended := make([]any, 0, len(out)+1)
	prepended = append(prepended, map[string]any{"role": "system", "content": constraint})
	prepended = append(prepended, out...)
	return prepended
}

// normalizeToolDefinition 归一化单条工具声明：补齐 type:"function"、展开局部 $ref、补齐空 parameters 及校验 strict。
// 是否为零参数工具在补齐默认空 properties 之前基于原始声明判定，避免将省略 properties 的自由对象 {"type":"object"} 误判为零参。
func normalizeToolDefinition(raw map[string]any, idx int) (map[string]any, string, map[string]any, bool, string, string) {
	return normalizeToolDefinitionWithBudget(raw, idx, nil)
}

func normalizeToolDefinitionWithBudget(raw map[string]any, idx int, reqBudget *schemaExpandBudget) (map[string]any, string, map[string]any, bool, string, string) {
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
			return nil, "", nil, false, "invalid_tools", fmt.Sprintf("tools[%d] 缺少必填字段 type 或 function", idx)
		}
	} else {
		tool["type"] = typ
	}

	// 非 function 扩展工具（如自定义内置工具）保持透传。
	if typ != "function" {
		return tool, "", nil, false, "", ""
	}

	rawFn, ok := tool["function"].(map[string]any)
	if !ok || rawFn == nil {
		return nil, "", nil, false, "invalid_tools", fmt.Sprintf("tools[%d].function 必须为 JSON 对象", idx)
	}
	fn := cloneMapShallow(rawFn)
	name := strings.TrimSpace(asString(fn["name"]))
	if name == "" {
		return nil, "", nil, false, "invalid_tools", fmt.Sprintf("tools[%d].function.name 不能为空", idx)
	}
	fn["name"] = name

	if strictVal, exists := fn["strict"]; exists {
		if strictVal == nil {
			delete(fn, "strict")
		} else if _, ok := strictVal.(bool); !ok {
			return nil, "", nil, false, "invalid_tools", fmt.Sprintf("tools[%d].function.strict 必须为布尔类型", idx)
		}
	}

	var normParams map[string]any
	isZeroParam := false
	params, exists := fn["parameters"]
	if !exists || params == nil {
		normParams = map[string]any{"type": "object", "properties": map[string]any{}}
		isZeroParam = true
	} else {
		pm, ok := params.(map[string]any)
		if !ok {
			return nil, "", nil, false, "invalid_tools", fmt.Sprintf("tools[%d].function.parameters 必须为 JSON 对象", idx)
		}
		normParams = inlineLocalSchemaRefsWithBudget(pm, reqBudget)
		isZeroParam = isZeroParamToolSchema(normParams)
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
	}
	fn["parameters"] = normParams

	tool["function"] = fn
	return tool, name, normParams, isZeroParam, "", ""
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
				// 严格按前序 assistant.tool_calls 的原始声明顺序逐槽输出：
				// 已匹配槽位原位保留真实回执，缺失槽位原位补取消/缺失占位，多余/重复项统一在闭环后降级为孤儿。
				ordered, extras := alignToolResponsesWithPending(group, pending)
				for _, m := range ordered {
					out = append(out, m)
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
	// 清理显式 null 的 tool_calls 与 function_call，防严格推理引擎类型校验报错。
	if v, exists := msg["tool_calls"]; exists && v == nil {
		delete(msg, "tool_calls")
	}
	if v, exists := msg["function_call"]; exists && v == nil {
		delete(msg, "function_call")
	}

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
				// 保留标准 tool_calls 时同步清理冗余 function_call，防双字段冲突。
				delete(msg, "function_call")
				// 带 tool_calls 的 assistant 若 content 为 null 或缺失，归一为空串防 Jinja 模板 None 拼接报错。
				if content, exists := msg["content"]; !exists || content == nil {
					msg["content"] = ""
				}
			}
		}
	}
}

// normalizeHistoryToolArguments 确保历史 tool_calls.function.arguments 恒为合法顶层 JSON 对象字符串，防上游 Jinja fromjson.items() 崩溃。
func normalizeHistoryToolArguments(raw any) string {
	norm := normalizeToolArgumentsJSON(raw)
	if strings.HasPrefix(strings.TrimSpace(norm), "{") && json.Valid([]byte(norm)) {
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

func alignToolResponsesWithPending(group []map[string]any, pending []pendingToolCall) (ordered []map[string]any, extras []map[string]any) {
	knownIDs := make(map[string]struct{}, len(pending))
	for _, p := range pending {
		knownIDs[p.id] = struct{}{}
	}
	assigned := make([]map[string]any, len(pending))
	unmatchedMsgs := make([]map[string]any, 0)

	// 先按显式 tool_call_id 顺序查找首个未占用且同 id 的槽位（兼容单条助手消息存在重复 tool_call.id）。
	for _, msg := range group {
		tid := strings.TrimSpace(asString(msg["tool_call_id"]))
		if tid != "" {
			if _, exists := knownIDs[tid]; exists {
				targetIdx := -1
				for idx, p := range pending {
					if assigned[idx] == nil && p.id == tid {
						targetIdx = idx
						break
					}
				}
				if targetIdx >= 0 {
					msg["tool_call_id"] = tid
					assigned[targetIdx] = msg
				} else {
					// 同 id 所有槽位均已配对，多余重复回执降级为上下文，避免触发上游校验失败。
					extras = append(extras, msg)
				}
				continue
			}
		}
		unmatchedMsgs = append(unmatchedMsgs, msg)
	}

	// 再对缺少 tool_call_id 的回执分三步严格归属；带有未知非空 tool_call_id 的直接归为孤儿：
	// 1）具名回执优先精确区分大小写匹配同名待决槽位；
	// 2）未精确命中的具名回执仅允许唯一无歧义的大小写不敏感匹配，明确不匹配或有大小写歧义时归入孤儿 extras，绝不回退位置错配不同函数；
	// 3）仅真正无名（name 为空）且无 ID 的旧版回执保留位置回填兼容。
	namedNoID := make([]map[string]any, 0)
	anonNoID := make([]map[string]any, 0)
	for _, msg := range unmatchedMsgs {
		tid := strings.TrimSpace(asString(msg["tool_call_id"]))
		if tid != "" {
			extras = append(extras, msg)
			continue
		}
		if strings.TrimSpace(asString(msg["name"])) != "" {
			namedNoID = append(namedNoID, msg)
		} else {
			anonNoID = append(anonNoID, msg)
		}
	}

	// Pass 2a：具名无 ID 回执优先按区分大小写精确名称匹配。
	remainingNamed := make([]map[string]any, 0)
	for _, msg := range namedNoID {
		msgName := strings.TrimSpace(asString(msg["name"]))
		targetIdx := -1
		for idx, p := range pending {
			if assigned[idx] == nil && p.name == msgName {
				targetIdx = idx
				break
			}
		}
		if targetIdx >= 0 {
			msg["tool_call_id"] = pending[targetIdx].id
			assigned[targetIdx] = msg
		} else {
			remainingNamed = append(remainingNamed, msg)
		}
	}

	// Pass 2b：仅在未占用槽位中存在唯一无歧义的大小写折叠函数名时允许回退匹配；否则归入孤儿 extras。
	for _, msg := range remainingNamed {
		msgName := strings.TrimSpace(asString(msg["name"]))
		targetIdx := -1
		matchedName := ""
		ambiguous := false
		for idx, p := range pending {
			if assigned[idx] == nil && strings.EqualFold(p.name, msgName) {
				if targetIdx < 0 {
					targetIdx = idx
					matchedName = p.name
				} else if p.name != matchedName {
					ambiguous = true
					break
				}
			}
		}
		if targetIdx >= 0 && !ambiguous {
			msg["tool_call_id"] = pending[targetIdx].id
			assigned[targetIdx] = msg
		} else {
			extras = append(extras, msg)
		}
	}

	// Pass 2c：真正无名且无 ID 的旧版回执按剩余未占槽位顺序回填。
	for _, msg := range anonNoID {
		targetIdx := -1
		for idx := range pending {
			if assigned[idx] == nil {
				targetIdx = idx
				break
			}
		}
		if targetIdx >= 0 {
			msg["tool_call_id"] = pending[targetIdx].id
			assigned[targetIdx] = msg
		} else {
			extras = append(extras, msg)
		}
	}

	ordered = make([]map[string]any, 0, len(pending))
	for idx, p := range pending {
		if assigned[idx] != nil {
			ordered = append(ordered, assigned[idx])
		} else {
			ordered = append(ordered, map[string]any{
				"role":         "tool",
				"tool_call_id": p.id,
				"content":      "[工具调用已取消或未返回结果]",
			})
		}
	}
	return ordered, extras
}

// buildSimulationToolInput 根据工具参数 schema 生成明确标注演练且符合基本类型契约的合成参数对象：
// 零参或无必填字段返回空对象 {}，存在必填字段时按声明类型构造最小占位值（不执行真实工具）。
func buildSimulationToolInput(schema map[string]any) map[string]any {
	out := map[string]any{}
	if len(schema) == 0 {
		return out
	}
	rawReq, ok := schema["required"].([]any)
	if !ok || len(rawReq) == 0 {
		return out
	}
	props, _ := schema["properties"].(map[string]any)
	for _, item := range rawReq {
		fieldName := strings.TrimSpace(asString(item))
		if fieldName == "" {
			continue
		}
		var fieldSchema map[string]any
		if props != nil {
			fieldSchema, _ = props[fieldName].(map[string]any)
		}
		out[fieldName] = buildSimulationSchemaValue(fieldSchema)
	}
	return out
}

func buildSimulationSchemaValue(schema map[string]any) any {
	if schema == nil {
		return "simulation"
	}
	if enumVals, ok := schema["enum"].([]any); ok && len(enumVals) > 0 {
		return enumVals[0]
	}
	typ := strings.ToLower(strings.TrimSpace(asString(schema["type"])))
	switch typ {
	case "integer", "number":
		return 0
	case "boolean":
		return false
	case "array":
		return []any{}
	case "object":
		return map[string]any{}
	default:
		return "simulation"
	}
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
	// 若尾部还紧跟第二个 JSON 对象（含相邻拼接或逗号分隔，无论后半是否截断），绝不贸然剥离丢弃后半部分。
	rest := strings.TrimSpace(s[end:])
	restAfterCommas := strings.TrimSpace(strings.TrimLeft(rest, ", \t\r\n"))
	if strings.HasPrefix(rest, "{") || strings.HasPrefix(restAfterCommas, "{") {
		return "", false
	}
	return cand, true
}

// normalizeToolArgumentsJSONForFinish 在 finish_reason="length" 截断时保留空参、null 与纯包装残串为空串或原截断文本，绝不伪造 "{}"。
func normalizeToolArgumentsJSONForFinish(raw any, isLengthTrunc bool) string {
	if !isLengthTrunc {
		return normalizeToolArgumentsJSON(raw)
	}
	switch v := raw.(type) {
	case nil:
		return ""
	case string:
		trimmed := strings.TrimSpace(v)
		if trimmed == "" || trimmed == "null" {
			return ""
		}
		if json.Valid([]byte(trimmed)) {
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
			return ""
		}
		if strings.HasPrefix(cleaned, "{") && strings.HasSuffix(cleaned, "}") && json.Valid([]byte(cleaned)) {
			return cleaned
		}
		if extracted, ok := extractBalancedJSONObject(cleaned); ok {
			return extracted
		}
		return trimmed
	default:
		b, err := marshalJSONNoEscape(v)
		if err != nil || len(b) == 0 || string(b) == "null" {
			return ""
		}
		return string(b)
	}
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
		fr := strings.TrimSpace(asString(ch["finish_reason"]))
		isLengthTrunc := strings.EqualFold(fr, "length")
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
					normArgs := normalizeToolArgumentsJSONForFinish(fn["arguments"], isLengthTrunc)
					if curArgs, ok := fn["arguments"].(string); !ok || curArgs != normArgs {
						fn["arguments"] = normArgs
						changed = true
					}
				}
			}
			if fr == "" || fr == "stop" {
				ch["finish_reason"] = "tool_calls"
				changed = true
			}
		} else if fc, ok := msg["function_call"].(map[string]any); ok && fc != nil {
			normArgs := normalizeToolArgumentsJSONForFinish(fc["arguments"], isLengthTrunc)
			if curArgs, ok := fc["arguments"].(string); !ok || curArgs != normArgs {
				fc["arguments"] = normArgs
				changed = true
			}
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
	qwenXMLFuncRe  = regexp.MustCompile(`(?s)<function=([^>\s]+)>\s*(.*?)\s*</function>`)
	qwenXMLParamRe = regexp.MustCompile(`(?s)<parameter=([^>\s]+)>(.*?)</parameter>`)
)

type parsedFallbackCall struct {
	name string
	args string
}

// decodeJSONUseNumber 使用 json.Decoder.UseNumber() 严格解码单个顶层 JSON 值，
// 避免超过 53 位的雪花大整数经 float64 丢失精度，同时拒绝任何含非空白尾随内容的粘连或截断串。
func decodeJSONUseNumber(raw string, dst any) error {
	if !json.Valid([]byte(raw)) {
		return errors.New("非法 JSON 文本")
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); !errors.Is(err, io.EOF) {
		return errors.New("JSON 存在多余尾随内容")
	}
	return nil
}

func parseFallbackToolCallFromMap(obj map[string]any, allowedNames map[string]struct{}) (call parsedFallbackCall, hasName bool, allowed bool) {
	if obj == nil {
		return parsedFallbackCall{}, false, false
	}
	name := strings.TrimSpace(asString(obj["name"]))
	argsVal := obj["arguments"]
	if name == "" {
		if fn, ok := obj["function"].(map[string]any); ok {
			name = strings.TrimSpace(asString(fn["name"]))
			if argsVal == nil {
				argsVal = fn["arguments"]
			}
		}
	}
	if name == "" {
		return parsedFallbackCall{}, false, false
	}
	if _, ok := allowedNames[name]; !ok {
		return parsedFallbackCall{}, true, false
	}
	if argsVal == nil && obj["parameters"] != nil {
		argsVal = obj["parameters"]
	}
	return parsedFallbackCall{
		name: name,
		args: normalizeToolArgumentsJSON(argsVal),
	}, true, true
}

// trimSingleXMLBoundaryNewline 仅剥离 Qwen XML <parameter=k>\n...\n</parameter> 排版引入的首尾各最多一个换行，
// 严格保留字符串前导缩进空格、制表符与多行空行，避免静默破坏代码或补丁入参。
func trimSingleXMLBoundaryNewline(raw string) string {
	s := raw
	if strings.HasPrefix(s, "\r\n") {
		s = s[2:]
	} else if strings.HasPrefix(s, "\n") {
		s = s[1:]
	}
	if strings.HasSuffix(s, "\r\n") {
		s = s[:len(s)-2]
	} else if strings.HasSuffix(s, "\n") {
		s = s[:len(s)-1]
	}
	return s
}

func parseQwenXMLToolCallMatch(nameRaw, bodyRaw string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) (parsedFallbackCall, bool) {
	name := strings.TrimSpace(nameRaw)
	if _, allowed := allowedNames[name]; !allowed {
		return parsedFallbackCall{}, false
	}
	var schema map[string]any
	if toolSchemas != nil {
		schema = toolSchemas[name]
	}
	props := extractMergedSchemaProperties(schema, 0)
	var addPropSchema map[string]any
	if schema != nil {
		addPropSchema, _ = schema["additionalProperties"].(map[string]any)
	}
	paramsObj := make(map[string]any)
	for _, pm := range qwenXMLParamRe.FindAllStringSubmatch(bodyRaw, -1) {
		key := strings.TrimSpace(pm[1])
		rawBody := pm[2]
		valTrimmed := strings.TrimSpace(rawBody)
		if key == "" {
			continue
		}
		var propSchema map[string]any
		if ps, ok := props[key].(map[string]any); ok {
			propSchema = ps
		} else if addPropSchema != nil {
			propSchema = addPropSchema
		}
		if wantStr, allowNull := schemaExpectsStringType(propSchema, 0); wantStr {
			if allowNull && valTrimmed == "null" {
				paramsObj[key] = nil
			} else {
				paramsObj[key] = trimSingleXMLBoundaryNewline(rawBody)
			}
			continue
		}
		var decoded any
		if valTrimmed != "" && decodeJSONUseNumber(valTrimmed, &decoded) == nil {
			paramsObj[key] = decoded
		} else {
			paramsObj[key] = valTrimmed
		}
	}
	return parsedFallbackCall{
		name: name,
		args: normalizeToolArgumentsJSON(paramsObj),
	}, true
}

// parseSingleToolCallBody 严格解析仅包含单条调用的 <tool_call> 标签体（支持 JSON 形态与 Qwen XML 形态），
// 拒绝静默吞掉同标签内尾随的第二条对象或截断残串。
func parseSingleToolCallBody(body string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) (parsedFallbackCall, bool) {
	trimmed := stripToolArgWrappers(body)
	if trimmed == "" {
		return parsedFallbackCall{}, false
	}

	// 1. JSON 形态：{"name": "...", "arguments": {...}|"..."}
	if strings.HasPrefix(trimmed, "{") {
		cand := trimmed
		if !json.Valid([]byte(cand)) {
			extracted, ok := extractBalancedJSONObject(cand)
			if !ok {
				return parsedFallbackCall{}, false
			}
			cand = extracted
		}
		var obj map[string]any
		if decodeJSONUseNumber(cand, &obj) == nil && obj != nil {
			if call, _, ok := parseFallbackToolCallFromMap(obj, allowedNames); ok {
				return call, true
			}
		}
	}

	// 2. Qwen3/Qwen4 XML 形态：<function=name><parameter=k>v</parameter></function>
	if matches := qwenXMLFuncRe.FindAllStringSubmatch(trimmed, -1); len(matches) == 1 && len(matches[0]) == 3 {
		return parseQwenXMLToolCallMatch(matches[0][1], matches[0][2], allowedNames, toolSchemas)
	}

	return parsedFallbackCall{}, false
}

// parseToolCallBodyJSON 仅解析以 '{' 开头的单条/多条相邻 JSON 工具调用；未以 '{' 开头时 O(1) 立即返回。
func parseToolCallBodyJSON(trimmed string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) ([]parsedFallbackCall, bool) {
	if !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	remaining := trimmed
	var calls []parsedFallbackCall
	streamOK := true
	decodedCount := 0
	for {
		remaining = strings.TrimSpace(remaining)
		if remaining == "" {
			break
		}
		if decodedCount > 0 && strings.HasPrefix(remaining, ",") {
			remaining = strings.TrimSpace(remaining[1:])
			if remaining == "" {
				streamOK = false
				break
			}
		}
		dec := json.NewDecoder(strings.NewReader(remaining))
		dec.UseNumber()
		var obj map[string]any
		if err := dec.Decode(&obj); err != nil || obj == nil {
			streamOK = false
			break
		}
		consumed := int(dec.InputOffset())
		if consumed <= 0 || consumed > len(remaining) {
			streamOK = false
			break
		}
		remaining = remaining[consumed:]
		decodedCount++
		call, hasName, allowed := parseFallbackToolCallFromMap(obj, allowedNames)
		if !hasName {
			streamOK = false
			break
		}
		if allowed {
			calls = append(calls, call)
		}
	}
	if streamOK && decodedCount > 0 {
		if len(calls) > 0 {
			return calls, true
		}
		return nil, false
	}
	// 若并非多对象粘连（extractBalancedJSONObject 会拒绝后随 '{' 或逗号+'{' 的粘连或截断串），允许剥离单对象尾噪。
	if single, ok := parseSingleToolCallBody(trimmed, allowedNames, toolSchemas); ok {
		return []parsedFallbackCall{single}, true
	}
	return nil, false
}

// parseToolCallBodyXML 解析 Qwen3/Qwen4 XML 形态（严格锚定 <function= 开头且块间/尾部仅允许空白或逗号，
// 防止将前置字面 <tool_call> 到真实调用之间的正文吞噬，或误把教学示例中的 XML 片段当成工具调用）。
func parseToolCallBodyXML(trimmed string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) ([]parsedFallbackCall, bool) {
	if !strings.HasPrefix(trimmed, "<function=") || !strings.Contains(trimmed, "</function>") {
		return nil, false
	}
	idxMatches := qwenXMLFuncRe.FindAllStringSubmatchIndex(trimmed, -1)
	if len(idxMatches) == 0 {
		return nil, false
	}
	pos := 0
	var calls []parsedFallbackCall
	for _, m := range idxMatches {
		if len(m) != 6 {
			return nil, false
		}
		gap := strings.TrimSpace(trimmed[pos:m[0]])
		if gap != "" && gap != "," {
			return nil, false
		}
		fnName := trimmed[m[2]:m[3]]
		fnBody := trimmed[m[4]:m[5]]
		call, ok := parseQwenXMLToolCallMatch(fnName, fnBody, allowedNames, toolSchemas)
		if !ok {
			return nil, false
		}
		calls = append(calls, call)
		pos = m[1]
	}
	if tail := strings.TrimSpace(trimmed[pos:]); tail != "" && tail != "," {
		return nil, false
	}
	if len(calls) > 0 {
		return calls, true
	}
	return nil, false
}

// parseToolCallBody 解析单个 <tool_call> 标签体，支持单条调用以及同标签内连续相邻的多条顶层 JSON 或 Qwen XML 调用；
// 若遇到双对象粘连后半截断则整体拒绝，不静默丢弃后半段调用。
func parseToolCallBody(body string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) ([]parsedFallbackCall, bool) {
	trimmed := stripToolArgWrappers(body)
	if trimmed == "" {
		return nil, false
	}
	if strings.HasPrefix(trimmed, "{") {
		return parseToolCallBodyJSON(trimmed, allowedNames, toolSchemas)
	}
	return parseToolCallBodyXML(trimmed, allowedNames, toolSchemas)
}

// looksLikeToolCallBodyPrefix 快速判定某未闭合标签残余去掉空白与围栏后是否呈工具调用体特征（用于 length 截断判定）。
func looksLikeToolCallBodyPrefix(rawBody string) bool {
	trimmed := strings.TrimSpace(rawBody)
	if trimmed == "" {
		return true
	}
	if strings.HasPrefix(trimmed, "```") {
		if nl := strings.IndexByte(trimmed, '\n'); nl >= 0 {
			trimmed = strings.TrimSpace(trimmed[nl+1:])
		} else {
			return true
		}
	}
	if trimmed == "" {
		return true
	}
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "<function=") || strings.HasPrefix(trimmed, "<function")
}

// hasUnclosedToolCallTag 检测文本中是否存在未闭合的 <tool_call> 且其尾部呈工具调用体特征（用于 finish_reason="length" 保留截断标记）。
func hasUnclosedToolCallTag(text string) bool {
	idx := strings.LastIndex(text, toolCallOpenTag)
	if idx < 0 {
		return false
	}
	tail := text[idx+len(toolCallOpenTag):]
	if strings.Contains(tail, toolCallCloseTag) {
		return false
	}
	return looksLikeToolCallBodyPrefix(tail)
}

// resolveClosedToolCallSegment 在单个已闭合的 <tool_call>...body...</tool_call> 区间内安全线性推进内层嵌套 <tool_call>：
// 1）JSON 与 Qwen XML 形态均先做 O(1) 前缀快筛（"{" 与 "<function="），不吞噬前置自然语言正文；
// 2）统一受累计扫描字节预算保护，遇海量病态嵌套 `<tool_call>` 时直跳最内层，确保最坏复杂度严格线性。
func resolveClosedToolCallSegment(
	ctx context.Context,
	body string,
	allowedNames map[string]struct{},
	toolSchemas map[string]map[string]any,
) (prefixPlain string, calls []parsedFallbackCall, matched bool) {
	hasXML := strings.Contains(body, "<function=") && strings.Contains(body, "</function>")
	scanBudget := max(len(body)*2, 64<<10)
	curOffset := 0

	for {
		if ctx != nil && ctx.Err() != nil {
			return "", nil, false
		}
		sub := body[curOffset:]
		trimmed := stripToolArgWrappers(sub)
		if strings.HasPrefix(trimmed, "{") {
			if parsed, ok := parseToolCallBodyJSON(trimmed, allowedNames, toolSchemas); ok {
				return body[:curOffset], parsed, true
			}
			scanBudget -= len(sub)
		} else if hasXML && strings.HasPrefix(trimmed, "<function=") {
			if parsed, ok := parseToolCallBodyXML(trimmed, allowedNames, toolSchemas); ok {
				return body[:curOffset], parsed, true
			}
			scanBudget -= len(sub)
		}

		innerRel := strings.Index(sub, toolCallOpenTag)
		if innerRel < 0 {
			return "", nil, false
		}
		if scanBudget <= 0 {
			// 病态重复 `<tool_call>` 嵌套耗尽预算时，直接跳转至最内层 `<tool_call>` 仅再试最后一次，确保 O(N) 上界。
			lastRel := strings.LastIndex(sub, toolCallOpenTag)
			if lastRel > innerRel {
				curOffset += lastRel + len(toolCallOpenTag)
				lastSub := body[curOffset:]
				lastTrim := stripToolArgWrappers(lastSub)
				if strings.HasPrefix(lastTrim, "{") {
					if parsed, ok := parseToolCallBodyJSON(lastTrim, allowedNames, toolSchemas); ok {
						return body[:curOffset], parsed, true
					}
				} else if hasXML && strings.HasPrefix(lastTrim, "<function=") {
					if parsed, ok := parseToolCallBodyXML(lastTrim, allowedNames, toolSchemas); ok {
						return body[:curOffset], parsed, true
					}
				}
			}
			return "", nil, false
		}
		curOffset += innerRel + len(toolCallOpenTag)
	}
}

// extractToolCallTagsFromText 提取文本中命中白名单的 <tool_call> 块，返回剩余文本与调用列表；
// 若正文前置了未闭合字面 <tool_call> 说明并后跟真实调用，吐出前段说明文本并从内层 <tool_call> 恢复解析。
func extractToolCallTagsFromText(text string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) (remaining string, calls []parsedFallbackCall) {
	return extractToolCallTagsFromTextCtx(context.Background(), text, allowedNames, toolSchemas)
}

func extractToolCallTagsFromTextCtx(ctx context.Context, text string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) (remaining string, calls []parsedFallbackCall) {
	if !strings.Contains(text, toolCallOpenTag) {
		return text, nil
	}
	var sb strings.Builder
	pos := 0
	for pos < len(text) {
		if ctx != nil && ctx.Err() != nil {
			sb.WriteString(text[pos:])
			break
		}
		openRel := strings.Index(text[pos:], toolCallOpenTag)
		if openRel < 0 {
			sb.WriteString(text[pos:])
			break
		}
		openAbs := pos + openRel
		bodyStart := openAbs + len(toolCallOpenTag)
		closeRel := strings.Index(text[bodyStart:], toolCallCloseTag)
		if closeRel < 0 {
			sb.WriteString(text[pos:])
			break
		}
		closeAbs := bodyStart + closeRel
		body := text[bodyStart:closeAbs]
		if prefixPlain, parsed, ok := resolveClosedToolCallSegment(ctx, body, allowedNames, toolSchemas); ok {
			if prefixPlain == "" {
				sb.WriteString(text[pos:openAbs])
			} else {
				// 前置字面 <tool_call> 与说明文本须完整保留（不含触发成功解析的最内层 <tool_call>）。
				prefixEnd := len(prefixPlain) - len(toolCallOpenTag)
				if prefixEnd < 0 {
					prefixEnd = 0
				}
				sb.WriteString(text[pos:bodyStart])
				sb.WriteString(prefixPlain[:prefixEnd])
			}
			calls = append(calls, parsed...)
			pos = closeAbs + len(toolCallCloseTag)
			continue
		}
		endAbs := closeAbs + len(toolCallCloseTag)
		sb.WriteString(text[pos:endAbs])
		pos = endAbs
	}
	if len(calls) == 0 {
		return text, nil
	}
	return strings.TrimSpace(sb.String()), calls
}

// extractFallbackToolCallsFromCompletion 在上游未返回结构化 tool_calls 时，尝试从正文或思考尾部提取合规 <tool_call> 块。
func extractFallbackToolCallsFromCompletion(completion map[string]any, policy chatToolPolicy) bool {
	if !policy.allowFallbackTextParse || len(policy.allowedNames) == 0 {
		return false
	}
	effectiveAllowed := policy.effectiveResponseAllowedNames()
	if len(effectiveAllowed) == 0 {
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
		remContent, calls := extractToolCallTagsFromText(content, effectiveAllowed, policy.toolSchemas)
		if len(calls) > 0 {
			if policy.disableParallel && len(calls) > 1 {
				calls = calls[:1]
			}
			msg["content"] = remContent
			msg["tool_calls"] = buildNormalizedToolCallSlice(calls)
			if fr := strings.TrimSpace(asString(ch["finish_reason"])); fr == "" || fr == "stop" {
				ch["finish_reason"] = "tool_calls"
			}
			changed = true
			continue
		}

		// 若正文为空而思考字段尾部泄露了 <tool_call>，仅在命中有效允许工具集合时兜底提取。
		if strings.TrimSpace(content) == "" {
			reasoning := asString(msg["reasoning_content"])
			if reasoning == "" {
				reasoning = asString(msg["reasoning"])
			}
			remReasoning, rCalls := extractToolCallTagsFromText(reasoning, effectiveAllowed, policy.toolSchemas)
			if len(rCalls) > 0 {
				if policy.disableParallel && len(rCalls) > 1 {
					rCalls = rCalls[:1]
				}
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

// containsDSMLInternalTag 检测上游解析器泄漏的内部 DSML 标签片段（双协议与 4KiB/16KiB 阈值前后统一口径，仅匹配带尖括号的内部标记）。
func containsDSMLInternalTag(s string) bool {
	return strings.Contains(s, "<｜DSML｜") ||
		strings.Contains(s, "</｜DSML｜") ||
		strings.Contains(s, "<|DSML|") ||
		strings.Contains(s, "</|DSML|")
}

const maxZeroParamDSMLGraceBytes = 16

var dsmlTagMarkers = []string{
	"<｜DSML｜",
	"</｜DSML｜",
	"<|DSML|",
	"</|DSML|",
}

// containsDSMLIncremental 仅检查新到达分片 next 以及 prev 尾部最多 32 字节与 next 头部 32 字节的衔接缝隙，
// 配合槽位 seenDSML 布尔状态将零参流式 DSML 扫描复杂度从 O(N^2) 降至严格 O(N)。
func containsDSMLIncremental(prev, next string) bool {
	if next == "" {
		return false
	}
	if containsDSMLInternalTag(next) {
		return true
	}
	if prev == "" {
		return false
	}
	const seamHalfBytes = 32
	tail := prev
	if len(tail) > seamHalfBytes {
		tail = tail[len(tail)-seamHalfBytes:]
	}
	head := next
	if len(head) > seamHalfBytes {
		head = head[:seamHalfBytes]
	}
	return containsDSMLInternalTag(tail + head)
}

// containsDSMLAcrossBoundary 检测 prev、next 及其衔接边界（最多 32+32 字节窗口）是否含 DSML 内部标签，
// 防止标记恰好在溢出边界被跨帧拆断时漏检；口径严格对齐 containsDSMLInternalTag，不误伤普通文本 "|DSML|"。
func containsDSMLAcrossBoundary(prev, next string) bool {
	if containsDSMLInternalTag(prev) || containsDSMLInternalTag(next) {
		return true
	}
	return containsDSMLIncremental(prev, next)
}

// hasTrailingDSMLPrefix 检测 prev 与 next 拼接尾部是否命中任一 DSML 内部标记的真前缀，
// 供双协议零参缓冲刚越过 4KiB/16KiB 阈值时宽限最多 16 字节等待后续小词元确认。
func hasTrailingDSMLPrefix(prev, next string) bool {
	const tailWindow = maxZeroParamDSMLGraceBytes
	tail := next
	if len(tail) > tailWindow {
		tail = tail[len(tail)-tailWindow:]
	} else if len(prev) > 0 && len(tail) < tailWindow {
		need := tailWindow - len(tail)
		if len(prev) > need {
			prev = prev[len(prev)-need:]
		}
		tail = prev + tail
	}
	if tail == "" {
		return false
	}
	for _, marker := range dsmlTagMarkers {
		if trailingTagPrefixLen(tail, marker) > 0 {
			return true
		}
	}
	return false
}

// cleanZeroParamToolArguments 清洗严格零参数工具在强制模式下被上游注入的同名垃圾键、DSML 标签或非法额外键。
func cleanZeroParamToolArguments(toolName, rawArgs string, schema map[string]any) (string, bool) {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" || trimmed == "null" {
		return "{}", rawArgs != "{}"
	}
	if containsDSMLInternalTag(trimmed) {
		return "{}", true
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil || obj == nil {
		return trimmed, false
	}
	if len(obj) == 0 {
		return "{}", rawArgs != "{}"
	}
	if ap, ok := schema["additionalProperties"].(bool); ok && !ap {
		return "{}", true
	}
	allEmptyOrNull := true
	for k, v := range obj {
		if strings.EqualFold(strings.TrimSpace(k), strings.TrimSpace(toolName)) {
			return "{}", true
		}
		if s, ok := v.(string); ok {
			if containsDSMLInternalTag(s) || strings.Contains(s, "<tool_call>") {
				return "{}", true
			}
			if strings.TrimSpace(s) != "" {
				allEmptyOrNull = false
			}
		} else if v != nil {
			allEmptyOrNull = false
		}
	}
	if allEmptyOrNull {
		return "{}", true
	}
	return trimmed, false
}

// applyPolicyToChatCompletion 对非流式响应统一执行 <tool_call> 兜底提取、禁工具拦截、白名单过滤、零参清理、字符串化字段解包与旧版回写。
func applyPolicyToChatCompletion(completion map[string]any, policy chatToolPolicy) bool {
	changed := extractFallbackToolCallsFromCompletion(completion, policy)

	choices, ok := completion["choices"].([]any)
	if !ok {
		return changed
	}
	for _, item := range choices {
		ch, ok := item.(map[string]any)
		if !ok {
			continue
		}
		msg, ok := ch["message"].(map[string]any)
		if !ok {
			continue
		}
		fr := strings.TrimSpace(asString(ch["finish_reason"]))
		isLengthTrunc := strings.EqualFold(fr, "length")

		// L2：tool_choice="none"（含旧版 function_call="none"）在响应侧强制拦截并丢弃上游违规吐出的全部工具调用。
		if policy.toolChoiceMode == "none" {
			hadAny := false
			if _, exists := msg["tool_calls"]; exists {
				delete(msg, "tool_calls")
				hadAny = true
			}
			if _, exists := msg["function_call"]; exists {
				delete(msg, "function_call")
				hadAny = true
			}
			if fr == "tool_calls" || fr == "function_call" {
				ch["finish_reason"] = "stop"
				hadAny = true
			}
			if hadAny {
				changed = true
			}
			continue
		}

		if rawTCs, ok := msg["tool_calls"].([]any); ok && len(rawTCs) > 0 {
			// 1. L4：同时落实请求工具白名单、显式具名 tool_choice 过滤以及 parallel_tool_calls=false 数量上限。
			filtered := make([]any, 0, len(rawTCs))
			for _, tcItem := range rawTCs {
				tc, ok := tcItem.(map[string]any)
				if !ok {
					continue
				}
				fn, _ := tc["function"].(map[string]any)
				fnName := strings.TrimSpace(asString(fn["name"]))
				if policy.hasResponseAllowedConstraint() && !policy.isResponseToolAllowed(fnName) {
					changed = true
					continue
				}
				if policy.disableParallel && len(filtered) >= 1 {
					changed = true
					continue
				}

				if fn != nil {
					argsStr := normalizeToolArgumentsJSONForFinish(fn["arguments"], isLengthTrunc)
					// 2. L6：严格零参数工具清理同名垃圾键与 DSML 泄漏（length 截断残串不伪造 "{}"）。
					if policy.isZeroParamTool(fnName) {
						if !isLengthTrunc || (strings.TrimSpace(argsStr) != "" && json.Valid([]byte(argsStr))) {
							if cleaned, mod := cleanZeroParamToolArguments(fnName, argsStr, policy.toolSchemas[fnName]); mod {
								argsStr = cleaned
								changed = true
							}
						}
					} else if schema := policy.toolSchemas[fnName]; schema != nil {
						// 3. L5：按声明的 JSON Schema 自动单层解包被上游字符串化的 object/array 字段，未解包时免重编码。
						var parsed map[string]any
						if decodeJSONUseNumber(argsStr, &parsed) == nil && parsed != nil {
							if unwrapped, mod := unwrapStringifiedSchemaFieldsChanged(parsed, schema); mod {
								if encoded, err := marshalJSONNoEscape(unwrapped); err == nil && string(encoded) != argsStr {
									argsStr = string(encoded)
									changed = true
								}
							}
						}
					}
					if cur, ok := fn["arguments"].(string); !ok || cur != argsStr {
						fn["arguments"] = argsStr
						changed = true
					}
				}
				filtered = append(filtered, tc)
			}

			if len(filtered) == 0 {
				delete(msg, "tool_calls")
				if fr == "tool_calls" {
					ch["finish_reason"] = "stop"
				}
				changed = true
				continue
			}
			if len(filtered) != len(rawTCs) {
				msg["tool_calls"] = filtered
				changed = true
			}

			// 4. L3：旧版 functions/function_call 模式回写为 message.function_call 与 finish_reason="function_call"。
			if policy.legacyFunctionMode {
				firstTC, _ := filtered[0].(map[string]any)
				firstFn, _ := firstTC["function"].(map[string]any)
				if firstFn != nil {
					msg["function_call"] = map[string]any{
						"name":      strings.TrimSpace(asString(firstFn["name"])),
						"arguments": normalizeToolArgumentsJSONForFinish(firstFn["arguments"], isLengthTrunc),
					}
					delete(msg, "tool_calls")
					if fr == "tool_calls" || fr == "stop" || fr == "" {
						ch["finish_reason"] = "function_call"
					}
					changed = true
				}
			} else if fr == "" || fr == "stop" {
				// L4：仅对非 length 截断响应保证 finish_reason 为 tool_calls。
				ch["finish_reason"] = "tool_calls"
				changed = true
			}
			continue
		}

		// 5. 上游原生返回 message.function_call 时同样纳入白名单与具名 tool_choice 过滤、零参清理与字符串化字段解包。
		if fc, ok := msg["function_call"].(map[string]any); ok && fc != nil {
			fnName := strings.TrimSpace(asString(fc["name"]))
			if policy.hasResponseAllowedConstraint() && !policy.isResponseToolAllowed(fnName) {
				delete(msg, "function_call")
				if fr == "function_call" || fr == "tool_calls" {
					ch["finish_reason"] = "stop"
				}
				changed = true
				continue
			}
			if curName := asString(fc["name"]); curName != fnName {
				fc["name"] = fnName
				changed = true
			}
			argsStr := normalizeToolArgumentsJSONForFinish(fc["arguments"], isLengthTrunc)
			if policy.isZeroParamTool(fnName) {
				if !isLengthTrunc || (strings.TrimSpace(argsStr) != "" && json.Valid([]byte(argsStr))) {
					if cleaned, mod := cleanZeroParamToolArguments(fnName, argsStr, policy.toolSchemas[fnName]); mod {
						argsStr = cleaned
						changed = true
					}
				}
			} else if schema := policy.toolSchemas[fnName]; schema != nil {
				var parsed map[string]any
				if decodeJSONUseNumber(argsStr, &parsed) == nil && parsed != nil {
					if unwrapped, mod := unwrapStringifiedSchemaFieldsChanged(parsed, schema); mod {
						if encoded, err := marshalJSONNoEscape(unwrapped); err == nil && string(encoded) != argsStr {
							argsStr = string(encoded)
							changed = true
						}
					}
				}
			}
			if cur, ok := fc["arguments"].(string); !ok || cur != argsStr {
				fc["arguments"] = argsStr
				changed = true
			}
			if fr == "" || fr == "stop" {
				ch["finish_reason"] = "function_call"
				changed = true
			}
		}
	}
	return changed
}

// ---------- 流式 OpenAI tool_calls 规范化与 <tool_call> 状态机 ----------

const toolCallOpenTag = "<tool_call>"
const toolCallCloseTag = "</tool_call>"

type streamToolSlot struct {
	emitIdx              int
	rawIdx               int
	hasRawIdx            bool
	rawID                string
	id                   string
	name                 string
	dropped              bool
	emittedStart         bool
	emittedID            bool
	emittedType          bool
	emittedName          bool
	hasArgs              bool
	progress             toolArgumentState
	zeroParam            bool
	strictZeroParam      bool
	seenDSML             bool
	zeroParamPassthrough bool
	flushedZeroParamArgs bool
	zeroParamOverflow    bool
	pendingArgs          strings.Builder
}

type streamChoiceToolState struct {
	sawToolCalls                 bool
	sawNativeToolCalls           bool
	nativeLegacyFunction         bool
	sentFinishReason             bool
	nextEmitIdx                  int
	slots                        []*streamToolSlot
	rawIdxToSlot                 map[int]*streamToolSlot
	idToSlot                     map[string]*streamToolSlot
	usedIDs                      map[string]struct{}
	lastSlot                     *streamToolSlot
	tagScanner                   streamToolCallTagScanner
	thinkingFallbackDisabled     bool
	thinkingTagScanner           streamToolCallTagScanner
	thinkingHeldRaw              strings.Builder
	thinkingDeferredBlankContent strings.Builder
}

type openAIStreamToolNormalizer struct {
	policy    chatToolPolicy
	choices   map[int]*streamChoiceToolState
	lastID    string
	lastModel string
	lastCreat any
	// fatalErr 记录无法安全继续转发的流内错误（如函数名晚到且缓存参数超限、槽位超限），调用方须终止流并向客户端报错。
	fatalErr error
}

// errDeferredToolArgsTooLarge 表示函数名晚到期间缓存的工具参数超过上限，继续转发只会下发残缺参数。
var errDeferredToolArgsTooLarge = fmt.Errorf("上游流式工具调用在函数名到达前的参数超过 %d 字节缓存上限，已终止本次输出", maxDeferredNameArgBufferBytes)
var errStreamToolSlotsTooMany = fmt.Errorf("单次流式响应中的并发/累计工具调用槽位超过 %d 个上限，已终止本次输出", maxStreamToolSlots)

// streamError 返回规范化过程中出现的致命错误；非空时调用方不得继续转发当前帧。
func (n *openAIStreamToolNormalizer) streamError() error {
	return n.fatalErr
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
		if len(n.choices) >= maxStreamChoices {
			n.fatalErr = errStreamToolSlotsTooMany
			return nil
		}
		st = &streamChoiceToolState{
			rawIdxToSlot: make(map[int]*streamToolSlot),
			idToSlot:     make(map[string]*streamToolSlot),
			usedIDs:      make(map[string]struct{}),
		}
		n.choices[idx] = st
	}
	return st
}

// discardThinkingFallback 在收到原生工具调用、非空白正文或思考暂存超 256 KiB 时立即作废思考兜底，
// 按原序返回暂存的思考原文与纯空白正文以防丢字。
func (st *streamChoiceToolState) discardThinkingFallback() (thinkPrefix, blankContent string) {
	st.thinkingFallbackDisabled = true
	var tb strings.Builder
	if st.thinkingHeldRaw.Len() > 0 {
		tb.WriteString(st.thinkingHeldRaw.String())
		st.thinkingHeldRaw.Reset()
	}
	if rem := st.thinkingTagScanner.drain(); rem != "" {
		tb.WriteString(rem)
	}
	if st.thinkingDeferredBlankContent.Len() > 0 {
		blankContent = st.thinkingDeferredBlankContent.String()
		st.thinkingDeferredBlankContent.Reset()
	}
	return tb.String(), blankContent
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
		if st == nil {
			return preChunks, changed, false
		}
		delta, _ := ch["delta"].(map[string]any)

		if delta != nil {
			// 1. 规范化原生 delta.tool_calls 与 delta.function_call（含 L2 禁工具拦截、L3 旧版回写、L4 白名单过滤、L6 零参缓冲清洗与 L8 首帧补 arguments:""）。
			if rawTCs, ok := delta["tool_calls"].([]any); ok && len(rawTCs) > 0 {
				if thinkPref, blankCont := st.discardThinkingFallback(); thinkPref != "" || blankCont != "" {
					if thinkPref != "" {
						preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": thinkPref}, nil))
					}
					if blankCont != "" {
						preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
					}
				}
				if pendingText := st.drainPendingTagText(); pendingText != "" {
					preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": pendingText}, nil))
				}
				st.sawNativeToolCalls = true
				if n.policy.toolChoiceMode == "none" {
					st.sawToolCalls = true
					delete(delta, "tool_calls")
					delete(delta, "function_call")
					changed = true
				} else if n.applyNormalizedStreamToolCalls(st, delta, rawTCs) {
					changed = true
				}
			} else if legacyFC, ok := delta["function_call"].(map[string]any); ok && len(legacyFC) > 0 {
				if thinkPref, blankCont := st.discardThinkingFallback(); thinkPref != "" || blankCont != "" {
					if thinkPref != "" {
						preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": thinkPref}, nil))
					}
					if blankCont != "" {
						preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
					}
				}
				if pendingText := st.drainPendingTagText(); pendingText != "" {
					preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": pendingText}, nil))
				}
				st.sawNativeToolCalls = true
				if n.policy.toolChoiceMode == "none" {
					st.sawToolCalls = true
					delete(delta, "function_call")
					changed = true
				} else {
					st.nativeLegacyFunction = true
					wrapped := []any{map[string]any{"index": 0, "function": legacyFC}}
					if n.applyNormalizedStreamToolCalls(st, delta, wrapped) {
						changed = true
					}
				}
			}

			// 2. 仅在启用兜底解析且上游尚未给出原生 tool_calls/function_call 时扫描思考流与正文 <tool_call> 标签。
			if n.policy.allowFallbackTextParse && !st.sawNativeToolCalls {
				rcVal, hasRC := delta["reasoning_content"].(string)
				rVal, hasR := delta["reasoning"].(string)
				rDelta := rcVal
				if strings.TrimSpace(rDelta) == "" && strings.TrimSpace(rVal) != "" {
					rDelta = rVal
				} else if rDelta == "" && hasR {
					rDelta = rVal
				}
				cDelta, hasContent := delta["content"].(string)

				setReasoningDelta := func(next string) {
					changed = true
					if next == "" {
						delete(delta, "reasoning_content")
						delete(delta, "reasoning")
						return
					}
					if hasRC || !hasR {
						delta["reasoning_content"] = next
					}
					if hasR {
						delta["reasoning"] = next
					}
				}
				setContentDelta := func(next string) {
					changed = true
					if next == "" {
						delete(delta, "content")
					} else {
						delta["content"] = next
					}
				}

				if hasContent && strings.TrimSpace(cDelta) != "" && !st.thinkingFallbackDisabled {
					// 一旦出现任何非空白正文增量，立即作废思考候选调用并按原序还原，与非流式与 Anthropic 语义严格对齐。
					thinkPref, blankCont := st.discardThinkingFallback()
					if thinkPref != "" {
						rDelta = thinkPref + rDelta
						setReasoningDelta(rDelta)
					}
					if blankCont != "" {
						cDelta = blankCont + cDelta
						setContentDelta(cDelta)
					}
				}

				if rDelta != "" && !st.thinkingFallbackDisabled {
					if st.thinkingHeldRaw.Len() > 0 {
						st.thinkingHeldRaw.WriteString(rDelta)
						rDelta = ""
						if st.thinkingHeldRaw.Len() > maxStreamToolTagBufferBytes {
							// 超 256 KiB 释放并永久禁用本轮思考兜底，同时刷出暂存空白正文。
							thinkPref, blankCont := st.discardThinkingFallback()
							rDelta = thinkPref
							if blankCont != "" {
								cDelta = blankCont + cDelta
								hasContent = true
								setContentDelta(cDelta)
							}
						}
						setReasoningDelta(rDelta)
					} else {
						emitThink, heldRaw, matched := st.thinkingTagScanner.feedCaptureFirstCall(rDelta, n.policy.effectiveResponseAllowedNames(), n.policy.toolSchemas)
						if matched || emitThink != rDelta {
							rDelta = emitThink
							setReasoningDelta(rDelta)
						}
						if matched {
							st.thinkingHeldRaw.WriteString(heldRaw)
						}
					}
				}

				thinkingHasBuffered := st.thinkingHeldRaw.Len() > 0 || st.thinkingTagScanner.inTag || st.thinkingTagScanner.tagBuf.Len() > 0
				if hasContent && cDelta != "" {
					if strings.TrimSpace(cDelta) == "" && !st.thinkingFallbackDisabled && thinkingHasBuffered {
						if st.thinkingDeferredBlankContent.Len()+len(cDelta) <= 1<<20 {
							st.thinkingDeferredBlankContent.WriteString(cDelta)
							cDelta = ""
							setContentDelta("")
						} else {
							thinkPref, blankCont := st.discardThinkingFallback()
							if thinkPref != "" {
								rDelta = thinkPref + rDelta
								setReasoningDelta(rDelta)
							}
							if blankCont != "" {
								cDelta = blankCont + cDelta
								setContentDelta(cDelta)
							}
						}
					}
				} else if !thinkingHasBuffered && st.thinkingDeferredBlankContent.Len() > 0 {
					cDelta = st.thinkingDeferredBlankContent.String()
					st.thinkingDeferredBlankContent.Reset()
					hasContent = true
					setContentDelta(cDelta)
				}

				if cDelta != "" {
					emitText, extractedCalls, modified := n.feedFallbackContent(st, cDelta)
					if modified {
						setContentDelta(emitText)
						if len(extractedCalls) > 0 {
							n.applyExtractedStreamToolCalls(st, delta, extractedCalls)
						}
					}
				}
			}
		}

		// 3. 终结帧处理：刷出未闭合文本、结算思考兜底提取、清洗零参缓存、非 length 截断补 "{}" 并按白名单修正 finish_reason。
		fr := strings.TrimSpace(asString(ch["finish_reason"]))
		if fr != "" {
			st.sentFinishReason = true
			isLengthTrunc := strings.EqualFold(fr, "length")
			hasUnclosedTag := false
			if isLengthTrunc {
				if st.tagScanner.hasUnclosedPendingToolTag() || st.thinkingTagScanner.hasUnclosedPendingToolTag() {
					hasUnclosedTag = true
				}
			}
			// 结算思考流暂存兜底调用（仅当未出现非空正文与原生工具时尝试提取）。
			if st.thinkingHeldRaw.Len() > 0 || st.thinkingTagScanner.inTag || st.thinkingTagScanner.tagBuf.Len() > 0 || st.thinkingDeferredBlankContent.Len() > 0 {
				rawHeld := st.thinkingHeldRaw.String() + st.thinkingTagScanner.drain()
				st.thinkingHeldRaw.Reset()
				blankCont := st.thinkingDeferredBlankContent.String()
				st.thinkingDeferredBlankContent.Reset()
				if rawHeld != "" && !st.thinkingFallbackDisabled && !st.sawNativeToolCalls && st.nextEmitIdx == 0 {
					remThink, rCalls := extractToolCallTagsFromText(rawHeld, n.policy.effectiveResponseAllowedNames(), n.policy.toolSchemas)
					if isLengthTrunc && hasUnclosedToolCallTag(remThink) {
						hasUnclosedTag = true
					}
					if len(rCalls) > 0 {
						if remThink != "" {
							preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": remThink}, nil))
						}
						if blankCont != "" {
							preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
						}
						tcDelta := map[string]any{}
						n.applyExtractedStreamToolCalls(st, tcDelta, rCalls)
						if len(tcDelta) > 0 {
							preChunks = append(preChunks, n.makeDeltaChunk(chIdx, tcDelta, nil))
						}
						changed = true
					} else {
						if rawHeld != "" {
							preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": rawHeld}, nil))
							changed = true
						}
						if blankCont != "" {
							preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
							changed = true
						}
					}
				} else {
					if rawHeld != "" {
						preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": rawHeld}, nil))
						changed = true
					}
					if blankCont != "" {
						preChunks = append(preChunks, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
						changed = true
					}
				}
			}

			if pendingText := st.drainPendingTagText(); pendingText != "" {
				if delta == nil {
					delta = make(map[string]any)
					ch["delta"] = delta
				}
				delta["content"] = asString(delta["content"]) + pendingText
				changed = true
			}
			emitLegacy := n.policy.legacyFunctionMode || st.nativeLegacyFunction
			if st.nextEmitIdx > 0 {
				if argFrames := n.buildClosingArgsChunks(st, chIdx, isLengthTrunc); len(argFrames) > 0 {
					// 终结帧携带任何工具增量（含已开槽延迟补函数名）时，先输出原增量，再补参，最后由原帧发送结束原因和用量。
					if delta != nil && (delta["tool_calls"] != nil || delta["function_call"] != nil) {
						preChunks = append(preChunks, n.makeDeltaChunk(chIdx, delta, nil))
						delta = map[string]any{}
						ch["delta"] = delta
						changed = true
					}
					preChunks = append(preChunks, argFrames...)
				}
				if !isLengthTrunc && !hasUnclosedTag {
					wantReason := "tool_calls"
					if emitLegacy {
						wantReason = "function_call"
					}
					if fr == "stop" || (emitLegacy && fr == "tool_calls") {
						ch["finish_reason"] = wantReason
						changed = true
					}
				}
			} else if (st.sawToolCalls || n.policy.toolChoiceMode == "none") && (fr == "tool_calls" || fr == "function_call") {
				// 全部工具被禁调或白名单过滤后，还原为 stop 避免客户端陷入空工具调用循环。
				ch["finish_reason"] = "stop"
				changed = true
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

// flushBeforeDone 在写出 data: [DONE] 前刷出思考暂存兜底、未闭合缓冲、零参/无参补参帧及缺失的 finish_reason 终结帧。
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
		if st.thinkingHeldRaw.Len() > 0 || st.thinkingTagScanner.inTag || st.thinkingTagScanner.tagBuf.Len() > 0 || st.thinkingDeferredBlankContent.Len() > 0 {
			rawHeld := st.thinkingHeldRaw.String() + st.thinkingTagScanner.drain()
			st.thinkingHeldRaw.Reset()
			blankCont := st.thinkingDeferredBlankContent.String()
			st.thinkingDeferredBlankContent.Reset()
			if rawHeld != "" && !st.thinkingFallbackDisabled && !st.sawNativeToolCalls && st.nextEmitIdx == 0 {
				remThink, rCalls := extractToolCallTagsFromText(rawHeld, n.policy.effectiveResponseAllowedNames(), n.policy.toolSchemas)
				if len(rCalls) > 0 {
					if remThink != "" {
						extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": remThink}, nil))
					}
					if blankCont != "" {
						extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
					}
					tcDelta := map[string]any{}
					n.applyExtractedStreamToolCalls(st, tcDelta, rCalls)
					if len(tcDelta) > 0 {
						extra = append(extra, n.makeDeltaChunk(chIdx, tcDelta, nil))
					}
				} else {
					if rawHeld != "" {
						extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": rawHeld}, nil))
					}
					if blankCont != "" {
						extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
					}
				}
			} else {
				if rawHeld != "" {
					extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"reasoning_content": rawHeld}, nil))
				}
				if blankCont != "" {
					extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"content": blankCont}, nil))
				}
			}
		}
		if pendingText := st.drainPendingTagText(); pendingText != "" {
			extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{"content": pendingText}, nil))
		}
		if st.nextEmitIdx > 0 && !st.sentFinishReason {
			extra = append(extra, n.buildClosingArgsChunks(st, chIdx, false)...)
			wantReason := "tool_calls"
			if n.policy.legacyFunctionMode || st.nativeLegacyFunction {
				wantReason = "function_call"
			}
			extra = append(extra, n.makeDeltaChunk(chIdx, map[string]any{}, wantReason))
			st.sentFinishReason = true
		}
	}
	return extra
}

// drainPendingTagText 将尚未闭合的 <tool_call> 缓冲完整还原为普通文本，确保流结束时不丢字。
func (st *streamChoiceToolState) drainPendingTagText() string {
	return st.tagScanner.drain()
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

// buildClosingArgsChunks 在终结帧前刷出零参工具的清洗结果，并在非 length 截断时为缺失参数的槽位补发 "{}"。
func (n *openAIStreamToolNormalizer) buildClosingArgsChunks(st *streamChoiceToolState, chIdx int, isLengthTrunc bool) []map[string]any {
	emitLegacy := n.policy.legacyFunctionMode || st.nativeLegacyFunction
	var emitted []any
	var legacyArg string
	hasLegacyArg := false

	for _, slot := range st.slots {
		if slot.dropped || !slot.emittedStart {
			continue
		}
		if slot.zeroParam {
			if slot.zeroParamPassthrough {
				// 自由动态对象工具已超 4KiB 切换直通透传，严禁覆盖或重复补发。
				continue
			}
			if slot.flushedZeroParamArgs {
				continue
			}
			slot.flushedZeroParamArgs = true
			buf := slot.pendingArgs.String()
			slot.pendingArgs.Reset()
			var finalArg string
			if slot.zeroParamOverflow {
				if isLengthTrunc {
					continue
				}
				finalArg = "{}"
			} else if isLengthTrunc {
				trimmed := strings.TrimSpace(buf)
				if trimmed == "" || trimmed == "null" {
					continue
				}
				normBuf := normalizeToolArgumentsJSONForFinish(trimmed, true)
				var obj map[string]any
				if !strings.HasPrefix(strings.TrimSpace(normBuf), "{") || decodeJSONUseNumber(normBuf, &obj) != nil || obj == nil {
					// L4：length 截断且无参工具参数未完整闭合时，绝不伪造补发 "{}"。
					continue
				}
				finalArg, _ = cleanZeroParamToolArguments(slot.name, normBuf, n.policy.toolSchemas[slot.name])
			} else {
				// 与非流式对齐：先剥离代码围栏与尾噪规范化 JSON，再执行零参垃圾键清洗。
				normBuf := normalizeToolArgumentsJSON(buf)
				finalArg, _ = cleanZeroParamToolArguments(slot.name, normBuf, n.policy.toolSchemas[slot.name])
			}
			slot.hasArgs = true
			if emitLegacy {
				if slot.emitIdx == 0 {
					legacyArg = finalArg
					hasLegacyArg = true
				}
				continue
			}
			emitted = append(emitted, map[string]any{
				"index": slot.emitIdx,
				"function": map[string]any{
					"arguments": finalArg,
				},
			})
			continue
		}

		if !slot.hasArgs && !isLengthTrunc {
			slot.hasArgs = true
			if emitLegacy {
				if slot.emitIdx == 0 {
					legacyArg = "{}"
					hasLegacyArg = true
				}
				continue
			}
			emitted = append(emitted, map[string]any{
				"index": slot.emitIdx,
				"function": map[string]any{
					"arguments": "{}",
				},
			})
		}
	}

	if emitLegacy {
		if !hasLegacyArg {
			return nil
		}
		return []map[string]any{
			n.makeDeltaChunk(chIdx, map[string]any{
				"function_call": map[string]any{"arguments": legacyArg},
			}, nil),
		}
	}
	if len(emitted) == 0 {
		return nil
	}
	return []map[string]any{
		n.makeDeltaChunk(chIdx, map[string]any{"tool_calls": emitted}, nil),
	}
}

func (n *openAIStreamToolNormalizer) applyNormalizedStreamToolCalls(st *streamChoiceToolState, delta map[string]any, rawTCs []any) bool {
	st.sawToolCalls = true
	emitLegacy := n.policy.legacyFunctionMode || st.nativeLegacyFunction
	changed := false
	emitted := make([]any, 0, len(rawTCs))
	var legacyDelta map[string]any

	for _, item := range rawTCs {
		tcm, ok := item.(map[string]any)
		if !ok || tcm == nil {
			changed = true
			continue
		}
		rawIdx, hasRawIdx := toIntIndex(tcm["index"])
		tcID := strings.TrimSpace(asString(tcm["id"]))
		tcType := strings.TrimSpace(asString(tcm["type"]))
		fn, _ := tcm["function"].(map[string]any)
		rawName := ""
		tcName := ""
		if fn != nil {
			rawName = asString(fn["name"])
			tcName = strings.TrimSpace(rawName)
		}

		// 提前提取本帧规范化后的参数增量（null 转 ""，对象序列化为 JSON 字符串），便于判定无 id 同名连续复用索引。
		argChunk := ""
		hasArgField := false
		argChanged := false
		if fn != nil {
			if argVal, exists := fn["arguments"]; exists {
				hasArgField = true
				switch av := argVal.(type) {
				case nil:
					argChunk = ""
					argChanged = true
				case string:
					argChunk = av
				default:
					argChunk = normalizeToolArgumentsJSON(av)
					argChanged = true
				}
			}
		}

		// 核验既有槽位冲突：重复静态 id 遇到不同原始索引、异名已定名槽位或已闭合新参调用时绝不强行并入，自动拆新槽并重走白名单。
		conflictsWithExisting := func(existing *streamToolSlot, checkRawIdx bool) bool {
			if existing == nil {
				return false
			}
			if checkRawIdx && hasRawIdx && existing.hasRawIdx && existing.rawIdx != rawIdx {
				return true
			}
			if tcName != "" && existing.name != "" && tcName != existing.name {
				canConcat := !existing.emittedStart && !existing.dropped && !existing.progress.hasContent &&
					n.policy.hasResponseAllowedConstraint() && !n.policy.isResponseToolAllowed(existing.name) &&
					n.policy.hasAllowedNamePrefix(strings.TrimSpace(existing.name+rawName))
				if !canConcat {
					return true
				}
			}
			if existing.progress.complete() && strings.HasPrefix(strings.TrimSpace(argChunk), "{") {
				return true
			}
			return false
		}

		// 无 id 复用同一索引且旧槽已定名时：换新函数（含零参/未吐参旧槽）或旧参闭合后同名带新参起始均自动拆新槽。
		var slot *streamToolSlot
		if tcID != "" {
			if existing := st.idToSlot[tcID]; existing != nil && !conflictsWithExisting(existing, true) {
				slot = existing
			}
		}
		if slot == nil && hasRawIdx {
			if existing, ok := st.rawIdxToSlot[rawIdx]; ok {
				// 仅比对上游真实提供的 rawID，绝不拿网关合成随机 slot.id 当原始 ID 导致迟到带上游 id 的续帧误拆腰斩参数。
				reusedByNewID := tcID != "" && existing.rawID != "" && existing.rawID != tcID
				if !reusedByNewID && !conflictsWithExisting(existing, false) {
					slot = existing
				}
			}
		}
		// 无索引无 id 的后续帧归入上一槽位：支持纯参数续帧、函数名晚到、函数名分片拼接（含连续相同首分片），以及未丢弃同名槽位的未闭合续帧或已闭合非新参尾帧。
		if slot == nil && tcID == "" && !hasRawIdx && st.lastSlot != nil {
			sameNameContinuation := !st.lastSlot.dropped && tcName != "" && tcName == st.lastSlot.name && (!st.lastSlot.progress.complete() || !strings.HasPrefix(strings.TrimSpace(argChunk), "{"))
			canConcatFragment := !st.lastSlot.emittedStart && !st.lastSlot.dropped &&
				st.lastSlot.name != "" && tcName != "" &&
				!st.lastSlot.progress.hasContent &&
				n.policy.hasResponseAllowedConstraint() && !n.policy.isResponseToolAllowed(st.lastSlot.name) &&
				n.policy.hasAllowedNamePrefix(strings.TrimSpace(st.lastSlot.name+rawName))
			if tcName == "" || st.lastSlot.name == "" || sameNameContinuation || canConcatFragment {
				slot = st.lastSlot
			}
		}
		if slot == nil {
			if len(st.slots) >= maxStreamToolSlots {
				n.fatalErr = errStreamToolSlotsTooMany
				return changed
			}
			slot = &streamToolSlot{
				emitIdx:   -1,
				rawIdx:    rawIdx,
				hasRawIdx: hasRawIdx,
			}
			st.slots = append(st.slots, slot)
		} else if hasRawIdx && !slot.hasRawIdx {
			slot.rawIdx = rawIdx
			slot.hasRawIdx = true
		}
		if hasRawIdx {
			st.rawIdxToSlot[rawIdx] = slot
		}
		st.lastSlot = slot

		if slot.dropped {
			changed = true
			continue
		}

		if tcID != "" && slot.rawID == "" {
			slot.rawID = tcID
			if st.idToSlot[tcID] == nil {
				st.idToSlot[tcID] = slot
			}
		}
		if tcID != "" && slot.id == "" {
			if prev := st.idToSlot[tcID]; prev != nil && prev != slot {
				// 原始编号已被其他槽位占用时重新签发唯一对外编号，避免客户端将两个并行工具合并。
				slot.id = newToolCallID()
				changed = true
			} else if _, used := st.usedIDs[tcID]; used {
				slot.id = newToolCallID()
				changed = true
			} else {
				slot.id = tcID
			}
			if prev := st.idToSlot[tcID]; prev == nil || prev.dropped || prev.progress.complete() || !hasRawIdx || (prev.hasRawIdx && prev.rawIdx == rawIdx) {
				st.idToSlot[tcID] = slot
			}
		}
		if tcName != "" {
			if slot.name == "" {
				slot.name = tcName
			} else if !slot.emittedStart && n.policy.hasResponseAllowedConstraint() && !n.policy.isResponseToolAllowed(slot.name) &&
				!slot.progress.hasContent &&
				n.policy.hasAllowedNamePrefix(strings.TrimSpace(slot.name+rawName)) {
				// 白名单或具名 tool_choice 模式下当前名尚未完整命中且尚未收到参数，且拼接结果命中允许前缀时，允许跨帧拼接函数名分片（含连续相同首分片）。
				slot.name = strings.TrimSpace(slot.name + rawName)
			}
		}

		// 若槽位 JSON 参数此前已完整闭合，且本帧携非 '{' 尾噪（如 </tool_call>、</｜DSML｜invoke>），
		// 既不拆新槽重复调用也不透传尾噪污染合法 JSON 参数。
		if slot.progress.complete() && strings.TrimSpace(argChunk) != "" && !strings.HasPrefix(strings.TrimSpace(argChunk), "{") {
			changed = true
			continue
		}
		slot.progress.add(argChunk)

		// L4：有请求工具白名单或具名 tool_choice 时，若首帧尚无函数名或尚为合法前缀分片则短暂扣留；无法匹配或违反 parallel_tool_calls=false 时立刻丢弃。
		if !slot.emittedStart {
			if n.policy.disableParallel && st.nextEmitIdx >= 1 {
				slot.dropped = true
				slot.pendingArgs.Reset()
				changed = true
				continue
			}
			if n.policy.hasResponseAllowedConstraint() {
				if slot.name == "" {
					if argChunk != "" {
						if slot.pendingArgs.Len()+len(argChunk) > maxDeferredNameArgBufferBytes {
							// 超限时显式失败并丢弃该槽位，不能只丢前缀而在函数名到达后下发残缺尾部。
							slot.dropped = true
							slot.pendingArgs.Reset()
							n.fatalErr = errDeferredToolArgsTooLarge
						} else {
							slot.pendingArgs.WriteString(argChunk)
						}
					}
					changed = true
					continue
				}
				if !n.policy.isResponseToolAllowed(slot.name) {
					if argChunk == "" && !slot.progress.hasContent && n.policy.hasAllowedNamePrefix(slot.name) {
						changed = true
						continue
					}
					slot.dropped = true
					slot.pendingArgs.Reset()
					changed = true
					continue
				}
			}

			// 首次通过校验准备发射：分配连续对外索引，补齐 id/type 与首帧 arguments:""（L8）。
			slot.emitIdx = st.nextEmitIdx
			st.nextEmitIdx++
			slot.emittedStart = true
			if slot.id == "" {
				slot.id = newToolCallID()
				changed = true
			} else if _, used := st.usedIDs[slot.id]; used {
				slot.id = newToolCallID()
				changed = true
			}
			st.usedIDs[slot.id] = struct{}{}
			if st.idToSlot[slot.id] == nil {
				st.idToSlot[slot.id] = slot
			}
			slot.emittedID = true
			// 首次发射的内容来自槽位累积状态：编号、类型或函数名任一与本帧原文不同（如编号在被扣留的开槽帧里），都必须改写本帧。
			if tcType != "function" || tcID != slot.id || slot.name != "" && tcName != slot.name {
				changed = true
			}
			slot.emittedType = true
			if slot.name != "" {
				slot.emittedName = true
			}
			slot.zeroParam = n.policy.isZeroParamTool(slot.name)
			slot.strictZeroParam = slot.zeroParam && schemaForbidsAdditionalProperties(n.policy.toolSchemas[slot.name])

			usedDeferredArgs := slot.pendingArgs.Len() > 0
			combinedArg := slot.pendingArgs.String() + argChunk
			slot.pendingArgs.Reset()
			if usedDeferredArgs {
				// 合并了函数名到达前缓存的参数，必须改写当前帧下发 combinedArg，否则缓存前缀会丢失。
				changed = true
			}

			if slot.zeroParam {
				// L6：零参数工具在 4KiB 缓冲期内延迟清洗；超限时仅 additionalProperties:false 或命中 DSML 锁定清洗为 "{}"，
				// 若刚越界且尾部命中 DSML 真前缀则额外宽限最多 16 字节等待后续小词元确认，其余自由动态对象切换直通透传。
				if combinedArg != "" {
					if !slot.seenDSML && containsDSMLInternalTag(combinedArg) {
						slot.seenDSML = true
					}
					if len(combinedArg) <= maxZeroParamArgBufferBytes {
						slot.pendingArgs.WriteString(combinedArg)
						combinedArg = ""
					} else if slot.strictZeroParam || slot.seenDSML {
						slot.zeroParamOverflow = true
						combinedArg = ""
					} else if len(combinedArg) <= maxZeroParamArgBufferBytes+maxZeroParamDSMLGraceBytes && hasTrailingDSMLPrefix("", combinedArg) {
						slot.pendingArgs.WriteString(combinedArg)
						combinedArg = ""
					} else {
						slot.zeroParamPassthrough = true
						slot.hasArgs = true
					}
					changed = true
				}
				if !hasArgField || argChanged {
					changed = true
				}
			} else {
				if combinedArg != "" {
					slot.hasArgs = true
				}
				if !hasArgField || argChanged {
					changed = true
				}
			}

			if !hasRawIdx || rawIdx != slot.emitIdx {
				changed = true
			}

			if emitLegacy {
				changed = true
				if slot.emitIdx == 0 {
					legacyDelta = map[string]any{
						"name":      slot.name,
						"arguments": combinedArg,
					}
				}
				continue
			}

			fnOut := map[string]any{"arguments": combinedArg}
			if slot.name != "" {
				fnOut["name"] = slot.name
			}
			emitted = append(emitted, map[string]any{
				"index":    slot.emitIdx,
				"id":       slot.id,
				"type":     "function",
				"function": fnOut,
			})
			continue
		}

		// 已开槽后续帧：剥离重复的 id / type / 同名 name，严防 OpenAI 客户端增量 += 拼接损坏。
		if tcID != "" && slot.emittedID {
			changed = true
		}
		if tcType != "" && slot.emittedType {
			changed = true
		}
		emitNewName := ""
		if tcName != "" {
			if slot.emittedName && tcName == slot.name {
				changed = true
			} else if !slot.emittedName {
				slot.name = tcName
				slot.emittedName = true
				emitNewName = tcName
			}
		}

		if slot.zeroParam && !slot.zeroParamPassthrough {
			switchedPassthrough := false
			if argChunk != "" {
				prevBuf := slot.pendingArgs.String()
				if !slot.seenDSML && containsDSMLIncremental(prevBuf, argChunk) {
					slot.seenDSML = true
				}
				nextLen := len(prevBuf) + len(argChunk)
				if !slot.zeroParamOverflow && nextLen <= maxZeroParamArgBufferBytes {
					slot.pendingArgs.WriteString(argChunk)
				} else if slot.zeroParamOverflow || slot.strictZeroParam || slot.seenDSML {
					slot.zeroParamOverflow = true
					slot.pendingArgs.Reset()
				} else if nextLen <= maxZeroParamArgBufferBytes+maxZeroParamDSMLGraceBytes && hasTrailingDSMLPrefix(prevBuf, argChunk) {
					// 刚越过 4KiB 阈值且尾部命中 DSML 内部标记真前缀：最多宽限 16 字节等待后续小词元确认是否拼齐完整标记。
					slot.pendingArgs.WriteString(argChunk)
				} else {
					// 自由动态对象工具触顶 4KiB：一次性刷出已缓冲参数与当前分片并切换直通透传。
					slot.zeroParamPassthrough = true
					argChunk = prevBuf + argChunk
					slot.pendingArgs.Reset()
					slot.hasArgs = true
					switchedPassthrough = true
				}
			}
			changed = true
			if !switchedPassthrough {
				if emitNewName == "" {
					continue
				}
				argChunk = ""
			}
		} else if argChunk != "" {
			slot.hasArgs = true
		}

		if emitNewName == "" && argChunk == "" {
			changed = true
			continue
		}
		if !hasRawIdx || rawIdx != slot.emitIdx || argChanged {
			changed = true
		}

		if emitLegacy {
			changed = true
			if slot.emitIdx == 0 {
				if legacyDelta == nil {
					legacyDelta = make(map[string]any, 2)
				}
				if emitNewName != "" {
					legacyDelta["name"] = emitNewName
				}
				if argChunk != "" {
					legacyDelta["arguments"] = asString(legacyDelta["arguments"]) + argChunk
				}
			}
			continue
		}

		fnOut := make(map[string]any, 2)
		if emitNewName != "" {
			fnOut["name"] = emitNewName
		}
		if argChunk != "" {
			fnOut["arguments"] = argChunk
		}
		emitted = append(emitted, map[string]any{
			"index":    slot.emitIdx,
			"function": fnOut,
		})
	}

	if emitLegacy {
		delete(delta, "tool_calls")
		if len(legacyDelta) > 0 {
			delta["function_call"] = legacyDelta
		} else {
			delete(delta, "function_call")
		}
		return true
	}
	if len(emitted) == 0 {
		delete(delta, "tool_calls")
		return true
	}
	if changed {
		delta["tool_calls"] = emitted
	}
	return changed
}

func (n *openAIStreamToolNormalizer) applyExtractedStreamToolCalls(st *streamChoiceToolState, delta map[string]any, calls []parsedFallbackCall) {
	st.sawToolCalls = true
	out := make([]any, 0, len(calls))
	for _, c := range calls {
		if n.policy.hasResponseAllowedConstraint() && !n.policy.isResponseToolAllowed(c.name) {
			continue
		}
		if n.policy.disableParallel && st.nextEmitIdx >= 1 {
			break
		}
		if len(st.slots) >= maxStreamToolSlots {
			n.fatalErr = errStreamToolSlotsTooMany
			return
		}
		argsStr := c.args
		if n.policy.isZeroParamTool(c.name) {
			if cleaned, mod := cleanZeroParamToolArguments(c.name, argsStr, n.policy.toolSchemas[c.name]); mod {
				argsStr = cleaned
			}
		} else if schema := n.policy.toolSchemas[c.name]; schema != nil {
			var parsed map[string]any
			if decodeJSONUseNumber(argsStr, &parsed) == nil && parsed != nil {
				if unwrapped, mod := unwrapStringifiedSchemaFieldsChanged(parsed, schema); mod {
					if encoded, err := marshalJSONNoEscape(unwrapped); err == nil {
						argsStr = string(encoded)
					}
				}
			}
		}
		slot := &streamToolSlot{
			emitIdx:              st.nextEmitIdx,
			id:                   newToolCallID(),
			name:                 c.name,
			emittedStart:         true,
			emittedID:            true,
			emittedType:          true,
			emittedName:          true,
			hasArgs:              true,
			zeroParam:            n.policy.isZeroParamTool(c.name),
			flushedZeroParamArgs: true,
		}
		st.nextEmitIdx++
		st.slots = append(st.slots, slot)
		st.idToSlot[slot.id] = slot
		st.usedIDs[slot.id] = struct{}{}
		st.lastSlot = slot

		if n.policy.legacyFunctionMode {
			if slot.emitIdx == 0 {
				delta["function_call"] = map[string]any{
					"name":      slot.name,
					"arguments": argsStr,
				}
			}
			continue
		}
		out = append(out, map[string]any{
			"index": slot.emitIdx,
			"id":    slot.id,
			"type":  "function",
			"function": map[string]any{
				"name":      slot.name,
				"arguments": argsStr,
			},
		})
	}
	if !n.policy.legacyFunctionMode && len(out) > 0 {
		delta["tool_calls"] = out
	}
}

// streamToolCallTagScanner 以零缓冲优先策略扫描流式正文或思考增量中的 <tool_call>...</tool_call> 标签，
// 供 OpenAI 与 Anthropic 双协议流式路径共享复用，普通文本无 '<' 时零分配直接透传。
type streamToolCallTagScanner struct {
	inTag  bool
	tagBuf strings.Builder
}

func (sc *streamToolCallTagScanner) hasUnclosedPendingToolTag() bool {
	if !sc.inTag {
		return false
	}
	return looksLikeToolCallBodyPrefix(sc.tagBuf.String())
}

func (sc *streamToolCallTagScanner) drain() string {
	if !sc.inTag && sc.tagBuf.Len() == 0 {
		return ""
	}
	var out string
	if sc.inTag {
		out = toolCallOpenTag + sc.tagBuf.String()
	} else {
		out = sc.tagBuf.String()
	}
	sc.tagBuf.Reset()
	sc.inTag = false
	return out
}

func (sc *streamToolCallTagScanner) feed(delta string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) (emitText string, calls []parsedFallbackCall, modified bool) {
	// 快速路径 1：不在标签态且增量不含 '<'，零分配零修改直接透传。
	if !sc.inTag && sc.tagBuf.Len() == 0 && !strings.ContainsRune(delta, '<') {
		return delta, nil, false
	}

	modified = true
	// 快速路径 2：已处于标签态（inTag）时，直接向 sc.tagBuf 追加 delta 并仅扫描「旧尾 len(closeTag)-1 字节 + delta」衔接窗口；
	// 未闭合且未超 256 KiB 时 O(|delta|) 直接返回，彻底消除每帧整段拷贝与从头扫描的 O(N^2) 退化。
	var data string
	if sc.inTag {
		oldLen := sc.tagBuf.Len()
		sc.tagBuf.WriteString(delta)
		full := sc.tagBuf.String()
		searchStart := max(0, oldLen-(len(toolCallCloseTag)-1))
		relClose := strings.Index(full[searchStart:], toolCallCloseTag)
		if relClose < 0 {
			if len(full) <= maxStreamToolTagBufferBytes {
				return "", nil, true
			}
			// 超过缓冲安全上限，还原为普通正文输出防内存膨胀。
			out := toolCallOpenTag + full
			sc.tagBuf.Reset()
			sc.inTag = false
			return out, nil, true
		}
		// 命中闭合标记：取出整段数据交由下方统一状态机处理并重置缓冲。
		data = strings.Clone(full)
		sc.tagBuf.Reset()
	} else {
		if sc.tagBuf.Len() > 0 {
			data = sc.tagBuf.String() + delta
			sc.tagBuf.Reset()
		} else {
			data = delta
		}
	}

	var textOut strings.Builder
	for len(data) > 0 {
		if !sc.inTag {
			idx := strings.Index(data, toolCallOpenTag)
			if idx >= 0 {
				textOut.WriteString(data[:idx])
				data = data[idx+len(toolCallOpenTag):]
				sc.inTag = true
				continue
			}
			// 检查尾部是否存在 <tool_call> 的真前缀（最多 10 字节），暂存等待下一帧确认。
			prefixLen := trailingTagPrefixLen(data, toolCallOpenTag)
			if prefixLen > 0 {
				textOut.WriteString(data[:len(data)-prefixLen])
				sc.tagBuf.WriteString(data[len(data)-prefixLen:])
				return textOut.String(), calls, true
			}
			textOut.WriteString(data)
			return textOut.String(), calls, true
		}

		// 标签态：寻找闭合 </tool_call>
		endIdx := strings.Index(data, toolCallCloseTag)
		if endIdx < 0 {
			if len(data) > maxStreamToolTagBufferBytes {
				textOut.WriteString(toolCallOpenTag)
				textOut.WriteString(data)
				sc.inTag = false
				return textOut.String(), calls, true
			}
			sc.tagBuf.WriteString(data)
			return textOut.String(), calls, true
		}

		body := data[:endIdx]
		afterClose := data[endIdx+len(toolCallCloseTag):]
		if prefixPlain, parsed, ok := resolveClosedToolCallSegment(nil, body, allowedNames, toolSchemas); ok {
			if prefixPlain != "" {
				prefixEnd := len(prefixPlain) - len(toolCallOpenTag)
				if prefixEnd < 0 {
					prefixEnd = 0
				}
				textOut.WriteString(toolCallOpenTag)
				textOut.WriteString(prefixPlain[:prefixEnd])
			}
			calls = append(calls, parsed...)
			data = afterClose
			sc.inTag = false
			continue
		}
		textOut.WriteString(toolCallOpenTag)
		textOut.WriteString(body)
		textOut.WriteString(toolCallCloseTag)
		data = afterClose
		sc.inTag = false
	}
	return textOut.String(), calls, true
}

// feedCaptureFirstCall 面向思考流增量扫描：未命中合规白名单标签前实时透传普通思考与非白名单字面标签，
// 一旦遇到首个合规 <tool_call> 标签即停止实时剔除，返回前缀普通思考文本与从该标签起至末尾的完整原文供上层暂存，
// 以便后续出现原生调用或非空正文时按原序完整还原，仅在整条流正常结束且无正文无原生调用时才正式提取发射。
func (sc *streamToolCallTagScanner) feedCaptureFirstCall(delta string, allowedNames map[string]struct{}, toolSchemas map[string]map[string]any) (emitText string, heldRaw string, matched bool) {
	if !sc.inTag && sc.tagBuf.Len() == 0 && !strings.ContainsRune(delta, '<') {
		return delta, "", false
	}

	var data string
	if sc.inTag {
		oldLen := sc.tagBuf.Len()
		sc.tagBuf.WriteString(delta)
		full := sc.tagBuf.String()
		searchStart := max(0, oldLen-(len(toolCallCloseTag)-1))
		relClose := strings.Index(full[searchStart:], toolCallCloseTag)
		if relClose < 0 {
			if len(full) <= maxStreamToolTagBufferBytes {
				return "", "", false
			}
			out := toolCallOpenTag + full
			sc.tagBuf.Reset()
			sc.inTag = false
			return out, "", false
		}
		data = strings.Clone(full)
		sc.tagBuf.Reset()
	} else {
		if sc.tagBuf.Len() > 0 {
			data = sc.tagBuf.String() + delta
			sc.tagBuf.Reset()
		} else {
			data = delta
		}
	}

	var textOut strings.Builder
	for len(data) > 0 {
		if !sc.inTag {
			idx := strings.Index(data, toolCallOpenTag)
			if idx >= 0 {
				textOut.WriteString(data[:idx])
				data = data[idx+len(toolCallOpenTag):]
				sc.inTag = true
				continue
			}
			prefixLen := trailingTagPrefixLen(data, toolCallOpenTag)
			if prefixLen > 0 {
				textOut.WriteString(data[:len(data)-prefixLen])
				sc.tagBuf.WriteString(data[len(data)-prefixLen:])
				return textOut.String(), "", false
			}
			textOut.WriteString(data)
			return textOut.String(), "", false
		}

		endIdx := strings.Index(data, toolCallCloseTag)
		if endIdx < 0 {
			if len(data) > maxStreamToolTagBufferBytes {
				textOut.WriteString(toolCallOpenTag)
				textOut.WriteString(data)
				sc.inTag = false
				return textOut.String(), "", false
			}
			sc.tagBuf.WriteString(data)
			return textOut.String(), "", false
		}

		body := data[:endIdx]
		afterClose := data[endIdx+len(toolCallCloseTag):]
		if prefixPlain, _, ok := resolveClosedToolCallSegment(nil, body, allowedNames, toolSchemas); ok {
			if prefixPlain != "" {
				prefixEnd := len(prefixPlain) - len(toolCallOpenTag)
				if prefixEnd < 0 {
					prefixEnd = 0
				}
				textOut.WriteString(toolCallOpenTag)
				textOut.WriteString(prefixPlain[:prefixEnd])
			}
			matchedBody := body[len(prefixPlain):]
			sc.inTag = false
			return textOut.String(), toolCallOpenTag + matchedBody + toolCallCloseTag + afterClose, true
		}
		textOut.WriteString(toolCallOpenTag)
		textOut.WriteString(body)
		textOut.WriteString(toolCallCloseTag)
		data = afterClose
		sc.inTag = false
	}
	return textOut.String(), "", false
}

// feedFallbackContent 以零缓冲优先策略扫描流式文本增量：普通文本直接放行，仅在匹配 <tool_call> 前缀时局部缓冲标签体。
func (n *openAIStreamToolNormalizer) feedFallbackContent(st *streamChoiceToolState, delta string) (emitText string, calls []parsedFallbackCall, modified bool) {
	return st.tagScanner.feed(delta, n.policy.effectiveResponseAllowedNames(), n.policy.toolSchemas)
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
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > float64(math.MaxInt) {
			return 0, false
		}
		n := int(v)
		if float64(n) == v && n >= 0 {
			return n, true
		}
	case json.Number:
		if i64, err := v.Int64(); err == nil {
			if i64 >= 0 && i64 <= math.MaxInt {
				return int(i64), true
			}
			return 0, false
		}
		if f, err := v.Float64(); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) && f >= 0 && f <= float64(math.MaxInt) {
			n := int(f)
			if float64(n) == f {
				return n, true
			}
		}
	case int:
		if v >= 0 {
			return v, true
		}
	case int64:
		if v >= 0 && v <= math.MaxInt {
			return int(v), true
		}
	}
	return 0, false
}
