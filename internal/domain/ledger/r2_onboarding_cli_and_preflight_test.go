// 本文件验证第 2 轮账本与系统治理修复：实机官方 CLI 账号点亮新手向导 has_compute_source、GetPreflight 直接覆盖与深分页 Offset 上限拦截。
package ledger

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestR2OnboardingRecognizesCLIAccountPreflightDirectAndOffsetLimit(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := context.Background()
	nowISO := time.Now().UTC().Format("2006-01-02T15:04:05Z")

	// 1. 实机 live 模式下仅有 1 个官方 CLI 托管账号（credentials_encrypted 为空，但 cli_account_environments 已注册）。
	_, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, cli_profile_dir, created_at, updated_at)
		VALUES ('acc-cli-ob', 'CLI 向导号', 'cli-ob@example.invalid', 'pro', 'compute', 'active', '', 'cli-00000000000000000000000000000099', ?, ?)`,
		nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入 CLI 账号失败: %v", err)
	}
	_, err = env.store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments (id, alias, account_id, result_status, balance_synced, expires_at)
		VALUES ('cli-00000000000000000000000000000099', 'CLI 向导号', 'acc-cli-ob', 'registered', 1, '2099-01-01T00:00:00Z')`)
	if err != nil {
		t.Fatalf("注册 CLI 环境失败: %v", err)
	}

	ob, err := env.svc.GetOnboarding(ctx)
	if err != nil {
		t.Fatalf("GetOnboarding 失败: %v", err)
	}
	if !ob.DetectedSteps["has_account"] || !ob.DetectedSteps["has_compute_source"] {
		t.Fatalf("实机官方 CLI 托管账号必须点亮新手向导 has_compute_source，实际 detected=%+v", ob.DetectedSteps)
	}

	// 2. 直接调用 GetPreflight（覆盖无 fresh 封装入口）验证返回有效评分与 6 项检查。
	pf, err := env.svc.GetPreflight(ctx)
	if err != nil || pf.ReadyScore <= 0 || len(pf.Checks) < 6 {
		t.Fatalf("GetPreflight 返回异常: score=%d checks=%d err=%v", pf.ReadyScore, len(pf.Checks), err)
	}

	// 3. 深分页 Offset 超 100000 必须返回中文 422 校验错误。
	rec := env.doJSON(t, http.MethodGet, "/api/ledger/records?offset=200000", nil, true)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("深分页 offset=200000 应返 422，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "不能大于 100000") {
		t.Fatalf("422 深分页报错未中文化: %s", rec.Body.String())
	}
}

func TestPreflightLinksToAccountsAndGpuPool(t *testing.T) {
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	_, err := env.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
		(id, name, gpu_type, status, mode, created_at, updated_at, last_heartbeat_at)
		VALUES ('test-orphan', '游离显卡', 'T4', 'orphan', 'live', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`)
	if err != nil {
		t.Fatal(err)
	}
	report, err := env.svc.GetPreflight(ctx)
	if err != nil {
		t.Fatal(err)
	}
	links := map[string]string{}
	for _, check := range report.Checks {
		links[check.Key] = check.ActionRoute
	}
	if links["compute_sources"] != "/accounts" || links["gpu_nodes"] != "/gpu-pool" {
		t.Fatalf("接入账号应打开账号页，游离显卡应打开显卡池，实际入口 %v", links)
	}
}
