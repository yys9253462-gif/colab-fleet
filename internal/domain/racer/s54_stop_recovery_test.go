package racer

import (
	"context"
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

// TestS54P123RecoverInterruptedRechecksCancelledOpenClaims 验证 P1-23：
// 停止收尾核对期间进程崩溃重启时（status='cancelled' AND finished_at IS NULL 且含未闭合线索、无 Owned），
// RecoverInterruptedTasks 必须先执行只查不申核对、双查释放迟到卡或写入持久化未定位告警与 review_alert 日志，
// 严禁被统一清场直接盖戳写死 finished_at 丢弃未闭合线索。
func TestS54P123RecoverInterruptedRechecksCancelledOpenClaims(t *testing.T) {
	insertCancelledWithOpenClaim := func(t *testing.T, e *racerTestEnv, taskID string, withHeartbeat bool) {
		t.Helper()
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {
				Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-hash"},
				Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-stop-crash", Accelerator: "T4"}},
				Isolated: true,
			},
		}}
		raw, _ := json.Marshal(cp)
		now := time.Now().UTC().Format(time.RFC3339)
		var hb any
		owner := ""
		if withHeartbeat {
			hb = now
			owner = "dead-owner"
		}
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES (?, '停止收尾崩溃', 'cancelled', 'live', ?, ?, 0, 0, ?, ?)`,
			taskID, owner, hb, string(raw), now); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("重启补查释放已取消任务迟到卡后再写终态", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			card := autoCard("acc-r1", "ep-stop-late")
			card.ManagedCLI = true
			card.CLISessionName = "peer-stop-crash"
			return ReviewSnapshot{
				Kind:        "cli",
				Owner:       "owner-hash",
				Endpoints:   []string{"ep-stop-late"},
				Owned:       []*AllocateResult{card},
				BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-stop-crash", Endpoint: "ep-stop-late"}},
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		insertCancelledWithOpenClaim(t, e, "p123-release", true)

		var rev0 int64
		if err := e.store.Reader().QueryRow(`SELECT sync_revision FROM accounts WHERE id='acc-r1'`).Scan(&rev0); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		if reads.Load() == 0 {
			t.Fatal("已取消含未闭合线索任务被统一清场跳过，未触发云端核对（reads=0）")
		}
		released := a.releasedSnapshot()
		if !slices.ContainsFunc(released, func(r ReleaseRequest) bool {
			return r.ColabEndpoint == "ep-stop-late" && r.Reviewed && r.EnforceDoubleCheck
		}) {
			t.Fatalf("未对已取消任务的迟到卡执行双查释放，释放记录=%+v", released)
		}
		var rev1 int64
		if err := e.store.Reader().QueryRow(`SELECT sync_revision FROM accounts WHERE id='acc-r1'`).Scan(&rev1); err != nil {
			t.Fatal(err)
		}
		if rev1 <= rev0 {
			t.Errorf("释放迟到卡后未推进 sync_revision，前=%d 后=%d", rev0, rev1)
		}
		got, err := e.svc.GetTask(t.Context(), "p123-release")
		if err != nil || got.Status != "cancelled" || got.FinishedAt == nil {
			t.Fatalf("核对释放完成后应保持 cancelled 并写入 finished_at，status=%s finished=%v err=%v", got.Status, got.FinishedAt, err)
		}
	})

	t.Run("重启补查查不清时写入未定位告警与review_alert日志后再写终态", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{}, errors.New("测试：云端清单超时")
		}}
		e := newRacerTestEnv(t, a, nil)
		insertCancelledWithOpenClaim(t, e, "p123-warn", true)

		if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		if reads.Load() == 0 {
			t.Fatal("已取消含未闭合线索任务未触发重启补查（reads=0）")
		}
		var metaRaw string
		if err := e.store.Reader().QueryRow(`SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p123-warn'`).Scan(&metaRaw); err != nil {
			t.Fatalf("查不清时缺少持久化未定位告警：%v", err)
		}
		var meta map[string]any
		_ = json.Unmarshal([]byte(metaRaw), &meta)
		if src, _ := meta["source_type"].(string); src != "restart_stop_recheck" {
			t.Errorf("取消态重启补查应标明 source_type='restart_stop_recheck'，实际=%q meta=%s", src, metaRaw)
		}
		if ep, _ := meta["endpoint"].(string); ep != "" {
			t.Errorf("无真实端点时严禁写入中文伪标签，实际=%q", ep)
		}
		got, err := e.svc.GetTask(t.Context(), "p123-warn")
		if err != nil || got.Status != "cancelled" || got.FinishedAt == nil {
			t.Fatalf("写完告警后应保持 cancelled 并落盘 finished_at，status=%s finished=%v err=%v", got.Status, got.FinishedAt, err)
		}
		if !slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool {
			return l.Type == "review_alert" && strings.Contains(l.Message, "停止后核对")
		}) {
			t.Errorf("已取消任务日志缺少 review_alert：%v", got.Logs)
		}
	})

	t.Run("告警写库失败时保留未结清状态不被统一清场误结案", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("清单异常")
		}}
		e := newRacerTestEnv(t, a, nil)
		insertCancelledWithOpenClaim(t, e, "p123-writefail", true)
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_audit_warn BEFORE INSERT ON audit_logs WHEN NEW.action='racer.winner_unlocated' BEGIN SELECT RAISE(ABORT,'disk busy'); END`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		var finished bool
		if err := e.store.Reader().QueryRow(`SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='p123-writefail'`).Scan(&finished); err != nil {
			t.Fatal(err)
		}
		if finished {
			t.Fatal("告警写库失败时严禁被统一清场写死 finished_at")
		}
	})
}

// TestS54P002StopQueuedOpenClaimsTriggersAutoRecheckAndDoesNotSealFinishedAt 验证全项目核心 P0-02：
//  1. 挂起态（status='queued', owner_id=”, owner_heartbeat_at=NULL）含未闭合创建线索的不限轮任务调用 StopTask 时，
//     严禁直接写死 finished_at，返回文案必须提示后台自动核对，且核对完成前阻断同账号重抢与删除；
//  2. 重启调用 RecoverInterruptedTasks 或后台 RunSuspendedRecovery 自动触发只查不申核对、双查释放迟到卡或登记持久化告警后再写 finished_at；
//  3. StopTask 全停（taskID=""）与仅含 ManualEndpoint 的挂起任务均受同等保护；
//  4. 无未闭合线索（含 Claims 全为 Resolved:true）的普通挂起任务停止时仍立即落盘 finished_at。
func TestS54P002StopQueuedOpenClaimsTriggersAutoRecheckAndDoesNotSealFinishedAt(t *testing.T) {
	t.Run("真实启动_代理中断落盘线索_挂起_手停_不写死终态并经恢复核对释卡", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var reads atomic.Int32
			var lateVisible atomic.Bool
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if lateVisible.Load() {
					reads.Add(1)
					card := autoCard("acc-r1", "ep-p0-late")
					card.ManagedCLI = true
					card.CLISessionName = "nexus-p0-open"
					return ReviewSnapshot{
						Kind:        "cli",
						Owner:       "owner-p0",
						Endpoints:   []string{"ep-p0-late"},
						Owned:       []*AllocateResult{card},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "nexus-p0-open", Endpoint: "ep-p0-late"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-p0"}, nil
			}
			var calls atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if calls.Add(1) == 1 {
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "nexus-p0-open", Accelerator: "T4"}); err != nil {
						return nil, err
					}
					return nil, errors.Join(colab.ErrRuntimeCleanupUnconfirmed, colab.ErrCLIProxyIdle)
				}
				return nil, colab.ErrNoCapacity
			}
			e := newRacerTestEnv(t, a, nil)
			registerTestCLIAccount(t, e, "acc-r1")

			task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				AccountIDs:      []string{"acc-r1"},
				GPUPriority:     []string{"T4-16GB"},
				IntervalSeconds: 1,
			}, "admin")
			if err != nil {
				t.Fatal(err)
			}
			time.Sleep(3 * time.Second)
			synctest.Wait()

			// 模拟优雅停机或升级挂起：任务落为 status='queued', owner_id='', owner_heartbeat_at=NULL，仍持有未闭合线索。
			e.svc.Shutdown()
			e.svc.tasksWG.Wait()

			queued, err := e.svc.GetTask(t.Context(), task.ID)
			if err != nil || queued.Status != "queued" || queued.FinishedAt != nil {
				t.Fatalf("测试前提失败：挂起后应为 queued 且无 finished_at，status=%s finished=%v err=%v", queued.Status, queued.FinishedAt, err)
			}

			// 模拟新实例启动后但在重新接管前，管理员点击停止任务。
			next := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
			defer next.Shutdown()
			lateVisible.Store(true)

			stopRes, err := next.StopTask(t.Context(), task.ID, "admin")
			if err != nil {
				t.Fatal(err)
			}
			if stopRes.StoppedCount != 1 {
				t.Fatalf("预期停止 1 个挂起任务，实际=%d", stopRes.StoppedCount)
			}
			if !strings.Contains(stopRes.Message, "自动核对") {
				t.Errorf("停止文案必须明确提示后台自动核对未闭合线索，实际=%q", stopRes.Message)
			}
			afterStop, err := next.GetTask(t.Context(), task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if afterStop.Status != "cancelled" || afterStop.FinishedAt != nil {
				t.Fatalf("P0-02 复现：挂起含未闭合线索任务被 StopTask 直接写死 finished_at！status=%s finished=%v", afterStop.Status, afterStop.FinishedAt)
			}
			// 核对完成前严禁穿透发起同账号新抢卡或提前删除任务。
			if _, err := next.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1}, "admin"); !errors.Is(err, ErrTaskConflict) {
				t.Errorf("未闭合线索自动核对完成前同账号 StartTask 必须被拦截，实际 err=%v", err)
			}
			if err := next.DeleteTask(t.Context(), task.ID, "admin"); !errors.Is(err, ErrTaskConflict) {
				t.Errorf("未闭合线索自动核对完成前 DeleteTask 必须被拦截，实际 err=%v", err)
			}

			// 进入恢复补查闭环：必须只查不申核对并双查释放迟到卡，完成后再写 finished_at。
			if _, err := next.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}
			if reads.Load() == 0 {
				t.Fatal("恢复补查未执行云端复核（reads=0）")
			}
			released := a.releasedSnapshot()
			if !slices.ContainsFunc(released, func(r ReleaseRequest) bool {
				return r.ColabEndpoint == "ep-p0-late" && r.Reviewed && r.EnforceDoubleCheck
			}) {
				t.Fatalf("未对挂起手停任务的云端迟到卡执行双查释放，释放列表=%+v", released)
			}
			settled, err := next.GetTask(t.Context(), task.ID)
			if err != nil || settled.Status != "cancelled" || settled.FinishedAt == nil {
				t.Fatalf("核对释放完成后应保持 cancelled 并落盘 finished_at，status=%s finished=%v err=%v", settled.Status, settled.FinishedAt, err)
			}
		})
	})

	t.Run("RunSuspendedRecovery运行中_手停挂起任务立即自动核对并写未定位告警", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var reads atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
				reads.Add(1)
				return ReviewSnapshot{}, errors.New("测试：云端暂时不可达")
			}}
			e := newRacerTestEnv(t, a, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {
					Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-p0"},
					Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-bg-stop", Accelerator: "T4"}},
					Isolated: true,
				},
			}}
			raw, _ := json.Marshal(cp)
			now := time.Now().UTC().Format(time.RFC3339)
			// 挂起任务（suspend_requested > now 模拟升级租约窗口内被管理员手停）。
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, suspend_requested, review_json, created_at
			) VALUES ('p002-bg', '升级挂起手停', 'queued', 'live', 0, 0, '', NULL, ?, ?, ?)`,
				time.Now().Add(5*time.Minute).Unix(), string(raw), now); err != nil {
				t.Fatal(err)
			}

			done := make(chan struct{})
			go func() {
				defer close(done)
				e.svc.RunSuspendedRecovery(ctx)
			}()
			synctest.Wait()

			// 管理员点击停止全部（taskID="" 覆盖全停路径）。
			res, err := e.svc.StopTask(t.Context(), "", "admin")
			if err != nil || res.StoppedCount != 1 {
				t.Fatalf("停止挂起任务失败：res=%+v err=%v", res, err)
			}
			// 仅推进 1 秒（远小于 10 秒轮询周期），唤醒机制应立刻驱动自动核对完成。
			time.Sleep(time.Second)
			synctest.Wait()

			cancel()
			<-done

			if reads.Load() == 0 {
				t.Fatal("RunSuspendedRecovery 未自动核对刚停止的挂起未闭合线索任务")
			}
			var audits int
			if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p002-bg'`).Scan(&audits); err != nil || audits != 1 {
				t.Fatalf("查不清时应落盘持久化未定位告警，audits=%d err=%v", audits, err)
			}
			got, err := e.svc.GetTask(t.Context(), "p002-bg")
			if err != nil || got.Status != "cancelled" || got.FinishedAt == nil {
				t.Fatalf("自动核对落盘告警后应写 finished_at，status=%s finished=%v err=%v", got.Status, got.FinishedAt, err)
			}
		})
	})

	t.Run("仅含ManualEndpoint的挂起任务手停不写死且全闭合挂起任务仍立即结清", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		cpManual, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {ManualEndpoint: "ep-manual-only", Isolated: true},
		}})
		cpResolved, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "done-claim", Resolved: true}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(id,name,status,mode,max_attempts,zero_cu_t4,owner_id,owner_heartbeat_at,suspend_requested,review_json,created_at)
			VALUES ('p002-manual','人工端点','queued','live',0,0,'',NULL,-1,?,?),
			       ('p002-clean','全已闭合','queued','live',0,0,'',NULL,-1,?,?)`,
			string(cpManual), now, string(cpResolved), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.StopTask(t.Context(), "", "admin"); err != nil {
			t.Fatal(err)
		}
		mTask, err := e.svc.GetTask(t.Context(), "p002-manual")
		if err != nil || mTask.Status != "cancelled" || mTask.FinishedAt != nil {
			t.Fatalf("含 ManualEndpoint 的挂起任务停止时严禁写死 finished_at：status=%s finished=%v err=%v", mTask.Status, mTask.FinishedAt, err)
		}
		cTask, err := e.svc.GetTask(t.Context(), "p002-clean")
		if err != nil || cTask.Status != "cancelled" || cTask.FinishedAt == nil {
			t.Fatalf("无未闭合线索（全 Resolved:true）的挂起任务停止时应立即落盘 finished_at：status=%s finished=%v err=%v", cTask.Status, cTask.FinishedAt, err)
		}
	})
}

// TestS54P272CrossModeHeldAndWriteFailureAutoRetryRecovery 验证 P2-72：
//  1. 实机模式含未闭合线索的 succeeded 未结清任务在演练模式重启留置时，必须交还已死旧执行者的 owner_id 与 owner_heartbeat_at，
//     不再命中 UnsettledTaskSQL 与 install.sh 升级门禁阻断演练模式面板升级；
//  2. 不重启直接切回实机模式后，单机 RunSuspendedRecovery 必须在 10 秒内自动重试补查、释放迟到卡并写入 finished_at；
//  3. 告警写库瞬时失败留置的任务，在数据库恢复后同样由 RunSuspendedRecovery 自动重试补查落盘告警并结清。
func TestS54P272CrossModeHeldAndWriteFailureAutoRetryRecovery(t *testing.T) {
	t.Run("跨模式留置实机succeeded释放死执行权不阻断演练升级且切回实机自动收尾", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var reads atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
				reads.Add(1)
				card := autoCard("acc-r1", "ep-p272-late")
				card.ManagedCLI = true
				card.CLISessionName = "peer-p272"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"ep-p272-late"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-p272", Endpoint: "ep-p272-late"}},
				}, nil
			}}
			e := newRacerTestEnv(t, a, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			now := time.Now().UTC().Format(time.RFC3339)
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-p272"}}},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES ('p272-live-held', '跨模式留置', 'succeeded', 'live', 0, 0, 'dead-owner', ?, ?, ?)`, now, string(cp), now); err != nil {
				t.Fatal(err)
			}
			// 切至演练模式重启。
			if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, now); err != nil {
				t.Fatal(err)
			}
			if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
				t.Fatal(err)
			}
			if reads.Load() != 0 {
				t.Fatalf("演练模式下绝不得访问实机云端，reads=%d", reads.Load())
			}
			// 校验跨模式留置已交还死执行权（owner_id=''、owner_heartbeat_at=NULL），
			// 且演练模式面板升级门禁（与 app 组按当前激活模式豁免跨模式已交权无心跳留置对齐）与 install.sh:2288 均不再被该留置行阻断。
			var heldOwner string
			var heldHB, heldFin *string
			if err := e.store.Reader().QueryRow(`SELECT COALESCE(owner_id,''), owner_heartbeat_at, finished_at FROM racer_tasks WHERE id='p272-live-held'`).Scan(&heldOwner, &heldHB, &heldFin); err != nil {
				t.Fatal(err)
			}
			if heldOwner != "" || heldHB != nil || heldFin != nil {
				t.Fatalf("跨模式留置应交还死执行权并保留未结清，实际 owner=%q hb=%v fin=%v", heldOwner, heldHB, heldFin)
			}
			var blocksPanelUpgrade bool
			if err := e.store.Reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE (`+UnsettledTaskSQL+`
				AND NOT (status='queued' AND max_attempts=0 AND zero_cu_t4=0 AND owner_id='' AND suspend_requested>? AND NOT (`+PendingWinnerSQL+`))
				AND NOT (mode<>? AND status IN ('cancelled','succeeded') AND owner_id='' AND COALESCE(owner_heartbeat_at,'')='' AND NOT (`+PendingWinnerSQL+`)))
				OR (`+PendingWinnerSQL+`))`, time.Now().Unix(), "simulation").Scan(&blocksPanelUpgrade); err != nil {
				t.Fatal(err)
			}
			if blocksPanelUpgrade {
				t.Fatal("P2-72 复现：演练模式下跨模式留置的实机 succeeded 任务仍阻断在线升级门禁")
			}
			var blocksInstallSh bool
			if err := e.store.Reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE status IN ('cancelled','succeeded') AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>'')`).Scan(&blocksInstallSh); err != nil {
				t.Fatal(err)
			}
			if blocksInstallSh {
				t.Fatal("P2-72 复现：演练模式下留置的实机 succeeded 任务仍带旧心跳阻断 install.sh 升级门禁")
			}

			// 启动后台 RunSuspendedRecovery，不重启服务直接切回实机模式，10 秒内必须自动补查释卡并结清。
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.svc.RunSuspendedRecovery(ctx)
			}()
			synctest.Wait()
			if _, err := e.store.SQL.Exec(`UPDATE system_settings SET value_json='"live"' WHERE key='runtime_mode'`); err != nil {
				t.Fatal(err)
			}
			time.Sleep(11 * time.Second)
			synctest.Wait()
			cancel()
			<-done

			if reads.Load() == 0 {
				t.Fatal("切回实机模式后 RunSuspendedRecovery 未在 10 秒内自动重试补查")
			}
			if !slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool { return r.ColabEndpoint == "ep-p272-late" }) {
				t.Fatalf("切回实机模式后未自动释放迟到卡，释放记录=%+v", a.releasedSnapshot())
			}
			got, err := e.svc.GetTask(t.Context(), "p272-live-held")
			if err != nil || got.Status != "succeeded" || got.FinishedAt == nil {
				t.Fatalf("切回实机模式补查收尾后应写入 finished_at，status=%s finished=%v err=%v", got.Status, got.FinishedAt, err)
			}
		})
	})

	t.Run("告警写库失败留置后数据库恢复由RunSuspendedRecovery自动重试结清", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{}, errors.New("测试：云端清单错误")
			}}
			e := newRacerTestEnv(t, a, nil)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			now := time.Now().UTC().Format(time.RFC3339)
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-wfail"}}},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES ('p272-wfail', '写库失败留置', 'succeeded', 'live', 0, 0, 'dead-owner', ?, ?, ?)`, now, string(cp), now); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_p272_audit BEFORE INSERT ON audit_logs WHEN NEW.action='racer.winner_unlocated' BEGIN SELECT RAISE(ABORT,'transient db fail'); END`); err != nil {
				t.Fatal(err)
			}
			if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
				t.Fatal(err)
			}
			var finBefore bool
			if err := e.store.Reader().QueryRow(`SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='p272-wfail'`).Scan(&finBefore); err != nil || finBefore {
				t.Fatalf("告警写库失败后应保持未结清等待重试，finished=%v err=%v", finBefore, err)
			}
			// 解除数据库故障并启动后台周期恢复。
			if _, err := e.store.SQL.Exec(`DROP TRIGGER block_p272_audit`); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.svc.RunSuspendedRecovery(ctx)
			}()
			time.Sleep(11 * time.Second)
			synctest.Wait()
			cancel()
			<-done

			got, err := e.svc.GetTask(t.Context(), "p272-wfail")
			if err != nil || got.FinishedAt == nil {
				t.Fatalf("数据库恢复后 RunSuspendedRecovery 应自动补写告警并结清，finished=%v err=%v", got.FinishedAt, err)
			}
			var warns int
			if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p272-wfail'`).Scan(&warns); err != nil || warns != 1 {
				t.Fatalf("数据库恢复后应补落 1 条持久化告警，实际=%d err=%v", warns, err)
			}
		})
	})
}

// TestS54S53P202RestartRecheckBudgetAndCancelNoStartupBlock 验证 S53-P2-02：
// 1. 重启补查读取清单阻塞时，必须立即响应调用方 ctx 取消/总超时预算，绝不忽略 ctx 死等 25 秒阻塞启动；
// 2. 重启补查释放迟到卡阻塞时，必须响应启动超时预算与取消（不被 releaseWithGuard 的 WithoutCancel 卡死 3 分钟）；
// 3. 超时/取消截断的补查任务必须留置为未结清（不被统一清场误写死 finished_at），由后台 RunSuspendedRecovery 接力完成。
func TestS54S53P202RestartRecheckBudgetAndCancelNoStartupBlock(t *testing.T) {
	t.Run("清单查询阻塞时响应ctx取消并在取消后留置交后台接力", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var blockRead atomic.Bool
			blockRead.Store(true)
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				// 模拟上游挂起超过 20 秒，若未绑定外层 ctx 取消将至少卡满 25 秒。
				if blockRead.Load() {
					time.Sleep(20 * time.Second)
					return ReviewSnapshot{}, errors.New("慢查询最终失败")
				}
				card := autoCard("acc-r1", "ep-s53p202-1")
				card.ManagedCLI = true
				card.CLISessionName = "peer-slow"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"ep-s53p202-1"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-slow", Endpoint: "ep-s53p202-1"}},
				}, nil
			}
			// 包装 ReviewAllocation 使其能感知 context 取消（真实 provider 如 colab 会感知 ctx.Done()）。
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					if blockRead.Load() {
						select {
						case <-ctx.Done():
							return ReviewSnapshot{}, ctx.Err()
						case <-time.After(20 * time.Second):
							return ReviewSnapshot{}, errors.New("慢查询最终失败")
						}
					}
					return a.read(q)
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			now := time.Now().UTC().Format(time.RFC3339)
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-slow"}}},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES ('s53p202-read', '启动慢查询', 'succeeded', 'live', 0, 0, 'dead-owner', ?, ?, ?)`, now, string(cp), now); err != nil {
				t.Fatal(err)
			}

			start := time.Now()
			shortCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			_, _ = e.svc.RecoverInterruptedTasks(shortCtx)
			elapsed := time.Since(start)
			if elapsed >= 5*time.Second {
				t.Fatalf("S53-P2-02 复现：重启补查未响应调用方 ctx 超时，耗时=%v（阻塞启动健康检查）", elapsed)
			}
			// 超时留置的任务绝不可被统一清场提前写死 finished_at。
			var finAfterTimeout bool
			if err := e.store.Reader().QueryRow(`SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='s53p202-read'`).Scan(&finAfterTimeout); err != nil {
				t.Fatal(err)
			}
			if finAfterTimeout {
				t.Fatal("启动补查因超时/取消中断后不应提前写死 finished_at 丢弃未闭合线索")
			}

			// 恢复网络后由 RunSuspendedRecovery 后台接力完成释放与结清。
			blockRead.Store(false)
			bgCtx, bgCancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.svc.RunSuspendedRecovery(bgCtx)
			}()
			time.Sleep(time.Second)
			synctest.Wait()
			bgCancel()
			<-done

			if !slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool { return r.ColabEndpoint == "ep-s53p202-1" }) {
				t.Fatalf("后台 RunSuspendedRecovery 未接力释放超时留置任务的迟到卡，释放=%+v", a.releasedSnapshot())
			}
			got, err := e.svc.GetTask(t.Context(), "s53p202-read")
			if err != nil || got.FinishedAt == nil {
				t.Fatalf("后台接力释放完成后应写入 finished_at，finished=%v err=%v", got.FinishedAt, err)
			}
		})
	})

	t.Run("释放迟到卡阻塞时响应启动取消预算不卡3分钟并交后台接力", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var blockRel atomic.Bool
			blockRel.Store(true)
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				card := autoCard("acc-r1", "ep-s53p202-rel")
				card.ManagedCLI = true
				card.CLISessionName = "peer-slow-rel"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"ep-s53p202-rel"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-slow-rel", Endpoint: "ep-s53p202-rel"}},
				}, nil
			}
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				releaseCtx: func(ctx context.Context, req ReleaseRequest) (bool, error) {
					if blockRel.Load() {
						select {
						case <-ctx.Done():
							return false, ctx.Err()
						case <-time.After(2 * time.Minute):
							return false, errors.New("慢释放超时")
						}
					}
					return a.Release(ctx, req)
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			now := time.Now().UTC().Format(time.RFC3339)
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-slow-rel"}}},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES ('s53p202-rel', '启动慢释放', 'succeeded', 'live', 0, 0, 'dead-owner', ?, ?, ?)`, now, string(cp), now); err != nil {
				t.Fatal(err)
			}

			start := time.Now()
			shortCtx, cancel := context.WithTimeout(t.Context(), 500*time.Millisecond)
			defer cancel()
			_, _ = e.svc.RecoverInterruptedTasks(shortCtx)
			elapsed := time.Since(start)
			if elapsed >= 5*time.Second {
				t.Fatalf("S53-P2-02 复现：启动补查释放迟到卡未响应取消/超时预算，耗时=%v（被 WithoutCancel 卡死）", elapsed)
			}
			var finAfterTimeout bool
			if err := e.store.Reader().QueryRow(`SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='s53p202-rel'`).Scan(&finAfterTimeout); err != nil {
				t.Fatal(err)
			}
			if finAfterTimeout {
				t.Fatal("启动慢释放被截断后应保留未结清状态，由后台接力释放")
			}

			blockRel.Store(false)
			bgCtx, bgCancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.svc.RunSuspendedRecovery(bgCtx)
			}()
			time.Sleep(time.Second)
			synctest.Wait()
			bgCancel()
			<-done

			if !slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool { return r.ColabEndpoint == "ep-s53p202-rel" }) {
				t.Fatalf("后台 RunSuspendedRecovery 未接力完成迟到卡释放，释放=%+v", a.releasedSnapshot())
			}
			got, err := e.svc.GetTask(t.Context(), "s53p202-rel")
			if err != nil || got.FinishedAt == nil {
				t.Fatalf("后台接力释放后应写入 finished_at，finished=%v err=%v", got.FinishedAt, err)
			}
		})
	})

	t.Run("外部ctx未取消时启动总预算仍保护监听就绪且多账号部分核清不丢成果", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var blockSecond atomic.Bool
			blockSecond.Store(true)
			var acc1Reads, acc2Reads atomic.Int32
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					if q.AccountID == "acc-r1" {
						acc1Reads.Add(1)
						card := autoCard("acc-r1", "ep-acc1")
						card.ManagedCLI = true
						card.CLISessionName = "peer-1"
						return ReviewSnapshot{
							Kind:        "cli",
							Endpoints:   []string{"ep-acc1"},
							Owned:       []*AllocateResult{card},
							BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-1", Endpoint: "ep-acc1"}},
						}, nil
					}
					acc2Reads.Add(1)
					if blockSecond.Load() {
						select {
						case <-ctx.Done():
							return ReviewSnapshot{}, ctx.Err()
						case <-time.After(30 * time.Second):
							return ReviewSnapshot{}, errors.New("慢账号")
						}
					}
					card := autoCard("acc-r2", "ep-acc2")
					card.ManagedCLI = true
					card.CLISessionName = "peer-2"
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-acc2"},
						Owned:       []*AllocateResult{card},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-2", Endpoint: "ep-acc2"}},
					}, nil
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			registerTestCLIAccount(t, e, "acc-r2")
			e.svc.startupRecheckBudget = 2 * time.Second
			now := time.Now().UTC().Format(time.RFC3339)
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-1"}}},
				"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-2"}}},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES ('s53p202-budget', '多账号启动总预算', 'succeeded', 'live', 0, 0, 'dead-owner', ?, ?, ?)`, now, string(cp), now); err != nil {
				t.Fatal(err)
			}

			start := time.Now()
			if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatalf("启动总预算留置不应返回致命错误：%v", err)
			}
			if elapsed := time.Since(start); elapsed >= 5*time.Second {
				t.Fatalf("启动总预算未生效，耗时=%v", elapsed)
			}
			// 任务应留置未结清，且 acc-r1 已释放完并从检查点剔除。
			var finMid bool
			if err := e.store.Reader().QueryRow(`SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='s53p202-budget'`).Scan(&finMid); err != nil || finMid {
				t.Fatalf("部分完成后超预算应保持未结清，finished=%v err=%v", finMid, err)
			}
			// 后台接力只查 acc-r2，不再重复查已核清的 acc-r1，也不对 acc-r1 误报。
			blockSecond.Store(false)
			bgCtx, bgCancel := context.WithCancel(t.Context())
			done := make(chan struct{})
			go func() {
				defer close(done)
				e.svc.RunSuspendedRecovery(bgCtx)
			}()
			time.Sleep(time.Second)
			synctest.Wait()
			bgCancel()
			<-done

			if acc1Reads.Load() != 1 || acc2Reads.Load() != 2 {
				t.Errorf("预期 acc-r1 仅查 1 次（已持久化核清）、acc-r2 查 2 次（启动超时+后台接力），实际 acc1=%d acc2=%d", acc1Reads.Load(), acc2Reads.Load())
			}
			got, err := e.svc.GetTask(t.Context(), "s53p202-budget")
			if err != nil || got.FinishedAt == nil {
				t.Fatalf("后台接力完成后应写入 finished_at，finished=%v err=%v", got.FinishedAt, err)
			}
			var warns int
			if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s53p202-budget'`).Scan(&warns); err != nil || warns != 0 {
				t.Fatalf("两账号均已释放后不应产生任何未定位告警，warns=%d err=%v", warns, err)
			}
		})
	})
}

// TestS54REV101UnsettledTaskSQLSymmetryAndCrossModeRelease 验证 REV1-01：
//  1. 同模式含未闭合线索的 succeeded 任务在启动超预算或集群失联回收写库失败清心跳留置后，
//     必须与 cancelled 任务完全对称，继续受 UnsettledTaskSQL 保护（拦截同账号 StartTask、DeleteTask 与同模式升级门禁）；
//  2. 跨模式留置的 succeeded 与 cancelled 未闭合线索任务均会交还死执行权（owner_id=”, owner_heartbeat_at=NULL），
//     在按当前激活模式豁免跨模式无心跳留置的升级门禁（与 app 组 panelUpdateTasksIdle/verifyPanelRacesSuspended 对齐）
//     及 install.sh:2288 门禁下均不阻断另一模式在线升级；切回原模式后在补查完成前仍受原模式并发与升级门禁保护。
func TestS54REV101UnsettledTaskSQLSymmetryAndCrossModeRelease(t *testing.T) {
	// 与 app 组 REV1-01 契约（#1989/#1995）逐字对齐的跨模式无心跳留置豁免条件。
	const crossModeHeldExemptSQL = `mode <> ? AND status IN ('cancelled','succeeded') AND owner_id = '' AND COALESCE(owner_heartbeat_at, '') = '' AND NOT (` + PendingWinnerSQL + `)`

	panelBlocksForMode := func(t *testing.T, e *racerTestEnv, activeMode string) (idleBlocks, suspendBlocks bool) {
		t.Helper()
		if err := e.store.Reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE (`+UnsettledTaskSQL+`
			AND (status='cancelled' OR max_attempts<>0 OR zero_cu_t4<>0 OR finished_at IS NOT NULL)
			AND NOT (`+crossModeHeldExemptSQL+`))
			OR (`+PendingWinnerSQL+`))`, activeMode).Scan(&idleBlocks); err != nil {
			t.Fatal(err)
		}
		if err := e.store.Reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE (`+UnsettledTaskSQL+`
			AND NOT (status='queued' AND max_attempts=0 AND zero_cu_t4=0 AND owner_id='' AND suspend_requested>? AND NOT (`+PendingWinnerSQL+`))
			AND NOT (`+crossModeHeldExemptSQL+`))
			OR (`+PendingWinnerSQL+`))`, time.Now().Unix(), activeMode).Scan(&suspendBlocks); err != nil {
			t.Fatal(err)
		}
		return idleBlocks, suspendBlocks
	}

	t.Run("同模式succeeded超启动预算清心跳留置后仍拦截并发启动与删除及同模式升级", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, _ ReviewRequest) (ReviewSnapshot, error) {
					select {
					case <-ctx.Done():
						return ReviewSnapshot{}, ctx.Err()
					case <-time.After(30 * time.Second):
						return ReviewSnapshot{}, errors.New("慢清单")
					}
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			now := time.Now().UTC().Format(time.RFC3339)
			cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-rev101-succ"}}},
			}})
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, account_ids_json, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES ('rev101-succ-held', '同模式超预算留置', 'succeeded', 'live', '["acc-r1"]', 0, 0, 'dead-owner', ?, ?, ?)`, now, string(cp), now); err != nil {
				t.Fatal(err)
			}

			e.svc.startupRecheckBudget = 500 * time.Millisecond
			if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}

			var owner string
			var hb, fin *string
			if err := e.store.Reader().QueryRow(`SELECT COALESCE(owner_id,''), owner_heartbeat_at, finished_at FROM racer_tasks WHERE id='rev101-succ-held'`).Scan(&owner, &hb, &fin); err != nil {
				t.Fatal(err)
			}
			if owner != "" || hb != nil || fin != nil {
				t.Fatalf("启动超时留置应释放死执行权并保持未结清，实际 owner=%q hb=%v fin=%v", owner, hb, fin)
			}
			if _, err := e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1}, "admin"); !errors.Is(err, ErrTaskConflict) {
				t.Fatalf("REV1-01 复现：同模式 succeeded 清心跳留置任务脱离 UnsettledTaskSQL 保护，同账号 StartTask 未被拦截，实际 err=%v", err)
			}
			if err := e.svc.DeleteTask(t.Context(), "rev101-succ-held", "admin"); !errors.Is(err, ErrTaskConflict) {
				t.Fatalf("REV1-01 复现：同模式 succeeded 清心跳留置任务脱离 UnsettledTaskSQL 保护，DeleteTask 未被拦截，实际 err=%v", err)
			}
			_, suspendBlocks := panelBlocksForMode(t, e, "live")
			if !suspendBlocks {
				t.Fatal("REV1-01 复现：同模式 succeeded 清心跳留置任务脱离 verifyPanelRacesSuspended 同模式升级门禁保护")
			}
		})
	})

	t.Run("集群失联回收succeeded告警写库失败清心跳留置后仍拦截同账号新开抢与删除", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("测试：云端清单错误")
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC()
		stale := now.Add(-6 * time.Minute).Format(time.RFC3339)
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-rev101-cluster"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, account_ids_json, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('rev101-cluster-succ', '集群失联写失败', 'succeeded', 'live', '["acc-r1"]', 0, 0, 'dead-rep', ?, ?, ?)`, stale, string(cp), stale); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_rev101_warn BEFORE INSERT ON audit_logs WHEN NEW.action='racer.winner_unlocated' BEGIN SELECT RAISE(ABORT,'db busy'); END`); err != nil {
			t.Fatal(err)
		}
		peer := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		peer.clustered = true
		defer peer.Shutdown()

		_ = peer.recoverStaleOwners(t.Context(), now)

		if _, err := peer.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1}, "admin"); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("REV1-01 复现：集群失联回收 succeeded 告警写库失败清心跳后，同账号 StartTask 未被拦截，实际 err=%v", err)
		}
		if err := peer.DeleteTask(t.Context(), "rev101-cluster-succ", "admin"); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("REV1-01 复现：集群失联回收 succeeded 告警写库失败清心跳后，DeleteTask 未被拦截，实际 err=%v", err)
		}
	})

	t.Run("跨模式留置succeeded与cancelled完全对称_不阻断另一模式升级且切回原模式恢复保护", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("测试：切回前不应触发")
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		cpSucc, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-cross-succ"}}},
		}})
		cpCancel, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-cross-cancel"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, account_ids_json, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('rev101-cross-succ', '跨模式胜出', 'succeeded', 'live', '["acc-r1"]', 0, 0, 'dead-owner', ?, ?, ?),
		         ('rev101-cross-cancel', '跨模式取消', 'cancelled', 'live', '["acc-r1"]', 0, 0, 'dead-owner', ?, ?, ?)`,
			now, string(cpSucc), now, now, string(cpCancel), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
			t.Fatal(err)
		}
		// 两条跨模式任务均必须交还死执行权且保留未结清。
		for _, id := range []string{"rev101-cross-succ", "rev101-cross-cancel"} {
			var owner string
			var hb, fin *string
			if err := e.store.Reader().QueryRow(`SELECT COALESCE(owner_id,''), owner_heartbeat_at, finished_at FROM racer_tasks WHERE id=?`, id).Scan(&owner, &hb, &fin); err != nil {
				t.Fatal(err)
			}
			if owner != "" || hb != nil || fin != nil {
				t.Fatalf("跨模式任务 %s 应释放死执行权并保留未结清，owner=%q hb=%v fin=%v", id, owner, hb, fin)
			}
		}
		// 演练模式下：两处面板门禁与 install.sh:2288 均必须放行。
		idleBlocks, suspendBlocks := panelBlocksForMode(t, e, "simulation")
		if idleBlocks || suspendBlocks {
			t.Fatalf("跨模式留置的实机 succeeded/cancelled 任务在演练模式下不应阻断升级门禁，idleBlocks=%v suspendBlocks=%v", idleBlocks, suspendBlocks)
		}
		var installBlocks bool
		if err := e.store.Reader().QueryRow(`SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE status IN ('cancelled','succeeded') AND finished_at IS NULL AND COALESCE(owner_heartbeat_at,'')<>'')`).Scan(&installBlocks); err != nil {
			t.Fatal(err)
		}
		if installBlocks {
			t.Fatal("跨模式留置任务交还死执行权后不应阻断 install.sh:2288 门禁")
		}
		// 切回实机模式后（后台补查完成前），两条任务在 UnsettledTaskSQL 下必须完全对称地保护实机模式升级与并发冲突。
		var unsettledSucc, unsettledCancel int
		if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM racer_tasks WHERE id='rev101-cross-succ' AND (` + UnsettledTaskSQL + `)`).Scan(&unsettledSucc); err != nil {
			t.Fatal(err)
		}
		if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM racer_tasks WHERE id='rev101-cross-cancel' AND (` + UnsettledTaskSQL + `)`).Scan(&unsettledCancel); err != nil {
			t.Fatal(err)
		}
		if unsettledSucc != 1 || unsettledCancel != 1 {
			t.Fatalf("REV1-01 复现：succeeded 与 cancelled 含未闭合线索任务在 UnsettledTaskSQL 中不对称，succ=%d cancel=%d", unsettledSucc, unsettledCancel)
		}
		_, liveSuspendBlocks := panelBlocksForMode(t, e, "live")
		if !liveSuspendBlocks {
			t.Fatal("切回实机模式后在未闭合线索补查完成前，实机模式升级门禁应正常拦截")
		}
	})
}

type ctxAwareReviewAllocator struct {
	*autoAllocator
	readCtx    func(context.Context, ReviewRequest) (ReviewSnapshot, error)
	releaseCtx func(context.Context, ReleaseRequest) (bool, error)
}

func (c *ctxAwareReviewAllocator) ReviewAllocation(ctx context.Context, req ReviewRequest) (ReviewSnapshot, error) {
	if c.readCtx != nil {
		return c.readCtx(ctx, req)
	}
	return c.autoAllocator.ReviewAllocation(ctx, req)
}

func (c *ctxAwareReviewAllocator) Release(ctx context.Context, req ReleaseRequest) (bool, error) {
	if c.releaseCtx != nil {
		return c.releaseCtx(ctx, req)
	}
	return c.autoAllocator.Release(ctx, req)
}
