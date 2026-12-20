// 包 proxycore 的 Clash YAML 流式映射/序列与词法辅助模块。
package proxycore

import (
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf16"
	"unicode/utf8"
)

const maxFlowDepth = 32

// 真实递归和行级预检分别限深。无论缩进如何，进入新容器时都要检查深度。
type flowParser struct{ invalid bool }

func parseFlowMapping(raw string) (map[string]any, bool) {
	var f flowParser
	return f.mapping(raw, 0)
}

func (f *flowParser) mapping(raw string, depth int) (map[string]any, bool) {
	if f.invalid || depth >= maxFlowDepth {
		f.invalid = true
		return nil, false
	}
	s := strings.TrimSpace(raw)
	if !isSingleWrappedFlow(s, '{', '}') {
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
		res[k] = f.value(v, depth+1)
		if f.invalid {
			return nil, false
		}
	}
	return res, true
}

func parseFlowSequence(raw string) ([]any, bool) {
	var f flowParser
	return f.sequence(raw, 0)
}

func (f *flowParser) sequence(raw string, depth int) ([]any, bool) {
	if f.invalid || depth >= maxFlowDepth {
		f.invalid = true
		return nil, false
	}
	s := strings.TrimSpace(raw)
	if !isSingleWrappedFlow(s, '[', ']') {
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
		res = append(res, f.value(p, depth+1))
		if f.invalid {
			return nil, false
		}
	}
	return res, true
}

// isSingleWrappedFlow 校验 s 是否整体由一对匹配的 openCh/closeCh 包裹且中途不提前归零闭合，
// 防止如 "[🇺🇸] 洛杉矶 [1x]" 这类首尾恰好带方括号的普通节点名被误判为流式数组导致名称与地区丢失。
func isSingleWrappedFlow(s string, openCh, closeCh byte) bool {
	if len(s) < 2 || s[0] != openCh || s[len(s)-1] != closeCh {
		return false
	}
	if openCh == '[' && !isFlowBracketStart(s, 0) {
		return false
	}
	depth := 1
	inSingle := false
	inDouble := false
	escaped := false
	for i := 1; i < len(s); i++ {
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
		default:
			if ch == openCh {
				if isQuoteStart(s, i) {
					depth++
				}
			} else if ch == closeCh {
				if isFlowCloseToken(s, i) {
					depth--
					if depth == 0 && i < len(s)-1 {
						return false
					}
				}
			}
		}
	}
	return depth == 0 && !inSingle && !inDouble
}

// isFlowCloseToken 判断位置 i 处的流式闭合符（} 或 ]）是否构成结构闭合（后接串尾、空白/换行或流式分隔符），
// 既可识别 "[🇺🇸] 洛杉矶 [1x]" 中的中途闭合，又能防止 "a}b" 词中裸露右括号错误递减外层深度。
func isFlowCloseToken(s string, i int) bool {
	if i+1 >= len(s) {
		return true
	}
	switch s[i+1] {
	case ' ', '\t', '\r', '\n', ',', '}', ']', '#':
		return true
	default:
		return false
	}
}

// isFlowBracketStart 判断位于 s[openIdx] 的 '[' 是否为真正的 YAML 流式序列起点，而非无引号节点名前缀（如 [香港]节点1、[🇺🇸] 洛杉矶）。
// 仅在 512 字节窗口内向前窥视首个配对 ']'：若闭合后跳过水平空白仍紧跟正文字符（非分隔符/闭合符/换行/注释/串尾），则判定为普通标量前缀返回 false。
func isFlowBracketStart(s string, openIdx int) bool {
	if openIdx < 0 || openIdx >= len(s) || s[openIdx] != '[' {
		return false
	}
	limit := openIdx + 512
	if limit > len(s) {
		limit = len(s)
	}
	depth := 1
	inSingle := false
	inDouble := false
	escaped := false
	for i := openIdx + 1; i < limit; i++ {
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
		case '[':
			depth++
		case ']':
			depth--
			if depth == 0 {
				j := i + 1
				for j < len(s) && (s[j] == ' ' || s[j] == '\t') {
					j++
				}
				if j >= len(s) {
					return true
				}
				switch s[j] {
				case ',', '}', ']', '#', '\r', '\n':
					return true
				default:
					return false
				}
			}
		}
	}
	// 超出窥视窗口或跨行未在本段闭合，视作真正的流式序列（如 proxies: [...] 或多行数组）。
	return true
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
			if isQuoteStart(s, i) {
				depthBrace++
			}
			cur.WriteByte(ch)
		case '}':
			if depthBrace > 0 && isFlowCloseToken(s, i) {
				depthBrace--
			}
			cur.WriteByte(ch)
		case '[':
			if isQuoteStart(s, i) && isFlowBracketStart(s, i) {
				depthBracket++
			}
			cur.WriteByte(ch)
		case ']':
			if depthBracket > 0 && isFlowCloseToken(s, i) {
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
		var decoded string
		if err := json.Unmarshal([]byte(s), &decoded); err == nil {
			return decoded
		}
		if decoded, ok := unescapeYAMLDoubleQuoted(s[1 : len(s)-1]); ok {
			return decoded
		}
		if unq, err := strconv.Unquote(s); err == nil {
			return unq
		}
		// 若内部包含未转义双引号（如 `"abc" "def"` 畸形标量），严禁静默剥除最外层引号损坏字段。
		if hasUnescapedDoubleQuote(s[1 : len(s)-1]) {
			return s
		}
		return s[1 : len(s)-1]
	}
	if s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], "''", "'")
	}
	return s
}

// hasUnescapedDoubleQuote 检测双引号标量内部是否存在未转义的裸双引号。
func hasUnescapedDoubleQuote(inner string) bool {
	escaped := false
	for i := 0; i < len(inner); i++ {
		if escaped {
			escaped = false
			continue
		}
		if inner[i] == '\\' {
			escaped = true
			continue
		}
		if inner[i] == '"' {
			return true
		}
	}
	return false
}

// unescapeYAMLDoubleQuoted 按 YAML 1.2 双引号标量转义规范解码（兼顾 JSON 不支持的 \x、\U、\0、\a、\v、\e、\ 空格与代理对混用）。
func unescapeYAMLDoubleQuoted(inner string) (string, bool) {
	var b strings.Builder
	b.Grow(len(inner))
	for i := 0; i < len(inner); i++ {
		if inner[i] == '"' {
			return "", false
		}
		if inner[i] != '\\' {
			b.WriteByte(inner[i])
			continue
		}
		if i+1 >= len(inner) {
			return "", false
		}
		i++
		switch inner[i] {
		case '"':
			b.WriteByte('"')
		case '\\':
			b.WriteByte('\\')
		case '/':
			b.WriteByte('/')
		case '0':
			b.WriteByte(0)
		case 'a':
			b.WriteByte('\a')
		case 'b':
			b.WriteByte('\b')
		case 't', '\t':
			b.WriteByte('\t')
		case 'n':
			b.WriteByte('\n')
		case 'v':
			b.WriteByte('\v')
		case 'f':
			b.WriteByte('\f')
		case 'r':
			b.WriteByte('\r')
		case 'e':
			b.WriteByte(0x1b)
		case ' ':
			b.WriteByte(' ')
		case 'N':
			b.WriteRune('\u0085')
		case '_':
			b.WriteRune('\u00a0')
		case 'L':
			b.WriteRune('\u2028')
		case 'P':
			b.WriteRune('\u2029')
		case 'x':
			if i+2 >= len(inner) {
				return "", false
			}
			v, err := strconv.ParseUint(inner[i+1:i+3], 16, 32)
			if err != nil {
				return "", false
			}
			b.WriteRune(rune(v))
			i += 2
		case 'u':
			if i+4 >= len(inner) {
				return "", false
			}
			v, err := strconv.ParseUint(inner[i+1:i+5], 16, 32)
			if err != nil {
				return "", false
			}
			r := rune(v)
			i += 4
			if utf16.IsSurrogate(r) && i+6 < len(inner) && inner[i+1] == '\\' && inner[i+2] == 'u' {
				if v2, err2 := strconv.ParseUint(inner[i+3:i+7], 16, 32); err2 == nil {
					if combined := utf16.DecodeRune(r, rune(v2)); combined != utf8.RuneError {
						b.WriteRune(combined)
						i += 6
						continue
					}
				}
			}
			b.WriteRune(r)
		case 'U':
			if i+8 >= len(inner) {
				return "", false
			}
			v, err := strconv.ParseUint(inner[i+1:i+9], 16, 32)
			if err != nil || v > utf8.MaxRune {
				return "", false
			}
			b.WriteRune(rune(v))
			i += 8
		default:
			return "", false
		}
	}
	return b.String(), true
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

type flowBalance struct {
	depthBrace, depthBracket    int
	inSingle, inDouble, escaped bool
}

func (b *flowBalance) scan(s string, start int) bool {
	for i := start; i < len(s); i++ {
		ch := s[i]
		if b.escaped {
			b.escaped = false
			continue
		}
		if b.inDouble {
			if ch == '\\' {
				b.escaped = true
			} else if ch == '"' {
				b.inDouble = false
			}
			continue
		}
		if b.inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
					continue
				}
				b.inSingle = false
			}
			continue
		}
		switch ch {
		case '"':
			if isQuoteStart(s, i) {
				b.inDouble = true
			}
		case '\'':
			if isQuoteStart(s, i) {
				b.inSingle = true
			}
		case '{':
			if isQuoteStart(s, i) {
				b.depthBrace++
			}
		case '}':
			if b.depthBrace > 0 && isFlowCloseToken(s, i) {
				b.depthBrace--
			}
		case '[':
			if isQuoteStart(s, i) && isFlowBracketStart(s, i) {
				b.depthBracket++
			}
		case ']':
			if b.depthBracket > 0 && isFlowCloseToken(s, i) {
				b.depthBracket--
			}
		}
	}
	return b.depthBrace == 0 && b.depthBracket == 0 && !b.inSingle && !b.inDouble
}
func isBalancedFlow(s string) bool {
	var b flowBalance
	return b.scan(s, 0)
}

// 整份订阅共用扫描额度，回退和嵌套解析不返还，避免同一批行被反复拼接。
// 允许常规回看及相邻标量的少量试探。单块上限仍独立生效。
type flowCollector struct {
	lines, bytes int
	exhausted    bool
}

func newFlowCollector(lines, bytes int) *flowCollector {
	return &flowCollector{lines: 3 * lines, bytes: 3 * bytes}
}

func (c *flowCollector) spend(n int) bool {
	if c.exhausted || c.lines <= 0 || n > c.bytes {
		c.exhausted = true
		return false
	}
	c.lines--
	c.bytes -= n
	return true
}

// 单块最大体积沿用订阅上限；只扫描追加部分，跨行保留引号、括号和转义状态。
func (c *flowCollector) collectFlow(first string, lines []yamlLine, next int, accept func(yamlLine) bool) (string, int, bool) {
	const maxBytes = 4 << 20
	const maxLines = 65536
	var b flowBalance
	if !c.spend(len(first)) || len(first) > maxBytes {
		return "", next, false
	}
	if b.scan(first, 0) {
		return first, next, true
	}
	var text strings.Builder
	text.WriteString(first)
	for start := next; next < len(lines); next++ {
		l := lines[next]
		if !c.spend(len(l.text)) {
			return "", len(lines), false
		}
		if accept != nil && !accept(l) {
			break
		}
		offset := text.Len()
		if next-start+1 >= maxLines || len(l.text)+1 > maxBytes-offset {
			return "", next, false
		}
		text.WriteByte(' ')
		text.WriteString(l.text)
		if b.scan(text.String(), offset) {
			return text.String(), next + 1, true
		}
	}
	return text.String(), next, false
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
