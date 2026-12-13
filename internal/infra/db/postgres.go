// 包 db 提供 PostgreSQL（pgx/v5/stdlib）高并发驱动适配、双模数据库自动打开与双库方言占位符转换辅助。
package db

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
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
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return "", fmt.Errorf("%w：%s", ErrInvalidPostgresDSN, sanitizePostgresURLParseError(err))
	}
	if parsed.User == nil && strings.Contains(parsed.Path, "@") {
		return "", fmt.Errorf("%w：连接串路径包含异常 @ 符号（若密码含 / 请先执行网址百分号编码）", ErrInvalidPostgresDSN)
	}
	host := strings.TrimSpace(parsed.Hostname())
	if host == "" && strings.TrimSpace(parsed.Query().Get("host")) == "" {
		return "", fmt.Errorf("%w：缺少有效数据库主机名", ErrInvalidPostgresDSN)
	}
	if portStr := parsed.Port(); portStr != "" {
		p, pErr := strconv.Atoi(portStr)
		if pErr != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("%w：端口必须在 1 至 65535 之间", ErrInvalidPostgresDSN)
		}
	}
	return cleaned, nil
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

// MaskDSN 对数据库连接串中的密码执行脱敏保护，杜绝在日志或报错中明文泄露凭据。
func MaskDSN(rawDSN string) string {
	cleaned := strings.TrimSpace(rawDSN)
	if !IsPostgresURL(cleaned) {
		return cleaned
	}
	parsed, err := url.Parse(cleaned)
	if err != nil {
		return "<invalid-postgres-dsn>"
	}
	if parsed.User == nil && strings.Contains(parsed.Path, "@") {
		return "<invalid-postgres-dsn>"
	}
	if parsed.User != nil {
		user := parsed.User.Username()
		if _, hasPwd := parsed.User.Password(); hasPwd {
			return fmt.Sprintf("%s://%s:***@%s%s", parsed.Scheme, user, parsed.Host, parsed.Path)
		}
	}
	return fmt.Sprintf("%s://%s%s", parsed.Scheme, parsed.Host, parsed.Path)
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
		config.RuntimeParams["default_transaction_read_only"] = "on"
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
		SQL:     conn,
		Dialect: DialectPostgres,
		DSN:     masked,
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

// Rebind 按当前数据库连接方言自动转换位置参数占位符（SQLite 保留 ?，PostgreSQL 转为 $1/$2/...）。
func (s *Store) Rebind(query string) string {
	if s == nil {
		return query
	}
	return RebindQuery(s.Dialect, query)
}

// RebindQuery 将标准问号（?）占位符按目标方言安全转换为 $1, $2, ...，
// 严格跳过单引号字符串字面量、双引号标识符与 SQL 单行/块注释内的问号字符。
func RebindQuery(dialect Dialect, query string) string {
	if dialect != DialectPostgres || !strings.ContainsRune(query, '?') {
		return query
	}
	var out strings.Builder
	out.Grow(len(query) + 16)

	argIdx := 1
	inSingleQuote := false
	inDoubleQuote := false
	inLineComment := false
	inBlockComment := false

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
		if inBlockComment {
			out.WriteByte(ch)
			if ch == '*' && next == '/' {
				out.WriteByte(next)
				i++
				inBlockComment = false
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
			inBlockComment = true
			out.WriteByte(ch)
			out.WriteByte(next)
			i++
		case ch == '\'':
			inSingleQuote = true
			out.WriteByte(ch)
		case ch == '"':
			inDoubleQuote = true
			out.WriteByte(ch)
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
	for _, token := range []struct {
		pattern string
		hint    string
	}{
		{"INSERT OR REPLACE", "PostgreSQL 不支持 INSERT OR REPLACE，请改用 INSERT ... ON CONFLICT DO UPDATE"},
		{"INSERT OR IGNORE", "PostgreSQL 不支持 INSERT OR IGNORE，请改用 INSERT ... ON CONFLICT DO NOTHING"},
		{"PRAGMA ", "PostgreSQL 不支持 SQLite 专有 PRAGMA 指令"},
	} {
		if strings.Contains(upper, token.pattern) {
			return fmt.Errorf("%w：%s", ErrDialectIncompatible, token.hint)
		}
	}
	if hasSQLWord(upper, "ROWID") {
		return fmt.Errorf("%w：PostgreSQL 表不包含 SQLite 隐式 rowid 列，请改用显式主键列（如 id）", ErrDialectIncompatible)
	}
	if hasUnaliasedFromSubquery(upper) {
		return fmt.Errorf("%w：PostgreSQL 要求 FROM (...) 派生子查询必须声明别名（如 AS sub）", ErrDialectIncompatible)
	}
	return nil
}

// stripSQLLiteralsAndComments 剥离 SQL 单/双引号字面量与单行/块注释，保留词法空白与括号结构供静态方言核查使用。
func stripSQLLiteralsAndComments(query string) string {
	var out strings.Builder
	out.Grow(len(query))
	inSingle := false
	inDouble := false
	inLine := false
	inBlock := false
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
		if inBlock {
			if ch == '*' && next == '/' {
				inBlock = false
				out.WriteByte(' ')
				i++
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
			inBlock = true
			out.WriteByte(' ')
			i++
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
