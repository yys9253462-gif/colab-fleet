package racer

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestPublicCompletionAndStopCompeteAcrossServiceInstances(t *testing.T) {
	firstReady := make(chan struct{})
	allowFirst := make(chan struct{})
	defer func() {
		select {
		case <-allowFirst:
		default:
			close(allowFirst)
		}
	}()
	var calls atomic.Int32
	a := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		id := "nexus-completed"
		if calls.Add(1) == 1 {
			id = "nexus-cancelled"
			close(firstReady)
			select {
			case <-allowFirst:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return &AllocateResult{AccountID: req.AccountID, ColabEndpoint: id, PublicV1Beta: true, Mode: "live", GPUType: "T4-16GB", VRAMTotalGB: 16, VerifiedVRAMGB: 16}, nil
	}}
	env := newRacerTestEnv(t, a, nil)
	// Connect through a separate SQL handle and an independent service, with no shared cancellation functions.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var index int
	var schema, path string
	if err := env.store.SQL.QueryRowContext(ctx, "PRAGMA database_list").Scan(&index, &schema, &path); err != nil {
		t.Fatal(err)
	}
	otherStore, err := db.Open(ctx, filepath.Clean(path), "")
	if err != nil {
		t.Fatal(err)
	}
	defer otherStore.Close()
	peer := NewService(otherStore, env.svc.vault, env.memBus, core.ModeLive, a, nil)
	defer peer.Shutdown()
	req := StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1}
	first, err := env.svc.StartTask(ctx, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-firstReady:
	case <-ctx.Done():
		t.Fatal("first worker did not start")
	}
	req.ExecuteSync = true
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO accounts (id,alias,email,tier,role,status,cu_balance,created_at,updated_at)
		VALUES ('second','独立账号','second@example.test','pro','compute','active',300,'2026-01-01','2026-01-01')`); err != nil {
		t.Fatal(err)
	}
	req.AccountIDs = []string{"second"}
	second, err := env.svc.StartTask(ctx, req, "test")
	if err != nil || second.Status != "succeeded" {
		t.Fatalf("independent second task: %v", err)
	}
	// Stop the completed task directly against the row while simulating a still-registered local worker.
	lateCancel, stopLate := context.WithCancel(ctx)
	defer stopLate()
	peer.activeCancels[second.ID] = stopLate
	late, err := peer.StopTask(ctx, second.ID, "test")
	if err != nil || late.StoppedCount != 0 || lateCancel.Err() != nil || !strings.Contains(late.Message, "已完成") {
		t.Fatalf("completed task incorrectly accepted cancellation: %v", err)
	}
	stop, err := peer.StopTask(ctx, first.ID, "test")
	if err != nil || stop.StoppedCount != 1 {
		t.Fatalf("pending task lost its cancellation: %v", err)
	}
	close(allowFirst)
	for {
		first, err = peer.GetTask(ctx, first.ID)
		if err != nil {
			t.Fatal(err)
		}
		if len(first.Logs) > 0 && first.Logs[len(first.Logs)-1].Type == "task_cancelled" {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("remote cancellation did not settle")
		case <-time.After(10 * time.Millisecond):
		}
	}
	var nodes, correct int
	if err := otherStore.SQL.QueryRowContext(ctx, `SELECT count(*),coalesce(sum(CASE WHEN colab_endpoint='nexus-completed' THEN 1 ELSE 0 END),0) FROM pool_nodes`).Scan(&nodes, &correct); err != nil {
		t.Fatal(err)
	}
	rel := a.releasedSnapshot()
	if first.Status != "cancelled" || first.WinnerNodeID != nil || second.WinnerNodeID == nil || nodes != 1 || correct != 1 || len(rel) != 1 || rel[0].ColabEndpoint != "nexus-cancelled" || calls.Load() != 2 {
		t.Fatalf("distinct requests interfered: cancelled task status %s, retained nodes %d, releases %d", first.Status, nodes, len(rel))
	}
}

type cancellationFixture struct {
	*scriptedAllocator
	verified bool
}

func (f cancellationFixture) Release(ctx context.Context, req ReleaseRequest) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}
	f.scriptedAllocator.Release(ctx, req)
	return f.verified, nil
}

func TestPublicTaskStopsAtUnconfirmedCreate(t *testing.T) {
	const id = "nexus-12345678-1234-1234-1234-123456789012"
	var calls atomic.Int32
	a := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		if req.AccountID != "acc-r1" {
			return nil, errors.New("different account selected")
		}
		return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("请检查 runtimes/"+id))
	}}
	env := newRacerTestEnv(t, a, nil)
	_, err := env.store.SQL.Exec(`INSERT INTO accounts(id,alias,email,tier,role,status,cu_balance,created_at,updated_at) VALUES ('other','spare','spare@example.invalid','pro','compute','active',100,'2000','2000')`)
	if err != nil {
		t.Fatal(err)
	}
	task, err := env.svc.StartTask(context.Background(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 3, ExecuteSync: true}, "fixture")
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, entry := range task.Logs {
		if entry.Type == "release_unconfirmed" && entry.AccountID == "acc-r1" && strings.Contains(entry.Message, id) {
			found = true
		}
	}
	if calls.Load() != 1 || task.Status != "failed" || !found {
		t.Fatalf("calls=%d status=%s retained exact runtime=%t", calls.Load(), task.Status, found)
	}
}

func TestPublicCancellationAfterProviderAcceptedRuntime(t *testing.T) {
	testCancellationAfterProviderAcceptedRuntime(t, true)
}

func TestLegacyCancellationAfterProviderAcceptedRuntime(t *testing.T) {
	testCancellationAfterProviderAcceptedRuntime(t, false)
}

func testCancellationAfterProviderAcceptedRuntime(t *testing.T, public bool) {
	t.Helper()
	for _, verified := range []bool{true, false} {
		name := "confirmed"
		if !verified {
			name = "unconfirmed"
		}
		t.Run(name, func(t *testing.T) {
			const id = "nexus-user-owned-runtime"
			started := make(chan struct{})
			var calls atomic.Int32
			a := cancellationFixture{verified: verified, scriptedAllocator: &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
				calls.Add(1)
				close(started)
				<-ctx.Done()
				return &AllocateResult{AccountID: req.AccountID, RuntimeID: "local-fixture", ColabEndpoint: id, Mode: "live", GPUType: "T4-16GB", VerifiedVRAMGB: 16, VRAMTotalGB: 16, PublicV1Beta: public}, nil
			}}}
			env := newRacerTestEnv(t, a, nil)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			task, err := env.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 2}, "test")
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-started:
			case <-ctx.Done():
				t.Fatal("worker not started")
			}
			if _, err := env.svc.StopTask(ctx, task.ID, "test"); err != nil {
				t.Fatal(err)
			}
			for {
				task, err = env.svc.GetTask(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				if task.FinishedAt != nil && len(task.Logs) > 0 && task.Logs[len(task.Logs)-1].Type == "task_cancelled" {
					break
				}
				select {
				case <-ctx.Done():
					t.Fatal("task did not finish")
				case <-time.After(10 * time.Millisecond):
				}
			}
			releases := a.releasedSnapshot()
			if task.Status != "cancelled" || len(releases) != 1 || releases[0].ColabEndpoint != id || !releases[0].EnforceDoubleCheck || task.WinnerNodeID != nil || calls.Load() != 1 {
				t.Fatalf("late provider success: status %s, releases %d, winner %t", task.Status, len(releases), task.WinnerNodeID != nil)
			}
			found := false
			for _, entry := range task.Logs {
				if entry.Type == "release_unconfirmed" && entry.AccountID == "acc-r1" && strings.Contains(entry.Message, id) {
					found = true
				}
			}
			if found == verified {
				t.Fatal("final release evidence was misreported")
			}
		})
	}
}
