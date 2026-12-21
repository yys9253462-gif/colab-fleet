// 本文件为第 7 轮收官专项单测：覆盖账本微余额续航、CSV 超 50 条全量导出、审计模糊搜索转义、预检排除非活跃号与缓存秒级失效。
package ledger

import (
	"bytes"
	"context"
	"encoding/csv"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestR7LedgerTinyBalanceCSVOver50AndLikeEscape 验证微余额防抹零、CSV 导出 >50 条不截断及审计 LIKE 通配符转义。
func TestR7LedgerTinyBalanceCSVOver50AndLikeEscape(t *testing.T) {
	// 使用实际余额查询核对 PostgreSQL 方言，包括所有派生表的别名。
	for _, filtered := range []bool{false, true} {
		if err := db.ValidateDialectCompatibility(db.DialectPostgres, accountBalanceQuery(filtered)); err != nil {
			t.Fatalf("余额查询不兼容 PostgreSQL：%v", err)
		}
	}

	env := newLedgerTestEnv(t)
	ctx := context.Background()
	fixedNow := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })
	nowISO := fixedNow.Format("2006-01-02T15:04:05Z")

	// 1. 微余额 0.001 CU 挂卡 6.5 CU/h：不得因提前 round2 抹零成 0 或把续航算成 0；同时验证负燃速节点不干扰汇总
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-r7-tiny', '微额号', 'tiny@example.invalid', 'pro', 'compute', 'active', '', 0.001, 0.001, ?, ?)
	`, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入微额账号失败：%v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at) VALUES
			('n-r7-pos', '计费卡', 'colab', 'acc-r7-tiny', 'L4-24GB', 6.5, 'running', 'live', ?, ?, ?),
			('n-r7-neg', '异常零卡', 'colab', 'acc-r7-tiny', 'T4-16GB', -2.0, 'running', 'live', ?, ?, ?)
	`, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试节点失败：%v", err)
	}

	sum, err := env.svc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatalf("获取账本汇总失败：%v", err)
	}
	if sum.TotalCUBalance != 0.001 || sum.DispatchableCURemaining != 0.001 {
		t.Fatalf("账本汇总微余额不得被抹零，期望 0.001，实际 total=%.6f dispatchable=%.6f", sum.TotalCUBalance, sum.DispatchableCURemaining)
	}
	if sum.ActiveBurnRatePerHour != 6.5 {
		t.Fatalf("活跃燃速查询必须过滤 cu_per_hour > 0，期望 6.5，实际=%.4f", sum.ActiveBurnRatePerHour)
	}
	if sum.EstimatedRunwayHours == nil || *sum.EstimatedRunwayHours <= 0 {
		t.Fatalf("0.001 CU 有效微余额的预计续航不得为 0，实际=%+v", sum.EstimatedRunwayHours)
	}

	// 2. 插入 120 条账单记录：验证公开分页传超限 5000 仍受控回落 50，而 ExportRecordsCSV 完整导出全部 120 条（绝不截断成 50 条！）
	for i := 0; i < 120; i++ {
		ts := fixedNow.Add(-time.Duration(i) * time.Minute).Format("2006-01-02T15:04:05Z")
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES (?, 'acc-r7-tiny', '微额号', 'L4-24GB', 10.0, 1.0, 0.0, 'live', '导出测试', ?)
		`, fmt.Sprintf("led-r7-%03d", i), ts); err != nil {
			t.Fatalf("写入批量账单流水失败：%v", err)
		}
	}

	paged, total, err := env.svc.ListRecords(ctx, "live", "", "", 30, 5000, 0)
	if err != nil {
		t.Fatalf("查询分页流水失败：%v", err)
	}
	if total != 120 || len(paged) != 50 {
		t.Fatalf("公开分页超上限 500 应回落 50，实际 total=%d len=%d", total, len(paged))
	}

	csvBytes, _, err := env.svc.ExportRecordsCSV(ctx, "live", "", "", 30)
	if err != nil {
		t.Fatalf("导出账单 CSV 失败：%v", err)
	}
	cleanCSV := bytes.TrimPrefix(csvBytes, []byte{0xEF, 0xBB, 0xBF})
	rows, err := csv.NewReader(bytes.NewReader(cleanCSV)).ReadAll()
	if err != nil {
		t.Fatalf("解析导出的 CSV 失败：%v", err)
	}
	if len(rows) != 121 {
		t.Fatalf("CSV 导出应包含 1 行表头 + 120 行流水 = 121 行（不得被截断成 51 行），实际=%d", len(rows))
	}

	// 3. 审计日志模糊搜索转义 '_' 与 '%'
	_, _ = env.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at) VALUES
			('aud-r7-1', 'admin', 'account.batch_add', 'a1', 'ok', '新增批次', '{}', ?),
			('aud-r7-2', 'admin', 'account.batchXadd', 'a1', 'ok', '干扰项', '{}', ?),
			('aud-r7-3', 'admin', 'rate.100%_check', 'a1', 'ok', '含百分号动作', '{}', ?)
	`, nowISO, nowISO, nowISO)

	underLogs, underTotal, err := env.svc.ListAuditLogs(ctx, "batch_add", "", "", 7, 50, 0)
	if err != nil || underTotal != 1 || len(underLogs) != 1 || underLogs[0].Action != "account.batch_add" {
		t.Fatalf("下划线必须按字面转义，不应误匹配 batchXadd：err=%v total=%d logs=%+v", err, underTotal, underLogs)
	}
	pctLogs, pctTotal, err := env.svc.ListAuditLogs(ctx, "100%", "", "", 7, 50, 0)
	if err != nil || pctTotal != 1 || len(pctLogs) != 1 || pctLogs[0].Action != "rate.100%_check" {
		t.Fatalf("百分号必须按字面转义，不应拖出全表：err=%v total=%d logs=%+v", err, pctTotal, pctLogs)
	}
}

// TestR7PreflightExcludesInactiveAccountsAndInvalidatesCacheImmediately 验证预检 14 天临期严格排除暂停/冻结/未上报账号，且清理缓存后秒级生效。
func TestR7PreflightExcludesInactiveAccountsAndInvalidatesCacheImmediately(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	// 使用真实当前时钟（不设 customNow）以真实命中 5 秒微缓存并验证 InvalidatePreflightCache 秒级失效！
	now := time.Now().UTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	soonExp := now.AddDate(0, 0, 5).Format("2006-01-02T15:04:05Z")
	farExp := now.AddDate(0, 0, 60).Format("2006-01-02T15:04:05Z")

	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, cu_balance, cu_total_granted, created_at, updated_at) VALUES
			('acc-pf-active', '活跃号', 'pfa@example.invalid', 'pro', 'compute', 'active', '', 10.0, 10.0, ?, ?),
			('acc-pf-paused', '暂停号', 'pfp@example.invalid', 'pro', 'compute', 'paused', '', 40.0, 40.0, ?, ?),
			('acc-pf-frozen', '冻结号', 'pff@example.invalid', 'pro', 'compute', 'frozen', '', 30.0, 30.0, ?, ?),
			('acc-pf-unsynced', '未上报号', 'pfu@example.invalid', 'pro', 'compute', 'active', 'env-pf-unsynced', 25.0, 25.0, ?, ?)
	`, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入预检账号失败：%v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, expires_at, result_status, account_id, balance_synced)
		VALUES ('env-pf-unsynced', '未上报号', ?, 'registered', 'acc-pf-unsynced', 0)
	`, farExp)
	if err != nil {
		t.Fatalf("插入未上报 CLI 环境失败：%v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed) VALUES
			('b-pf-act', 'acc-pf-active', 10.0, 10.0, ?, ?, '活跃临期', 1),
			('b-pf-pau', 'acc-pf-paused', 40.0, 40.0, ?, ?, '暂停号临期应忽略', 1),
			('b-pf-frz', 'acc-pf-frozen', 30.0, 30.0, ?, ?, '冻结号临期应忽略', 1),
			('b-pf-uns', 'acc-pf-unsynced', 25.0, 25.0, ?, ?, '未上报号临期应忽略', 1)
	`, nowISO, soonExp, nowISO, soonExp, nowISO, soonExp, nowISO, soonExp)
	if err != nil {
		t.Fatalf("插入临期测试批次失败：%v", err)
	}

	// 1. 首次查询应仅统计活跃且余额已公开账号（10 CU / 1 账号），绝不把暂停/冻结/未上报号混入
	r1, err := env.svc.GetPreflight(ctx)
	if err != nil {
		t.Fatalf("首次预检失败：%v", err)
	}
	if r1.ExpiringSoonCU != 10.0 || r1.ExpiringAccountsCount != 1 {
		t.Fatalf("预检 14 天临期预警必须排除暂停/冻结/未上报账号，期望 (10.0, 1)，实际=(%.4f, %d)",
			r1.ExpiringSoonCU, r1.ExpiringAccountsCount)
	}

	// 2. 删除活跃账号临期批次并立刻调用 InvalidatePreflightCache()，验证 1ms 内重查立即反映 0（不等 5 秒过期）
	if _, err := env.store.SQL.ExecContext(ctx, `DELETE FROM cu_batches WHERE id = 'b-pf-act'`); err != nil {
		t.Fatalf("删除临期测试批次失败：%v", err)
	}
	env.svc.InvalidatePreflightCache()

	r2, err := env.svc.GetPreflight(ctx)
	if err != nil {
		t.Fatalf("失效后二次预检失败：%v", err)
	}
	if r2.ExpiringSoonCU != 0 || r2.ExpiringAccountsCount != 0 {
		t.Fatalf("调用 InvalidatePreflightCache 后应立即返回 0 临期，实际=(%.4f, %d)",
			r2.ExpiringSoonCU, r2.ExpiringAccountsCount)
	}
	if strings.Contains(fmt.Sprintf("%+v", r2.Checks), "存在 1 个账号") {
		t.Fatalf("临期清零后体检明细不应再显示旧临期告警：%+v", r2.Checks)
	}
}
