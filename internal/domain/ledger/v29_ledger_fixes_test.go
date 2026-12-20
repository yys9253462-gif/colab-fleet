// 本文件集中验证 v2.2.29 算力账本、备份恢复、系统设置、体检与告警全部 P1/P2 修复项的真实行为回归。
package ledger

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestV29P18LegacyOffset72HourCapAndMixedNewOldOffsets 验证 P-18：
// 旧版无卡型冲回严守 72 小时回看上限（绝不误扣历史已完结估算），且新旧冲回混存时不重复扣减同一张卡。
func TestV29P18LegacyOffset72HourCapAndMixedNewOldOffsets(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	env.svc.SetNowFunc(func() time.Time { return time.Date(2026, 12, 14, 20, 0, 0, 0, time.UTC) })

	rows := []struct {
		id, acc, gpu, node, ts, note string
		cu                           float64
	}{
		// 账号 A：10 天前已完结的 A100 估算 + 今日孤立旧版无卡型冲回（相隔超 72h），绝不能误扣 10 天前的 A100。
		{"a-old-est", "acc-a", "A100-80GB", "n-old", "2026-12-04T10:00:00Z", "节点停机估算补记", 10.0},
		{"a-today-orphan", "acc-a", "", "", "2026-12-14T10:00:00Z", "停机估算冲回", -4.0},
		// 账号 B：近 72h 内两卡停机估算 + 一笔新版带卡型冲回（冲 T4）+ 一笔旧版空卡型冲回（只应扣 A100，不能二次扣 T4）。
		{"b-a100", "acc-b", "A100-80GB", "n-b1", "2026-12-14T11:00:00Z", "节点停机估算补记", 10.0},
		{"b-t4", "acc-b", "T4-16GB", "n-b2", "2026-12-14T11:05:00Z", "节点停机估算补记", 2.0},
		{"b-new-t4-off", "acc-b", "T4-16GB", "n-b2", "2026-12-14T11:10:00Z", "停机估算冲回（原流水 b-t4）", -2.0},
		{"b-legacy-off", "acc-b", "", "", "2026-12-14T11:15:00Z", "停机估算冲回", -3.0},
	}
	for _, r := range rows {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, account_alias, node_id, gpu_type, cu_consumed, mode, note, created_at)
			VALUES (?, ?, ?, ?, ?, ?, 'live', ?, ?)`,
			r.id, r.acc, r.acc, r.node, r.gpu, r.cu, r.note, r.ts,
		); err != nil {
			t.Fatal(err)
		}
	}

	sum, err := env.svc.GetSummary(ctx, "live", 30)
	if err != nil {
		t.Fatalf("查询汇总失败: %v", err)
	}
	gpuMap := map[string]float64{}
	for _, g := range sum.ByGPU {
		gpuMap[g.GPUType] = g.ConsumedCU
	}
	// A100-80GB：acc-a 保留完整 10.0（不受 10 天后孤立冲回污染）+ acc-b 10.0 - 3.0 = 7.0 => 合计 17.0；
	// T4-16GB：2.0 - 2.0 = 0（隐藏，不得再被旧版冲回扣为负数）。
	if len(gpuMap) != 1 || gpuMap["A100-80GB"] != 17.0 {
		t.Fatalf("多卡混合冲回与 72h 上限结果异常: got=%+v", gpuMap)
	}
}

// TestV29P19BackupManagedASRExemptionAndProtocolAlias 验证 P-19：
// 托管 ASR 配方允许空启动命令完成导出/恢复闭环，同时协议别名严格归一化防止绕过校验。
func TestV29P19BackupManagedASRExemptionAndProtocolAlias(t *testing.T) {
	src, dst := newLedgerTestEnv(t), newLedgerTestEnv(t)
	ctx := t.Context()

	managedCases := []struct {
		id string
		wf map[string]any
	}{
		{"asr-whisper", map[string]any{"gateway_protocol": "audio-transcriptions", "pipeline_kind": "whisper_asr", "port": 8090}},
		{"asr-sensevoice", map[string]any{"gateway_protocol": "openai-audio-transcriptions", "pipeline_kind": "sensevoice_asr", "port": 8091}},
		{"asr-cloned-builtin", map[string]any{"gateway_protocol": "asr", "source_recipe_id": "model-whisper-large-v3-turbo", "port": 8092}},
		{"asr-transformers", map[string]any{"gateway_protocol": "asr", "engine": "transformers-audio", "port": 8093}},
	}
	for _, tc := range managedCases {
		rawWF, _ := json.Marshal(tc.wf)
		if _, err := src.store.SQL.ExecContext(ctx, `
			INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, workflow_json, extracted_params_json, created_at, updated_at)
			VALUES (?, ?, 'audio', '托管转写', 0, 8, 16, ?, '[]', '', '')`,
			tc.id, "托管配方-"+tc.id, string(rawWF),
		); err != nil {
			t.Fatal(err)
		}
	}

	snap, err := src.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("导出托管 ASR 自定义配方失败: %v", err)
	}
	if len(snap.Warnings) != 0 || len(snap.CustomRecipes) != len(managedCases) {
		t.Fatalf("合法托管 ASR 配方不应被导出跳过或告警: count=%d warnings=%v", len(snap.CustomRecipes), snap.Warnings)
	}
	res, err := dst.svc.RestoreBackup(ctx, snap, "admin")
	if err != nil || res.RestoredRecipesCount != len(managedCases) {
		t.Fatalf("恢复托管 ASR 配方失败: res=%+v err=%v", res, err)
	}

	// 反向验证：非托管协议别名与显式启用 use_custom_start_command 时空启动命令必须被拦截。
	rejectedWorkflows := []struct {
		name string
		wf   map[string]any
	}{
		{"别名 asr 缺启动命令", map[string]any{"gateway_protocol": "asr", "port": 8090}},
		{"别名 openai-audio-transcriptions 缺启动命令", map[string]any{"gateway_protocol": "openai-audio-transcriptions", "port": 8090}},
		{"别名 openai-transcription 缺启动命令", map[string]any{"gateway_protocol": "OpenAI-Transcription", "port": 8090}},
		{"托管管线但显式开启自定义启动命令且留空", map[string]any{
			"gateway_protocol":         "audio-transcriptions",
			"pipeline_kind":            "whisper_asr",
			"use_custom_start_command": true,
			"start_command":            "   ",
		}},
	}
	for _, tc := range rejectedWorkflows {
		t.Run(tc.name, func(t *testing.T) {
			badSnap := RedactedBackupSnapshot{
				Redacted: true,
				CustomRecipes: []BackupCustomRecipeItem{{
					ID: "bad-asr", Name: tc.name, Category: "audio",
					EstimatedVRAMGB: 8, EstimatedDiskGB: 16, Workflow: tc.wf,
				}},
			}
			if _, err := dst.svc.RestoreBackup(ctx, badSnap, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
				t.Fatalf("%s 应被拦截返回 ErrInvalidLedgerInput，实际=%v", tc.name, err)
			}
		})
	}
}

// TestV29P20ExportBackupRedactsCustomRecipeSecrets 验证 P-20：
// ExportBackup（redacted:true）导出自定义配方时彻底脱敏 workflow_json 与 extracted_params 中的全部敏感键与令牌。
func TestV29P20ExportBackupRedactsCustomRecipeSecrets(t *testing.T) {
	src, dst := newLedgerTestEnv(t), newLedgerTestEnv(t)
	ctx := t.Context()

	secrets := []string{
		"hf_FAKEHUGGINGFACETOKEN9999",
		"sk-FAKEOPENAITOKEN99998888",
		"ghp_FAKEGITHUBTOKEN77776666",
		"FAKEBEARERSECRET12345678",
		"FAKEINLINERAWPASS123",
		"FAKEURLCREDPASSWORD",
		"FAKEPARAMDEFAULTTOKEN123",
		"FAKENESTEDAPIKEY4567",
	}
	wf := map[string]any{
		"port":          8090,
		"model_id":      "org/demo-model",
		"hf_token":      secrets[0],
		"nested_config": map[string]any{"api_key": secrets[7], "safe_flag": true},
		"start_command": fmt.Sprintf(
			"export HF_TOKEN=$NEXUS_HF_TOKEN\nOPENAI_KEY=%s GHP=%s PASSWORD=%s curl -H 'Authorization: Bearer %s' https://proxyu:%s@proxy.example.invalid/run --hf %s",
			secrets[1], secrets[2], secrets[4], secrets[3], secrets[5], secrets[0],
		),
	}
	params := []map[string]any{
		{"key": "hf_token", "label": "模型令牌", "type": "string", "default": secrets[6]},
		{"key": "temperature", "label": "温度", "type": "number", "default": 0.7},
	}
	wfRaw, _ := json.Marshal(wf)
	epRaw, _ := json.Marshal(params)
	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, workflow_json, extracted_params_json, created_at, updated_at)
		VALUES ('custom-secret-1', '含秘自定义配方', 'llm', '脱敏测试', 0, 16, 32, ?, ?, '', '')`,
		string(wfRaw), string(epRaw),
	); err != nil {
		t.Fatal(err)
	}

	rec := src.doJSON(t, http.MethodGet, "/api/system/backup", nil, true)
	if rec.Code != http.StatusOK {
		t.Fatalf("导出脱敏备份失败 HTTP %d", rec.Code)
	}
	rawBody := rec.Body.String()
	for _, s := range secrets {
		if strings.Contains(rawBody, s) {
			t.Fatalf("脱敏备份快照外泄自定义配方凭据原文: %s", s)
		}
	}

	var snap RedactedBackupSnapshot
	if err := json.Unmarshal(rec.Body.Bytes(), &snap); err != nil {
		t.Fatal(err)
	}
	if len(snap.CustomRecipes) != 1 {
		t.Fatalf("自定义配方应保留，实际数量=%d", len(snap.CustomRecipes))
	}
	gotWF := snap.CustomRecipes[0].Workflow
	if gotWF["hf_token"] != "[已脱敏]" || gotWF["model_id"] != "org/demo-model" {
		t.Fatalf("workflow_json 脱敏或正常字段保留异常: %+v", gotWF)
	}
	if cmd, _ := gotWF["start_command"].(string); !strings.Contains(cmd, "HF_TOKEN=$NEXUS_HF_TOKEN") || !strings.Contains(cmd, "[已脱敏]") {
		t.Fatalf("start_command 应保留环境变量占位符并脱敏真实令牌: %q", cmd)
	}
	if len(snap.Warnings) == 0 || !strings.Contains(snap.Warnings[0], "脱敏") {
		t.Fatalf("发生脱敏时应生成不含原值的提醒，实际=%v", snap.Warnings)
	}
	// 脱敏后的快照必须仍可完整原子恢复至新实例。
	if _, err := dst.svc.RestoreBackup(ctx, snap, "admin"); err != nil {
		t.Fatalf("脱敏后快照恢复失败: %v", err)
	}
}

// TestV29P21WebhookSingleBadCipherIsolationAndTestTarget 验证 P-21 与 F11.4：
// 任意通道（含已停用通道）坏密文绝不阻断其余健康通道的读取、派发与连通性测试。
func TestV29P21WebhookSingleBadCipherIsolationAndTestTarget(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	env.svc.SetAllowPrivateWebhooksForTest(true)

	encHealthy, err := env.vault.Encrypt(srv.URL + "/ok")
	if err != nil {
		t.Fatal(err)
	}
	stored := []storedWebhookItem{
		{ID: "wh-broken-disabled", Name: "停用坏密文", Channel: "generic", URLEncrypted: "NOT-VALID-CIPHERTEXT-1", Enabled: false},
		{ID: "wh-broken-enabled", Name: "启用坏密文", Channel: "generic", URLEncrypted: "NOT-VALID-CIPHERTEXT-2", Enabled: true},
		{ID: "wh-healthy", Name: "健康通道", Channel: "generic", URLEncrypted: encHealthy, URLMasked: MaskWebhookURL(srv.URL + "/ok"), Enabled: true, Events: []string{"*"}},
	}
	raw, _ := json.Marshal(stored)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO system_settings (key, value_json, updated_at) VALUES ('webhooks', ?, '')
		ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`, string(raw)); err != nil {
		t.Fatal(err)
	}

	// 1. GetDecryptedWebhooks 跳过 2 条损坏通道，完好返回健康通道。
	hooks, err := env.svc.GetDecryptedWebhooks(ctx)
	if err != nil || len(hooks) != 1 || hooks[0].ID != "wh-healthy" {
		t.Fatalf("单条坏密文不应中断整批读取: hooks=%+v err=%v", hooks, err)
	}

	// 2. DispatchAlert 正常向健康通道投递（不因坏密文失聪）。
	if sent := env.svc.DispatchAlert(ctx, "node.alert", "隔离测试", "内容"); sent != 1 || hits.Load() != 1 {
		t.Fatalf("单条坏密文导致全站告警失聪: sent=%d hits=%d", sent, hits.Load())
	}

	// 3. TestWebhook 按带空白 ID 或空白 ID + 名称测试健康通道均成功，不受坏密文通道影响。
	for _, req := range []WebhookTestRequest{
		{ID: "  wh-healthy  "},
		{ID: "   ", Name: "健康通道"},
	} {
		res, err := env.svc.TestWebhook(ctx, req, "admin")
		if err != nil || !res.OK {
			t.Fatalf("测试健康通道失败 req=%+v res=%+v err=%v", req, res, err)
		}
	}
	if hits.Load() != 3 {
		t.Fatalf("期望累计命中 3 次，实际 %d", hits.Load())
	}

	// 4. 直接测试坏密文通道时返回明确解密错误。
	if _, err := env.svc.TestWebhook(ctx, WebhookTestRequest{ID: "wh-broken-enabled"}, "admin"); err == nil {
		t.Fatal("直接测试损坏密文通道必须返回错误")
	}
}

// TestV29S01DefaultProxyStrictValidation 验证 S-01 账本侧系统默认出口代理地址强校验。
func TestV29S01DefaultProxyStrictValidation(t *testing.T) {
	blocked := []string{
		"ftp://proxy.example.com:21",
		"gopher://127.0.0.1:70",
		"file:///etc/passwd",
		"http:127.0.0.1:7890",
		"http://127.0.0.1:7890/subpath",
		"http://127.0.0.1:7890?x=1",
		"http://127.0.0.1:7890#frag",
		`http://169.254.169.254\@proxy.example.com:80`,
		"http://169.254.169.254:80",
		"http://100.100.100.200:80",
		"http://192.0.0.192:80",
		"http://[fd00:ec2::254]:80",
		"http://[64:ff9b::169.254.169.254]:80",
		"http://[64:ff9b::a9fe:a9fe]:80",
		"http://[64:ff9b::100.100.100.200]:80",
		"http://[64:ff9b:1::169.254.169.254]:80",
		"http://[2002:a9fe:a9fe::1]:80",
		"http://[::169.254.169.254]:80",
		"http://[::ffff:169.254.169.254]:80",
		"http://0.0.0.0:8080",
		"http://[::]:8080",
		"http://[fe80::1]:8080",
		"http://[fe80::1%25eth0]:8080",
		"http://metadata.google.internal:80",
		"http://sub.metadata.google.internal:80",
		"http://metadata.aliyun.com:80",
		"http://instance-data.ec2.internal:80",
		"http://169-254-169-254.nip.io:80",
		"http://100.100.100.200.sslip.io:80",
		"http://0xa9fea9fe:80",
		"http://2852039166:80",
		"http://0251.0376.0251.0376:80",
		"http://169.254.43518:80",
		"http://0x7f000001:7890",
		"http://2130706433:7890",
		"http://0177.0.0.1:7890",
		"http://127.1:7890",
	}
	for _, raw := range blocked {
		if err := validateProxyURL(raw); err == nil {
			t.Errorf("默认代理强校验漏放危险地址: %s", raw)
		}
	}

	allowed := []string{
		"http://127.0.0.1:7890",
		"http://[::1]:7890",
		"socks5://192.168.1.10:1080",
		"socks5h://proxy.example.com:1080",
		"https://proxyu:FAKE-PASS-TEST-ONLY@proxy.example.org:8443",
	}
	for _, raw := range allowed {
		if err := validateProxyURL(raw); err != nil {
			t.Errorf("合法出口代理 %s 被误拦: %v", raw, err)
		}
	}
}

// TestV29VERP216PreflightSQL2ErrorNotSwallowedOrCached 验证 VER-P2-16：
// 体检 SQL 2 失败必须直接返回错误，绝不产出全零假报告，也绝不污染 5 秒微缓存。
func TestV29VERP216PreflightSQL2ErrorNotSwallowedOrCached(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")

	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-pf-ok', '健康号', 'pfok@example.invalid', 'pro', 'compute', 'active', 'enc-fake-preflight-test-only', 50, 50, ?, ?)`, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	// 仅让 SQL 2 读取的 proxy_nodes.last_test_ok 抛出整数溢出，SQL 1 的 SELECT COUNT(1) FROM proxy_nodes 仍成功。
	for _, stmt := range []string{
		`ALTER TABLE proxy_nodes RENAME TO proxy_nodes_orig`,
		`CREATE VIEW proxy_nodes AS SELECT 'pn-1' AS id, 1 AS enabled, abs(-9223372036854775808) AS last_test_ok`,
	} {
		if _, err := env.store.SQL.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}

	// 启用默认微缓存路径调用 GetPreflight：必须直接返回错误，不能返回 HTTP 200 假零体检。
	if _, err := env.svc.GetPreflight(ctx); err == nil || !strings.Contains(err.Error(), "运行态统计") {
		t.Fatalf("SQL 2 失败必须直接返回运行态统计错误，实际=%v", err)
	}

	// 恢复 proxy_nodes 表后，不传 fresh=true 立即重试，必须拿到正常 ok 体检（证明未写入 5 秒污染缓存）。
	for _, stmt := range []string{
		`DROP VIEW proxy_nodes`,
		`ALTER TABLE proxy_nodes_orig RENAME TO proxy_nodes`,
	} {
		if _, err := env.store.SQL.ExecContext(ctx, stmt); err != nil {
			t.Fatal(err)
		}
	}
	report, err := env.svc.GetPreflight(ctx)
	if err != nil {
		t.Fatalf("表恢复后体检应立即成功，实际=%v", err)
	}
	var computeOK bool
	for _, chk := range report.Checks {
		if chk.Key == "compute_sources" && chk.Status == "ok" {
			computeOK = true
		}
	}
	if !computeOK {
		t.Fatalf("失败查询不应污染 5 秒缓存，预期 compute_sources=ok，实际 checks=%+v", report.Checks)
	}
}

// TestV29F6TimelineOffsetsLowercaseZAndInvalidLeapDayReconcile 验证 LED-P2-F6：
// 非零时区偏移、小写 z 与平年 2 月 29 日在汇总/曲线/明细/审计/清理全链路保持严格一致与勾稽。
func TestV29F6TimelineOffsetsLowercaseZAndInvalidLeapDayReconcile(t *testing.T) {
	// 同时验证新增的 utcTimelineIsCanonicalSQL 100% 兼容 PostgreSQL 方言检查。
	if err := db.ValidateDialectCompatibility(db.DialectPostgres, "SELECT 1 FROM ledger_records WHERE "+utcTimelineIsCanonicalSQL); err != nil {
		t.Fatalf("utcTimelineIsCanonicalSQL 不兼容 PostgreSQL 方言: %v", err)
	}

	env := newLedgerTestEnv(t)
	ctx := t.Context()
	MountCSVExport(env.router, env.svc, env.authSvc)
	fixedNow := time.Date(2025, 3, 2, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })

	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-tz', '跨区号', 'tz@example.invalid', 'pro', 'compute', 'active', 50, 50, '2025-02-01T00:00:00Z', '2025-02-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}

	// 3 天窗口：[2025-02-28 00:00:00Z, 2025-03-03 00:00:00Z)
	fixtures := []struct {
		id, gpu, ts, note string
		cu                float64
	}{
		// +08:00 换算 UTC 为 2025-02-28T18:00:00Z -> 归入 2025-02-28
		{"tz-plus8", "L4-24GB", "2025-03-01T02:00:00+08:00", "正偏移跨午夜", 4.0},
		// -08:00 换算 UTC 为 2025-03-01T04:00:00Z -> 归入 2025-03-01
		{"tz-minus8", "T4-16GB", "2025-02-28T20:00:00-08:00", "负偏移跨午夜", 3.0},
		// 小写 z -> 2025-03-02T08:00:00.5Z -> 归入 2025-03-02（今日）
		{"tz-lowerz", "T4-16GB", "2025-03-02T08:00:00.500z", "小写z时间", 2.5},
		// 2025 为平年，2 月 29 日是非法日历日期 -> 必须同时排除出曲线、窗口净耗、ByAccount 与 ByGPU，杜绝勾稽撕裂！
		{"bad-leap", "H100-80GB", "2025-02-29T12:00:00Z", "平年2月29日脏数据", 99.0},
		// -08:00 换算 UTC 为 2025-03-03T04:00:00Z -> 落在窗口之外，不得计入。
		{"outside-minus8", "A100-80GB", "2025-03-02T20:00:00-08:00", "负偏移落窗外", 88.0},
	}
	for _, r := range fixtures {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, duration_minutes, cu_consumed, balance_adjustment_cu, mode, note, created_at)
			VALUES (?, 'acc-tz', '跨区号', ?, 30, ?, 0, 'live', ?, ?)`,
			r.id, r.gpu, r.cu, r.note, r.ts,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, created_at)
			VALUES (?, 'tz-actor', 'tz.check', ?, 'ok', ?, ?)`,
			r.id, r.id, r.note, r.ts,
		); err != nil {
			t.Fatal(err)
		}
	}

	sum, err := env.svc.GetSummary(ctx, "live", 3)
	if err != nil {
		t.Fatalf("GetSummary 失败: %v", err)
	}
	wantWindow := 9.5 // 4.0 + 3.0 + 2.5
	var curveSum, accSum, gpuSum float64
	curveByDay := map[string]float64{}
	for _, pt := range sum.DailyCurve {
		curveSum = RoundFloat(curveSum+pt.ConsumedCU, 4)
		curveByDay[pt.Date] = pt.ConsumedCU
	}
	for _, a := range sum.ByAccount {
		accSum = RoundFloat(accSum+a.ConsumedCU, 4)
	}
	for _, g := range sum.ByGPU {
		gpuSum = RoundFloat(gpuSum+g.ConsumedCU, 4)
	}
	if sum.WindowConsumedCU != wantWindow || curveSum != wantWindow || accSum != wantWindow || gpuSum != wantWindow || sum.TodayConsumedCU != 2.5 {
		t.Fatalf("跨时区/小写z/平年闰日汇总勾稽不平: window=%.4f curve=%.4f acc=%.4f gpu=%.4f today=%.4f",
			sum.WindowConsumedCU, curveSum, accSum, gpuSum, sum.TodayConsumedCU)
	}
	if curveByDay["2025-02-28"] != 4.0 || curveByDay["2025-03-01"] != 3.0 || curveByDay["2025-03-02"] != 2.5 {
		t.Fatalf("自然日归属错误: %+v", curveByDay)
	}

	// 明细列表与审计列表：按真实 UTC 倒序返回且排除非法平年闰日与窗口外负偏移记录。
	wantOrder := []string{"tz-lowerz", "tz-minus8", "tz-plus8"}
	recs, total, err := env.svc.ListRecords(ctx, "live", "", "", 3, 20, 0)
	if err != nil || total != 3 {
		t.Fatalf("ListRecords 失败: total=%d err=%v", total, err)
	}
	gotRecIDs := []string{recs[0].ID, recs[1].ID, recs[2].ID}
	if !slices.Equal(gotRecIDs, wantOrder) {
		t.Fatalf("ListRecords 真实 UTC 排序错误: got=%v want=%v", gotRecIDs, wantOrder)
	}
	if recs[0].CreatedAt != "2025-03-02T08:00:00.500z" {
		t.Fatalf("ListRecords 不应篡改原始 created_at: got=%q", recs[0].CreatedAt)
	}
	audits, aTotal, err := env.svc.ListAuditLogs(ctx, "tz.check", "tz-actor", "ok", 3, 20, 0)
	if err != nil || aTotal != 3 {
		t.Fatalf("ListAuditLogs 失败: total=%d err=%v", aTotal, err)
	}
	gotAuditIDs := []string{audits[0].ID, audits[1].ID, audits[2].ID}
	if !slices.Equal(gotAuditIDs, wantOrder) {
		t.Fatalf("ListAuditLogs 真实 UTC 排序错误: got=%v want=%v", gotAuditIDs, wantOrder)
	}

	// PruneRecords 72 小时保护：-08:00 的停机估算按真实 UTC 仍在 72h 内必须保留；+08:00 已过 72h 必须删除。
	// fixedNow = 2025-03-02T12:00:00Z，72h 保护线 = 2025-02-27T12:00:00Z
	// keep-neg8: 2025-02-27T08:00:00-08:00 => UTC 2025-02-27T16:00:00Z（在 72h 内！原串按字典序比 12:00 早 4 小时曾被误删）
	// drop-pos8: 2025-02-27T16:00:00+08:00 => UTC 2025-02-27T08:00:00Z（已过 72h 4 小时，应被清理）
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO ledger_records (id, account_id, account_alias, gpu_type, cu_consumed, balance_adjustment_cu, mode, note, created_at) VALUES
			('keep-neg8', 'acc-tz', '跨区号', 'L4', 2.0, 0, 'live', '节点停机估算补记：负偏移72h保护', '2025-02-27T08:00:00-08:00'),
			('drop-pos8', 'acc-tz', '跨区号', 'L4', 2.0, 0, 'live', '节点停机估算补记：正偏移已超72h', '2025-02-27T16:00:00+08:00')`); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.PruneRecords(ctx, 0, "live", "tester"); err != nil {
		t.Fatalf("PruneRecords 失败: %v", err)
	}
	var kept, dropped int
	_ = env.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM ledger_records WHERE id = 'keep-neg8'`).Scan(&kept)
	_ = env.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM ledger_records WHERE id = 'drop-pos8'`).Scan(&dropped)
	if kept != 1 || dropped != 0 {
		t.Fatalf("PruneRecords 跨时区 72h 保护判定错误: kept=%d dropped=%d", kept, dropped)
	}
}

// TestV29F8DispatchAlertContextCancelAndMultiIPDialOrder 验证 LED-P2-F8：
// DispatchAlert 槽位等待即时响应 ctx.Done()，多 IP 拨号强制全量安全复核 + IPv4 优先 + 数量上限 + 单次预算。
func TestV29F8DispatchAlertContextCancelAndMultiIPDialOrder(t *testing.T) {
	// 1. 多 IP 排序与上限及尾部恶意 IP 拦截核验。
	mixed := []netip.Addr{
		netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1946"),
		netip.MustParseAddr("2606:2800:220:1:248:1893:25c8:1947"),
		netip.MustParseAddr("93.184.216.34"),
		netip.MustParseAddr("93.184.216.35"),
		netip.MustParseAddr("93.184.216.36"),
		netip.MustParseAddr("93.184.216.37"),
		netip.MustParseAddr("93.184.216.38"),
	}
	ordered, err := prepareWebhookDialAddrs(mixed)
	if err != nil {
		t.Fatalf("合法公网地址列表不应报错: %v", err)
	}
	if len(ordered) != maxWebhookDialAddrs {
		t.Fatalf("候选地址数量应被限制为 %d，实际 %d", maxWebhookDialAddrs, len(ordered))
	}
	for i, ip := range ordered {
		if !ip.Is4() {
			t.Fatalf("有足够 IPv4 时第 %d 个地址应优先选 IPv4，实际 %s", i, ip)
		}
	}
	// 尾部混入私网 IP，即使超过 maxWebhookDialAddrs 上限也必须先全量拦截！
	poisoned := append(append([]netip.Addr(nil), mixed...), netip.MustParseAddr("127.0.0.1"))
	if _, err := prepareWebhookDialAddrs(poisoned); err == nil {
		t.Fatal("排在截断位之后的私网 IP 绝不可逃逸 SSRF 校验")
	}

	// 单次拨号超时预算在多地址下应严格小于总剩余时间。
	dCtx, dCancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer dCancel()
	firstBudget := webhookDialAttemptTimeout(dCtx, 4)
	if firstBudget <= 0 || firstBudget > webhookSingleDialMax || firstBudget >= 8*time.Second {
		t.Fatalf("多 IP 单次拨号超时预算不合理: %v", firstBudget)
	}

	// 2. DispatchAlert 并发槽位（容量 4）被慢通道占满时，外部 ctx 取消必须迅速跳出，不再阻塞启动后续通道。
	env := newLedgerTestEnv(t)
	env.svc.SetAllowPrivateWebhooksForTest(true)
	var started atomic.Int32
	release := make(chan struct{})
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		started.Add(1)
		select {
		case <-r.Context().Done():
		case <-release:
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer func() {
		close(release)
		slowSrv.Close()
	}()

	hooks := make([]WebhookItem, 6)
	for i := range hooks {
		hooks[i] = WebhookItem{
			ID:      fmt.Sprintf("wh-slow-%d", i),
			Name:    fmt.Sprintf("慢通道%d", i),
			Channel: "generic",
			URL:     slowSrv.URL,
			Enabled: true,
		}
	}
	if _, err := env.svc.UpdateSettings(t.Context(), UpdateSettingsRequest{Webhooks: &hooks}, "admin"); err != nil {
		t.Fatal(err)
	}
	dAlertCtx, cancelAlert := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancelAlert()
	t0 := time.Now()
	sent := env.svc.DispatchAlert(dAlertCtx, "test.cancel", "取消测试", "内容")
	elapsed := time.Since(t0)
	if sent != 0 || elapsed > 2*time.Second {
		t.Fatalf("DispatchAlert 未及时响应上下文取消: sent=%d elapsed=%v", sent, elapsed)
	}
	if started.Load() > 4 {
		t.Fatalf("槽位满且已取消后不应继续启动后续通道，实际启动 %d 个", started.Load())
	}
}

// TestV29F9BackupNULRejectionSnippetLimit100AndDedupCount 验证 LED-P2-F9：
// 阶段一预校验拦截 NUL 字节与畸形字段、书签上限统一为 100、快照内重复条目准确去重计数。
func TestV29F9BackupNULRejectionSnippetLimit100AndDedupCount(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	if MaxBackupSnippets != 100 {
		t.Fatalf("MaxBackupSnippets 应与工作台书签上限 100 对齐，实际=%d", MaxBackupSnippets)
	}

	// 1. 阶段一拦截 NUL 字节及跨领域越界字段。
	invalidSnaps := []struct {
		name string
		snap RedactedBackupSnapshot
	}{
		{"站点标题含 NUL", RedactedBackupSnapshot{Redacted: true, Settings: &BackupSettingsSection{SiteTitle: "站点\x00注入"}}},
		{"预设名称含 NUL", RedactedBackupSnapshot{Redacted: true, RacerPresets: []BackupPresetItem{{ID: "p1", Name: "预设\x00", GPUTiers: []string{"T4"}}}}},
		{"预设档位全为空白", RedactedBackupSnapshot{Redacted: true, RacerPresets: []BackupPresetItem{{ID: "p1", Name: "预设", GPUTiers: []string{"", "   "}}}}},
		{"预设名称超过 60 字", RedactedBackupSnapshot{Redacted: true, RacerPresets: []BackupPresetItem{{ID: "p1", Name: strings.Repeat("预", 61), GPUTiers: []string{"T4"}}}}},
		{"书签命令含 NUL", RedactedBackupSnapshot{Redacted: true, WorkbenchSnippets: []BackupSnippetItem{{ID: "s1", Title: "书签", Command: "echo \x00"}}}},
		{"自定义配方工作流嵌套键含 NUL", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16, Workflow: map[string]any{"nested": map[string]any{"k": "v\x00"}}}}}},
		{"自定义配方提取参数非对象元素", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16, ExtractedParams: []any{"not-an-object"}}}}},
		{"自定义配方提取参数含 NUL", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16, ExtractedParams: []any{map[string]any{"key": "a", "default": "b\x00"}}}}}},
		{"自定义配方来源链接空主机名", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16, SourceURL: "http://:80/x"}}}},
		{"自定义配方健康检查路径无前导斜杠", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16, Workflow: map[string]any{"health_path": "health"}}}}},
		{"自定义配方健康检查路径含空格", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: 8, EstimatedDiskGB: 16, Workflow: map[string]any{"health_path": "/health check"}}}}},
		{"自定义配方显存超过 512 GB", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: 513, EstimatedDiskGB: 16}}}},
		{"自定义配方显存为 NaN", RedactedBackupSnapshot{Redacted: true, CustomRecipes: []BackupCustomRecipeItem{{ID: "r1", Name: "配方", EstimatedVRAMGB: math.NaN(), EstimatedDiskGB: 16}}}},
	}
	for _, tc := range invalidSnaps {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := env.svc.RestoreBackup(ctx, tc.snap, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
				t.Fatalf("%s 应被阶段一预校验拒绝返回 ErrInvalidLedgerInput，实际=%v", tc.name, err)
			}
		})
	}

	// 2. 提交 101 条书签在阶段一立即拦截。
	overSnips := make([]BackupSnippetItem, 101)
	for i := range overSnips {
		overSnips[i] = BackupSnippetItem{ID: fmt.Sprintf("sn-%d", i), Title: fmt.Sprintf("书签%d", i), Command: "pwd"}
	}
	if _, err := env.svc.RestoreBackup(ctx, RedactedBackupSnapshot{Redacted: true, WorkbenchSnippets: overSnips}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Fatalf("101 条书签应在阶段一即返回 ErrInvalidLedgerInput，实际=%v", err)
	}

	// 3. 快照内重复项去重计数：同名异编号预设 + 同 ID 书签 + 同 ID 配方。
	dupSnap := RedactedBackupSnapshot{
		Redacted: true,
		RacerPresets: []BackupPresetItem{
			{ID: "p-dup-1", Name: "同策略", GPUTiers: []string{"T4", " T4 ", ""}},
			{ID: "p-dup-2", Name: " 同策略 ", GPUTiers: []string{"L4"}},
		},
		WorkbenchSnippets: []BackupSnippetItem{
			{ID: "s-dup", Title: "书签一", Command: "ls"},
			{ID: "s-dup", Title: "书签二", Command: "pwd"},
		},
		CustomRecipes: []BackupCustomRecipeItem{
			{ID: "r-dup", Name: "配方一", EstimatedVRAMGB: 8, EstimatedDiskGB: 16},
			{ID: "r-dup", Name: "配方二", EstimatedVRAMGB: 12, EstimatedDiskGB: 20},
		},
	}
	res, err := env.svc.RestoreBackup(ctx, dupSnap, "admin")
	if err != nil {
		t.Fatalf("重复项去重恢复失败: %v", err)
	}
	if res.RestoredPresetsCount != 1 || res.RestoredSnippetsCount != 1 || res.RestoredRecipesCount != 1 {
		t.Fatalf("快照内重复项计数虚报: presets=%d snippets=%d recipes=%d",
			res.RestoredPresetsCount, res.RestoredSnippetsCount, res.RestoredRecipesCount)
	}
}

// settingsWriteOrderConnector 捕获事务内写入 system_settings 的键顺序以验证 LED-P2-F10 消除随机 map 死锁。
type settingsWriteOrderConnector struct {
	base driver.Driver
	dsn  string
	mu   *sync.Mutex
	keys *[]string
}

func (c settingsWriteOrderConnector) Driver() driver.Driver { return c.base }

func (c settingsWriteOrderConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return settingsWriteOrderConn{Conn: conn, mu: c.mu, keys: c.keys}, nil
}

type settingsWriteOrderConn struct {
	driver.Conn
	mu   *sync.Mutex
	keys *[]string
}

func (c settingsWriteOrderConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	return c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
}

func (c settingsWriteOrderConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "INSERT INTO system_settings") && len(args) > 0 {
		if k, ok := args[0].Value.(string); ok {
			c.mu.Lock()
			*c.keys = append(*c.keys, k)
			c.mu.Unlock()
		}
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

func (c settingsWriteOrderConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	return c.Conn.(driver.QueryerContext).QueryContext(ctx, query, args)
}

// TestV29F10UpdateSettingsDeterministicSortedKeyOrder 验证 LED-P2-F10：多键更新严格按字典序加锁写库。
func TestV29F10UpdateSettingsDeterministicSortedKeyOrder(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()

	var mu sync.Mutex
	var observed []string
	baseSQL := env.store.SQL
	spySQL := sql.OpenDB(settingsWriteOrderConnector{base: baseSQL.Driver(), dsn: env.store.DSN, mu: &mu, keys: &observed})
	t.Cleanup(func() {
		env.store.SQL = baseSQL
		_ = spySQL.Close()
	})
	env.store.SQL = spySQL

	mode := "simulation"
	title := "确定序站点"
	mask := true
	reconcile := 600
	keepalive := 300
	wantOrder := []string{
		"billing_reconcile_interval_seconds",
		"keep_alive_default_interval_seconds",
		"privacy_mask_default",
		"runtime_mode",
		"site_title",
	}

	for round := 0; round < 15; round++ {
		mu.Lock()
		observed = observed[:0]
		mu.Unlock()
		if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{
			Mode:                            &mode,
			SiteTitle:                       &title,
			PrivacyMaskDefault:              &mask,
			BillingReconcileIntervalSeconds: &reconcile,
			KeepAliveDefaultIntervalSeconds: &keepalive,
		}, "admin"); err != nil {
			t.Fatalf("第 %d 轮更新设置失败: %v", round, err)
		}
		mu.Lock()
		got := append([]string(nil), observed...)
		mu.Unlock()
		if !slices.Equal(got, wantOrder) {
			t.Fatalf("第 %d 轮写键顺序非确定字典序: got=%v want=%v", round, got, wantOrder)
		}
	}
}

// TestV29F11F12F13WebhookValidationCSVDaysAndPreflightFailedLogin 验证 LED-P2-F11/F12/F13：
// 告警通道禁空地址启用与端口/掩码/HasSecret 校验、CSV 拒非法 days、体检失败登录统一时间键。
func TestV29F11F12F13WebhookValidationCSVDaysAndPreflightFailedLogin(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	MountCSVExport(env.router, env.svc, env.authSvc)

	// F11-1：禁止空地址启用通道、禁止非法端口与空主机名及制表符。
	for _, bad := range []WebhookItem{
		{Name: "空地址启用", Enabled: true, URL: ""},
		{Name: "端口越界", Enabled: true, URL: "https://notice.example.invalid:99999/hook"},
		{Name: "空主机名", Enabled: true, URL: "http://:80/hook"},
		{Name: "含制表符", Enabled: true, URL: "https://notice.example.invalid/hook\tbad"},
	} {
		list := []WebhookItem{bad}
		if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &list}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
			t.Errorf("非法告警通道 %q 应被拒绝返回 ErrInvalidLedgerInput，实际=%v", bad.Name, err)
		}
	}

	// F11-2：路径中间合法包含 "***" 的真实 URL 可作为新地址加密保存，且 HasSecret 恒强制为 false。
	realStarURL := "https://notice.example.invalid/hook/abc***def/notify"
	initHooks := []WebhookItem{{ID: "wh-star", Name: "含星通道", Channel: "generic", Enabled: true, URL: realStarURL, HasSecret: true}}
	saved, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &initHooks}, "admin")
	if err != nil {
		t.Fatalf("路径中间含 *** 的真实回调地址被误判拒绝: %v", err)
	}
	if len(saved.Webhooks) != 1 || saved.Webhooks[0].HasSecret {
		t.Fatalf("HasSecret 必须由服务端强制置为 false，实际=%+v", saved.Webhooks)
	}
	dec, err := env.svc.GetDecryptedWebhooks(ctx)
	if err != nil || len(dec) != 1 || dec[0].URL != realStarURL || dec[0].HasSecret {
		t.Fatalf("解密后的真实地址或 HasSecret 异常: %+v err=%v", dec, err)
	}

	// F11-3：带 ID 篡改为不同域名的脱敏掩码必须被拒绝，不能静默沿用旧密文。
	tampered := []WebhookItem{{ID: "wh-star", Name: "含星通道", Channel: "generic", Enabled: true, URL: "https://other.example.invalid/***"}}
	if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{Webhooks: &tampered}, "admin"); !errors.Is(err, ErrInvalidLedgerInput) {
		t.Fatalf("换域名的脱敏地址不应被短路沿用旧地址，实际=%v", err)
	}

	// F12：CSV 导出拒绝非法 days 参数，绝不静默全量导出。
	for _, badDays := range []string{"abc", "-1", "366"} {
		rec := env.doJSON(t, http.MethodGet, "/api/ledger/export.csv?days="+badDays, nil, true)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("CSV 导出非法 days=%s 应返回 400，实际 HTTP %d", badDays, rec.Code)
		}
	}
	if okRec := env.doJSON(t, http.MethodGet, "/api/ledger/export.csv?days=7", nil, true); okRec.Code != http.StatusOK {
		t.Errorf("CSV 导出合法 days=7 应返回 200，实际 HTTP %d", okRec.Code)
	}

	// F13：系统体检近 7 天失败登录使用统一时间轴键，正确纳入边界日旧空格格式、小写 z 与非零时区偏移。
	fixedNow := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return fixedNow })
	// 7 天前界限：2026-12-03T12:00:00Z
	for _, row := range []struct{ id, ts string }{
		{"fail-space-in", "2026-12-03 18:00:00"},       // 旧空格格式，在 7 天窗内（原裸字符串比较会漏计！）
		{"fail-lowerz-in", "2026-12-03T12:00:00z"},     // 小写 z 压边界，在 7 天窗内
		{"fail-plus8-in", "2026-12-04T02:00:00+08:00"}, // UTC 2026-12-03T18:00:00Z，在 7 天窗内
		{"fail-old-out", "2026-12-03 11:59:59"},        // 早 1 秒，窗外
		{"fail-bad-leap", "2025-02-29T12:00:00Z"},      // 平年 2 月 29 日脏数据，不得误计
	} {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, created_at)
			VALUES (?, 'anonymous', 'auth.login_failed', '203.0.113.1', 'warning', '失败登录测试', ?)`,
			row.id, row.ts,
		); err != nil {
			t.Fatal(err)
		}
	}
	pf, err := env.svc.GetPreflightWithFresh(ctx, true)
	if err != nil {
		t.Fatalf("系统体检失败: %v", err)
	}
	if pf.RecentFailedLogins != 3 {
		t.Fatalf("近 7 天失败登录应精准统计 3 条（含空格/小写z/+08:00，排除窗外与非法闰日），实际=%d", pf.RecentFailedLogins)
	}
}
