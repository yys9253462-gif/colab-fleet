// 包 proxycore 的 Clash YAML 流式映射/序列与词法辅助模块。
package proxycore

import (
	"strconv"
	"strings"
)

func parseFlowMapping(raw string) (map[string]any, bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "{") || !strings.HasSuffix(s, "}") {
		return nil, false
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	res := make(map[string]any)
	if inner == "" {
		return res, true
	}
	parts := splitTopLevelComma(inner)
	for _, part := range parts {
		k, v, ok := splitYAMLKeyValue(strings.TrimSpace(part))
		if !ok || k == "" {
			continue
		}
		res[k] = parseYAMLValue(v)
	}
	return res, true
}

func parseFlowSequence(raw string) ([]any, bool) {
	s := strings.TrimSpace(raw)
	if !strings.HasPrefix(s, "[") || !strings.HasSuffix(s, "]") {
		return nil, false
	}
	inner := strings.TrimSpace(s[1 : len(s)-1])
	if inner == "" {
		return []any{}, true
	}
	parts := splitTopLevelComma(inner)
	res := make([]any, 0, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			continue
		}
		res = append(res, parseYAMLValue(p))
	}
	return res, true
}

func splitTopLevelComma(s string) []string {
	var parts []string
	var cur strings.Builder
	depthBrace := 0
	depthBracket := 0
	inSingle := false
	inDouble := false
	escaped := false

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			cur.WriteByte(ch)
			escaped = false
			continue
		}
		if inDouble {
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			cur.WriteByte(ch)
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					cur.WriteByte(ch)
					cur.WriteByte(s[i+1])
					i++
					continue
				}
				inSingle = false
			}
			cur.WriteByte(ch)
			continue
		}
		switch ch {
		case '"':
			if isQuoteStart(s, i) {
				inDouble = true
			}
			cur.WriteByte(ch)
		case '\'':
			if isQuoteStart(s, i) {
				inSingle = true
			}
			cur.WriteByte(ch)
		case '{':
			depthBrace++
			cur.WriteByte(ch)
		case '}':
			if depthBrace > 0 {
				depthBrace--
			}
			cur.WriteByte(ch)
		case '[':
			depthBracket++
			cur.WriteByte(ch)
		case ']':
			if depthBracket > 0 {
				depthBracket--
			}
			cur.WriteByte(ch)
		case ',':
			if depthBrace == 0 && depthBracket == 0 {
				parts = append(parts, cur.String())
				cur.Reset()
			} else {
				cur.WriteByte(ch)
			}
		default:
			cur.WriteByte(ch)
		}
	}
	if cur.Len() > 0 {
		parts = append(parts, cur.String())
	}
	return parts
}

func splitYAMLKeyValue(line string) (string, string, bool) {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			if isQuoteStart(line, i) {
				inDouble = true
			}
		case '\'':
			if isQuoteStart(line, i) {
				inSingle = true
			}
		case ':':
			// 键后冒号必须在行尾或紧跟空白（避免切裂 URL 或 IPv6）
			keyPart := strings.TrimSpace(line[:i])
			quotedKey := len(keyPart) >= 2 && ((keyPart[0] == '"' && keyPart[len(keyPart)-1] == '"') || (keyPart[0] == '\'' && keyPart[len(keyPart)-1] == '\''))
			if quotedKey || i+1 == len(line) || line[i+1] == ' ' || line[i+1] == '\t' {
				key := unquoteYAMLScalar(strings.TrimSpace(line[:i]))
				val := strings.TrimSpace(line[i+1:])
				return key, val, true
			}
		}
	}
	return "", "", false
}

func unquoteYAMLScalar(s string) string {
	if len(s) < 2 {
		return s
	}
	if s[0] == '"' && s[len(s)-1] == '"' {
		if unq, err := strconv.Unquote(s); err == nil {
			return unq
		}
		return s[1 : len(s)-1]
	}
	if s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

func stripYAMLComment(line string) string {
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(line); i++ {
		ch := line[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(line) && line[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			if isQuoteStart(line, i) {
				inDouble = true
			}
		case '\'':
			if isQuoteStart(line, i) {
				inSingle = true
			}
		case '#':
			if i == 0 || line[i-1] == ' ' || line[i-1] == '\t' {
				return line[:i]
			}
		}
	}
	return line
}

func isBalancedFlow(s string) bool {
	depthBrace := 0
	depthBracket := 0
	inSingle := false
	inDouble := false
	escaped := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if escaped {
			escaped = false
			continue
		}
		if inDouble {
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inDouble = false
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			if isQuoteStart(s, i) {
				inDouble = true
			}
		case '\'':
			if isQuoteStart(s, i) {
				inSingle = true
			}
		case '{':
			depthBrace++
		case '}':
			depthBrace--
		case '[':
			depthBracket++
		case ']':
			depthBracket--
		}
	}
	return depthBrace <= 0 && depthBracket <= 0
}

// isQuoteStart 依据 YAML 标量边界判定位置 i 是否为引号字符串或流式集合起点。
// 仅当位于开头，或跳过前导空白后紧接 YAML 结构分隔符（: , [ { 或列表项 -）时才返回 true，
// 防止未加引号的节点名称中含撇号（如 Tom's US、Côte d'Ivoire）误进入单引号状态吞噬后续节点。
func isQuoteStart(s string, i int) bool {
	j := i - 1
	for j >= 0 && (s[j] == ' ' || s[j] == '\t') {
		j--
	}
	if j < 0 {
		return true
	}
	switch s[j] {
	case ':', ',', '[', '{':
		return true
	case '-':
		return j == 0 || s[j-1] == ' ' || s[j-1] == '\t'
	default:
		return false
	}
}

func countLeadingIndent(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' {
			n++
		} else if s[i] == '\t' {
			n += 2
		} else {
			break
		}
	}
	return n
}

func isYAMLListMarker(trimmed string) bool {
	return trimmed == "-" || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "-\t")
}

func toMapSlice(arr []any) []map[string]any {
	out := make([]map[string]any, 0, len(arr))
	for _, item := range arr {
		if m, ok := item.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}
