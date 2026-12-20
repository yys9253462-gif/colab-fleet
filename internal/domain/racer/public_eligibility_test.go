package racer

import (
	"context"
	"testing"
	"time"
)

// 验证公开授权账号（云端未公开 CU 余额）在解除单选与禁多地区限制后，
// 可正常参与全池、多账号混选及多区域代理并发，而普通未同步余额的 0 CU 账号仍被正确拦下。
func TestPublicUnreportedCURequiresOneExplicitAccount(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := context.Background()
	const id = "acc-r1"
	if _, err := env.store.SQL.Exec(`UPDATE accounts SET cu_balance=0 WHERE id=?`, id); err != nil {
		t.Fatal(err)
	}
	check := func(ids []string, n int) {
		t.Helper()
		skips := 0
		accounts, _, err := env.svc.loadEligibleAccounts(ctx, string(env.svc.effectiveMode(ctx)), ids, false, &skips, func(string, string, string, string, string, int) {}, 1)
		if err != nil || len(accounts) != n {
			t.Fatalf("账号筛选返回 %d，期望 %d: %v", len(accounts), n, err)
		}
	}
	check([]string{id}, 0)
	if _, err := env.store.SQL.Exec(`INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live','fixture')`, id); err != nil {
		t.Fatal(err)
	}
	check(nil, 1)
	check([]string{id, "other"}, 1)
	check([]string{id}, 1)
	if _, err := env.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{id}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, MultiRegionEnabled: true, ExecuteSync: true}, "test"); err != nil {
		t.Fatalf("公开授权账号应允许开启多区域并发: %v", err)
	}
}

func TestPublicWinnerUsesNodeAlreadyDiscoveredDuringProvisioning(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := context.Background()
	const account = "acc-r1"
	const endpoint = "nexus-owned-fixture"
	const node = "already-discovered"
	now := time.Now().UTC().Format(time.RFC3339)
	_, err := env.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at) VALUES(?, 'discovered', ?, 'T4-16GB','orphan',?,'live',?,?,?)`, node, account, endpoint, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	win := winnerEntry{account: candidateAccount{id: account, alias: "fixture"}, res: &AllocateResult{PublicV1Beta: true, Mode: "live", GPUType: "T4-16GB", ColabEndpoint: endpoint, EndpointURL: "https://fixture.invalid", ProxyURL: "https://fixture.invalid", ProxyToken: "fixture-only", ProxyTokenExpiresAt: time.Now().UTC().Add(time.Hour).Format(time.RFC3339)}}
	if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,owner_id,created_at) VALUES ('task-fixture','fixture','running',?,?)`, env.svc.eventSource, now); err != nil {
		t.Fatal(err)
	}
	winner, err := env.svc.persistWinnerNode(ctx, "task-fixture", &win, StartRacerRequest{}, false, 300, now)
	if err != nil || winner != node {
		t.Fatal("winner did not adopt its discovered runtime", err)
	}
	var n int
	if err := env.store.SQL.QueryRow(`SELECT count(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint=?`, account, endpoint).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	var status, holder string
	if err := env.store.SQL.QueryRow(`SELECT status, COALESCE(lock_holder, '') FROM pool_nodes WHERE id=?`, node).Scan(&status, &holder); err != nil || status != "running" || holder != "" {
		t.Fatal(status, holder, err)
	}
}
