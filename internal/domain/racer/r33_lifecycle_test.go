package racer

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestR33SyncCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	observed := make(chan bool, 1)
	a := &scriptedAllocator{fn: func(c context.Context, _ AllocateRequest) (*AllocateResult, error) {
		cancel()
		select {
		case <-c.Done():
			observed <- true
		case <-time.After(time.Second):
			observed <- false
		}
		return nil, context.Canceled
	}}
	e := newRacerTestEnv(t, a, nil)
	_, _ = e.svc.StartTask(ctx, StartRacerRequest{AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, ExecuteSync: true}, "test")
	select {
	case ok := <-observed:
		if !ok {
			t.Fatal("同步申请未接收调用方取消")
		}
	default:
		t.Fatal("未运行模拟分配器")
	}
}

func TestR33RetryRespectsNoDirect(t *testing.T) {
	var calls atomic.Int32
	e := newRacerTestEnv(t, &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
		calls.Add(1)
		return nil, colab.ErrNoCapacity
	}}, nil)
	no := false
	req := StartRacerRequest{AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, RegionCodes: nil, IncludeDirectRegion: &no, MultiRegionEnabled: true, ExecuteSync: true}
	original, err := e.svc.StartTask(t.Context(), req, "test")
	if err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 0 {
		t.Fatal("初次不应直连")
	}
	_, err = e.svc.RetryTask(t.Context(), original.ID, "test")
	if err != nil {
		t.Fatal(err)
	}
	e.svc.tasksWG.Wait()
	if calls.Load() != 0 {
		t.Fatal("禁止直连的空地区任务重试时误走直连")
	}
}

// 公开异步接口已实测畅通多账号与多区域代理并发，混选公开授权账号与普通账号必须正常放行并派发。
func TestR33PublicMixed(t *testing.T) {
	var seen sync.Map
	alloc := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		seen.Store(r.AccountID, true)
		return nil, colab.ErrNoCapacity
	}}
	e := newRacerTestEnv(t, alloc, nil)
	_, err := e.store.SQL.Exec("INSERT INTO accounts(id,alias,email,tier,role,status,cu_balance,created_at,updated_at) VALUES('public','public','pub@example.invalid','pro','compute','active',100,'','');INSERT INTO google_account_bindings(account_id,mode,email_key) VALUES('public','live','public')")
	if err != nil {
		t.Fatal(err)
	}
	_, err = e.svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"public", "acc-r1"}, MaxAttempts: 1, ExecuteSync: true}, "test")
	if err != nil {
		t.Fatalf("公开授权与其他账号混选并发应放行，实际报错 %v", err)
	}
	if _, ok := seen.Load("public"); !ok {
		t.Error("混选任务未派发公开授权账号")
	}
	if _, ok := seen.Load("acc-r1"); !ok {
		t.Error("混选任务未派发普通账号")
	}
}

func TestR33ShutdownWarningSurvivesLateExit(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	id := "pending-release"
	_, err := e.store.SQL.Exec("INSERT INTO racer_tasks (id,name,status,owner_id,created_at,mode) VALUES(?,?,'running',?,'2026-01-01T00:00:00Z','live')", id, id, e.svc.eventSource)
	if err != nil {
		t.Fatal(err)
	}
	run := &activeTaskLog{mode: "live", entries: []RacerLogEntry{{Type: "started", TaskID: id}}}
	e.svc.mu.Lock()
	e.svc.activeLogs[id] = run
	e.svc.mu.Unlock()
	e.svc.finalizeTimedOutTasksOnShutdown([]string{id})
	if len(run.entries) != 2 || run.entries[1].Type != "release_unconfirmed" {
		t.Error("活动日志未保留停机告警")
	}
	if err = e.svc.persistTaskState(t.Context(), id, "failed", []RacerLogEntry{{Type: "late", TaskID: id}}, nil, 0, 0, 0, 0, "2026-01-01T00:00:00Z"); err != nil {
		t.Fatal(err)
	}
	var logs, tail string
	err = e.store.Reader().QueryRow("select logs_json,logs_tail_json from racer_tasks where id=?", id).Scan(&logs, &tail)
	if err != nil || !strings.Contains(logs, "release_unconfirmed") || !strings.Contains(tail, "release_unconfirmed") {
		t.Fatal("迟到收尾冲掉停机待核对告警", err)
	}
}

type slowR33Bus struct {
	bus.EventBus
	entered, unblock chan struct{}
}

func (b slowR33Bus) Publish(ctx context.Context, _ string, _ []byte) error {
	close(b.entered)
	select {
	case <-ctx.Done():
	case <-b.unblock:
	}
	return nil
}
func TestR33SlowEvents(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	b := slowR33Bus{e.memBus, make(chan struct{}), make(chan struct{})}
	defer close(b.unblock)
	e.svc.bus = b
	done := make(chan struct{})
	go func() { e.svc.publishEvent(t.Context(), RacerLogEntry{Type: "concurrency", Mode: "live"}); close(done) }()
	select {
	case <-b.entered:
	case <-time.After(time.Second):
		t.Fatal("未发布事件")
	}
	select {
	case <-done:
	case <-time.After(500 * time.Millisecond):
		t.Fatal("耗时消息阻塞抢卡循环")
	}
}

func TestR33RetiredSharedLease(t *testing.T) {
	p := newDialerPool()
	defer p.closeAll()
	call := &inflightDial{gen: p.currentGenLocked("x"), done: make(chan struct{}), entry: &pooledDialer{retired: true}}
	p.inflight["x"] = call
	var calls atomic.Int32
	result := make(chan error, 1)
	go func() {
		_, err := p.acquireLease(t.Context(), &RegionCandidate{NodeID: "x", OpenDialer: func(context.Context) (DialFunc, func() error, error) {
			calls.Add(1)
			return nil, nil, errors.New("不应重建")
		}})
		result <- err
	}()
	timeout := time.Now().Add(time.Second)
	for {
		p.mu.Lock()
		joined := call.waiters > 0
		if joined {
			delete(p.inflight, "x")
			close(call.done)
		}
		p.mu.Unlock()
		if joined {
			break
		}
		if time.Now().After(timeout) {
			t.Fatal("未加入共享建连")
		}
		time.Sleep(time.Millisecond)
	}
	if e := <-result; e == nil || calls.Load() != 0 {
		t.Fatal("同轮已熔断出口仍重建")
	}
}

func TestR33WinnerRetryFreshID(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	orig := e.store.SQL
	_, err := orig.Exec(`INSERT INTO racer_tasks(id,name,status,owner_id,created_at) VALUES('r','r','running',?,'');
 INSERT INTO pool_nodes(id,name,account_id,gpu_type,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
 VALUES('old','old','acc-r1','T4-16GB','orphan','demo','live','','','')`, e.svc.eventSource)
	if err != nil {
		t.Fatal(err)
	}
	var n atomic.Int32
	db := sql.OpenDB(&txInjectOccupiedConnector{base: orig.Driver(), dsn: e.store.DSN, onBeginTx: func(conn driver.Conn) error {
		stmt := "UPDATE pool_nodes SET status='stopped' WHERE id='old'"
		if n.Add(1) == 1 {
			stmt = `CREATE TEMP TRIGGER retry_once BEFORE UPDATE ON racer_tasks BEGIN SELECT RAISE(ABORT,'database is locked');END`
		}
		_, err := conn.(driver.ExecerContext).ExecContext(t.Context(), stmt, nil)
		return err
	}})
	defer db.Close()
	e.store.SQL = db
	defer func() { e.store.SQL = orig }()
	w := winnerEntry{account: candidateAccount{id: "acc-r1", alias: "模拟"}, res: &AllocateResult{PublicV1Beta: true, Mode: "live", GPUType: "T4-16GB", ColabEndpoint: "demo", VRAMTotalGB: 16}}
	id, err := e.svc.persistWinnerNode(t.Context(), "r", &w, StartRacerRequest{}, false, 300, "2026-12-14T00:00:00Z")
	// 旧要求只限制不可沿用旧主键。用户已将同一端点停机后，也不能换新主键重新插入。
	if n.Load() != 2 || !errors.Is(err, errWinnerStopped) || id == "old" {
		t.Fatalf("重试未识别已停止端点，次数=%d 错误=%v", n.Load(), err)
	}
	// 测试注入的停机也在同一事务内，回滚后只应留下原 orphan 记录。
	var count, original int
	if err := orig.QueryRow("SELECT COUNT(*),SUM(CASE WHEN id='old' AND status='orphan' THEN 1 ELSE 0 END) FROM pool_nodes WHERE colab_endpoint='demo'").Scan(&count, &original); err != nil || count != 1 || original != 1 {
		t.Fatalf("重试后应仅保留原节点，节点=%d，原始=%d，错误=%v", count, original, err)
	}
}

func TestR33NoLateFailoverNotice(t *testing.T) {
	// 熔断首个出口时同步取消任务，备用出口没有实际派发，不应写入热切日志。
	var svc *Service
	var firstClosed, secondCalled atomic.Bool
	dial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("模拟拨号") }
	reg := &fakeMultiRegionProvider{slots: []RegionExitSlot{{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{
		{NodeID: "p1", NodeName: "一", RegionCode: "US", Dial: dial, Close: func() error {
			svc.mu.RLock()
			defer svc.mu.RUnlock()
			for _, cancel := range svc.activeCancels {
				cancel()
				firstClosed.Store(true)
			}
			return nil
		}},
		{NodeID: "p2", NodeName: "二", RegionCode: "US", Dial: dial},
	}}}}
	a := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
		if r.CandidateID == "p2" {
			secondCalled.Store(true)
		}
		return nil, &ProxyRouteError{Message: "模拟出口故障"}
	}}
	e := newRacerTestEnv(t, a, reg)
	svc = e.svc
	no := false
	task, err := svc.StartTask(t.Context(), StartRacerRequest{AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, RegionCodes: []string{"US"}, IncludeDirectRegion: &no, MultiRegionEnabled: true, ExecuteSync: true}, "test")
	if err != nil || !firstClosed.Load() || secondCalled.Load() {
		t.Fatalf("取消时序错误 %v", err)
	}
	for _, ev := range task.Logs {
		if ev.Type == "region_failover" {
			t.Error("未派发备用出口却记录热切")
		}
	}
}
func TestR33BoundedEventBacklog(t *testing.T) {
	s := Service{broadcasting: true}
	s.enqueueBroadcastLocked(RacerLogEntry{Type: "release_unconfirmed"})
	for range 2 * broadcastCapacity {
		s.enqueueBroadcastLocked(RacerLogEntry{Type: "concurrency"})
	}
	s.enqueueBroadcastLocked(RacerLogEntry{Type: "task_failed"})
	if len(s.broadcastPending) != broadcastCapacity || s.broadcastPending[0].Type != "release_unconfirmed" || s.broadcastPending[broadcastCapacity-1].Type != "task_failed" {
		t.Fatal("过载后积压无界或丢失告警")
	}
}
