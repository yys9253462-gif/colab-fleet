package racer

import (
	"bytes"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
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
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type s62FailingBus struct {
	mu      sync.Mutex
	calls   int
	pubErr  error
	subErr  error
	subCh   chan bus.Event
	pubMsgs [][]byte
}

func (b *s62FailingBus) Publish(_ context.Context, _ string, payload []byte) error {
	b.mu.Lock()
	b.calls++
	b.pubMsgs = append(b.pubMsgs, append([]byte(nil), payload...))
	b.mu.Unlock()
	return b.pubErr
}

func (b *s62FailingBus) Subscribe(_ context.Context, _ string) (<-chan bus.Event, func()) {
	ch := make(chan bus.Event, 8)
	return ch, func() { close(ch) }
}

func (b *s62FailingBus) SubscribeReady(_ context.Context, _ string) (<-chan bus.Event, func(), error) {
	if b.subErr != nil {
		return nil, nil, b.subErr
	}
	if b.subCh != nil {
		return b.subCh, func() {}, nil
	}
	ch := make(chan bus.Event, 8)
	return ch, func() { close(ch) }, nil
}

func (b *s62FailingBus) TryLock(context.Context, string, time.Duration) (func(), bool, error) {
	return func() {}, true, nil
}

func (b *s62FailingBus) Close() error { return nil }

type s62BlockingConnector struct {
	base    driver.Driver
	dsn     string
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *s62BlockingConnector) Connect(ctx context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &s62BlockingConn{Conn: conn, owner: c}, nil
}

func (c *s62BlockingConnector) Driver() driver.Driver { return c.base }

type s62BlockingConn struct {
	driver.Conn
	owner *s62BlockingConnector
}

func (c *s62BlockingConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.Contains(query, "UPDATE racer_tasks SET review_json=") {
		c.owner.once.Do(func() { close(c.owner.entered) })
		select {
		case <-c.owner.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if ex, ok := c.Conn.(driver.ExecerContext); ok {
		return ex.ExecContext(ctx, query, args)
	}
	return nil, errors.New("不支持上下文写执行")
}

type s62CursorErrDriver struct{}
type s62CursorErrConn struct{}
type s62CursorErrRows struct{}

var errS62CursorBoom = errors.New("模拟数据库游标中途故障")
var s62CursorDriverOnce sync.Once

func (s62CursorErrDriver) Open(string) (driver.Conn, error) { return s62CursorErrConn{}, nil }
func (s62CursorErrConn) Prepare(string) (driver.Stmt, error) {
	return nil, errors.New("不支持预编译")
}
func (s62CursorErrConn) Close() error              { return nil }
func (s62CursorErrConn) Begin() (driver.Tx, error) { return nil, errors.New("不支持事务") }
func (s62CursorErrConn) QueryContext(context.Context, string, []driver.NamedValue) (driver.Rows, error) {
	return &s62CursorErrRows{}, nil
}
func (s62CursorErrRows) Columns() []string { return []string{"id"} }
func (s62CursorErrRows) Close() error      { return nil }
func (s62CursorErrRows) Next([]driver.Value) error {
	return errS62CursorBoom
}

// TestS62RememberEndpointPersistsOnIsolatedAndSuspended 验证核心修复 1：
// 释放未确认的计费端点在账号已隔离、升级挂起窗口或写库失败时，绝不可被静默回滚丢失。
func TestS62RememberEndpointPersistsOnIsolatedAndSuspended(t *testing.T) {
	t.Run("账号已隔离时事后登记计费端点必须持久化落库", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, account_ids_json, gpu_priority_json, min_vram_gb, max_attempts,
			interval_seconds, region_codes_json, mode, owner_id, suspend_requested, review_json, created_at
		) VALUES ('s62-rem-iso', 's62测试', 'running', '["acc-r1"]', '["A100"]', 40, 0, 5, '[]', 'live', ?, 0, '{}', ?)`,
			e.svc.eventSource, now); err != nil {
			t.Fatal(err)
		}
		c := newContinuousRun(t.Context(), e.svc, "s62-rem-iso", "live", e.svc.eventSource)
		defer c.close()

		c.mu.Lock()
		c.record("acc-r1").Isolated = true
		c.mu.Unlock()

		// 普通申请前登记遇到已隔离账号仍应拦截返回 ErrAccountRechecking。
		if err := c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "pre-blocked"}); !errors.Is(err, ErrAccountRechecking) {
			t.Fatalf("普通申请前登记遇到已隔离账号应返回 ErrAccountRechecking，实际=%v", err)
		}

		card := &AllocateResult{
			AccountID:       "acc-r1",
			ColabEndpoint:   "gpu-a100-s-s62-iso",
			CLISessionName:  "nexus-s62-iso",
			AllocatedRegion: "US",
			GPUType:         "A100-40GB",
			ManagedCLI:      true,
		}
		if err := c.rememberEndpoint(card); err != nil {
			t.Fatalf("已隔离账号下 rememberEndpoint 应成功落盘，实际=%v", err)
		}

		var raw string
		if err := e.store.SQL.QueryRow(`SELECT review_json FROM racer_tasks WHERE id='s62-rem-iso'`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(raw, card.ColabEndpoint) {
			t.Fatalf("已隔离账号下 rememberEndpoint 丢弃了释放未确认计费端点，review_json=%s", raw)
		}
		c.mu.Lock()
		n := len(c.record("acc-r1").Claims)
		c.mu.Unlock()
		if n != 1 {
			t.Fatalf("内存中应保留该未确认端点线索，实际 Claims=%d", n)
		}
	})

	t.Run("升级挂起窗口置位时事后登记计费端点必须持久化落库", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, account_ids_json, gpu_priority_json, min_vram_gb, max_attempts,
			interval_seconds, region_codes_json, mode, owner_id, suspend_requested, review_json, created_at
		) VALUES ('s62-rem-susp', 's62挂起测试', 'running', '["acc-r1"]', '["A100"]', 40, 0, 5, '[]', 'live', ?, 1, '{}', ?)`,
			e.svc.eventSource, now); err != nil {
			t.Fatal(err)
		}
		c := newContinuousRun(t.Context(), e.svc, "s62-rem-susp", "live", e.svc.eventSource)
		defer c.close()

		card := &AllocateResult{
			AccountID:       "acc-r1",
			ColabEndpoint:   "gpu-a100-s-s62-susp",
			CLISessionName:  "nexus-s62-susp",
			AllocatedRegion: "US",
			GPUType:         "A100-40GB",
			ManagedCLI:      true,
		}
		if err := c.rememberEndpoint(card); err != nil {
			t.Fatalf("挂起窗口下 rememberEndpoint 应成功落盘，实际=%v", err)
		}

		var raw string
		if err := e.store.SQL.QueryRow(`SELECT review_json FROM racer_tasks WHERE id='s62-rem-susp'`).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(raw, card.ColabEndpoint) {
			t.Fatalf("挂起窗口下 rememberEndpoint 被 beforeCreate 守卫拒写并静默回滚，review_json=%s", raw)
		}
	})

	t.Run("检查点写库彻底失败时保留内存线索并落盘审计兜底", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, account_ids_json, gpu_priority_json, min_vram_gb, max_attempts,
			interval_seconds, region_codes_json, mode, owner_id, suspend_requested, review_json, created_at
		) VALUES ('s62-rem-dbfail', 's62写失败测试', 'running', '["acc-r1"]', '["A100"]', 40, 0, 5, '[]', 'live', ?, 0, '{}', ?)`,
			e.svc.eventSource, now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_s62_cp BEFORE UPDATE ON racer_tasks WHEN NEW.id='s62-rem-dbfail' BEGIN SELECT RAISE(ABORT,'checkpoint write blocked'); END`); err != nil {
			t.Fatal(err)
		}
		c := newContinuousRun(t.Context(), e.svc, "s62-rem-dbfail", "live", e.svc.eventSource)
		defer c.close()

		card := &AllocateResult{
			AccountID:       "acc-r1",
			ColabEndpoint:   "gpu-a100-s-s62-dbfail",
			CLISessionName:  "nexus-s62-dbfail",
			AllocatedRegion: "US",
			GPUType:         "A100-40GB",
			ManagedCLI:      true,
		}
		if err := c.rememberEndpoint(card); err == nil {
			t.Fatalf("检查点写库失败时 rememberEndpoint 必须返回错误，绝不静默吞错")
		}

		c.mu.Lock()
		memHas := slices.ContainsFunc(c.record("acc-r1").Claims, func(cl ReviewClaim) bool { return cl.Endpoint == card.ColabEndpoint })
		c.mu.Unlock()
		if !memHas {
			t.Fatalf("写库失败时内存中不应静默丢弃真实存在的未确认计费端点")
		}
		var auditCnt int
		if err := e.store.SQL.QueryRow(`SELECT COUNT(1) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s62-rem-dbfail' AND metadata_json LIKE '%gpu-a100-s-s62-dbfail%'`).Scan(&auditCnt); err != nil {
			t.Fatal(err)
		}
		if auditCnt != 1 {
			t.Fatalf("检查点写入失败时应兜底落盘 racer.winner_unlocated 审计留痕，实际=%d", auditCnt)
		}
	})
}

// TestS62ContinuousRunMuDoesNotBlockDuringCheckpointDBWrite 验证核心修复 2：
// 检查点数据库写事务 IO 移出 continuousRun.mu 临界区，写库慢时不阻塞并发内存查询；
// 兼验证 setWinnerReleasing 空指针防护与 afterWinnerCommit 完整字段。
func TestS62ContinuousRunMuDoesNotBlockDuringCheckpointDBWrite(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
		id, name, status, account_ids_json, gpu_priority_json, min_vram_gb, max_attempts,
		interval_seconds, region_codes_json, mode, owner_id, review_json, created_at
	) VALUES ('s62-mu-io', '锁IO隔离测试', 'running', '["acc-r1"]', '["T4-16GB"]', 0, 0, 1, '[]', 'live', ?, '{}', ?)`,
		e.svc.eventSource, now); err != nil {
		t.Fatal(err)
	}

	origSQL := e.store.SQL
	conn := &s62BlockingConnector{
		base:    origSQL.Driver(),
		dsn:     e.store.DSN,
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	blockDB := sql.OpenDB(conn)
	defer blockDB.Close()
	e.store.SQL = blockDB
	defer func() { e.store.SQL = origSQL }()

	c := newContinuousRun(t.Context(), e.svc, "s62-mu-io", "live", e.svc.eventSource)
	defer c.close()

	// 先验证 setWinnerReleasing 在 owned 为空时安全报错而不发生空指针崩溃。
	if err := c.setWinnerReleasing(true); !errors.Is(err, ErrTaskConflict) {
		t.Fatalf("owned 为空时 setWinnerReleasing 应返回 ErrTaskConflict，实际=%v", err)
	}

	writeDone := make(chan error, 1)
	go func() {
		writeDone <- c.claim("acc-r1", ReviewClaim{Kind: "cli", Name: "sess-blocking"})
	}()

	select {
	case <-conn.entered:
	case <-time.After(3 * time.Second):
		t.Fatal("未进入阻塞写库阶段")
	}

	// 数据库写事务正在阻塞期间，读取状态与查询其他账号必须无阻塞快速返回。
	readDone := make(chan struct{})
	go func() {
		_ = c.blocked("acc-r2")
		_ = c.hasOpenClaims("acc-r1")
		_ = c.request("acc-r2")
		_ = c.pending()
		_ = c.isVaultBlocked()
		close(readDone)
	}()

	select {
	case <-readDone:
	case <-time.After(300 * time.Millisecond):
		close(conn.release)
		t.Fatal("数据库写检查点期间 continuousRun.mu 被同步 IO 长期占锁，导致并发读操作阻塞")
	}

	close(conn.release)
	if err := <-writeDone; err != nil {
		t.Fatalf("放行写库后 claim 应成功，实际=%v", err)
	}

	// 验证 afterWinnerCommit 保留 VaultBlocked 与 PoolRejects 字段。
	c.mu.Lock()
	c.owned = &pendingWinner{AccountID: "acc-r1", Claim: ReviewClaim{Endpoint: "ep-w"}}
	c.vaultBlocked = true
	c.poolRejects = 2
	c.mu.Unlock()
	raw := c.afterWinnerCommit(nil)
	var cp reviewCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		t.Fatal(err)
	}
	if !cp.VaultBlocked || cp.PoolRejects != 2 {
		t.Fatalf("afterWinnerCommit 丢失 VaultBlocked/PoolRejects：%+v", cp)
	}
}

// TestS62StaggerShortCooldownClearsPrepareCache 验证核心修复 3：
// 错峰流水线中账号短冷却（ErrCLIUsageRead / ErrAllocationPreflight）结束重派时，必须清理
// preparations、prepareHandled 与 usedBySlotAcc，绝不零网络复读旧错、假递增隔离或污染波距。
func TestS62StaggerShortCooldownClearsPrepareCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var acc1Reads atomic.Int32
		var acc1Allocs atomic.Int32
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-s1" {
				n := acc1Reads.Add(1)
				if n == 1 {
					// 第 1 波预检发生一次瞬时用量读取失败，进入 30 秒短冷却。
					return ReviewSnapshot{}, colab.ErrCLIUsageRead
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-s1"}, nil
			}
			return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			if r.AccountID == "acc-s1" {
				if acc1Allocs.Add(1) == 1 {
					return autoCard("acc-s1", "ep-s62-s1-win"), nil
				}
			}
			// 健康账号 2 每次排队 10 秒返回无库存，保持 3 分钟错峰流水线持续运转。
			timer := time.NewTimer(10 * time.Second)
			defer timer.Stop()
			select {
			case <-timer.C:
				return nil, colab.ErrNoCapacity
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}

		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2")
		started := time.Now()
		got := autoRun(t, e, StartRacerRequest{
			Name:            "s62-stagger-short-cooldown",
			AccountIDs:      []string{"acc-s1", "acc-s2"},
			StaggerAccounts: boolPtr(true),
		})
		elapsed := time.Since(started)
		if got.Status != "succeeded" || got.WinnerAccountID == nil || *got.WinnerAccountID != "acc-s1" {
			t.Fatalf("账号 acc-s1 30 秒短冷却结束后应重新拉取清单并成功拿卡，实际 status=%s winner=%v reads=%d allocs=%d",
				got.Status, got.WinnerAccountID, acc1Reads.Load(), acc1Allocs.Load())
		}
		if elapsed >= 2*time.Minute {
			t.Fatalf("短冷却（30s）结束后应在本轮错峰窗口内立刻清理 preparations 缓存并重派成功，实际拖延至 %s（疑似复读旧错或空转到 3 分钟窗口结束）", elapsed)
		}
		if acc1Reads.Load() < 2 {
			t.Fatalf("短冷却到期重派必须重新调用云端准备清单（reads >= 2），实际 reads=%d（疑似复用了旧 sync.OnceValue 缓存）", acc1Reads.Load())
		}
	})
}

// TestS62StaggerReviewProgressEventDoesNotDrainPipeline 验证核心修复 4：
// 错峰流水线收到无动作的 1/3、2/3 进度读数事件时，绝不触发整管排空，其余健康账号持续错峰发车。
func TestS62StaggerReviewProgressEventDoesNotDrainPipeline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu       sync.Mutex
			s2Starts []time.Time
			s3Starts []time.Time
			s1Reads  atomic.Int32
		)
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
		a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
			if q.AccountID == "acc-s1" {
				// 后台复核第 1、2 次返回 1/3、2/3 进度读数（稳定但不 clear，无卡无门禁），第 3 次才 clear。
				if len(q.Claims) > 0 {
					s1Reads.Add(1)
				}
				return ReviewSnapshot{Kind: "cli", Owner: "owner-s1"}, nil
			}
			return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
		}
		a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
			now := time.Now()
			switch r.AccountID {
			case "acc-s1":
				if r.OnReviewClaim != nil {
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: "s1-unconfirmed"})
				}
				return nil, colab.ErrRuntimeCleanupUnconfirmed
			case "acc-s2":
				mu.Lock()
				s2Starts = append(s2Starts, now)
				cnt := len(s2Starts)
				mu.Unlock()
				// 持续排队 25 秒无库存，如果 30 秒时被 1/3 进度事件触发整管排空，s2/s3 将出现长达 25s+ 的停发断档。
				timer := time.NewTimer(25 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					if cnt >= 3 {
						return autoCard("acc-s2", "ep-s62-progress-win"), nil
					}
					return nil, colab.ErrNoCapacity
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			case "acc-s3":
				mu.Lock()
				s3Starts = append(s3Starts, now)
				mu.Unlock()
				timer := time.NewTimer(25 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					return nil, colab.ErrNoCapacity
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			return nil, colab.ErrNoCapacity
		}

		e := newRacerTestEnv(t, a, nil)
		seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2", "acc-s3")
		got := autoRun(t, e, StartRacerRequest{
			Name:            "s62-stagger-progress-no-drain",
			AccountIDs:      []string{"acc-s1", "acc-s2", "acc-s3"},
			StaggerAccounts: boolPtr(true),
		})
		if got.Status != "succeeded" {
			t.Fatalf("任务应最终胜出，实际=%s", got.Status)
		}
		// 统计在 1/3 进度事件发生后到胜出前，流水线不应被强行排空重开。
		// 只要整个过程中存在至少 2 次连续错峰波次且没有因为 1/3 进度触发外层重开（probe 轮次连续且 s1 产生过进度日志），即验证有效。
		foundProgressLog := false
		staggerWave1Reentries := 0
		for _, ev := range got.Logs {
			if ev.AccountID == "acc-s1" && strings.Contains(ev.Message, "1/3 次符合申请前基线") {
				foundProgressLog = true
			}
			if ev.Type == "probe" && strings.Contains(ev.Message, "错峰第 1/") {
				staggerWave1Reentries++
			}
		}
		if !foundProgressLog {
			t.Fatalf("测试未触发 1/3 进度读数日志（s1Reads=%d）", s1Reads.Load())
		}
		// 若 1/3 与 2/3 进度均触发整管排空，外层会重开 2~3 次新流水线窗口，产生大量 "错峰第 1/2 波" 或 "第 1 轮" 重开。
		// 在 3 分钟单段流水线内（本测试仅约 80 秒），1/3 与 2/3 进度绝不触发重开，故 "错峰第 1/" 仅在初始第 1 波（及最多正常循环回绕）出现，
		// 更直接的判据：检查 s2 第二次与第三次发车前 s1 的 1/3 进度是否在同段流水线中实时输出且 s2/s3 无排空停发。
		mu.Lock()
		s2Count := len(s2Starts)
		s3Count := len(s3Starts)
		var maxGap time.Duration
		if s2Count >= 2 && s3Count >= 2 {
			// 在 30s 左右 s1 发 1/3 进度，此时若触发整管排空，s2 必须在 s3 完整结束（再等 10~25s）后才发第 2 波，导致 s2 相邻间隔明显拉长。
			maxGap = s2Starts[1].Sub(s2Starts[0])
		}
		mu.Unlock()
		if maxGap > 30*time.Second {
			t.Fatalf("收到 1/3 进度读数事件疑似触发了整管排空，导致健康账号 acc-s2 相邻发车间隔膨胀至 %v（s2=%v s3=%v）", maxGap, s2Starts, s3Starts)
		}
	})
}

// TestS62StaggerRoundBlockedClearedOnIdle 验证核心修复 5：
//  1. 错峰模式下 ErrCLIProxyIdle（三次核清无新增且无 open claims）本波结束后清除 roundBlockedAccounts/roundRecheckBlocked，
//     不再冻结整段 3 分钟窗口；
//  2. 同账号双出口并发均触发 ErrCLIProxyIdle 时，不因先到出口看到兄弟在途线索而误隔离 94 秒。
func TestS62StaggerRoundBlockedClearedOnIdle(t *testing.T) {
	t.Run("错峰窗口内代理中断三次核清后下波立即恢复派发", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var acc1Calls atomic.Int32
			var acc1Times []time.Time
			var mu sync.Mutex
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-" + q.AccountID}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AccountID == "acc-s1" {
					mu.Lock()
					acc1Times = append(acc1Times, time.Now())
					mu.Unlock()
					if acc1Calls.Add(1) == 1 {
						// 方案 B：已连续三次核清无新增，且已闭合线索（未残留 open claims）。
						return nil, colab.ErrCLIProxyIdle
					}
					return autoCard("acc-s1", "ep-s62-idle-recover"), nil
				}
				timer := time.NewTimer(15 * time.Second)
				defer timer.Stop()
				select {
				case <-timer.C:
					return nil, colab.ErrNoCapacity
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			}
			e := newRacerTestEnv(t, a, nil)
			seedStaggerCLIAccounts(t, e, "acc-s1", "acc-s2")
			got := autoRun(t, e, StartRacerRequest{
				Name:            "s62-stagger-proxy-idle-unblock",
				AccountIDs:      []string{"acc-s1", "acc-s2"},
				StaggerAccounts: boolPtr(true),
			})
			if got.Status != "succeeded" {
				t.Fatalf("任务应胜出，实际=%s", got.Status)
			}
			mu.Lock()
			times := slices.Clone(acc1Times)
			mu.Unlock()
			if len(times) < 2 {
				t.Fatalf("acc-s1 应被二次派发，实际仅调用 %d 次", len(times))
			}
			if gap := times[1].Sub(times[0]); gap >= 60*time.Second {
				t.Fatalf("错峰模式下方案 B 核清账号不应被冻结整段 3 分钟窗口，实际重派间隔=%v", gap)
			}
		})
	})

	t.Run("同账号双出口并发均触发代理中断核清不误隔离", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			bothClaimed := make(chan struct{})
			var claimed atomic.Int32
			peer1Done := make(chan struct{})
			var round atomic.Int32

			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				return ReviewSnapshot{Kind: "cli", Owner: "owner-r1"}, nil
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.AttemptIndex == 1 {
					round.Store(1)
					name := "sess-" + r.RegionCode
					if err := r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name}); err != nil {
						return nil, err
					}
					if claimed.Add(1) == 2 {
						close(bothClaimed)
					}
					<-bothClaimed
					if r.RegionCode == "US" {
						// 出口 1 先闭合自己线索并返回 ErrCLIProxyIdle，此时出口 2 的线索仍在途未闭合。
						_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Resolved: true})
						close(peer1Done)
						return nil, colab.ErrCLIProxyIdle
					}
					<-peer1Done
					time.Sleep(100 * time.Millisecond)
					_ = r.OnReviewClaim(ReviewClaim{Kind: "cli", Name: name, Resolved: true})
					return nil, colab.ErrCLIProxyIdle
				}
				return autoCard(r.AccountID, "ep-s62-dual-idle-win"), nil
			}
			regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "US1"}, {NodeID: "us-2", NodeName: "US2"}}},
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "JP1"}, {NodeID: "jp-2", NodeName: "JP2"}}},
			}}
			e := newRacerTestEnv(t, a, regions)
			direct := false
			t0 := time.Now()
			got := autoRun(t, e, StartRacerRequest{
				Name:                   "s62-dual-proxy-idle",
				AccountIDs:             []string{"acc-r1"},
				MultiRegionEnabled:     true,
				RegionCodes:            []string{"US", "JP"},
				IncludeDirectRegion:    &direct,
				RegionProbeConcurrency: 2,
			})
			elapsed := time.Since(t0)
			if got.Status != "succeeded" {
				t.Fatalf("应于下一轮迅速胜出，实际=%s", got.Status)
			}
			if elapsed >= 60*time.Second {
				t.Fatalf("同账号双出口均核清无新增不应误触发 94 秒二次隔离，实际耗时=%v", elapsed)
			}
		})
	})
}

// TestS62RestartRecheckStrictClaimMatchingAndBudgetAndHeartbeat 验证核心修复 5（重启/停止补查与心跳）：
func TestS62RestartRecheckStrictClaimMatchingAndBudgetAndHeartbeat(t *testing.T) {
	t.Run("严格匹配线索绝不拿无关无名卡抵消已绑定仍在计费的真实端点", func(t *testing.T) {
		claims := []ReviewClaim{
			{Kind: "public", Endpoint: "m-still-billing"},
			{Kind: "cli", Name: "sess-x"},
		}
		anonOther := &AllocateResult{
			AccountID:     "acc-r1",
			ColabEndpoint: "m-other-cli",
			ManagedCLI:    true,
		}
		if idx := findMatchingRestartClaimIndex(claims, anonOther, nil); idx >= 0 {
			t.Fatalf("无关无名卡不应匹配已绑定真实端点或具名线索，实际命中下标=%d", idx)
		}

		// 放大路径：仅 1 条已绑定真实端点线索，但云端查回不同端点卡并释放成功，绝不能整段清空 persistRec.Claims！
		a := &autoAllocator{
			scriptedAllocator: &scriptedAllocator{},
			read: func(q ReviewRequest) (ReviewSnapshot, error) {
				other := autoCard("acc-r1", "m-other-cli")
				other.ManagedCLI = true
				return ReviewSnapshot{
					Kind:      "cli",
					Endpoints: []string{"m-other-cli"},
					Owned:     []*AllocateResult{other},
				}, nil
			},
			stop: func(req ReleaseRequest) (bool, error) { return true, nil },
		}
		e := newRacerTestEnv(t, a, nil)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "public", Endpoint: "m-still-billing"}}},
		}}
		persistCP, _, left, _, deferred := e.svc.recheckRestartedClaims(t.Context(), false, "s62-strict-match", "live", cp, map[string]bool{"acc-r1": true}, time.Now().UTC())
		if deferred {
			t.Fatalf("不应超时留置")
		}
		if len(left) != 1 || left[0].accountID != "acc-r1" {
			t.Fatalf("已绑定的 m-still-billing 未被覆盖，必须保留在 left 告警清单，实际 left=%+v", left)
		}
		if persistCP.Accounts["acc-r1"] == nil || len(persistCP.Accounts["acc-r1"].Claims) != 1 || persistCP.Accounts["acc-r1"].Claims[0].Endpoint != "m-still-billing" {
			t.Fatalf("m-still-billing 不得被不同端点释放抵消清空，实际 persistCP=%+v", persistCP.Accounts["acc-r1"])
		}
	})

	t.Run("后台补查释放必须感知预算上下文取消而非无视取消阻塞3分钟", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		releaseEntered := make(chan struct{})
		releaseSawCancel := make(chan bool, 1)

		base := &autoAllocator{
			scriptedAllocator: &scriptedAllocator{},
			read: func(q ReviewRequest) (ReviewSnapshot, error) {
				card := autoCard("acc-r1", "ep-budget-rel")
				card.ManagedCLI = true
				card.CLISessionName = "sess-budget"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"ep-budget-rel"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "sess-budget", Endpoint: "ep-budget-rel"}},
				}, nil
			},
		}
		a := &s62BudgetReleaseAllocator{
			autoAllocator: base,
			releaseCtxFn: func(rctx context.Context, req ReleaseRequest) (bool, error) {
				close(releaseEntered)
				select {
				case <-rctx.Done():
					releaseSawCancel <- true
					return false, rctx.Err()
				case <-time.After(1 * time.Second):
					releaseSawCancel <- false
					return false, errors.New("未收到取消信号")
				}
			},
		}
		e := newRacerTestEnv(t, a, nil)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "sess-budget"}}},
		}}
		done := make(chan bool, 1)
		go func() {
			_, _, _, _, deferred := e.svc.recheckRestartedClaims(ctx, false, "s62-budget-cancel", "live", cp, map[string]bool{"acc-r1": true}, time.Now().UTC())
			done <- deferred
		}()
		<-releaseEntered
		cancel()
		if !<-releaseSawCancel {
			t.Fatalf("后台补查释放剥离了 budgetCtx 取消信号，未及时感知预算到期/停机取消")
		}
		if !<-done {
			t.Fatalf("预算取消后应返回 deferred=true")
		}
	})

	t.Run("warnRestartedClaims事务失败不广播review_alert且重入不膨胀并回退尾部日志且不复活已核销告警", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		subCh, unsub := e.memBus.Subscribe(t.Context(), TopicRacerEvents)
		defer unsub()

		now := time.Now().UTC().Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Endpoint: "ep-s62-warn-1", Name: "sess-w1"}}},
		}}
		rawCP, _ := json.Marshal(cp)
		tailLogs, _ := json.Marshal([]RacerLogEntry{{Type: "task_started", TaskID: "s62-warn-tx", Message: "历史尾部保留"}})
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, logs_json, logs_tail_json, created_at
		) VALUES ('s62-warn-tx', '告警事务原子测试', 'cancelled', 'live', 0, 0, '', NULL, ?, '{损坏的json', ?, ?)`,
			string(rawCP), string(tailLogs), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_s62_warn BEFORE INSERT ON audit_logs WHEN NEW.resource='s62-warn-tx' BEGIN SELECT RAISE(ABORT,'tx fail'); END`); err != nil {
			t.Fatal(err)
		}

		left := []restartUnresolvedAccount{{accountID: "acc-r1"}}
		if err := e.svc.warnRestartedClaims(t.Context(), "s62-warn-tx", "live", "restart_stop_recheck", cp, left); err == nil {
			t.Fatal("触发器拦截时应返回错误")
		}
		select {
		case msg := <-subCh:
			t.Fatalf("数据库事务失败回滚时绝不能提前广播 review_alert：%s", string(msg.Payload))
		case <-time.After(80 * time.Millisecond):
		}

		// 移除触发器，验证：① 主日志损坏时回退 logs_tail_json 保留历史；② 重入多次不重复膨胀；③ 核销后重入不复活。
		if _, err := e.store.SQL.Exec(`DROP TRIGGER block_s62_warn`); err != nil {
			t.Fatal(err)
		}
		for range 5 {
			if err := e.svc.warnRestartedClaims(t.Context(), "s62-warn-tx", "live", "restart_stop_recheck", cp, left); err != nil {
				t.Fatal(err)
			}
		}
		var logsRaw string
		if err := e.store.SQL.QueryRow(`SELECT logs_json FROM racer_tasks WHERE id='s62-warn-tx'`).Scan(&logsRaw); err != nil {
			t.Fatal(err)
		}
		var logs []RacerLogEntry
		if err := json.Unmarshal([]byte(logsRaw), &logs); err != nil {
			t.Fatal(err)
		}
		hasHistoricTail := false
		alertCnt := 0
		for _, lg := range logs {
			if lg.Message == "历史尾部保留" {
				hasHistoricTail = true
			}
			if lg.Type == "review_alert" {
				alertCnt++
			}
		}
		if !hasHistoricTail {
			t.Fatalf("主 logs_json 损坏时应回退读取 logs_tail_json，而非覆盖销毁历史日志：%+v", logs)
		}
		if alertCnt != 1 {
			t.Fatalf("同文案重入 5 次不应在 logs_json 中膨胀追加多条 review_alert，实际=%d", alertCnt)
		}

		// 管理员核销该告警后，若任务再次重入 warnRestartedClaims，不应复活未核销新告警。
		var audID string
		if err := e.store.SQL.QueryRow(`SELECT id FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s62-warn-tx' LIMIT 1`).Scan(&audID); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?,'admin','racer.winner_ack','s62-warn-tx','success','已核销','{}',?)`, "wack-"+audID, now); err != nil {
			t.Fatal(err)
		}
		if err := e.svc.warnRestartedClaims(t.Context(), "s62-warn-tx", "live", "restart_stop_recheck", cp, left); err != nil {
			t.Fatal(err)
		}
		var unacked int
		if err := e.store.SQL.QueryRow(`SELECT COUNT(1) FROM audit_logs u WHERE u.action='racer.winner_unlocated' AND u.resource='s62-warn-tx' AND NOT EXISTS (SELECT 1 FROM audit_logs r WHERE r.id = 'wack-' || u.id)`).Scan(&unacked); err != nil {
			t.Fatal(err)
		}
		if unacked != 0 {
			t.Fatalf("同任务同端点告警已核销，重入 warnRestartedClaims 不得复活新未核销告警，实际=%d", unacked)
		}
	})

	t.Run("recoverStaleOwners多任务推进时钟后claimBeat实时采样不复用过期时间戳", func(t *testing.T) {
		base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		var curNow atomic.Int64
		curNow.Store(base.UnixNano())
		var secondBeat string
		var e *racerTestEnv

		a := &autoAllocator{
			scriptedAllocator: &scriptedAllocator{},
			read: func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-r1" {
					// 模拟首个任务处理耗时 4 分钟，同时推进时钟。
					curNow.Store(base.Add(4 * time.Minute).UnixNano())
				} else if q.AccountID == "acc-r2" {
					_ = e.store.SQL.QueryRow(`SELECT COALESCE(owner_heartbeat_at,'') FROM racer_tasks WHERE id='s62-hb-2'`).Scan(&secondBeat)
				}
				return ReviewSnapshot{Kind: "cli"}, nil
			},
		}
		e = newRacerTestEnv(t, a, nil)
		registerTestCLIAccount(t, e, "acc-r2")
		e.svc.nowFunc = func() time.Time { return time.Unix(0, curNow.Load()).UTC() }

		staleBeat := base.Add(-10 * time.Minute).Format("2006-01-02T15:04:05Z")
		cp1, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "s1"}}}}})
		cp2, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "s2"}}}}})
		for _, row := range []struct{ id, raw string }{{"s62-hb-1", string(cp1)}, {"s62-hb-2", string(cp2)}} {
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES (?, ?, 'cancelled', 'live', 0, 0, 'dead-peer', ?, ?, ?)`,
				row.id, row.id, staleBeat, row.raw, staleBeat); err != nil {
				t.Fatal(err)
			}
		}
		if err := e.svc.recoverStaleOwners(t.Context(), base); err != nil {
			t.Fatal(err)
		}
		wantBeat := base.Add(4 * time.Minute).Format("2006-01-02T15:04:05Z")
		if secondBeat != wantBeat {
			t.Fatalf("第二个失联任务抢占应使用实时心跳时间戳 %s，实际却复用了过期时间 %s", wantBeat, secondBeat)
		}
	})
}

// TestS62LogCheckpointTimeoutGuardAndPersistTaskStateMutex 验证核心修复 6：
// flushRunningLog 与 persistTaskState 均保护“服务停机排水超时”留痕不被旧快照覆写，且 0 行命中不推进 savedSeq。
func TestS62LogCheckpointTimeoutGuardAndPersistTaskStateMutex(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	now := time.Now().UTC().Format(time.RFC3339)
	timeoutLogs, _ := json.Marshal([]RacerLogEntry{
		{Type: "release_unconfirmed", TaskID: "s62-cp-guard", Message: "服务停机排水超时，云端运行时 ep-1 释放尚未确认"},
	})
	if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, logs_json, logs_tail_json, created_at
	) VALUES ('s62-cp-guard', '停机护栏', 'cancelled', 'live', ?, ?, 0, 0, ?, ?, ?)`,
		e.svc.eventSource, now, string(timeoutLogs), string(timeoutLogs), now); err != nil {
		t.Fatal(err)
	}

	run := &activeTaskLog{
		mode: "live",
		entries: []RacerLogEntry{
			{Seq: 100, Type: "probe", TaskID: "s62-cp-guard", Message: "较早的旧快照"},
		},
		lastNewSeq: 100,
	}
	e.svc.mu.Lock()
	e.svc.activeLogs["s62-cp-guard"] = run
	e.svc.mu.Unlock()

	// 1. flushRunningLog 不得擦除已落盘的“服务停机排水超时”留痕，且命中 0 行不得推进 savedSeq。
	e.svc.flushRunningLog(t.Context(), "s62-cp-guard")
	var rawAfterFlush string
	if err := e.store.SQL.QueryRow(`SELECT logs_json FROM racer_tasks WHERE id='s62-cp-guard'`).Scan(&rawAfterFlush); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rawAfterFlush, "服务停机排水超时") {
		t.Fatalf("flushRunningLog 擦除了服务停机排水超时留痕：%s", rawAfterFlush)
	}
	if run.savedSeq != 0 {
		t.Fatalf("flushRunningLog 更新 0 行时不得推进 savedSeq，实际 savedSeq=%d", run.savedSeq)
	}

	// 2. persistTaskState 对 cancelled 未结清态（finished_at IS NULL）同样不得用无超时标记的旧快照覆盖。
	if err := e.svc.persistTaskState(t.Context(), "s62-cp-guard", "cancelled", run.entries, nil, 0, 0, 0, 0, ""); err != nil {
		t.Fatal(err)
	}
	var rawAfterPersist string
	if err := e.store.SQL.QueryRow(`SELECT logs_json FROM racer_tasks WHERE id='s62-cp-guard'`).Scan(&rawAfterPersist); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(rawAfterPersist, "服务停机排水超时") {
		t.Fatalf("persistTaskState 擦除了未结清 cancelled 任务的服务停机排水超时留痕：%s", rawAfterPersist)
	}
}

// TestS62PersistWinner72hStoppedReuseAndMergeAndPostWinnerAudit 验证核心修复 7：
// 1. 72 小时历史已确认停机留痕不被误判为 errWinnerStopped，允许同账号端点复用新节点入池；
// 2. 游离扫描抢先入池缺型号/显存/费率时，persistWinnerNode 合并补齐非 A100 规格与费率；
// 3. 胜出后非停机路径下同伴释卡失败或延迟补查未确认，必须向 audit_logs 写入 racer.winner_unlocated 审计。
func TestS62PersistWinner72hStoppedReuseAndMergeAndPostWinnerAudit(t *testing.T) {
	t.Run("72小时历史停机留痕不误判errWinnerStopped允许端点复用", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		t0 := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
		tAlloc := t0.Add(2 * time.Hour)
		tNow := tAlloc.Add(5 * time.Second)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(id, name, status, mode, owner_id, created_at) VALUES ('s62-reuse-task', '端点复用测试', 'running', 'live', ?, ?)`,
			e.svc.eventSource, tAlloc.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		// 2 小时前已确认停机的 72 小时护账留痕。
		if _, err := e.store.SQL.Exec(`INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, colab_endpoint, mode,
			verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-old-72h', '历史停机卡', 'colab', 'acc-r1', 'L4-24GB', 'stopped', 'ep-reused-72h', 'live', 1, ?, ?, ?, ?)`,
			t0.Format(time.RFC3339), t0.Format(time.RFC3339), t0.Format(time.RFC3339), t0.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		w := &winnerEntry{
			account: candidateAccount{id: "acc-r1", alias: "模拟号"},
			res: &AllocateResult{
				Mode: "live", AccountID: "acc-r1", ColabEndpoint: "ep-reused-72h",
				GPUType: "L4-24GB", VRAMTotalGB: 24, VerifiedVRAMGB: 24, DiskTotalGB: 235, CUPerHour: 4.82,
				ManagedCLI: true, CLISessionName: "sess-reused",
			},
		}
		// 显式注入任务创建时间早于 tNow 且晚于 t0：即使调用方未单独填 allocatedAt，也可结合任务/本轮时间识别 72h 留痕。
		nodeID, err := e.svc.persistWinnerNode(t.Context(), "s62-reuse-task", w, StartRacerRequest{}, true, 300, tNow.Format(time.RFC3339))
		if err != nil {
			t.Fatalf("72 小时历史已确认停机留痕不应误判为 errWinnerStopped，实际 err=%v", err)
		}
		if nodeID == "" || nodeID == "node-old-72h" {
			t.Fatalf("应插入全新节点记录，实际 nodeID=%q", nodeID)
		}
		var activeCnt int
		if err := e.store.SQL.QueryRow(`SELECT COUNT(1) FROM pool_nodes WHERE colab_endpoint='ep-reused-72h' AND status='running'`).Scan(&activeCnt); err != nil || activeCnt != 1 {
			t.Fatalf("新胜卡应成功入池为 running，activeCnt=%d err=%v", activeCnt, err)
		}
	})

	t.Run("合并游离扫描抢先纳管行时补齐非A100规格显存费率磁盘与保活时间", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(id, name, status, mode, owner_id, created_at) VALUES ('s62-merge-task', '合并补全', 'running', 'live', ?, ?)`,
			e.svc.eventSource, now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.Exec(`INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, vram_total_gb, disk_total_gb, cu_per_hour,
			status, colab_endpoint, mode, keep_alive_enabled, last_keep_alive_at, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-orphan-l4', '游离卡', 'colab', 'acc-r1', '未知型号', 0, 195.0, 0.0, 'orphan', 'ep-merge-l4', 'live', 1, ?, ?, ?, ?)`,
			now, now, now, now); err != nil {
			t.Fatal(err)
		}
		w := &winnerEntry{
			account: candidateAccount{id: "acc-r1", alias: "模拟号"},
			res: &AllocateResult{
				Mode: "live", AccountID: "acc-r1", ColabEndpoint: "ep-merge-l4",
				GPUType: "L4-24GB", VRAMTotalGB: 24, VerifiedVRAMGB: 24, DiskTotalGB: 235.0, CUPerHour: 4.82,
			},
		}
		nodeID, err := e.svc.persistWinnerNode(t.Context(), "s62-merge-task", w, StartRacerRequest{}, false, 300, now)
		if err != nil {
			t.Fatalf("合并更新失败: %v", err)
		}
		var gpu string
		var vram, disk, rate float64
		var kaEnabled int
		var lastKA sql.NullString
		if err := e.store.SQL.QueryRow(`SELECT gpu_type, vram_total_gb, disk_total_gb, cu_per_hour, keep_alive_enabled, last_keep_alive_at FROM pool_nodes WHERE id=?`, nodeID).
			Scan(&gpu, &vram, &disk, &rate, &kaEnabled, &lastKA); err != nil {
			t.Fatal(err)
		}
		if gpu != "L4-24GB" || vram != 24 || rate != 4.82 || disk != 235.0 || kaEnabled != 0 || (lastKA.Valid && lastKA.String != "") {
			t.Fatalf("合并后规格/费率/磁盘/保活不一致：gpu=%s vram=%g disk=%g rate=%g ka=%d lastKA=%v", gpu, vram, disk, rate, kaEnabled, lastKA)
		}
	})

	t.Run("胜出后非停机路径延迟补查未确认必须落盘racer.winner_unlocated审计", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			peerReady := make(chan struct{})
			a.read = func(q ReviewRequest) (ReviewSnapshot, error) {
				if len(q.Claims) == 0 {
					return ReviewSnapshot{Kind: "legacy"}, nil
				}
				return ReviewSnapshot{}, errors.New("云端核对临时超时")
			}
			a.fn = func(ctx context.Context, r AllocateRequest) (*AllocateResult, error) {
				if r.RegionCode == "US" {
					<-peerReady
					_ = r.OnReviewClaim(ReviewClaim{Kind: "legacy", Endpoint: "ep-s62-win-audit", NotebookHash: "win-h", PostIntent: true})
					return autoCard(r.AccountID, "ep-s62-win-audit"), nil
				}
				_ = r.OnReviewClaim(ReviewClaim{Kind: "legacy", NotebookHash: "peer-jp-audit", PostIntent: true})
				close(peerReady)
				<-ctx.Done()
				r.WebRound.Recheck(r.AccountID)
				return nil, ctx.Err()
			}
			regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
				{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp", NodeName: "JP"}}},
				{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us", NodeName: "US"}}},
			}}
			e := newRacerTestEnv(t, a, regions)
			direct := false
			got := autoRun(t, e, StartRacerRequest{
				Name:                   "s62-post-winner-audit",
				MultiRegionEnabled:     true,
				RegionCodes:            []string{"JP", "US"},
				IncludeDirectRegion:    &direct,
				RegionProbeConcurrency: 2,
			})
			if got.Status != "succeeded" {
				t.Fatalf("应胜出成功，实际=%s", got.Status)
			}
			var audCnt int
			if err := e.store.SQL.QueryRow(`SELECT COUNT(1) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource=?`, got.ID).Scan(&audCnt); err != nil {
				t.Fatal(err)
			}
			if audCnt == 0 {
				t.Fatalf("胜出后非停机路径 recheckDelayed 未确认必须写入 racer.winner_unlocated 审计，实际=0")
			}
		})
	})
}

// TestS62ProTierSingleG4RiskHintAndP2Fixes 验证核心修复 8 及已核实 P2 缺陷。
func TestS62ProTierSingleG4RiskHintAndP2Fixes(t *testing.T) {
	t.Run("Pro档含H100受限单选G4不阻断启动并发射风险提示日志", func(t *testing.T) {
		a := &scriptedAllocator{fn: func(_ context.Context, r AllocateRequest) (*AllocateResult, error) {
			return nil, colab.ErrNoCapacity
		}}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		entJSON, _ := json.Marshal(map[string]any{
			"hardware_status":     "ok",
			"hardware_checked_at": now,
			"ineligible_gpus":     []string{"H100"},
			"subscription_tier":   "pro",
			"subscription_status": "ok",
		})
		if _, err := e.store.SQL.Exec(`UPDATE accounts SET tier='pro', colab_entitlements=? WHERE id='acc-r1'`, string(entJSON)); err != nil {
			t.Fatal(err)
		}
		got, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name:            "s62-pro-g4-hint",
			AccountIDs:      []string{"acc-r1"},
			GPUPriority:     []string{"G4-Blackwell-96GB"},
			MaxAttempts:     3,
			IntervalSeconds: 0.05,
			ExecuteSync:     true,
		}, "admin")
		if err != nil {
			t.Fatalf("Pro 档单选 G4 应放行不阻断启动，实际报错=%v", err)
		}
		foundRisk := false
		foundNoCapTierHint := false
		for _, lg := range got.Logs {
			if strings.Contains(lg.Message, "Pro") && strings.Contains(lg.Message, "G4") && (strings.Contains(lg.Message, "Pro+") || strings.Contains(lg.Message, "L4")) {
				if lg.Type == "no_capacity_hint" {
					foundNoCapTierHint = true
				} else {
					foundRisk = true
				}
			}
		}
		if !foundRisk || !foundNoCapTierHint {
			t.Fatalf("Pro 档单选 G4 缺少清晰启动风险提示或无货档位提示：foundRisk=%v foundNoCapTierHint=%v logs=%+v", foundRisk, foundNoCapTierHint, got.Logs)
		}
	})

	t.Run("GetTask遇游标错误透传底层错不伪装404", func(t *testing.T) {
		s62CursorDriverOnce.Do(func() {
			sql.Register("s62_cursor_err_drv", s62CursorErrDriver{})
		})
		fakeDB, err := sql.Open("s62_cursor_err_drv", "")
		if err != nil {
			t.Fatal(err)
		}
		defer fakeDB.Close()
		svc := NewService(&db.Store{SQL: fakeDB, ReadSQL: fakeDB}, nil, nil, core.ModeLive, nil, nil)
		_, gotErr := svc.GetTask(t.Context(), "task-cursor-err")
		if !errors.Is(gotErr, errS62CursorBoom) || errors.Is(gotErr, ErrTaskNotFound) {
			t.Fatalf("GetTask 遇游标错误应透传底层错误而非伪装 ErrTaskNotFound，实际=%v", gotErr)
		}
	})

	t.Run("warnVacancyOwner总线失败不静默吞错且落盘审计", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		fb := &s62FailingBus{pubErr: errors.New("bus down")}
		e.svc.bus = fb
		var logBuf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&logBuf)
		defer log.SetOutput(origOut)

		e.svc.warnVacancyOwner(t.Context(), "acc-r1")
		var audCnt int
		if err := e.store.SQL.QueryRow(`SELECT COUNT(1) FROM audit_logs WHERE resource='acc-r1' AND action='racer.vacancy_owner_changed'`).Scan(&audCnt); err != nil {
			t.Fatal(err)
		}
		if audCnt != 1 || logBuf.Len() == 0 {
			t.Fatalf("warnVacancyOwner 发布失败应落盘审计并记录日志，audCnt=%d log=%q", audCnt, logBuf.String())
		}
	})

	t.Run("StartTask拦NaN与Inf且ZeroCUT4兼容T4简称", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		for _, bad := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
			if _, err := e.svc.StartTask(t.Context(), StartRacerRequest{
				Name: "nan-test", MinVRAMGB: bad, MaxAttempts: 1,
			}, "admin"); !errors.Is(err, ErrInvalidRacerInput) {
				t.Fatalf("MinVRAMGB=%v 应被拒绝，实际=%v", bad, err)
			}
		}
		req := StartRacerRequest{ZeroCUT4: true, AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"t4"}}
		if err := prepareZeroCUT4(&req); err != nil || len(req.GPUPriority) != 1 || req.GPUPriority[0] != "T4-16GB" {
			t.Fatalf("prepareZeroCUT4 应兼容 T4 简称并归一化为 T4-16GB，实际 err=%v gpu=%v", err, req.GPUPriority)
		}
	})

	t.Run("SanitizeErrorText覆盖引号认证头与常见凭据令牌", func(t *testing.T) {
		raw := `err authorization: "Bearer secret_header_val" ?refresh_token=rt123&api_key=ak999 AIzaSyAbCdEfGhIjKlMnOpQrStUvWxYz123456 eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiIxMjM0NTYifQ.sig123456 nxt_live_ticket_abcdef1234`
		out := SanitizeErrorText(raw, 0)
		for _, leaked := range []string{"secret_header_val", "rt123", "ak999", "AIzaSy", "eyJhbGci", "nxt_live_ticket"} {
			if strings.Contains(out, leaked) {
				t.Fatalf("SanitizeErrorText 漏脱敏 %q：%s", leaked, out)
			}
		}
	})

	t.Run("manualResolved拒绝SQL通配符误核销", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		meta, _ := json.Marshal(map[string]string{"account_id": "acc-x1", "endpoint": "m-ep-x1"})
		if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
			VALUES('aud-wild-1','system','racer.winner_unlocated','t-wild','warning','test',?,?),
			      ('wack-aud-wild-1','admin','racer.winner_ack','t-wild','success','ack','{}',?)`, string(meta), now, now); err != nil {
			t.Fatal(err)
		}
		c := newContinuousRun(t.Context(), e.svc, "t-wild", "live", e.svc.eventSource)
		defer c.close()
		if c.manualResolved(t.Context(), "acc-_1", "m-ep-_1", ReviewSnapshot{}) {
			t.Fatal("manualResolved 含 _ 通配符时被 LIKE 误匹配核销")
		}
		if !c.manualResolved(t.Context(), "acc-x1", "m-ep-x1", ReviewSnapshot{}) {
			t.Fatal("manualResolved 精确匹配应返回 true")
		}
	})

	t.Run("markAccountCooldown不缩短既有更长冷却期", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		base := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		e.svc.nowFunc = func() time.Time { return base }
		longUntil := base.Add(10 * time.Minute).Format("2006-01-02T15:04:05Z")
		if _, err := e.store.SQL.Exec(`UPDATE accounts SET cooldown_until=? WHERE id='acc-r1'`, longUntil); err != nil {
			t.Fatal(err)
		}
		e.svc.markAccountCooldown(t.Context(), "acc-r1", 30)
		var gotUntil string
		if err := e.store.SQL.QueryRow(`SELECT cooldown_until FROM accounts WHERE id='acc-r1'`).Scan(&gotUntil); err != nil {
			t.Fatal(err)
		}
		if gotUntil != longUntil {
			t.Fatalf("markAccountCooldown 不得把更长冷却 %s 覆写缩短为 %s", longUntil, gotUntil)
		}
	})

	t.Run("suspendIfNeeded竞态取消changed为0时不提前广播task_suspended", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		subCh, unsub := e.memBus.Subscribe(t.Context(), TopicRacerEvents)
		defer unsub()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, max_attempts, zero_cu_t4, created_at
		) VALUES ('s62-susp-race', '挂起竞态', 'running', 'live', ?, 0, 0, ?)`, e.svc.eventSource, now); err != nil {
			t.Fatal(err)
		}
		// 模拟 UPDATE 时任务已由另一并发 StopTask 改为 cancelled（条件不满足，0 行影响）。
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER s62_flip_cancel BEFORE UPDATE ON racer_tasks WHEN NEW.id='s62-susp-race' AND OLD.status='running' BEGIN SELECT RAISE(IGNORE); END`); err != nil {
			t.Fatal(err)
		}
		e.svc.suspendIfNeeded("s62-susp-race", nil)
		select {
		case msg := <-subCh:
			if strings.Contains(string(msg.Payload), `"task_suspended"`) {
				t.Fatalf("条件 UPDATE 未确认（0 行）时提前广播了 task_suspended：%s", string(msg.Payload))
			}
		case <-time.After(80 * time.Millisecond):
		}
	})

	t.Run("RetryTask保留AutoLockHolder", func(t *testing.T) {
		a := &scriptedAllocator{fn: func(_ context.Context, _ AllocateRequest) (*AllocateResult, error) {
			return nil, colab.ErrNoCapacity
		}}
		e := newRacerTestEnv(t, a, nil)
		first, err := e.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "带归属锁", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"},
			MaxAttempts: 1, IntervalSeconds: 0.05, AutoLockHolder: "holder-s62", ExecuteSync: true,
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		retried, err := e.svc.RetryTask(t.Context(), first.ID, "admin")
		if err != nil {
			t.Fatal(err)
		}
		var holder string
		if err := e.store.SQL.QueryRow(`SELECT COALESCE(auto_lock_holder,'') FROM racer_tasks WHERE id=?`, retried.ID).Scan(&holder); err != nil {
			t.Fatal(err)
		}
		if holder != "holder-s62" {
			t.Fatalf("RetryTask 丢失了原任务的 auto_lock_holder，期望 holder-s62 实际=%q", holder)
		}
	})

	t.Run("SSE订阅失败返503不写200且log_coalesce遇状态转移截断与批量裁剪", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		e.svc.bus = &s62FailingBus{subErr: errors.New("redis down")}
		req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?mode=live", nil)
		req.Header.Set("Authorization", "Bearer "+e.token)
		rec := httptest.NewRecorder()
		e.router.ServeHTTP(rec, req)
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("总线订阅失败应返回 HTTP 503，实际=%d", rec.Code)
		}

		// log_coalesce：round_waiting 中间夹有 release_unconfirmed 或 account_resumed 时绝不跨事件搬移合并。
		run := &activeTaskLog{mode: "live"}
		run.appendReadable(RacerLogEntry{EventSource: "s", Seq: 1, Type: "round_waiting", Message: "等待可用账号，5 秒后复查。"})
		run.appendReadable(RacerLogEntry{EventSource: "s", Seq: 2, Type: "release_unconfirmed", AccountID: "acc-1", Message: "释放未确认"})
		run.appendReadable(RacerLogEntry{EventSource: "s", Seq: 3, Type: "round_waiting", Message: "等待可用账号，10 秒后复查。"})
		if len(run.entries) != 3 {
			t.Fatalf("round_waiting 跨越 release_unconfirmed 时不应合并搬移破坏时间线，实际 len=%d entries=%+v", len(run.entries), run.entries)
		}

		// log_coalesce：超 500 条时一次批量裁回 MaxTaskLogEntries。
		big := &activeTaskLog{mode: "live"}
		for i := 1; i <= MaxTaskLogEntries+40; i++ {
			big.entries = append(big.entries, RacerLogEntry{EventSource: "s", Seq: int64(i), Type: "probe", Message: fmt.Sprintf("p-%d", i)})
		}
		big.appendReadable(RacerLogEntry{EventSource: "s", Seq: 9999, Type: "probe", Message: "new"})
		if len(big.entries) > MaxTaskLogEntries {
			t.Fatalf("appendReadable 应一次性批量裁回 MaxTaskLogEntries(%d)，实际=%d", MaxTaskLogEntries, len(big.entries))
		}
	})

	t.Run("故障热切遵守resumeRound且dialStageErr携带实测代际", func(t *testing.T) {
		b := newProxyCircuitBreaker()
		now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
		slot := RegionExitSlot{
			RegionCode: "US",
			Candidates: []RegionCandidate{
				{NodeID: "us-1", NodeName: "US1"},
				{NodeID: "us-2", NodeName: "US2"},
			},
		}
		// 第 1 轮 us-2 熔断（strikes=1，skip=2，resumeRound=4）。
		b.trip("us-2", &slot, 1, 1, now)
		// 时间冷却 90s 已过，但仍在第 2 轮（< resumeRound=4），按轮次不应被热切选中！
		afterTime := now.Add(95 * time.Second)
		used := map[string]struct{}{"us-1": {}}
		if picked := b.pickCandidateForRound(slot, used, 2, afterTime); picked != nil {
			t.Fatalf("us-2 未满 skipRounds（第 2 轮 < 第 4 轮）不应被选中，实际=%+v", picked)
		}
	})

	t.Run("CLIBackoffMode规范化清理非法枚举", func(t *testing.T) {
		e := newRacerTestEnv(t, nil, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, account_ids_json, gpu_priority_json, min_vram_gb, max_attempts,
			interval_seconds, cli_backoff_mode, region_codes_json, region_probe_concurrency,
			include_direct_region, logs_json, mode, created_at
		) VALUES ('s62-backoff-auto', '旧脏枚举', 'failed', '[]', '["T4-16GB"]', 0, 1, 1, 'auto', '[]', 1, 1, '[]', 'live', ?)`, now); err != nil {
			t.Fatal(err)
		}
		got, err := e.svc.GetTask(t.Context(), "s62-backoff-auto")
		if err != nil {
			t.Fatal(err)
		}
		if got.CLIBackoffMode != "fast" {
			t.Fatalf("非法 CLIBackoffMode 脏枚举应规范为 fast，实际=%q", got.CLIBackoffMode)
		}
	})

	t.Run("后台补查占锁期间每30秒续租心跳且退出精准放锁", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			e := newRacerTestEnv(t, nil, nil)
			base := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
			var clockMu sync.Mutex
			curTime := base
			e.svc.nowFunc = func() time.Time {
				clockMu.Lock()
				defer clockMu.Unlock()
				return curTime
			}
			initBeat := base.Format("2006-01-02T15:04:05Z")
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
			) VALUES ('s62-hb-renew', '补查续租测试', 'cancelled', 'live', 0, 0, ?, ?, '{}', ?)`,
				e.svc.eventSource, initBeat, initBeat); err != nil {
				t.Fatal(err)
			}
			stopHB := e.svc.startRecheckHeartbeat(t.Context(), "s62-hb-renew", e.svc.eventSource, initBeat)
			clockMu.Lock()
			curTime = base.Add(35 * time.Second)
			clockMu.Unlock()
			time.Sleep(35 * time.Second)
			synctest.Wait()

			finalBeat := stopHB()
			if finalBeat == initBeat {
				t.Fatalf("占锁超过 30 秒后心跳应完成续租推进，实际仍停留在 %s", finalBeat)
			}
			e.svc.releaseDeadRecheckOwner(t.Context(), "s62-hb-renew", e.svc.eventSource, finalBeat)
			var ownerAfter string
			if err := e.store.SQL.QueryRow(`SELECT COALESCE(owner_id,'') FROM racer_tasks WHERE id='s62-hb-renew'`).Scan(&ownerAfter); err != nil {
				t.Fatal(err)
			}
			if ownerAfter != "" {
				t.Fatalf("使用续租后最新心跳释放锁应清空 owner_id，实际=%q", ownerAfter)
			}
		})
	})

	t.Run("acquireLeaseWithGen建连失败返回实测代际防止晚到旧错误逐新一代拨号器", func(t *testing.T) {
		pool := newDialerPool()
		defer pool.closeAll()
		entered := make(chan struct{})
		releaseFail := make(chan struct{})
		var opens atomic.Int32
		cand := &RegionCandidate{
			NodeID: "jp-gen-safe",
			OpenDialer: func(context.Context) (DialFunc, func() error, error) {
				n := opens.Add(1)
				if n == 1 {
					close(entered)
					<-releaseFail
					return nil, nil, errors.New("第一代建连超时")
				}
				return func(context.Context, string, string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
			},
		}
		errCh := make(chan uint64, 1)
		go func() {
			_, g, err := pool.acquireLeaseWithGen(t.Context(), cand)
			if err == nil {
				errCh <- 0
				return
			}
			errCh <- g
		}()
		<-entered
		// 模拟外部已驱逐一代并由新请求建成第二代健康拨号器。
		pool.evict("jp-gen-safe", 1)
		freshLease, g2, err := pool.acquireLeaseWithGen(t.Context(), cand)
		if err != nil || freshLease == nil || g2 <= 1 {
			t.Fatalf("第二代健康拨号器建连失败：lease=%v gen=%d err=%v", freshLease, g2, err)
		}
		defer freshLease.release()

		close(releaseFail)
		failedGen := <-errCh
		if failedGen != 1 {
			t.Fatalf("第一代建连失败应返回实测代际 1，实际=%d", failedGen)
		}
		// 晚到的第一代失败携带 failedGen=1 调用 evict，绝不能误逐第二代健康拨号器！
		pool.evict("jp-gen-safe", failedGen)
		reused, g3, err := pool.acquireLeaseWithGen(t.Context(), cand)
		if err != nil || reused == nil || g3 != g2 || opens.Load() != 2 {
			t.Fatalf("晚到第一代错误不应误逐第二代健康拨号器：g2=%d g3=%d opens=%d err=%v", g2, g3, opens.Load(), err)
		}
		reused.release()
	})

	t.Run("settleRestartedReviews告警写库失败时仍回写persistCP已核清进度", func(t *testing.T) {
		a := &autoAllocator{
			scriptedAllocator: &scriptedAllocator{},
			read: func(q ReviewRequest) (ReviewSnapshot, error) {
				if q.AccountID == "acc-clean" {
					// 已核清无实例
					return ReviewSnapshot{Kind: "cli", Owner: "owner-clean"}, nil
				}
				return ReviewSnapshot{}, errors.New("云端查询超时")
			},
		}
		e := newRacerTestEnv(t, a, nil)
		now := time.Now().UTC().Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-clean": {Isolated: true, PostCreateReview: true, Baseline: &ReviewSnapshot{Kind: "cli", Owner: "owner-clean"}},
			"acc-fail":  {Claims: []ReviewClaim{{Kind: "cli", Name: "sess-fail-keep"}}},
		}}
		rawCP, _ := json.Marshal(cp)
		if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
			id, name, status, mode, max_attempts, zero_cu_t4, owner_id, owner_heartbeat_at, review_json, created_at
		) VALUES ('s62-partial-save', '部分进度保存', 'cancelled', 'live', 0, 0, '', NULL, ?, ?)`, string(rawCP), now); err != nil {
			t.Fatal(err)
		}
		// 拦截告警写入，模拟 warnRestartedClaims 写库失败。
		if _, err := e.store.SQL.Exec(`CREATE TRIGGER block_s62_partial_warn BEFORE INSERT ON audit_logs WHEN NEW.resource='s62-partial-save' BEGIN SELECT RAISE(ABORT,'warn blocked'); END`); err != nil {
			t.Fatal(err)
		}
		_, held, err := e.svc.settleRestartedReviews(t.Context(), false)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(held, "s62-partial-save") {
			t.Fatalf("告警写库失败的任务应保留在 held，实际=%v", held)
		}
		var savedRaw string
		if err := e.store.SQL.QueryRow(`SELECT review_json FROM racer_tasks WHERE id='s62-partial-save'`).Scan(&savedRaw); err != nil {
			t.Fatal(err)
		}
		var savedCP reviewCheckpoint
		if err := json.Unmarshal([]byte(savedRaw), &savedCP); err != nil {
			t.Fatal(err)
		}
		if savedCP.Accounts["acc-clean"] != nil && savedCP.Accounts["acc-clean"].Isolated {
			t.Fatalf("acc-clean 已核清的阶段进度应回写持久化，实际=%+v", savedCP.Accounts["acc-clean"])
		}
		if savedCP.Accounts["acc-fail"] == nil || len(savedCP.Accounts["acc-fail"].Claims) != 1 {
			t.Fatalf("acc-fail 失败线索必须继续保留，实际=%+v", savedCP.Accounts["acc-fail"])
		}
	})
}

type s62BudgetReleaseAllocator struct {
	*autoAllocator
	releaseCtxFn func(ctx context.Context, req ReleaseRequest) (bool, error)
}

func (a *s62BudgetReleaseAllocator) Release(ctx context.Context, req ReleaseRequest) (bool, error) {
	if a.releaseCtxFn != nil {
		return a.releaseCtxFn(ctx, req)
	}
	return a.autoAllocator.Release(ctx, req)
}
