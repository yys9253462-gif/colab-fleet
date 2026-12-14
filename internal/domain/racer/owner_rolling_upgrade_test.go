package racer

import (
	"testing"
	"time"
)

func TestRollingUpgradeKeepsUnconfirmedLegacyOwners(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	now := time.Date(2026, 12, 14, 9, 0, 0, 0, time.UTC)
	old := now.Add(-48 * time.Hour).Format(time.RFC3339)
	peer := NewService(env.store, nil, env.memBus, env.svc.mode, nil, nil)
	for _, row := range []struct {
		id, status string
		hb         any
		created    string
	}{
		{"legacy-running", "running", nil, old},
		{"legacy-pending", "pending", "", old},
		{"legacy-queued", "queued", nil, old},
		{"missing-created", "running", nil, ""},
		{"modern-stale", "running", old, old},
	} {
		_, err := env.store.SQL.ExecContext(ctx, "INSERT INTO racer_tasks(id,name,status,mode,owner_heartbeat_at,created_at) VALUES(?,?,?,'live',?,?)", row.id, row.id, row.status, row.hb, row.created)
		if err != nil {
			t.Fatal(err)
		}
		if row.id != "modern-stale" {
			peer.RegisterActiveCancelForTest(row.id, func() {})
		}
	}
	var stopped []string
	env.svc.SetOnTasksStopped(func(ids []string) { stopped = append(stopped, ids...) })
	if err := env.svc.recoverStaleOwners(ctx, now); err != nil {
		t.Fatal(err)
	}
	if len(stopped) != 1 || stopped[0] != "modern-stale" {
		t.Errorf("只能广播已证实的心跳超时，实际 %v", stopped)
	}
	for id, want := range map[string]string{"legacy-running": "running", "legacy-pending": "pending", "legacy-queued": "queued", "missing-created": "running", "modern-stale": "cancelled"} {
		var got string
		if err := env.store.Reader().QueryRowContext(ctx, "SELECT status FROM racer_tasks WHERE id=?", id).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != want {
			t.Errorf("任务 %s 状态 %s，期望 %s", id, got, want)
		}
	}
}
