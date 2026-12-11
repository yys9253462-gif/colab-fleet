package racer

import (
	"context"
	"errors"
	"testing"
	"time"
)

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
			t.Fatalf("account filtering returned %d, want %d: %v", len(accounts), n, err)
		}
	}
	check([]string{id}, 0)
	if _, err := env.store.SQL.Exec(`INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES(?,'live','fixture')`, id); err != nil {
		t.Fatal(err)
	}
	check(nil, 0)
	check([]string{id, "other"}, 0)
	check([]string{id}, 1)
	if _, err := env.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{id}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, MultiRegionEnabled: true}, "test"); !errors.Is(err, ErrInvalidRacerInput) {
		t.Fatalf("regional workflow allowed for public grant: %v", err)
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
	if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,created_at) VALUES ('task-fixture','fixture','running',?)`, now); err != nil {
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
