// 本文件提供跨模块统一的凭据脱敏能力，覆盖主流令牌、鉴权头、查询参数、带密连接串及 libpq 键值凭据。
package core

import (
	"regexp"
	"strings"
)

const redactedPlaceholder = "[已脱敏]"

var (
	// 数据库、缓存与代理专用协议：在无空白令牌内允许密码含未转义斜杠、问号、井号或多余艾特，统一脱敏至最后一个艾特。
	connSchemeCredRe = regexp.MustCompile(`(?i)\b((?:postgres(?:ql)?|pg|mysql|mariadb|mongodb(?:\+srv)?|rediss?|amqps?|socks4a?|socks5h?|unix)://)((?:\[已脱敏\]|[^\s"'<>` + "`" + `)\]}])+)@`)

	// 常规网络协议（HTTP/WebSocket/FTP/SSH）：仅脱敏主机段之前的用户信息段，避免误伤路径中的邮箱。
	genericSchemeCredRe = regexp.MustCompile(`(?i)\b((?:https?|wss?|ftps?|ssh)://)((?:\[已脱敏\]|[^/\s"'<>` + "`" + `)\]}])+)@`)

	// 查询串与表单敏感参数（以 ? 或 & 引导）：覆盖运行时代理令牌、开放授权密钥与授权码、访问与刷新令牌、连接口令等。
	urlQuerySecretRe = regexp.MustCompile(`(?i)([?&](?:colab-runtime-proxy-token|client_secret|code|access_token|refresh_token|id_token|api_key|apikey|sslpassword|password|passwd|pwd|token|key|secret)=)(\[已脱敏\]|[^&\s"'<>` + "`" + `)\]},;，；。）】]+)`)

	// 非查询串位置的独立键值或表单起始参数（如表单体首项 client_secret=... 或独立日志 access_token=...）。
	standaloneKVSecretRe = regexp.MustCompile(`(?i)(^|[\s"'(\[{,;，；])((?:colab-runtime-proxy-token|client_secret|access_token|refresh_token|id_token)=)(\[已脱敏\]|[^&\s"'<>` + "`" + `)\]},;，；。）】]+)`)

	// 独立位置的 code=... 参数（需排除常见 1~3 位数字状态码/退出码，避免误伤错误日志）。
	standaloneCodeSecretRe = regexp.MustCompile(`(?i)(^|[\s"'(\[{,;，；])(code=)(\[已脱敏\]|[^&\s"'<>` + "`" + `)\]},;，；。）】]+)`)
	shortNumericCodeRe     = regexp.MustCompile(`^-?\d{1,3}$`)

	// JSON 字符串形式的敏感字段（如 "client_secret": "..."、"x-api-key": "..."、"sslpassword": "..."）。
	jsonSecretFieldRe = regexp.MustCompile(`(?i)("(?:client_secret|x-api-key|sslpassword|password|passwd|refresh_token|access_token)"[ \t]*:[ \t]*")([^"\r\n]+)(")`)

	// HTTP 鉴权头（Bearer / Basic），仅匹配水平空白，避免跨行误吞下一行日志。
	authHeaderSecretRe = regexp.MustCompile(`(?i)\b(Bearer|Basic)([ \t]+)(\[已脱敏\]|[^\s,'"` + "`" + `<>)\]},;，；。）】]+)`)

	// x-api-key 请求头或键值对（支持带引号与不带引号值）。
	xAPIKeyQuotedRe = regexp.MustCompile(`(?i)(\bx-api-key[ \t]*[:=][ \t]*)(["'])([^"'\r\n]+)(["'])`)
	xAPIKeyPlainRe  = regexp.MustCompile(`(?i)(\bx-api-key[ \t]*[:=][ \t]*)(\[已脱敏\]|[^\s,'"` + "`" + `<>)\]}&;，；。）】]+)`)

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
			`|\b(?:AKIA|ASIA)[A-Z0-9]{12,}\b` +
			`|\beyJ[A-Za-z0-9_\-]{6,}\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{6,}`,
	)

	// 谷歌刷新令牌（1//...）：由于斜杠不构成词边界，使用前导非字母数字下划线锚定。
	googleRefreshTokenRe = regexp.MustCompile(`(^|[^A-Za-z0-9_])1//[A-Za-z0-9_\-\.]{8,}`)
)

// looksLikeAuthCredential 区分鉴权头里的凭据与普通英文（如 "a basic workflow"）：
// 真实 Bearer/Basic 值至少 8 位，且含数字或 base64/令牌常见符号。
func looksLikeAuthCredential(v string) bool {
	if v == redactedPlaceholder {
		return true
	}
	return len(v) >= 8 && strings.ContainsAny(v, "0123456789._~+/=-")
}

// RedactSecrets 对日志、错误信息、远端输出与导出文本中的各类凭据执行统一脱敏。
// 合集覆盖：sk-/sk-nexus-、Bearer/Basic、GOCSPX-、ya29.（含多段点）、1//、gh*_/github_pat_、
// AKIA/ASIA、nxs_/nxt_、hf_、JWT、x-api-key、client_secret=/code=、?colab-runtime-proxy-token=、
// 以及带密数据库/代理连接串（含 libpq 的 password/passwd/pwd/sslpassword 与反斜杠转义/分号防截断）。
func RedactSecrets(s string) string {
	if s == "" {
		return ""
	}
	out := connSchemeCredRe.ReplaceAllString(s, "${1}"+redactedPlaceholder+"@")
	out = genericSchemeCredRe.ReplaceAllString(out, "${1}"+redactedPlaceholder+"@")
	out = urlQuerySecretRe.ReplaceAllString(out, "${1}"+redactedPlaceholder)
	out, _ = MaskLibpqSecretKV(out, redactedPlaceholder, false)
	out = standaloneKVSecretRe.ReplaceAllString(out, "${1}${2}"+redactedPlaceholder)
	out = standaloneCodeSecretRe.ReplaceAllStringFunc(out, func(match string) string {
		sub := standaloneCodeSecretRe.FindStringSubmatch(match)
		if len(sub) != 4 {
			return match
		}
		if shortNumericCodeRe.MatchString(sub[3]) {
			return match
		}
		return sub[1] + sub[2] + redactedPlaceholder
	})
	out = jsonSecretFieldRe.ReplaceAllString(out, "${1}"+redactedPlaceholder+"${3}")
	out = authHeaderSecretRe.ReplaceAllStringFunc(out, func(match string) string {
		sub := authHeaderSecretRe.FindStringSubmatch(match)
		if len(sub) != 4 || !looksLikeAuthCredential(sub[3]) {
			return match
		}
		return sub[1] + sub[2] + redactedPlaceholder
	})
	out = xAPIKeyQuotedRe.ReplaceAllString(out, "${1}${2}"+redactedPlaceholder+"${4}")
	out = xAPIKeyPlainRe.ReplaceAllString(out, "${1}"+redactedPlaceholder)
	out = standaloneTokenRe.ReplaceAllString(out, redactedPlaceholder)
	out = googleRefreshTokenRe.ReplaceAllString(out, "${1}"+redactedPlaceholder)
	return out
}

// MaskLibpqSecretKV 对 libpq 风格键值对（password/passwd/pwd/sslpassword）执行安全脱敏。
// 支持单双引号转义与无引号反斜杠转义（如 \ 空格、\; 分号），并防止未转义分号截断导致后半段密码泄露。
// 参数 strictDSN 为真时（供数据库 DSN 专用脱敏调用），无引号敏感值仅在空白或分号后紧邻合法键值对形态或行尾时终止；
// 参数 strictDSN 为假时（供自由日志文本调用），无引号敏感值遇到未转义空白即终止，遇到分号仅在紧邻合法键值对形态或空白/行尾时终止。
func MaskLibpqSecretKV(s, replacement string, strictDSN bool) (string, bool) {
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
		lowerKey := strings.ToLower(strings.TrimSpace(key))
		isSecret := isLibpqSecretKey(lowerKey)
		valStart := i
		if i < n && (s[i] == '\'' || s[i] == '"') {
			quote := s[i]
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
		} else if isSecret {
			i = scanLibpqUnquotedSecretEnd(s, i, strictDSN)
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
		if isSecret {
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

// scanLibpqUnquotedSecretEnd 定位无引号敏感键值的安全结束偏移。
// 遇到反斜杠转义时步进 2 字符；遇到分号仅当后续紧邻合法键值对形态（或到达行尾）时终止，防止分号把密码截断为两半导致后半明文泄露。
func scanLibpqUnquotedSecretEnd(s string, start int, strictDSN bool) int {
	if !strictDSN && strings.HasPrefix(s[start:], redactedPlaceholder) {
		return start + len(redactedPlaceholder)
	}
	n := len(s)
	i := start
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
