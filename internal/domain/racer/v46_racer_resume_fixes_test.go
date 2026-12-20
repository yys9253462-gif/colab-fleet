package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

// TestV46P1CrossModeOrphanWithoutWinnerTransitionsToQueued 验证 P1-5（#1647 #3）：
// 切换运行模式后，旧模式无胜卡的失联可续跑任务经恢复或失联巡检必须转为 queued 并释放 owner_id，
// 不接触云端，且不再永久残留 running 阻断面板升级。
func TestV46P1CrossModeOrphanWithoutWinnerTransitionsToQueued(t *testing.T) {
	for _, cluster := range []bool{false, true} {
		name := "单机启动恢复"
		if cluster {
			name = "集群失联巡检"
		}
		t.Run(name, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(ReviewRequest) (ReviewSnapshot, error) {
				t.Error("跨模式失联任务绝不得发起云端读取")
				return ReviewSnapshot{}, errors.New("禁止读取")
			}
			a.fn = func(context.Context, AllocateRequest) (*AllocateResult, error) {
				t.Error("跨模式失联任务绝不得发起云端申请")
				return nil, errors.New("禁止申请")
			}
			e := newRacerTestEnv(t, a, nil)
			ctx := t.Context()
			// 当前系统运行模式切换为 simulation，而旧任务属于 live 模式且无待登记胜卡。
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
				t.Fatal(err)
			}
			staleHB := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,owner_id,owner_heartbeat_at,suspend_requested,review_json,created_at)
				VALUES('old-live-running','旧模式无胜卡','running','live',0,0,'dead-owner',?,0,'{}','2026-01-01T00:00:00Z')`, staleHB); err != nil {
				t.Fatal(err)
			}
			next := NewService(e.store, e.svc.vault, e.memBus, core.ModeSimulation, a, nil)
			next.clustered = cluster
			defer next.Shutdown()

			if cluster {
				if err := next.recoverStaleOwners(ctx, time.Now().UTC()); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := next.RecoverInterruptedTasks(ctx); err != nil {
					t.Fatal(err)
				}
			}

			var status, owner string
			var hb *string
			var susp int64
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT status, owner_id, owner_heartbeat_at, suspend_requested FROM racer_tasks WHERE id='old-live-running'`).Scan(&status, &owner, &hb, &susp); err != nil {
				t.Fatal(err)
			}
			if status != "queued" || owner != "" || hb != nil || susp != -1 {
				t.Fatalf("跨模式失联无胜卡任务应转为 queued 并释放所有权，实际 status=%q owner=%q hb=%v suspend_requested=%d", status, owner, hb, susp)
			}
		})
	}
}

// TestV46P1RestoreDistinguishesOwnerLossCorruptAndCancel 验证 P1-6（#1647 #4）：
// 重启恢复 continuous.restore 遇到失权（已删除或被他副本抢占）必须立刻退出并释放 activeLogs/activeCancels 占位；
// 遇到 review_json 损坏（B02-P1-3）时，不限轮任务绝不可落 failed 终态，而是写审计暂停派发等待人工手动停止，
// 收到手动停止后必须及时退出并释放占位，绝不陷入死循环阻塞至进程停机。
func TestV46P1RestoreDistinguishesOwnerLossCorruptAndCancel(t *testing.T) {
	for _, tc := range []struct {
		name       string
		owner      string
		reviewJSON string
		waitStop   bool
	}{
		{name: "已失权被抢占", owner: "another-owner", reviewJSON: `{}`},
		{name: "核对记录损坏", owner: "SELF", reviewJSON: `{not-valid-json`, waitStop: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := newRacerTestEnv(t, nil, nil)
				ctx := t.Context()
				owner := tc.owner
				if owner == "SELF" {
					owner = e.svc.eventSource
				}
				id := "restore-edge-" + tc.name
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,owner_id,owner_heartbeat_at,review_json,created_at)
					VALUES(?,?, 'running','live',0,0,?,'2026-01-01T00:00:00Z',?,'2026-01-01T00:00:00Z')`, id, tc.name, owner, tc.reviewJSON); err != nil {
					t.Fatal(err)
				}
				runCtx, cancel := context.WithCancel(context.Background())
				defer cancel()
				e.svc.mu.Lock()
				e.svc.activeCancels[id] = cancel
				e.svc.mu.Unlock()
				done := make(chan struct{})
				go func() {
					defer close(done)
					e.svc.executeTask(runCtx, id, StartRacerRequest{
						Name:       tc.name,
						OwnerID:    e.svc.eventSource,
						ResumeFrom: &RacerTaskOut{ID: id, Status: "running", Mode: "live", CreatedAt: "2026-01-01T00:00:00Z"},
					}, nil, "system", "live")
				}()

				if tc.waitStop {
					// B02-P1-3：不限轮损坏任务须暂停派发等待人工核对并保持非 failed，直至手动停止再退出。
					synctest.Wait()
					var curStatus string
					if err := e.store.Reader().QueryRowContext(ctx, `SELECT status FROM racer_tasks WHERE id=?`, id).Scan(&curStatus); err != nil {
						t.Fatal(err)
					}
					if curStatus == "failed" {
						t.Fatalf("场景[%s] 不限轮任务遇损坏检查点不应落 failed 终态", tc.name)
					}
					if _, err := e.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='cancelled' WHERE id=?`, id); err != nil {
						t.Fatal(err)
					}
					cancel()
				}

				select {
				case <-done:
				case <-time.After(15 * time.Second):
					t.Fatalf("场景[%s] 恢复协程陷入死循环未退出", tc.name)
				}
				e.svc.mu.RLock()
				leakedCancel := e.svc.activeCancels[id] != nil
				leakedLog := e.svc.activeLogs[id] != nil
				e.svc.mu.RUnlock()
				if leakedCancel || leakedLog {
					t.Fatalf("场景[%s] 退出后泄露占位：activeCancels=%v activeLogs=%v", tc.name, leakedCancel, leakedLog)
				}
			})
		})
	}
}

// TestV46P1WinnerEncryptionInPoolAndPermanentConstraintAndVaultWait 验证 P1-7（#1647 #5）：
// 1. 胜卡已被显卡池纳管且遇保险箱加密故障时，persistWinnerNode 仍直接合并成功，不报 errWinnerEncryption 也不误弃已入池卡；
// 2. 非加密永久数据库约束错退卡后不再每 2 秒无限重抢扣费，而是限流升级并在连续永久拒绝后终止；
// 3. 保险箱故障等待期间，后台 review 找回的多余卡能被及时消费释放，不提前打断 5 分钟自检也不积压 c.ready。
func TestV46P1WinnerEncryptionInPoolAndPermanentConstraintAndVaultWait(t *testing.T) {
	t.Run("已纳管节点遇保险箱故障直接合并成功", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		// 预先由账号同步纳管同端点节点。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,status,mode,colab_endpoint,proxy_token_encrypted,last_heartbeat_at,created_at,updated_at)
			VALUES('synced-node','已同步节点','colab','acc-r1','T4-16GB','running','live','ep-in-pool','enc-old-token','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,max_attempts,owner_id,owner_heartbeat_at,created_at)
			VALUES('t-in-pool','合并测试','running','live',0,?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z')`, e.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		e.svc.encryptTokenFn = func(string) (string, error) { return "", errors.New("保险箱暂不可用") }
		w := &winnerEntry{
			account: candidateAccount{id: "acc-r1", alias: "主力号"},
			res: &AllocateResult{
				AccountID:      "acc-r1",
				Mode:           "live",
				GPUType:        "T4-16GB",
				VerifiedVRAMGB: 16,
				ColabEndpoint:  "ep-in-pool",
				ProxyToken:     "fake-token-not-real",
			},
		}
		nodeID, err := e.svc.persistWinnerNode(ctx, "t-in-pool", w, StartRacerRequest{}, true, 300, core.UTCNowISO())
		if err != nil || nodeID != "synced-node" {
			t.Fatalf("已纳管节点在保险箱故障时应合并保留既有密文并成功提交，实际 nodeID=%q err=%v", nodeID, err)
		}
		var savedEnc string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT proxy_token_encrypted FROM pool_nodes WHERE id='synced-node'`).Scan(&savedEnc); err != nil || savedEnc != "enc-old-token" {
			t.Fatalf("合并后既有加密令牌被破坏：savedEnc=%q err=%v", savedEnc, err)
		}
	})

	t.Run("永久约束错不每2秒循环抢卡退卡", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			e := newRacerTestEnv(t, a, nil)
			if _, err := e.store.SQL.Exec(`CREATE TRIGGER permanent_reject BEFORE INSERT ON pool_nodes BEGIN SELECT RAISE(ABORT,'permanent constraint'); END`); err != nil {
				t.Fatal(err)
			}
			var starts atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				n := starts.Add(1)
				return autoCard(r.AccountID, fmt.Sprintf("perm-%d", n)), nil
			}
			row, err := e.svc.StartTask(t.Context(), StartRacerRequest{GPUPriority: []string{"T4"}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = e.svc.StopTask(t.Context(), row.ID, "test"); e.svc.tasksWG.Wait() }()
			time.Sleep(15 * time.Minute)
			synctest.Wait()
			if starts.Load() > 3 {
				t.Fatalf("永久数据库约束错不应循环短退避反复抢卡退卡，15 分钟内竟然申请了 %d 次", starts.Load())
			}
			got, err := e.svc.GetTask(t.Context(), row.ID)
			if err != nil {
				t.Fatal(err)
			}
			// 不限轮数任务不能因此失败结束：连续拒绝后转为 30 分钟长间隔等待并告警人工处理。
			if got.Status != "running" || got.FinishedAt != nil {
				t.Fatalf("连续永久约束拒绝后应继续等待而非结束任务，实际 status=%s finishedAt=%v starts=%d", got.Status, got.FinishedAt, starts.Load())
			}
			alerted := false
			for _, l := range got.Logs {
				if l.Type == "racer_wait_alert" && strings.Contains(l.Message, "数据库约束拒绝") {
					alerted = true
				}
			}
			if !alerted {
				t.Error("连续永久约束拒绝后应发出等待人工处理的告警")
			}
		})
	})

	t.Run("保险箱自检等待不积压后台review且及时释放多余卡", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r2")
			var selfChecks atomic.Int32
			e.svc.encryptTokenFn = func(plain string) (string, error) {
				if plain == "nexus-vault-self-check" {
					selfChecks.Add(1)
				}
				return "", errors.New("保险箱配置错误")
			}
			var r2Reviews atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r2" && len(q.Claims) > 0 {
					if r2Reviews.Add(1) == 1 {
						// 找回不达标的 T4 多余卡（任务要求 L4-24GB），验证在保险箱等待期能被及时消费并双查释放。
						return ReviewSnapshot{Kind: "legacy", Endpoints: []string{"extra-r2"}, Owned: []*AllocateResult{autoCard("acc-r2", "extra-r2")}}, nil
					}
				}
				return ReviewSnapshot{Kind: "legacy"}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-r2" {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "r2-hash", PostIntent: true})
					r.WebRound.Incomplete(r.AccountID)
					return nil, errors.New("回执不完整")
				}
				card := autoCard(r.AccountID, "r1-vault-fail")
				card.GPUType = "L4-24GB"
				card.VRAMTotalGB = 24
				card.VerifiedVRAMGB = 24
				card.ProxyToken = "fake-token-only"
				return card, nil
			}
			row, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1", "acc-r2"}, GPUPriority: []string{"L4-24GB"}, MinVRAMGB: 24}, "test")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = e.svc.StopTask(t.Context(), row.ID, "test"); e.svc.tasksWG.Wait() }()
			// 推进 2 分钟：保险箱在 5 分钟等待期内，acc-r2 后台 review 30 秒找回的 extra-r2 应已立即双查释放，而非积压在 c.ready。
			time.Sleep(2 * time.Minute)
			synctest.Wait()
			released := a.releasedSnapshot()
			foundExtra := false
			for _, rel := range released {
				if rel.ColabEndpoint == "extra-r2" {
					foundExtra = true
				}
			}
			if !foundExtra {
				t.Fatalf("保险箱等待期间后台 review 找回的 extra-r2 未被消费释放，当前释放列表=%+v", released)
			}
			if selfChecks.Load() > 2 {
				t.Fatalf("保险箱 5 分钟自检等待被 review 事件频繁打断，2 分钟内自检了 %d 次", selfChecks.Load())
			}
		})
	})
}

// TestV46P1ManualEndpointKeepsThreeStableChecksAndNilBaselineAllowsRegistered 验证 P1-8（#1647 #6）：
// 1. ManualEndpoint 首次命中已纳管时绝不提前清库，在第 1~2 次稳定读数期间重启仍保持隔离；
// 2. 无基线（base == nil）时，若可见端点全部属于 s.Registered，matchesBaseline 必须放行（仍拒绝空清单且 Rate!=0）。
func TestV46P1ManualEndpointKeepsThreeStableChecksAndNilBaselineAllowsRegistered(t *testing.T) {
	t.Run("无基线允许全部已纳管端点并拦截空清单扣费", func(t *testing.T) {
		if !matchesBaseline(ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-reg"}, Registered: []string{"ep-reg"}, Rate: 1.96}, nil) {
			t.Fatal("base==nil 时全部可见端点均已登记在 Registered 中应判稳放行")
		}
		if matchesBaseline(ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-reg", "ep-unknown"}, Registered: []string{"ep-reg"}, Rate: 1.96}, nil) {
			t.Fatal("base==nil 时存在未登记端点必须拒绝")
		}
		if matchesBaseline(ReviewSnapshot{Kind: "cli", Endpoints: nil, Rate: 1.96}, nil) {
			t.Fatal("base==nil 时空清单但仍有费率消耗必须拒绝")
		}
	})

	t.Run("人工核对端点在第1至2次稳定读数期重启不绕过三次门槛", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a, e, id := stoppedCheckpoint(t)
			if _, err := e.store.SQL.Exec(`UPDATE racer_tasks SET status='running' WHERE id=?`, id); err != nil {
				t.Fatal(err)
			}
			var resolved atomic.Bool
			var reads atomic.Int32
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if !resolved.Load() {
					return ReviewSnapshot{}, errors.New("上游失联")
				}
				reads.Add(1)
				snap := ReviewSnapshot{Kind: "cli", Owner: "account-fingerprint", Endpoints: []string{"winner-endpoint"}, Registered: []string{"winner-endpoint"}}
				if q.Baseline != nil {
					snap.Owner = q.Baseline.Owner
				}
				return snap, nil
			}
			first := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			if _, err := first.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			time.Sleep(31 * time.Minute)
			synctest.Wait()
			// 转人工后标记已纳管，推进 45 秒仅让后台 review 完成第 1 次稳定读数。
			resolved.Store(true)
			time.Sleep(45 * time.Second)
			synctest.Wait()
			if reads.Load() < 1 || reads.Load() >= 3 {
				t.Fatalf("预期仅完成 1~2 次稳定读数，实际 %d 次", reads.Load())
			}
			first.Shutdown()
			// 验证数据库中 ManualEndpoint 仍未提前清除。
			var raw string
			var cp reviewCheckpoint
			if err := e.store.Reader().QueryRow(`SELECT review_json FROM racer_tasks WHERE id=?`, id).Scan(&raw); err != nil || json.Unmarshal([]byte(raw), &cp) != nil {
				t.Fatal("读取检查点失败")
			}
			if cp.Accounts["acc-r1"] == nil || cp.Accounts["acc-r1"].ManualEndpoint != "winner-endpoint" {
				t.Fatalf("未满三次稳定读数即提前清除了 ManualEndpoint：%s", raw)
			}
		})
	})
}

type fakeExternalBus struct {
	mu      sync.Mutex
	block   chan struct{}
	entries []RacerLogEntry
}

func (b *fakeExternalBus) Publish(ctx context.Context, topic string, payload []byte) error {
	if b.block != nil {
		select {
		case <-b.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if topic == TopicRacerEvents {
		var ev RacerLogEntry
		if json.Unmarshal(payload, &ev) == nil {
			b.mu.Lock()
			b.entries = append(b.entries, ev)
			b.mu.Unlock()
		}
	}
	return nil
}

func (b *fakeExternalBus) Subscribe(context.Context, string) (<-chan bus.Event, func()) {
	ch := make(chan bus.Event)
	return ch, func() {}
}

func (b *fakeExternalBus) Close() error { return nil }

// TestV46P1BroadcastPreservesAlertsOnShutdownAndQueueFull 验证 P1-9（#1647 #8）：
// 停机排水期发出的 review_alert 与 racer_wait_alert 必须保送投递；队列满 256 条时不得淘汰高危告警。
func TestV46P1BroadcastPreservesAlertsOnShutdownAndQueueFull(t *testing.T) {
	t.Run("停机排水期保送计费与等待告警", func(t *testing.T) {
		ext := &fakeExternalBus{}
		svc := NewService(nil, nil, ext, core.ModeLive, nil, nil)
		svc.CloseStreams()
		svc.publishTaskEvent(context.Background(), RacerLogEntry{Mode: "live", TaskID: "t1", AccountID: "a1", Type: "review_alert", Message: "未定位计费告警"}, false)
		svc.publishTaskEvent(context.Background(), RacerLogEntry{Mode: "live", TaskID: "t1", AccountID: "a1", Type: "racer_wait_alert", Message: "等待恢复告警"}, false)
		svc.finishBroadcasts()

		ext.mu.Lock()
		defer ext.mu.Unlock()
		var gotReview, gotWait bool
		for _, ev := range ext.entries {
			if ev.Type == "review_alert" {
				gotReview = true
			}
			if ev.Type == "racer_wait_alert" {
				gotWait = true
			}
		}
		if !gotReview || !gotWait {
			t.Fatalf("停机排水期静默丢弃了跨进程告警：review_alert=%v racer_wait_alert=%v", gotReview, gotWait)
		}
	})

	t.Run("队列满时不淘汰高危告警", func(t *testing.T) {
		ext := &fakeExternalBus{block: make(chan struct{})}
		svc := NewService(nil, nil, ext, core.ModeLive, nil, nil)
		// 先发两条高危告警，再灌满 300 条普通日志挤爆 256 容量队列。
		svc.publishTaskEvent(context.Background(), RacerLogEntry{Mode: "live", TaskID: "t2", AccountID: "a1", Type: "review_alert", Message: "首条重要计费告警"}, false)
		svc.publishTaskEvent(context.Background(), RacerLogEntry{Mode: "live", TaskID: "t2", AccountID: "a1", Type: "racer_wait_alert", Message: "首条重要等待告警"}, false)
		for i := 0; i < broadcastCapacity+40; i++ {
			svc.publishTaskEvent(context.Background(), RacerLogEntry{Mode: "live", TaskID: "t2", Type: "probe", Message: fmt.Sprintf("普通探测-%d", i)}, false)
		}
		close(ext.block)
		svc.finishBroadcasts()

		ext.mu.Lock()
		defer ext.mu.Unlock()
		var gotReview, gotWait bool
		for _, ev := range ext.entries {
			if ev.Type == "review_alert" {
				gotReview = true
			}
			if ev.Type == "racer_wait_alert" {
				gotWait = true
			}
		}
		if !gotReview || !gotWait {
			t.Fatalf("队列满时误淘汰了高危告警：review_alert=%v racer_wait_alert=%v", gotReview, gotWait)
		}
	})
}

// TestV46P1CorruptLogsFallbackTailAndLastTimestamp 验证 P1-10（#1647 #9）：
// 1. GetTask 与 readTaskLogs 在 logs_json 损坏时回退读取 logs_tail_json；
// 2. readTaskLogs 超过 500 条时改用 taskLogTail 保留头部关键告警；
// 3. resumeRecoveryWindow 同时比较 Timestamp 与 LastTimestamp 扣除停机空档。
func TestV46P1CorruptLogsFallbackTailAndLastTimestamp(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	tailLogs := []RacerLogEntry{
		{Type: "task_started", TaskID: "corrupt-1", Attempt: 0, Message: "启动", Timestamp: "2026-01-01T00:00:00Z"},
		{Type: "round_waiting", TaskID: "corrupt-1", Attempt: 7, Message: "等待核对", Timestamp: "2026-01-01T00:01:00Z", LastTimestamp: "2026-01-01T00:08:00Z"},
	}
	rawTail, _ := json.Marshal(tailLogs)
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,logs_json,logs_tail_json,created_at)
		VALUES('corrupt-1','坏日志回退','cancelled','live','{corrupt',?,'2026-01-01T00:00:00Z')`, string(rawTail)); err != nil {
		t.Fatal(err)
	}
	task, err := e.svc.GetTask(ctx, "corrupt-1")
	if err != nil {
		t.Fatalf("GetTask 失败：%v", err)
	}
	if len(task.Logs) != 2 || task.Logs[1].Attempt != 7 {
		t.Fatalf("GetTask 未回退读取 logs_tail_json：%+v", task.Logs)
	}
	logResp, err := e.svc.readTaskLogs(ctx, "corrupt-1")
	if err != nil {
		t.Fatalf("readTaskLogs 遇到坏 logs_json 应回退 logs_tail_json 而非报 500：%v", err)
	}
	if len(logResp.Logs) != 2 || !hasDrainEvent(logResp.Logs, "task_started") {
		t.Fatalf("readTaskLogs 回退尾部日志不完整：%+v", logResp)
	}

	// 验证超过 500 条时保留头部关键告警。
	huge := make([]RacerLogEntry, 0, MaxTaskLogEntries+40)
	huge = append(huge,
		RacerLogEntry{Type: "task_started", TaskID: "huge-1", Message: "开始"},
		RacerLogEntry{Type: "release_unconfirmed", TaskID: "huge-1", AccountID: "acc-r1", Message: "头部释放未确认告警"},
	)
	for i := 0; i < MaxTaskLogEntries+38; i++ {
		huge = append(huge, RacerLogEntry{Type: "probe", TaskID: "huge-1", Message: fmt.Sprintf("探测-%d", i)})
	}
	rawHuge, _ := json.Marshal(huge)
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,logs_json,logs_tail_json,created_at)
		VALUES('huge-1','超限日志','succeeded','live',?,'[]','2026-01-01T00:00:00Z')`, string(rawHuge)); err != nil {
		t.Fatal(err)
	}
	hugeResp, err := e.svc.readTaskLogs(ctx, "huge-1")
	if err != nil {
		t.Fatalf("读取超限日志失败：%v", err)
	}
	if len(hugeResp.Logs) != MaxTaskLogEntries || !hasDrainEvent(hugeResp.Logs, "release_unconfirmed") || !hasDrainEvent(hugeResp.Logs, "task_started") {
		t.Fatalf("readTaskLogs 超限裁剪丢弃了头部关键告警，条数=%d", len(hugeResp.Logs))
	}

	// 验证 resumeRecoveryWindow 同时读取 LastTimestamp 扣除停机空档。
	wonAt := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cpRaw, _ := json.Marshal(reviewCheckpoint{Owned: &pendingWinner{WonAt: wonAt, AccountID: "acc-r1"}})
	now := time.Date(2026, 1, 1, 1, 0, 0, 0, time.UTC) // 停机 52 分钟后重启（最后聚合时间 00:08）
	adjustedRaw, err := resumeRecoveryWindow(string(cpRaw), "", tailLogs, now)
	if err != nil {
		t.Fatal(err)
	}
	var adj reviewCheckpoint
	if err := json.Unmarshal([]byte(adjustedRaw), &adj); err != nil {
		t.Fatal(err)
	}
	// 实际在停机前仅耗去 8 分钟（00:00 -> 00:08），新 WonAt 应距 now 仅 8 分钟，而非只看 Timestamp 的 1 分钟。
	elapsed := now.Sub(adj.Owned.WonAt)
	if elapsed < 7*time.Minute || elapsed > 9*time.Minute {
		t.Fatalf("resumeRecoveryWindow 遗漏了 LastTimestamp，算得已耗时长=%v（预期约 8m）", elapsed)
	}
}

// TestV46P2AbandonWinnerWakesRecoveringGoroutineAndSkipsStaleAlert 验证 P2-17（#1647 #10）：
// 管理员放弃待登记胜卡后立即唤醒阻塞中的本机（及跨副本）收尾协程，释放 activeLogs 占位，
// 紧接着删除任务不再报 409，且绝不对已放弃任务误发 racer_wait_alert。
func TestV46P2AbandonWinnerWakesRecoveringGoroutineAndSkipsStaleAlert(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, e, id := stoppedCheckpoint(t)
		a.read = func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("上游暂时不可用")
		}
		next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer next.Shutdown()
		if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		// 让 recoverWinner 完成首轮查询并进入 30 秒休眠。
		time.Sleep(2 * time.Second)
		synctest.Wait()

		// 管理员放弃待登记（经另一副本也可通过总线唤醒）。
		peer := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		defer peer.Shutdown()
		if err := peer.endPendingWinner(t.Context(), id, nil, "管理员已放弃补登记"); err != nil {
			t.Fatalf("放弃待登记失败：%v", err)
		}

		// 仅推进 2 秒（远小于 30 秒休眠），收尾协程必须已被唤醒并释放 activeLogs。
		time.Sleep(2 * time.Second)
		synctest.Wait()
		if err := next.DeleteTask(t.Context(), id, "admin"); err != nil {
			t.Fatalf("放弃待登记后收尾协程未唤醒释放占位，删任务仍报冲突：%v", err)
		}
	})
}

// TestV46P2LogTailRetainsPerAccountAlerts 验证 P2-18（#1647 #11）：
// 多账号并发产生 release_unconfirmed 与 review_alert 后，超 500 条或 12 条尾部裁剪均按账号维度保留各自最新告警。
func TestV46P2LogTailRetainsPerAccountAlerts(t *testing.T) {
	logs := []RacerLogEntry{
		{Type: "task_started", Message: "开始"},
		{Type: "release_unconfirmed", AccountID: "acc-1", NodeID: "ep-1", Message: "账号1未确认释放"},
		{Type: "review_alert", AccountID: "acc-1", Message: "账号1待核对"},
		{Type: "release_unconfirmed", AccountID: "acc-2", NodeID: "ep-2", Message: "账号2未确认释放"},
		{Type: "review_alert", AccountID: "acc-2", Message: "账号2待核对"},
	}
	for i := 0; i < 600; i++ {
		logs = append(logs, RacerLogEntry{Type: "probe", Message: fmt.Sprintf("探测-%d", i)})
	}
	for _, limit := range []int{MaxTaskLogEntries, listHistoryTaskMaxLogs} {
		trimmed := taskLogTail(logs, limit)
		if len(trimmed) != limit {
			t.Fatalf("limit=%d 裁剪长度不符：%d", limit, len(trimmed))
		}
		for _, want := range []string{"账号1未确认释放", "账号1待核对", "账号2未确认释放", "账号2待核对"} {
			if !slices.ContainsFunc(trimmed, func(e RacerLogEntry) bool { return e.Message == want }) {
				t.Errorf("limit=%d 裁剪丢失了多账号关键告警：%s", limit, want)
			}
		}
	}
}

// TestV46P2LegacyWinnerExpirySuspendModeAndSSECrossModeCursor 验证 P2-19（#1647 #12）：
// 1. 旧模式无 WonAt 且无心跳的遗留待登记胜卡按日志尾部/创建时间超期自动结清；
// 2. suspendIfNeeded 显式填充任务自身 mode，切模式边界下不污染另一模式事件缓冲；
// 3. SSE 跨模式携带上一模式游标重连，既不跳过当前模式回放，也不误发 resync_required。
func TestV46P2LegacyWinnerExpirySuspendModeAndSSECrossModeCursor(t *testing.T) {
	t.Run("遗留无WonAt且无心跳胜卡自动超时结清", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
			t.Fatal(err)
		}
		// 构造旧版无 WonAt 且已挂起清空 owner_heartbeat_at 的 live 模式待登记胜卡（创建时间 2 小时前）。
		oldTime := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339)
		cpRaw := `{"Owned":{"AccountID":"acc-r1","Claim":{"Kind":"cli","Endpoint":"legacy-ep"}},"Accounts":{"acc-r1":{"Isolated":true}}}`
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,owner_id,owner_heartbeat_at,suspend_requested,review_json,logs_json,created_at)
			VALUES('legacy-pw','遗留无时间胜卡','cancelled','live',0,0,'',NULL,-1,?,'[]',?)`, cpRaw, oldTime); err != nil {
			t.Fatal(err)
		}
		next := NewService(e.store, e.svc.vault, e.memBus, core.ModeSimulation, nil, nil)
		defer next.Shutdown()
		if _, err := next.resumeAvailable(ctx, false); err != nil {
			t.Fatal(err)
		}
		got, err := next.GetTask(ctx, "legacy-pw")
		if err != nil {
			t.Fatal(err)
		}
		if got.PendingWinner || got.FinishedAt == nil {
			t.Fatalf("无 WonAt 且无心跳的旧模式遗留胜卡未能自动超时结清：pending=%v finishedAt=%v", got.PendingWinner, got.FinishedAt)
		}
	})

	t.Run("suspendIfNeeded显式使用任务真实模式不串模式缓冲", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		// 数据库当前模式切为 simulation，但任务本身属于 live 且尚未注册 activeLogs。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,owner_id,created_at)
			VALUES('susp-mode','挂起串模式测试','running','live',0,0,?,'2026-01-01T00:00:00Z')`, e.svc.eventSource); err != nil {
			t.Fatal(err)
		}
		if !e.svc.suspendIfNeeded("susp-mode", nil) {
			t.Fatal("预期挂起成功")
		}
		if len(e.svc.RecentEventsForMode("simulation", 10)) != 0 {
			t.Fatalf("live 任务的 task_suspended 污染了 simulation 事件缓冲：%+v", e.svc.RecentEventsForMode("simulation", 10))
		}
		if !hasDrainEvent(e.svc.RecentEventsForMode("live", 10), "task_suspended") {
			t.Fatal("task_suspended 未写入任务真实的 live 事件缓冲")
		}
	})

	t.Run("SSE跨模式携带旧游标不跳回放也不误发gap", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		evLive1 := e.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t-live", Message: "实机日志1"})
		evSim1 := e.svc.publishEvent(ctx, RacerLogEntry{Mode: "simulation", Type: "probe", TaskID: "t-sim", Message: "演练日志1"})

		// 情况 A：携带 simulation 最新游标（等于 beforeSubscribe）连 live 流，不得跳过 live 回放。
		reqA := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode=live&replay=10", nil)
		reqA.Header.Set("Authorization", "Bearer "+e.token)
		reqA.Header.Set("Last-Event-ID", fmt.Sprintf("%d", evSim1.Seq))
		recA := httptest.NewRecorder()
		e.router.ServeHTTP(recA, reqA)
		if !strings.Contains(recA.Body.String(), "实机日志1") {
			t.Fatalf("携带另一模式最新游标连 live 流时被误跳过回放：%s", recA.Body.String())
		}

		// 情况 B：携带 live 较早游标连 simulation 流（simulation 未发生溢出），不得误发 resync_required gap。
		reqB := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode=simulation&replay=10", nil)
		reqB.Header.Set("Authorization", "Bearer "+e.token)
		reqB.Header.Set("Last-Event-ID", fmt.Sprintf("%d", evLive1.Seq))
		recB := httptest.NewRecorder()
		e.router.ServeHTTP(recB, reqB)
		if strings.Contains(recB.Body.String(), "resync_required") || !strings.Contains(recB.Body.String(), "演练日志1") {
			t.Fatalf("跨模式游标连 simulation 流误发 gap 或漏回放：%s", recB.Body.String())
		}
	})
}
