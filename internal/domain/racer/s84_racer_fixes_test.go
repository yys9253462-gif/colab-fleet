// 本文件为第 2 路审计（S84）抢卡域专项确定性回归测试：
// 覆盖 BUG-01（错峰+禁直连全冷却开窗误杀与空轮计数）、BUG-02（手停排空降级卡保留二次兜底回收）、
// BUG-03（首胜含未决复核/绑定失败/释卡失败卡时不提前写死 finished_at 防丢终态日志与补查）、
// BUG-05（损坏 review_json 不含白名单子串与 NULL owner_id 兜底告警收口）、
// BUG-08（单条空串或损坏 account_ids_json 不阻断全模式查重解析）。
package racer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS84_BUG01_StaggerNoDirectCoolingWindowDoesNotFailOrWasteAttempt 验证 BUG-01：
// 多账号错峰且禁止本机直连的不限轮数任务，在后台复核事件提前排空当前错峰窗口并立即进入新一轮、
// 且所有可用账号均尚在冷却期（staggerWaitingInitial=true）时：
// 1）绝不误判「所选地区当前没有可用代理」而标记 failed 停机；
// 2）不白耗轮次计数，也不输出「派发 0 路申请（）」无效日志；
// 3）经波次定时器等待账号冷却结束后正常发车并最终抢卡成功。
func TestS84_BUG01_StaggerNoDirectCoolingWindowDoesNotFailOrWasteAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu            sync.Mutex
			acc2Calls     int
			acc3Calls     int
			readTriggered atomic.Bool
			allowGate     = make(chan struct{})
		)
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-s1" && len(q.Claims) > 0 && readTriggered.CompareAndSwap(false, true) {
				// 仅在登记未闭合线索后的后台复核阶段触发（不拦截开场基线快照）：
				// 等 acc-s2 与 acc-s3 完成首波并进入 120 秒冷却后，立刻返回限流门禁事件，
				// 驱动外层提前排空错峰窗口并在全员冷却期内无等待重入下一轮（必命中 staggerWaitingInitial=true）。
				<-allowGate
				return ReviewSnapshot{}, colab.ErrRateLimit
			}
			return ReviewSnapshot{Kind: "cli"}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			switch r.AccountID {
			case "acc-s1":
				// 登记未闭合线索并触发未确认清理进入隔离，激活后台复核协程。
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "sess-s1-rev"})
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			case "acc-s2":
				mu.Lock()
				acc2Calls++
				n := acc2Calls
				bothReady := acc2Calls >= 1 && acc3Calls >= 1
				mu.Unlock()
				if bothReady {
					select {
					case <-allowGate:
					default:
						close(allowGate)
					}
				}
				if n == 1 {
					return nil, colab.ErrNoCapacity
				}
				return &AllocateResult{
					ManagedCLI:     true,
					AccountID:      r.AccountID,
					GPUType:        "T4",
					VRAMTotalGB:    16,
					VerifiedVRAMGB: 16,
					ColabEndpoint:  "ep-s84-bug01-win",
					CLISessionName: "nexus-s84-bug01-win",
					AllocatedRegion: r.RegionCode,
					Mode:           "live",
				}, nil
			case "acc-s3":
				mu.Lock()
				acc3Calls++
				bothReady := acc2Calls >= 1 && acc3Calls >= 1
				mu.Unlock()
				if bothReady {
					select {
					case <-allowGate:
					default:
						close(allowGate)
					}
				}
				return nil, colab.ErrNoCapacity
			default:
				return nil, colab.ErrNoCapacity
			}
		}

		regions := &fakeMultiRegionProvider{
			slots: []RegionExitSlot{
				{
					RegionCode:  "US",
					RegionLabel: "美国",
					RegionFlag:  "🇺🇸",
					IsDirect:    false,
					Candidates: []RegionCandidate{
						{NodeID: "proxy-us-1", NodeName: "美国节点1", RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸", IsDirect: false},
					},
				},
			},
		}
		e := newRacerTestEnv(t, a, regions)
		e.svc.staggerPipelineWindow = 3 * time.Minute
		seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2", "acc-s3")

		task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "S84-BUG01-错峰禁直连冷却重入",
			AccountIDs:             []string{"acc-s1", "acc-s2", "acc-s3"},
			GPUPriority:            []string{"T4"},
			MinVRAMGB:              15,
			MaxAttempts:            0,
			IntervalSeconds:        120,
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"US"},
			IncludeDirectRegion:    boolPtr(false),
			RegionProbeConcurrency: 1,
			StaggerAccounts:        boolPtr(true),
		}, "test")
		if err != nil {
			t.Fatalf("启动错峰禁直连任务失败：%v", err)
		}

		deadline := time.Now().Add(5 * time.Minute)
		var finalTask RacerTaskOut
		for time.Now().Before(deadline) {
			time.Sleep(1 * time.Second)
			synctest.Wait()
			got, gErr := e.svc.GetTask(t.Context(), task.ID)
			if gErr != nil {
				t.Fatal(gErr)
			}
			finalTask = got
			if got.Status == "succeeded" || got.Status == "failed" || got.Status == "cancelled" {
				break
			}
		}
		if finalTask.Status != "succeeded" {
			t.Fatalf("BUG-01 复现：多号错峰且禁直连在全员冷却期重入后异常终止，期望 succeeded，实得 status=%s logs=%+v", finalTask.Status, finalTask.Logs)
		}
		var probeAttempts []int
		for _, entry := range finalTask.Logs {
			if strings.Contains(entry.Message, "所选地区当前没有可用代理") {
				t.Fatalf("BUG-01 复现：错峰冷却等待期被误判无可用代理：%s", entry.Message)
			}
			if strings.Contains(entry.Message, "派发 0 路申请") {
				t.Fatalf("BUG-01 次生问题复现：全员冷却开窗仍输出空目标派发日志：%s", entry.Message)
			}
			if entry.Type == "probe" {
				probeAttempts = append(probeAttempts, entry.Attempt)
			}
		}
		// 校验实际派发轮次编号严格连续递增，不存在被白耗的空轮号。
		for i := 1; i < len(probeAttempts); i++ {
			if probeAttempts[i] != probeAttempts[i-1]+1 {
				t.Fatalf("BUG-01 次生问题复现：存在白耗轮次导致轮号跳跃，probeAttempts=%v", probeAttempts)
			}
		}
	})
}

// TestS84_BUG02_ManualStopDowngradeReapPreservesDowngradeReclaim 验证 BUG-02 引擎侧兜底：
// 不限轮数实机任务在途测出 40G 降级卡（out.rejection != ""）且恰逢用户手停取消时，
// 即使同轮该卡已被并发同步抢先自动纳管进 pool_nodes，手停排空分支仍传递 downgradeReclaim=true，
// 允许穿透 ErrInPool 完成云端停机释放并清理同轮误纳管记录，不留下计费死卡。
func TestS84_BUG02_ManualStopDowngradeReapPreservesDowngradeReclaim(t *testing.T) {
	startedCh := make(chan struct{})
	stoppedCh := make(chan struct{})
	var stopCalled atomic.Int32

	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
	a.read = func(ReviewRequest) (ReviewSnapshot, error) { return ReviewSnapshot{Kind: "cli"}, nil }
	a.stop = func(r ReleaseRequest) (bool, error) {
		if r.ColabEndpoint == "ep-s84-stop-40g" && r.DowngradeReclaim {
			stopCalled.Add(1)
			return true, nil
		}
		return false, errors.New("未传递 downgradeReclaim 标志")
	}

	var e *racerTestEnv
	a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
		close(startedCh)
		// 等待测试触发手动停止并模拟同轮被提前自动纳管进 pool_nodes。
		<-stoppedCh
		return &AllocateResult{
			ManagedCLI:     true,
			AccountID:      r.AccountID,
			GPUType:        "A100",
			VRAMTotalGB:    40,
			VerifiedVRAMGB: 40,
			ColabEndpoint:  "ep-s84-stop-40g",
			CLISessionName: "sess-stop-40g",
			Mode:           "live",
		}, nil
	}

	e = newRacerTestEnv(t, a, nil)
	seedStaggerCLIAccounts(t, e, "acc-stop-40g")

	task, err := e.svc.StartTask(t.Context(), StartRacerRequest{
		Name:            "S84-BUG02-手停降级卡兜底回收",
		AccountIDs:      []string{"acc-stop-40g"},
		GPUPriority:     []string{"A100-80GB"},
		MinVRAMGB:       80,
		MaxAttempts:     0,
		IntervalSeconds: 5,
	}, "test")
	if err != nil {
		t.Fatalf("启动任务失败：%v", err)
	}

	select {
	case <-startedCh:
	case <-time.After(3 * time.Second):
		t.Fatal("等待探测进入分配回调超时")
	}

	// 模拟同轮内该 40G 降级卡在停机前已被外部同步抢先纳管为 node-colab-*。
	nowISO := time.Now().UTC().Format(time.RFC3339)
	if _, err := e.store.SQL.ExecContext(t.Context(), `INSERT INTO pool_nodes
		(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
		VALUES ('node-colab-s84stop40g','抢先纳管40G','colab','acc-stop-40g','A100-40GB',40,9.59,'running',0,'ep-s84-stop-40g','sess-stop-40g','live',?,?,?)`,
		nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}

	// 用户手停任务，触发 taskCtx.Err() != nil。
	if _, err := e.svc.StopTask(t.Context(), task.ID, "test"); err != nil {
		t.Fatalf("手停任务失败：%v", err)
	}
	close(stoppedCh)

	e.svc.tasksWG.Wait()

	if stopCalled.Load() != 1 {
		t.Fatalf("BUG-02 复现：手停排空命中不达标 40G 降级卡时未穿透 ErrInPool 执行带 downgradeReclaim=true 的云端停机释放，stopCalled=%d", stopCalled.Load())
	}
	var left int
	if err := e.store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-s84stop40g'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("手停降级卡云端释放后，同轮误纳管的本地节点应已原子清理，实际残留=%d", left)
	}
}

// TestS84_BUG03_PersistWinnerKeepsFinishedAtNullWhenPostWinnerAuditPending 验证 BUG-03：
// 1）persistWinnerNode 在 delayedWeb 为空但存在 unresolvedReviews / bindFailedReviews / releaseFailedCards 任一项时，
//    必须保留 finished_at 为 NULL，不提前写死结束时间；
// 2）胜出后未定位审计写库失败（auditWriteFailed=true）时，persistSucceededLogs 能正常刷新包含 winner_locked 的终态日志且保持 finished_at 为 NULL；
// 3）故障恢复后 settleRestartedReviews 可正常接力补写未定位审计并写入 finished_at 收口。
func TestS84_BUG03_PersistWinnerKeepsFinishedAtNullWhenPostWinnerAuditPending(t *testing.T) {
	ctx := t.Context()

	t.Run("persistWinnerNode按三类待审计条件保留finished_at为空", func(t *testing.T) {
		cases := []struct {
			name    string
			mutate  func(w *winnerEntry)
			wantNil bool
		}{
			{
				name:    "无线索待审计时允许直接写finished_at",
				mutate:  func(w *winnerEntry) {},
				wantNil: false,
			},
			{
				name: "存在unresolvedReviews时必须保持finished_at为空",
				mutate: func(w *winnerEntry) {
					w.unresolvedReviews = []string{"acc-peer"}
				},
				wantNil: true,
			},
			{
				name: "存在bindFailedReviews时必须保持finished_at为空",
				mutate: func(w *winnerEntry) {
					w.bindFailedReviews = map[string]bool{"acc-peer": true}
				},
				wantNil: true,
			},
			{
				name: "存在releaseFailedCards时必须保持finished_at为空",
				mutate: func(w *winnerEntry) {
					w.releaseFailedCards = map[string][]restartFailedCard{
						"acc-peer": {{endpoint: "ep-fail-rel", kind: "cli", sessionName: "s-fail"}},
					}
				},
				wantNil: true,
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				e := newRacerTestEnv(t, nil, nil)
				nowISO := core.UTCNowISO()
				taskID := "task-s84-bug03-" + tc.name
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks
					(id,name,status,mode,owner_id,owner_heartbeat_at,max_attempts,zero_cu_t4,created_at)
					VALUES (?,?,'running','live',?,?,0,0,?)`,
					taskID, tc.name, e.svc.eventSource, nowISO, nowISO); err != nil {
					t.Fatal(err)
				}
				w := &winnerEntry{
					account: candidateAccount{id: "acc-r1", alias: "主号"},
					res: &AllocateResult{
						AccountID:      "acc-r1",
						GPUType:        "T4",
						VRAMTotalGB:    16,
						VerifiedVRAMGB: 16,
						ColabEndpoint:  "ep-win-" + tc.name,
						Mode:           "live",
					},
					allocatedAt: time.Now().UTC(),
				}
				tc.mutate(w)
				if _, err := e.svc.persistWinnerNode(ctx, taskID, w, StartRacerRequest{MaxAttempts: 0}, true, 300, nowISO); err != nil {
					t.Fatalf("persistWinnerNode 失败：%v", err)
				}
				var fin *string
				if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at FROM racer_tasks WHERE id=?`, taskID).Scan(&fin); err != nil {
					t.Fatal(err)
				}
				if tc.wantNil && fin != nil {
					t.Fatalf("BUG-03 复现：存在待审计未决线索时提前写死了 finished_at=%q", *fin)
				}
				if !tc.wantNil && fin == nil {
					t.Fatal("无线索待审计时应正常写入 finished_at")
				}
			})
		}
	})

	t.Run("releaseFailedCards遇审计写库失败保留finished_at为空并成功刷新日志与重启补查", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var relCalls atomic.Int32
			peerReadCount := atomic.Int32{}
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-peer" && len(q.Claims) > 0 {
					// 仅在登记未闭合线索后的复核与重启补查阶段返回该未释放 CLI 卡，避免污染开场基线快照。
					peerReadCount.Add(1)
					card := autoCard("acc-peer", "ep-peer-relfail")
					card.ManagedCLI = true
					card.CLISessionName = "sess-peer-relfail"
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-peer-relfail"},
						Owned:       []*AllocateResult{card},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "sess-peer-relfail", Endpoint: "ep-peer-relfail"}},
					}, nil
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			}
			a.stop = func(r ReleaseRequest) (bool, error) {
				if r.ColabEndpoint == "ep-peer-relfail" {
					if relCalls.Add(1) == 1 {
						// 首胜收尾释放失败 -> 落入 winner.releaseFailedCards（delayedWeb 为空）。
						return false, errors.New("模拟云端释放接口瞬断")
					}
					return true, nil
				}
				return true, nil
			}
			var callSeq atomic.Int32
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-peer" {
					// 先通过 OnReviewClaim 登记一条未闭合 CLI 线索，再返回未确认隔离触发后台复核，
					// 使首胜时 finishReviews 查回 ep-peer-relfail 且 delayedWeb 为空。
					if r.OnReviewClaim != nil {
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "sess-peer-relfail"})
					}
					return nil, colab.ErrRuntimeCleanupUnconfirmed
				}
				if callSeq.Add(1) == 1 {
					// 稍晚于 acc-peer 隔离后胜出，确保首胜时 acc-peer 已被纳入 finishReviews。
					time.Sleep(100 * time.Millisecond)
					return &AllocateResult{
						ManagedCLI:     true,
						AccountID:      r.AccountID,
						GPUType:        "T4",
						VRAMTotalGB:    16,
						VerifiedVRAMGB: 16,
						ColabEndpoint:  "ep-win-bug03",
						CLISessionName: "sess-win-bug03",
						Mode:           "live",
					}, nil
				}
				return nil, colab.ErrNoCapacity
			}

			e := newRacerTestEnv(t, a, nil)
			seedStaggerCLIAccounts(t, e, "acc-win", "acc-peer")

			// 用触发器拦截首胜后的未定位审计落盘（auditWriteFailed=true），验证不丢终态日志且保留 finished_at 为 NULL。
			if _, err := e.store.SQL.ExecContext(ctx, `
				CREATE TRIGGER block_s84_bug03_unlocated_audit
				BEFORE INSERT ON audit_logs
				WHEN NEW.action = 'racer.winner_unlocated'
				BEGIN
					SELECT RAISE(ABORT, 'simulated audit db error');
				END`); err != nil {
				t.Fatal(err)
			}

			task, err := e.svc.StartTask(ctx, StartRacerRequest{
				Name:            "S84-BUG03-胜出审计写库失败保底",
				AccountIDs:      []string{"acc-win", "acc-peer"},
				GPUPriority:     []string{"T4"},
				MinVRAMGB:       15,
				MaxAttempts:     0,
				IntervalSeconds: 1,
				ExecuteSync:     true,
			}, "test")
			if err != nil {
				t.Fatalf("启动任务失败：%v", err)
			}

			var status, logsRaw string
			var fin *string
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT status, finished_at, logs_json FROM racer_tasks WHERE id=?`, task.ID).Scan(&status, &fin, &logsRaw); err != nil {
				t.Fatal(err)
			}
			if status != "succeeded" {
				t.Fatalf("期望任务状态为 succeeded，实得=%s", status)
			}
			if fin != nil {
				t.Fatalf("BUG-03 复现：审计写库失败后 finished_at 被提前写死为 %q，将导致重启补查跳过该任务", *fin)
			}
			if !strings.Contains(logsRaw, `"type":"winner_locked"`) {
				t.Fatalf("BUG-03 复现：persistSucceededLogs 因 finished_at 非空更新 0 行，导致 winner_locked 终态日志丢失：%s", logsRaw)
			}

			// 撤掉审计故障触发器后执行重启补查，应成功接力释放残留卡并写入 finished_at。
			if _, err := e.store.SQL.ExecContext(ctx, `DROP TRIGGER block_s84_bug03_unlocated_audit`); err != nil {
				t.Fatal(err)
			}
			settled, held, err := e.svc.settleRestartedReviews(ctx, true)
			if err != nil {
				t.Fatalf("settleRestartedReviews 失败：%v", err)
			}
			if settled != 1 || len(held) != 0 {
				t.Fatalf("重启补查应成功接力结清任务：settled=%d held=%v", settled, held)
			}
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at FROM racer_tasks WHERE id=?`, task.ID).Scan(&fin); err != nil {
				t.Fatal(err)
			}
			if fin == nil || strings.TrimSpace(*fin) == "" {
				t.Fatal("重启补查完成后应补写 finished_at")
			}
		})
	})
}

// TestS84_BUG05_CorruptReviewJSONWithoutWhitelistSubstringsAndNullOwner 验证 BUG-05：
// 1）损坏/截断的非空 review_json 不含白名单子串（如 `{"Accounts":{"acc-r1":` 或 `{corrupt`）时，
//    仍命中 PendingReviewClaimsSQL 与 settleRestartedReviews；
// 2）owner_id 为 SQL NULL 时，COALESCE(owner_id,'')=? 仍能正常匹配并写告警与收口 finished_at；
// 3）RecoverInterruptedTasks 绝不绕过告警直接写死 finished_at；运行期 settleOrphanedStops + settleRestartedReviews 不再死锁占坑。
func TestS84_BUG05_CorruptReviewJSONWithoutWhitelistSubstringsAndNullOwner(t *testing.T) {
	ctx := t.Context()

	t.Run("单机重启RecoverInterruptedTasks必发损坏告警且兼容空owner_id", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		nowISO := core.UTCNowISO()
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, max_attempts, zero_cu_t4, account_ids_json, review_json, created_at
		) VALUES ('s84-bug05-restart', '截断损坏检查点', 'cancelled', 'live', '', 0, 0, '["acc-r1"]', '{"Accounts":{"acc-r1":', ?)`, nowISO); err != nil {
			t.Fatal(err)
		}

		// 1. 必须命中 PendingReviewClaimsSQL。
		var hit int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM racer_tasks WHERE id='s84-bug05-restart' AND (`+PendingReviewClaimsSQL+`)`).Scan(&hit); err != nil {
			t.Fatal(err)
		}
		if hit != 1 {
			t.Fatalf("BUG-05 复现：不含白名单子串的损坏 review_json 未命中 PendingReviewClaimsSQL，hit=%d", hit)
		}

		// 2. RecoverInterruptedTasks 必须走损坏检查点告警并写 finished_at 收口（不能绕过告警直接结清）。
		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatalf("RecoverInterruptedTasks 失败：%v", err)
		}
		var auditCnt int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s84-bug05-restart'`).Scan(&auditCnt); err != nil {
			t.Fatal(err)
		}
		if auditCnt != 1 {
			t.Fatalf("BUG-05 复现：单机重启未为截断损坏检查点写入人工核对告警，auditCnt=%d", auditCnt)
		}
		var fin *string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at FROM racer_tasks WHERE id='s84-bug05-restart'`).Scan(&fin); err != nil {
			t.Fatal(err)
		}
		if fin == nil || strings.TrimSpace(*fin) == "" {
			t.Fatal("BUG-05 复现：损坏检查点写入告警后未成功收口 finished_at")
		}
	})

	t.Run("运行期周期巡检不因损坏review_json死锁占坑", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		nowISO := core.UTCNowISO()
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, max_attempts, zero_cu_t4, account_ids_json, review_json, created_at
		) VALUES ('s84-bug05-runtime', '运行期坏检查点', 'succeeded', 'live', '', 0, 0, '["acc-r1"]', '{corrupt', ?)`, nowISO); err != nil {
			t.Fatal(err)
		}

		// settleOrphanedStops 必须跳过损坏检查点不盲写 finished_at。
		if err := e.svc.settleOrphanedStops(ctx); err != nil {
			t.Fatal(err)
		}
		var finAfterOrphan *string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at FROM racer_tasks WHERE id='s84-bug05-runtime'`).Scan(&finAfterOrphan); err != nil {
			t.Fatal(err)
		}
		if finAfterOrphan != nil {
			t.Fatalf("settleOrphanedStops 不应绕过告警直接结清损坏检查点：fin=%q", *finAfterOrphan)
		}

		// 紧随其后的 settleRestartedReviews(startup=false) 必须查到该行、写告警并结清 finished_at。
		settled, held, err := e.svc.settleRestartedReviews(ctx, false)
		if err != nil {
			t.Fatalf("settleRestartedReviews 失败：%v", err)
		}
		if settled != 1 || len(held) != 0 {
			t.Fatalf("BUG-05 复现：运行期巡检漏筛损坏检查点导致永久占坑，settled=%d held=%v", settled, held)
		}
		var finFinal *string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at FROM racer_tasks WHERE id='s84-bug05-runtime'`).Scan(&finFinal); err != nil {
			t.Fatal(err)
		}
		if finFinal == nil || strings.TrimSpace(*finFinal) == "" {
			t.Fatal("运行期巡检处理损坏检查点后应写 finished_at 收口")
		}
	})
}

// TestS84_BUG08_RunningAccountSetsToleratesEmptyAndCorruptAccountIDsJSON 验证 BUG-08：
// 未结清抢卡任务中存在空串、NULL 或损坏的 account_ids_json 时，
// runningAccountSetsWithReader 不返回 JSON 解析错误（不触发 HTTP 500），
// 而是保守按全池占用集合处理，StartTask 返回清晰的 ErrTaskConflict（409）。
func TestS84_BUG08_RunningAccountSetsToleratesEmptyAndCorruptAccountIDsJSON(t *testing.T) {
	ctx := t.Context()
	cases := []struct {
		name string
		raw  string
	}{
		{name: "空字符串", raw: ""},
		{name: "null字面量", raw: "null"},
		{name: "损坏JSON", raw: "{corrupt-ids"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newRacerTestEnv(t, nil, nil)
			nowISO := core.UTCNowISO()
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
				id, name, status, mode, account_ids_json, created_at
			) VALUES ('s84-bug08-row', '脏数据任务', 'running', 'live', ?, ?)`, tc.raw, nowISO); err != nil {
				t.Fatal(err)
			}

			sets, err := e.svc.runningAccountSetsWithReader(ctx, e.store.Reader(), "live")
			if err != nil {
				t.Fatalf("BUG-08 复现：遇 %s account_ids_json 竟直接报错阻断查重：%v", tc.name, err)
			}
			if len(sets) != 1 || sets[0] != nil {
				t.Fatalf("期望返回 1 条保守全池占用集合(nil)，实得：%#v", sets)
			}

			// 发起新任务时必须返回语义明确的 ErrTaskConflict，而非未处理 JSON 解析错误。
			_, startErr := e.svc.StartTask(ctx, StartRacerRequest{
				Name:        "测试新建任务",
				AccountIDs:  []string{"acc-r1"},
				GPUPriority: []string{"T4"},
				MaxAttempts: 1,
			}, "test")
			if !errors.Is(startErr, ErrTaskConflict) {
				t.Fatalf("BUG-08 复现：期望 StartTask 返回 ErrTaskConflict，实得：%v", startErr)
			}
		})
	}
}
