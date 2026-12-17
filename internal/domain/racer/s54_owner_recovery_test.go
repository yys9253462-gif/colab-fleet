package racer

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestS54P275ClusterStaleOwnerRechecksOpenClaimsBeforeSettle 验证 P2-75：
// 集群模式下失联回收含未闭合创建线索的 succeeded / cancelled 任务时，
// recoverStaleOwners 必须先原子抢占收尾权、执行只查不申核对、双查释放迟到卡或写入持久化告警后再写 finished_at；
// 跨模式失联任务绝不触碰云端且不写死 finished_at，仅交还失联所有权留置。
func TestS54P275ClusterStaleOwnerRechecksOpenClaimsBeforeSettle(t *testing.T) {
	staleHB := func(now time.Time) string {
		return now.Add(-6 * time.Minute).UTC().Format(time.RFC3339)
	}

	t.Run("集群失联succeeded任务先核对并双查释放迟到卡再结清", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			card := autoCard("acc-r1", "ep-cluster-succ")
			card.ManagedCLI = true
			card.CLISessionName = "peer-cluster-succ"
			return ReviewSnapshot{
				Kind:        "cli",
				Endpoints:   []string{"ep-cluster-succ"},
				Owned:       []*AllocateResult{card},
				BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-cluster-succ", Endpoint: "ep-cluster-succ"}},
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC()
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-cluster-succ"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('p275-succ', '集群失联首胜补查', 'succeeded', 'live', 0, 0, 'replica-a', ?, ?, ?)`,
			staleHB(now), string(cp), staleHB(now)); err != nil {
			t.Fatal(err)
		}

		peer := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		peer.clustered = true
		defer peer.Shutdown()

		if err := peer.recoverStaleOwners(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		if reads.Load() == 0 {
			t.Fatal("P2-75 复现：集群失联回收直接结清 succeeded 任务，跳过未闭合线索云端核对（reads=0）")
		}
		if !slices.ContainsFunc(a.releasedSnapshot(), func(r ReleaseRequest) bool {
			return r.ColabEndpoint == "ep-cluster-succ" && r.Reviewed && r.EnforceDoubleCheck
		}) {
			t.Fatalf("未对集群失联任务的迟到卡执行双查释放，释放=%+v", a.releasedSnapshot())
		}
		got, err := peer.GetTask(t.Context(), "p275-succ")
		if err != nil || got.Status != "succeeded" || got.FinishedAt == nil {
			t.Fatalf("释放核清后应保持 succeeded 并写入 finished_at，status=%s finished=%v err=%v", got.Status, got.FinishedAt, err)
		}
	})

	t.Run("集群失联cancelled任务查不清时登记未定位告警与review_alert日志再结清", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{}, errors.New("测试：云端清单错误")
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC()
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-cluster-stop", Accelerator: "T4"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('p275-cancel', '集群失联停止收尾', 'cancelled', 'live', 0, 0, 'replica-a', ?, ?, ?)`,
			staleHB(now), string(cp), staleHB(now)); err != nil {
			t.Fatal(err)
		}

		peer := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		peer.clustered = true
		defer peer.Shutdown()

		if err := peer.recoverStaleOwners(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		if reads.Load() == 0 {
			t.Fatal("P2-75 复现：集群失联回收直接结清 cancelled 任务，跳过未闭合线索核对（reads=0）")
		}
		var metaRaw string
		if err := e.store.Reader().QueryRow(`SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p275-cancel'`).Scan(&metaRaw); err != nil {
			t.Fatalf("集群失联 cancelled 任务查不清时缺少 racer.winner_unlocated 持久化告警：%v", err)
		}
		var meta map[string]any
		_ = json.Unmarshal([]byte(metaRaw), &meta)
		if ep, _ := meta["endpoint"].(string); ep != "" {
			t.Errorf("未定位线索严禁写中文伪端点标签，实际=%q", ep)
		}
		if src, _ := meta["source_type"].(string); src != "restart_stop_recheck" {
			t.Errorf("cancelled 失联核对来源应为 restart_stop_recheck，实际=%q", src)
		}
		got, err := peer.GetTask(t.Context(), "p275-cancel")
		if err != nil || got.Status != "cancelled" || got.FinishedAt == nil {
			t.Fatalf("写完告警后应保持 cancelled 并写入 finished_at，status=%s finished=%v err=%v", got.Status, got.FinishedAt, err)
		}
		if !slices.ContainsFunc(got.Logs, func(l RacerLogEntry) bool {
			return l.Type == "review_alert" && strings.Contains(l.Message, "停止后核对")
		}) {
			t.Errorf("任务日志缺少 review_alert：%v", got.Logs)
		}
	})

	t.Run("跨模式集群失联含未闭合线索任务仅交权留置不写死也不越界查云端", func(t *testing.T) {
		var reads atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			return ReviewSnapshot{}, errors.New("禁止跨模式查云端")
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC()
		if _, err := e.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-cross"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('p275-cross', '跨模式失联', 'succeeded', 'live', 0, 0, 'replica-a', ?, ?, ?)`,
			staleHB(now), string(cp), staleHB(now)); err != nil {
			t.Fatal(err)
		}
		peer := NewService(e.store, e.svc.vault, e.memBus, "simulation", a, nil)
		peer.clustered = true
		defer peer.Shutdown()

		if err := peer.recoverStaleOwners(t.Context(), now); err != nil {
			t.Fatal(err)
		}
		if reads.Load() != 0 {
			t.Fatalf("演练模式下绝不得越界读取实机云端，reads=%d", reads.Load())
		}
		var owner string
		var hb, fin *string
		if err := e.store.Reader().QueryRow(`SELECT owner_id, owner_heartbeat_at, finished_at FROM racer_tasks WHERE id='p275-cross'`).Scan(&owner, &hb, &fin); err != nil {
			t.Fatal(err)
		}
		if owner != "" || hb != nil || fin != nil {
			t.Fatalf("跨模式失联任务应释放旧执行权并保持未结清，实际 owner=%q hb=%v fin=%v", owner, hb, fin)
		}
	})

	t.Run("告警写库失败时保留未结清状态等待后续重试", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("清单异常")
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC()
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-wfail"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('p275-wfail', '告警失败保留', 'cancelled', 'live', 0, 0, 'replica-a', ?, ?, ?)`,
			staleHB(now), string(cp), staleHB(now)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_p275_warn BEFORE INSERT ON audit_logs WHEN NEW.action='racer.winner_unlocated' BEGIN SELECT RAISE(ABORT,'db busy'); END`); err != nil {
			t.Fatal(err)
		}
		peer := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		peer.clustered = true
		defer peer.Shutdown()

		_ = peer.recoverStaleOwners(t.Context(), now)
		var fin *string
		if err := e.store.Reader().QueryRow(`SELECT finished_at FROM racer_tasks WHERE id='p275-wfail'`).Scan(&fin); err != nil {
			t.Fatal(err)
		}
		if fin != nil {
			t.Fatalf("告警写库失败时绝不可提前写死 finished_at，实际=%v", *fin)
		}
	})
}

// TestS54REV102ClusterPeriodicRecheckAtomicClaimAndLabelDedup 验证 REV1-02：
//  1. 集群多控制面副本并发执行 settleRestartedReviews(ctx, false) 处理无主未闭合线索任务时，
//     必须通过数据库条件更新原子抢占执行权，仅唯一赢家查询云端、写入单条告警并结清任务；
//  2. warnRestartedClaims 对空端点标签型告警必须按 (resource, account_id, claim_label) 精确去重，
//     且不误吞同账号不同 claim_label 的告警；
//  3. 周期巡检原子抢占后若遇告警写库失败，必须交还执行权（owner_id=”, owner_heartbeat_at=NULL），
//     使其他健康副本在数据库恢复后可立即抢占重试结清。
func TestS54REV102ClusterPeriodicRecheckAtomicClaimAndLabelDedup(t *testing.T) {
	t.Run("双副本并发周期巡检无主任务必须原子抢占仅单次查云与单条告警", func(t *testing.T) {
		var reads atomic.Int32
		entered := make(chan struct{}, 2)
		releaseRead := make(chan struct{})
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(releaseRead) }) }
		defer unblock()

		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			reads.Add(1)
			entered <- struct{}{}
			<-releaseRead
			return ReviewSnapshot{}, errors.New("测试：云端查询超时，转入未定位告警")
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-cluster-race", Accelerator: "T4"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('rev102-race', '双副本并发抢占', 'cancelled', 'live', 0, 0, '', NULL, ?, ?)`, string(cp), now); err != nil {
			t.Fatal(err)
		}

		repA := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		repA.clustered = true
		defer repA.Shutdown()
		repB := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		repB.clustered = true
		defer repB.Shutdown()

		doneCh := make(chan error, 2)
		run := func(svc *Service) {
			_, _, err := svc.settleRestartedReviews(t.Context(), false)
			doneCh <- err
		}
		go run(repA)
		go run(repB)

		// 等待第一个副本进入云端查询。
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("等待首个副本进入云端复核超时")
		}
		// 正确实现下，第二个副本抢占失败会立即返回（doneCh 收到 1 个完成信号），
		// 而旧代码下第二个副本会直接穿透撞入第二个 entered。
		select {
		case <-entered:
			unblock()
		case <-doneCh:
			// 输家已因抢占失败安全返回，放行赢家完成。
			unblock()
			// 回收赢家结果前把已经取出的这个结果放回统计。
			select {
			case err := <-doneCh:
				if err != nil {
					t.Fatalf("赢家周期巡检报错：%v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("等待赢家完成超时")
			}
			goto verify
		case <-time.After(5 * time.Second):
			unblock()
			t.Fatal("等待第二副本抢占结果超时")
		}
		for range 2 {
			if err := <-doneCh; err != nil {
				t.Fatalf("副本周期巡检报错：%v", err)
			}
		}

	verify:
		if got := reads.Load(); got != 1 {
			t.Fatalf("REV1-02 复现：双副本并发周期巡检无主任务未原子抢占，重复查询云端次数=%d（期望 1）", got)
		}
		var audits int
		if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='rev102-race'`).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if audits != 1 {
			t.Fatalf("REV1-02 复现：空端点标签告警被重复写入，audit_logs 数量=%d（期望 1）", audits)
		}
		task, err := repA.GetTask(t.Context(), "rev102-race")
		if err != nil || task.FinishedAt == nil {
			t.Fatalf("赢家完成后任务应落盘 finished_at，finished=%v err=%v", task.FinishedAt, err)
		}
		var alertLogs int
		for _, ev := range task.Logs {
			if ev.Type == "review_alert" {
				alertLogs++
			}
		}
		if alertLogs != 1 {
			t.Fatalf("任务日志应仅写入 1 条 review_alert，实际=%d", alertLogs)
		}
	})

	t.Run("空端点标签型告警重试按resource与account_id与claim_label精确去重", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{
				{Kind: "cli", Name: "peer_dup_1", Accelerator: "T4"},
			}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('rev102-dedup', '空端点标签去重', 'cancelled', 'live', 0, 0, '', NULL, ?, ?)`, string(raw), now); err != nil {
			t.Fatal(err)
		}
		left := []restartUnresolvedAccount{{accountID: "acc-r1"}}
		if err := e.svc.warnRestartedClaims(t.Context(), "rev102-dedup", "live", "restart_stop_recheck", cp, left); err != nil {
			t.Fatal(err)
		}
		// 模拟写 finished_at 失败后重试再次调用 warnRestartedClaims。
		if err := e.svc.warnRestartedClaims(t.Context(), "rev102-dedup", "live", "restart_stop_recheck", cp, left); err != nil {
			t.Fatal(err)
		}
		var audits int
		if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='rev102-dedup'`).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if audits != 1 {
			t.Fatalf("REV1-02 复现：相同空端点标签重复调用 warnRestartedClaims 写入了 %d 条告警（期望 1）", audits)
		}
		// 同账号新增不同 claim_label 不得被误去重。
		cp2 := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{
				{Kind: "cli", Name: "peer_dup_1", Accelerator: "T4"},
				{Kind: "cli", Name: "peer_dup_2", Accelerator: "L4"},
			}},
		}}
		if err := e.svc.warnRestartedClaims(t.Context(), "rev102-dedup", "live", "restart_stop_recheck", cp2, left); err != nil {
			t.Fatal(err)
		}
		if err := e.store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='rev102-dedup'`).Scan(&audits); err != nil {
			t.Fatal(err)
		}
		if audits != 2 {
			t.Fatalf("同账号不同 claim_label 应新增第 2 条告警，实际=%d", audits)
		}
	})

	t.Run("周期巡检抢占后告警写库失败释放执行权供其他副本接力结清", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("测试：云端不可达")
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		cp, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-handoff"}}},
		}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('rev102-handoff', '写失败交权', 'cancelled', 'live', 0, 0, '', NULL, ?, ?)`, string(cp), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_rev102_warn BEFORE INSERT ON audit_logs WHEN NEW.action='racer.winner_unlocated' BEGIN SELECT RAISE(ABORT,'db busy'); END`); err != nil {
			t.Fatal(err)
		}
		repA := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		repA.clustered = true
		defer repA.Shutdown()
		repB := NewService(e.store, e.svc.vault, e.memBus, "live", a, nil)
		repB.clustered = true
		defer repB.Shutdown()

		_, held, err := repA.settleRestartedReviews(context.Background(), false)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(held, "rev102-handoff") {
			t.Fatalf("写告警失败的任务应进入 held 留置列表，实际=%v", held)
		}
		var owner string
		var hb, fin *string
		if err := e.store.Reader().QueryRow(`SELECT COALESCE(owner_id,''), owner_heartbeat_at, finished_at FROM racer_tasks WHERE id='rev102-handoff'`).Scan(&owner, &hb, &fin); err != nil {
			t.Fatal(err)
		}
		if owner != "" || hb != nil || fin != nil {
			t.Fatalf("写告警失败后必须释放抢占执行权并保持未结清，实际 owner=%q hb=%v fin=%v", owner, hb, fin)
		}

		// 数据库恢复后，另一副本 repB 必须可立即抢占并完成落盘结清。
		if _, err := e.store.SQL.Exec(`DROP TRIGGER block_rev102_warn`); err != nil {
			t.Fatal(err)
		}
		settled, _, err := repB.settleRestartedReviews(context.Background(), false)
		if err != nil || settled != 1 {
			t.Fatalf("数据库恢复后其他副本应立即接力结清，settled=%d err=%v", settled, err)
		}
	})
}
