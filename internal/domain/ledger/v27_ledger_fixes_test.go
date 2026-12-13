// 本文件针对 v2.2.27 审计修复项（P1-32/P1-33 及自定义配方备份恢复校验 P2 项）提供真实行为单元测试。
package ledger

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestV27PruneRecordsProtectsSettlementAndOffsetWithInclusiveBoundary 验证 PruneRecords 在 >= 72 小时完整结算窗内同时保护估算、冲回、官方同步实扣与余额校准流水。
func TestV27PruneRecordsProtectsSettlementAndOffsetWithInclusiveBoundary(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })

	iso := func(d time.Duration) string { return fixedNow.Add(-d).Format("2006-01-02T15:04:05Z") }
	spaceISO := func(d time.Duration) string { return fixedNow.Add(-d).Format("2006-01-02 15:04:05") }

	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-p32', '结算号', 'p32@example.invalid', 'pro', 'compute', 'active', 100.0, 100.0, ?, ?)`, iso(0), iso(0)); err != nil {
		t.Fatal(err)
	}

	// 构造恰好压在 72 小时边界（含标准格式与旧空格格式）、窗口内以及窗口外 1 秒的各类流水。
	records := []struct {
		id, mode, note, createdAt string
		cu, adj                   float64
		shouldKeep                bool
	}{
		{"keep-est-exact-boundary", "live", liveSettlementNotePrefix + "补记：边界卡", iso(72 * time.Hour), 3.5, 0, true},
		{"keep-offset-exact-space", "live", liveSettlementOffsetNotePrefix + "：空格边界冲回", spaceISO(72 * time.Hour), -3.5, 0, true},
		{"keep-sync-exact-boundary", "live", liveBalanceSyncNotePrefix + "：边界实扣", iso(72 * time.Hour), 2.2, 0, true},
		{"keep-est-recent", "live", liveSettlementNotePrefix + "尾差补记：近期", iso(2 * time.Hour), 1.0, 0, true},
		{"keep-offset-recent", "live", liveSettlementOffsetNotePrefix + "：近期冲回", iso(1 * time.Hour), -1.0, 0, true},
		{"keep-adj-exact-boundary", "live", "官方核减", iso(72 * time.Hour), 0, -4.0, true},
		{"drop-est-outside-1s", "live", liveSettlementNotePrefix + "补记：过窗1秒", iso(72*time.Hour + time.Second), 2.0, 0, false},
		{"drop-offset-outside-1s", "live", liveSettlementOffsetNotePrefix + "：过窗1秒", iso(72*time.Hour + time.Second), -2.0, 0, false},
		{"drop-normal-recent", "live", "普通历史流水", iso(time.Hour), 1.5, 0, false},
		{"drop-sim-est-recent", "simulation", liveSettlementNotePrefix + "补记：演练", iso(time.Hour), 5.0, 0, false},
	}
	for _, r := range records {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES (?, 'acc-p32', '结算号', 'L4', 30, ?, ?, ?, ?, ?)`,
			r.id, r.cu, r.adj, r.mode, r.note, r.createdAt,
		); err != nil {
			t.Fatalf("插入测试流水 %s 失败: %v", r.id, err)
		}
	}

	deleted, err := env.svc.PruneRecords(ctx, 0, "", "tester")
	if err != nil {
		t.Fatalf("执行清理失败: %v", err)
	}
	if deleted != 4 {
		t.Fatalf("预期删除 4 条非保护流水，实际删除 %d 条", deleted)
	}
	for _, r := range records {
		var count int
		if err := env.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM ledger_records WHERE id = ?`, r.id).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if r.shouldKeep && count != 1 {
			t.Errorf("受 72 小时结算窗保护的记录 %s 被误删", r.id)
		}
		if !r.shouldKeep && count != 0 {
			t.Errorf("应被清理的记录 %s 仍残留", r.id)
		}
	}
}

// readTxSpyConnector 拦截只读事务的开启，验证 GetSummary 确实将多条聚合查询包裹在只读快照事务中。
type readTxSpyConnector struct {
	base        driver.Driver
	dsn         string
	readTxCount *atomic.Int32
}

func (c readTxSpyConnector) Driver() driver.Driver { return c.base }

func (c readTxSpyConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &readTxSpyConn{Conn: conn, readTxCount: c.readTxCount}, nil
}

type readTxSpyConn struct {
	driver.Conn
	readTxCount *atomic.Int32
}

func (c *readTxSpyConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts.ReadOnly {
		c.readTxCount.Add(1)
	}
	if bt, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bt.BeginTx(ctx, opts)
	}
	return c.Conn.Begin()
}

// TestV27GetSummaryConsistentSnapshotByGPUMergeUTCBoundaryAndSimRunway 验证 GetSummary 的只读快照事务、冲回归并防空卡型负值污染、统一 UTC 时间边界与演练续航隔离。
func TestV27GetSummaryConsistentSnapshotByGPUMergeUTCBoundaryAndSimRunway(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	fixedNow := time.Date(2027, 3, 1, 20, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })
	nowISO := fixedNow.Format("2006-01-02T15:04:05Z")

	// 插入真实账号（100 CU）以及 live 和 simulation 各一张 10 CU/h 的运行中计费卡。
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-a', '账号甲', 'a@example.invalid', 'pro', 'compute', 'active', 100.0, 100.0, ?, ?),
		       ('acc-b', '账号乙', 'b@example.invalid', 'pro', 'compute', 'active', 0.0, 0.0, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at) VALUES
		('node-live', '实机卡', 'colab', 'acc-a', 'L4-24GB', 10.0, 'running', 'live', ?, ?, ?),
		('node-sim', '演练卡', 'colab', 'acc-a', 'L4-24GB', 10.0, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	// 插入涵盖冲回归并、孤立空卡型冲回、正常未关联显卡正耗与混合格式 UTC 边界的流水。
	for _, r := range []struct {
		id, acc, alias, gpu, mode, note, ts string
		cu                                  float64
	}{
		{"a-est", "acc-a", "账号甲", "L4-24GB", "live", liveSettlementNotePrefix + "补记：实机卡", "2027-03-01 00:00:00.500+00:00", 5.0},
		{"a-off", "acc-a", "账号甲", "", "live", liveSettlementOffsetNotePrefix + "：余额同步冲回", "2027-03-01T01:00:00Z", -5.0},
		{"a-sync", "acc-a", "账号甲", "L4-24GB", "live", liveBalanceSyncNotePrefix + "：官方实扣", "2027-03-01T02:00:00.250Z", 4.8},
		{"b-t4", "acc-b", "账号乙", "T4-16GB", "live", "正常消耗", "2027-03-01T03:00:00Z", 3.0},
		{"b-orphan-off", "acc-b", "账号乙", "", "live", liveSettlementOffsetNotePrefix + "：无对应估算的孤立冲回", "2027-03-01T04:00:00Z", -2.5},
		{"c-unassigned", "acc-b", "账号乙", "", "live", "未关联显卡的正向实扣", "2027-03-01T05:00:00Z", 0.5},
		{"next-day-space", "acc-a", "账号甲", "H100-80GB", "live", "明日记录不得入窗", "2027-03-02 00:00:00", 99.0},
	} {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES (?, ?, ?, ?, 15, ?, 0, ?, ?, ?)`,
			r.id, r.acc, r.alias, r.gpu, r.cu, r.mode, r.note, r.ts,
		); err != nil {
			t.Fatal(err)
		}
	}

	// 拦截 ReadSQL 以验证 GetSummary 开启了只读事务快照。
	var readTxCount atomic.Int32
	baseRead := env.store.ReadSQL
	spyRead := sql.OpenDB(readTxSpyConnector{base: env.store.SQL.Driver(), dsn: env.store.DSN, readTxCount: &readTxCount})
	t.Cleanup(func() {
		env.store.ReadSQL = baseRead
		_ = spyRead.Close()
	})
	env.store.ReadSQL = spyRead

	liveSum, err := env.svc.GetSummary(ctx, "live", 1)
	if err != nil {
		t.Fatalf("查询 live 账单汇总失败: %v", err)
	}
	if readTxCount.Load() != 1 {
		t.Fatalf("GetSummary 必须在单个只读快照事务内执行全部聚合查询，实际开启只读事务 %d 次", readTxCount.Load())
	}
	// 验证统一 UTC 边界：2027-03-02 00:00:00 不得计入今日窗口，2027-03-01 00:00:00.500+00:00 计入窗口。
	wantWindow := RoundFloat(5.0-5.0+4.8+3.0-2.5+0.5, 4)
	if liveSum.WindowConsumedCU != wantWindow || liveSum.TodayConsumedCU != wantWindow {
		t.Fatalf("UTC 窗口统计不符：window=%.4f today=%.4f want=%.4f", liveSum.WindowConsumedCU, liveSum.TodayConsumedCU, wantWindow)
	}
	// 验证 ByGPU 归并了账号甲的 L4 冲回（5.0 - 5.0 + 4.8 = 4.8）、过滤了账号乙的孤立空卡型负冲回、保留正常未关联正消耗（0.5）。
	gotGPU := make(map[string]float64, len(liveSum.ByGPU))
	for _, g := range liveSum.ByGPU {
		if g.GPUType == "" && g.ConsumedCU < 0 {
			t.Fatalf("ByGPU 出现空卡型负数污染: %+v", g)
		}
		gotGPU[g.GPUType] = g.ConsumedCU
	}
	if gotGPU["L4-24GB"] != 4.8 || gotGPU["T4-16GB"] != 3.0 || gotGPU[""] != 0.5 || len(gotGPU) != 3 {
		t.Fatalf("ByGPU 归并与过滤结果异常: %+v", gotGPU)
	}
	// 实机模式应正常基于真实可调度余额 100 / 10 = 10.0h 计算续航。
	if liveSum.EstimatedRunwayHours == nil || *liveSum.EstimatedRunwayHours != 10.0 {
		t.Fatalf("live 模式预计续航应为 10.0h，实际=%+v", liveSum.EstimatedRunwayHours)
	}

	// 演练模式存在 10 CU/h 演练燃速，但绝不得混用真实账号 100 CU 余额折算虚拟续航。
	simSum, err := env.svc.GetSummary(ctx, "simulation", 1)
	if err != nil {
		t.Fatalf("查询 simulation 账单汇总失败: %v", err)
	}
	if simSum.ActiveBurnRatePerHour != 10.0 {
		t.Fatalf("演练模式燃速应为 10.0，实际=%.4f", simSum.ActiveBurnRatePerHour)
	}
	if simSum.EstimatedRunwayHours != nil {
		t.Fatalf("演练模式不得混用真实账号余额计算预计续航，实际返回=%.4f", *simSum.EstimatedRunwayHours)
	}
}

// TestV27BackupCustomRecipeValidatesSourceURLAndWorkflow 验证脱敏备份恢复与导出对自定义配方 SourceURL 与 workflow_json 的严格校验。
func TestV27BackupCustomRecipeValidatesSourceURLAndWorkflow(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	invalidRecipes := []struct {
		name   string
		recipe BackupCustomRecipeItem
	}{
		{
			name: "非法 javascript 协议来源链接",
			recipe: BackupCustomRecipeItem{
				ID: "custom-xss", Name: "异常链接配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				SourceURL: "javascript:alert(1)",
			},
		},
		{
			name: "内嵌账号密码来源链接",
			recipe: BackupCustomRecipeItem{
				ID: "custom-cred-url", Name: "含密链接配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				SourceURL: "https://user:secret-pass@example.invalid/repo",
			},
		},
		{
			name: "端口越界的工作流",
			recipe: BackupCustomRecipeItem{
				ID: "custom-bad-port", Name: "越界端口配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				Workflow: map[string]any{"port": 70000},
			},
		},
		{
			name: "端口非整数的工作流",
			recipe: BackupCustomRecipeItem{
				ID: "custom-float-port", Name: "小数端口配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				Workflow: map[string]any{"service_port": 8080.5},
			},
		},
		{
			name: "启动命令含 NUL 控制字符",
			recipe: BackupCustomRecipeItem{
				ID: "custom-bad-cmd", Name: "非法命令配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				Workflow: map[string]any{"start_command": "python3 app.py\x00--evil"},
			},
		},
		{
			name: "健康检查路径含换行注入",
			recipe: BackupCustomRecipeItem{
				ID: "custom-bad-health", Name: "非法健康路径", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				Workflow: map[string]any{"health_path": "/health\r\nX-Injected: 1"},
			},
		},
		{
			name: "语音转写配方缺少启动命令",
			recipe: BackupCustomRecipeItem{
				ID: "custom-audio-nocmd", Name: "缺命令语音配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				Workflow: map[string]any{"gateway_protocol": "audio-transcriptions", "port": 8090},
			},
		},
		{
			name: "超大工作流体积超过 256 KiB",
			recipe: BackupCustomRecipeItem{
				ID: "custom-oversize", Name: "超大工作流", EstimatedVRAMGB: 8, EstimatedDiskGB: 16,
				Workflow: map[string]any{"start_command": strings.Repeat("a", 260*1024)},
			},
		},
	}

	for _, tc := range invalidRecipes {
		t.Run(tc.name, func(t *testing.T) {
			snap := RedactedBackupSnapshot{
				Redacted:      true,
				Settings:      &BackupSettingsSection{SiteTitle: "非法快照不应写入标题"},
				CustomRecipes: []BackupCustomRecipeItem{tc.recipe},
			}
			if _, err := env.svc.RestoreBackup(ctx, snap, "tester"); !errors.Is(err, ErrInvalidLedgerInput) {
				t.Fatalf("%s 应被预校验拦截返回 ErrInvalidLedgerInput，实际=%v", tc.name, err)
			}
		})
	}
	settings, err := env.svc.GetSettings(ctx)
	if err != nil || settings.SiteTitle == "非法快照不应写入标题" {
		t.Fatalf("非法配方被拒后不应产生部分落库副作用，当前标题=%q err=%v", settings.SiteTitle, err)
	}

	// 验证合法 SourceURL 与工作流正常恢复，并将 CRLF 启动命令规范为 LF。
	validSnap := RedactedBackupSnapshot{
		Redacted: true,
		CustomRecipes: []BackupCustomRecipeItem{{
			ID:              "custom-ok-1",
			Name:            "合法自定义语音配方",
			Category:        "audio",
			EstimatedVRAMGB: 12,
			EstimatedDiskGB: 24,
			SourceURL:       "https://huggingface.co/example/demo-asr",
			Workflow: map[string]any{
				"gateway_protocol": "audio-transcriptions",
				"port":             8090,
				"health_path":      "/health",
				"start_command":    "echo start\r\npython3 server.py",
			},
		}},
	}
	res, err := env.svc.RestoreBackup(ctx, validSnap, "tester")
	if err != nil || !res.OK || res.RestoredRecipesCount != 1 {
		t.Fatalf("合法自定义配方恢复失败: res=%+v err=%v", res, err)
	}
	var storedWF string
	if err := env.store.Reader().QueryRowContext(ctx, `SELECT workflow_json FROM recipes WHERE id = 'custom-ok-1'`).Scan(&storedWF); err != nil {
		t.Fatal(err)
	}
	var wfObj map[string]any
	if err := json.Unmarshal([]byte(storedWF), &wfObj); err != nil {
		t.Fatal(err)
	}
	if gotCmd, _ := wfObj["start_command"].(string); gotCmd != "echo start\npython3 server.py" {
		t.Fatalf("恢复后 start_command 应规范化为 LF 换行，实际=%q", gotCmd)
	}

	// 验证导出同样跳过库里存量的非法 SourceURL 行且不泄露恶意原文。
	const secretMarker = "https://leak-user:leak-pass@evil.invalid/path"
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, source_url, workflow_json, extracted_params_json, created_at, updated_at)
		VALUES ('bad-src-in-db', '坏来源行', 'custom', '', 0, 8, 16, ?, '{}', '[]', '', '')`, secretMarker); err != nil {
		t.Fatal(err)
	}
	rec := env.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("导出快照失败 HTTP %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), secretMarker) {
		t.Fatal("导出快照或警告中泄露了非法来源链接原文")
	}
	var exported RedactedBackupSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &exported); err != nil {
		t.Fatal(err)
	}
	if len(exported.Warnings) == 0 || !strings.Contains(exported.Warnings[0], "bad-src-in-db") {
		t.Fatalf("导出快照应对非法来源链接生成跳过警告，实际=%v", exported.Warnings)
	}
}
