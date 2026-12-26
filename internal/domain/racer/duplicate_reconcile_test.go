package racer

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

type peerReleaseFixture struct {
	*scriptedAllocator
	confirmed bool
}

type peerScanFixture struct {
	pool.ColabRuntimeOperator
	scan func(context.Context, string) ([]pool.RemoteAssignment, error)
}

func (f peerScanFixture) ScanRemoteAssignments(ctx context.Context, id string) ([]pool.RemoteAssignment, error) {
	return f.scan(ctx, id)
}

func TestRacerLateScanCannotAdoptReleasedPeer(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	started := time.Now().UTC()
	scans := 0
	op := peerScanFixture{scan: func(ctx context.Context, id string) ([]pool.RemoteAssignment, error) {
		scans++
		session := "nexus-new"
		if scans == 1 {
			// 发起扫描时，副卡尚未入池。清单已读取，退卡在扫描回写前得到确认。
			session = "nexus-old"
			err := env.svc.reconcileReleasedPeer(ctx, started, &AllocateResult{ManagedCLI: true, AccountID: id, ColabEndpoint: "ep", CLISessionName: session, Mode: "live"})
			if err != nil {
				t.Fatal(err)
			}
		}
		return []pool.RemoteAssignment{{ColabEndpoint: "ep", CLISessionName: session, GPUType: "T4-16GB", CUPerHour: 2}}, nil
	}}
	cards := pool.NewService(env.store, nil, env.memBus, env.memBus, core.ModeLive, op)
	for i := 0; i < 2; i++ {
		out, err := cards.ScanAccountsForUntracked(t.Context(), []string{"acc-r1"}, "test")
		if err != nil {
			t.Fatal(err)
		}
		var active int
		var burn float64
		if err := env.store.Reader().QueryRow(`SELECT (SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='ep'),burn_rate_per_hour FROM accounts WHERE id='acc-r1'`).Scan(&active, &burn); err != nil {
			t.Fatal(err)
		}
		if active != i || out.OrphansFound != i || burn != float64(i*2) {
			t.Fatalf("第 %d 次扫描纳管 %d，活动记录 %d，燃速 %g", i+1, out.OrphansFound, active, burn)
		}
	}
}

func TestRacerWinnerRestoresBurnAfterPeerRemoval(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	now := core.UTCNowISO()
	if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('task-burn','测试','running','live',?,?)", env.svc.eventSource, now); err != nil {
		t.Fatal(err)
	}
	// 只纳管了多余卡且已完成清理，胜卡此时还未登记，燃速应随胜卡一起入库。
	res := &AllocateResult{AccountID: "acc-r1", ManagedCLI: true, Mode: "live", GPUType: "T4-16GB", VerifiedVRAMGB: 16, CUPerHour: 1.96, ColabEndpoint: "ep-winner", CLISessionName: "nexus-win"}
	win := &winnerEntry{account: candidateAccount{id: "acc-r1", alias: "测试"}, res: res}
	if _, err := env.svc.persistWinnerNode(t.Context(), "task-burn", win, StartRacerRequest{}, true, 300, now); err != nil {
		t.Fatal(err)
	}
	var burn float64
	if err := env.store.Reader().QueryRow("SELECT burn_rate_per_hour FROM accounts WHERE id='acc-r1'").Scan(&burn); err != nil {
		t.Fatal(err)
	}
	if burn != 1.96 {
		t.Fatalf("胜卡入池后燃速为 %g，预期 1.96", burn)
	}
}

func (a *peerReleaseFixture) Release(ctx context.Context, req ReleaseRequest) (bool, error) {
	_, err := a.scriptedAllocator.Release(ctx, req)
	return a.confirmed, err
}

func TestRacerReconcilesPeerAdoptedDuringAllocation(t *testing.T) {
	for _, tc := range []struct {
		name      string
		confirmed bool
		wantPeers int
	}{
		{"已确认退卡", true, 0},
		{"退卡未核实", false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "US", Candidates: []RegionCandidate{{NodeID: "us"}}},
				{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp"}}},
			}}
			alloc := &peerReleaseFixture{scriptedAllocator: &scriptedAllocator{}, confirmed: tc.confirmed}
			env := newRacerTestEnv(t, alloc, regions)
			deadline, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			both := make(chan struct{})
			alloc.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.RegionCode == "US" {
					select {
					case <-both:
					case <-deadline.Done():
						return nil, deadline.Err()
					}
				} else {
					// 两个运行时已出现在官方清单，账号同步抢先入池。胜卡回执先返回。
					for _, code := range []string{"US", "JP"} {
						insertPeerNode(t, env, "node-colab-"+code, r.AccountID, "live", code, "nexus-"+code, core.UTCNowISO())
					}
					if _, err := env.store.SQL.Exec("UPDATE accounts SET burn_rate_per_hour=4 WHERE id=?", r.AccountID); err != nil {
						return nil, err
					}
					close(both)
					select {
					case <-ctx.Done():
					case <-deadline.Done():
						return nil, deadline.Err()
					}
				}
				return &AllocateResult{ManagedCLI: true, AccountID: r.AccountID, RuntimeID: "node-race-" + r.RegionCode, Mode: r.Mode,
					ColabEndpoint: r.RegionCode, CLISessionName: "nexus-" + r.RegionCode, GPUType: "T4-16GB", CUPerHour: 2, VerifiedVRAMGB: 16, VRAMTotalGB: 16}, nil
			}
			task, err := env.svc.StartTask(deadline, StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"},
				MultiRegionEnabled: true, RegionCodes: []string{"US", "JP"}, RegionProbeConcurrency: 2, MaxAttempts: 1, ExecuteSync: true}, "test")
			if err != nil {
				t.Fatal(err)
			}
			releases := alloc.releasedSnapshot()
			if task.Status != "succeeded" || task.WinnerNodeID == nil || *task.WinnerNodeID != "node-colab-US" || len(releases) != 1 || releases[0].ColabEndpoint != "JP" || !releases[0].EnforceDoubleCheck {
				t.Fatalf("胜卡或释放目标不符，状态 %s，释放 %+v", task.Status, releases)
			}
			var peers, winners, charges int
			var burn float64
			if err := env.store.Reader().QueryRow(`SELECT (SELECT COUNT(*) FROM pool_nodes WHERE colab_endpoint='JP'),
				(SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-US' AND status='running'),
				(SELECT COUNT(*) FROM ledger_records),burn_rate_per_hour FROM accounts WHERE id='acc-r1'`).Scan(&peers, &winners, &charges, &burn); err != nil {
				t.Fatal(err)
			}
			if peers != tc.wantPeers || winners != 1 || charges != 0 || burn != float64(2+2*tc.wantPeers) {
				t.Fatalf("多余卡 %d，胜卡 %d，补扣 %d，燃速 %g", peers, winners, charges, burn)
			}
		})
	}
}

func insertPeerNode(t *testing.T, env *racerTestEnv, id, account, mode, endpoint, session, created string) {
	t.Helper()
	_, err := env.store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,gpu_type,cu_per_hour,status,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
		VALUES(?,?,?,'colab','T4-16GB',2,'running',?,?,?,?,?,?)`, id, id, account, endpoint, session, mode, created, created, created)
	if err != nil {
		t.Error(err)
	}
}

func TestReconcileReleasedPeerScopeAndLateSync(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	now := time.Now().UTC()
	started := now.Add(-time.Second)
	at := now.Format(time.RFC3339)
	registerTestCLIAccount(t, env, "other")
	if _, err := env.store.SQL.Exec("UPDATE accounts SET sync_revision=5, sync_applied_revision=4"); err != nil {
		t.Fatal(err)
	}
	for _, row := range []struct{ id, account, mode, ep, alias, created string }{
		{"node-colab-peer", "acc-r1", "live", "ep", "session", at},
		{"node-adopt-peer", "acc-r1", "live", "ep", "session", at},
		{"node-orphan-peer", "acc-r1", "live", "ep", "session", at},
		{"node-colab-other", "other", "live", "ep", "session", at},
		{"node-colab-sim", "acc-r1", "simulation", "ep", "session", at},
		{"node-colab-mismatch", "acc-r1", "live", "ep", "other", at},
		{"node-colab-no-alias", "acc-r1", "live", "ep", "", at},
		{"node-colab-previous", "acc-r1", "live", "ep", "session", now.Add(-time.Hour).Format(time.RFC3339)},
		{"node-colab-win", "acc-r1", "live", "ep", "session", at},
		{"node-colab-new", "acc-r1", "live", "other", "session", at},
		{"node-race-peer", "acc-r1", "live", "ep", "session", at},
	} {
		insertPeerNode(t, env, row.id, row.account, row.mode, row.ep, row.alias, row.created)
	}
	if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,winner_node_id,created_at) VALUES('task-win','测试','succeeded','node-colab-win',?)", at); err != nil {
		t.Fatal(err)
	}
	if _, err := env.store.SQL.Exec("INSERT INTO recipe_deployments(id,node_id,recipe_id,recipe_name,status,created_at) VALUES('dep','node-adopt-peer','test','测试','running',?)", at); err != nil {
		t.Fatal(err)
	}
	res := &AllocateResult{ManagedCLI: true, Mode: "live", AccountID: "acc-r1", ColabEndpoint: "ep", CLISessionName: "session"}
	if err := env.svc.reconcileReleasedPeer(ctx, started, res); err != nil {
		t.Fatal(err)
	}
	var total, peers int
	var dep string
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*),SUM(CASE WHEN id IN ('node-colab-peer','node-adopt-peer','node-orphan-peer') THEN 1 ELSE 0 END),
		(SELECT status FROM recipe_deployments WHERE id='dep') FROM pool_nodes`).Scan(&total, &peers, &dep); err != nil {
		t.Fatal(err)
	}
	// BUG-06/OPT-03：node-adopt-peer 上存在活跃 running 部署，必须受活跃部署防线保护不被误删；
	// 同轮无活跃业务的 node-colab-peer 与 node-orphan-peer 应正常清理。
	if total != 9 || peers != 1 || dep != "running" {
		t.Fatalf("活跃部署保护期间剩余节点 %d，多余卡 %d，部署状态 %s", total, peers, dep)
	}
	// 部署停止后再次回收，node-adopt-peer 即可正常清理。
	if _, err := env.store.SQL.Exec("UPDATE recipe_deployments SET status='stopped' WHERE id='dep'"); err != nil {
		t.Fatal(err)
	}
	if err := env.svc.reconcileReleasedPeer(ctx, started, res); err != nil {
		t.Fatal(err)
	}
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*),SUM(CASE WHEN id IN ('node-colab-peer','node-adopt-peer','node-orphan-peer') THEN 1 ELSE 0 END),
		(SELECT status FROM recipe_deployments WHERE id='dep') FROM pool_nodes`).Scan(&total, &peers, &dep); err != nil {
		t.Fatal(err)
	}
	if total != 8 || peers != 0 || dep != "stopped" {
		t.Fatalf("部署停止后剩余节点 %d，多余卡 %d，部署状态 %s", total, peers, dep)
	}

	// 无对应本地节点时，仍需要挡住请求早于退卡、落库晚于退卡的旧清单。
	if _, err := env.store.SQL.Exec("UPDATE accounts SET sync_revision=7 WHERE id='acc-r1'"); err != nil {
		t.Fatal(err)
	}
	res.ColabEndpoint = "absent"
	if err := env.svc.reconcileReleasedPeer(ctx, started, res); err != nil {
		t.Fatal(err)
	}
	var applied, other int
	if err := env.store.Reader().QueryRow(`SELECT sync_applied_revision,(SELECT sync_applied_revision FROM accounts WHERE id='other') FROM accounts WHERE id='acc-r1'`).Scan(&applied, &other); err != nil {
		t.Fatal(err)
	}
	if applied != 8 || other != 4 {
		t.Fatalf("退卡后当前与其他账号同步序号 %d、%d", applied, other)
	}
}

func TestLegacyWebWinnerReusesSyncedNode(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	now := core.UTCNowISO()
	if _, err := env.store.SQL.Exec("INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('task-web','测试','running','live',?,?)", env.svc.eventSource, now); err != nil {
		t.Fatal(err)
	}
	// 等待其他区域退卡期间，账号同步已登记胜出端点。旧式网页分配没有公开接口或 CLI 标记。
	insertPeerNode(t, env, "node-colab-web", "acc-r1", "live", "ep", "", now)
	win := &winnerEntry{account: candidateAccount{id: "acc-r1", alias: "测试"}, res: &AllocateResult{
		AccountID: "acc-r1", Mode: "live", ColabEndpoint: "ep", GPUType: "T4-16GB", VerifiedVRAMGB: 16, CUPerHour: 2,
	}}
	id, err := env.svc.persistWinnerNode(t.Context(), "task-web", win, StartRacerRequest{}, true, 300, now)
	if err != nil {
		t.Fatal(err)
	}
	var saved string
	var active int
	var burn float64
	if err := env.store.Reader().QueryRow(`SELECT winner_node_id,
		(SELECT COUNT(*) FROM pool_nodes WHERE account_id='acc-r1' AND colab_endpoint='ep' AND status='running'),
		(SELECT burn_rate_per_hour FROM accounts WHERE id='acc-r1')
		FROM racer_tasks WHERE id='task-web' AND status='succeeded'`).Scan(&saved, &active, &burn); err != nil {
		t.Fatal(err)
	}
	if id != "node-colab-web" || saved != id || active != 1 || burn != 2 {
		t.Fatalf("胜卡活动记录 %d，燃速 %g，复用已同步节点 %t，任务绑定一致 %t", active, burn, id == "node-colab-web", saved == id)
	}
}

func TestLegacyWebReleasedPeerOnlyRemovesCurrentSync(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	registerTestCLIAccount(t, env, "other")
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Minute)
	at := start.Format(time.RFC3339)
	insertPeerNode(t, env, "node-colab-peer", "acc-r1", "live", "ep", "", at)
	// 比 start 早 2 秒的同轮时钟偏差卡位于 ±5 秒容差窗内，应一并清理；
	// 比 start 早 10 秒的本轮前存量旧卡超出 5 秒容差窗，必须保留。
	insertPeerNode(t, env, "node-colab-skew", "acc-r1", "live", "ep", "", start.Add(-2*time.Second).Format(time.RFC3339))
	insertPeerNode(t, env, "node-colab-old", "acc-r1", "live", "ep", "", start.Add(-10*time.Second).Format(time.RFC3339))
	insertPeerNode(t, env, "node-colab-other", "other", "live", "ep", "", at)
	insertPeerNode(t, env, "node-colab-win", "acc-r1", "live", "winner", "", at)
	insertPeerNode(t, env, "node-colab-cli", "acc-r1", "live", "ep", "distinct-cli", at)
	if _, err := env.store.SQL.Exec("UPDATE accounts SET burn_rate_per_hour=10 WHERE id='acc-r1'"); err != nil {
		t.Fatal(err)
	}
	res := &AllocateResult{Mode: "live", AccountID: "acc-r1", ColabEndpoint: "ep"}
	if err := env.svc.reconcileReleasedPeer(t.Context(), start, res); err != nil {
		t.Fatal(err)
	}
	var peers, remaining, charges int
	var burn float64
	if err := env.store.Reader().QueryRow(`SELECT (SELECT COUNT(*) FROM pool_nodes WHERE id IN ('node-colab-peer','node-colab-skew')),
		(SELECT COUNT(*) FROM pool_nodes), (SELECT COUNT(*) FROM ledger_records), burn_rate_per_hour
		FROM accounts WHERE id='acc-r1'`).Scan(&peers, &remaining, &charges, &burn); err != nil {
		t.Fatal(err)
	}
	if peers != 0 || remaining != 4 || charges != 0 || burn != 6 {
		t.Fatalf("多余卡 %d，剩余节点 %d，补扣 %d，燃速 %g", peers, remaining, charges, burn)
	}
}

// TestS65_P2_037_ReconcileReleasedPeerInvalidatesRemovedNodeTunnels 验证 P2-037 集成分支闭环：
// reconcileReleasedPeer 切接 pool.RemoveReleasedPeerInTxWithIDs 后，在事务提交成功时对实际被删的副卡逐一触发隧道与缓存失效回调；
// 未命中删除任何节点时绝不误触发回调。
func TestS65_P2_037_ReconcileReleasedPeerInvalidatesRemovedNodeTunnels(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	now := time.Now().UTC()
	started := now.Add(-time.Second)
	at := now.Format(time.RFC3339)

	insertPeerNode(t, env, "node-colab-p2037-a", "acc-r1", "live", "ep-p2037", "sess-p2037", at)
	insertPeerNode(t, env, "node-adopt-p2037-b", "acc-r1", "live", "ep-p2037", "sess-p2037", at)

	var invalidated []string
	env.svc.SetOnNodeInvalidated(func(nodeID string) {
		invalidated = append(invalidated, nodeID)
	})

	res := &AllocateResult{ManagedCLI: true, Mode: "live", AccountID: "acc-r1", ColabEndpoint: "ep-p2037", CLISessionName: "sess-p2037"}
	if err := env.svc.reconcileReleasedPeer(t.Context(), started, res); err != nil {
		t.Fatal(err)
	}
	slices.Sort(invalidated)
	want := []string{"node-adopt-p2037-b", "node-colab-p2037-a"}
	if !slices.Equal(invalidated, want) {
		t.Fatalf("P2-037 复现：reconcileReleasedPeer 事务提交后失效回调节点清单不符，got=%v want=%v", invalidated, want)
	}

	// 二次调用无对应节点可删时，绝不误触发失效回调。
	invalidated = nil
	if err := env.svc.reconcileReleasedPeer(t.Context(), started, res); err != nil {
		t.Fatal(err)
	}
	if len(invalidated) != 0 {
		t.Fatalf("未删除任何节点时不应触发失效回调，实际=%v", invalidated)
	}
}
