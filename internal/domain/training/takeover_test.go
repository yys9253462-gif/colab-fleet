package training

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// 旧副本在同一轮远端命令阻塞期间失去归属。模拟命令即使收到取消也返回有效回执。
type transferNode struct {
	*v27NodeStub
	transfer func()
	sub      string
}

func (n *transferNode) ExecNodeCommand(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
	if strings.Contains(cmd, "voice_train.py "+n.sub+" ") {
		n.transfer()
		if n.sub == "status" {
			return resultMark + `{"ok":true,"state":"done","total":100}`, "", 0, nil
		}
	}
	return n.v27NodeStub.ExecNodeCommand(ctx, nodeID, cmd, timeout)
}

func TestTakeoverDuringRemoteCall(t *testing.T) {
	for _, sub := range []string{"train", "status", "export"} {
		t.Run(sub, func(t *testing.T) {
			node := &transferNode{v27NodeStub: newV27NodeStub(), sub: sub}
			svc, _, store, _ := setupV27TrainingFixture(t, node)
			status := map[string]string{"train": StatusReview, "status": StatusTraining, "export": StatusSaving}[sub]
			seedClaim(t, svc, status, "")
			if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token='released'"); err != nil {
				t.Fatal(err)
			}
			node.transfer = func() {
				if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_id='B' WHERE id=?", testClaimID); err != nil {
					t.Error(err)
				}
			}
			if sub == "train" {
				if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); err != nil {
					t.Errorf("异步受理启动应成功：%v", err)
				}
				svc.bg.Wait()
				svc.mu.Lock()
				watching := svc.watching[testClaimID]
				svc.mu.Unlock()
				if watching != "" {
					t.Errorf("启动迟到回执失租后不应拉起本地监控：watching=%q", watching)
				}
				status = StatusTraining
			} else {
				svc.RecoverStaleJobs(t.Context())
				svc.bg.Wait()
			}
			svc.Shutdown()
			var owner, got, started string
			var registered int
			if err := store.Reader().QueryRow("SELECT owner_id,status,started_at,(SELECT COUNT(*) FROM voice_profiles) FROM training_jobs WHERE id=?", testClaimID).Scan(&owner, &got, &started, &registered); err != nil {
				t.Fatal(err)
			}
			if owner != "B" || got != status || started != "" || registered != 0 {
				t.Errorf("接管后旧命令改变任务，owner=%s status=%s started=%q registered=%d", owner, got, started, registered)
			}
			if sub == "status" && node.exportCalls.Load() != 0 {
				t.Error("旧监控触发了导出")
			}
		})
	}
}

func TestSameInstanceNewTermRejectsOldLease(t *testing.T) {
	svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svc, StatusTraining, "A")
	old := svc.newLease()
	current := svc.newLease()
	if _, err := store.SQL.Exec("UPDATE training_jobs SET owner_token=? WHERE id=?", current.token, testClaimID); err != nil {
		t.Fatal(err)
	}
	ctx := old.bind(t.Context())
	if err := svc.finishPendingLaunch(ctx, testClaimID, StatusTraining, "旧启动回执", "start"); !errors.Is(err, ErrConflict) {
		t.Errorf("旧启动回执未被拦截：%v", err)
	}
	if err := svc.updateTraining(ctx, testClaimID, "status=?", StatusSaving); !errors.Is(err, ErrConflict) {
		t.Errorf("旧轮询未被拦截：%v", err)
	}
	if err := svc.renewLease(ctx, testClaimID, StatusTraining); !errors.Is(err, ErrConflict) {
		t.Errorf("旧续约未被拦截：%v", err)
	}
	svc.releaseOwnerLease(ctx, testClaimID, []string{StatusTraining})
	if err := svc.finishPendingLaunch(current.bind(t.Context()), testClaimID, StatusTraining, "新启动回执", "start"); err != nil {
		t.Fatal(err)
	}
}

func TestOverlappingNodeGuardsReleaseIndependently(t *testing.T) {
	svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svc, StatusReview, "")
	_, first, err := store.GuardTrainingReservation(t.Context(), "node-v27")
	if err != nil {
		t.Fatal(err)
	}
	_, second, err := store.GuardTrainingReservation(t.Context(), "node-v27")
	if err != nil {
		first()
		t.Fatal(err)
	}
	first()
	defer second()
	if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); !errors.Is(err, ErrConflict) {
		t.Fatalf("较早回执提前解除了保护：%v", err)
	}
	if _, err := store.SQL.Exec("UPDATE training_node_guards SET expires_at=0 WHERE node_id='node-v27'"); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); err != nil {
		t.Fatalf("过期操作仍阻挡训练：%v", err)
	}
}
