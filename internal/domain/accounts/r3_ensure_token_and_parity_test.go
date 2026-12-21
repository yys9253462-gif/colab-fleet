// 本文件验证第 3 轮 EnsureAccountAccessToken 覆盖，以及跨包 accounts.ListAccounts 与 ledger.GetSummary 余额和续航 100% 同源一致。
package accounts

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
)

func TestR3EnsureAccountAccessTokenAndCrossPackageBalanceParity(t *testing.T) {
	ctx := context.Background()
	svc, store, vault, _ := newTestEnv(t, core.ModeLive)
	fixedNow := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	svc.clock = func() time.Time { return fixedNow }

	// 1. 覆盖 EnsureAccountAccessToken：未初始化、不存在账号与有效凭据+专属代理完整提取。
	var nilSvc *Service
	if _, _, err := nilSvc.EnsureAccountAccessToken(ctx, "any"); err == nil {
		t.Fatal("nil Service 调用 EnsureAccountAccessToken 必须报错")
	}
	if _, _, err := svc.EnsureAccountAccessToken(ctx, "acc-nonexistent"); err == nil {
		t.Fatal("不存在账号调用 EnsureAccountAccessToken 必须报错")
	}

	credsPlain, _ := json.Marshal(map[string]any{
		"access_token": "FAKE-ACCESS-TOKEN-R3-TEST-ONLY",
		"expires_at":   fixedNow.Add(2 * time.Hour).Format(time.RFC3339),
	})
	credsEnc, err := vault.Encrypt(string(credsPlain))
	if err != nil {
		t.Fatalf("加密测试凭据失败: %v", err)
	}
	proxyEnc, err := vault.Encrypt("http://fake-proxy.invalid:8080")
	if err != nil {
		t.Fatalf("加密测试代理失败: %v", err)
	}
	nowISO := fixedNow.Format("2006-01-02T15:04:05Z")

	// 2. 插入混态账号（含 active/cooldown/storage/frozen/paused），验证 accounts 与 ledger 同源零偏差。
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, proxy_encrypted, cu_balance, cu_total_granted, created_at, updated_at) VALUES
		('acc-tok', '凭据主号', 'tok@example.invalid', 'pro_plus', 'compute', 'active', ?, ?, 320.4, 320.4, ?, ?),
		('acc-cd', '冷却算力号', 'cd@example.invalid', 'pro', 'hybrid', 'cooldown', '', '', 80.1, 80.1, ?, ?),
		('acc-st', '存储号', 'st@example.invalid', 'free', 'storage', 'active', '', '', 150.0, 150.0, ?, ?),
		('acc-frz', '冻结号', 'frz@example.invalid', 'pro', 'compute', 'frozen', '', '', 500.0, 500.0, ?, ?),
		('acc-exp', '过期号', 'exp@example.invalid', 'pro', 'compute', 'expired', '', '', 250.0, 250.0, ?, ?)`,
		credsEnc, proxyEnc, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试账号失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, cu_per_hour, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('n-r3-p', '活跃计费卡', 'colab', 'acc-tok', 'G4-96GB', 10.0, 'running', 'live', ?, ?, ?)`,
		nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入测试节点失败: %v", err)
	}

	tok, proxyPlain, err := svc.EnsureAccountAccessToken(ctx, "acc-tok")
	if err != nil || tok != "FAKE-ACCESS-TOKEN-R3-TEST-ONLY" || proxyPlain != "http://fake-proxy.invalid:8080" {
		t.Fatalf("EnsureAccountAccessToken 返回异常: tok=%q proxy=%q err=%v", tok, proxyPlain, err)
	}

	accList, err := svc.ListAccounts(ctx)
	if err != nil {
		t.Fatalf("ListAccounts 失败: %v", err)
	}
	ledSvc := ledger.NewService(store, vault, core.Settings{Mode: core.ModeLive})
	ledSvc.SetNowFunc(func() time.Time { return fixedNow })
	ledSum, err := ledSvc.GetSummary(ctx, "live", 7)
	if err != nil {
		t.Fatalf("ledger.GetSummary 失败: %v", err)
	}

	// 强断言：全池余额、可调度算力余额、续航小时在账号列表与账本汇总两套接口间分毫不差！
	if accList.TotalCUBalance != 550.5 || ledSum.TotalCUBalance != accList.TotalCUBalance || ledSum.TotalCURemaining != accList.TotalCUBalance {
		t.Fatalf("全池余额口径分裂: accounts=%.2f ledger.balance=%.2f ledger.remaining=%.2f",
			accList.TotalCUBalance, ledSum.TotalCUBalance, ledSum.TotalCURemaining)
	}
	if accList.UsableCUBalance != 400.5 || ledSum.DispatchableCURemaining != accList.UsableCUBalance {
		t.Fatalf("可调度算力余额口径分裂: accounts.usable=%.2f ledger.dispatchable=%.2f",
			accList.UsableCUBalance, ledSum.DispatchableCURemaining)
	}
	if accList.PoolRunwayHoursAtCurrentBurn == nil || ledSum.EstimatedRunwayHours == nil ||
		*accList.PoolRunwayHoursAtCurrentBurn != *ledSum.EstimatedRunwayHours {
		t.Fatalf("续航预估口径分裂: accounts=%v ledger=%v", accList.PoolRunwayHoursAtCurrentBurn, ledSum.EstimatedRunwayHours)
	}
}
