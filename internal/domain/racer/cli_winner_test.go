package racer

import (
	"context"
	"testing"
	"time"
)

func TestCLIWinnerKeepsSessionWhenSyncHasAlreadySeenTheInstance(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	now := time.Now().UTC().Format(time.RFC3339)
	if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
		VALUES('observed','observed','acc-r1','T4-16GB','running','fixture-endpoint','live',?,?,?)`, now, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,owner_id,created_at) VALUES('task-cli','fixture','running',?,?)", env.svc.eventSource, now); err != nil {
		t.Fatal(err)
	}
	result := &AllocateResult{ManagedCLI: true, Mode: "live", GPUType: "T4-16GB", ColabEndpoint: "fixture-endpoint", CLISessionName: "owned"}
	winner := &winnerEntry{account: candidateAccount{id: "acc-r1", alias: "CLI"}, res: result}
	id, err := env.svc.persistWinnerNode(context.Background(), "task-cli", winner, StartRacerRequest{}, false, 300, now)
	if err != nil || id != "observed" {
		t.Fatalf("existing CLI runtime was not adopted: %q %v", id, err)
	}
	var count int
	var name string
	if err := env.store.SQL.QueryRow("SELECT count(*),min(cli_session_name) FROM pool_nodes WHERE colab_endpoint=?", result.ColabEndpoint).Scan(&count, &name); err != nil || count != 1 || name != result.CLISessionName {
		t.Fatalf("registered %d nodes with CLI name %q: %v", count, name, err)
	}
}
