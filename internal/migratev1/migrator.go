// 包 migratev1 提供星穹算力台一代数据目录（nexus.db、Fernet 密文保险箱与隔离账号钥匙串）向二代的只读无损迁移器。
package migratev1

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	_ "modernc.org/sqlite"
)

type sqlQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func quoteSQLIdent(ident string) string {
	return `"` + strings.ReplaceAll(ident, `"`, `""`) + `"`
}

func quoteSQLIdentList(cols []string) string {
	quoted := make([]string, len(cols))
	for i, c := range cols {
		quoted[i] = quoteSQLIdent(c)
	}
	return strings.Join(quoted, ", ")
}

// AllV1Tables 按外键依赖顺序列出一代全部 22 张业务表。
var AllV1Tables = []string{
	"admin_auth",
	"admin_sessions",
	"system_settings",
	"accounts",
	"oauth_pkce_sessions",
	"cu_batches",
	"pool_nodes",
	"racer_tasks",
	"guard_policies",
	"ledger_records",
	"gateway_keys",
	"gateway_config",
	"gateway_requests",
	"workbench_executions",
	"recipes",
	"recipe_deployments",
	"playground_tasks",
	"audit_logs",
	"racer_presets",
	"workbench_snippets",
	"proxy_subscriptions",
	"proxy_nodes",
}

// encryptedColumnsByTable 记录需要从一代 Fernet 解密并转存为二代 AES-256-GCM 的密文字段。
var encryptedColumnsByTable = map[string]map[string]bool{
	"accounts": {
		"proxy_encrypted":       true,
		"credentials_encrypted": true,
	},
	"pool_nodes": {
		"ssh_credential_encrypted": true,
		"proxy_token_encrypted":    true,
	},
	"gateway_keys": {
		"key_encrypted": true,
	},
	"proxy_subscriptions": {
		"url_encrypted": true,
	},
	"proxy_nodes": {
		"config_encrypted": true,
	},
}

// Options 控制一代无损迁移行为。
type Options struct {
	SourceDataDir string
	V1MasterKey   string
	DryRun        bool
}

// TableReport 记录单张业务表的迁移前后行数与密文转换统计。
type TableReport struct {
	Table              string `json:"table"`
	SourcePresent      bool   `json:"source_present"`
	SourceRows         int    `json:"source_rows"`
	PreservedRows      int    `json:"preserved_rows,omitempty"`
	MigratedRows       int    `json:"migrated_rows"`
	SecretsReencrypted int    `json:"secrets_reencrypted"`
	Warning            string `json:"warning,omitempty"`
}

// Report 汇总整次一代无损迁移的核验结论。
type Report struct {
	SourceDir              string        `json:"source_dir"`
	DryRun                 bool          `json:"dry_run"`
	TablesTotal            int           `json:"tables_total"`
	TablesMigrated         int           `json:"tables_migrated"`
	RowsMigrated           int           `json:"rows_migrated"`
	SecretsReencrypted     int           `json:"secrets_reencrypted"`
	KeyringTokensRecovered int           `json:"keyring_tokens_recovered"`
	VaultFilesRecovered    int           `json:"vault_files_recovered"`
	IntegrityOK            bool          `json:"integrity_ok"`
	Warnings               []string      `json:"warnings,omitempty"`
	Tables                 []TableReport `json:"tables"`
}

// Run 以严格只读模式读取一代目录并原子无损导入二代数据库。
func Run(ctx context.Context, dstStore *db.Store, dstVault *core.Vault, opts Options) (*Report, error) {
	srcDir, err := filepath.Abs(strings.TrimSpace(opts.SourceDataDir))
	if err != nil {
		return nil, fmt.Errorf("解析一代数据目录路径失败: %w", err)
	}
	srcDBPath := filepath.Join(srcDir, "nexus.db")
	if statErr := ensureRegularFileWithinRootNoSymlink(srcDir, srcDBPath); statErr != nil {
		return nil, fmt.Errorf("一代数据库文件 %s 不可用: %w", srcDBPath, statErr)
	}

	v1Secret, err := resolveV1MasterKey(srcDir, opts.V1MasterKey)
	if err != nil {
		return nil, err
	}
	var srcVault *core.Vault
	if v1Secret != "" {
		srcVault = core.NewVaultWithSecret(filepath.Join(srcDir, "vault"), v1Secret)
	}

	// 只读方式打开一代库（采用 url.URL 安全编码路径，统一启用 query_only(ON)，
	// 且对干净停服 WAL 库附加 immutable=1，确保兼容只读备份卷与 0555 只读目录且零修改源目录任何字节）。
	srcSlash := filepath.ToSlash(srcDBPath)
	if !strings.HasPrefix(srcSlash, "/") {
		srcSlash = "/" + srcSlash
	}
	srcQuery := url.Values{
		"mode":    {"ro"},
		"_pragma": {"busy_timeout(5000)", "query_only(ON)"},
	}
	if db.CanOpenSQLiteReadOnlyImmutable(srcDBPath) {
		srcQuery.Set("immutable", "1")
	}
	srcURL := url.URL{
		Scheme:   "file",
		Path:     srcSlash,
		RawQuery: srcQuery.Encode(),
	}
	srcDB, err := sql.Open("sqlite", srcURL.String())
	if err != nil {
		return nil, fmt.Errorf("只读打开一代数据库失败: %w", err)
	}
	srcDB.SetMaxOpenConns(1)
	srcDB.SetMaxIdleConns(1)
	defer srcDB.Close()
	if pingErr := srcDB.PingContext(ctx); pingErr != nil {
		return nil, fmt.Errorf("只读探测一代数据库失败（若源库处于 WAL 模式且目录不可写，请先复制源目录或执行检查点后重试）: %w", pingErr)
	}
	// 开启共享只读事务快照，确保整次迁移读取全部 22 张源表时处于同一一致性视图。
	srcTx, err := srcDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, fmt.Errorf("开启一代源库只读快照事务失败: %w", err)
	}
	defer srcTx.Rollback()

	report := &Report{
		SourceDir:   srcDir,
		DryRun:      opts.DryRun,
		TablesTotal: len(AllV1Tables),
		Tables:      make([]TableReport, 0, len(AllV1Tables)),
	}

	// 提前在开启写事务前探测目标库各表列清单及布尔列集合；纯只读干跑（dry-run 且 dstStore == nil）时完全不触碰二代目标库。
	dstColsByTable := make(map[string][]string, len(AllV1Tables))
	dstBoolColsByTable := make(map[string]map[string]bool, len(AllV1Tables))
	var dstDialect db.Dialect
	if dstStore != nil && dstStore.SQL != nil {
		dstDialect = dstStore.Dialect
		for _, table := range AllV1Tables {
			dstCols, boolCols, err := targetTableSchema(ctx, dstStore, table)
			if err != nil {
				return nil, fmt.Errorf("检查二代目标表 %s 失败: %w", table, err)
			}
			dstColsByTable[table] = dstCols
			dstBoolColsByTable[table] = boolCols
		}
	} else if !opts.DryRun {
		return nil, errors.New("正式迁移模式必须提供已初始化的二代数据库连接")
	}

	var tx *sql.Tx
	if !opts.DryRun {
		if dstVault == nil {
			return nil, errors.New("正式迁移模式必须提供二代加密保险箱")
		}
		tx, err = dstStore.SQL.BeginTx(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("开启二代迁移事务失败: %w", err)
		}
		defer tx.Rollback()
	}

	for _, table := range AllV1Tables {
		srcCols, exists, err := inspectTableColumns(ctx, srcTx, table)
		if err != nil {
			return nil, fmt.Errorf("探测一代数据表 %s 结构失败: %w", table, err)
		}
		if !exists {
			report.Tables = append(report.Tables, TableReport{Table: table, SourcePresent: false})
			continue
		}
		var commonCols []string
		if dstStore != nil && dstStore.SQL != nil {
			commonCols = intersectColumns(srcCols, dstColsByTable[table])
			if table == "pool_nodes" && slices.Contains(commonCols, "status") && !slices.Contains(dstColsByTable[table], "stopped_at") {
				return nil, errors.New("目标显卡池缺少 stopped_at，请先完成数据库升级再迁移")
			}
		} else {
			commonCols = srcCols
		}
		if len(commonCols) == 0 {
			var srcRowCnt int
			if cntErr := srcTx.QueryRowContext(ctx, "SELECT COUNT(1) FROM "+quoteSQLIdent(table)).Scan(&srcRowCnt); cntErr != nil {
				return nil, fmt.Errorf("统计一代源表 %s 行数失败: %w", table, cntErr)
			}
			warnMsg := fmt.Sprintf("一代源表 %s 与二代目标表无公共列，已跳过迁移（源表行数 %d）", table, srcRowCnt)
			slog.Warn(warnMsg, "table", table, "source_rows", srcRowCnt, "source_columns", srcCols)
			report.Tables = append(report.Tables, TableReport{
				Table:         table,
				SourcePresent: true,
				SourceRows:    srcRowCnt,
				Warning:       warnMsg,
			})
			report.Warnings = append(report.Warnings, warnMsg)
			continue
		}

		tr, recoveredTokens, recoveredVaults, err := migrateTableWithSchema(
			ctx, srcTx, tx, table, commonCols, srcDir, srcVault, dstVault, opts.DryRun, dstDialect, dstBoolColsByTable[table],
		)
		if err != nil {
			return nil, fmt.Errorf("迁移数据表 %s 失败: %w", table, err)
		}
		report.Tables = append(report.Tables, tr)
		report.TablesMigrated++
		report.RowsMigrated += tr.MigratedRows
		report.SecretsReencrypted += tr.SecretsReencrypted
		report.KeyringTokensRecovered += recoveredTokens
		report.VaultFilesRecovered += recoveredVaults
	}

	report.IntegrityOK = len(report.Warnings) == 0
	for _, tr := range report.Tables {
		if tr.Warning != "" || (tr.SourcePresent && tr.SourceRows != tr.MigratedRows+tr.PreservedRows) {
			report.IntegrityOK = false
			break
		}
	}

	if !opts.DryRun {
		if !report.IntegrityOK {
			return report, errors.New("一代迁移完整性校验未通过，事务已回滚")
		}
		reportJSON, _ := json.Marshal(report)
		nowISO := core.UTCNowISO()
		runID := "mig-" + uuid.NewString()[:12]
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO v1_migration_runs (id, source_dir, tables_migrated, rows_migrated, secrets_reencrypted, keyring_tokens_recovered, report_json, created_at)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			runID, srcDir, report.TablesMigrated, report.RowsMigrated, report.SecretsReencrypted, report.KeyringTokensRecovered, string(reportJSON), nowISO,
		); err != nil {
			return nil, fmt.Errorf("记录一代迁移报告失败: %w", err)
		}
		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES (?, 'migrator', 'migrate_v1', ?, 'ok', ?, ?, ?)`,
			"aud-"+uuid.NewString()[:12],
			srcDir,
			fmt.Sprintf("一代无损迁移完成：%d 张表、%d 行记录、%d 处密文转加密", report.TablesMigrated, report.RowsMigrated, report.SecretsReencrypted),
			string(reportJSON),
			nowISO,
		); err != nil {
			return nil, fmt.Errorf("写入迁移审计日志失败: %w", err)
		}
		if err := tx.Commit(); err != nil {
			return nil, fmt.Errorf("提交一代迁移事务失败: %w", err)
		}
	}

	return report, nil
}

func migrateTable(
	ctx context.Context,
	srcDB sqlQuerier,
	dstTx *sql.Tx,
	table string,
	cols []string,
	srcDir string,
	srcVault *core.Vault,
	dstVault *core.Vault,
	dryRun bool,
) (TableReport, int, int, error) {
	return migrateTableWithSchema(ctx, srcDB, dstTx, table, cols, srcDir, srcVault, dstVault, dryRun, db.DialectSQLite, nil)
}

func buildConflictStrategy(table string, cols []string, primaryKey string) (conflictAction string, preserveCheckSQL string, allowPreserve bool) {
	qTable := quoteSQLIdent(table)
	qPK := quoteSQLIdent(primaryKey)
	baseCheck := "SELECT 1 FROM " + qTable + " WHERE " + qPK + " = ?"

	updates := make([]string, 0, len(cols))
	for _, column := range cols {
		if column != primaryKey {
			qCol := quoteSQLIdent(column)
			updates = append(updates, qCol+" = excluded."+qCol)
		}
	}

	switch table {
	case "recipes":
		// 铁血保护二代内置模型配方：迁移一代旧 recipes 表时严禁覆写 builtin=1 官方配方。
		if len(updates) > 0 {
			return "DO UPDATE SET " + strings.Join(updates, ", ") + " WHERE " + qTable + "." + quoteSQLIdent("builtin") + " = 0",
				baseCheck + " AND " + quoteSQLIdent("builtin") + " = 1", true
		}
		return "DO NOTHING", baseCheck, true
	case "pool_nodes":
		// 保留既有停机快照重导更新语义（支持按源库会话修正 stopped_at）。
		if len(updates) > 0 {
			return "DO UPDATE SET " + strings.Join(updates, ", "), baseCheck, false
		}
		return "DO NOTHING", baseCheck, true
	case "admin_sessions":
		// 单调吊销保护：已吊销会话绝不复活；仅当目标未吊销而源库已吊销时单调置 revoked=1。
		if slices.Contains(cols, "revoked") {
			return fmt.Sprintf("DO UPDATE SET %s = 1 WHERE %s.%s = 0 AND excluded.%s = 1",
				quoteSQLIdent("revoked"), qTable, quoteSQLIdent("revoked"), quoteSQLIdent("revoked")), baseCheck, true
		}
		return "DO NOTHING", baseCheck, true
	case "oauth_pkce_sessions":
		// 单调消费保护：已消费 PKCE 会话绝不复活；仅当目标未消费而源库已消费时单调置 consumed=1。
		if slices.Contains(cols, "consumed") {
			return fmt.Sprintf("DO UPDATE SET %s = 1 WHERE %s.%s = 0 AND excluded.%s = 1",
				quoteSQLIdent("consumed"), qTable, quoteSQLIdent("consumed"), quoteSQLIdent("consumed")), baseCheck, true
		}
		return "DO NOTHING", baseCheck, true
	default:
		// 其余表（含 admin_auth、gateway_keys、accounts、system_settings 等高敏与运行状态表）：
		// 重复迁移采用安全幂等 DO NOTHING，绝不回退目标库新口令、新令牌、禁用态或新配置。
		return "DO NOTHING", baseCheck, true
	}
}

func migrateTableWithSchema(
	ctx context.Context,
	srcDB sqlQuerier,
	dstTx *sql.Tx,
	table string,
	cols []string,
	srcDir string,
	srcVault *core.Vault,
	dstVault *core.Vault,
	dryRun bool,
	dstDialect db.Dialect,
	boolCols map[string]bool,
) (TableReport, int, int, error) {
	tr := TableReport{Table: table, SourcePresent: true}
	selectSQL := fmt.Sprintf("SELECT %s FROM %s", quoteSQLIdentList(cols), quoteSQLIdent(table))
	if table == "pool_nodes" && slices.Contains(cols, "id") && slices.Contains(cols, "status") {
		var err error
		selectSQL, cols, err = legacyPoolNodeSelect(ctx, srcDB, cols)
		if err != nil {
			return tr, 0, 0, err
		}
	}
	colIndex := make(map[string]int, len(cols))
	for i, c := range cols {
		colIndex[c] = i
	}
	if table == "accounts" {
		_, hasProfileCol := colIndex["cli_profile_dir"]
		if _, hasID := colIndex["id"]; hasID {
			if collErr := detectAccountExternalPathCollisions(ctx, srcDB, hasProfileCol, srcDir); collErr != nil {
				return tr, 0, 0, collErr
			}
		}
	}

	colList := quoteSQLIdentList(cols)
	rows, err := srcDB.QueryContext(ctx, selectSQL)
	if err != nil {
		return tr, 0, 0, err
	}
	defer rows.Close()

	encCols := encryptedColumnsByTable[table]
	sortedEncCols := make([]string, 0, len(encCols))
	for colName := range encCols {
		sortedEncCols = append(sortedEncCols, colName)
	}
	slices.Sort(sortedEncCols)
	placeholders := make([]string, len(cols))
	for i := range cols {
		placeholders[i] = "?"
	}
	primaryKey := "id"
	switch table {
	case "admin_sessions":
		primaryKey = "token_hash"
	case "system_settings":
		primaryKey = "key"
	case "oauth_pkce_sessions":
		primaryKey = "session_id"
	}
	conflictAction, preserveCheckSQL, allowPreserve := buildConflictStrategy(table, cols, primaryKey)
	insertSQL := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) ON CONFLICT (%s) %s",
		quoteSQLIdent(table), colList, strings.Join(placeholders, ", "), quoteSQLIdent(primaryKey), conflictAction)

	recoveredTokens := 0
	recoveredVaults := 0

	for rows.Next() {
		tr.SourceRows++
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return tr, recoveredTokens, recoveredVaults, err
		}

		// 拦截 SQLite 源表中主键为 NULL 的损坏记录，避免破坏幂等或在 PostgreSQL 写入时崩溃。
		if pkIdx, hasPK := colIndex[primaryKey]; hasPK && vals[pkIdx] == nil {
			return tr, recoveredTokens, recoveredVaults, fmt.Errorf("一代源表 %s 第 %d 行主键 %s 为 NULL，已中止迁移以保护数据一致性", table, tr.SourceRows, primaryKey)
		}

		// PostgreSQL 目标库布尔列归一化：将 SQLite 扫描得到的 0/1 整数安全转换为 Go bool，防止 42804 类型失配回滚。
		if dstDialect == db.DialectPostgres && len(boolCols) > 0 {
			for i, colName := range cols {
				if !boolCols[colName] {
					continue
				}
				converted, convErr := normalizePostgresBoolValue(table, colName, vals[i])
				if convErr != nil {
					return tr, recoveredTokens, recoveredVaults, convErr
				}
				vals[i] = converted
			}
		}

		// 将密文字段从一代 Fernet 解密并转存为二代 AES-256-GCM。
		for _, colName := range sortedEncCols {
			idx, ok := colIndex[colName]
			if !ok {
				continue
			}
			rawStr := anyToString(vals[idx])
			if strings.TrimSpace(rawStr) == "" {
				continue
			}
			if srcVault == nil {
				return tr, recoveredTokens, recoveredVaults, errors.New("检测到一代加密字段，但未找到一代主密钥（请检查源目录 vault/master.key 或传入 --v1-master-key）")
			}
			plain, decErr := srcVault.Decrypt(rawStr)
			if decErr != nil {
				return tr, recoveredTokens, recoveredVaults, fmt.Errorf("表 %s 字段 %s 解密失败: %w", table, colName, decErr)
			}
			if !dryRun && dstVault != nil {
				reEnc, encErr := dstVault.Encrypt(plain)
				if encErr != nil {
					return tr, recoveredTokens, recoveredVaults, encErr
				}
				vals[idx] = reEnc
			}
			tr.SecretsReencrypted++
		}

		// 针对 system_settings 递归解密并重加密嵌套密文（default_proxy_encrypted、hf_token_encrypted、google_oauth_client 与 webhooks）。
		if table == "system_settings" {
			keyIdx, hasKey := colIndex["key"]
			valIdx, hasVal := colIndex["value_json"]
			if hasKey && hasVal {
				settingKey := strings.TrimSpace(anyToString(vals[keyIdx]))
				rawValJSON := anyToString(vals[valIdx])
				nextJSON, reencCnt, secErr := reencryptSystemSettingValue(settingKey, rawValJSON, srcVault, dstVault, dryRun)
				if secErr != nil {
					return tr, recoveredTokens, recoveredVaults, secErr
				}
				if reencCnt > 0 {
					if !dryRun {
						vals[valIdx] = nextJSON
					}
					tr.SecretsReencrypted += reencCnt
				}
			}
		}

		// 针对在途或存量 oauth_pkce_sessions 同步重加密 payload_json.proxy_encrypted。
		if table == "oauth_pkce_sessions" {
			if payloadIdx, hasPayload := colIndex["payload_json"]; hasPayload {
				consumed := false
				if cIdx, hasConsumed := colIndex["consumed"]; hasConsumed {
					consumed = isTruthySQLVal(vals[cIdx])
				}
				rawPayload := anyToString(vals[payloadIdx])
				nextPayload, reencCnt, pkceErr := reencryptOAuthPKCEPayload(rawPayload, consumed, srcVault, dstVault, dryRun)
				if pkceErr != nil {
					return tr, recoveredTokens, recoveredVaults, pkceErr
				}
				if reencCnt > 0 {
					if !dryRun {
						vals[payloadIdx] = nextPayload
					}
					tr.SecretsReencrypted += reencCnt
				}
			}
		}

		// 针对账号表额外恢复独立保险箱文件与隔离 CLI 钥匙串中的谷歌 OAuth 凭据。
		if table == "accounts" {
			idIdx, hasID := colIndex["id"]
			credIdx, hasCred := colIndex["credentials_encrypted"]
			if hasID && hasCred {
				accID := anyToString(vals[idIdx])
				var cliProfileDir string
				if profIdx, hasProf := colIndex["cli_profile_dir"]; hasProf {
					cliProfileDir = strings.TrimSpace(anyToString(vals[profIdx]))
				}
				mergedCred, fromVault, fromKeyring, recErr := recoverAccountExternalCredentialsEx(
					srcDir, accID, cliProfileDir, anyToString(vals[credIdx]), srcVault, dstVault, dryRun,
				)
				if recErr != nil {
					return tr, recoveredTokens, recoveredVaults, recErr
				}
				if fromVault {
					recoveredVaults++
				}
				if fromKeyring {
					recoveredTokens++
				}
				if mergedCred != "" && mergedCred != anyToString(vals[credIdx]) {
					if strings.TrimSpace(anyToString(vals[credIdx])) == "" {
						tr.SecretsReencrypted++
					}
					if !dryRun {
						vals[credIdx] = mergedCred
					}
				}
			}
		}

		if !dryRun && dstTx != nil {
			result, execErr := dstTx.ExecContext(ctx, insertSQL, vals...)
			if execErr != nil {
				lowerErr := strings.ToLower(execErr.Error())
				if strings.Contains(lowerErr, "unique constraint") || strings.Contains(lowerErr, "duplicate key") {
					return tr, recoveredTokens, recoveredVaults, fmt.Errorf("表 %s 写入触发非主键唯一约束冲突（可能目标库已存在同值但不同主键 %s 的记录，如 gateway_keys.key_hash 或 oauth_pkce_sessions.state），请排查冲突后重试: %w", table, primaryKey, execErr)
				}
				return tr, recoveredTokens, recoveredVaults, execErr
			}
			affected, countErr := result.RowsAffected()
			if countErr != nil {
				return tr, recoveredTokens, recoveredVaults, countErr
			}
			if affected == 0 {
				// 对已有主键或受保护的内置配方，确实保留了目标行才计作跳过。
				if index, ok := colIndex[primaryKey]; ok && allowPreserve {
					var found int
					if checkErr := dstTx.QueryRowContext(ctx, preserveCheckSQL, vals[index]).Scan(&found); checkErr == nil {
						tr.PreservedRows++
					} else if checkErr != nil && !errors.Is(checkErr, sql.ErrNoRows) {
						return tr, recoveredTokens, recoveredVaults, checkErr
					}
				}
				continue
			}
		}
		tr.MigratedRows++
	}
	return tr, recoveredTokens, recoveredVaults, rows.Err()
}

type physicalOwnerGroup struct {
	info   os.FileInfo
	path   string
	owners []string
}

func appendPhysicalOwner(groups *[]physicalOwnerGroup, path string, info os.FileInfo, accID string) {
	for i := range *groups {
		g := &(*groups)[i]
		if os.SameFile(g.info, info) || (runtime.GOOS == "windows" && strings.EqualFold(g.path, path)) {
			g.owners = append(g.owners, accID)
			return
		}
	}
	*groups = append(*groups, physicalOwnerGroup{
		info:   info,
		path:   path,
		owners: []string{accID},
	})
}

func detectAccountExternalPathCollisions(ctx context.Context, srcDB sqlQuerier, hasProfileCol bool, srcDir string) error {
	query := `SELECT "id", '' FROM "accounts" ORDER BY "id"`
	if hasProfileCol {
		query = `SELECT "id", COALESCE("cli_profile_dir", '') FROM "accounts" ORDER BY "id"`
	}
	rows, err := srcDB.QueryContext(ctx, query)
	if err != nil {
		return err
	}
	defer rows.Close()

	var vaultGroups []physicalOwnerGroup
	var profileGroups []physicalOwnerGroup
	for rows.Next() {
		var accID, profDir string
		if scanErr := rows.Scan(&accID, &profDir); scanErr != nil {
			return scanErr
		}
		safeID := sanitizeIdent(accID)
		if safeID != "" {
			vaultFile := filepath.Clean(filepath.Join(srcDir, "vault", fmt.Sprintf("account_%s.enc", safeID)))
			if info, statErr := os.Lstat(vaultFile); statErr == nil {
				if info.Mode()&os.ModeSymlink != 0 {
					return fmt.Errorf("检测到账号 %s 的保险箱文件 %s 为符号链接，已安全拦截", accID, filepath.Base(vaultFile))
				}
				if info.Mode().IsRegular() && info.Size() > 0 {
					appendPhysicalOwner(&vaultGroups, vaultFile, info, accID)
				}
			}
		}
		resolvedProfileDir, resErr := resolveAccountProfileDir(srcDir, accID, profDir)
		if resErr != nil {
			return resErr
		}
		cleanProfileDir := filepath.Clean(resolvedProfileDir)
		if info, statErr := os.Lstat(cleanProfileDir); statErr == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				return fmt.Errorf("检测到账号 %s 的隔离目录 %s 为符号链接，已安全拦截", accID, filepath.Base(cleanProfileDir))
			}
			if info.IsDir() {
				if err := ensurePathWithinRootNoSymlink(srcDir, cleanProfileDir); err != nil {
					return fmt.Errorf("账号 %s 的隔离目录校验失败: %w", accID, err)
				}
				appendPhysicalOwner(&profileGroups, cleanProfileDir, info, accID)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}

	for _, g := range vaultGroups {
		if len(g.owners) > 1 {
			return fmt.Errorf("检测到多个账号（%s）清洗后映射到同一保险箱文件 %s，存在跨账号凭据串号风险，请先清理冲突后重试", strings.Join(g.owners, ", "), filepath.Base(g.path))
		}
	}
	for _, g := range profileGroups {
		if len(g.owners) > 1 {
			return fmt.Errorf("检测到多个账号（%s）映射到同一外部隔离目录 %s，存在跨账号目录串号风险，请先明确设置 cli_profile_dir", strings.Join(g.owners, ", "), filepath.Base(g.path))
		}
	}
	return nil
}

func containsControlChar(s string) bool {
	return strings.IndexFunc(s, unicode.IsControl) >= 0
}

// resolveAccountProfileDir 优先根据 accounts.cli_profile_dir 定位隔离目录（严格防范路径穿越与控制字符），
// 仅在 cli_profile_dir 为空时回退至 cli_profiles/<sanitizeIdent(accID)>。
func resolveAccountProfileDir(srcDir, accID, cliProfileDir string) (string, error) {
	if containsControlChar(accID) || containsControlChar(cliProfileDir) {
		return "", fmt.Errorf("账号 %q 或其 cli_profile_dir 包含非法控制字符", accID)
	}
	profilesRoot := filepath.Join(srcDir, "cli_profiles")
	raw := strings.TrimSpace(cliProfileDir)
	if raw != "" {
		slashed := strings.ReplaceAll(raw, "\\", "/")
		for _, seg := range strings.Split(slashed, "/") {
			if seg == ".." {
				return "", fmt.Errorf("账号 %s 的 cli_profile_dir 包含非法上级路径跳转: %q", accID, raw)
			}
		}
		if filepath.IsAbs(raw) || strings.HasPrefix(slashed, "/") || (len(slashed) > 2 && slashed[1:3] == ":/") {
			cleaned := filepath.Clean(filepath.FromSlash(slashed))
			if rel, relErr := filepath.Rel(profilesRoot, cleaned); relErr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return cleaned, nil
			}
			base := filepath.Base(cleaned)
			if base == "" || base == "." || base == ".." || strings.Contains(base, ":") || strings.ContainsAny(base, `/\`) {
				return "", fmt.Errorf("账号 %s 的 cli_profile_dir 路径非法: %q", accID, raw)
			}
			folded := filepath.Join(profilesRoot, base)
			slog.Warn("账号 cli_profile_dir 为源目录外绝对路径，已按隔离兼容规则折叠至源目录 cli_profiles 子目录",
				"account_id", accID, "original_base", base, "folded_dir", folded)
			return folded, nil
		}
		cleanedRel := filepath.Clean(filepath.FromSlash(slashed))
		if cleanedRel == "." || cleanedRel == ".." || strings.HasPrefix(cleanedRel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("账号 %s 的 cli_profile_dir 路径无效: %q", accID, raw)
		}
		if strings.Contains(slashed, ":") || strings.Contains(cleanedRel, ":") {
			return "", fmt.Errorf("账号 %s 的 cli_profile_dir 包含非法冒号或盘符相对路径: %q", accID, raw)
		}
		cleanedSlash := filepath.ToSlash(cleanedRel)
		var candidate string
		if cleanedSlash == "cli_profiles" || strings.HasPrefix(cleanedSlash, "cli_profiles/") {
			candidate = filepath.Join(srcDir, cleanedRel)
		} else {
			candidate = filepath.Join(profilesRoot, cleanedRel)
		}
		rel, relErr := filepath.Rel(profilesRoot, candidate)
		if relErr != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return "", fmt.Errorf("账号 %s 的 cli_profile_dir 超出 cli_profiles 隔离根目录: %q", accID, raw)
		}
		return candidate, nil
	}

	safeID := sanitizeIdent(accID)
	if accID == "" || safeID == "" {
		return "", errors.New("迁移账号标识不能映射为有效的配置目录")
	}
	return filepath.Join(profilesRoot, safeID), nil
}

func shouldBackfillCredKey(existing any, exists bool) bool {
	if !exists || existing == nil {
		return true
	}
	if s, ok := existing.(string); ok && strings.TrimSpace(s) == "" {
		return true
	}
	return false
}

func recoverAccountExternalCredentials(
	srcDir, accID, currentV2Cipher string,
	srcVault, dstVault *core.Vault,
) (updatedV2Cipher string, fromVault bool, fromKeyring bool, err error) {
	return recoverAccountExternalCredentialsEx(srcDir, accID, "", currentV2Cipher, srcVault, dstVault, false)
}

func recoverAccountExternalCredentialsEx(
	srcDir, accID, cliProfileDir, currentV2Cipher string,
	srcVault, dstVault *core.Vault,
	dryRun bool,
) (updatedV2Cipher string, fromVault bool, fromKeyring bool, err error) {
	safeID := sanitizeIdent(accID)
	if accID == "" || safeID == "" {
		return "", false, false, errors.New("迁移账号标识不能映射为有效的配置目录")
	}
	profileDir, dirErr := resolveAccountProfileDir(srcDir, accID, cliProfileDir)
	if dirErr != nil {
		return "", false, false, dirErr
	}

	merged := make(map[string]any)
	// 原凭据非 JSON 对象时不能静默丢弃：能解密则原文保留到保留键；都解不开时，若确有外部凭据要合并则中止，避免覆盖原凭据。
	var baseErr error
	if currentV2Cipher != "" {
		decryptOrder := []*core.Vault{dstVault, srcVault}
		if dryRun {
			decryptOrder = []*core.Vault{srcVault, dstVault}
		}
		decoded := false
		for _, v := range decryptOrder {
			if v == nil {
				continue
			}
			if v.DecryptJSON(currentV2Cipher, &merged) == nil {
				decoded = true
				break
			}
			merged = make(map[string]any)
			if plain, decErr := v.Decrypt(currentV2Cipher); decErr == nil {
				if strings.TrimSpace(plain) != "" {
					merged["v1_credentials_raw"] = plain
				}
				decoded = true
				break
			}
		}
		if !decoded && (dstVault != nil || srcVault != nil) {
			baseErr = fmt.Errorf("账号 %s 现有凭据密文无法解密，已中止合并以免覆盖", accID)
		}
	}

	mergedChanged := false

	// 1. 尝试恢复一代 data/vault/account_<id>.enc（仅补缺，严禁覆写库内较新凭据；非不存在类读写故障与符号链接必须报错中止）
	vaultFile := filepath.Join(srcDir, "vault", fmt.Sprintf("account_%s.enc", safeID))
	rawBytes, readErr := readRegularFileWithinRoot(srcDir, vaultFile)
	if readErr != nil {
		if !errors.Is(readErr, os.ErrNotExist) {
			return "", false, false, fmt.Errorf("读取一代保险箱文件 %s 失败: %w", vaultFile, readErr)
		}
	} else if len(strings.TrimSpace(string(rawBytes))) > 0 {
		if srcVault == nil {
			return "", false, false, fmt.Errorf("发现一代保险箱文件 %s 但缺少一代主密钥", vaultFile)
		}
		var filePayload map[string]any
		if decErr := srcVault.DecryptJSON(strings.TrimSpace(string(rawBytes)), &filePayload); decErr != nil {
			return "", false, false, fmt.Errorf("解密一代保险箱文件 %s 失败: %w", vaultFile, decErr)
		}
		for k, v := range filePayload {
			if existing, exists := merged[k]; shouldBackfillCredKey(existing, exists) {
				merged[k] = v
				mergedChanged = true
			}
		}
		fromVault = true
	}

	// 2. 尝试恢复一代隔离目录 keyring.enc 与原生 keyring_pass.cfg 中的 OAuth 令牌（优先 cli_profile_dir，仅补缺严禁以旧覆新）
	if tokJSON, ok, kErr := readV1ProfileOAuthToken(srcDir, profileDir, srcVault); kErr != nil {
		return "", fromVault, false, kErr
	} else if ok && tokJSON != "" {
		var parsed map[string]any
		if json.Unmarshal([]byte(tokJSON), &parsed) == nil && len(parsed) > 0 {
			for k, v := range parsed {
				if existing, exists := merged[k]; shouldBackfillCredKey(existing, exists) {
					merged[k] = v
					mergedChanged = true
				}
			}
			fromKeyring = true
		} else {
			refreshVal, hasRefreshKey := merged["refresh_token"]
			accessVal, hasAccessKey := merged["access_token"]
			hasValidRefresh := !shouldBackfillCredKey(refreshVal, hasRefreshKey)
			hasValidAccess := !shouldBackfillCredKey(accessVal, hasAccessKey)
			if existing, exists := merged["oauth_token_raw"]; shouldBackfillCredKey(existing, exists) && !hasValidRefresh && !hasValidAccess {
				merged["oauth_token_raw"] = tokJSON
				mergedChanged = true
				fromKeyring = true
			}
		}
	}

	if !fromVault && !fromKeyring {
		return currentV2Cipher, false, false, nil
	}
	if baseErr != nil {
		return "", fromVault, fromKeyring, baseErr
	}
	if !mergedChanged {
		return currentV2Cipher, fromVault, fromKeyring, nil
	}
	if dryRun || dstVault == nil {
		// 纯只读干跑模式严禁调用目标保险箱加密，仅回传非空哨兵值以统计重加密计数。
		return "dry-run-verified", fromVault, fromKeyring, nil
	}
	enc, encErr := dstVault.EncryptJSON(merged)
	if encErr != nil {
		return "", fromVault, fromKeyring, encErr
	}
	return enc, fromVault, fromKeyring, nil
}

// reencryptSystemSettingValue 递归解密并重加密 system_settings 中的嵌套密文
// （default_proxy_encrypted、hf_token_encrypted、google_oauth_client.client_secret_encrypted 与 webhooks）。
// 当已知密文配置键 JSON 结构损坏或格式不符时必须返回错误，严禁静默透传旧密文与误报 IntegrityOK。
func reencryptSystemSettingValue(key, rawJSON string, srcVault, dstVault *core.Vault, dryRun bool) (string, int, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "null" {
		return rawJSON, 0, nil
	}
	switch key {
	case "default_proxy_encrypted", "hf_token_encrypted":
		var encVal string
		if err := json.Unmarshal([]byte(trimmed), &encVal); err != nil {
			return "", 0, fmt.Errorf("解析 system_settings.%s JSON 字符串失败，拒绝静默透传旧密文: %w", key, err)
		}
		encVal = strings.TrimSpace(encVal)
		if encVal == "" {
			return rawJSON, 0, nil
		}
		if srcVault == nil {
			return "", 0, fmt.Errorf("检测到一代加密配置项（%s），但未找到一代主密钥", key)
		}
		plain, err := srcVault.Decrypt(encVal)
		if err != nil {
			return "", 0, fmt.Errorf("解密 system_settings.%s 失败: %w", key, err)
		}
		if dryRun || dstVault == nil {
			return rawJSON, 1, nil
		}
		reEnc, err := dstVault.Encrypt(plain)
		if err != nil {
			return "", 0, err
		}
		outBytes, err := json.Marshal(reEnc)
		if err != nil {
			return "", 0, err
		}
		return string(outBytes), 1, nil

	case "google_oauth_client":
		var obj map[string]any
		if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
			return "", 0, fmt.Errorf("解析 system_settings.google_oauth_client JSON 对象失败，拒绝静默透传旧密文: %w", err)
		}
		if len(obj) == 0 {
			return rawJSON, 0, nil
		}
		rawVal, exists := obj["client_secret_encrypted"]
		if !exists || rawVal == nil {
			return rawJSON, 0, nil
		}
		rawEnc, ok := rawVal.(string)
		if !ok {
			return "", 0, errors.New("system_settings.google_oauth_client.client_secret_encrypted 密文字段类型异常，拒绝静默透传")
		}
		rawEnc = strings.TrimSpace(rawEnc)
		if rawEnc == "" {
			return rawJSON, 0, nil
		}
		if srcVault == nil {
			return "", 0, errors.New("检测到一代加密谷歌 OAuth 客户端密钥（google_oauth_client.client_secret_encrypted），但未找到一代主密钥")
		}
		plain, err := srcVault.Decrypt(rawEnc)
		if err != nil {
			return "", 0, fmt.Errorf("解密 system_settings.google_oauth_client.client_secret_encrypted 失败: %w", err)
		}
		if dryRun || dstVault == nil {
			return rawJSON, 1, nil
		}
		reEnc, err := dstVault.Encrypt(plain)
		if err != nil {
			return "", 0, err
		}
		obj["client_secret_encrypted"] = reEnc
		outBytes, err := json.Marshal(obj)
		if err != nil {
			return "", 0, err
		}
		return string(outBytes), 1, nil

	case "webhooks":
		var items []map[string]any
		if err := json.Unmarshal([]byte(trimmed), &items); err != nil {
			return "", 0, fmt.Errorf("解析 system_settings.webhooks JSON 数组失败，拒绝静默透传未重加密告警密文: %w", err)
		}
		if len(items) == 0 {
			return rawJSON, 0, nil
		}
		reencCount := 0
		for i := range items {
			if items[i] == nil {
				continue
			}
			for _, field := range []string{"url_encrypted", "secret_encrypted"} {
				rawVal, exists := items[i][field]
				if !exists || rawVal == nil {
					continue
				}
				rawEnc, ok := rawVal.(string)
				if !ok {
					return "", 0, fmt.Errorf("system_settings.webhooks[%d].%s 密文字段类型异常，拒绝静默透传", i, field)
				}
				rawEnc = strings.TrimSpace(rawEnc)
				if rawEnc == "" {
					continue
				}
				if srcVault == nil {
					return "", 0, fmt.Errorf("检测到一代加密告警通道（webhooks.%s），但未找到一代主密钥", field)
				}
				plain, err := srcVault.Decrypt(rawEnc)
				if err != nil {
					return "", 0, fmt.Errorf("解密 system_settings.webhooks[%d].%s 失败: %w", i, field, err)
				}
				reencCount++
				if !dryRun && dstVault != nil {
					reEnc, err := dstVault.Encrypt(plain)
					if err != nil {
						return "", 0, err
					}
					items[i][field] = reEnc
				}
			}
		}
		if reencCount == 0 || dryRun || dstVault == nil {
			return rawJSON, reencCount, nil
		}
		outBytes, err := json.Marshal(items)
		if err != nil {
			return "", 0, err
		}
		return string(outBytes), reencCount, nil
	default:
		return rawJSON, 0, nil
	}
}

// reencryptOAuthPKCEPayload 对 oauth_pkce_sessions.payload_json 中的 proxy_encrypted 执行重加密。
func reencryptOAuthPKCEPayload(rawJSON string, consumed bool, srcVault, dstVault *core.Vault, dryRun bool) (string, int, error) {
	trimmed := strings.TrimSpace(rawJSON)
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return rawJSON, 0, nil
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(trimmed), &obj); err != nil {
		if consumed {
			return rawJSON, 0, nil
		}
		return "", 0, fmt.Errorf("解析在途 oauth_pkce_sessions.payload_json 失败，拒绝静默透传: %w", err)
	}
	rawVal, exists := obj["proxy_encrypted"]
	if !exists || rawVal == nil {
		return rawJSON, 0, nil
	}
	rawEnc, ok := rawVal.(string)
	if !ok {
		return "", 0, errors.New("oauth_pkce_sessions.payload_json.proxy_encrypted 密文字段类型异常，拒绝静默透传")
	}
	rawEnc = strings.TrimSpace(rawEnc)
	if rawEnc == "" {
		return rawJSON, 0, nil
	}
	if srcVault == nil {
		return "", 0, errors.New("检测到加密的 oauth_pkce_sessions.payload_json.proxy_encrypted，但未找到一代主密钥")
	}
	plain, err := srcVault.Decrypt(rawEnc)
	if err != nil {
		return "", 0, fmt.Errorf("解密 oauth_pkce_sessions.payload_json.proxy_encrypted 失败: %w", err)
	}
	if dryRun || dstVault == nil {
		return rawJSON, 1, nil
	}
	reEnc, err := dstVault.Encrypt(plain)
	if err != nil {
		return "", 0, err
	}
	obj["proxy_encrypted"] = reEnc
	outBytes, err := json.Marshal(obj)
	if err != nil {
		return "", 0, err
	}
	return string(outBytes), 1, nil
}

func readV1ProfileOAuthToken(srcDir, profileDir string, srcVault *core.Vault) (string, bool, error) {
	// 2a. Fernet 加密版 keyring.enc（键名 google-colab-cli\x1foauth_token；非不存在类读写故障与符号链接必须中止）
	encPath := filepath.Join(profileDir, "keyring.enc")
	rawBytes, err := readRegularFileWithinRoot(srcDir, encPath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			return "", false, fmt.Errorf("读取加密隔离钥匙串 %s 失败: %w", encPath, err)
		}
	} else if strings.TrimSpace(string(rawBytes)) != "" {
		if srcVault == nil {
			return "", false, fmt.Errorf("发现加密隔离钥匙串 %s 但缺少一代主密钥", encPath)
		}
		var kv map[string]string
		if decErr := srcVault.DecryptJSON(strings.TrimSpace(string(rawBytes)), &kv); decErr != nil {
			return "", false, fmt.Errorf("解密隔离钥匙串 %s 失败: %w", encPath, decErr)
		}
		if val := strings.TrimSpace(kv["google-colab-cli\x1foauth_token"]); val != "" {
			return val, true, nil
		}
	}

	// 2b. 原生明文/编码版 keyring_pass.cfg（兼容 Linux 与 Windows 两种隔离路径）
	candidates := []string{
		filepath.Join(profileDir, ".local", "share", "python_keyring", "keyring_pass.cfg"),
		filepath.Join(profileDir, "AppData", "Local", "Python Keyring", "keyring_pass.cfg"),
	}
	for _, p := range candidates {
		if chkErr := ensureRegularFileWithinRootNoSymlink(srcDir, p); chkErr != nil {
			if errors.Is(chkErr, os.ErrNotExist) {
				continue
			}
			return "", false, fmt.Errorf("校验隔离钥匙串配置文件 %s 失败: %w", p, chkErr)
		}
		val, ok, parseErr := parseKeyringPassINI(p, "google-colab-cli", "oauth_token")
		if parseErr != nil {
			return "", false, parseErr
		}
		if ok {
			return val, true, nil
		}
	}
	return "", false, nil
}

// parseKeyringPassINI 解析 Python keyrings.alt PlaintextKeyring 的 INI 键值对，
// 完整兼容 UTF-8 BOM、等号与冒号分隔符、多行折行续写（含中间注释行）与十六进制转义（如 _2D / _5F）。
// 仅在文件不存在时放行返回 ( "", false, nil )，其余打开、读取或扫描超限故障一律包装路径报错。
func parseKeyringPassINI(path, section, key string) (string, bool, error) {
	if info, lErr := os.Lstat(path); lErr != nil {
		if errors.Is(lErr, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("检查隔离钥匙串配置文件 %s 失败: %w", path, lErr)
	} else if info.Mode()&os.ModeSymlink != 0 {
		return "", false, fmt.Errorf("拒绝跟随符号链接隔离钥匙串配置文件 %s", path)
	} else if !info.Mode().IsRegular() {
		return "", false, fmt.Errorf("隔离钥匙串配置路径 %s 不是常规文件", path)
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("打开隔离钥匙串配置文件 %s 失败: %w", path, err)
	}
	defer f.Close()

	inSection := false
	capturing := false
	firstLine := true
	var valBuilder strings.Builder

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	for scanner.Scan() {
		rawLine := scanner.Text()
		if firstLine {
			rawLine = strings.TrimPrefix(rawLine, "\ufeff")
			firstLine = false
		}
		trimmed := strings.TrimSpace(rawLine)

		// Python configparser 续行以空格或制表符缩进开头，且多行块内部允许出现空行与 # / ; 注释行。
		if capturing {
			if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
				continue
			}
			if len(rawLine) > 0 && (rawLine[0] == ' ' || rawLine[0] == '\t') {
				valBuilder.WriteString(trimmed)
				continue
			}
			// 遇到新节或新键时结束当前多行值收集。
			break
		}

		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, ";") {
			continue
		}
		if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
			secName := strings.TrimSpace(trimmed[1 : len(trimmed)-1])
			inSection = strings.EqualFold(secName, section) || strings.EqualFold(decodeKeyringEscaped(secName), section)
			continue
		}
		if !inSection {
			continue
		}
		eqIdx := strings.IndexByte(trimmed, '=')
		colonIdx := strings.IndexByte(trimmed, ':')
		idx := -1
		switch {
		case eqIdx > 0 && colonIdx > 0:
			idx = min(eqIdx, colonIdx)
		case eqIdx > 0:
			idx = eqIdx
		case colonIdx > 0:
			idx = colonIdx
		}
		if idx <= 0 {
			continue
		}
		k := strings.TrimSpace(trimmed[:idx])
		if !strings.EqualFold(k, key) && !strings.EqualFold(decodeKeyringEscaped(k), key) {
			continue
		}
		valBuilder.WriteString(strings.TrimSpace(trimmed[idx+1:]))
		capturing = true
	}
	if scanErr := scanner.Err(); scanErr != nil {
		return "", false, fmt.Errorf("读取隔离钥匙串配置文件 %s 失败: %w", path, scanErr)
	}

	val := strings.TrimSpace(valBuilder.String())
	if val == "" {
		return "", false, nil
	}
	// keyrings.alt 对长值常存标准 Base64（可能带换行折行），解码后为合法 JSON 则直接还原。
	compact := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, val)
	if decoded, decErr := base64.StdEncoding.DecodeString(compact); decErr == nil {
		decStr := strings.TrimSpace(string(decoded))
		if strings.HasPrefix(decStr, "{") && strings.HasSuffix(decStr, "}") {
			return decStr, true, nil
		}
	}
	return val, true, nil
}

// decodeKeyringEscaped 按 keyrings.alt.escape 规则将任意 _XX（不区分大小写十六进制编码，如 _2D/-、_5F/_）还原为原字符。
func decodeKeyringEscaped(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '_' && i+2 < len(s) {
			if hi, ok1 := hexDigit(s[i+1]); ok1 {
				if lo, ok2 := hexDigit(s[i+2]); ok2 {
					b.WriteByte(byte(hi<<4 | lo))
					i += 2
					continue
				}
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func hexDigit(c byte) (int, bool) {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0'), true
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10, true
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10, true
	default:
		return 0, false
	}
}

func resolveV1MasterKey(srcDir, explicitKey string) (string, error) {
	if clean := strings.TrimSpace(explicitKey); clean != "" {
		return clean, nil
	}
	keyPath := filepath.Join(srcDir, "vault", "master.key")
	b, err := readRegularFileWithinRoot(srcDir, keyPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		return "", fmt.Errorf("读取一代保险箱主密钥文件 %s 失败: %w", keyPath, err)
	}
	if clean := strings.TrimSpace(string(b)); clean != "" {
		return clean, nil
	}
	return "", nil
}

func ensurePathWithinRootNoSymlink(srcRoot, targetPath string) error {
	cleanRoot, err := filepath.EvalSymlinks(srcRoot)
	if err != nil {
		return fmt.Errorf("解析源目录真实路径失败: %w", err)
	}
	resolvedTarget, err := filepath.EvalSymlinks(targetPath)
	if err != nil {
		return err
	}
	rel, err := filepath.Rel(cleanRoot, resolvedTarget)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("路径 %s 经符号链接逃逸源数据目录边界，已安全拦截", targetPath)
	}
	return nil
}

func ensureRegularFileWithinRootNoSymlink(srcRoot, path string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("拒绝跟随符号链接文件 %s", path)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("路径 %s 不是常规文件", path)
	}
	return ensurePathWithinRootNoSymlink(srcRoot, path)
}

func readRegularFileWithinRoot(srcRoot, path string) ([]byte, error) {
	if err := ensureRegularFileWithinRootNoSymlink(srcRoot, path); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

func targetTableSchema(ctx context.Context, dstStore *db.Store, table string) ([]string, map[string]bool, error) {
	// table 仅来自 AllV1Tables 白名单；SQLite 与 PostgreSQL 对 LIMIT 0 查询均返回完整列元数据且零表扫描。
	rows, err := dstStore.SQL.QueryContext(ctx, "SELECT * FROM "+quoteSQLIdent(table)+" LIMIT 0")
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, nil, err
	}
	boolCols := make(map[string]bool)
	if colTypes, ctErr := rows.ColumnTypes(); ctErr == nil {
		for _, ct := range colTypes {
			dbType := strings.ToUpper(strings.TrimSpace(ct.DatabaseTypeName()))
			if dbType == "BOOL" || dbType == "BOOLEAN" || ct.ScanType() == reflect.TypeOf(true) {
				boolCols[ct.Name()] = true
			}
		}
	}
	if dstStore.Dialect == db.DialectPostgres {
		if infoRows, infoErr := dstStore.SQL.QueryContext(
			ctx,
			`SELECT column_name FROM information_schema.columns WHERE table_schema = current_schema() AND table_name = ? AND data_type = 'boolean'`,
			table,
		); infoErr == nil {
			for infoRows.Next() {
				var colName string
				if infoRows.Scan(&colName) == nil && colName != "" {
					boolCols[colName] = true
				}
			}
			_ = infoRows.Close()
		}
	}
	return cols, boolCols, nil
}

func normalizePostgresBoolValue(table, col string, val any) (any, error) {
	switch v := val.(type) {
	case nil:
		return nil, nil
	case bool:
		return v, nil
	case int64:
		return v != 0, nil
	case int32:
		return v != 0, nil
	case int:
		return v != 0, nil
	case uint64:
		return v != 0, nil
	case uint32:
		return v != 0, nil
	case uint:
		return v != 0, nil
	case []byte:
		return parsePostgresBoolString(table, col, string(v))
	case string:
		return parsePostgresBoolString(table, col, v)
	default:
		return nil, fmt.Errorf("表 %s 布尔列 %s 存在无法转换的值类型 %T", table, col, val)
	}
}

func parsePostgresBoolString(table, col, raw string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "t", "yes", "on":
		return true, nil
	case "0", "false", "f", "no", "off", "":
		return false, nil
	default:
		return false, fmt.Errorf("表 %s 布尔列 %s 存在非法布尔文本值 %q", table, col, raw)
	}
}

func isTruthySQLVal(val any) bool {
	switch v := val.(type) {
	case bool:
		return v
	case int64:
		return v != 0
	case int:
		return v != 0
	case []byte:
		s := strings.ToLower(strings.TrimSpace(string(v)))
		return s == "1" || s == "true" || s == "t"
	case string:
		s := strings.ToLower(strings.TrimSpace(v))
		return s == "1" || s == "true" || s == "t"
	default:
		return false
	}
}

func inspectTableColumns(ctx context.Context, conn sqlQuerier, table string) ([]string, bool, error) {
	rows, err := conn.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", quoteSQLIdent(table)))
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	var cols []string
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, false, err
		}
		cols = append(cols, name)
	}
	return cols, len(cols) > 0, rows.Err()
}

func intersectColumns(src, dst []string) []string {
	dstSet := make(map[string]bool, len(dst))
	for _, c := range dst {
		dstSet[c] = true
	}
	out := make([]string, 0, len(src))
	for _, c := range src {
		if dstSet[c] {
			out = append(out, c)
		}
	}
	return out
}

func anyToString(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case []byte:
		return string(t)
	default:
		return fmt.Sprint(t)
	}
}

func sanitizeIdent(raw string) string {
	var b strings.Builder
	for _, r := range raw {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' || r == '_' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
