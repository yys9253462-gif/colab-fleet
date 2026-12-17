package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func s53OpenClaims(t *testing.T, e *racerTestEnv, taskID, accID string) []ReviewClaim {
	t.Helper()
	var raw string
	if err := e.store.SQL.QueryRow("SELECT review_json FROM racer_tasks WHERE id=?", taskID).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var cp reviewCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		t.Fatal(err)
	}
	r := cp.Accounts[accID]
	if r == nil {
		return nil
	}
	return slices.DeleteFunc(slices.Clone(r.Claims), func(x ReviewClaim) bool { return x.Resolved })
}

// S53 P1-01 场景甲与场景乙：同账号两条未闭合线索仅建出 1 张卡时停止，
// 不得把未建出的第 2 条线索一并闭合并报「没有新增计费」；释放迟到卡时必须推进账号同步版本。
func TestS53StopSettlePartialCardsKeepsOpenClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var stopping atomic.Bool
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			if stopping.Load() {
				return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-a"},
					Owned:       []*AllocateResult{autoCard("acc-r1", "ep-a")},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-a", Accelerator: "T4", Endpoint: "ep-a"}}}, nil
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		var calls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				for _, n := range []string{"nexus-a", "nexus-b"} {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: n, Accelerator: "T4"}); err != nil {
						return nil, err
					}
				}
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("测试：回执不明"))
			}
			return nil, colab.ErrNoCapacity
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		var rev0 int64
		if err := e.store.SQL.QueryRow("SELECT sync_revision FROM accounts WHERE id='acc-r1'").Scan(&rev0); err != nil {
			t.Fatal(err)
		}
		stopping.Store(true)
		if _, err := e.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		e.svc.tasksWG.Wait()
		released := false
		for _, r := range a.releasedSnapshot() {
			released = released || r.ColabEndpoint == "ep-a"
		}
		if !released {
			t.Fatal("测试前提：停止时应释放已建出的迟到卡 ep-a")
		}
		open := s53OpenClaims(t, e, task.ID, "acc-r1")
		if !slices.ContainsFunc(open, func(x ReviewClaim) bool { return x.Name == "nexus-b" }) {
			t.Errorf("尚未建出的第 2 条线索不应被闭合，剩余未闭合线索=%+v", open)
		}
		var final string
		for _, l := range logTypes(t, e, task.ID) {
			if l.Type == "task_cancelled" {
				final = l.Message
			}
		}
		if strings.Contains(final, "没有新增计费") {
			t.Errorf("仍有未建出线索时不应报没有新增计费：%s", final)
		}
		var rev1 int64
		if err := e.store.SQL.QueryRow("SELECT sync_revision FROM accounts WHERE id='acc-r1'").Scan(&rev1); err != nil {
			t.Fatal(err)
		}
		if rev1 <= rev0 {
			t.Errorf("停止时释放迟到卡应推进账号同步版本，前=%d 后=%d", rev0, rev1)
		}
	})
}

// S53 P1-01 路径甲：后台复核已查出迟到卡并排入队列，停止时重查超时也不能把队列里的卡丢掉。
func TestS53SettleOpenReviewsKeepsQueuedCards(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	e := newRacerTestEnv(t, a, nil)
	a.read = func(ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{}, errors.New("测试：重查超时")
	}
	c := newContinuousRun(t.Context(), e.svc, "task-s53", "live", "owner")
	defer c.close()
	c.records["acc-r1"] = &reviewRecord{Isolated: true, Claims: []ReviewClaim{{Kind: "cli", Name: "nexus-a"}}}
	c.events <- reviewOutcome{id: "acc-r1", cards: []*AllocateResult{autoCard("acc-r1", "ep-q")},
		bound: []ReviewClaim{{Kind: "cli", Name: "nexus-a", Endpoint: "ep-q"}}}
	_, found := c.settleOpenReviews()
	got := false
	for _, it := range found {
		for _, card := range it.cards {
			got = got || card.ColabEndpoint == "ep-q"
		}
		if it.id == "acc-r1" && !it.uncertain {
			t.Error("重查失败时队列结果必须标为不确定，不能据此闭合全部线索")
		}
	}
	if !got {
		t.Fatalf("队列中已查出的迟到卡被丢弃：found=%+v", found)
	}
}

func s53FinalMessage(t *testing.T, e *racerTestEnv, id string) string {
	t.Helper()
	var final string
	for _, l := range logTypes(t, e, id) {
		if l.Type == "task_cancelled" {
			final = l.Message
		}
	}
	return final
}

// S53 P1-03 路径甲：运行期已三次核清并恢复的账号，停止任务时不能再反报未确认。
func TestS53StopAfterRuntimeClearNoFalseWarning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		var calls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-unknown", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, errors.New("测试：回执不明"))
			}
			return nil, colab.ErrNoCapacity
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(3 * time.Minute)
		synctest.Wait()
		if _, err := e.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		e.svc.tasksWG.Wait()
		if final := s53FinalMessage(t, e, task.ID); strings.Contains(final, "未能确认") || strings.Contains(final, "需要核对") {
			t.Errorf("运行期已核清的账号停止时不应再报未确认：%s", final)
		}
	})
}

// S53 P1-03 路径乙：代理中断隔离（不计入待核对计数）期间停止，云端迟到建出的卡也必须被核对并释放。
func TestS53StopProxyIdleReleasesLateCard(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		var stopping atomic.Bool
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			if stopping.Load() {
				return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-late"},
					Owned:       []*AllocateResult{autoCard("acc-r1", "ep-late")},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-proxy-idle", Accelerator: "T4", Endpoint: "ep-late"}}}, nil
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		var calls atomic.Int32
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if calls.Add(1) == 1 {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-proxy-idle", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, colab.ErrCLIProxyIdle)
			}
			return nil, colab.ErrNoCapacity
		}
		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Second)
		synctest.Wait()
		stopping.Store(true)
		if _, err := e.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
			t.Fatal(err)
		}
		e.svc.tasksWG.Wait()
		released := false
		for _, r := range a.releasedSnapshot() {
			released = released || r.ColabEndpoint == "ep-late"
		}
		if !released {
			t.Error("代理中断隔离期间停止时应核对并释放迟到卡")
		}
	})
}

// S53 P1-02：首胜后延迟补查期间停机排水超时，不能抹空已入池胜卡字段，也不能写死结束时间绕过重启补查。
func TestS53ShutdownTimeoutKeepsSucceededWinner(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	const id = "s53-winner-drain"
	if _, err := env.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,created_at,owner_heartbeat_at,owner_id,
		winner_account_id,winner_node_id,winner_gpu_type,winner_vram_gb,released_duplicates_count)
		VALUES(?,'首胜补查','succeeded','live','2026-03-01','2026-03-02',?,'acc-r1','node-1','T4',15.0,2)`, id, env.svc.eventSource); err != nil {
		t.Fatal(err)
	}
	env.svc.mu.Lock()
	env.svc.activeLogs[id] = &activeTaskLog{mode: "live"}
	env.svc.mu.Unlock()
	defer env.svc.unregisterActiveTask(id)
	env.svc.finalizeTimedOutTasksOnShutdown([]string{id})
	var node, acc, gpu sql.NullString
	var finished sql.NullString
	var dup int
	var logs string
	if err := env.store.SQL.QueryRow(`SELECT winner_node_id,winner_account_id,winner_gpu_type,finished_at,released_duplicates_count,logs_json FROM racer_tasks WHERE id=?`, id).
		Scan(&node, &acc, &gpu, &finished, &dup, &logs); err != nil {
		t.Fatal(err)
	}
	if node.String != "node-1" || acc.String != "acc-r1" || gpu.String != "T4" || dup != 2 {
		t.Errorf("已入池胜卡字段或计数被抹掉：node=%v acc=%v gpu=%v dup=%d", node, acc, gpu, dup)
	}
	if finished.Valid {
		t.Errorf("首胜补查未完成时停机不应写入结束时间，实际 %s", finished.String)
	}
	if !strings.Contains(logs, "release_unconfirmed") {
		t.Errorf("停机排水超时应落盘告警日志：%s", logs)
	}
}

// S53 P1-15（经 S54 P1-49 校准）：重启补查查不清且无真实云端端点时，严禁把中文占位标签写进 endpoint，
// 必须留空 endpoint、显式标记 endpoint_is_label=true 并写 claim_label，同时写入任务日志 review_alert。
func TestS53RestartWarnMatchesUnlocatedContract(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{}, errors.New("清单读取失败")
	}}
	e := newRacerTestEnv(t, a, nil)
	insertSucceededWithOpenClaim(t, e)
	if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	rows, err := e.store.SQL.Query("SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='crashed'")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	ok := false
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(raw), &m)
		acc, _ := m["account_id"].(string)
		ep, _ := m["endpoint"].(string)
		isLabel, _ := m["endpoint_is_label"].(bool)
		label, _ := m["claim_label"].(string)
		if acc == "acc-r1" && ep == "" && isLabel && label != "" && m["mode"] == "live" {
			ok = true
		} else {
			t.Errorf("告警元数据不符合 S54 P1-49 未定位提示契约：%s", raw)
		}
	}
	if !ok {
		t.Error("缺少符合结构化契约的未定位告警")
	}
	var logs string
	_ = e.store.SQL.QueryRow("SELECT logs_json FROM racer_tasks WHERE id='crashed'").Scan(&logs)
	if !strings.Contains(logs, `"review_alert"`) {
		t.Errorf("任务日志缺少 review_alert：%s", logs)
	}
}

// S53 P1-15：当前为演练模式时，重启补查不得读取或操作实机任务的云端账号，也不能把实机任务写成已结束。
func TestS53RestartRecheckSkipsOtherMode(t *testing.T) {
	var reads atomic.Int32
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		reads.Add(1)
		return ReviewSnapshot{}, errors.New("清单读取失败")
	}}
	e := newRacerTestEnv(t, a, nil)
	insertSucceededWithOpenClaim(t, e)
	if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','2026-12-17')`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
		t.Fatal(err)
	}
	var finished bool
	_ = e.store.SQL.QueryRow("SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='crashed'").Scan(&finished)
	if reads.Load() != 0 || finished {
		t.Errorf("演练模式下不应补查实机任务，reads=%d finished=%v", reads.Load(), finished)
	}
}

// S53 P1-04：多区域并发下甲出口代理中断且三次核对干净，应熔断该代理改用同国备胎；
// 同账号乙出口随后换档登记新线索时只跳过本次申请，不能误报待核对与人工核对告警。
func TestS53ProxyIdleTripsBreakerAndSkipsPeerTier(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		regions, req := cliRegionFixture()
		regions.slots[0].Candidates = append(regions.slots[0].Candidates, RegionCandidate{NodeID: "backup", RegionCode: "US"})
		req.RegionCodes = []string{"US", "JP"}
		req.MaxAttempts = 0
		req.ExecuteSync = false
		req.IntervalSeconds = 1
		req.GPUPriority = []string{"T4"}
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
		e := newRacerTestEnv(t, a, regions)
		registerTestCLIAccount(t, e, "acc-r1")
		var first atomic.Bool
		idleDone := make(chan struct{})
		var usedMu = make(chan struct{}, 1)
		var used []string
		var peerErr atomic.Value
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.RegionCode == "US" {
				usedMu <- struct{}{}
				used = append(used, r.CandidateID)
				<-usedMu
			}
			if r.RegionCode == "US" && first.CompareAndSwap(false, true) {
				if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-idle", Accelerator: "T4"}); err != nil {
					return nil, err
				}
				defer close(idleDone)
				return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, colab.ErrCLIProxyIdle)
			}
			if r.RegionCode == "JP" && peerErr.Load() == nil {
				select {
				case <-idleDone:
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				time.Sleep(time.Second)
				// 首档无库存后切换第 2 档，登记新的创建线索。
				err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-peer-tier2", Accelerator: "L4"})
				peerErr.Store([]error{err})
				if err != nil {
					return nil, err
				}
			}
			return nil, colab.ErrNoCapacity
		}
		task, err := e.svc.StartTask(t.Context(), req, "test")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _, _ = e.svc.StopTask(t.Context(), task.ID, "test"); e.svc.tasksWG.Wait() }()
		time.Sleep(5 * time.Minute)
		synctest.Wait()
		for _, l := range logTypes(t, e, task.ID) {
			if l.Type == "release_unconfirmed" || l.Type == "review_alert" {
				t.Errorf("三次核对干净的代理中断不应引发待核对告警：%s %s", l.Type, l.Message)
			}
		}
		usedMu <- struct{}{}
		gotBackup := slices.Contains(used, "backup")
		snapshot := slices.Clone(used)
		<-usedMu
		if !gotBackup {
			t.Errorf("断流代理应被熔断并改用同国备胎，美国出口使用记录=%v", snapshot)
		}
	})
}
