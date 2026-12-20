// 本文件为 S65 账本导出鉴权错码、代理脱敏掩码保护、preflight 口径与备份 ASR 校验的先红后绿回归测试
// （S64-A29-01、S64-A29-02、S64-A29-03、S64-A29-04、SE-OPS-12③、S64-A40-12）。
package ledger

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestS65CSVExportDBErrorReturns503Not401(t *testing.T) {
	// S64-A29-01：VerifySession 遇到数据库读错时绝不可伪装成 HTTP 401 踢管理员下线，应返回 503。
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "s65_csv_err.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "S65CsvAuthPass12!")
	if err != nil {
		t.Fatal(err)
	}
	svc := NewService(store, nil, core.Settings{Mode: core.ModeSimulation})
	r := chi.NewRouter()
	MountCSVExport(r, svc, authSvc)

	// 关闭数据库制造确定的后端读错。
	_ = store.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/ledger/export.csv?mode=simulation", nil)
	req.Header.Set("Authorization", "Bearer "+tok)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code == http.StatusUnauthorized {
		t.Fatalf("S64-A29-01 数据库故障时 CSV 导出误返 401 强踢登录态，实际 body=%s", rec.Body.String())
	}
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("S64-A29-01 数据库故障时 CSV 导出应返回 503，实际返回 %d body=%s", rec.Code, rec.Body.String())
	}
}

func TestS65UpdateSettingsRejectsMaskedProxyPlaceholder(t *testing.T) {
	// S64-A29-02：PATCH /api/settings 绝不可接收 GET 返回的脱敏掩码 http://***@... 覆盖真实代理凭据。
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	realProxy := "http://myuser:mysecret@198.51.100.10:8080"
	setResp, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{DefaultProxyURL: &realProxy}, "admin")
	if err != nil {
		t.Fatalf("保存真实代理失败: %v", err)
	}
	masked := setResp.DefaultProxyMasked
	if !strings.Contains(masked, "***") {
		t.Fatalf("预期返回脱敏代理掩码，实际: %q", masked)
	}

	// 回传掩码必须被拒绝（ErrInvalidLedgerInput），且库中真实代理凭据丝毫无损。
	if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{DefaultProxyURL: &masked}, "admin"); err == nil {
		t.Fatalf("S64-A29-02 回传脱敏代理掩码 %q 竟被静默放行覆写真实代理！", masked)
	}
	var rawEncJSON string
	if err := env.store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key='default_proxy_encrypted'`).Scan(&rawEncJSON); err != nil {
		t.Fatal(err)
	}
	var enc string
	if err := json.Unmarshal([]byte(rawEncJSON), &enc); err != nil {
		t.Fatal(err)
	}
	plain, err := env.svc.vault.Decrypt(enc)
	if err != nil || plain != realProxy {
		t.Fatalf("拒绝掩码后原真实代理应完好无损，实际 plain=%q err=%v", plain, err)
	}
}

func TestS65PreflightCountsWALAndFiltersExpiredKeysAndHollowAccounts(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "s65_preflight.db")
	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	svc := NewService(store, nil, core.Settings{Mode: core.ModeLive, DBPath: dbPath})
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")

	// 1. 插入 1 把已过期密钥 + 1 把跨模式(simulation)固定密钥 + 1 个无凭据空壳账号（live 模式下均不应计入活跃）。
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO gateway_keys(id, name, key_hash, key_prefix, enabled, expires_at, fixed_mode, created_at)
		VALUES
			('gwk-exp', '过期密钥', 'hash-exp', 'sk-exp', 1, '2020-01-01T00:00:00Z', '', ?),
			('gwk-sim', '跨模密钥', 'hash-sim', 'sk-sim', 1, NULL, 'simulation', ?);
		INSERT INTO accounts(id, alias, email, tier, role, status, credentials_encrypted, cli_profile_dir, created_at, updated_at)
		VALUES('acc-hollow', '空壳账号', 'hollow@example.invalid', 'free', 'compute', 'active', '', '', ?, ?);
	`, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	// 确保 WAL 存在且体积显著，检验 db_size_bytes 包含主库 + WAL + SHM。
	mainInfo, err := os.Stat(dbPath)
	if err != nil {
		t.Fatal(err)
	}
	var walSize int64
	if wi, wErr := os.Stat(dbPath + "-wal"); wErr == nil {
		walSize = wi.Size()
	}

	report, err := svc.GetPreflightWithFresh(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if walSize > 0 && report.DBSizeBytes < mainInfo.Size()+walSize {
		t.Fatalf("SE-OPS-12③ preflight db_size_bytes=%d 漏算 -wal(%d)（主库 %d）", report.DBSizeBytes, walSize, mainInfo.Size())
	}

	for _, c := range report.Checks {
		if c.Key == "gateway_models" && !strings.Contains(c.Detail, "活跃网关密钥 0 把") {
			t.Fatalf("S64-A29-03 过期密钥与跨模式固定密钥不应计入活跃网关密钥，实际: %s", c.Detail)
		}
		if c.Key == "compute_sources" && c.Status == "ok" {
			t.Fatalf("S64-A29-03 live 模式下无凭据空壳账号不应算作健康算力来源，实际: %+v", c)
		}
		if c.Key == "admin_security" && c.ActionRoute != "/settings?tab=security" {
			t.Fatalf("S64-A40-12 admin_security ActionRoute 应对齐 /settings?tab=security，实际 %q", c.ActionRoute)
		}
	}
}

func TestS65ManagedBackupASRWorkflowIncludesQwen3ASR(t *testing.T) {
	// S64-A29-04：非 transformers-audio 引擎且空 start_command 的 qwen3_asr 配方应与 recipes/adapters.go 口径一致。
	if !isManagedBackupASRWorkflow(map[string]any{"pipeline_kind": "qwen3_asr", "engine": "custom"}, "") {
		t.Fatal("S64-A29-04 pipeline_kind=qwen3_asr 应识别为托管语音转写配方")
	}
	if !isManagedBackupASRWorkflow(map[string]any{"source_recipe_id": "model-qwen3-asr-1.7b", "engine": "custom"}, "") {
		t.Fatal("S64-A29-04 source_recipe_id=model-qwen3-asr-1.7b 应识别为托管语音转写配方")
	}
	if !isManagedBackupASRWorkflow(map[string]any{"source_recipe_id": "model-qwen3-asr-0.6b", "engine": "custom"}, "") {
		t.Fatal("S64-A29-04 source_recipe_id=model-qwen3-asr-0.6b 应识别为托管语音转写配方")
	}
}
