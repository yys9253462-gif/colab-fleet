// 包 proxycore 的零外部依赖纯 Go Clash / Mihomo YAML 块级节点解析器。
package proxycore

import (
	"strconv"
	"strings"
)

type yamlLine struct {
	indent int
	text   string
}

// ParseClashYAMLProxies 从 Clash / Mihomo YAML 文本中提取 proxies: 节点对象列表。
// 第二个返回值表示文本中是否合法存在 proxies: 列表块。
func ParseClashYAMLProxies(raw string) ([]map[string]any, bool) {
	cleaned := strings.TrimPrefix(raw, "\ufeff")
	rawLines := strings.Split(strings.ReplaceAll(cleaned, "\r\n", "\n"), "\n")

	lines := make([]yamlLine, 0, min(len(rawLines), 4096))
	var indents []int
	var budget flowBudget
	for _, rl := range rawLines {
		trimmed := stripYAMLComment(rl)
		if strings.TrimSpace(trimmed) == "" {
			continue
		}
		indent := countLeadingIndent(trimmed)
		for len(indents) > 0 && indents[len(indents)-1] >= indent {
			indents = indents[:len(indents)-1]
		}
		indents = append(indents, indent)
		if len(indents) > 32 || !budget.accept(indent, trimmed) {
			return nil, false
		}
		lines = append(lines, yamlLine{
			indent: indent,
			text:   strings.TrimSpace(trimmed),
		})
	}

	startIdx := -1
	baseIndent := 0
	for i, ln := range lines {
		// 必须严格匹配顶层缩进 ln.indent == 0 的 proxies:，防止排在前面的 proxy-groups 内层 proxies: 劫持整份订阅解析。
		if ln.indent != 0 {
			continue
		}
		if ln.text != "proxies:" && !strings.HasPrefix(ln.text, "proxies: ") && !strings.HasPrefix(ln.text, "proxies:\t") {
			continue
		}
		rest := strings.TrimSpace(strings.TrimPrefix(ln.text, "proxies:"))
		if rest == "[]" {
			return []map[string]any{}, true
		}
		if rest != "" && strings.HasPrefix(rest, "[") {
			flowText := rest
			nextIdx := i + 1
			for !isBalancedFlow(flowText) && nextIdx < len(lines) {
				flowText += " " + lines[nextIdx].text
				nextIdx++
			}
			if arr, ok := parseFlowSequence(flowText); ok {
				return toMapSlice(arr), true
			}
		}
		startIdx = i + 1
		baseIndent = ln.indent
		break
	}
	if startIdx < 0 {
		return nil, false
	}

	var block []yamlLine
	for i := startIdx; i < len(lines); i++ {
		ln := lines[i]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent == baseIndent && !strings.HasPrefix(ln.text, "-") {
			break
		}
		block = append(block, ln)
	}
	if len(block) == 0 {
		return []map[string]any{}, true
	}

	listIndent := block[0].indent
	var proxies []map[string]any
	i := 0
	for i < len(block) {
		ln := block[i]
		if ln.indent != listIndent || !isYAMLListMarker(ln.text) {
			i++
			continue
		}
		afterDash := strings.TrimSpace(ln.text[1:])
		if strings.HasPrefix(afterDash, "{") {
			flowText := afterDash
			nextIdx := i + 1
			for !isBalancedFlow(flowText) && nextIdx < len(block) &&
				(block[nextIdx].indent > listIndent || (block[nextIdx].indent == listIndent && !isYAMLListMarker(block[nextIdx].text))) {
				flowText += " " + block[nextIdx].text
				nextIdx++
			}
			if m, ok := parseFlowMapping(flowText); ok {
				proxies = append(proxies, m)
			}
			i = nextIdx
			continue
		}

		itemLines := make([]yamlLine, 0, 12)
		itemIndent := ln.indent + 2
		if afterDash != "" {
			itemLines = append(itemLines, yamlLine{indent: itemIndent, text: afterDash})
		}
		j := i + 1
		for j < len(block) {
			if block[j].indent == listIndent && isYAMLListMarker(block[j].text) {
				break
			}
			if block[j].indent <= listIndent {
				break
			}
			itemLines = append(itemLines, block[j])
			j++
		}
		if len(itemLines) > 0 {
			if afterDash == "" {
				itemIndent = itemLines[0].indent
			} else if len(itemLines) > 1 && itemLines[1].indent > listIndent {
				minChild := itemLines[1].indent
				for k := 1; k < len(itemLines); k++ {
					if itemLines[k].indent < minChild {
						minChild = itemLines[k].indent
					}
				}
				itemLines[0].indent = minChild
				itemIndent = minChild
			}
			m, _ := parseYAMLBlockMapping(itemLines, 0, itemIndent)
			if len(m) > 0 {
				proxies = append(proxies, m)
			}
		}
		i = j
	}
	return proxies, true
}

func parseYAMLBlockMapping(lines []yamlLine, start int, baseIndent int) (map[string]any, int) {
	result := make(map[string]any)
	i := start
	for i < len(lines) {
		ln := lines[i]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent > baseIndent {
			i++
			continue
		}
		key, valStr, hasColon := splitYAMLKeyValue(ln.text)
		if !hasColon || key == "" {
			i++
			continue
		}
		if valStr != "" {
			// 兼容块级映射中跨行的流式对象或流式数组（如 ws-opts: {\n path: /ws\n}），
			// 同时在未闭合单边左括号标量（如 name: [US 洛杉矶）遇到同缩进键值对或无法闭合时止损回退，绝不吞噬后续字段。
			if (strings.HasPrefix(valStr, "{") || strings.HasPrefix(valStr, "[")) && !isBalancedFlow(valStr) {
				flowText := valStr
				nextIdx := i + 1
				aborted := false
				for !isBalancedFlow(flowText) && nextIdx < len(lines) && lines[nextIdx].indent >= baseIndent {
					if lines[nextIdx].indent == baseIndent {
						t := lines[nextIdx].text
						if !strings.HasPrefix(t, "}") && !strings.HasPrefix(t, "]") {
							if k2, _, hasC := splitYAMLKeyValue(t); hasC && k2 != "" {
								aborted = true
								break
							}
						}
					}
					flowText += " " + lines[nextIdx].text
					nextIdx++
				}
				if !aborted && isBalancedFlow(flowText) {
					result[key] = parseYAMLValue(flowText)
					i = nextIdx
					continue
				}
				result[key] = valStr
				i++
				continue
			}
			result[key] = parseYAMLValue(valStr)
			i++
			continue
		}
		if i+1 >= len(lines) {
			result[key] = ""
			i++
			continue
		}
		nextLn := lines[i+1]
		// YAML 1.2 允许列表项与父键采用相同缩进（如 alpn:\n- h2），必须兼容同缩进子列表。
		if nextLn.indent > baseIndent || (nextLn.indent == baseIndent && isYAMLListMarker(nextLn.text)) {
			childIndent := nextLn.indent
			if isYAMLListMarker(nextLn.text) {
				arr, nextI := parseYAMLBlockSequence(lines, i+1, childIndent)
				result[key] = arr
				i = nextI
			} else {
				childMap, nextI := parseYAMLBlockMapping(lines, i+1, childIndent)
				result[key] = childMap
				i = nextI
			}
			continue
		}
		result[key] = ""
		i++
	}
	return result, i
}

func parseYAMLBlockSequence(lines []yamlLine, start int, baseIndent int) ([]any, int) {
	var arr []any
	i := start
	for i < len(lines) {
		ln := lines[i]
		if ln.indent < baseIndent {
			break
		}
		if ln.indent != baseIndent || !isYAMLListMarker(ln.text) {
			break
		}
		after := strings.TrimSpace(ln.text[1:])
		if after == "" {
			if i+1 < len(lines) && lines[i+1].indent > baseIndent {
				m, nextI := parseYAMLBlockMapping(lines, i+1, lines[i+1].indent)
				arr = append(arr, m)
				i = nextI
				continue
			}
			i++
			continue
		}
		if strings.HasPrefix(after, "{") || strings.HasPrefix(after, "[") {
			flowText := after
			nextIdx := i + 1
			for !isBalancedFlow(flowText) && nextIdx < len(lines) && lines[nextIdx].indent >= baseIndent {
				flowText += " " + lines[nextIdx].text
				nextIdx++
			}
			arr = append(arr, parseYAMLValue(flowText))
			i = nextIdx
			continue
		}
		arr = append(arr, parseYAMLValue(after))
		i++
	}
	return arr, i
}

func parseYAMLValue(raw string) any {
	s := strings.TrimSpace(raw)
	if s == "" || s == "~" || strings.EqualFold(s, "null") {
		return nil
	}
	if strings.HasPrefix(s, "{") {
		if m, ok := parseFlowMapping(s); ok {
			return m
		}
	}
	if strings.HasPrefix(s, "[") {
		if arr, ok := parseFlowSequence(s); ok {
			return arr
		}
	}
	if (strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`)) ||
		(strings.HasPrefix(s, `'`) && strings.HasSuffix(s, `'`)) {
		return unquoteYAMLScalar(s)
	}
	switch strings.ToLower(s) {
	case "true":
		return true
	case "false":
		return false
	}
	if iv, err := strconv.ParseInt(s, 10, 64); err == nil {
		return int(iv)
	}
	return s
}

// 在递归解析前线性检查流式集合的深度和分隔符数量。单引号和双引号中的标点是普通数据。
type flowBudget struct {
	depth, items int
	quote        byte
}

func (b *flowBudget) accept(indent int, line string) bool {
	// 进入新的顶层段落（缩进为 0 且非流式闭合续行）时，重置前一段普通文本中残留的未配对括号计数，
	// 防止 rules 等无关段落中的单边括号跨段累加误杀合法订阅。
	trimmed := strings.TrimSpace(line)
	if indent == 0 && b.depth > 0 && trimmed != "" && trimmed[0] != ']' && trimmed[0] != '}' {
		b.depth = 0
		b.quote = 0
	}
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if b.quote != 0 {
			if ch == '\\' && b.quote == '"' {
				i++
				continue
			}
			if ch == '\'' && b.quote == '\'' && i+1 < len(line) && line[i+1] == '\'' {
				i++
				continue
			}
			if ch == b.quote {
				b.quote = 0
			}
			continue
		}
		switch ch {
		case '"', '\'':
			if isQuoteStart(line, i) {
				b.quote = ch
			}
		case '[', '{':
			if b.depth > 0 || isQuoteStart(line, i) {
				b.depth++
				b.items++
			}
		case ']', '}':
			if b.depth > 0 {
				b.depth--
			}
		case ',':
			if b.depth > 0 {
				b.items++
			}
		}
		if b.depth > 32 || b.items > 200000 {
			return false
		}
	}
	if b.depth == 0 {
		b.quote = 0
	}
	return true
}
