package training

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"testing"
	"time"
)

const testClaimID = "train-ab1234567890"

func seedClaim(t *testing.T, s *Service, status, owner string) {
	t.Helper()
	now := core.UTCNowISO()
	segments := make([]Segment, 12)
	for i := range segments {
		segments[i] = Segment{Idx: i, Text: "示例", End: 5, Enabled: true}
	}
	raw, _ := json.Marshal(segments)
	_, err := s.store.SQL.Exec(`INSERT INTO training_jobs(id,kind,model,language,name,node_id,status,save_server,owner_id,owner_heartbeat_at,created_at,updated_at,segments_json) VALUES(?,'voice','voxcpm2','zh','演示','node-v27',?,1,?,?,?,?,?)`, testClaimID, status, owner, now, now, now, string(raw))
	if err != nil {
		t.Fatal(err)
	}
	s.SetClusterOwnership(true)
	s.SetInstanceID("A")
}

func TestReview28TrainingOwnership(t *testing.T) {
	for _, status := range []string{StatusReview, StatusTraining} {
		t.Run(status, func(t *testing.T) {
			svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
			seedClaim(t, svc, StatusTraining, "B")
			err := svc.finishPendingLaunch(svc.newLease().bind(t.Context()), testClaimID, status, "旧副本迟到回执", core.UTCNowISO())
			if !errors.Is(err, ErrConflict) {
				t.Errorf("旧回执未被拒绝：%v", err)
			}
			var owner, state, started string
			if err = store.Reader().QueryRow("SELECT owner_id,status,started_at FROM training_jobs WHERE id=?", testClaimID).Scan(&owner, &state, &started); err != nil {
				t.Fatal(err)
			}
			if owner != "B" || state != StatusTraining || started != "" {
				t.Errorf("旧副本改写了新归属，owner=%s state=%s started=%s", owner, state, started)
			}
		})
	}
}

func TestLaunchHeartbeatAndLocalRecovery(t *testing.T) {
	old := ownerHeartbeatInterval
	ownerHeartbeatInterval = 10 * time.Millisecond
	t.Cleanup(func() { ownerHeartbeatInterval = old })
	node := newV27NodeStub()
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusReview, "")
	uploadRes := make(chan error, 1)
	node.onUpload = func(ctx context.Context, _ string) error {
		svc.RecoverStaleJobs(ctx)
		svc.mu.Lock()
		watching := svc.watching[testClaimID] != ""
		svc.mu.Unlock()
		if watching {
			t.Error("清单尚未上传，巡检已经拉起训练监控")
		}
		if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_heartbeat_at='' WHERE id=?", testClaimID); err != nil {
			uploadRes <- err
			return err
		}
		for deadline := time.Now().Add(time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			var beat string
			if err := store.Reader().QueryRow("SELECT owner_heartbeat_at FROM training_jobs WHERE id=?", testClaimID).Scan(&beat); err != nil {
				uploadRes <- err
				return err
			}
			if beat != "" {
				uploadRes <- nil
				return nil
			}
		}
		err := errors.New("清单上传期间没有续租")
		uploadRes <- err
		return err
	}
	if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-uploadRes:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("异步启动未进入清单上传与心跳续租流程")
	}
}

func TestLostOwnerCannotFailOrCompleteArchive(t *testing.T) {
	for _, success := range []bool{true, false} {
		svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
		seedClaim(t, svc, StatusSaving, "B")
		j, err := svc.Get(t.Context(), testClaimID)
		if err != nil {
			t.Fatal(err)
		}
		if success {
			if err = svc.finishArchive(svc.newLease().bind(t.Context()), j, specOf(j.Model), "", 3, nil); !errors.Is(err, ErrConflict) {
				t.Errorf("旧归档完成回执未被拒绝，err=%v", err)
			}
		} else {
			svc.fail(svc.newLease().bind(t.Context()), j.ID, "旧失败")
		}
		var owner, state string
		if err = store.Reader().QueryRow("SELECT owner_id,status FROM training_jobs WHERE id=?", j.ID).Scan(&owner, &state); err != nil {
			t.Fatal(err)
		}
		if owner != "B" || state != StatusSaving {
			t.Errorf("旧副本改写了归档，owner=%s state=%s", owner, state)
		}
	}
}

func TestNodeMaintenanceBlocksConcurrentReservation(t *testing.T) {
	for _, kind := range []string{"重置", "停卡", "删卡", "认领"} {
		t.Run(kind, func(t *testing.T) {
			svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
			seedClaim(t, svc, StatusReview, "")
			checked, resume := make(chan struct{}), make(chan struct{})
			hook := func(context.Context, string) (bool, error) {
				close(checked)
				<-resume
				return false, errors.New("在远端操作前中止")
			}
			done := make(chan error, 1)
			ev := bus.NewMemoryBus()
			go func() {
				if kind == "重置" {
					reset := recipes.NewService(store, core.Settings{Mode: core.ModeLive}, nil, ev, nil)
					reset.SetHasActiveTraining(hook)
					_, err := reset.ResetNode(t.Context(), "node-v27", recipes.NodeResetRequest{}, "test")
					done <- err
				} else {
					p := pool.NewService(store, nil, ev, ev, core.ModeLive, nil)
					p.SetHasActiveTraining(hook)
					var err error
					switch kind {
					case "停卡":
						_, err = p.StopNode(t.Context(), "node-v27", pool.StopNodeRequest{}, "test")
					case "删卡":
						err = p.DeleteNode(t.Context(), "node-v27", "test")
					case "认领":
						_, _, err = p.ClaimNodeLock(t.Context(), "node-v27", "test")
					}
					done <- err
				}
			}()
			select {
			case <-checked:
			case err := <-done:
				t.Fatalf("未到达检查点：%v", err)
			case <-time.After(5 * time.Second):
				close(resume)
				t.Fatal("等待检查点超时")
			}
			_, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true})
			close(resume)
			if <-done == nil {
				t.Fatal("预期中止模拟操作")
			}
			if !errors.Is(err, ErrConflict) {
				t.Fatalf("检查后训练仍能占用节点：%v", err)
			}
			if _, err = svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); err != nil {
				t.Fatalf("操作结束后未释放占用：%v", err)
			}
		})
	}
}
