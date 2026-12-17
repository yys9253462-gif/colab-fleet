package racer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestS55M0401RestartRecheckIsolatesPersistCheckpoint 验证 S55-P0-01（M04-01/X6-01）：
//  1. 前序账号核清、中间账号释卡失败、后续账号触发预算超时时，落库的阶段检查点严禁原地将失败卡线索置 Resolved=true，
//     下轮后台补查必须对失败账号继续重试释放或登记未定位告警，绝不静默丢弃计费中实例；
//  2. 双账号（账号一核清 + 账号二单线索双卡，卡 1 释放失败、卡 2 超时）严禁写出全 Resolved=true 僵尸行；
//  3. 快照 Uncertain=true 时即使释放了单卡也不得在阶段回写中抹掉该账号未闭合线索；
//  4. 单账号双卡释一超一接力：卡 1 确认释放成功（!Uncertain）且卡 2 撞预算超时时，回写仅删卡 1 线索保留卡 2，
//     下轮接力释完卡 2 后零误报结清；
//  5. 集群失联回收 recoverStaleOpenClaims 同样遵守持久化副本与告警副本分离，不污染 review_json。
func TestS55M0401RestartRecheckIsolatesPersistCheckpoint(t *testing.T) {
	t.Run("前序核清加中间释卡失败加后续超时不污染持久化检查点且下轮继续重试", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var round atomic.Int32
			round.Store(1)
			var acc2Releases atomic.Int32

			a := &autoAllocator{
				scriptedAllocator: &scriptedAllocator{},
				stop: func(req ReleaseRequest) (bool, error) {
					if req.AccountID == "acc-r2" {
						acc2Releases.Add(1)
						if round.Load() == 1 {
							return false, errors.New("模拟云端 503 释放失败")
						}
					}
					return true, nil
				},
			}
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					switch q.AccountID {
					case "acc-r1":
						card := autoCard("acc-r1", "ep-r1")
						card.ManagedCLI = true
						card.CLISessionName = "peer-r1"
						return ReviewSnapshot{
							Kind:        "cli",
							Endpoints:   []string{"ep-r1"},
							Owned:       []*AllocateResult{card},
							BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-r1", Endpoint: "ep-r1"}},
						}, nil
					case "acc-r2":
						card := autoCard("acc-r2", "ep-r2-billing")
						card.ManagedCLI = true
						card.CLISessionName = "peer-r2"
						return ReviewSnapshot{
							Kind:        "cli",
							Endpoints:   []string{"ep-r2-billing"},
							Owned:       []*AllocateResult{card},
							BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-r2", Endpoint: "ep-r2-billing"}},
						}, nil
					case "acc-r3":
						if round.Load() == 1 {
							select {
							case <-ctx.Done():
								return ReviewSnapshot{}, ctx.Err()
							case <-time.After(30 * time.Second):
								return ReviewSnapshot{}, errors.New("模拟慢清单")
							}
						}
						card := autoCard("acc-r3", "ep-r3")
						card.ManagedCLI = true
						card.CLISessionName = "peer-r3"
						return ReviewSnapshot{
							Kind:        "cli",
							Endpoints:   []string{"ep-r3"},
							Owned:       []*AllocateResult{card},
							BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-r3", Endpoint: "ep-r3"}},
						}, nil
					}
					return ReviewSnapshot{Kind: "cli"}, nil
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			registerTestCLIAccount(t, e, "acc-r2")
			registerTestCLIAccount(t, e, "acc-r3")
			ctx := t.Context()
			now := time.Now().UTC().Format(time.RFC3339)

			cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r1"}}},
				"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r2"}}},
				"acc-r3": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r3"}}},
			}}
			raw, _ := json.Marshal(cp)
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
				id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
			) VALUES ('s55-m0401-a', '三账号阶段超时', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?)`, now, string(raw), now); err != nil {
				t.Fatal(err)
			}

			e.svc.startupRecheckBudget = 500 * time.Millisecond
			if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
				t.Fatal(err)
			}

			var savedRaw string
			var finNull bool
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT review_json, finished_at IS NULL FROM racer_tasks WHERE id='s55-m0401-a'`).Scan(&savedRaw, &finNull); err != nil {
				t.Fatal(err)
			}
			if !finNull {
				t.Fatal("首轮遇预算超时后不应提前写入 finished_at")
			}
			var saved reviewCheckpoint
			if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Accounts["acc-r1"] == nil || len(saved.Accounts["acc-r1"].Claims) != 0 {
				t.Fatalf("已核清的 acc-r1 应从阶段检查点移除线索，实际 review_json=%s", savedRaw)
			}
			if saved.Accounts["acc-r2"] == nil || len(saved.Accounts["acc-r2"].Claims) != 1 || saved.Accounts["acc-r2"].Claims[0].Resolved {
				t.Fatalf("M04-01 复现：释放失败的 acc-r2 严禁原地置 Resolved=true，实际 review_json=%s", savedRaw)
			}
			if !openReviewAccounts(saved)["acc-r2"] {
				t.Fatalf("M04-01 复现：openReviewAccounts 遗漏了释卡失败的 acc-r2，review_json=%s", savedRaw)
			}

			// 第二轮后台周期补查接力：acc-r2 必须再次收到释放尝试并成功结清。
			round.Store(2)
			if _, _, err := e.svc.settleRestartedReviews(ctx, false); err != nil {
				t.Fatal(err)
			}
			if acc2Releases.Load() != 2 {
				t.Fatalf("下轮补查应对释放失败的 acc-r2 重试释放，预期累计 2 次，实际=%d", acc2Releases.Load())
			}
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at IS NULL FROM racer_tasks WHERE id='s55-m0401-a'`).Scan(&finNull); err != nil || finNull {
				t.Fatalf("二轮全部核清后应写入 finished_at，finNull=%v err=%v", finNull, err)
			}
		})
	})

	t.Run("双账号单线索双卡释一失败释二超时绝不产生全Resolved僵尸行", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{
				scriptedAllocator: &scriptedAllocator{},
			}
			ctxAlloc := &ctxAwareReleaseReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					if q.AccountID == "acc-r1" {
						c1 := autoCard("acc-r1", "ep-r1")
						c1.ManagedCLI = true
						c1.CLISessionName = "peer-r1"
						return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-r1"}, Owned: []*AllocateResult{c1}}, nil
					}
					c2a := autoCard("acc-r2", "ep-r2-a")
					c2b := autoCard("acc-r2", "ep-r2-b")
					return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-r2-a", "ep-r2-b"}, Owned: []*AllocateResult{c2a, c2b}}, nil
				},
				relCtx: func(ctx context.Context, req ReleaseRequest) (bool, error) {
					switch req.ColabEndpoint {
					case "ep-r1":
						return true, nil
					case "ep-r2-a":
						return false, errors.New("模拟卡1释放失败")
					case "ep-r2-b":
						select {
						case <-ctx.Done():
							return false, ctx.Err()
						case <-time.After(30 * time.Second):
							return false, errors.New("模拟卡2超时")
						}
					}
					return true, nil
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			registerTestCLIAccount(t, e, "acc-r2")
			ctx := t.Context()
			now := time.Now().UTC().Format(time.RFC3339)

			cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r1"}}},
				"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r2"}}},
			}}
			raw, _ := json.Marshal(cp)
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
				id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
			) VALUES ('s55-m0401-zombie', '僵尸行防线', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?)`, now, string(raw), now); err != nil {
				t.Fatal(err)
			}

			e.svc.startupRecheckBudget = 500 * time.Millisecond
			if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
				t.Fatal(err)
			}

			var savedRaw string
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT review_json FROM racer_tasks WHERE id='s55-m0401-zombie'`).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			if !hasOpenReviewState(savedRaw) {
				t.Fatalf("M04-01 复现：产生全 Resolved 僵尸行，hasOpenReviewState=false，review_json=%s", savedRaw)
			}
			if strings.Contains(savedRaw, `"Resolved":true`) {
				t.Fatalf("阶段检查点中不应残留 Resolved:true 条目，review_json=%s", savedRaw)
			}
		})
	})

	t.Run("Uncertain快照释放单卡后遇后续超时不抹掉未闭合线索", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					switch q.AccountID {
					case "acc-r1":
						c1 := autoCard("acc-r1", "ep-r1")
						return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-r1"}, Owned: []*AllocateResult{c1}}, nil
					case "acc-r2":
						c2 := autoCard("acc-r2", "ep-r2")
						return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-r2"}, Owned: []*AllocateResult{c2}, Uncertain: true}, nil
					case "acc-r3":
						select {
						case <-ctx.Done():
							return ReviewSnapshot{}, ctx.Err()
						case <-time.After(30 * time.Second):
							return ReviewSnapshot{}, errors.New("模拟慢清单")
						}
					}
					return ReviewSnapshot{Kind: "cli"}, nil
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			registerTestCLIAccount(t, e, "acc-r2")
			registerTestCLIAccount(t, e, "acc-r3")
			ctx := t.Context()
			now := time.Now().UTC().Format(time.RFC3339)

			cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r1"}}},
				"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r2"}}},
				"acc-r3": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r3"}}},
			}}
			raw, _ := json.Marshal(cp)
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
				id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
			) VALUES ('s55-m0401-uncertain', '不确定快照防线', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?)`, now, string(raw), now); err != nil {
				t.Fatal(err)
			}

			e.svc.startupRecheckBudget = 500 * time.Millisecond
			if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
				t.Fatal(err)
			}

			var savedRaw string
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT review_json FROM racer_tasks WHERE id='s55-m0401-uncertain'`).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			var saved reviewCheckpoint
			if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
				t.Fatal(err)
			}
			if !openReviewAccounts(saved)["acc-r2"] {
				t.Fatalf("M04-01 复现：Uncertain 快照账号在超时回写后丢失未闭合线索，review_json=%s", savedRaw)
			}
		})
	})

	t.Run("单账号双卡释一成功释二超时接力后零误报结清", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var round atomic.Int32
			round.Store(1)
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			ctxAlloc := &ctxAwareReleaseReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					c1 := autoCard("acc-r1", "ep-card-1")
					c1.ManagedCLI = true
					c1.CLISessionName = "peer-1"
					c2 := autoCard("acc-r1", "ep-card-2")
					c2.ManagedCLI = true
					c2.CLISessionName = "peer-2"
					if round.Load() == 1 {
						return ReviewSnapshot{
							Kind:      "cli",
							Endpoints: []string{"ep-card-1", "ep-card-2"},
							Owned:     []*AllocateResult{c1, c2},
							BoundClaims: []ReviewClaim{
								{Kind: "cli", Name: "peer-1", Endpoint: "ep-card-1"},
								{Kind: "cli", Name: "peer-2", Endpoint: "ep-card-2"},
							},
						}, nil
					}
					// 第二轮云端已仅剩卡 2。
					return ReviewSnapshot{
						Kind:        "cli",
						Endpoints:   []string{"ep-card-2"},
						Owned:       []*AllocateResult{c2},
						BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-2", Endpoint: "ep-card-2"}},
					}, nil
				},
				relCtx: func(ctx context.Context, req ReleaseRequest) (bool, error) {
					if req.ColabEndpoint == "ep-card-2" && round.Load() == 1 {
						select {
						case <-ctx.Done():
							return false, ctx.Err()
						case <-time.After(30 * time.Second):
							return false, errors.New("模拟卡2超时")
						}
					}
					return true, nil
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			ctx := t.Context()
			now := time.Now().UTC().Format(time.RFC3339)

			cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{
					{Kind: "cli", Name: "peer-1"},
					{Kind: "cli", Name: "peer-2"},
				}},
			}}
			raw, _ := json.Marshal(cp)
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
				id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
			) VALUES ('s55-x601-b', '单号双卡接力', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?)`, now, string(raw), now); err != nil {
				t.Fatal(err)
			}

			e.svc.startupRecheckBudget = 500 * time.Millisecond
			if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
				t.Fatal(err)
			}

			var savedRaw string
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT review_json FROM racer_tasks WHERE id='s55-x601-b'`).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			var saved reviewCheckpoint
			if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Accounts["acc-r1"] == nil || len(saved.Accounts["acc-r1"].Claims) != 1 || saved.Accounts["acc-r1"].Claims[0].Name != "peer-2" || saved.Accounts["acc-r1"].Claims[0].Resolved {
				t.Fatalf("X6-01 B支复现：首轮释放卡1并超时后应仅保留未闭合的 peer-2，实际 review_json=%s", savedRaw)
			}

			round.Store(2)
			if _, _, err := e.svc.settleRestartedReviews(ctx, false); err != nil {
				t.Fatal(err)
			}
			var warns int
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-x601-b'`).Scan(&warns); err != nil {
				t.Fatal(err)
			}
			if warns != 0 {
				t.Fatalf("X6-01 B支复现：二轮释放卡2后应零告警核清，实际告警数=%d", warns)
			}
		})
	})

	t.Run("集群失联回收recoverStaleOpenClaims遇中间释卡失败加后续超时同样不污染检查点", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{
				scriptedAllocator: &scriptedAllocator{},
				stop: func(req ReleaseRequest) (bool, error) {
					if req.AccountID == "acc-r2" {
						return false, errors.New("模拟集群失联补查释卡失败")
					}
					return true, nil
				},
			}
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					switch q.AccountID {
					case "acc-r1":
						c1 := autoCard("acc-r1", "ep-r1")
						return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-r1"}, Owned: []*AllocateResult{c1}}, nil
					case "acc-r2":
						c2 := autoCard("acc-r2", "ep-r2")
						return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-r2"}, Owned: []*AllocateResult{c2}}, nil
					case "acc-r3":
						select {
						case <-ctx.Done():
							return ReviewSnapshot{}, ctx.Err()
						case <-time.After(120 * time.Second):
							return ReviewSnapshot{}, errors.New("模拟超时")
						}
					}
					return ReviewSnapshot{Kind: "cli"}, nil
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			registerTestCLIAccount(t, e, "acc-r2")
			registerTestCLIAccount(t, e, "acc-r3")
			ctx := t.Context()
			oldBeat := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)

			cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r1"}}},
				"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r2"}}},
				"acc-r3": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-r3"}}},
			}}
			raw, _ := json.Marshal(cp)
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
				id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
			) VALUES ('s55-m0401-stale', '集群失联防污染', 'succeeded', 'live', 'dead-node', ?, 0, 0, ?, ?)`, oldBeat, string(raw), oldBeat); err != nil {
				t.Fatal(err)
			}

			recCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
			defer cancel()
			if err := e.svc.recoverStaleOwners(recCtx, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}

			var savedRaw string
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT review_json FROM racer_tasks WHERE id='s55-m0401-stale'`).Scan(&savedRaw); err != nil {
				t.Fatal(err)
			}
			var saved reviewCheckpoint
			if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
				t.Fatal(err)
			}
			if !openReviewAccounts(saved)["acc-r2"] {
				t.Fatalf("recoverStaleOpenClaims 复现：释放失败的 acc-r2 在阶段回写后丢失，review_json=%s", savedRaw)
			}
		})
	})
}

// ctxAwareReleaseReviewAllocator 在 autoAllocator 基础上同时支持感知上下文的复核与释放回调。
type ctxAwareReleaseReviewAllocator struct {
	*autoAllocator
	readCtx func(context.Context, ReviewRequest) (ReviewSnapshot, error)
	relCtx  func(context.Context, ReleaseRequest) (bool, error)
}

func (a *ctxAwareReleaseReviewAllocator) ReviewAllocation(ctx context.Context, req ReviewRequest) (ReviewSnapshot, error) {
	if a.readCtx != nil {
		return a.readCtx(ctx, req)
	}
	return a.autoAllocator.ReviewAllocation(ctx, req)
}

func (a *ctxAwareReleaseReviewAllocator) Release(ctx context.Context, req ReleaseRequest) (bool, error) {
	if a.relCtx != nil {
		return a.relCtx(ctx, req)
	}
	return a.autoAllocator.Release(ctx, req)
}

// TestS55M0402RestartRecheckRecognizesRegisteredInPoolClaims 验证 S55-P1-08（M04-02）：
// 真实 ReviewAllocation 契约下，已被账号同步纳管入池的端点只出现在 snap.Registered 而绝不出现在 snap.Owned。
// 重启补查必须结合 snap.Registered 与 pool_nodes（按 endpoint / cli_session_name / notebook_hash）识别已入池覆盖，
// 消除虚假未定位告警，同时严禁将已停止（status='stopped'）池节点误判为在池覆盖。
func TestS55M0402RestartRecheckRecognizesRegisteredInPoolClaims(t *testing.T) {
	t.Run("CLI预创建线索已入池仅在Registered不在Owned时零告警结清", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			// 严格模拟真实桥接：已入池端点进 Registered，Owned 为空。
			return ReviewSnapshot{
				Kind:       "cli",
				Endpoints:  []string{"ep-inpool-real"},
				Registered: []string{"ep-inpool-real"},
				Owned:      nil,
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-m0402-1', '已同步CLI卡', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-inpool-real', 'peer-synced', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-synced"}}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('s55-m0402-cli', 'CLI已入池不进Owned', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		if len(a.releasedSnapshot()) != 0 {
			t.Fatalf("已入池卡不得触发释放，实际=%+v", a.releasedSnapshot())
		}
		var warnings int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0402-cli'`).Scan(&warnings); err != nil {
			t.Fatal(err)
		}
		if warnings != 0 {
			t.Fatalf("M04-02 复现：已入池 CLI 线索在 Owned 为空时误写未定位告警，warnings=%d", warnings)
		}
	})

	t.Run("同账号两线索一条已入池在Registered一条真未定位时仅告警未定位线索", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{
				Kind:       "cli",
				Endpoints:  []string{"ep-inpool-2"},
				Registered: []string{"ep-inpool-2"},
				Owned:      nil,
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-m0402-2', '已同步卡2', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-inpool-2', 'peer-pooled', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{
				{Kind: "cli", Name: "peer-pooled"},
				{Kind: "cli", Name: "peer-lost"},
			}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('s55-m0402-partial', '部分已入池', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := e.store.Reader().QueryContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0402-partial'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var metas []string
		for rows.Next() {
			var m string
			if err := rows.Scan(&m); err != nil {
				t.Fatal(err)
			}
			metas = append(metas, m)
		}
		if len(metas) != 1 || strings.Contains(metas[0], "peer-pooled") || !strings.Contains(metas[0], "peer-lost") {
			t.Fatalf("M04-02 复现：应仅告警未定位的 peer-lost，不得误报已入池 peer-pooled，实际=%v", metas)
		}
	})

	t.Run("已知端点线索命中Registered与Legacy按notebook_hash入池均零告警", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{
				Kind:       "legacy",
				Endpoints:  []string{"ep-known-1", "ep-nb-1"},
				Registered: []string{"ep-known-1", "ep-nb-1"},
				Owned:      nil,
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, notebook_hash,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-m0402-nb', '旧通道池卡', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-nb-1', 'nb-hash-999', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{
				{Kind: "legacy", Endpoint: "ep-known-1"},
				{Kind: "legacy", NotebookHash: "nb-hash-999"},
			}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('s55-m0402-epnb', '端点与nb哈希覆盖', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		var warnings int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0402-epnb'`).Scan(&warnings); err != nil {
			t.Fatal(err)
		}
		if warnings != 0 {
			t.Fatalf("M04-02 复现：已知端点命中 Registered 及 legacy notebook_hash 命中在池记录时应零告警，warnings=%d", warnings)
		}
	})

	t.Run("已停止的池节点不得误认为活跃覆盖", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Endpoints: nil, Registered: nil, Owned: nil}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-m0402-stopped', '已停卡', 'colab', 'acc-r1', 'T4-16GB', 'stopped', 'live', 'ep-stopped', 'peer-stopped', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-stopped"}}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('s55-m0402-stopped', '已停卡不覆盖', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		var warnings int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0402-stopped'`).Scan(&warnings); err != nil {
			t.Fatal(err)
		}
		if warnings != 1 {
			t.Fatalf("status='stopped' 节点不得计入已入池覆盖，应产生 1 条未定位告警，实际=%d", warnings)
		}
	})
}

// TestS55M0403RecheckClaimAndFinishGuards 验证 S55-P1-09（M04-03）：
// 1. settleRestartedReviews 抢占 UPDATE 必须校验 AND review_json=?，拦截基于陈旧快照的 A-B-A 抢占；
// 2. recoverStaleOpenClaims 抢占 UPDATE 必须校验 AND review_json=?，拒绝陈旧快照误查与假告警；
// 3. settleRestartedReviews 与 recoverStaleOpenClaims 在写 finished_at 影响 0 行时必须立即交还 owner_id 与心跳，防止锁死 5 分钟。
func TestS55M0403RecheckClaimAndFinishGuards(t *testing.T) {
	t.Run("settleRestartedReviews终态写0行必须立即交权", func(t *testing.T) {
		var e *racerTestEnv
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			// 在已抢占执行权、查云期间模拟外部并发修改 review_json，触发终态 UPDATE affected=0。
			updatedCP, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-newer"}}},
			}})
			_, _ = e.store.SQL.Exec(`UPDATE racer_tasks SET review_json=? WHERE id='s55-m0403-zero-1'`, string(updatedCP))
			card := autoCard("acc-r1", "ep-1")
			return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-1"}, Owned: []*AllocateResult{card}}, nil
		}}
		e = newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-1"}}},
		}})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0403-zero-1', '终态0行交权', 'succeeded', 'live', '', NULL, 0, 0, ?, ?)`, string(cp), now); err != nil {
			t.Fatal(err)
		}

		if _, _, err := e.svc.settleRestartedReviews(ctx, false); err != nil {
			t.Fatal(err)
		}
		var owner string
		var beatNull bool
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(owner_id,''), owner_heartbeat_at IS NULL FROM racer_tasks WHERE id='s55-m0403-zero-1'`).Scan(&owner, &beatNull); err != nil {
			t.Fatal(err)
		}
		if owner != "" || !beatNull {
			t.Fatalf("M04-03 复现：settleRestartedReviews 写 finished_at 影响 0 行后未交还执行权，owner=%q beatNull=%v", owner, beatNull)
		}
	})

	t.Run("recoverStaleOpenClaims终态写0行必须立即交权", func(t *testing.T) {
		var e *racerTestEnv
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			updatedCP, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-newer"}}},
			}})
			_, _ = e.store.SQL.Exec(`UPDATE racer_tasks SET review_json=? WHERE id='s55-m0403-zero-2'`, string(updatedCP))
			card := autoCard("acc-r1", "ep-2")
			return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-2"}, Owned: []*AllocateResult{card}}, nil
		}}
		e = newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		oldBeat := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-2"}}},
		}})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0403-zero-2', '失联终态0行交权', 'succeeded', 'live', 'dead-owner', ?, 0, 0, ?, ?)`, oldBeat, string(cp), oldBeat); err != nil {
			t.Fatal(err)
		}

		settled, err := e.svc.recoverStaleOpenClaims(ctx, "s55-m0403-zero-2", "succeeded", "live", "dead-owner", oldBeat, oldBeat, string(cp), time.Now().UTC(), time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
		if settled {
			t.Fatal("review_json 已变更时不应返回 settled=true")
		}
		var owner string
		var beatNull bool
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(owner_id,''), owner_heartbeat_at IS NULL FROM racer_tasks WHERE id='s55-m0403-zero-2'`).Scan(&owner, &beatNull); err != nil {
			t.Fatal(err)
		}
		if owner != "" || !beatNull {
			t.Fatalf("M04-03 复现：recoverStaleOpenClaims 写 finished_at 影响 0 行后未交还执行权，owner=%q beatNull=%v", owner, beatNull)
		}
	})

	t.Run("settleRestartedReviews抢占拒绝陈旧ABA快照防误查与假告警", func(t *testing.T) {
		var e *racerTestEnv
		var task2Reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-r1" {
				// 模拟处理第 1 个任务期间，另一副本已将第 2 个任务的 review_json 推进到新版本并释放了 owner（A-B-A）。
				cp2New, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
					"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-new-only"}}},
				}})
				_, _ = e.store.SQL.Exec(`UPDATE racer_tasks SET review_json=? WHERE id='s55-m0403-aba-2'`, string(cp2New))
				c1 := autoCard("acc-r1", "ep-1")
				return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-1"}, Owned: []*AllocateResult{c1}}, nil
			}
			task2Reads.Add(1)
			return ReviewSnapshot{Kind: "cli"}, nil
		}}
		e = newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r2")
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		cp1, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-1"}}},
		}})
		cp2Old, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-already-released"}, {Kind: "cli", Name: "peer-new-only"}}},
		}})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0403-aba-1', '任务1', 'succeeded', 'live', '', NULL, 0, 0, ?, ?),
		         ('s55-m0403-aba-2', '任务2', 'succeeded', 'live', '', NULL, 0, 0, ?, ?)`, string(cp1), now, string(cp2Old), now); err != nil {
			t.Fatal(err)
		}

		if _, _, err := e.svc.settleRestartedReviews(ctx, false); err != nil {
			t.Fatal(err)
		}
		if task2Reads.Load() != 0 {
			t.Fatalf("M04-03 复现：settleRestartedReviews 抢占缺 review_json=? 守卫，陈旧快照仍触发了云端查询次数=%d", task2Reads.Load())
		}
		var warns int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0403-aba-2'`).Scan(&warns); err != nil {
			t.Fatal(err)
		}
		if warns != 0 {
			t.Fatalf("M04-03 复现：陈旧快照抢占导致误写假告警 warns=%d", warns)
		}
	})

	t.Run("recoverStaleOpenClaims抢占拒绝陈旧ABA快照", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{Kind: "cli"}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		oldBeat := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)
		cpOld, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-old"}}},
		}})
		cpNew, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-new"}}},
		}})
		// 库中已经是 cpNew，但调用方传入陈旧的 cpOld。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0403-stale-aba', '失联ABA', 'succeeded', 'live', 'dead-owner', ?, 0, 0, ?, ?)`, oldBeat, string(cpNew), oldBeat); err != nil {
			t.Fatal(err)
		}

		settled, err := e.svc.recoverStaleOpenClaims(ctx, "s55-m0403-stale-aba", "succeeded", "live", "dead-owner", oldBeat, oldBeat, string(cpOld), time.Now().UTC(), time.Now().UTC().Format(time.RFC3339))
		if err != nil {
			t.Fatal(err)
		}
		if settled || reads.Load() != 0 {
			t.Fatalf("M04-03 复现：recoverStaleOpenClaims 抢占缺 review_json=? 守卫，settled=%v reads=%d", settled, reads.Load())
		}
	})
}

// TestS55M0404RestartRecheckManualResolvedBudgetAndLocalFastPath 验证 S55-P2-12（M04-04）：
//  1. 纯 ManualEndpoint（无未闭合 Claims）已在本地 pool_nodes 入池或已被管理员 wack- 核销时，
//     必须在联网查询云端前先完成本地核销清空，禁止因云端瞬时报错复活已核销告警；
//  2. 后台补查中释卡（releaseWithGuard）耗尽 budgetCtx 后返回时，调用 manualResolved 前必须先检查 budgetCtx.Err()，
//     返回 deferred=true 留置重试，严禁用已超时上下文查询 audit_logs 误判未核销并复活告警。
func TestS55M0404RestartRecheckManualResolvedBudgetAndLocalFastPath(t *testing.T) {
	t.Run("纯ManualEndpoint已wack核销时云端报错不得复活告警", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{}, errors.New("模拟云端 502 代理瞬断")
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)

		ackMeta, _ := json.Marshal(map[string]any{
			"account_id": "acc-r1",
			"endpoint":   "ep-manual-acked-04",
			"mode":       "live",
		})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES ('aud-m0404-1','system','racer.winner_unlocated','s55-m0404-local','warning','已核对',?,?),
			       ('wack-aud-m0404-1','admin','racer.winner_ack','s55-m0404-local','success','管理员核销','{}',?)`,
			string(ackMeta), now, now); err != nil {
			t.Fatal(err)
		}
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {ManualEndpoint: "ep-manual-acked-04"},
		}})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0404-local', '纯人工端点本地快路径', 'cancelled', 'live', '', NULL, 0, 0, ?, ?)`, string(cp), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		var unacked int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs u
			WHERE u.action='racer.winner_unlocated' AND u.resource='s55-m0404-local'
			  AND NOT EXISTS (SELECT 1 FROM audit_logs r WHERE r.id = 'wack-' || u.id)`).Scan(&unacked); err != nil {
			t.Fatal(err)
		}
		if unacked != 0 {
			t.Fatalf("M04-04 复现：纯 ManualEndpoint 已 wack- 核销却因云端报错复活未核销告警，unacked=%d reads=%d", unacked, reads.Load())
		}
		if reads.Load() != 0 {
			t.Fatalf("纯 ManualEndpoint 本地已确认核销时不应发起无谓云端请求，实际 reads=%d", reads.Load())
		}
	})

	t.Run("纯ManualEndpoint已在池中活跃时云端报错同样零告警核清", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{}, errors.New("模拟云端报错")
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)

		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-m0404-pool', '在池节点', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-manual-inpool-04', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {ManualEndpoint: "ep-manual-inpool-04"},
		}})
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('s55-m0404-inpool', '纯人工端点已入池', 'cancelled', 'live', '', NULL, 0, 0, ?, ?)`, string(cp), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		var warns int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m0404-inpool'`).Scan(&warns); err != nil {
			t.Fatal(err)
		}
		if warns != 0 || reads.Load() != 0 {
			t.Fatalf("M04-04 复现：已在池中的纯 ManualEndpoint 应直接本地核清，warns=%d reads=%d", warns, reads.Load())
		}
	})

	t.Run("释卡耗尽budgetCtx期间管理员核销后调用manualResolved前必须判超时返回deferred不复活告警", func(t *testing.T) {
		ctx, cancelBudget := context.WithCancel(t.Context())
		defer cancelBudget()
		var e *racerTestEnv
		now := time.Now().UTC().Format(time.RFC3339)
		a := &autoAllocator{
			scriptedAllocator: &scriptedAllocator{},
			read: func(q ReviewRequest) (ReviewSnapshot, error) {
				card := autoCard("acc-r1", "ep-slow-rel")
				card.ManagedCLI = true
				card.CLISessionName = "peer-slow-rel"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"ep-slow-rel"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-slow-rel", Endpoint: "ep-slow-rel"}},
				}, nil
			},
			stop: func(req ReleaseRequest) (bool, error) {
				// 模拟 releaseWithGuard（WithoutCancel）耗时期间管理员完成了 wack- 核销，同时外层 budgetCtx 已到期。
				_, _ = e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
					VALUES ('wack-aud-m0404-b','admin','racer.winner_ack','s55-m0404-budget','success','管理员核销','{}',?)`, now)
				cancelBudget()
				return true, nil
			},
		}
		e = newRacerTestEnv(t, a, nil)

		ackMeta, _ := json.Marshal(map[string]any{
			"account_id": "acc-r1",
			"endpoint":   "ep-manual-acked-budget",
			"mode":       "live",
		})
		if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES ('aud-m0404-b','system','racer.winner_unlocated','s55-m0404-budget','warning','待人工核对',?,?)`,
			string(ackMeta), now); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {
				Claims:         []ReviewClaim{{Kind: "cli", Name: "peer-slow-rel"}},
				ManualEndpoint: "ep-manual-acked-budget",
			},
		}}

		_, _, left, _, deferred := e.svc.recheckRestartedClaims(ctx, false, "s55-m0404-budget", "live", cp, map[string]bool{"acc-r1": true}, time.Now().UTC())
		if !deferred {
			t.Fatalf("M04-04 复现：budgetCtx 在释卡期间已超时，却未返回 deferred=true 反而落入 left=%+v 复活已核销告警", left)
		}
		if len(left) != 0 {
			t.Fatalf("超预算返回 deferred 时不应误把已释放账号加入 left=%+v", left)
		}
	})
}

// TestS55M0405RecoverStaleOwnersRespectsUpgradeValidation 验证 S55-P2-13（M04-05）：
// 处于升级验证期（validatingUpgrade()==true）时，集群失联回收 recoverStaleOwners 与 recoverStaleOpenClaims
// 均必须立即拦下，不得提前抢占任务、接触云端或写死终态。
func TestS55M0405RecoverStaleOwnersRespectsUpgradeValidation(t *testing.T) {
	orig := validatingUpgrade
	validatingUpgrade = func() bool { return true }
	t.Cleanup(func() { validatingUpgrade = orig })

	var reads atomic.Int32
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		reads.Add(1)
		return ReviewSnapshot{Kind: "cli"}, nil
	}}
	e := newRacerTestEnv(t, a, nil)
	ctx := t.Context()
	oldBeat := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339)

	cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-up"}}},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES
		('s55-m0405-open', '失联未闭合任务', 'succeeded', 'live', 'dead-owner', ?, 0, 0, ?, ?),
		('s55-m0405-plain', '失联普通任务', 'running', 'live', 'dead-owner', ?, 1, 0, '{}', ?)`,
		oldBeat, string(cp), oldBeat, oldBeat, oldBeat); err != nil {
		t.Fatal(err)
	}

	if err := e.svc.recoverStaleOwners(ctx, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if reads.Load() != 0 {
		t.Fatalf("M04-05 复现：升级验证期内 recoverStaleOwners 提前接触云端，reads=%d", reads.Load())
	}
	settled, err := e.svc.recoverStaleOpenClaims(ctx, "s55-m0405-open", "succeeded", "live", "dead-owner", oldBeat, oldBeat, string(cp), time.Now().UTC(), time.Now().UTC().Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	if settled || reads.Load() != 0 {
		t.Fatalf("M04-05 复现：升级验证期内 recoverStaleOpenClaims 提前抢占，settled=%v reads=%d", settled, reads.Load())
	}
	for _, id := range []string{"s55-m0405-open", "s55-m0405-plain"} {
		var owner string
		var finNull bool
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT owner_id, finished_at IS NULL FROM racer_tasks WHERE id=?`, id).Scan(&owner, &finNull); err != nil {
			t.Fatal(err)
		}
		if owner != "dead-owner" || !finNull {
			t.Fatalf("M04-05 复现：升级验证期内任务 %s 被提前修改，owner=%q finNull=%v", id, owner, finNull)
		}
	}
}

// TestS55M0406SettleRestartedReviewsFinishErrorContinuesBatch 验证 S55-P2-14（M04-06）：
// 启动补查 settleRestartedReviews(ctx, true) 遇到单任务写 finished_at 失败时，必须记录日志、
// 交还执行权、将该任务记入 held 并继续处理同批后续任务，严禁提前中止而跳过单机死有限轮任务清场。
func TestS55M0406SettleRestartedReviewsFinishErrorContinuesBatch(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
		card := autoCard(q.AccountID, "ep-"+q.AccountID)
		return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-" + q.AccountID}, Owned: []*AllocateResult{card}}, nil
	}}
	e := newRacerTestEnv(t, a, nil)
	registerTestCLIAccount(t, e, "acc-r2")
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339)

	cp1, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-1"}}},
	}})
	cp2, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-2"}}},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES
		('s55-m0406-a-fail', '单任务写终态失败', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?),
		('s55-m0406-b-ok', '同批后续任务', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?),
		('s55-m0406-finite', '遗留死有限轮任务', 'running', 'live', 'old-owner', ?, 1, 0, '{}', ?)`,
		now, string(cp1), now,
		now, string(cp2), now,
		now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `CREATE TRIGGER fail_m0406_finish BEFORE UPDATE OF finished_at ON racer_tasks
		WHEN NEW.id = 's55-m0406-a-fail' AND NEW.finished_at IS NOT NULL
		BEGIN SELECT RAISE(ABORT, 'mock finish write failure'); END`); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
		t.Fatalf("M04-06 复现：单任务写 finished_at 失败导致整批 RecoverInterruptedTasks 中止返回错误：%v", err)
	}

	// 任务 1 应留置（finished_at IS NULL）且释放失效 owner。
	var owner1 string
	var fin1Null bool
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(owner_id,''), finished_at IS NULL FROM racer_tasks WHERE id='s55-m0406-a-fail'`).Scan(&owner1, &fin1Null); err != nil {
		t.Fatal(err)
	}
	if !fin1Null || owner1 != "" {
		t.Fatalf("写终态失败的单任务应留置并清空旧 owner，owner=%q fin1Null=%v", owner1, fin1Null)
	}
	// 同批任务 2 应正常结清。
	var fin2Null bool
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at IS NULL FROM racer_tasks WHERE id='s55-m0406-b-ok'`).Scan(&fin2Null); err != nil || fin2Null {
		t.Fatalf("同批后续任务应正常写 finished_at，fin2Null=%v err=%v", fin2Null, err)
	}
	// 遗留死有限轮任务 3 必须被清场为 cancelled 并写 finished_at。
	var st3 string
	var fin3Null bool
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT status, finished_at IS NULL FROM racer_tasks WHERE id='s55-m0406-finite'`).Scan(&st3, &fin3Null); err != nil {
		t.Fatal(err)
	}
	if st3 != "cancelled" || fin3Null {
		t.Fatalf("M04-06 复现：遗留死有限轮任务未被清场，status=%q fin3Null=%v", st3, fin3Null)
	}
}

// TestS55M1702RestartWarnUsesNanosecondTimestamp 验证 S55-P2-42（M17-02 配合）：
// warnRestartedClaims 写入 audit_logs.created_at 必须采用纳秒精度（RFC3339Nano），
// 确保同自然秒后半段新落库的真实端点告警严格晚于同秒前半段冻结的探针时刻，不被误关。
func TestS55M1702RestartWarnUsesNanosecondTimestamp(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		card := autoCard("acc-r1", "ep-m1702-race")
		return ReviewSnapshot{Kind: "cli", Endpoints: []string{"ep-m1702-race"}, Owned: []*AllocateResult{card}}, nil
	}, stop: func(ReleaseRequest) (bool, error) {
		return false, errors.New("模拟释放失败触发真实端点告警")
	}}
	e := newRacerTestEnv(t, a, nil)
	ctx := t.Context()

	probeAt := time.Date(2026, 12, 17, 12, 0, 0, 200_000_000, time.UTC)
	warnAt := time.Date(2026, 12, 17, 12, 0, 0, 750_123_456, time.UTC)
	e.svc.nowFunc = func() time.Time { return warnAt }

	cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-m1702"}}},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES ('s55-m1702-nano', '纳秒时间戳', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?)`,
		probeAt.Format(time.RFC3339), string(cp), probeAt.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
		t.Fatal(err)
	}
	var createdAt string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT created_at FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-m1702-nano'`).Scan(&createdAt); err != nil {
		t.Fatal(err)
	}
	parsed, err := time.Parse(time.RFC3339Nano, createdAt)
	if err != nil {
		t.Fatalf("created_at=%q 无法按 RFC3339Nano 解析：%v", createdAt, err)
	}
	if parsed.Nanosecond() == 0 || !parsed.Equal(warnAt) || !parsed.After(probeAt) {
		t.Fatalf("M17-02 复现：重启补查告警落库时间未保留纳秒精度，created_at=%q（期望=%s，探针=%s）", createdAt, warnAt.Format(time.RFC3339Nano), probeAt.Format(time.RFC3339Nano))
	}
}

// TestS55X104RestartWarnDedupLegacyEndpointLabel 验证 S55-P2-75（X1-04）：
// 原地升级重跑未结清任务时，重启补查告警去重必须兼容旧版把中文标签写入 metadata_json.endpoint
// 且不含 claim_label 字段的存量告警，严禁插入重复标签告警，同时不误挡同账号其他新线索。
func TestS55X104RestartWarnDedupLegacyEndpointLabel(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{}, errors.New("模拟云端清单读取失败")
	}}
	e := newRacerTestEnv(t, a, nil)
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339)

	// 预置旧版告警：中文标签直接写在 endpoint，无 claim_label 字段。
	legacyMeta, _ := json.Marshal(map[string]any{
		"account_id": "acc-r1",
		"endpoint":   "CLI 会话 peer-legacy",
		"mode":       "live",
	})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
		VALUES ('aud-x104-legacy','system','racer.winner_unlocated','s55-x104-dedup','warning','旧版标签告警',?,?)`,
		string(legacyMeta), now); err != nil {
		t.Fatal(err)
	}
	cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {Claims: []ReviewClaim{
			{Kind: "cli", Name: "peer-legacy"},
			{Kind: "cli", Name: "peer-brand-new"},
		}},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES ('s55-x104-dedup', '旧版标签去重', 'succeeded', 'live', 'old-owner', ?, 0, 0, ?, ?)`, now, string(cp), now); err != nil {
		t.Fatal(err)
	}

	if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
		t.Fatal(err)
	}
	var total int
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s55-x104-dedup'`).Scan(&total); err != nil {
		t.Fatal(err)
	}
	// 期望：旧版 peer-legacy 被去重保留原 1 条 + 新增 peer-brand-new 1 条 = 2 条；若未兼容旧版则会变成 3 条。
	if total != 2 {
		t.Fatalf("X1-04 复现：旧版写入 endpoint 的标签型告警去重失败，期望总计 2 条，实际=%d 条", total)
	}
}
