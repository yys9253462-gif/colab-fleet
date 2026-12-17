package racer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func stoppedCheckpoint(t *testing.T) (*autoAllocator, *racerTestEnv, string) {
	t.Helper()
	a, e, id, _, _ := stopWithWinner(t)
	e.svc.shutdownBaseWait = 150 * time.Millisecond
	e.svc.Shutdown()
	e.svc.tasksWG.Wait()
	if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
		t.Fatal(err)
	}
	return a, e, id
}

func assertRecoveryDone(t *testing.T, e *racerTestEnv, id string, a *autoAllocator, manual bool) {
	t.Helper()
	var blocked bool
	if err := e.store.Reader().QueryRow("SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE status='cancelled' AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>'' LIMIT 1)").Scan(&blocked); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := e.store.Reader().QueryRow("SELECT review_json FROM racer_tasks WHERE id=?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	got, err := e.svc.GetTask(t.Context(), id)
	if err != nil || got.Status != "cancelled" || got.FinishedAt == nil || blocked || strings.Contains(raw, `"Owned":{`) || len(a.releasedSnapshot()) != 0 {
		t.Errorf("未安全结束补登记，状态 %s，升级拦截 %v，退卡 %d", got.Status, blocked, len(a.releasedSnapshot()))
	}
	if !manual {
		return
	}
	var count int
	if err := e.store.Reader().QueryRow("SELECT count(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=? AND status='warning' AND metadata_json LIKE '%winner-endpoint%' AND metadata_json LIKE '%acc-r1%'", id).Scan(&count); err != nil || count != 1 {
		t.Errorf("未定位记录 %d 错误 %v", count, err)
	}
	for _, l := range got.Logs {
		if l.Type == "review_alert" && l.AccountID == "acc-r1" && strings.Contains(l.Message, "winner-endpoint") && strings.Contains(l.Message, "人工核对") {
			return
		}
	}
	t.Error("没有包含胜卡端点的人工核对告警")
}

func runStoppedRecovery(t *testing.T, reason string) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		delay := time.Second
		if reason == "账号删除" {
			if _, err := e.store.SQL.Exec("DELETE FROM accounts WHERE id='acc-r1'"); err != nil {
				t.Fatal(err)
			}
		}
		if reason == "无基线" {
			var raw string
			var cp reviewCheckpoint
			if err := e.store.Reader().QueryRow("SELECT review_json FROM racer_tasks WHERE id=?", id).Scan(&raw); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal([]byte(raw), &cp); err != nil {
				t.Fatal(err)
			}
			cp.Accounts["acc-r1"].Baseline = nil
			v, _ := json.Marshal(cp)
			if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET review_json=? WHERE id=?", string(v), id); err != nil {
				t.Fatal(err)
			}
		}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			snap := ReviewSnapshot{Kind: "cli", Owner: "account-fingerprint", Endpoints: []string{"other"}, Uncertain: true}
			switch reason {
			case "账号删除":
				t.Error("已删除账号不应调用云端")
			case "命令行邮箱不一致":
				return ReviewSnapshot{}, colab.ErrCLIIdentityMismatch
			case "身份变更":
				snap.Owner = "other-owner"
			case "通道变更":
				snap.Kind = "public"
			case "超时":
				return ReviewSnapshot{}, errors.New("暂时无法确认")
			}
			return snap, nil
		}
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		if reason == "新开会话" || reason == "无基线" {
			delay = 91 * time.Second
		}
		if reason == "超时" {
			delay = 30*time.Minute + time.Second
		}
		time.Sleep(delay)
		synctest.Wait()
		assertRecoveryDone(t, e, id, a, reason != "新开会话" && reason != "无基线")
	})
}

func TestR43BoundedWinnerRecovery(t *testing.T) {
	for _, reason := range []string{"命令行邮箱不一致", "身份变更", "通道变更", "无基线", "超时"} {
		t.Run(reason, func(t *testing.T) { runStoppedRecovery(t, reason) })
	}
}

func TestR43ManualAbandonWinner(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		url := "/api/racer/tasks/" + id + "/abandon-winner"
		res := e.doJSON(t, "GET", "/api/racer/tasks", nil, true)
		if res.Code != 200 || !strings.Contains(res.Body.String(), `"pending_winner":true`) {
			t.Errorf("列表未标明已停止且有待登记胜卡，状态 %d", res.Code)
		}
		if code := e.doJSON(t, "POST", url, nil, false).Code; code != 401 {
			t.Errorf("未鉴权应返回401，实际 %d", code)
		}
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET mode='simulation' WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		if code := e.doJSON(t, "POST", url, nil, true).Code; code != 409 {
			t.Errorf("跨模式放弃应返回409，实际 %d", code)
		}
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET mode='live',status='running' WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		if code := e.doJSON(t, "POST", url, nil, true).Code; code != 409 {
			t.Errorf("仍在运行时必须先手停，实际 %d", code)
		}
		if _, err := e.store.SQL.Exec("UPDATE racer_tasks SET status='cancelled' WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
		if code := e.doJSON(t, "POST", url, nil, true).Code; code != 200 {
			t.Errorf("未完成手动放弃，实际 %d", code)
		}
		if code := e.doJSON(t, "POST", url, nil, true).Code; code != 409 {
			t.Errorf("重复放弃没有被拦截，实际 %d", code)
		}
		assertRecoveryDone(t, e, id, a, true)
	})
}

func TestR43WinnerWaitsOnTransientDatabaseFailure(t *testing.T) {
	for _, reason := range []string{"driver: bad connection", "connection refused", "unexpected EOF", "context deadline exceeded", "disk I/O error", "database or disk is full"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, e, id, starts, _ := stopWithWinner(t)
				if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner;CREATE TRIGGER block_winner BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'" + reason + "');END"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Minute)
				synctest.Wait()
				if len(a.releasedSnapshot()) > 0 {
					t.Error("临时数据库错误误退了仍可用的胜卡")
				}
				if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
					t.Fatal(err)
				}
				time.Sleep(6 * time.Minute)
				synctest.Wait()
				verifyStoppedWinner(t, e, id, a, starts)
			})
		})
	}
}

func TestR43WinnerMergePreservesSettingsAndStopped(t *testing.T) {
	for _, status := range []string{"running", "stopped"} {
		t.Run(status, func(t *testing.T) {
			e := newRacerTestEnv(t, nil, nil)
			if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='ep',status=?,keep_alive_enabled=0, keep_alive_manual=0, keep_alive_interval_seconds=600, last_keep_alive_at='original' WHERE id='held-gpu'", status); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,created_at,max_attempts,owner_id) VALUES('task','test','cancelled','live','2026-01-01',0,?)", e.svc.eventSource); err != nil {
				t.Fatal(err)
			}
			w := &winnerEntry{account: candidateAccount{id: "acc-r1", alias: "test"}, res: autoCard("acc-r1", "ep"), rechecked: true}
			_, err := e.svc.persistWinnerNode(context.Background(), "task", w, StartRacerRequest{}, true, 300, "2026-12-15")
			var count, enabled, seconds int
			var stamp string
			if e.store.Reader().QueryRow("SELECT count(*) FROM pool_nodes WHERE colab_endpoint='ep' AND status='running'").Scan(&count) != nil {
				t.Fatal("读卡失败")
			}
			if status == "stopped" {
				if count != 0 || err == nil {
					t.Errorf("已释放胜卡又出现 %d 个运行节点", count)
				}
				return
			}
			if e.store.Reader().QueryRow("SELECT keep_alive_enabled,keep_alive_interval_seconds,last_keep_alive_at FROM pool_nodes WHERE id='held-gpu'").Scan(&enabled, &seconds, &stamp) != nil {
				t.Fatal("查询保活失败")
			}
			if err != nil || count != 1 || enabled != 0 || seconds != 600 || stamp != "original" {
				t.Errorf("合并覆盖保活配置，开关 %d，间隔 %d，时间 %s，错误 %v", enabled, seconds, stamp, err)
			}
		})
	}
}

func TestR43WinnerAlreadyReleasedBeforeResume(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='winner-endpoint', status='stopped', verified_stopped=1 WHERE id='held-gpu'"); err != nil {
			t.Fatal(err)
		}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			t.Error("已释放的端点无需再次探测")
			return ReviewSnapshot{Owner: "account-fingerprint", Kind: "cli", Endpoints: []string{"winner-endpoint"}, Registered: []string{"winner-endpoint"}}, nil
		}
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		synctest.Wait()
		assertRecoveryDone(t, e, id, a, false)
		var count int
		if err := e.store.Reader().QueryRow("SELECT count(*) FROM pool_nodes WHERE colab_endpoint='winner-endpoint' AND status!='stopped'").Scan(&count); err != nil || count != 0 {
			t.Error("已释放的端点重新入池")
		}
	})
}

func TestR43WinnerTimeoutSurvivesRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{}, errors.New("网络暂不可用") }
		for i := range 2 {
			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			time.Sleep(15*time.Minute + time.Second)
			synctest.Wait()
			if i == 0 {
				item, err := next.GetTask(t.Context(), id)
				if err != nil || item.FinishedAt != nil {
					t.Error("超时前不应放弃登记")
				}
			} else {
				assertRecoveryDone(t, e, id, a, true)
			}
			next.Shutdown()
			next.tasksWG.Wait()
		}
	})
}

func TestR43ManualAbandonStopsPendingCommit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id, _, _ := stopWithWinner(t)
		res := e.doJSON(t, "POST", "/api/racer/tasks/"+id+"/abandon-winner", nil, true)
		if res.Code != 200 {
			t.Errorf("手动放弃未成功，HTTP %d", res.Code)
		}
		if _, err := e.store.SQL.Exec("DROP TRIGGER block_winner"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(45 * time.Second)
		synctest.Wait()
		assertRecoveryDone(t, e, id, a, true)
		var count int
		if err := e.store.Reader().QueryRow("SELECT count(*) FROM pool_nodes").Scan(&count); err != nil || count != 0 {
			t.Error("放弃后仍写入节点")
		}
	})
}

func TestR43AbandonCannotRaceRemoteRelease(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wait := make(chan struct{})
		a, e, id, _, _ := stopWithWinnerHook(t, func(ReleaseRequest) (bool, error) { <-wait; return true, nil })
		time.Sleep(9 * time.Second)
		synctest.Wait()
		res := e.doJSON(t, "POST", "/api/racer/tasks/"+id+"/abandon-winner", nil, true)
		close(wait)
		synctest.Wait()
		if res.Code != 409 || len(a.releasedSnapshot()) != 1 {
			t.Errorf("退卡时手动放弃应明确冲突，实际 HTTP %d，退卡 %d 次", res.Code, len(a.releasedSnapshot()))
		}
	})
}

func TestR43FiniteDelayedReceiptCannotReviveStopped(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	if _, err := e.store.SQL.Exec(insertOccupiedGPU, "live"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint='stopped',status='stopped',verified_stopped=1"); err != nil {
		t.Fatal(err)
	}
	a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		return autoCard(r.AccountID, "stopped"), nil
	}
	got, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4"}, ExecuteSync: true, MaxAttempts: 1}, "test")
	if err != nil || got.Status == "succeeded" || len(a.releasedSnapshot()) != 0 {
		t.Errorf("有限轮次的迟到回执重新入池或重复退卡，状态 %s，退卡 %d，错误 %v", got.Status, len(a.releasedSnapshot()), err)
	}
}
