// 本文件提供跨模块统一的凭据脱敏能力，覆盖主流令牌、鉴权头、查询参数、带密连接串及 libpq 键值凭据。
package core

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const redactedPlaceholder = "[已脱敏]"

var (
	// 数据库、缓存与代理专用协议：在无空白令牌内允许密码含未转义斜杠、问号、井号或多余艾特，统一脱敏至最后一个艾特。
	connSchemeCredRe = regexp.MustCompile(`(?i)\b((?:postgres(?:ql)?|pg|mysql|mariadb|mongodb(?:\+srv)?|rediss?|amqps?|socks4a?|socks5h?|unix)://)((?:\[已脱敏\]|[^\s"'<>` + "`" + `)\]}])+)@`)

	// 常规网络协议（HTTP/WebSocket/FTP/SSH）：仅脱敏主机段之前的用户信息段，避免误伤路径中的邮箱。
	genericSchemeCredRe = regexp.MustCompile(`(?i)\b((?:https?|wss?|ftps?|ssh)://)((?:\[已脱敏\]|[^/\s"'<>` + "`" + `)\]}])+)@`)

	// 查询串与表单敏感参数起始前缀（以 ? 或 & 引导）：配合扫描器处理含分号的口令尾部，避免提前截断漏尾。
	urlQuerySecretPrefixRe = regexp.MustCompile(`(?i)[?&](?:colab-runtime-proxy-token|client_secret|code|access_token|refresh_token|id_token|api_key|apikey|sslpassword|password|passwd|pwd|token|key|secret)=`)

	// 非查询串位置的独立键值或表单起始参数前缀（如表单体首项 client_secret=... 或独立日志 api_key=...），配合分号与引号扫描防截断漏尾。
	standaloneKVSecretPrefixRe = regexp.MustCompile(`(?i)(^|[\s"'(\[{,;，；])((?:colab-runtime-proxy-token|client_secret|access_token|refresh_token|id_token|api_key|apikey|api-key|hf_token|secret|access_key)[ \t]*=[ \t]*)`)

	// 独立位置的 code=... 参数前缀（需排除常见 1~3 位数字状态码/退出码，避免误伤错误日志）。
	standaloneCodeSecretPrefixRe = regexp.MustCompile(`(?i)(^|[\s"'(\[{,;，；])(code=)`)
	shortNumericCodeRe           = regexp.MustCompile(`^-?\d{1,3}$`)

	// JSON 字符串形式的敏感字段（支持转义引号与尾部转义反斜杠，避免提前截断并保持 JSON 合法）。
	jsonSecretFieldRe = regexp.MustCompile(`(?i)("(?:authorization|colab-runtime-proxy-token|client_secret|x-api-key|x-goog-colab-token|proxy-authorization|set-cookie|cookie|sslpassword|password|passwd|pwd|refresh_token|access_token|id_token|api_key|apikey|api-key|secret|hf_token|access_key)"[ \t]*:[ \t]*")((?:\\.|[^"\\\r\n])+)(")`)

	// JSON 字符串数组形式的敏感字段前缀（例如 {"Authorization": ["Bearer ..."], "Cookie": ["a=1", "b=2"]}）。
	jsonSecretArrayStartRe = regexp.MustCompile(`(?i)"(?:authorization|colab-runtime-proxy-token|client_secret|x-api-key|x-goog-colab-token|proxy-authorization|set-cookie|cookie|sslpassword|password|passwd|pwd|refresh_token|access_token|id_token|api_key|apikey|api-key|secret|hf_token|access_key)"[ \t]*:[ \t]*\[`)

	// HTTP 鉴权头（Bearer / Basic），仅匹配水平空白，避免跨行误吞下一行日志。
	authHeaderSecretRe = regexp.MustCompile(`(?i)\b(Bearer|Basic)([ \t]+)(\[已脱敏\]|[^\s,'"` + "`" + `<>)\]},;，；。）】]+)`)

	// x-api-key / x-goog-colab-token / api_key / hf_token 请求头或冒号键值对起始前缀（配合扫描器统一处理引号、切片与含方括号的无引号值）。
	headerTokenPrefixRe = regexp.MustCompile(`(?i)\b(?:x-api-key|x-goog-colab-token|api_key|apikey|api-key|hf_token)[ \t]*([:=])[ \t]*`)

	// Cookie / Set-Cookie / Proxy-Authorization / Authorization 协议头起始匹配（仅水平空白，严禁跨行）。
	multiValHeaderStartRe = regexp.MustCompile(`(?i)(^|[^A-Za-z0-9_\-])(set-cookie|cookie|proxy-authorization|authorization)([ \t]*:[ \t]*)`)
	authSchemePrefixRe    = regexp.MustCompile(`(?i)^(Bearer|Basic)([ \t]+)`)

	// 主流第三方与本系统独立令牌正则（不含前导边界需求的词边界令牌）。
	// 注意：AKIA/ASIA 与 JWT(eyJ) 保持区分大小写，防止误伤普通英文单词（如 asian）。
	standaloneTokenRe = regexp.MustCompile(
		`(?i:\bsk-nexus-[A-Za-z0-9_\-]{6,}` +
			`|\bsk-[A-Za-z0-9_\-]{8,}` +
			`|\bGOCSPX-[A-Za-z0-9_\-]{6,}` +
			`|\bya29\.[A-Za-z0-9_\-]+(?:\.[A-Za-z0-9_\-]+)*` +
			`|\bgh[a-z]_[A-Za-z0-9_]{8,}` +
			`|\bgithub_pat_[A-Za-z0-9_]{8,}` +
			`|\bnxs_[A-Za-z0-9_\-]{6,}` +
			`|\bnxt_[A-Za-z0-9_\-]{6,})` +
			// Hugging Face 令牌为小写 hf_ 加字母数字，区分大小写且不含下划线（也不会误伤 hf_hub_download 这类函数名），避免误伤 HF_HUB_OFFLINE 等环境变量名。
			`|\bhf_[A-Za-z0-9]{8,}` +
			`|\bAIza[0-9A-Za-z_\-]{20,}` +
			`|\b(?:AKIA|ASIA)[A-Z0-9]{12,}\b` +
			`|\beyJ[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{6,}`,
	)

	// 谷歌刷新令牌（1//...）：由于斜杠不构成词边界，使用前导非字母数字下划线锚定。
	googleRefreshTokenRe = regexp.MustCompile(`(^|[^A-Za-z0-9_])1//[A-Za-z0-9_\-\.]{8,}`)

	// 标准大写 Shell 环境变量占位（$VAR / ${VAR} / ${VAR:-} / ${VAR-}），供备份脚本模式豁免非字面量引用。
	shellEnvVarPlaceholderRe = regexp.MustCompile(`^\$(?:[A-Z_][A-Z0-9_]*|\{[A-Z_][A-Z0-9_]*(?::-|-)?\})$`)
)

type redactOptions struct {
	backupScriptMode bool
}

// looksLikeAuthCredential 区分鉴权头里的凭据与普通英文（如 "a basic workflow"、"Basic authentication"）：
// 真实 Bearer/Basic 值至少 8 位且含数字/符号，或为纯字母 Base64/高熵令牌（混大小写 >=12 位、全大写 >=16 位或 >=20 位）。
func looksLikeAuthCredential(v string) bool {
	if v == redactedPlaceholder {
		return true
	}
	if len(v) < 8 {
		return false
	}
	if strings.ContainsAny(v, "0123456789._~+/=-") {
		return true
	}
	hasUpper, hasLower := false, false
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= 'A' && c <= 'Z' {
			hasUpper = true
		} else if c >= 'a' && c <= 'z' {
			hasLower = true
		} else {
			return false
		}
	}
	if hasUpper && hasLower && len(v) >= 12 {
		return true
	}
	if hasUpper && !hasLower && len(v) >= 16 {
		return true
	}
	return len(v) >= 20
}

// RedactSecrets 对日志、错误信息、远端输出与导出文本中的各类凭据执行统一脱敏。
// 合集覆盖：sk-/sk-nexus-、Bearer/Basic、GOCSPX-、ya29.（含多段点）、1//、gh*_/github_pat_、
// AKIA/ASIA、nxs_/nxt_、hf_、JWT、x-api-key、client_secret=/code=、?colab-runtime-proxy-token=、
// 以及带密数据库/代理连接串（含 libpq 的 password/passwd/pwd/sslpassword 与反斜杠转义/分号防截断）。
func RedactSecrets(s string) string {
	return redactSecretsWithOptions(s, redactOptions{backupScriptMode: false})
}

// RedactSecretsForBackup 对导出备份中的命令书签、自定义配方脚本与配置文本执行脱敏：
// 完整保留连接串、协议头、JSON 字段与独立令牌的统一脱敏能力，同时针对 Shell 备份脚本场景：
// 1. 豁免标准环境变量引用（$VAR/${VAR}/"$VAR"/"${VAR}"）与空引号赋值（""/”），严禁截断残留孤立右花括号；
// 2. 不把 POSIX 工作目录变量 PWD=... 当作密码键误脱敏（小写 libpq pwd=... 及值内嵌连接串/令牌仍正常脱敏）。
func RedactSecretsForBackup(s string) string {
	return redactSecretsWithOptions(s, redactOptions{backupScriptMode: true})
}

// TruncateRunes 按 UTF-8 Unicode 字符（rune）安全截断文本，绝不切碎多字节中文字符导致非法 UTF-8 字节。
// maxRunes <= 0 时返回空串；未超过上限时原样返回零额外分配。
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || s == "" {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i]
		}
		count++
	}
	return s
}

// TruncateRunesWithSuffix 按 UTF-8 字符安全截断文本并在发生截断时追加后缀（如 "..."）；未超限时原样返回。
func TruncateRunesWithSuffix(s string, maxRunes int, suffix string) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	return TruncateRunes(s, maxRunes) + suffix
}

// RedactAndTruncateRunes 先执行全量统一凭据脱敏，再按 UTF-8 字符上限安全截断，
// 从根源杜绝「先截断砍掉 JWT 尾段或代理 @ 再脱敏」导致的半截凭据明文泄露与非法 UTF-8。
// maxRunes <= 0 时仅脱敏不截断。
func RedactAndTruncateRunes(s string, maxRunes int) string {
	redacted := RedactSecrets(s)
	if maxRunes <= 0 {
		return redacted
	}
	return TruncateRunes(redacted, maxRunes)
}

func redactSecretsWithOptions(s string, opt redactOptions) string {
	if s == "" {
		return ""
	}
	out := connSchemeCredRe.ReplaceAllString(s, "${1}"+redactedPlaceholder+"@")
	out = genericSchemeCredRe.ReplaceAllString(out, "${1}"+redactedPlaceholder+"@")
	out = redactURLQuerySecrets(out)
	out, _ = maskLibpqSecretKV(out, redactedPlaceholder, false, opt.backupScriptMode)
	out = redactStandaloneKVSecrets(out, standaloneKVSecretPrefixRe, false, opt.backupScriptMode)
	out = redactStandaloneKVSecrets(out, standaloneCodeSecretPrefixRe, true, opt.backupScriptMode)
	out = jsonSecretFieldRe.ReplaceAllString(out, "${1}"+redactedPlaceholder+"${3}")
	out = redactJSONSecretArrays(out)
	out = redactMultiValHTTPHeaders(out)
	out = authHeaderSecretRe.ReplaceAllStringFunc(out, func(match string) string {
		sub := authHeaderSecretRe.FindStringSubmatch(match)
		if len(sub) != 4 || !looksLikeAuthCredential(sub[3]) {
			return match
		}
		return sub[1] + sub[2] + redactedPlaceholder
	})
	out = redactHeaderTokenValues(out, opt.backupScriptMode)
	out = standaloneTokenRe.ReplaceAllString(out, redactedPlaceholder)
	out = googleRefreshTokenRe.ReplaceAllString(out, "${1}"+redactedPlaceholder)
	return out
}

// redactMultiValHTTPHeaders 脱敏 Cookie、Set-Cookie 与 Proxy-Authorization 协议头值。
// 同时兼容多行原始 HTTP 头、Go http.Header 映射切片（Header:[...]）与外层单双引号包裹（如 curl -H 'Cookie: ...'）。
func redactMultiValHTTPHeaders(s string) string {
	matches := multiValHeaderStartRe.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	last := 0
	for _, m := range matches {
		headerStart := m[4]
		if headerStart < last {
			continue
		}
		headerName := strings.ToLower(s[m[4]:m[5]])
		valStart := m[1]
		if valStart >= len(s) || s[valStart] == '\r' || s[valStart] == '\n' {
			continue
		}
		// 判定外层定界符：仅当无引号包裹、冒号紧贴 '[' 无水平空白，且通过方括号嵌套深度与闭合后边界校验时按 Go http.Header 切片处理。
		var wrapQuote byte
		if headerStart > 0 && (s[headerStart-1] == '\'' || s[headerStart-1] == '"') {
			wrapQuote = s[headerStart-1]
		}
		colonAdjacent := wrapQuote == 0 && valStart > m[6] && s[valStart-1] == ':'
		if colonAdjacent {
			if sliceEnd, closed, ok := scanGoHeaderSliceEnd(s, valStart); ok {
				inner := s[valStart+1 : sliceEnd]
				if strings.TrimSpace(inner) == "" {
					continue
				}
				out.WriteString(s[last : valStart+1])
				out.WriteString(redactHTTPHeaderValue(headerName, inner))
				if closed {
					out.WriteByte(']')
					last = sliceEnd + 1
				} else {
					// 截断日志导致切片未闭合时必须脱敏至行尾，绝不跳过放行明文。
					last = sliceEnd
				}
				continue
			}
		}
		var valEnd int
		i := valStart
		for i < len(s) && s[i] != '\r' && s[i] != '\n' {
			if wrapQuote == '"' && s[i] == '\\' && i+1 < len(s) && s[i+1] != '\r' && s[i+1] != '\n' {
				i += 2
				continue
			}
			if wrapQuote != 0 && s[i] == wrapQuote {
				break
			}
			i++
		}
		valEnd = i
		rawVal := s[valStart:valEnd]
		if strings.TrimSpace(rawVal) == "" {
			continue
		}
		out.WriteString(s[last:valStart])
		out.WriteString(redactHTTPHeaderValue(headerName, rawVal))
		last = valEnd
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

func redactHTTPHeaderValue(headerName, val string) string {
	if val == redactedPlaceholder {
		return val
	}
	if headerName == "proxy-authorization" || headerName == "authorization" {
		if loc := authSchemePrefixRe.FindStringSubmatchIndex(val); len(loc) == 6 {
			// 保留 Bearer / Basic 方案前缀，将其后全部凭据统一脱敏。
			return val[:loc[1]] + redactedPlaceholder
		}
	}
	return redactedPlaceholder
}

// redactJSONSecretArrays 脱敏 JSON 敏感键的字符串数组值（如 http.Header 序列化后的 {"Authorization": ["Bearer ..."]}），
// 仅替换非空字符串元素并保持合法 JSON 语法。
func redactJSONSecretArrays(s string) string {
	matches := jsonSecretArrayStartRe.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	last := 0
	n := len(s)
	for _, m := range matches {
		if m[0] < last {
			continue
		}
		i := m[1]
		var elemBuf strings.Builder
		changed := false
		valid := true
		for i < n {
			for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
				elemBuf.WriteByte(s[i])
				i++
			}
			if i >= n {
				valid = false
				break
			}
			if s[i] == ']' {
				elemBuf.WriteByte(']')
				i++
				break
			}
			if s[i] != '"' {
				valid = false
				break
			}
			strStart := i
			i++
			closed := false
			for i < n && s[i] != '\r' && s[i] != '\n' {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if s[i] == '"' {
					i++
					closed = true
					break
				}
				i++
			}
			if !closed {
				valid = false
				break
			}
			if i > strStart+2 {
				elemBuf.WriteByte('"')
				elemBuf.WriteString(redactedPlaceholder)
				elemBuf.WriteByte('"')
				changed = true
			} else {
				elemBuf.WriteString(s[strStart:i])
			}
			for i < n && (s[i] == ' ' || s[i] == '\t' || s[i] == '\r' || s[i] == '\n') {
				elemBuf.WriteByte(s[i])
				i++
			}
			if i < n && s[i] == ',' {
				elemBuf.WriteByte(',')
				i++
				continue
			}
			if i < n && s[i] == ']' {
				elemBuf.WriteByte(']')
				i++
				break
			}
			valid = false
			break
		}
		if valid && changed {
			out.WriteString(s[last:m[1]])
			out.WriteString(elemBuf.String())
			last = i
		}
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

// redactHeaderTokenValues 统一脱敏 x-api-key、x-goog-colab-token、api_key 与 hf_token 的带引号值、
// Go http.Header 切片（含截断未闭合切片）以及含普通方括号的无引号值，同时保留外层容器括号。
// 备份脚本模式下对等号赋值遵循 Shell 环境变量占位（$VAR/${VAR}/"$VAR"/"${VAR}"）与空引号豁免。
func redactHeaderTokenValues(s string, backupScriptMode bool) string {
	matches := headerTokenPrefixRe.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	last := 0
	skipUntil := 0
	for _, m := range matches {
		if m[0] < last || m[0] < skipUntil {
			continue
		}
		sep := s[m[2]:m[3]]
		// 备份脚本模式下，${HF_TOKEN:-} / ${API_KEY:-} 中的 "HF_TOKEN:" 属于 Shell 空默认值参数展开，而非协议头键值对。
		if backupScriptMode && sep == ":" && m[0] >= 2 && s[m[0]-2:m[0]] == "${" {
			if endPos, ok := matchShellEnvVarPlaceholderAt(s, m[0]-2); ok {
				if endPos > skipUntil {
					skipUntil = endPos
				}
				continue
			}
		}
		valStart := m[1]
		if valStart >= len(s) || s[valStart] == '\r' || s[valStart] == '\n' {
			continue
		}
		switch s[valStart] {
		case '"', '\'':
			quote := s[valStart]
			end, closed := scanFreeTextQuotedEnd(s, valStart, quote, quote == '"')
			if backupScriptMode && sep == "=" && closed && isBackupExemptQuotedValue(s, valStart, end, quote) {
				if end > skipUntil {
					skipUntil = end
				}
				continue
			}
			if closed {
				if end <= valStart+2 {
					continue
				}
				out.WriteString(s[last : valStart+1])
				out.WriteString(redactedPlaceholder)
				out.WriteByte(quote)
				last = end
			} else if end > valStart+1 {
				out.WriteString(s[last : valStart+1])
				out.WriteString(redactedPlaceholder)
				last = end
			}
		case '[':
			if sep == ":" && m[3] == valStart {
				if sliceEnd, closed, ok := scanGoHeaderSliceEnd(s, valStart); ok {
					if strings.TrimSpace(s[valStart+1:sliceEnd]) == "" {
						continue
					}
					out.WriteString(s[last : valStart+1])
					out.WriteString(redactedPlaceholder)
					if closed {
						out.WriteByte(']')
						last = sliceEnd + 1
					} else {
						last = sliceEnd
					}
					continue
				}
			}
			valEnd := scanHeaderPlainTokenEnd(s, valStart)
			if valEnd <= valStart {
				continue
			}
			out.WriteString(s[last:valStart])
			out.WriteString(redactedPlaceholder)
			last = valEnd
		default:
			if backupScriptMode && sep == "=" {
				if endPos, ok := matchShellEnvVarPlaceholderAt(s, valStart); ok {
					if endPos > skipUntil {
						skipUntil = endPos
					}
					continue
				}
			}
			valEnd := scanHeaderPlainTokenEnd(s, valStart)
			if valEnd <= valStart {
				continue
			}
			out.WriteString(s[last:valStart])
			out.WriteString(redactedPlaceholder)
			last = valEnd
		}
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

// scanGoHeaderSliceEnd 判定并扫描 Go http.Header 映射切片（格式 Header:[...]）：
// 调用方已确认冒号紧贴 '[' 且中间无水平空白；扫描期间跳过 [已脱敏] 并维护方括号嵌套深度：
//   - 遇深度归零的 ']' 且紧跟非空白/非行尾/非外层 ']' 的正文（如 Cookie:[pref]=1 或 x-api-key:[k1]SECRET）时，
//     判定非 Go 切片并返回 ok=false 交由通用扫描器整段脱敏；
//   - 若闭合 ']' 后紧邻串尾、行尾、外层 ']' 或下一 Go http.Header 键（Name:[），立即确认闭合；
//   - 若闭合 ']' 后为空白加非头键正文，则继续前瞻：若同行后续存在更外层合法闭合 ']'（切片内含孤立 ']'，如 Cookie:[tag] sid=SECRET] Host:[keep]）
//     则吸收至最终合法闭合位，否则回退首个空白前闭合位避免误吞后续普通日志；
//   - 截断日志导致未闭合时脱敏至行尾并保留开 '['。
func scanGoHeaderSliceEnd(s string, valStart int) (end int, closed bool, ok bool) {
	if valStart >= len(s) || s[valStart] != '[' || strings.HasPrefix(s[valStart:], redactedPlaceholder) {
		return valStart, false, false
	}
	i := valStart + 1
	depth := 1
	fallbackClose := -1
	for i < len(s) && s[i] != '\r' && s[i] != '\n' {
		if strings.HasPrefix(s[i:], redactedPlaceholder) {
			i += len(redactedPlaceholder)
			continue
		}
		switch s[i] {
		case '[':
			depth++
		case ']':
			if depth > 0 {
				depth--
			}
			if depth == 0 {
				after := i + 1
				if isStrictGoHeaderSliceBoundary(s, after) {
					return i, true, true
				}
				if after < len(s) && (s[after] == ' ' || s[after] == '\t') {
					if fallbackClose < 0 {
						fallbackClose = i
					}
					// 继续探查同行是否存在包裹内嵌孤立 ']' 的真正切片闭合符。
					i++
					continue
				}
				if fallbackClose >= 0 {
					return fallbackClose, true, true
				}
				return valStart, false, false
			}
		}
		i++
	}
	if fallbackClose >= 0 {
		return fallbackClose, true, true
	}
	return i, false, true
}

func isStrictGoHeaderSliceBoundary(s string, pos int) bool {
	n := len(s)
	if pos >= n || s[pos] == '\r' || s[pos] == '\n' || s[pos] == ']' {
		return true
	}
	if s[pos] != ' ' && s[pos] != '\t' {
		return false
	}
	j := pos
	for j < n && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j >= n || s[j] == '\r' || s[j] == '\n' || s[j] == ']' {
		return true
	}
	// 检查是否紧邻下一个 Go http.Header 键（如 "Host:["、"Set-Cookie:["）。
	keyStart := j
	for j < n && ((s[j] >= 'a' && s[j] <= 'z') || (s[j] >= 'A' && s[j] <= 'Z') || (s[j] >= '0' && s[j] <= '9') || s[j] == '-') {
		j++
	}
	return j > keyStart && j+1 < n && s[j] == ':' && s[j+1] == '['
}

func scanHeaderPlainTokenEnd(s string, start int) int {
	n := len(s)
	i := start
	bracketDepth := 0
	for i < n {
		if strings.HasPrefix(s[i:], redactedPlaceholder) {
			i += len(redactedPlaceholder)
			continue
		}
		ch := s[i]
		if ch == '[' {
			bracketDepth++
			i++
			continue
		}
		if ch == ']' {
			if bracketDepth > 0 {
				bracketDepth--
				i++
				continue
			}
			break
		}
		if ch == ';' {
			if isFollowedByKVOrLineEnd(s, i+1) || isURLQueryStopAt(s, i+1) {
				break
			}
			i++
			continue
		}
		if isURLQueryStopAt(s, i) {
			break
		}
		i++
	}
	return i
}

// redactStandaloneKVSecrets 脱敏独立键值或表单首项敏感参数（含分号前瞻扫描，避免含分号口令在分号处截断漏尾）。
func redactStandaloneKVSecrets(s string, prefixRe *regexp.Regexp, skipShortNumeric, backupScriptMode bool) string {
	matches := prefixRe.FindAllStringSubmatchIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	last := 0
	for _, m := range matches {
		if m[4] < last {
			continue
		}
		valStart := m[1]
		if valStart >= len(s) {
			continue
		}
		if s[valStart] == '"' || s[valStart] == '\'' {
			// 统一脱敏带引号敏感字面量（如 client_secret="xxx"、secret='yyy'、access_token="zzz"），
			// 在备份脚本模式下仍精确豁免空引号（""/''）与标准环境变量占位（"$VAR"/"${VAR}"），彻底堵住 S64-A32-02 逃逸。
			quote := s[valStart]
			end, closed := scanFreeTextQuotedEnd(s, valStart, quote, quote == '"')
			if backupScriptMode && closed && isBackupExemptQuotedValue(s, valStart, end, quote) {
				continue
			}
			if closed {
				if end <= valStart+2 {
					continue
				}
				inner := s[valStart+1 : end-1]
				if skipShortNumeric && shortNumericCodeRe.MatchString(inner) {
					continue
				}
				if backupScriptMode && end < len(s) && !isShellEnvValueBoundary(s, end) {
					wordEnd := scanBackupStandaloneUnquotedEnd(s, end)
					out.WriteString(s[last:valStart])
					out.WriteString(redactedPlaceholder)
					last = wordEnd
					continue
				}
				out.WriteString(s[last : valStart+1])
				out.WriteString(redactedPlaceholder)
				out.WriteByte(quote)
				last = end
			} else if end > valStart+1 {
				out.WriteString(s[last : valStart+1])
				out.WriteString(redactedPlaceholder)
				last = end
			}
			continue
		}
		if backupScriptMode {
			if _, ok := matchShellEnvVarPlaceholderAt(s, valStart); ok {
				continue
			}
		}
		var valEnd int
		if backupScriptMode {
			valEnd = scanBackupStandaloneUnquotedEnd(s, valStart)
		} else {
			valEnd = scanURLQuerySecretEnd(s, valStart)
		}
		if valEnd <= valStart {
			continue
		}
		if skipShortNumeric && shortNumericCodeRe.MatchString(s[valStart:valEnd]) {
			continue
		}
		out.WriteString(s[last:valStart])
		out.WriteString(redactedPlaceholder)
		last = valEnd
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

// redactURLQuerySecrets 脱敏链接查询串中的敏感参数，遇到分号仅当其后为合法键值对、空白、行尾或结束标点时停止，
// 防止带分号的查询串口令（如 ?password=前段;后段&ssl=true）被提前截断漏出后半明文。
func redactURLQuerySecrets(s string) string {
	matches := urlQuerySecretPrefixRe.FindAllStringIndex(s, -1)
	if len(matches) == 0 {
		return s
	}
	var out strings.Builder
	out.Grow(len(s))
	last := 0
	for _, m := range matches {
		if m[0] < last {
			continue
		}
		valStart := m[1]
		valEnd := scanURLQuerySecretEnd(s, valStart)
		if valEnd <= valStart {
			continue
		}
		out.WriteString(s[last:valStart])
		out.WriteString(redactedPlaceholder)
		last = valEnd
	}
	if last == 0 {
		return s
	}
	out.WriteString(s[last:])
	return out.String()
}

func isURLQueryStopAt(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	ch := s[pos]
	switch ch {
	case ' ', '\t', '\r', '\n', '&', '"', '\'', '<', '>', '`', ')', ']', '}', ',':
		return true
	}
	for _, punc := range []string{"，", "；", "。", "）", "】"} {
		if strings.HasPrefix(s[pos:], punc) {
			return true
		}
	}
	return false
}

func scanURLQuerySecretEnd(s string, start int) int {
	n := len(s)
	i := start
	for i < n {
		if strings.HasPrefix(s[i:], redactedPlaceholder) {
			i += len(redactedPlaceholder)
			continue
		}
		if isURLQueryStopAt(s, i) {
			break
		}
		if s[i] == ';' {
			if isFollowedByKVOrLineEnd(s, i+1) || isURLQueryStopAt(s, i+1) {
				break
			}
			i++
			continue
		}
		i++
	}
	return i
}

// MaskLibpqSecretKV 对 libpq 风格键值对（password/passwd/pwd/sslpassword）执行安全脱敏。
// 支持单双引号转义与无引号反斜杠转义（如 \ 空格、\; 分号），并防止未转义分号截断导致后半段密码泄露。
// 参数 strictDSN 为真时（供数据库 DSN 专用脱敏调用），无引号敏感值仅在空白或分号后紧邻合法键值对形态或行尾时终止；
// 参数 strictDSN 为假时（供自由日志文本调用），无引号敏感值遇到未转义空白即终止，遇到分号仅在紧邻合法键值对形态或空白/行尾时终止。
func MaskLibpqSecretKV(s, replacement string, strictDSN bool) (string, bool) {
	return maskLibpqSecretKV(s, replacement, strictDSN, false)
}

func maskLibpqSecretKV(s, replacement string, strictDSN, backupScriptMode bool) (string, bool) {
	if s == "" {
		return "", false
	}
	var out strings.Builder
	out.Grow(len(s))
	i := 0
	n := len(s)
	maskedAny := false

	for i < n {
		// 跳过并保留键值之间的分隔空白、分号及自由文本下的包装标点。
		for i < n && isLibpqSepByte(s[i], strictDSN) {
			out.WriteByte(s[i])
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && s[i] != '=' && !isLibpqSepByte(s[i], strictDSN) {
			i++
		}
		key := s[keyStart:i]
		wsStart := i
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			i++
		}
		if i >= n || s[i] != '=' {
			out.WriteString(s[keyStart:i])
			continue
		}
		// 写入键名、等号前的空白、等号本身及等号后的空白。
		out.WriteString(s[keyStart:wsStart])
		out.WriteString(s[wsStart : i+1])
		i++ // 跳过 '='
		for i < n && (s[i] == ' ' || s[i] == '\t') {
			out.WriteByte(s[i])
			i++
		}
		trimmedKey := strings.TrimSpace(key)
		lowerKey := strings.ToLower(trimmedKey)
		isSecret := isLibpqSecretKey(lowerKey)
		// 备份脚本模式下不对 POSIX 工作目录环境变量 PWD=... 按密码键误脱敏（小写 pwd=... 仍按连接串密码脱敏）。
		if backupScriptMode && !strictDSN && trimmedKey == "PWD" {
			isSecret = false
		}
		valStart := i
		preserveUnmasked := false
		if i < n && (s[i] == '\'' || s[i] == '"') {
			quote := s[i]
			if !strictDSN && !isSecret {
				// 自由文本非敏感键：单引号遵循外壳字面语义（不把 \' 视为转义），单双引号均遇换行止损；
				// 若同行未闭合，则仅保留起始引号并回退至引号后重扫，严防跨行吞噬后续凭据。
				end, closed := scanFreeTextQuotedEnd(s, valStart, quote, quote == '"')
				if closed {
					i = end
				} else {
					out.WriteByte(quote)
					i = valStart + 1
					continue
				}
			} else if !strictDSN && isSecret {
				if quote == '\'' {
					// 先按外壳无转义单引号寻找首个闭合单引号：若闭引号前为奇数个反斜杠且后继紧邻行尾、
					// shell 命令分隔符（&&/||/;/|/&）或新键值对起始，则立即按外壳单引号闭合，
					// 避免吞并同行后续键名与命令并泄露下一凭据；否则回退 libpq 转义单引号续扫。
					literalEnd, literalClosed := scanFreeTextQuotedEnd(s, valStart, quote, false)
					if literalClosed {
						if hasOddTrailingBackslashes(s, valStart+1, literalEnd-1) && !isShellSingleQuoteTailBoundary(s, literalEnd) {
							if escapedEnd, escapedClosed := scanFreeTextQuotedEnd(s, valStart, quote, true); escapedClosed {
								i = escapedEnd
							} else {
								i = literalEnd
							}
						} else {
							i = literalEnd
						}
					} else {
						i = literalEnd
					}
				} else {
					end, _ := scanFreeTextQuotedEnd(s, valStart, quote, true)
					i = end
				}
				if backupScriptMode {
					if isBackupExemptQuotedValue(s, valStart, i, quote) {
						preserveUnmasked = true
					} else if i < n && !isShellEnvValueBoundary(s, i) {
						// 非豁免引号后紧邻无空白 Shell 词拼接（如 PASSWORD="$VAR"FAKE_TAIL 或 PASSWORD=""'FAKE_TAIL'），继续吸收整词防漏尾。
						i = scanBackupStandaloneUnquotedEnd(s, i)
					}
				}
			} else {
				i++
				for i < n {
					if s[i] == '\\' && i+1 < n {
						i += 2
						continue
					}
					if s[i] == quote {
						i++
						break
					}
					i++
				}
			}
		} else if isSecret {
			if backupScriptMode && !strictDSN {
				if envEnd, ok := matchShellEnvVarPlaceholderAt(s, i); ok {
					i = envEnd
					preserveUnmasked = true
				} else {
					i = scanBackupStandaloneUnquotedEnd(s, i)
				}
			} else {
				i = scanLibpqUnquotedSecretEnd(s, i, strictDSN)
			}
		} else {
			for i < n && s[i] != ' ' && s[i] != '\t' && s[i] != '\r' && s[i] != '\n' && s[i] != ';' {
				if s[i] == '\\' && i+1 < n {
					i += 2
					continue
				}
				if !strictDSN && (s[i] == '&' || s[i] == '"' || s[i] == '\'' || s[i] == ')' || s[i] == ']' || s[i] == '}') {
					break
				}
				i++
			}
		}
		if isSecret && !preserveUnmasked {
			out.WriteString(replacement)
			maskedAny = true
		} else {
			out.WriteString(s[valStart:i])
		}
	}
	return out.String(), maskedAny
}

func isLibpqSepByte(b byte, strictDSN bool) bool {
	if b == ' ' || b == '\t' || b == '\r' || b == '\n' || b == ';' {
		return true
	}
	if !strictDSN && (b == '(' || b == ')' || b == '[' || b == ']' || b == '{' || b == '}' || b == ',' || b == '"' || b == '\'' || b == '?' || b == '&') {
		return true
	}
	return false
}

func isLibpqSecretKey(lowerKey string) bool {
	switch lowerKey {
	case "password", "passwd", "pwd", "sslpassword":
		return true
	default:
		return false
	}
}

// scanFreeTextQuotedEnd 在单行范围内扫描带引号字面量，返回结束偏移与是否正常闭合。
func scanFreeTextQuotedEnd(s string, quoteStart int, quote byte, allowBackslashEscape bool) (int, bool) {
	n := len(s)
	i := quoteStart + 1
	for i < n {
		ch := s[i]
		if ch == '\r' || ch == '\n' {
			return i, false
		}
		if allowBackslashEscape && ch == '\\' && i+1 < n && s[i+1] != '\r' && s[i+1] != '\n' {
			i += 2
			continue
		}
		if ch == quote {
			return i + 1, true
		}
		i++
	}
	return i, false
}

// scanLibpqUnquotedSecretEnd 定位无引号敏感键值的安全结束偏移。
// 遇到反斜杠转义时步进 2 字符；遇到分号仅当后续紧邻合法键值对形态（或到达行尾）时终止，防止分号把密码截断为两半导致后半明文泄露。
func scanLibpqUnquotedSecretEnd(s string, start int, strictDSN bool) int {
	n := len(s)
	i := start
	if !strictDSN && strings.HasPrefix(s[start:], redactedPlaceholder) {
		after := start + len(redactedPlaceholder)
		if after >= n || s[after] != ';' || isFollowedByKVOrLineEnd(s, after+1) || isURLQueryStopAt(s, after+1) {
			return after
		}
		// 前置正则在分号处提前截断产生 “[已脱敏];残余尾部” 时，继续吸收后续口令尾部。
		i = after + 1
	}
	for i < n {
		ch := s[i]
		if ch == '\\' && i+1 < n {
			i += 2
			continue
		}
		if ch == '\r' || ch == '\n' {
			break
		}
		if !strictDSN && (ch == '&' || ch == '"' || ch == '\'' || ch == ')' || ch == ']' || ch == '}') {
			break
		}
		if ch == ' ' || ch == '\t' {
			if !strictDSN {
				break
			}
			// DSN 严格模式：仅当空白后紧邻合法键值对形态或已到行尾/串尾时终止，避免含未转义空格的密码后半段泄露。
			if isFollowedByKVOrLineEnd(s, i+1) {
				break
			}
			i++
			continue
		}
		if ch == ';' {
			if isFollowedByKVOrLineEnd(s, i+1) || (!strictDSN && i+1 < n && (s[i+1] == ' ' || s[i+1] == '\t')) {
				break
			}
			i++
			continue
		}
		i++
	}
	return i
}

// isFollowedByKVOrLineEnd 检查位置 pos 跳过水平空白后是否紧邻行尾/串尾，或紧邻合法 libpq 键值对形态（ident=）。
func isFollowedByKVOrLineEnd(s string, pos int) bool {
	n := len(s)
	for pos < n && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	if pos >= n || s[pos] == '\r' || s[pos] == '\n' {
		return true
	}
	if !isKVKeyStart(s[pos]) {
		return false
	}
	pos++
	for pos < n && isKVKeyChar(s[pos]) {
		pos++
	}
	for pos < n && (s[pos] == ' ' || s[pos] == '\t') {
		pos++
	}
	return pos < n && s[pos] == '='
}

func isKVKeyStart(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || b == '_'
}

func isKVKeyChar(b byte) bool {
	return isKVKeyStart(b) || (b >= '0' && b <= '9') || b == '-' || b == '.'
}

func hasOddTrailingBackslashes(s string, contentStart, closeQuotePos int) bool {
	count := 0
	for k := closeQuotePos - 1; k >= contentStart && s[k] == '\\'; k-- {
		count++
	}
	return count%2 == 1
}

// isShellSingleQuoteTailBoundary 检查单引号闭合后跳过水平空白是否紧邻行尾、shell 命令分隔符或新键值对起始。
func isShellSingleQuoteTailBoundary(s string, pos int) bool {
	n := len(s)
	j := pos
	for j < n && (s[j] == ' ' || s[j] == '\t') {
		j++
	}
	if j >= n || s[j] == '\r' || s[j] == '\n' {
		return true
	}
	switch s[j] {
	case ';', '|', '&', ')', '}', ']', ',':
		return true
	}
	return isFollowedByKVOrLineEnd(s, j)
}

func isShellEnvValueBoundary(s string, pos int) bool {
	if pos >= len(s) {
		return true
	}
	switch s[pos] {
	case ' ', '\t', '\r', '\n', ';', '|', '&', ')', ',', '<', '>':
		return true
	}
	return false
}

// matchShellEnvVarPlaceholderAt 检查 s[start:] 是否以独立的标准大写 Shell 环境变量占位（$VAR 或 ${VAR}）开头，
// 且紧随合法词边界（避免 ${VAR}_extra_secret 拼接尾被误豁免）。
func matchShellEnvVarPlaceholderAt(s string, start int) (int, bool) {
	if start >= len(s) || s[start] != '$' {
		return start, false
	}
	n := len(s)
	if start+1 < n && s[start+1] == '{' {
		closeRel := strings.IndexByte(s[start+2:], '}')
		if closeRel < 0 {
			return start, false
		}
		end := start + 2 + closeRel + 1
		if shellEnvVarPlaceholderRe.MatchString(s[start:end]) && isShellEnvValueBoundary(s, end) {
			return end, true
		}
		return start, false
	}
	end := start + 1
	for end < n && ((s[end] >= 'A' && s[end] <= 'Z') || (s[end] >= '0' && s[end] <= '9') || s[end] == '_') {
		end++
	}
	if end > start+1 && shellEnvVarPlaceholderRe.MatchString(s[start:end]) && isShellEnvValueBoundary(s, end) {
		return end, true
	}
	return start, false
}

// isBackupExemptQuotedValue 判断备份脚本场景下的带引号敏感赋值是否应豁免：
// 1. 闭合空双引号 "" 或空单引号 ” 且后接合法词边界；
// 2. 闭合双引号标准环境变量引用 "$VAR" / "${VAR}" 且后接合法词边界（单引号不展开故绝不豁免）。
func isBackupExemptQuotedValue(s string, valStart, valEnd int, quote byte) bool {
	if valEnd < valStart+2 || s[valEnd-1] != quote || !isShellEnvValueBoundary(s, valEnd) {
		return false
	}
	inner := s[valStart+1 : valEnd-1]
	if inner == "" {
		return true
	}
	return quote == '"' && shellEnvVarPlaceholderRe.MatchString(inner)
}

// scanBackupStandaloneUnquotedEnd 在备份脚本模式下扫描非豁免的无引号敏感值，
// 成对吸收花括号（如 ${VAR}_tail 或 HEAD{MID}TAIL）并连续吸收相邻 Shell 引号拼接片段，防截断漏尾。
func scanBackupStandaloneUnquotedEnd(s string, start int) int {
	n := len(s)
	i := start
	braceDepth := 0
	for i < n {
		if strings.HasPrefix(s[i:], redactedPlaceholder) {
			i += len(redactedPlaceholder)
			continue
		}
		ch := s[i]
		if ch == '\\' && i+1 < n && s[i+1] != '\r' && s[i+1] != '\n' {
			i += 2
			continue
		}
		if ch == '\'' || ch == '"' {
			qEnd, _ := scanFreeTextQuotedEnd(s, i, ch, ch == '"')
			i = qEnd
			continue
		}
		if ch == '{' {
			braceDepth++
			i++
			continue
		}
		if ch == '}' {
			if braceDepth > 0 {
				braceDepth--
				i++
				continue
			}
			break
		}
		if ch == ';' {
			if isFollowedByKVOrLineEnd(s, i+1) || isURLQueryStopAt(s, i+1) {
				break
			}
			i++
			continue
		}
		switch ch {
		case ' ', '\t', '\r', '\n', '&', '|', '`', '(', ')', '<', '>', ',', ']':
			return i
		}
		i++
	}
	return i
}
