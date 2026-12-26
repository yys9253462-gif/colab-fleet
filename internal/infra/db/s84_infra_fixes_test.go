// 本文件为 S84 数据库与方言层缺陷修复与优化回归测试（BUG-01、BUG-08、OPT-01、OPT-03）。
package db

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pressly/goose/v3"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS84Bug01AccountBalanceReportedSQLDualDialectAndGuard 验证 BUG-01：
// 1. core.AccountBalanceReportedSQL 使用双库标准 FALSE 布尔字面量，通过 PG 方言守卫且在 SQLite 语义准确；
// 2. ValidateDialectCompatibility 拦截已知 BOOLEAN 列与整型 0/1 混用，防止强类型 PG 42804/42883 崩溃。
func TestS84Bug01AccountBalanceReportedSQLDualDialectAndGuard(t *testing.T) {
	query := "SELECT id FROM accounts WHERE " + core.AccountBalanceReportedSQL
	if err := ValidateDialectCompatibility(DialectPostgres, query); err != nil {
		t.Fatalf("修复后的 AccountBalanceReportedSQL 应通过 PostgreSQL 方言守卫，实际 err=%v\nSQL=%s", err, query)
	}
	if strings.Contains(core.AccountBalanceReportedSQL, "sync_balance_unavailable, 0") ||
		strings.Contains(core.AccountBalanceReportedSQL, "= 0\n") {
		t.Fatalf("AccountBalanceReportedSQL 不得残留布尔列与整型 0 混用写法：%s", core.AccountBalanceReportedSQL)
	}

	// 静态方言守卫必须拦截全部 4 个已知 BOOLEAN 列与整型 0/1 混用。
	mustReject := []string{
		"SELECT id FROM accounts WHERE COALESCE(accounts.sync_balance_unavailable, 0) = 0",
		"SELECT id FROM accounts WHERE COALESCE(accounts.sync_balance_unavailable, FALSE) = 0",
		"SELECT id FROM accounts WHERE sync_balance_unavailable = 1",
		"UPDATE accounts SET sync_balance_unavailable = 0 WHERE id = ?",
		"SELECT id FROM pool_nodes WHERE COALESCE(pool_nodes.vram_used_observed, 0) = 1",
		"SELECT id FROM pool_nodes WHERE gpu_util_observed != 0",
		"SELECT id FROM training_jobs WHERE 1 = sample_available",
		"SELECT id FROM training_jobs WHERE 0 <> COALESCE(sample_available, FALSE)",
	}
	for _, bad := range mustReject {
		if err := ValidateDialectCompatibility(DialectPostgres, bad); !errors.Is(err, ErrDialectIncompatible) {
			t.Fatalf("BUG-01 方言守卫应拦截 BOOLEAN 列混用整型字面量：%s，实际 err=%v", bad, err)
		}
		if sqliteErr := ValidateDialectCompatibility(DialectSQLite, bad); sqliteErr != nil {
			t.Fatalf("SQLite 方言不应误拦：%v", sqliteErr)
		}
	}

	// 合法标准布尔表达式必须放行。
	mustAllow := []string{
		"SELECT id FROM accounts WHERE COALESCE(accounts.sync_balance_unavailable, FALSE) = FALSE",
		"UPDATE accounts SET sync_balance_unavailable = TRUE WHERE id = ?",
		"SELECT CASE WHEN vram_used_observed THEN 1 ELSE 0 END FROM pool_nodes",
		"SELECT id FROM training_jobs WHERE sample_available IS TRUE",
		"SELECT 'sync_balance_unavailable = 0' AS note FROM accounts",
	}
	for _, okSQL := range mustAllow {
		if err := ValidateDialectCompatibility(DialectPostgres, okSQL); err != nil {
			t.Fatalf("合法 PostgreSQL 布尔表达式被误拦：%s，err=%v", okSQL, err)
		}
	}

	// 在真实 SQLite 迁移库上执行 core.AccountBalanceReportedSQL 验证行为一致。
	ctx := context.Background()
	st, err := Open(ctx, filepath.Join(t.TempDir(), "bug01.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	const ts = "2026-12-26T00:00:00Z"
	if _, err := st.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, sync_balance_unavailable, created_at, updated_at) VALUES
		('acc-ok', '正常已上报', 'ok@example.invalid', FALSE, ?, ?),
		('acc-unavail', '余额同步不可用', 'unavail@example.invalid', TRUE, ?, ?)`,
		ts, ts, ts, ts,
	); err != nil {
		t.Fatal(err)
	}
	rows, err := st.Reader().QueryContext(ctx, query)
	if err != nil {
		t.Fatalf("在 SQLite 执行 AccountBalanceReportedSQL 失败: %v", err)
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if len(ids) != 1 || ids[0] != "acc-ok" {
		t.Fatalf("AccountBalanceReportedSQL 过滤结果不符：got=%v want=[acc-ok]", ids)
	}
}

// TestS84Bug08StoreRebindAndDriverNoDoubleRewrite 验证 BUG-08：
// 防止 Store.Rebind 与驱动层 rebindingConn 重复改写破坏 ?? 字面量问号运算符。
func TestS84Bug08StoreRebindAndDriverNoDoubleRewrite(t *testing.T) {
	// 1. 已启用驱动自动改写的 Store（由 OpenPostgresWithOptions 构造）上，Store.Rebind 必须透传，
	//    经驱动边界 rebindDriverQuery 后仅执行一次改写，保留 JSONB ? 运算符。
	autoStore := &Store{Dialect: DialectPostgres, driverAutoRebind: true}

	rawParamSQL := `SELECT data ?? 'k' FROM accounts WHERE id = ?`
	afterStoreRebind := autoStore.Rebind(rawParamSQL)
	if afterStoreRebind != rawParamSQL {
		t.Fatalf("已启用驱动自动改写的 Store.Rebind 应原样透传避免二次改写，实际=%q", afterStoreRebind)
	}
	if got := rebindDriverQuery(afterStoreRebind); got != `SELECT data ? 'k' FROM accounts WHERE id = $1` {
		t.Fatalf("驱动层单次改写结果异常：got=%q", got)
	}

	// 零参含 ?? 语句同样必须安全保留字面量 ?。
	rawZeroArg := `SELECT data ?? 'k' FROM accounts`
	if got := rebindDriverQuery(autoStore.Rebind(rawZeroArg)); got != `SELECT data ? 'k' FROM accounts` {
		t.Fatalf("零参 ?? 查询经 Store.Rebind + 驱动层后结果异常：got=%q", got)
	}

	// 2. 即使调用方误对含参查询手工预调用了 RebindQuery，驱动层检测到顶层已有 $1 也绝不二次破坏 ?。
	prebound := RebindQuery(DialectPostgres, rawParamSQL)
	if prebound != `SELECT data ? 'k' FROM accounts WHERE id = $1` {
		t.Fatalf("预改写基线不符：got=%q", prebound)
	}
	if got := rebindDriverQuery(prebound); got != `SELECT data ? 'k' FROM accounts WHERE id = $1` {
		t.Fatalf("驱动层对已含 $1 的语句二次改写破坏了字面量 ?：got=%q", got)
	}

	// 3. 字符串、注释、美元引用与标识符内的 $1 不应误触发跳过改写。
	cases := []struct {
		name string
		sql  string
		want string
	}{
		{
			name: "单引号字符串内含$1",
			sql:  `SELECT '$1', data ?? 'k' FROM t WHERE id = ?`,
			want: `SELECT '$1', data ? 'k' FROM t WHERE id = $1`,
		},
		{
			name: "美元引用内含$1",
			sql:  `SELECT $$price $1$$, data ?? 'k' FROM t WHERE id = ?`,
			want: `SELECT $$price $1$$, data ? 'k' FROM t WHERE id = $1`,
		},
		{
			name: "块注释内含$1",
			sql:  `/* $1 */ SELECT data ?? 'k' FROM t WHERE id = ?`,
			want: `/* $1 */ SELECT data ? 'k' FROM t WHERE id = $1`,
		},
		{
			name: "标识符内含$1",
			sql:  `SELECT col$1 FROM t WHERE id = ?`,
			want: `SELECT col$1 FROM t WHERE id = $1`,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := rebindDriverQuery(tc.sql); got != tc.want {
				t.Fatalf("rebindDriverQuery 结果不符:\ngot =%s\nwant=%s", got, tc.want)
			}
		})
	}
}

// TestS84Opt01AndOpt03Migration0052IndexesExplainAndDownUp 验证 OPT-01 与 OPT-03：
// 1. 0052 前向与回退脚本均通过 PostgreSQL 方言守卫；
// 2. gateway_image_job_receipts 终态裁剪查询命中部分覆盖索引 idx_gateway_image_job_receipts_terminal 且无 TEMP B-TREE；
// 3. 4 个完全前缀冗余索引已被清理，其对应更宽复合索引完好；
// 4. DownTo(51) 可完整还原旧索引并清除新索引，重升至 52 幂等无损。
func TestS84Opt01AndOpt03Migration0052IndexesExplainAndDownUp(t *testing.T) {
	ctx := context.Background()

	up52, down52 := splitGooseUpDown(t, "migrations/0052_s84_receipt_and_index_optimization.sql")
	if err := ValidateDialectCompatibility(DialectPostgres, up52); err != nil {
		t.Fatalf("0052 Up 未通过 PostgreSQL 方言守卫: %v", err)
	}
	if err := ValidateDialectCompatibility(DialectPostgres, down52); err != nil {
		t.Fatalf("0052 Down 未通过 PostgreSQL 方言守卫: %v", err)
	}

	st, err := Open(ctx, filepath.Join(t.TempDir(), "s84_0052.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	hasIndex := func(name string) bool {
		t.Helper()
		var cnt int
		if qErr := st.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM sqlite_master WHERE type='index' AND name=?`, name).Scan(&cnt); qErr != nil {
			t.Fatal(qErr)
		}
		return cnt == 1
	}

	// 新建的 2 个优化索引必须存在。
	for _, idx := range []string{
		"idx_gateway_image_job_receipts_terminal",
		"idx_colab_public_runtime_links_account_runtime",
	} {
		if !hasIndex(idx) {
			t.Fatalf("0052 升级后缺少预期索引 %s", idx)
		}
	}

	// 4 个冗余前缀索引必须已清理，其宽复合替代索引必须保留。
	droppedRedundant := []string{
		"idx_audit_logs_action",
		"idx_audit_logs_created",
		"idx_ledger_account",
		"idx_pool_nodes_account",
	}
	for _, idx := range droppedRedundant {
		if hasIndex(idx) {
			t.Fatalf("0052 升级后冗余前缀索引 %s 仍存在", idx)
		}
	}
	for _, kept := range []string{
		"idx_audit_logs_action_status_created",
		"idx_audit_logs_created_status",
		"idx_ledger_account_mode_created",
		"idx_pool_nodes_account_endpoint",
	} {
		if !hasIndex(kept) {
			t.Fatalf("替代复合索引 %s 意外丢失", kept)
		}
	}

	// 注入 500 条生图回执数据与统计信息，验证定时裁剪查询零回表且零临时排序树。
	tx, err := st.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	statuses := []string{"completed", "failed", "cancelled", "queued", "running"}
	for i := 0; i < 500; i++ {
		ts := fmt.Sprintf("2026-12-26T%02d:%02d:%02dZ", (i/3600)%24, (i/60)%60, i%60)
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO gateway_image_job_receipts
			(id, key_id, model, mode, status, node_id, delivery, cached, error_code, created_at, updated_at)
			VALUES (?, 'k1', 'flux', 'live', ?, '', 'file_url', 0, '', ?, ?)`,
			fmt.Sprintf("img-%04d", i), statuses[i%len(statuses)], ts, ts,
		); err != nil {
			_ = tx.Rollback()
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx, `ANALYZE`); err != nil {
		t.Fatal(err)
	}

	explain := func(q string) string {
		t.Helper()
		rows, qErr := st.SQL.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q)
		if qErr != nil {
			t.Fatalf("EXPLAIN 失败 (%s): %v", q, qErr)
		}
		defer rows.Close()
		var parts []string
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if scanErr := rows.Scan(&id, &parent, &notused, &detail); scanErr != nil {
				t.Fatal(scanErr)
			}
			parts = append(parts, detail)
		}
		return strings.Join(parts, " | ")
	}

	planCap := explain(`SELECT id FROM gateway_image_job_receipts WHERE status IN ('completed', 'failed', 'cancelled') ORDER BY updated_at DESC, id DESC LIMIT 5000`)
	if !strings.Contains(planCap, "COVERING INDEX idx_gateway_image_job_receipts_terminal") || strings.Contains(planCap, "TEMP B-TREE") {
		t.Fatalf("OPT-01 终态数量裁剪查询应命中部分覆盖索引且无 TEMP B-TREE，实际计划: %s", planCap)
	}

	planAge := explain(`SELECT id FROM gateway_image_job_receipts WHERE status IN ('completed', 'failed', 'cancelled') AND updated_at < '2026-12-20T00:00:00Z'`)
	if !strings.Contains(planAge, "SEARCH gateway_image_job_receipts USING") || strings.Contains(planAge, "TEMP B-TREE") {
		t.Fatalf("OPT-01 终态时间裁剪查询应走索引范围检索且无 TEMP B-TREE，实际计划: %s", planAge)
	}

	planRuntime := explain(`SELECT account_id FROM colab_public_runtime_links WHERE account_id = 'acc-1' AND runtime_id = 'rt-1'`)
	if !strings.Contains(planRuntime, "idx_colab_public_runtime_links_account_runtime") {
		t.Fatalf("0052 公开运行时映射查询应命中 idx_colab_public_runtime_links_account_runtime，实际计划: %s", planRuntime)
	}

	// 验证 DownTo(51) 与重升至 52 完全可逆幂等。
	files, err := fs.Sub(embeddedMigrations, "migrations")
	if err != nil {
		t.Fatal(err)
	}
	p, err := goose.NewProvider(goose.DialectSQLite3, st.SQL, files, goose.WithDisableGlobalRegistry(true))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.DownTo(ctx, 51); err != nil {
		t.Fatalf("0052 DownTo(51) 失败: %v", err)
	}
	if hasIndex("idx_gateway_image_job_receipts_terminal") || hasIndex("idx_colab_public_runtime_links_account_runtime") {
		t.Fatal("0052 回退后新建索引未删除")
	}
	for _, idx := range droppedRedundant {
		if !hasIndex(idx) {
			t.Fatalf("0052 回退后原基线索引 %s 未恢复", idx)
		}
	}
	if _, err := p.Up(ctx); err != nil {
		t.Fatalf("0052 重升失败: %v", err)
	}
	if !hasIndex("idx_gateway_image_job_receipts_terminal") {
		t.Fatal("0052 重升后缺失 idx_gateway_image_job_receipts_terminal")
	}
	for _, idx := range droppedRedundant {
		if hasIndex(idx) {
			t.Fatalf("0052 重升后冗余索引 %s 仍残留", idx)
		}
	}
}
