// 本文件提供 MCP 工具调用错误与审计错误文本的统一脱敏层：
// 1. 识别并屏蔽底层数据库/驱动报错（转安全中文提示，脱敏后记服务端日志）；
// 2. 对受控业务/跨领域回调报错统一掩码令牌、密钥、私钥及带密连接串。
package mcp

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"log"
	"regexp"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// errToolStorageFailure 标记由 MCP 工具直接访问底层数据库产生的存储错误，便于统一转安全中文提示。
var errToolStorageFailure = errors.New("底层数据存储异常")

func wrapToolStorageError(op string, err error) error {
	if err == nil {
		return nil
	}
	if op == "" {
		return fmt.Errorf("%w: %v", errToolStorageFailure, err)
	}
	return fmt.Errorf("%w（%s）: %v", errToolStorageFailure, op, err)
}

var (
	// 匹配数据库、缓存与代理连接串（允许口令内含字面 @ 或 /，贪婪匹配至最后一个 @ 防漏后半段）。
	mcpConnDBURLCredRe = regexp.MustCompile(`(?i)\b(postgres(?:ql)?|mysql|mariadb|mongodb(?:\+srv)?|rediss?|amqps?|socks4a?|socks5h?|mssql|sqlserver|clickhouse|unix)://(?:\[已脱敏\]|[^\s"'<>` + "`" + `)\]}])+@`)
	// 匹配常规网络协议连接串（仅脱敏主机段之前的用户信息段，避免误伤路径中邮箱）。
	mcpConnGenericURLCredRe = regexp.MustCompile(`(?i)\b(https?|wss?|ssh|ftps?)://(?:\[已脱敏\]|[^/\s"'<>` + "`" + `)\]}])+@`)
	// 匹配常见令牌、JWT、网关密钥及云厂商凭据格式。
	mcpSecretTokenRe = regexp.MustCompile(`(?i)(Bearer\s+[^\s,'";]+|Basic\s+[A-Za-z0-9+/=]{6,}|ya29\.[A-Za-z0-9._-]+|1//[A-Za-z0-9._-]+|eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+|sk-nexus-[A-Za-z0-9._-]{4,}|sk-[A-Za-z0-9._-]{8,}|\bhf_[A-Za-z0-9_-]{8,}|\bgh[pous]_[A-Za-z0-9]{8,}|\bgithub_pat_[A-Za-z0-9_]{8,}|\bnxs_[A-Za-z0-9_-]{6,}|\bnxt_[A-Za-z0-9_-]{6,}|\bAKIA[0-9A-Z]{16}\b|\bAIza[0-9A-Za-z_-]{20,}\b|\bLTAI[0-9A-Za-z_-]{8,}\b)`)
	// 匹配 URL 查询串中的敏感令牌与口令参数。
	mcpQuerySecretRe = regexp.MustCompile(`(?i)([?&](?:colab-runtime-proxy-token|access_token|refresh_token|id_token|token|api_key|apikey|key|secret|password|passwd|pwd|client_secret|authorization)=)[^&\s"'<>]+`)
	// 匹配连接串、JSON（含转义引号 \"）或日志键值对中的口令、令牌与鉴权字段。
	mcpKVSecretRe = regexp.MustCompile(`(?i)((?:"|')?\b(?:password|passwd|pwd|client_secret|access_token|refresh_token|id_token|auth_token|api_key|apikey|x-api-key|x-goog-colab-token|secret_key|private_key|access_key|gateway_key|session_token|hf_token|proxy-authorization|set-cookie|cookie)\b(?:"|')?[ \t]*[:=][ \t]*)(?:"(?:\\.|[^"\\\r\n])*"|'(?:\\.|[^'\\\r\n])*'|[^\s,;&"']+)`)
	// 匹配多值 HTTP 敏感头（Set-Cookie / Cookie / Proxy-Authorization / X-API-Key / X-Goog-Colab-Token）至行尾。
	mcpHeaderLineSecretRe = regexp.MustCompile(`(?i)(\b(?:x-api-key|x-goog-colab-token|proxy-authorization|set-cookie|cookie)\b[ \t]*:[ \t]*)([^\r\n"']+)`)
	// 匹配 PEM 私钥块，避免远端 SSH/TLS 异常透出私钥片段。
	mcpPrivateKeyRe = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
)

// redactSensitiveErrorText 对任意错误或审计文本执行空字节剥离、UTF-8 修复及凭据/带密连接串全量脱敏。
func redactSensitiveErrorText(raw string) string {
	clean := strings.ReplaceAll(strings.ToValidUTF8(strings.TrimSpace(raw), ""), "\x00", "")
	if clean == "" {
		return ""
	}
	clean = mcpPrivateKeyRe.ReplaceAllString(clean, "[已脱敏私钥]")
	// 优先经全局 core.RedactSecrets 处理 JSON 转义引号、多值 Cookie/Set-Cookie/Proxy-Authorization、连接串与主流令牌，
	// 再叠加 MCP 专属规则做双重兜底。
	clean = core.RedactSecrets(clean)
	clean = mcpConnDBURLCredRe.ReplaceAllString(clean, "$1://***:***@")
	clean = mcpConnGenericURLCredRe.ReplaceAllString(clean, "$1://***:***@")
	clean = mcpQuerySecretRe.ReplaceAllString(clean, "${1}[已脱敏]")
	clean = mcpHeaderLineSecretRe.ReplaceAllString(clean, "${1}[已脱敏]")
	clean = mcpSecretTokenRe.ReplaceAllString(clean, "[已脱敏]")
	clean = mcpKVSecretRe.ReplaceAllString(clean, "${1}[已脱敏]")
	return strings.TrimSpace(clean)
}

var dbErrorIndicators = []string{
	"sql:",
	"sql logic error",
	"sqlite",
	"sqlite_busy",
	"sqlite_locked",
	"sqlite_corrupt",
	"sqlite_constraint",
	"pq:",
	"pgconn",
	"pgx",
	"sqlstate",
	"database is locked",
	"database table is locked",
	"database is closed",
	"no such table",
	"no such column",
	"no such function",
	"syntax error at or near",
	"duplicate key value violates",
	"unique constraint failed",
	"foreign key constraint",
	"not null constraint failed",
	"check constraint failed",
	"integer overflow",
	"unsupported scan",
	"converting driver.value",
	"cannot start a transaction",
	"deadlock detected",
	"could not serialize access",
	"too many connections",
	"remaining connection slots",
}

func isDatabaseOrDriverError(err error, redactedText string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, errToolStorageFailure) ||
		errors.Is(err, sql.ErrNoRows) ||
		errors.Is(err, sql.ErrConnDone) ||
		errors.Is(err, sql.ErrTxDone) ||
		errors.Is(err, driver.ErrBadConn) {
		return true
	}
	low := strings.ToLower(redactedText)
	if strings.Contains(low, "does not exist") && (strings.Contains(low, `relation "`) || strings.Contains(low, `column "`) || strings.Contains(low, `table "`)) {
		return true
	}
	for _, needle := range dbErrorIndicators {
		if strings.Contains(low, needle) {
			return true
		}
	}
	return false
}

// sanitizeToolError 在工具错误输出给外部智能体及写入审计前执行统一脱敏：
// 底层数据库与驱动异常一律记录脱敏日志并转为安全中文提示；受控业务与回调异常则完成凭据和连接串脱敏后返回。
func sanitizeToolError(toolName string, err error) string {
	if err == nil {
		return ""
	}
	redacted := redactSensitiveErrorText(err.Error())
	if isDatabaseOrDriverError(err, redacted) {
		log.Printf("[mcp] 工具 %s 内部存储异常（已脱敏）: %s", sanitizeAuditMethod(toolName), truncateValidUTF8(redacted, maxMCPAuditErrRunes))
		low := strings.ToLower(redacted)
		switch {
		case strings.Contains(low, "database is locked") ||
			strings.Contains(low, "database table is locked") ||
			strings.Contains(low, "sqlite_busy") ||
			strings.Contains(low, "sqlite_locked") ||
			strings.Contains(low, "deadlock detected") ||
			strings.Contains(low, "could not serialize access"):
			return "系统数据存储正忙，请稍后重试"
		case strings.Contains(low, "unique constraint") || strings.Contains(low, "duplicate key"):
			return "数据记录冲突，请检查参数后重试"
		case errors.Is(err, sql.ErrNoRows):
			return "请求的目标数据记录不存在"
		default:
			return "系统数据存储暂不可用，请稍后重试"
		}
	}
	if redacted == "" {
		return "工具执行失败，请稍后重试"
	}
	return redacted
}
