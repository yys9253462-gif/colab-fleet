// 包 db 提供 PostgreSQL（pgx/v5/stdlib）高并发驱动适配、双模数据库自动打开与双库方言占位符转换辅助。
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"reflect"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	// PostgresDriverName 是 pgx/v5 注册到 database/sql 标准接口的驱动名。
	PostgresDriverName = "pgx"

	defaultPGMaxOpenConns    = 25
	defaultPGMaxIdleConns    = 10
	defaultPGConnMaxLifetime = 30 * time.Minute
	defaultPGConnMaxIdleTime = 5 * time.Minute
)

var (
	// ErrInvalidPostgresDSN 表示 PostgreSQL 连接串格式不合法或缺少主机信息。
	ErrInvalidPostgresDSN = errors.New("PostgreSQL 连接串格式无效，仅支持标准 postgres:// 或 postgresql:// 地址")
	// ErrDialectIncompatible 表示查询包含目标关系数据库方言不支持的专有语法。
	ErrDialectIncompatible = errors.New("SQL 语句包含当前数据库方言不支持的专有语法")
)

// PostgresPoolOptions 定义 PostgreSQL 连接池可调参数（零值时采用生产推荐默认值）。
type PostgresPoolOptions struct {
	MaxOpenConns    int
	MaxIdleConns    int
	ConnMaxLifetime time.Duration
	ConnMaxIdleTime time.Duration
	SkipMigrate     bool
	ReadOnly        bool
}

// IsPostgresURL 判断数据库连接串是否指向外部 PostgreSQL 实例。
func IsPostgresURL(databaseURL string) bool {
	lower := strings.ToLower(strings.TrimSpace(databaseURL))
	return strings.HasPrefix(lower, "postgres://") || strings.HasPrefix(lower, "postgresql://")
}

// ValidatePostgresDSN 校验 PostgreSQL 连接串协议、控制字符、主机与端口合法性。
func ValidatePostgresDSN(rawDSN string) (string, error) {
	cleaned := strings.TrimSpace(rawDSN)
	if cleaned == "" {
		return "", fmt.Errorf("%w：连接串不能为空", ErrInvalidPostgresDSN)
	}
	if strings.ContainsAny(cleaned, "\r\n\x00") {
		return "", fmt.Errorf("%w：连接串包含非法换行或空字节", ErrInvalidPostgresDSN)
	}
	if !IsPostgresURL(cleaned) {
		return "", ErrInvalidPostgresDSN
	}
	if _, err := parsePostgresAddress(cleaned); err != nil {
		return "", err
	}
	// pgx/v5 严格要求小写协议头，校验通过后将 :// 之前协议头归一化为小写再透传驱动。
	scheme, tail, _ := strings.Cut(cleaned, "://")
	return strings.ToLower(scheme) + "://" + tail, nil
}

// 标准库只解析单主机。用户信息和查询参数只解析一次，校验与脱敏共用同一份主机列表。
func parsePostgresAddress(cleaned string) (*url.URL, error) {
	scheme, tail, _ := strings.Cut(cleaned, "://")
	end := strings.IndexAny(tail, "/?#")
	if end < 0 {
		end = len(tail)
	}
	authority := tail[:end]
	userEnd := strings.LastIndexByte(authority, '@') + 1
	addresses := strings.Split(authority[userEnd:], ",")
	var first *url.URL
	for i, host := range addresses {
		if strings.HasPrefix(host, ":") || strings.HasSuffix(host, ":") || (host == "" && len(addresses) > 1) {
			return nil, ErrInvalidPostgresDSN
		}
		candidate := scheme + "://" + host
		if i == 0 {
			candidate = scheme + "://" + authority[:userEnd] + host + tail[end:]
		}
		parsed, err := url.Parse(candidate)
		if err != nil {
			return nil, fmt.Errorf("%w：%s", ErrInvalidPostgresDSN, sanitizePostgresURLParseError(err))
		}
		if i == 0 {
			if hasSuspiciousPostgresURLFragmentOrAt(cleaned, parsed) {
				return nil, fmt.Errorf("%w：连接串包含未转义 # 或异常 @ 符号，请先执行网址百分号编码", ErrInvalidPostgresDSN)
			}
			first = parsed
		}
		if strings.TrimSpace(parsed.Hostname()) == "" && (host != "" || strings.TrimSpace(parsed.Query().Get("host")) == "") {
			return nil, fmt.Errorf("%w：缺少有效数据库主机名", ErrInvalidPostgresDSN)
		}
		if port := parsed.Port(); port != "" {
			n, err := strconv.Atoi(port)
			if err != nil || n < 1 || n > 65535 {
				return nil, fmt.Errorf("%w：端口必须在 1 至 65535 之间", ErrInvalidPostgresDSN)
			}
		}
	}
	first.Host = authority[userEnd:]
	return first, nil
}

// sanitizePostgresURLParseError 将底层连接串解析错误映射为脱敏中文提示，严禁透出原始 *url.Error 或明文密码片段。
func sanitizePostgresURLParseError(err error) string {
	var escErr url.EscapeError
	if errors.As(err, &escErr) {
		return "连接串包含未正确百分号转义的特殊字符（若密码含 %、/、@、#、? 等字符，请先执行网址百分号编码）"
	}
	var hostErr url.InvalidHostError
	if errors.As(err, &hostErr) {
		return "连接串主机名包含非法字符（若密码含特殊字符，请先执行网址百分号编码）"
	}
	inner := err
	var urlErr *url.Error
	if errors.As(err, &urlErr) && urlErr.Err != nil {
		inner = urlErr.Err
	}
	msg := strings.ToLower(inner.Error())
	switch {
	case strings.Contains(msg, "invalid port"):
		return "连接串端口格式无效（若密码含 / 或 : 等字符，请先执行网址百分号编码）"
	case strings.Contains(msg, "invalid userinfo"):
		return "连接串账号密码段格式无效（请对密码中的特殊字符执行网址百分号编码）"
	case strings.Contains(msg, "control character"):
		return "连接串包含非法控制字符"
	case strings.Contains(msg, "missing protocol scheme"):
		return "连接串缺少协议头"
	default:
		return "连接串格式解析失败（请检查地址结构并对密码中的特殊字符执行网址百分号编码）"
	}
}

func hasSuspiciousPostgresURLFragmentOrAt(cleaned string, parsed *url.URL) bool {
	if parsed == nil || strings.Contains(cleaned, "#") || parsed.Fragment != "" || parsed.RawFragment != "" {
		return true
	}
	return strings.Contains(parsed.Path, "@") ||
		strings.Contains(parsed.RawPath, "@") ||
		strings.Contains(parsed.RawQuery, "@") ||
		strings.Contains(parsed.Fragment, "@") ||
		strings.Contains(parsed.RawFragment, "@")
}

// MaskDSN 对数据库连接串中的密码执行脱敏保护，杜绝在日志或报错中明文泄露凭据。
// 同时覆盖标准 postgres:// URI、含未转义 #/?/@ 的畸形 URI、非标准协议头 URI 以及 libpq 键值对串（password=...）。
func MaskDSN(rawDSN string) string {
	cleaned := strings.TrimSpace(rawDSN)
	if cleaned == "" {
		return ""
	}
	if !IsPostgresURL(cleaned) {
		return maskNonPostgresDSN(cleaned)
	}
	parsed, err := parsePostgresAddress(cleaned)
	if err != nil {
		return "<invalid-postgres-dsn>"
	}
	if parsed.User != nil {
		user := parsed.User.Username()
		if _, hasPwd := parsed.User.Password(); hasPwd {
			return fmt.Sprintf("%s://%s:***@%s%s", parsed.Scheme, user, parsed.Host, parsed.Path)
		}
		return fmt.Sprintf("%s://%s@%s%s", parsed.Scheme, user, parsed.Host, parsed.Path)
	}
	return fmt.Sprintf("%s://%s%s", parsed.Scheme, parsed.Host, parsed.Path)
}

func maskNonPostgresDSN(cleaned string) string {
	if strings.Contains(cleaned, "://") {
		if strings.Contains(cleaned, "#") {
			return "<invalid-postgres-dsn>"
		}
		u, err := url.Parse(cleaned)
		if err != nil {
			return "<invalid-postgres-dsn>"
		}
		if hasSuspiciousPostgresURLFragmentOrAt(cleaned, u) {
			return "<invalid-postgres-dsn>"
		}
		if u.User != nil {
			user := u.User.Username()
			if _, hasPwd := u.User.Password(); hasPwd {
				return fmt.Sprintf("%s://%s:***@%s%s", u.Scheme, user, u.Host, u.Path)
			}
			return fmt.Sprintf("%s://%s@%s%s", u.Scheme, user, u.Host, u.Path)
		}
		return fmt.Sprintf("%s://%s%s", u.Scheme, u.Host, u.Path)
	}

	masked, hadSecretKV := maskLibpqPasswordKV(cleaned)
	if hadSecretKV {
		return masked
	}
	if atIdx := strings.IndexByte(cleaned, '@'); atIdx >= 0 && strings.Contains(cleaned[:atIdx], ":") {
		return "<invalid-postgres-dsn>"
	}
	return cleaned
}

// maskLibpqPasswordKV 对 libpq 风格键值对连接串中的 password/passwd/pwd/sslpassword 键值
// （支持单双引号转义、无引号反斜杠转义及分号防截断）执行原地脱敏。
func maskLibpqPasswordKV(s string) (string, bool) {
	return core.MaskLibpqSecretKV(s, "***", true)
}

// applyPostgresReadOnlyGuard 为只读连接注入不可被覆盖的会话只读保护，
// 并在检测到 target_session_attrs=read-write 校验器时降级为 primary 选路，避免默认只读事务被误判为只读从库。
func applyPostgresReadOnlyGuard(config *pgx.ConnConfig) {
	if config == nil {
		return
	}
	if config.RuntimeParams == nil {
		config.RuntimeParams = make(map[string]string)
	}
	// 清理大小写/连字符变体后统一强制开启 default_transaction_read_only，防止查询串参数覆盖。
	for k, v := range config.RuntimeParams {
		normKey := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(k)), "-", "_")
		switch normKey {
		case "default_transaction_read_only", "transaction_read_only":
			delete(config.RuntimeParams, k)
		case "options":
			cleanedOpts := stripReadOnlyOverrideFromPGOptions(v)
			if cleanedOpts == "" {
				delete(config.RuntimeParams, k)
			} else {
				config.RuntimeParams[k] = cleanedOpts
			}
		}
	}
	config.RuntimeParams["default_transaction_read_only"] = "on"

	// 高可用连接串携带 target_session_attrs=read-write 时，pgx 握手后执行 show transaction_read_only，
	// 与 default_transaction_read_only=on 冲突导致连主库必败；降级为 primary（pg_is_in_recovery()）选路。
	if config.ValidateConnect != nil &&
		reflect.ValueOf(config.ValidateConnect).Pointer() == reflect.ValueOf(pgconn.ValidateConnectTargetSessionAttrsReadWrite).Pointer() {
		config.ValidateConnect = pgconn.ValidateConnectTargetSessionAttrsPrimary
	}
}

// splitPGOptions 按 PostgreSQL 启动参数 pg_split_opts 规则拆分 options 片段，保留原始片段文本同时解码转义内容用于识别。
type pgOptionToken struct {
	raw     string
	decoded string
}

func splitPGOptions(raw string) []pgOptionToken {
	var tokens []pgOptionToken
	n := len(raw)
	i := 0
	for i < n {
		for i < n && (raw[i] == ' ' || raw[i] == '\t' || raw[i] == '\n' || raw[i] == '\r') {
			i++
		}
		if i >= n {
			break
		}
		start := i
		var dec strings.Builder
		for i < n && raw[i] != ' ' && raw[i] != '\t' && raw[i] != '\n' && raw[i] != '\r' {
			if raw[i] == '\\' && i+1 < n {
				i++
				dec.WriteByte(raw[i])
				i++
				continue
			}
			dec.WriteByte(raw[i])
			i++
		}
		tokens = append(tokens, pgOptionToken{
			raw:     raw[start:i],
			decoded: dec.String(),
		})
	}
	return tokens
}

func isReadOnlyGUCName(name string) bool {
	norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(name)), "-", "_")
	return norm == "default_transaction_read_only" || norm == "transaction_read_only"
}

// stripReadOnlyOverrideFromPGOptions 剥离 options 中任何试图修改 default_transaction_read_only 或 transaction_read_only 的 -c/-- 选项，
// 其余合法运行时参数（如 search_path、statement_timeout）原样保留。
func stripReadOnlyOverrideFromPGOptions(raw string) string {
	tokens := splitPGOptions(raw)
	if len(tokens) == 0 {
		return ""
	}
	kept := make([]string, 0, len(tokens))
	for i := 0; i < len(tokens); i++ {
		dec := tokens[i].decoded
		if dec == "-c" && i+1 < len(tokens) {
			nextDec := tokens[i+1].decoded
			if guc, _, hasEq := strings.Cut(nextDec, "="); hasEq && isReadOnlyGUCName(guc) {
				i++ // 跳过配对的 <guc>=<val>
				continue
			}
			kept = append(kept, tokens[i].raw, tokens[i+1].raw)
			i++
			continue
		}
		if strings.HasPrefix(dec, "-c") && len(dec) > 2 {
			if guc, _, hasEq := strings.Cut(dec[2:], "="); hasEq && isReadOnlyGUCName(guc) {
				continue
			}
		}
		if strings.HasPrefix(dec, "--") && len(dec) > 2 {
			body := dec[2:]
			if guc, _, hasEq := strings.Cut(body, "="); hasEq {
				if isReadOnlyGUCName(guc) {
					continue
				}
			} else if isReadOnlyGUCName(body) {
				if i+1 < len(tokens) {
					i++
				}
				continue
			}
		}
		kept = append(kept, tokens[i].raw)
	}
	return strings.Join(kept, " ")
}

// OpenPostgres 使用 pgx/v5/stdlib 驱动连接外部 PostgreSQL，完成连接池调优、探针验活与顺序版本迁移。
func OpenPostgres(ctx context.Context, dsn string) (*Store, error) {
	return OpenPostgresWithOptions(ctx, dsn, PostgresPoolOptions{})
}

// OpenPostgresWithOptions 支持自定义连接池参数与迁移开关打开 PostgreSQL 实例。
func OpenPostgresWithOptions(ctx context.Context, dsn string, opts PostgresPoolOptions) (*Store, error) {
	cleanDSN, err := ValidatePostgresDSN(dsn)
	if err != nil {
		return nil, err
	}
	masked := MaskDSN(cleanDSN)

	config, err := pgx.ParseConfig(cleanDSN)
	if err != nil {
		return nil, fmt.Errorf("初始化 PostgreSQL 驱动连接失败（%s）", masked)
	}
	if opts.ReadOnly {
		applyPostgresReadOnlyGuard(config)
	}
	conn := sql.OpenDB(rebindingConnector{stdlib.GetConnector(*config)})

	maxOpen := opts.MaxOpenConns
	if maxOpen <= 0 {
		maxOpen = defaultPGMaxOpenConns
	}
	maxIdle := opts.MaxIdleConns
	if maxIdle <= 0 {
		maxIdle = defaultPGMaxIdleConns
	}
	if maxIdle > maxOpen {
		maxIdle = maxOpen
	}
	maxLife := opts.ConnMaxLifetime
	if maxLife <= 0 {
		maxLife = defaultPGConnMaxLifetime
	}
	maxIdleTime := opts.ConnMaxIdleTime
	if maxIdleTime <= 0 {
		maxIdleTime = defaultPGConnMaxIdleTime
	}

	conn.SetMaxOpenConns(maxOpen)
	conn.SetMaxIdleConns(maxIdle)
	conn.SetConnMaxLifetime(maxLife)
	conn.SetConnMaxIdleTime(maxIdleTime)

	if err := conn.PingContext(ctx); err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("PostgreSQL 连通探针失败（%s）：%w", masked, err)
	}

	store := &Store{
		SQL:              conn,
		Dialect:          DialectPostgres,
		DSN:              masked,
		driverAutoRebind: true,
	}
	if !opts.SkipMigrate {
		if err := store.Migrate(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
	}
	return store, nil
}

// OpenAuto 按连接串自动选择 PostgreSQL（多副本水平扩展模式）或 SQLite WAL（单机零依赖模式）。
func OpenAuto(ctx context.Context, dbPath, databaseURL string) (*Store, error) {
	return Open(ctx, dbPath, databaseURL)
}

// Rebind 按当前数据库连接方言转换位置参数占位符（SQLite 保留 ?，PostgreSQL 转为 $1/$2/...）。
//
// Deprecated: 所有经由 Open / OpenPostgres / OpenPostgresWithOptions / OpenExisting 打开的 PostgreSQL 连接，
// 已在驱动边界（rebindingConn）自动执行一次占位符改写（? -> $1、?? -> ?）。
// 调用方必须直接向 store.SQL / store.Reader() 传递原始 ? / ?? 语句，严禁手工预调用 Rebind 或 RebindQuery；
// 对已启用驱动层自动改写的 Store，本方法直接原样透传以杜绝二次改写破坏 ?? 字面量问号。
func (s *Store) Rebind(query string) string {
	if s == nil || s.driverAutoRebind {
		return query
	}
	return RebindQuery(s.Dialect, query)
}

// rebindDriverQuery 供 PostgreSQL 驱动边界（rebindingConn）统一调用：
// 若语句在词法顶层已包含 PostgreSQL 原生位置参数（$1/$2/...），说明调用方已手工改写或直接传入原生 PG 语句，
// 此时原样透传避免将字面量问号（如 JSONB 键存在运算符 ?）破坏性地二次替换为 $1。
func rebindDriverQuery(query string) string {
	if !strings.ContainsRune(query, '?') {
		return query
	}
	if hasBarePostgresParam(query) {
		return query
	}
	return RebindQuery(DialectPostgres, query)
}

// hasBarePostgresParam 检查 SQL 词法顶层（严格跳过字符串、转义串、美元引用、双引号标识符与单行/嵌套块注释）
// 是否已存在 PostgreSQL 位置参数占位符（如 $1、$2）。
func hasBarePostgresParam(query string) bool {
	if !strings.ContainsRune(query, '$') {
		return false
	}
	inSingleQuote := false
	inEscapeQuote := false
	inDoubleQuote := false
	inLineComment := false
	blockCommentDepth := 0
	dollarTag := ""

	for i := 0; i < len(query); i++ {
		ch := query[i]
		next := byte(0)
		if i+1 < len(query) {
			next = query[i+1]
		}
		if inLineComment {
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if blockCommentDepth > 0 {
			if ch == '/' && next == '*' {
				blockCommentDepth++
				i++
				continue
			}
			if ch == '*' && next == '/' {
				blockCommentDepth--
				i++
				continue
			}
			continue
		}
		if dollarTag != "" {
			if strings.HasPrefix(query[i:], dollarTag) {
				i += len(dollarTag) - 1
				dollarTag = ""
			}
			continue
		}
		if inEscapeQuote {
			if ch == '\\' && i+1 < len(query) {
				i++
				continue
			}
			if ch == '\'' {
				if next == '\'' {
					i++
				} else {
					inEscapeQuote = false
				}
			}
			continue
		}
		if inSingleQuote {
			if ch == '\'' {
				if next == '\'' {
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if inDoubleQuote {
			if ch == '"' {
				if next == '"' {
					i++
				} else {
					inDoubleQuote = false
				}
			}
			continue
		}
		switch {
		case ch == '-' && next == '-':
			inLineComment = true
			i++
		case ch == '/' && next == '*':
			blockCommentDepth = 1
			i++
		case (ch == 'E' || ch == 'e') && next == '\'' && (i == 0 || !isSQLIdentChar(query[i-1])):
			inEscapeQuote = true
			i++
		case ch == '$':
			if tag, ok := matchDollarQuoteTag(query, i); ok {
				dollarTag = tag
				i += len(tag) - 1
				continue
			}
			leftOK := i == 0 || !isSQLIdentChar(query[i-1])
			if leftOK && next >= '1' && next <= '9' {
				j := i + 2
				for j < len(query) && query[j] >= '0' && query[j] <= '9' {
					j++
				}
				if j == len(query) || (!isSQLIdentChar(query[j]) && query[j] != '$') {
					return true
				}
			}
		case ch == '\'':
			inSingleQuote = true
		case ch == '"':
			inDoubleQuote = true
		}
	}
	return false
}

// RebindQuery 将标准问号（?）占位符按目标方言安全转换为 $1, $2, ...，
// 严格跳过单引号字符串、PostgreSQL 扩展转义串（E'...'）、美元引用（$$...$$ / $tag$...$tag$）、
// 双引号标识符以及 SQL 单行与嵌套块注释内的问号字符，并支持将 ?? 转义为字面量问号 ?。
// 注意：所有经 Store.SQL 执行的 PostgreSQL 查询均已由驱动层自动改写，禁止在传入 Store.SQL 前重复手工调用本函数。
func RebindQuery(dialect Dialect, query string) string {
	if dialect != DialectPostgres || !strings.ContainsRune(query, '?') {
		return query
	}
	var out strings.Builder
	out.Grow(len(query) + 16)

	argIdx := 1
	inSingleQuote := false
	inEscapeQuote := false
	inDoubleQuote := false
	inLineComment := false
	blockCommentDepth := 0
	dollarTag := ""

	for i := 0; i < len(query); i++ {
		ch := query[i]
		next := byte(0)
		if i+1 < len(query) {
			next = query[i+1]
		}

		if inLineComment {
			out.WriteByte(ch)
			if ch == '\n' {
				inLineComment = false
			}
			continue
		}
		if blockCommentDepth > 0 {
			if ch == '/' && next == '*' {
				blockCommentDepth++
				out.WriteByte(ch)
				out.WriteByte(next)
				i++
				continue
			}
			if ch == '*' && next == '/' {
				blockCommentDepth--
				out.WriteByte(ch)
				out.WriteByte(next)
				i++
				continue
			}
			out.WriteByte(ch)
			continue
		}
		if dollarTag != "" {
			if strings.HasPrefix(query[i:], dollarTag) {
				out.WriteString(dollarTag)
				i += len(dollarTag) - 1
				dollarTag = ""
			} else {
				out.WriteByte(ch)
			}
			continue
		}
		if inEscapeQuote {
			if ch == '\\' && i+1 < len(query) {
				out.WriteByte(ch)
				out.WriteByte(next)
				i++
				continue
			}
			out.WriteByte(ch)
			if ch == '\'' {
				if next == '\'' {
					out.WriteByte(next)
					i++
				} else {
					inEscapeQuote = false
				}
			}
			continue
		}
		if inSingleQuote {
			out.WriteByte(ch)
			if ch == '\'' {
				if next == '\'' {
					out.WriteByte(next)
					i++
				} else {
					inSingleQuote = false
				}
			}
			continue
		}
		if inDoubleQuote {
			out.WriteByte(ch)
			if ch == '"' {
				if next == '"' {
					out.WriteByte(next)
					i++
				} else {
					inDoubleQuote = false
				}
			}
			continue
		}

		switch {
		case ch == '-' && next == '-':
			inLineComment = true
			out.WriteByte(ch)
			out.WriteByte(next)
			i++
		case ch == '/' && next == '*':
			blockCommentDepth = 1
			out.WriteByte(ch)
			out.WriteByte(next)
			i++
		case (ch == 'E' || ch == 'e') && next == '\'' && (i == 0 || !isSQLIdentChar(query[i-1])):
			inEscapeQuote = true
			out.WriteByte(ch)
			out.WriteByte(next)
			i++
		case ch == '$':
			if tag, ok := matchDollarQuoteTag(query, i); ok {
				dollarTag = tag
				out.WriteString(tag)
				i += len(tag) - 1
			} else {
				out.WriteByte(ch)
			}
		case ch == '\'':
			inSingleQuote = true
			out.WriteByte(ch)
		case ch == '"':
			inDoubleQuote = true
			out.WriteByte(ch)
		case ch == '?' && next == '?':
			out.WriteByte('?')
			i++
		case ch == '?':
			out.WriteByte('$')
			out.WriteString(strconv.Itoa(argIdx))
			argIdx++
		default:
			out.WriteByte(ch)
		}
	}
	return out.String()
}

func isDollarTagStart(ch byte) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || ch == '_' || ch >= 0x80
}

func isDollarTagContinue(ch byte) bool {
	return isDollarTagStart(ch) || (ch >= '0' && ch <= '9')
}

func matchDollarQuoteTag(query string, pos int) (string, bool) {
	if pos >= len(query) || query[pos] != '$' {
		return "", false
	}
	if pos+1 < len(query) && query[pos+1] == '$' {
		return "$$", true
	}
	if pos+1 >= len(query) || !isDollarTagStart(query[pos+1]) {
		return "", false
	}
	j := pos + 2
	for j < len(query) && isDollarTagContinue(query[j]) {
		j++
	}
	if j < len(query) && query[j] == '$' {
		return query[pos : j+1], true
	}
	return "", false
}

// ValidateDialectCompatibility 校验 SQL 是否包含目标数据库方言不支持的专有语法，便于双库兼容核查。
func ValidateDialectCompatibility(dialect Dialect, query string) error {
	trimmed := strings.TrimSpace(query)
	if trimmed == "" {
		return fmt.Errorf("%w：SQL 语句不能为空", ErrDialectIncompatible)
	}
	if dialect != DialectPostgres {
		return nil
	}
	sanitized := stripSQLLiteralsAndComments(trimmed)
	upper := strings.ToUpper(sanitized)
	normalized := collapseSQLWhitespace(upper)
	for _, token := range []struct {
		pattern string
		hint    string
	}{
		{"INSERT OR REPLACE", "PostgreSQL 不支持 INSERT OR REPLACE，请改用 INSERT ... ON CONFLICT DO UPDATE"},
		{"INSERT OR IGNORE", "PostgreSQL 不支持 INSERT OR IGNORE，请改用 INSERT ... ON CONFLICT DO NOTHING"},
		{"INSERT OR ABORT", "PostgreSQL 不支持 SQLite 专有 INSERT OR ABORT 语法"},
		{"INSERT OR FAIL", "PostgreSQL 不支持 SQLite 专有 INSERT OR FAIL 语法"},
		{"INSERT OR ROLLBACK", "PostgreSQL 不支持 SQLite 专有 INSERT OR ROLLBACK 语法"},
		{"COLLATE NOCASE", "PostgreSQL 不支持 SQLite 专有 COLLATE NOCASE，请改用 LOWER(...) 表达式"},
	} {
		if strings.Contains(normalized, token.pattern) {
			return fmt.Errorf("%w：%s", ErrDialectIncompatible, token.hint)
		}
	}
	for _, wordRule := range []struct {
		word string
		hint string
	}{
		{"PRAGMA", "PostgreSQL 不支持 SQLite 专有 PRAGMA 指令"},
		{"ROWID", "PostgreSQL 表不包含 SQLite 隐式 rowid 列，请改用显式主键列（如 id）"},
		{"SQLITE_MASTER", "PostgreSQL 不包含 SQLite 专有元数据表 sqlite_master"},
		{"SQLITE_SCHEMA", "PostgreSQL 不包含 SQLite 专有元数据表 sqlite_schema"},
		{"AUTOINCREMENT", "PostgreSQL 不支持 SQLite 专有 AUTOINCREMENT，请改用 GENERATED BY DEFAULT AS IDENTITY 或应用层主键"},
		{"GLOB", "PostgreSQL 不支持 SQLite 专有 GLOB 运算符，请改用标准 LIKE"},
	} {
		if hasSQLWord(normalized, wordRule.word) {
			return fmt.Errorf("%w：%s", ErrDialectIncompatible, wordRule.hint)
		}
	}
	for _, fnRule := range []struct {
		name string
		hint string
	}{
		{"IFNULL", "PostgreSQL 不支持 SQLite 专有 IFNULL 函数，请改用标准 COALESCE"},
		{"STRFTIME", "PostgreSQL 不支持 SQLite 专有 STRFTIME 函数，请改用标准时间函数"},
		{"JULIANDAY", "PostgreSQL 不支持 SQLite 专有 JULIANDAY 函数"},
		{"DATETIME", "PostgreSQL 不支持 SQLite 专有 DATETIME(...) 函数"},
		{"GROUP_CONCAT", "PostgreSQL 不支持 SQLite 专有 GROUP_CONCAT 函数，请改用 STRING_AGG"},
		{"RANDOMBLOB", "PostgreSQL 不支持 SQLite 专有 RANDOMBLOB 函数"},
		{"LAST_INSERT_ROWID", "PostgreSQL 不支持 SQLite 专有 LAST_INSERT_ROWID() 函数，请改用 RETURNING"},
		{"CHANGES", "PostgreSQL 不支持 SQLite 专有 CHANGES() 函数"},
		{"TYPEOF", "PostgreSQL 不支持 SQLite 专有 TYPEOF() 函数"},
		{"JSON_ARRAY", "PostgreSQL 15 及更低版本不支持 SQL:2023 json_array()，请改用标准字符串转义或版本兼容写法"},
	} {
		if hasSQLFunction(normalized, fnRule.name) {
			return fmt.Errorf("%w：%s", ErrDialectIncompatible, fnRule.hint)
		}
	}
	for _, scalarFn := range []struct {
		name string
		hint string
	}{
		{"MAX", "PostgreSQL 不支持 SQLite 专有多参标量 MAX(a, b)，请改用标准 CASE WHEN 或 GREATEST"},
		{"MIN", "PostgreSQL 不支持 SQLite 专有多参标量 MIN(a, b)，请改用标准 CASE WHEN 或 LEAST"},
	} {
		if hasMultiArgSQLFunction(normalized, scalarFn.name) {
			return fmt.Errorf("%w：%s", ErrDialectIncompatible, scalarFn.hint)
		}
	}
	if col, bad := hasBooleanColumnIntegerMix(normalized); bad {
		return fmt.Errorf("%w：PostgreSQL 强类型 BOOLEAN 列 %s 禁止与整型 0/1 混用，请改用 TRUE/FALSE", ErrDialectIncompatible, col)
	}
	if hasUnaliasedFromSubquery(upper) {
		return fmt.Errorf("%w：PostgreSQL 要求 FROM (...) 派生子查询必须声明别名（如 AS sub）", ErrDialectIncompatible)
	}
	return nil
}

const knownBoolColsGroup = `(SYNC_BALANCE_UNAVAILABLE|VRAM_USED_OBSERVED|GPU_UTIL_OBSERVED|SAMPLE_AVAILABLE|RAM_OBSERVED)`

var (
	reBoolColCoalesceInt = regexp.MustCompile(`COALESCE\s*\(\s*(?:[A-Z_][A-Z0-9_]*\s*\.\s*)?` + knownBoolColsGroup + `\s*,\s*[01]\b`)
	reBoolColCoalesceCmp = regexp.MustCompile(`COALESCE\s*\(\s*(?:[A-Z_][A-Z0-9_]*\s*\.\s*)?` + knownBoolColsGroup + `\s*,[^)]*\)\s*(?:=|!=|<>)\s*[01]\b`)
	reIntCmpBoolCoalesce = regexp.MustCompile(`\b[01]\s*(?:=|!=|<>)\s*COALESCE\s*\(\s*(?:[A-Z_][A-Z0-9_]*\s*\.\s*)?` + knownBoolColsGroup + `\b`)
	reBoolColCmpInt      = regexp.MustCompile(`(?:^|[^A-Z0-9_])(?:[A-Z_][A-Z0-9_]*\s*\.\s*)?` + knownBoolColsGroup + `\s*(?:=|!=|<>)\s*[01]\b`)
	reIntCmpBoolCol      = regexp.MustCompile(`\b[01]\s*(?:=|!=|<>)\s*(?:[A-Z_][A-Z0-9_]*\s*\.\s*)?` + knownBoolColsGroup + `\b`)
)

// hasBooleanColumnIntegerMix 静态检测已知 PostgreSQL BOOLEAN 列是否与整型字面量 0/1 混用，
// 拦截 SQLite 弱类型习惯写法（如 COALESCE(accounts.sync_balance_unavailable, 0) = 0）逃逸至外置 PostgreSQL。
func hasBooleanColumnIntegerMix(normalized string) (string, bool) {
	for _, re := range []*regexp.Regexp{
		reBoolColCoalesceInt,
		reBoolColCoalesceCmp,
		reIntCmpBoolCoalesce,
		reBoolColCmpInt,
		reIntCmpBoolCol,
	} {
		if m := re.FindStringSubmatch(normalized); len(m) >= 2 {
			return strings.ToLower(m[1]), true
		}
	}
	return "", false
}

// stripSQLLiteralsAndComments 剥离 SQL 单/双引号字面量、扩展转义串、美元引用与单行/嵌套块注释，保留词法空白与括号结构供静态方言核查使用。
func stripSQLLiteralsAndComments(query string) string {
	var out strings.Builder
	out.Grow(len(query))
	inSingle := false
	inEscape := false
	inDouble := false
	inLine := false
	blockDepth := 0
	dollarTag := ""
	for i := 0; i < len(query); i++ {
		ch := query[i]
		next := byte(0)
		if i+1 < len(query) {
			next = query[i+1]
		}
		if inLine {
			if ch == '\n' {
				inLine = false
				out.WriteByte('\n')
			}
			continue
		}
		if blockDepth > 0 {
			if ch == '/' && next == '*' {
				blockDepth++
				i++
				continue
			}
			if ch == '*' && next == '/' {
				blockDepth--
				if blockDepth == 0 {
					out.WriteByte(' ')
				}
				i++
			}
			continue
		}
		if dollarTag != "" {
			if strings.HasPrefix(query[i:], dollarTag) {
				i += len(dollarTag) - 1
				dollarTag = ""
				out.WriteByte(' ')
			}
			continue
		}
		if inEscape {
			if ch == '\\' && i+1 < len(query) {
				i++
				continue
			}
			if ch == '\'' {
				if next == '\'' {
					i++
				} else {
					inEscape = false
					out.WriteByte(' ')
				}
			}
			continue
		}
		if inSingle {
			if ch == '\'' {
				if next == '\'' {
					i++
				} else {
					inSingle = false
					out.WriteByte(' ')
				}
			}
			continue
		}
		if inDouble {
			if ch == '"' {
				if next == '"' {
					i++
				} else {
					inDouble = false
					out.WriteString(" QIDENT ")
				}
			}
			continue
		}
		switch {
		case ch == '-' && next == '-':
			inLine = true
			out.WriteByte(' ')
			i++
		case ch == '/' && next == '*':
			blockDepth = 1
			out.WriteByte(' ')
			i++
		case (ch == 'E' || ch == 'e') && next == '\'' && (i == 0 || !isSQLIdentChar(query[i-1])):
			inEscape = true
			out.WriteByte(' ')
			i++
		case ch == '$':
			if tag, ok := matchDollarQuoteTag(query, i); ok {
				dollarTag = tag
				out.WriteByte(' ')
				i += len(tag) - 1
			} else {
				out.WriteByte(ch)
			}
		case ch == '\'':
			inSingle = true
			out.WriteByte(' ')
		case ch == '"':
			inDouble = true
			out.WriteByte(' ')
		default:
			out.WriteByte(ch)
		}
	}
	return out.String()
}

func collapseSQLWhitespace(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == ' ' || ch == '\t' || ch == '\r' || ch == '\n' {
			if !prevSpace {
				b.WriteByte(' ')
				prevSpace = true
			}
			continue
		}
		prevSpace = false
		b.WriteByte(ch)
	}
	return b.String()
}

func hasSQLFunction(upper, fnName string) bool {
	offset := 0
	for {
		idx := strings.Index(upper[offset:], fnName)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(fnName)
		leftOK := start == 0 || !isSQLIdentChar(upper[start-1])
		rightOK := end < len(upper) && !isSQLIdentChar(upper[end])
		if leftOK && rightOK {
			pos := skipSQLSpaces(upper, end)
			if pos < len(upper) && upper[pos] == '(' {
				return true
			}
		}
		offset = start + 1
	}
}

// hasMultiArgSQLFunction 检查是否存在顶层包含逗号（即 2 个及以上参数）的函数调用，
// 用于精准拦截 SQLite 专有标量 MAX(a, b) / MIN(a, b)，同时放行单参聚合 MAX(col) 及其内部嵌套的多参函数。
func hasMultiArgSQLFunction(upper, fnName string) bool {
	offset := 0
	for {
		idx := strings.Index(upper[offset:], fnName)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(fnName)
		leftOK := start == 0 || (!isSQLIdentChar(upper[start-1]) && upper[start-1] != '.')
		rightOK := end < len(upper) && !isSQLIdentChar(upper[end])
		if leftOK && rightOK {
			pos := skipSQLSpaces(upper, end)
			if pos < len(upper) && upper[pos] == '(' {
				depth := 1
				for i := pos + 1; i < len(upper) && depth > 0; i++ {
					switch upper[i] {
					case '(':
						depth++
					case ')':
						depth--
					case ',':
						if depth == 1 {
							return true
						}
					}
				}
			}
		}
		offset = start + 1
	}
}

func isSQLIdentChar(ch byte) bool {
	return (ch >= 'A' && ch <= 'Z') || (ch >= 'a' && ch <= 'z') || (ch >= '0' && ch <= '9') || ch == '_'
}

func hasSQLWord(upper, word string) bool {
	offset := 0
	for {
		idx := strings.Index(upper[offset:], word)
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len(word)
		leftOK := start == 0 || !isSQLIdentChar(upper[start-1])
		rightOK := end == len(upper) || !isSQLIdentChar(upper[end])
		if leftOK && rightOK {
			return true
		}
		offset = start + 1
	}
}

var nonAliasKeywordsAfterSubquery = map[string]struct{}{
	"WHERE":     {},
	"ORDER":     {},
	"GROUP":     {},
	"HAVING":    {},
	"LIMIT":     {},
	"OFFSET":    {},
	"UNION":     {},
	"INTERSECT": {},
	"EXCEPT":    {},
	"JOIN":      {},
	"INNER":     {},
	"LEFT":      {},
	"RIGHT":     {},
	"FULL":      {},
	"CROSS":     {},
	"NATURAL":   {},
	"ON":        {},
	"USING":     {},
	"SET":       {},
	"VALUES":    {},
	"RETURNING": {},
	"FOR":       {},
	"WINDOW":    {},
	"FETCH":     {},
	"INTO":      {},
}

func skipSQLSpaces(s string, pos int) int {
	for pos < len(s) && (s[pos] == ' ' || s[pos] == '\t' || s[pos] == '\r' || s[pos] == '\n') {
		pos++
	}
	return pos
}

func readSQLWord(s string, pos int) (string, int) {
	pos = skipSQLSpaces(s, pos)
	if pos >= len(s) || !isSQLIdentChar(s[pos]) {
		return "", pos
	}
	start := pos
	for pos < len(s) && isSQLIdentChar(s[pos]) {
		pos++
	}
	return s[start:pos], pos
}

// hasUnaliasedFromSubquery 检查是否存在 PostgreSQL 不允许的「FROM (SELECT ...) 缺少别名」派生子查询。
func hasUnaliasedFromSubquery(upper string) bool {
	offset := 0
	for {
		idx := strings.Index(upper[offset:], "FROM")
		if idx < 0 {
			return false
		}
		start := offset + idx
		end := start + len("FROM")
		leftOK := start == 0 || !isSQLIdentChar(upper[start-1])
		rightOK := end == len(upper) || !isSQLIdentChar(upper[end])
		offset = end
		if !leftOK || !rightOK {
			continue
		}
		if isExpressionFromContext(upper, start) {
			continue
		}
		pos := skipSQLSpaces(upper, end)
		if pos >= len(upper) || upper[pos] != '(' {
			continue
		}
		depth := 0
		closeIdx := -1
		for i := pos; i < len(upper); i++ {
			if upper[i] == '(' {
				depth++
			} else if upper[i] == ')' {
				depth--
				if depth == 0 {
					closeIdx = i
					break
				}
			}
		}
		if closeIdx < 0 {
			continue
		}
		after := skipSQLSpaces(upper, closeIdx+1)
		if after >= len(upper) {
			return true
		}
		if upper[after] == ',' || upper[after] == ';' || upper[after] == ')' {
			return true
		}
		word, nextPos := readSQLWord(upper, after)
		if word == "" {
			return true
		}
		if word == "AS" {
			aliasWord, _ := readSQLWord(upper, nextPos)
			if aliasWord == "" {
				return true
			}
			if _, isKw := nonAliasKeywordsAfterSubquery[aliasWord]; isKw {
				return true
			}
			continue
		}
		if _, isKw := nonAliasKeywordsAfterSubquery[word]; isKw {
			return true
		}
	}
}

// isExpressionFromContext 判断 FROM 是否位于 EXTRACT/TRIM/SUBSTRING/OVERLAY 等标准 SQL 函数括号参数内，
// 避免误拦 EXTRACT(EPOCH FROM (NOW() - created_at)) 等合法 PostgreSQL 表达式。
func isExpressionFromContext(upper string, fromStart int) bool {
	depth := 0
	for i := fromStart - 1; i >= 0; i-- {
		switch upper[i] {
		case ')':
			depth++
		case '(':
			if depth > 0 {
				depth--
				continue
			}
			j := i - 1
			for j >= 0 && (upper[j] == ' ' || upper[j] == '\t' || upper[j] == '\r' || upper[j] == '\n') {
				j--
			}
			end := j + 1
			for j >= 0 && isSQLIdentChar(upper[j]) {
				j--
			}
			fnWord := upper[j+1 : end]
			switch fnWord {
			case "EXTRACT", "TRIM", "SUBSTRING", "OVERLAY":
				return true
			default:
				return false
			}
		}
	}
	return false
}
