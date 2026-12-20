// 本文件提供 v2.2.29 抢卡引擎、共享代理拨号池、熔断器与实时事件流修复项的完整行为回归单元测试。
package racer

import (
	"bufio"
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestV29SSEEpochCursorGapLimitAndModeIsolation 验证 P-15 与 RACER-P2-3：
// 异纪元游标不丢新事件、同纪元续传与 limit 约束、环形覆盖断档 gap 提示、无模式旧事件与脏载荷严格隔离。
func TestV29SSEEpochCursorGapLimitAndModeIsolation(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()

	// 1. RecentEventsSince 严格遵守 limit 参数。
	var seqs []int64
	for i := 1; i <= 5; i++ {
		ev := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t-limit", Message: fmt.Sprintf("事件-%d", i)})
		seqs = append(seqs, ev.Seq)
	}
	if got := env.svc.RecentEventsSince("live", seqs[0], 0); len(got) != 0 {
		t.Fatalf("RecentEventsSince 在 limit=0 时必须返回空，实际返回 %d 条", len(got))
	}
	if got := env.svc.RecentEventsSince("live", seqs[0], 2); len(got) != 2 || got[0].Seq != seqs[3] || got[1].Seq != seqs[4] {
		t.Fatalf("RecentEventsSince 在 limit=2 时应仅返回最新 2 条，实际 %+v", got)
	}

	// 2. replay=0 叠加 last_event_id 严守不回放历史约定。
	reqZero := httptest.NewRequest(http.MethodGet, fmt.Sprintf("/api/racer/stream?once=1&mode=live&replay=0&last_event_id=%d", seqs[0]), nil)
	reqZero.Header.Set("Authorization", "Bearer "+env.token)
	recZero := httptest.NewRecorder()
	env.router.ServeHTTP(recZero, reqZero)
	if recZero.Code != http.StatusOK || strings.Contains(recZero.Body.String(), "事件-2") || strings.Contains(recZero.Body.String(), "事件-5") {
		t.Fatalf("replay=0 携带 last_event_id 不应倾泻历史事件：%s", recZero.Body.String())
	}

	// 3. 同纪元 <epoch>:<seq> 精准续传，异纪元 <other>:<huge> 绝不屏蔽本实例新事件。
	localEpoch := env.svc.eventSource
	reqSameEpoch := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode=live&replay=10", nil)
	reqSameEpoch.Header.Set("Authorization", "Bearer "+env.token)
	reqSameEpoch.Header.Set("Last-Event-ID", fmt.Sprintf("%s:%d", localEpoch, seqs[3]))
	recSameEpoch := httptest.NewRecorder()
	env.router.ServeHTTP(recSameEpoch, reqSameEpoch)
	if strings.Contains(recSameEpoch.Body.String(), "事件-4") || !strings.Contains(recSameEpoch.Body.String(), "事件-5") {
		t.Fatalf("同纪元带前缀游标续传异常：%s", recSameEpoch.Body.String())
	}

	reqForeignEpoch := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode=live&replay=2", nil)
	reqForeignEpoch.Header.Set("Authorization", "Bearer "+env.token)
	reqForeignEpoch.Header.Set("Last-Event-ID", fmt.Sprintf("foreign-epoch:%d", seqs[4]+99999))
	recForeignEpoch := httptest.NewRecorder()
	env.router.ServeHTTP(recForeignEpoch, reqForeignEpoch)
	if !strings.Contains(recForeignEpoch.Body.String(), "事件-5") {
		t.Fatalf("异纪元大序号游标绝不能屏蔽本实例事件：%s", recForeignEpoch.Body.String())
	}

	// 4. 缓冲滚动覆盖后，同纪元旧游标重连必须下发 event: gap 提示补拉日志。
	oldestBeforeOverflow := seqs[0]
	for i := 0; i < DefaultReplayBufferSize+15; i++ {
		env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t-gap", Message: fmt.Sprintf("溢出-%d", i)})
	}
	reqGap := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=1&mode=live&replay=5", nil)
	reqGap.Header.Set("Authorization", "Bearer "+env.token)
	reqGap.Header.Set("Last-Event-ID", fmt.Sprintf("%d", oldestBeforeOverflow))
	recGap := httptest.NewRecorder()
	env.router.ServeHTTP(recGap, reqGap)
	if !strings.Contains(recGap.Body.String(), "event: gap") || !strings.Contains(recGap.Body.String(), `"resync_required":true`) {
		t.Fatalf("同纪元缓冲滚动覆盖断档应下发 gap 提示帧：%s", recGap.Body.String())
	}

	// 5. 实时流拒绝脏 JSON，且无 Mode 字段的旧版实机任务事件不得串入 simulation 流。
	if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,created_at) VALUES('live-legacy-task','旧实机任务','running','live',?)`, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	w := &replayRecorder{ResponseRecorder: httptest.NewRecorder(), publish: func() {
		// 非法 JSON 脏载荷。
		_ = env.memBus.Publish(ctx, TopicRacerEvents, []byte(`not-valid-json`))
		// 旧版无 Mode 字段、实际属于 live 任务的事件。
		legacyLive, _ := json.Marshal(RacerLogEntry{TaskID: "live-legacy-task", Type: "probe", Message: "旧版实机事件不可串台", Seq: 99})
		_ = env.memBus.Publish(ctx, TopicRacerEvents, legacyLive)
		// 正常 simulation 事件。
		env.svc.publishEvent(ctx, RacerLogEntry{Mode: "simulation", Type: "probe", TaskID: "sim-task", Message: "演练正常事件"})
		_ = env.memBus.Close()
	}}
	reqSim := httptest.NewRequest(http.MethodGet, "/api/racer/stream?mode=simulation&replay=0", nil)
	reqSim.Header.Set("Authorization", "Bearer "+env.token)
	env.router.ServeHTTP(w, reqSim)
	simBody := w.Body.String()
	if strings.Contains(simBody, "not-valid-json") || strings.Contains(simBody, "旧版实机事件不可串台") {
		t.Fatalf("演练流被脏载荷或无 Mode 实机事件穿透：%s", simBody)
	}
	if !strings.Contains(simBody, "演练正常事件") {
		t.Fatalf("演练流未收到同模式实时事件：%s", simBody)
	}
}

// TestV29SSESessionRevocationHeartbeatAndConcurrencyLimits 验证 S-02：
// 周期心跳复核会话（默认 authSvc 与自定义 SetSessionValidator）、主动踢断、以及单会话/全局最大并发流 429 拦截。
func TestV29SSESessionRevocationHeartbeatAndConcurrencyLimits(t *testing.T) {
	t.Run("心跳周期复核发现注销后立即断开流", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		env.svc.sseHeartbeatInterval = 30 * time.Millisecond
		ts := httptest.NewServer(env.router)
		t.Cleanup(ts.Close)

		ticket, _, _, err := env.authSvc.IssueStreamTicket("racer_sse", env.token)
		if err != nil {
			t.Fatal(err)
		}
		reqCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/racer/stream?mode=live&replay=0&ticket="+ticket, nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("建立票据 SSE 流失败：%v", err)
		}
		defer resp.Body.Close()

		gotReady := make(chan struct{})
		gotRevoked := make(chan struct{})
		go func() {
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				line := sc.Text()
				if strings.Contains(line, "event: ready") {
					select {
					case <-gotReady:
					default:
						close(gotReady)
					}
				}
				if strings.Contains(line, "event: session_revoked") {
					select {
					case <-gotRevoked:
					default:
						close(gotRevoked)
					}
				}
			}
		}()

		select {
		case <-gotReady:
		case <-time.After(2 * time.Second):
			t.Fatal("未收到 SSE 就绪帧")
		}

		// 管理员注销会话，心跳复核必须立即踢断已建立的票据 SSE 流。
		if err := env.authSvc.Logout(t.Context(), env.token); err != nil {
			t.Fatal(err)
		}
		select {
		case <-gotRevoked:
		case <-time.After(2 * time.Second):
			t.Fatal("注销后 SSE 流未在心跳周期内收到 session_revoked 并断开")
		}
	})

	t.Run("自定义会话复核钩子与主动断开流接口生效", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		env.svc.sseHeartbeatInterval = 30 * time.Millisecond
		var allow atomic.Bool
		allow.Store(true)
		var capturedHash atomic.Value
		env.svc.SetSessionValidator(func(_ context.Context, sessionHash string) bool {
			capturedHash.Store(sessionHash)
			return allow.Load()
		})
		ts := httptest.NewServer(env.router)
		t.Cleanup(ts.Close)

		openStream := func() (*http.Response, chan string) {
			reqCtx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			t.Cleanup(cancel)
			req, _ := http.NewRequestWithContext(reqCtx, http.MethodGet, ts.URL+"/api/racer/stream?mode=live&replay=0", nil)
			req.Header.Set("Authorization", "Bearer "+env.token)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatalf("建立流失败：%v", err)
			}
			t.Cleanup(func() { _ = resp.Body.Close() })
			events := make(chan string, 16)
			go func() {
				defer close(events)
				sc := bufio.NewScanner(resp.Body)
				for sc.Scan() {
					line := sc.Text()
					if evName, ok := strings.CutPrefix(line, "event: "); ok {
						events <- strings.TrimSpace(evName)
					}
				}
			}()
			select {
			case ev := <-events:
				if ev != "ready" {
					t.Fatalf("首帧期望 ready，实际 %s", ev)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("等待 ready 超时")
			}
			return resp, events
		}

		_, evCh1 := openStream()
		allow.Store(false)
		select {
		case ev := <-evCh1:
			if ev != "session_revoked" {
				t.Fatalf("钩子返回 false 后应断开并发送 session_revoked，实际 %q", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("等待自定义会话复核钩子断开流超时")
		}
		gotHash, _ := capturedHash.Load().(string)
		if gotHash != core.HashToken(env.token) {
			t.Fatalf("会话复核钩子收到的会话哈希不匹配：got=%q", gotHash)
		}

		// 测试主动踢断（不依赖心跳等待）。
		allow.Store(true)
		env.svc.sseHeartbeatInterval = 10 * time.Second
		_, evCh2 := openStream()
		if n := env.svc.DisconnectSessionStreams(core.HashToken(env.token)); n != 1 {
			t.Fatalf("期望主动断开 1 条流，实际 %d", n)
		}
		select {
		case ev := <-evCh2:
			if ev != "session_revoked" {
				t.Fatalf("主动断开应下发 session_revoked，实际 %q", ev)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("DisconnectSessionStreams 未毫秒级断开在线流")
		}
	})

	t.Run("单会话与全局最大并发流上限超限返 429 且不订阅总线", func(t *testing.T) {
		var subCalls atomic.Int32
		countingBus := &subscribeCountBus{EventBus: bus.NewMemoryBus(), calls: &subCalls}
		t.Cleanup(func() { _ = countingBus.Close() })

		env := newRacerTestEnv(t, nil, nil)
		// 替换为带订阅计数的总线并设定小上限（单会话 2、全局 3）便于快速验证。
		svc := NewService(env.store, env.svc.vault, countingBus, core.ModeLive, nil, nil)
		t.Cleanup(svc.Shutdown)
		svc.SetSSEStreamLimits(2, 3)

		r := chi.NewRouter()
		MountSSE(r, svc, env.authSvc)
		ts := httptest.NewServer(r)
		t.Cleanup(ts.Close)

		// 登录第二个独立会话用于验证全局上限。
		tok2, _, _, err := env.authSvc.Login(t.Context(), "FAKE-RACER-ADMIN-PASS-TEST-ONLY", "127.0.0.1")
		if err != nil {
			t.Fatal(err)
		}

		holdStream := func(tok string) (int, func()) {
			ctx, cancel := context.WithCancel(t.Context())
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/racer/stream?mode=live&replay=0", nil)
			req.Header.Set("Authorization", "Bearer "+tok)
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				cancel()
				t.Fatalf("请求 SSE 失败：%v", err)
			}
			if resp.StatusCode != http.StatusOK {
				code := resp.StatusCode
				_ = resp.Body.Close()
				cancel()
				return code, func() {}
			}
			sc := bufio.NewScanner(resp.Body)
			for sc.Scan() {
				if strings.Contains(sc.Text(), "event: ready") {
					break
				}
			}
			return resp.StatusCode, func() {
				cancel()
				_ = resp.Body.Close()
			}
		}

		subBefore := subCalls.Load()
		c1, close1 := holdStream(env.token)
		defer close1()
		c2, close2 := holdStream(env.token)
		defer close2()
		if c1 != http.StatusOK || c2 != http.StatusOK {
			t.Fatalf("前 2 条单会话流应成功，实际 %d/%d", c1, c2)
		}
		// 单会话第 3 条必须返回 429，且绝不调用 bus.Subscribe。
		subBefore429 := subCalls.Load()
		c3, _ := holdStream(env.token)
		if c3 != http.StatusTooManyRequests {
			t.Fatalf("超过单会话上限应返回 429，实际 %d", c3)
		}
		if subCalls.Load() != subBefore429 {
			t.Fatalf("429 拦截后绝不应调用 bus.Subscribe，实际多订阅 %d 次", subCalls.Load()-subBefore429)
		}

		// 会话 2 占用第 3 条全局名额成功，第 4 条触发全局上限 429。
		c4, close4 := holdStream(tok2)
		defer close4()
		if c4 != http.StatusOK {
			t.Fatalf("会话 2 首条流应成功，实际 %d", c4)
		}
		c5, _ := holdStream(tok2)
		if c5 != http.StatusTooManyRequests {
			t.Fatalf("超过全局上限应返回 429，实际 %d", c5)
		}
		if subCalls.Load()-subBefore != 3 {
			t.Fatalf("仅合法建立的 3 条流应订阅总线，实际订阅 %d 次", subCalls.Load()-subBefore)
		}

		// 关闭一条流后，单会话配额立即释放并允许重建。
		close1()
		deadline := time.Now().Add(2 * time.Second)
		reopened := false
		for time.Now().Before(deadline) {
			code, closeNew := holdStream(env.token)
			if code == http.StatusOK {
				closeNew()
				reopened = true
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if !reopened {
			t.Fatal("释放旧流后单会话并发配额未归还")
		}
	})
}

type subscribeCountBus struct {
	bus.EventBus
	calls *atomic.Int32
}

func (b *subscribeCountBus) Subscribe(ctx context.Context, topic string) (<-chan bus.Event, func()) {
	if topic == TopicRacerEvents {
		b.calls.Add(1)
	}
	return b.EventBus.Subscribe(ctx, topic)
}

// TestV29DialerPoolSingleflightRefCountDeferredEvictAndBreakerDedup 验证 P-16 与 VER-P2-12：
// 1) 同轮并发建连 singleflight 合并为 1 次；
// 2) evict 不暴力切断同轮在途健康请求，待最后使用者释放或兜底超时后再关；
// 3) 建连期间发生 evict 绝不回写旧代坏拨号器；
// 4) 熔断器同轮/同代去重冷却不飙 180s，且晚到旧错绝不倒退 slotCursors。
func TestV29DialerPoolSingleflightRefCountDeferredEvictAndBreakerDedup(t *testing.T) {
	t.Run("singleflight合并并发建连且引用计数延迟关闭并阻断旧代回写", func(t *testing.T) {
		pool := newDialerPool()
		defer pool.closeAll()

		var opens, closes atomic.Int32
		openEntered := make(chan struct{})
		allowOpen := make(chan struct{})
		cand := &RegionCandidate{
			NodeID: "jp-shared",
			OpenDialer: func(ctx context.Context) (DialFunc, func() error, error) {
				n := opens.Add(1)
				if n == 1 {
					close(openEntered)
					<-allowOpen
				}
				return func(context.Context, string, string) (net.Conn, error) { return nil, nil }, func() error {
					closes.Add(1)
					return nil
				}, nil
			},
		}

		// 4 个并发协程同时请求同一节点，必须合并为 1 次 OpenDialer。
		var wg sync.WaitGroup
		leases := make([]*dialerLease, 4)
		errs := make([]error, 4)
		for i := 0; i < 4; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				leases[idx], errs[idx] = pool.acquireLease(t.Context(), cand)
			}(i)
		}
		<-openEntered
		waitDeadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(waitDeadline) {
			pool.mu.Lock()
			c := pool.inflight["jp-shared"]
			joined := c != nil && c.waiters == 4
			pool.mu.Unlock()
			if joined {
				break
			}
			time.Sleep(2 * time.Millisecond)
		}
		close(allowOpen)
		wg.Wait()

		if opens.Load() != 1 {
			t.Fatalf("4 路并发建连必须通过 singleflight 合并为 1 次，实际打开 %d 次", opens.Load())
		}
		for i, err := range errs {
			if err != nil || leases[i] == nil {
				t.Fatalf("第 %d 路借用租约失败：lease=%v err=%v", i, leases[i], err)
			}
		}

		// 账号 1 报错触发 evict，但账号 2/3/4 仍在途：此时绝不能立即关闭底层连接。
		gen1 := leases[0].gen
		leases[0].release()
		pool.evict("jp-shared", gen1)
		if closes.Load() != 0 {
			t.Fatalf("仍有 3 路健康在途租约时，evict 不得立即暴力关闭底层拨号器，closes=%d", closes.Load())
		}

		// 新请求必须按新代际重建拨号器，而非复用到已弃用的旧拨号器。
		freshLease, err := pool.acquireLease(t.Context(), cand)
		if err != nil || freshLease == nil || freshLease.gen <= gen1 {
			t.Fatalf("evict 后新请求应按更新代际重建，gen1=%d fresh=%+v err=%v", gen1, freshLease, err)
		}
		if opens.Load() != 2 {
			t.Fatalf("evict 后新请求应重建第 2 个拨号器，opens=%d", opens.Load())
		}
		// 晚到旧错携 gen1 再次 evict 绝不能误驱逐已重建的 gen2！
		pool.evict("jp-shared", gen1)
		freshLease2, err := pool.acquireLease(t.Context(), cand)
		if err != nil || freshLease2.gen != freshLease.gen || opens.Load() != 2 {
			t.Fatalf("晚到旧代 evict 不应驱逐新一代健康拨号器，opens=%d", opens.Load())
		}
		freshLease.release()
		freshLease2.release()

		// 依次释放剩余旧代在途租约，直到最后 1 路释放瞬间才关闭旧拨号器。
		leases[1].release()
		leases[2].release()
		if closes.Load() != 0 {
			t.Fatalf("尚余 1 路旧代租约未释放，不应提前关闭，closes=%d", closes.Load())
		}
		leases[3].release()
		if closes.Load() != 1 {
			t.Fatalf("最后 1 路旧代租约释放后应立即关闭旧拨号器 1 次，closes=%d", closes.Load())
		}

		// 验证建连期间被 evict（代际变更）时，旧代建连完成后直接关闭不回写缓存。
		staleEntered := make(chan struct{})
		releaseStale := make(chan struct{})
		var staleCloses atomic.Int32
		staleCand := &RegionCandidate{
			NodeID: "jp-race",
			OpenDialer: func(context.Context) (DialFunc, func() error, error) {
				select {
				case <-staleEntered:
					// 第二次重建直接放行。
					return func(context.Context, string, string) (net.Conn, error) { return nil, nil }, func() error { return nil }, nil
				default:
					close(staleEntered)
					<-releaseStale
					return func(context.Context, string, string) (net.Conn, error) { return nil, nil }, func() error {
						staleCloses.Add(1)
						return nil
					}, nil
				}
			},
		}
		doneRace := make(chan *dialerLease, 1)
		go func() {
			l, _ := pool.acquireLease(t.Context(), staleCand)
			doneRace <- l
		}()
		<-staleEntered
		// 建连在飞期间发生驱逐，代际从 1 推进到 2。
		pool.evict("jp-race", 1)
		close(releaseStale)
		gotLease := <-doneRace
		if staleCloses.Load() != 1 {
			t.Fatalf("建连期间代际已变更的旧代拨号器必须被立即丢弃关闭，staleCloses=%d", staleCloses.Load())
		}
		if gotLease == nil || gotLease.gen < 2 {
			t.Fatalf("建连期间遭遇驱逐后重试应拿到新代拨号器，got=%+v", gotLease)
		}
		gotLease.release()
	})

	t.Run("弃用拨号器在途超时兜底自动关闭", func(t *testing.T) {
		pool := newDialerPool()
		pool.evictTimeout = 60 * time.Millisecond
		defer pool.closeAll()

		closedCh := make(chan struct{})
		cand := &RegionCandidate{
			NodeID: "jp-timeout",
			OpenDialer: func(context.Context) (DialFunc, func() error, error) {
				return func(context.Context, string, string) (net.Conn, error) { return nil, nil }, func() error {
					close(closedCh)
					return nil
				}, nil
			},
		}
		lease, err := pool.acquireLease(t.Context(), cand)
		if err != nil {
			t.Fatal(err)
		}
		pool.evict("jp-timeout", lease.gen)
		select {
		case <-closedCh:
		case <-time.After(time.Second):
			t.Fatal("弃用拨号器在途超时后未触发兜底关闭")
		}
		lease.release()
	})

	t.Run("熔断器同轮同代去重冷却不飙180秒且晚到旧错不倒退游标", func(t *testing.T) {
		b := newProxyCircuitBreaker()
		slot := &RegionExitSlot{
			RegionCode: "JP",
			Candidates: []RegionCandidate{
				{NodeID: "jp-1"},
				{NodeID: "jp-2"},
				{NodeID: "jp-3"},
			},
		}
		t0 := time.Date(2026, 12, 14, 10, 0, 0, 0, time.UTC)

		cd1, newly1 := b.trip("jp-1", slot, 1, 1, t0)
		if !newly1 || cd1 != 90*time.Second || b.slotCursors["JP"].index != 1 {
			t.Fatalf("首次熔断异常：newly=%v cd=%v cursor=%+v", newly1, cd1, b.slotCursors["JP"])
		}
		// 同一轮/同一代共享拨号器的 3 个连带账号报错，绝不累加 strikes 飙至 180 秒。
		for range 3 {
			_, newly := b.trip("jp-1", slot, 1, 1, t0.Add(time.Second))
			if newly {
				t.Fatal("同轮同代连带报错不应重复触发熔断累加")
			}
		}
		if b.entries["jp-1"].strikes != 1 {
			t.Fatalf("同轮连带报错后 strikes 应保持 1（30s），实际 %d", b.entries["jp-1"].strikes)
		}

		// 随后 jp-2 也熔断，游标推进到 2（jp-3）。
		_, newly2 := b.trip("jp-2", slot, 1, 1, t0.Add(2*time.Second))
		if !newly2 || b.slotCursors["JP"].index != 2 {
			t.Fatalf("jp-2 熔断后游标应推进到 2，实际 %+v", b.slotCursors["JP"])
		}
		// 即使冷却到期后晚到的旧轮次（round=1）jp-1 报错到达，或新轮中游标已不在 idx=0，绝不把游标倒退回 1（jp-2）！
		_, _ = b.trip("jp-1", slot, 1, 2, t0.Add(100*time.Second))
		if b.slotCursors["JP"].index != 2 {
			t.Fatalf("晚到旧错倒退了槽位游标！期望 2，实际 %d", b.slotCursors["JP"].index)
		}
	})

	t.Run("端到端同轮多账号共享代理节点首个报错不切断健康账号胜出", func(t *testing.T) {
		var dialClosed atomic.Bool
		acc2Started := make(chan struct{})
		acc1Failed := make(chan struct{})
		dummyDial := func(context.Context, string, string) (net.Conn, error) {
			if dialClosed.Load() {
				return nil, net.ErrClosed
			}
			return nil, nil
		}
		alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
			if req.AccountID == "acc-r1" {
				<-acc2Started
				return nil, &ProxyRouteError{Message: "单路抖动"}
			}
			close(acc2Started)
			// 等到 acc-r1 触发熔断驱逐之后再经同一拨号器完成请求。
			select {
			case <-acc1Failed:
			case <-time.After(2 * time.Second):
			}
			if _, err := req.DialContext(ctx, "tcp", "example.invalid:443"); err != nil {
				return nil, &ProxyRouteError{Message: "共享拨号器被暴力关闭: " + err.Error()}
			}
			return &AllocateResult{
				AccountID: req.AccountID, GPUType: "L4-24GB", VRAMTotalGB: 24, VerifiedVRAMGB: 24,
				CUPerHour: 4.82, ColabEndpoint: "ep-acc2-shared-ok", Mode: "live",
			}, nil
		}}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{{
			RegionCode: "JP", RegionLabel: "日本",
			Candidates: []RegionCandidate{{
				NodeID: "jp-shared-e2e", NodeName: "日本共享节点",
				OpenDialer: func(context.Context) (DialFunc, func() error, error) {
					return dummyDial, func() error {
						dialClosed.Store(true)
						return nil
					}, nil
				},
			}},
		}}}
		env := newRacerTestEnv(t, alloc, regions)
		now := core.UTCNowISO()
		if _, err := env.store.SQL.Exec(`INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES ('acc-r2', '主力号B', 'r2@example.test', 'pro_plus', 'compute', 'active', 200, 200, ?, ?)`, now, now); err != nil {
			t.Fatal(err)
		}
		evCh, unsub := env.memBus.Subscribe(t.Context(), TopicRacerEvents)
		defer unsub()
		go func() {
			for ev := range evCh {
				var logEntry RacerLogEntry
				if json.Unmarshal(ev.Payload, &logEntry) == nil && logEntry.Type == "region_node_tripped" {
					close(acc1Failed)
					return
				}
			}
		}()
		direct := false
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "共享代理防误杀验证", AccountIDs: []string{"acc-r1", "acc-r2"},
			GPUPriority: []string{"L4-24GB"}, MultiRegionEnabled: true, RegionCodes: []string{"JP"},
			IncludeDirectRegion: &direct, RegionProbeConcurrency: 1, MaxAttempts: 1, ExecuteSync: true,
		}, "tester")
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != "succeeded" || task.WinnerAccountID == nil || *task.WinnerAccountID != "acc-r2" {
			t.Fatalf("账号 1 报错不应切断同轮健康账号 2 的共享拨号器，实际状态=%s winner=%v", task.Status, task.WinnerAccountID)
		}
		if !dialClosed.Load() {
			t.Fatal("本轮结束后被驱逐的共享拨号器应已完成延迟关闭")
		}
	})
}

// TestV29ShutdownReleaseGraceUnconfirmedPersistAndRetry 验证 P-17：
// 1) 停机对在途释放提供额外宽限；
// 2) 宽限仍超时时明确落盘 release_unconfirmed 告警与审计；
// 3) persistTaskState 关键终态遇到持续短时写锁做额外短重试，彻底失败时返回错误不吞错。
func TestV29ShutdownReleaseGraceUnconfirmedPersistAndRetry(t *testing.T) {
	t.Run("停机宽限内完成释放不留告警，超宽限明确落盘 release_unconfirmed", func(t *testing.T) {
		allocEntered := make(chan struct{})
		releaseStarted := make(chan struct{})
		releaseGate := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseGate:
			default:
				close(releaseGate)
			}
		})
		alloc := &blockingReleaseAllocator{
			allocFn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
				select {
				case <-allocEntered:
				default:
					close(allocEntered)
				}
				<-ctx.Done()
				// 取消瞬间刚拿到云端运行时，触发 releaseAllocated。
				return &AllocateResult{
					AccountID: req.AccountID, GPUType: "T4-16GB", VRAMTotalGB: 16, VerifiedVRAMGB: 16,
					ColabEndpoint: "ep-shutdown-cli-slow", CLISessionName: "cli-slow-1", Mode: "live",
				}, nil
			},
			releaseFn: func(ctx context.Context, req ReleaseRequest) (bool, error) {
				select {
				case <-releaseStarted:
				default:
					close(releaseStarted)
				}
				<-releaseGate
				return true, nil
			},
		}
		env := newRacerTestEnv(t, alloc, nil)
		// 设定极短的基础等待与额外宽限，确保稳定命中“宽限仍超时 -> 明确落盘 release_unconfirmed”。
		env.svc.SetShutdownWait(60*time.Millisecond, 80*time.Millisecond)
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "停机超时落盘验证", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1,
		}, "tester")
		if err != nil {
			t.Fatal(err)
		}

		// 等待任务确定进入 Allocate 后触发 Shutdown（同时记录总耗时确认走满了基础+宽限窗口）。
		select {
		case <-allocEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("任务未按预期进入 Allocate")
		}
		t0 := time.Now()
		env.svc.Shutdown()
		select {
		case <-releaseStarted:
		case <-time.After(time.Second):
			t.Fatal("停机取消后未进入释放阶段")
		}
		elapsed := time.Since(t0)
		if elapsed < 120*time.Millisecond {
			t.Fatalf("存在在途实机释放时应走完 baseWait+releaseGrace 宽限期，实际仅等 %v", elapsed)
		}

		// 检查数据库任务已落盘为 cancelled 且包含明确 release_unconfirmed 日志和审计记录。
		gotTask, err := env.svc.GetTask(t.Context(), task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if gotTask.Status != "cancelled" || gotTask.FinishedAt == nil {
			t.Fatalf("停机超时任务应已落盘终态 cancelled，实际 status=%s finishedAt=%v", gotTask.Status, gotTask.FinishedAt)
		}
		foundWarn := false
		for _, lg := range gotTask.Logs {
			if lg.Type == "release_unconfirmed" && strings.Contains(lg.Message, "ep-shutdown-cli-slow") {
				foundWarn = true
			}
		}
		if !foundWarn {
			t.Fatalf("停机超时后未落盘含运行时端点的 release_unconfirmed 告警日志：%+v", gotTask.Logs)
		}
		var auditCnt int
		if err := env.store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(1) FROM audit_logs WHERE action = 'racer.shutdown_release_unconfirmed' AND resource = ?`, task.ID).Scan(&auditCnt); err != nil || auditCnt != 1 {
			t.Fatalf("停机超时释放未确认应写入审计记录，count=%d err=%v", auditCnt, err)
		}
	})

	t.Run("persistTaskState关键终态短重试与失败返回错误不吞错", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		nowISO := core.UTCNowISO()
		if _, err := env.store.SQL.ExecContext(t.Context(), `INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('t-persist','持久化测试','running','live',?,?)`, env.svc.eventSource, nowISO); err != nil {
			t.Fatal(err)
		}

		// 前 6 次写返回 SQLITE_BUSY（超过单次 RunWithRetry 5 次），第 7 次成功 -> 关键终态短重试应成功落盘！
		var remainFails atomic.Int32
		remainFails.Store(6)
		baseSQL := env.store.SQL
		retryDB := sql.OpenDB(busyRetryConnector{base: baseSQL.Driver(), dsn: env.store.DSN, remainFails: &remainFails})
		retryDB.SetMaxOpenConns(1)
		t.Cleanup(func() {
			env.store.SQL = baseSQL
			_ = retryDB.Close()
		})
		env.store.SQL = retryDB

		err := env.svc.persistTaskState(t.Context(), "t-persist", "failed", []RacerLogEntry{{Type: "release_unconfirmed", Message: "待核对"}}, nil, 0, 0, 0, 0, nowISO)
		if err != nil {
			t.Fatalf("关键终态经过短退避重试后应落盘成功，实际报错：%v", err)
		}

		// 若持续失败（超过全部重试次数），绝不能静默吞错，必须返回真实 error。
		remainFails.Store(100)
		err = env.svc.persistTaskState(t.Context(), "t-persist", "failed", []RacerLogEntry{{Type: "task_failed", Message: "失败"}}, nil, 0, 0, 0, 0, nowISO)
		if err == nil {
			t.Fatal("persistTaskState 持续写错时必须返回错误，绝不能静默吞错")
		}
	})
}

type blockingReleaseAllocator struct {
	allocFn   func(context.Context, AllocateRequest) (*AllocateResult, error)
	releaseFn func(context.Context, ReleaseRequest) (bool, error)
}

func (b *blockingReleaseAllocator) Allocate(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
	return b.allocFn(ctx, req)
}

func (b *blockingReleaseAllocator) Release(ctx context.Context, req ReleaseRequest) (bool, error) {
	return b.releaseFn(ctx, req)
}

// TestV29ClearHistoryBroadcastsAcrossReplicas 验证 VER-P2-13：
// ClearHistory 清空当前模式缓冲后通过事件总线跨副本同步清空其余副本同模式缓冲，且隔离另一模式缓冲。
func TestV29ClearHistoryBroadcastsAcrossReplicas(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	peer := NewService(env.store, env.svc.vault, env.memBus, core.ModeLive, nil, nil)
	t.Cleanup(peer.Shutdown)

	ctx := t.Context()
	env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t1", Message: "A实机"})
	peer.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t2", Message: "B实机"})
	peer.publishEvent(ctx, RacerLogEntry{Mode: "simulation", Type: "probe", TaskID: "t3", Message: "B演练"})

	var hookModes []string
	env.svc.SetOnHistoryCleared(func(mode string) { hookModes = append(hookModes, mode) })

	res, err := env.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearEvents: true, ClearFinishedTasks: false}, "admin")
	if err != nil || !res.OK {
		t.Fatalf("清空事件流失败：res=%+v err=%v", res, err)
	}
	if len(hookModes) != 1 || hookModes[0] != "live" {
		t.Fatalf("SetOnHistoryCleared 应回调 'live'，实际 %v", hookModes)
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(peer.RecentEventsForMode("live", 10)) == 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got := peer.RecentEventsForMode("live", 10); len(got) != 0 {
		t.Fatalf("副本 B 的 live 模式回放缓冲未被跨副本清空，剩余 %d 条", len(got))
	}
	if got := peer.RecentEventsForMode("simulation", 10); len(got) != 1 {
		t.Fatalf("跨副本清空 live 缓冲不应误删 simulation 模式缓冲，剩余 %d 条", len(got))
	}
}

// TestV29StartTaskTxRechecksOccupiedAndShutdownRollbackRetries 验证 VER-P2-14：
// 1) StartTask 在事务内复查账号占用显卡，挡住跨副本 TOCTOU 穿透；
// 2) 停机临界回滚新建 pending 任务遭遇瞬时写锁通过重试成功改为 cancelled。
func TestV29StartTaskTxRechecksOccupiedAndShutdownRollbackRetries(t *testing.T) {
	t.Run("事务内复查并发新占卡拦截跨副本TOCTOU穿透", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		nowISO := core.UTCNowISO()
		var injected atomic.Bool

		// 包装写连接：在 StartTask 进入写事务后、事务内复查活跃任务时向 pool_nodes 写入 acc-r1 的运行卡，
		// 模拟“事务外 loadEligibleAccounts 通过后，另一副本在取得咨询锁前抢先提交胜出卡”的真实 TOCTOU 竞态。
		baseSQL := env.store.SQL
		injectDB := sql.OpenDB(&txInjectOccupiedConnector{
			base: baseSQL.Driver(),
			dsn:  env.store.DSN,
			onBeginTx: func(txConn driver.Conn) error {
				if !injected.CompareAndSwap(false, true) {
					return nil
				}
				execer, ok := txConn.(driver.ExecerContext)
				if !ok {
					return nil
				}
				_, err := execer.ExecContext(context.Background(), `INSERT INTO pool_nodes (
					id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
					colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
				) VALUES ('node-toctou-1', '并发胜出卡', 'colab', 'acc-r1', 'T4-16GB', 16, 1.96, 'running', 'ep-toctou-1', 'live', 0, ?, ?, ?)`,
					[]driver.NamedValue{{Ordinal: 1, Value: nowISO}, {Ordinal: 2, Value: nowISO}, {Ordinal: 3, Value: nowISO}})
				return err
			},
		})
		injectDB.SetMaxOpenConns(1)
		t.Cleanup(func() {
			env.store.SQL = baseSQL
			_ = injectDB.Close()
		})
		env.store.SQL = injectDB

		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "TOCTOU占卡穿透测试", AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, ExecuteSync: true,
		}, "tester")
		if !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("事务内复查发现账号已占卡必须返回 ErrTaskConflict，实际 %v", err)
		}
		var taskCount int
		if err := env.store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(1) FROM racer_tasks`).Scan(&taskCount); err != nil || taskCount != 0 {
			t.Fatalf("拦截后绝不应落盘脏任务记录，count=%d err=%v", taskCount, err)
		}
	})

	t.Run("停机临界回滚pending遇写锁经重试成功改回cancelled", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		var remainFails atomic.Int32
		remainFails.Store(2)
		baseSQL := env.store.SQL
		// 在 INSERT INTO racer_tasks 成功提交之后、登记 activeCancels 之前触发 CloseStreams，同时令前 2 次 UPDATE 返回 SQLITE_BUSY。
		hookDB := sql.OpenDB(&shutdownAfterInsertConnector{
			base:        baseSQL.Driver(),
			dsn:         env.store.DSN,
			remainFails: &remainFails,
			onCommit:    func() { env.svc.CloseStreams() },
		})
		hookDB.SetMaxOpenConns(1)
		t.Cleanup(func() {
			env.store.SQL = baseSQL
			_ = hookDB.Close()
		})
		env.store.SQL = hookDB

		_, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "停机回滚重试测试", AccountIDs: []string{"acc-r1"}, MaxAttempts: 1,
		}, "tester")
		if !errors.Is(err, ErrInvalidRacerInput) {
			t.Fatalf("停机临界回滚应返回 ErrInvalidRacerInput（已回滚成功），实际 %v", err)
		}
		var pendingCnt, cancelledCnt int
		_ = baseSQL.QueryRowContext(t.Context(), `SELECT COUNT(1) FROM racer_tasks WHERE status = 'pending'`).Scan(&pendingCnt)
		_ = baseSQL.QueryRowContext(t.Context(), `SELECT COUNT(1) FROM racer_tasks WHERE status = 'cancelled'`).Scan(&cancelledCnt)
		if pendingCnt != 0 || cancelledCnt != 1 {
			t.Fatalf("停机回滚重试后不应残留 pending 幽灵任务，pending=%d cancelled=%d", pendingCnt, cancelledCnt)
		}
	})
}

type txInjectOccupiedConnector struct {
	base      driver.Driver
	dsn       string
	onBeginTx func(driver.Conn) error
}

func (c *txInjectOccupiedConnector) Driver() driver.Driver { return c.base }
func (c *txInjectOccupiedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &txInjectOccupiedConn{Conn: conn, onBeginTx: c.onBeginTx}, nil
}

type txInjectOccupiedConn struct {
	driver.Conn
	onBeginTx func(driver.Conn) error
}

func (c *txInjectOccupiedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	if c.onBeginTx != nil {
		if injErr := c.onBeginTx(c.Conn); injErr != nil {
			_ = tx.Rollback()
			return nil, injErr
		}
	}
	return tx, nil
}

type shutdownAfterInsertConnector struct {
	base        driver.Driver
	dsn         string
	remainFails *atomic.Int32
	onCommit    func()
}

func (c *shutdownAfterInsertConnector) Driver() driver.Driver { return c.base }
func (c *shutdownAfterInsertConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &shutdownAfterInsertConn{Conn: conn, remainFails: c.remainFails, onCommit: c.onCommit}, nil
}

type shutdownAfterInsertConn struct {
	driver.Conn
	remainFails *atomic.Int32
	onCommit    func()
	sawInsert   bool
}

func (c *shutdownAfterInsertConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.Conn.(driver.ConnBeginTx).BeginTx(ctx, opts)
	if err != nil {
		return nil, err
	}
	return &shutdownAfterInsertTx{Tx: tx, parent: c}, nil
}

func (c *shutdownAfterInsertConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	u := strings.ToUpper(strings.TrimSpace(query))
	if strings.HasPrefix(u, "INSERT INTO RACER_TASKS") {
		c.sawInsert = true
	}
	if strings.HasPrefix(u, "UPDATE RACER_TASKS") && c.remainFails.Add(-1) >= 0 {
		return nil, errors.New("database is locked (SQLITE_BUSY)")
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, query, args)
}

type shutdownAfterInsertTx struct {
	driver.Tx
	parent *shutdownAfterInsertConn
}

func (tx *shutdownAfterInsertTx) Commit() error {
	err := tx.Tx.Commit()
	if err == nil && tx.parent.sawInsert && tx.parent.onCommit != nil {
		tx.parent.sawInsert = false
		tx.parent.onCommit()
	}
	return err
}

// 主循环解包失败时，提交回执的工作协程已从在途计数中移除。
// 在此等待另一出口首胜取消，精确重现回执已到、尚未处理的时序。
type pendingProxyFailure struct {
	received chan struct{}
	done     <-chan struct{}
	once     sync.Once
}

func (e *pendingProxyFailure) Error() string { return "日本主节点报错" }
func (e *pendingProxyFailure) Unwrap() error {
	e.once.Do(func() {
		close(e.received)
		select {
		case <-e.done:
		case <-time.After(5 * time.Second):
		}
	})
	return &ProxyRouteError{Message: e.Error()}
}

// TestV29FirstWinRoundCancelStopsSpuriousFailoverAndAccurateCancelledPeers 验证 VER-P2-15：
// 路 B 失败与路 A 首胜紧邻到达、roundCancel() 生效后，主循环处理路 B 错误时严禁触发虚假热切与误计 cancelledPeers。
func TestV29FirstWinRoundCancelStopsSpuriousFailoverAndAccurateCancelledPeers(t *testing.T) {
	// 每轮都申请新实例，模拟器不能把已核销端点当作下一次的新回执。
	var newRuntime atomic.Int32
	var backupCalls atomic.Int32
	var jpErrDone chan struct{}
	alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		switch req.CandidateID {
		case "jp-1":
			// 只有主循环收到 B 已完成的回执后才放行 A，避免把分配器返回前的信号误认为自然结束。
			return nil, &pendingProxyFailure{received: jpErrDone, done: ctx.Done()}
		case "jp-2":
			backupCalls.Add(1)
			return nil, colab.ErrNoCapacity
		case "us-1":
			select {
			case <-jpErrDone:
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(5 * time.Second):
				return nil, errors.New("等待主循环接收失败回执超时")
			}
			return &AllocateResult{
				AccountID: req.AccountID, GPUType: "L4-24GB", VRAMTotalGB: 24, VerifiedVRAMGB: 24,
				CUPerHour: 4.82, ColabEndpoint: fmt.Sprintf("ep-us-fast-win-%d", newRuntime.Add(1)), Mode: "live",
			}, nil
		default:
			return nil, colab.ErrNoCapacity
		}
	}}
	regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
		{RegionCode: "JP", RegionLabel: "日本", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "日1"}, {NodeID: "jp-2", NodeName: "日2备胎"}}},
		{RegionCode: "US", RegionLabel: "美国", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美1"}}},
	}}
	env := newRacerTestEnv(t, alloc, regions)
	direct := false
	// 连续运行多轮确认无竞态漏网。
	for i := range 5 {
		jpErrDone = make(chan struct{})
		backupCalls.Store(0)
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: fmt.Sprintf("首胜防虚假热切-%d", i), AccountIDs: []string{"acc-r1"},
			GPUPriority: []string{"L4-24GB"}, MultiRegionEnabled: true, RegionCodes: []string{"JP", "US"},
			IncludeDirectRegion: &direct, RegionProbeConcurrency: 2, MaxAttempts: 1, ExecuteSync: true,
		}, "tester")
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != "succeeded" {
			t.Fatalf("任务应胜出，实际 %s", task.Status)
		}
		if task.CancelledPeersCount != 0 {
			t.Fatalf("路 B 在首胜取消前已自然结束，CancelledPeersCount 应为 0，实际 %d", task.CancelledPeersCount)
		}
		// 清理胜出节点以便下一轮复用账号。
		confirmFixtureWinnerStopped(t, env, task)
		if n := backupCalls.Load(); n != 0 {
			t.Fatalf("胜出后不应发起备选申请，实际 %d", n)
		}
	}
}

// TestV29RacerP2FixesSuite 综合验证 RACER-P2-1、RACER-P2-2、RACER-P2-4 与 RACER-P2-5。
func TestV29RacerP2FixesSuite(t *testing.T) {
	t.Run("RACER-P2-1停止收尾后显式重试不误拦409", func(t *testing.T) {
		gate := make(chan struct{})
		t.Cleanup(func() { close(gate) })
		alloc := &scriptedAllocator{fn: func(ctx context.Context, _ AllocateRequest) (*AllocateResult, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-gate:
				return nil, colab.ErrNoCapacity
			}
		}}
		env := newRacerTestEnv(t, alloc, nil)
		req := StartRacerRequest{
			Name: "同参秒停重开任务", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1,
		}
		t1, err := env.svc.StartTask(t.Context(), req, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := env.svc.StopTask(t.Context(), t1.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		// 停止不会清空其他任务的防抖窗口。显式重试须等旧任务所有回执完成。
		waitRaceDrain(t, env.svc, t1.ID)
		if _, err = env.svc.StartTask(t.Context(), req, "admin"); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("重复点击仍应受短窗保护，实际 %v", err)
		}
		t2, err := env.svc.RetryTask(t.Context(), t1.ID, "admin")
		if err != nil {
			t.Fatalf("收尾后的显式重试被误拦：%v", err)
		}
		if _, err := env.svc.StopTask(t.Context(), t2.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		// 模拟已带「（重试）」后缀且刚结束的任务，3 秒内连续 RetryTask 必须放行。
		waitRaceDrain(t, env.svc, t2.ID)
		r1, err := env.svc.RetryTask(t.Context(), t2.ID, "admin")
		if err != nil {
			t.Fatalf("首次 RetryTask 失败：%v", err)
		}
		if _, err := env.svc.StopTask(t.Context(), r1.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		waitRaceDrain(t, env.svc, r1.ID)
		r2, err := env.svc.RetryTask(t.Context(), r1.ID, "admin")
		if err != nil {
			t.Fatalf("对已带（重试）后缀的已结束任务 3 秒内再次 RetryTask 不应误拦 409，实际 %v", err)
		}
		_, _ = env.svc.StopTask(t.Context(), r2.ID, "admin")
	})

	t.Run("RACER-P2-2区分上游超时与代理故障、非503健康复位、静态回退拨号器驱逐重建", func(t *testing.T) {
		// 子验证 A：已有逐卡回执（证实代理已联通谷歌）后发生 DeadlineExceeded，以及 ErrCLIAllocationTimeout / ErrAuth / RateLimitError 均不误熔断健康代理。
		var callNo atomic.Int32
		var seenCandidates []string
		var mu sync.Mutex
		alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			mu.Lock()
			seenCandidates = append(seenCandidates, req.CandidateID)
			mu.Unlock()
			switch callNo.Add(1) {
			case 1:
				if req.OnAttempt != nil {
					req.OnAttempt(AllocationAttempt{Accelerator: "L4", Position: 1, Total: 2, Outcome: "no_capacity", HTTPStatus: 503})
				}
				return nil, context.DeadlineExceeded
			case 2:
				return nil, colab.ErrCLIAllocationTimeout
			default:
				return nil, colab.ErrAuth
			}
		}}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{{
			RegionCode: "US", RegionLabel: "美国",
			Candidates: []RegionCandidate{
				{NodeID: "us-primary", NodeName: "美国主节点"},
				{NodeID: "us-backup", NodeName: "美国备胎节点"},
			},
		}}}
		env := newRacerTestEnv(t, alloc, regions)
		if _, err := env.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')`); err != nil {
			t.Fatal(err)
		}
		direct := false
		if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "上游超时不误杀代理", AccountIDs: []string{"acc-r1"}, GPUPriority: []string{"L4-24GB", "T4-16GB"},
			MultiRegionEnabled: true, RegionCodes: []string{"US"}, IncludeDirectRegion: &direct,
			RegionProbeConcurrency: 1, MaxAttempts: 3, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "tester"); err != nil {
			t.Fatal(err)
		}
		for i, cid := range seenCandidates {
			if cid != "us-primary" {
				t.Fatalf("第 %d 轮不应因上游超时或业务回执误熔断主代理，轨迹=%v", i+1, seenCandidates)
			}
		}

		// 子验证 B：仅实现 PickRegionDialer 回退路径（未实现 MultiSlotRegionProvider）的代理，熔断驱逐后冷却恢复重新调用 PickRegionDialer 重建并关闭旧连接。
		var nowMu sync.Mutex
		now := time.Date(2026, 12, 14, 12, 0, 0, 0, time.UTC)
		var pickCount, closeCount atomic.Int32
		fallbackProv := &pickOnlyRegionProvider{
			pickFn: func(_ context.Context, code string) (DialFunc, *RegionCandidate, error) {
				pickCount.Add(1)
				dial := func(context.Context, string, string) (net.Conn, error) { return nil, nil }
				return dial, &RegionCandidate{
					NodeID: "fb-" + code, NodeName: "回退节点", RegionCode: code, RegionLabel: code,
					Dial: dial, Close: func() error { closeCount.Add(1); return nil },
				}, nil
			},
		}
		fbAlloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			if req.AttemptIndex == 1 && req.CandidateID == "fb-JP" {
				return nil, &ProxyRouteError{Message: "首次故障触发驱逐"}
			}
			if req.AttemptIndex == 2 && req.CandidateID == "fb-US" {
				nowMu.Lock()
				// 随第一档熔断器基线冷却升级为 90 秒 + 至少跳过 2 轮，推进 95 秒以验证恢复重建。
				now = now.Add(95 * time.Second)
				nowMu.Unlock()
			}
			return nil, colab.ErrNoCapacity
		}}
		env2 := newRacerTestEnv(t, fbAlloc, fallbackProv)
		env2.svc.nowFunc = func() time.Time {
			nowMu.Lock()
			defer nowMu.Unlock()
			return now
		}
		if _, err := env2.store.SQL.Exec(`INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')`); err != nil {
			t.Fatal(err)
		}
		if _, err := env2.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "静态回退驱逐重建", AccountIDs: []string{"acc-r1"},
			MultiRegionEnabled: true, RegionCodes: []string{"JP", "US"}, IncludeDirectRegion: &direct,
			RegionProbeConcurrency: 2, MaxAttempts: 4, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "tester"); err != nil {
			t.Fatal(err)
		}
		// 初始解析 JP+US 各调 1 次（共 2 次），JP 第 1 轮熔断驱逐后跳过第 2/3 轮且冷却 90 秒到期，第 4 轮重新调 PickRegionDialer（共 >= 3 次），且全部关闭零泄漏。
		if pickCount.Load() < 3 {
			t.Fatalf("回退路径代理驱逐后冷却恢复应重新拉取拨号器，pickCount=%d", pickCount.Load())
		}
		if closeCount.Load() != pickCount.Load() {
			t.Fatalf("回退路径新旧拨号器应全部关闭零泄漏，pick=%d close=%d", pickCount.Load(), closeCount.Load())
		}
	})

	t.Run("RACER-P2-4空白与畸形心跳回收、queued列表日志完整、DeleteTask模式隔离", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		now := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
		oldCreated := now.Add(-10 * time.Minute).Format(time.RFC3339)
		freshCreated := now.Add(-1 * time.Minute).Format(time.RFC3339)

		rows := []struct {
			id, status string
			hb         any
			created    string
		}{
			{"blank-hb-stale", "running", "   ", oldCreated},
			{"malformed-hb-stale", "running", "2026-01-01", oldCreated},
			{"malformed-hb-fresh", "running", "not-a-timestamp", freshCreated},
			{"malformed-both", "pending", "bad-hb", "bad-created"},
			{"legacy-null-keep", "running", nil, oldCreated},
			{"legacy-empty-keep", "queued", "", oldCreated},
		}
		for _, r := range rows {
			if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,owner_heartbeat_at,created_at) VALUES(?,?,?,'live',?,?)`,
				r.id, r.id, r.status, r.hb, r.created); err != nil {
				t.Fatal(err)
			}
		}
		if err := env.svc.recoverStaleOwners(ctx, now); err != nil {
			t.Fatal(err)
		}
		want := map[string]string{
			"blank-hb-stale":     "cancelled",
			"malformed-hb-stale": "cancelled",
			"malformed-hb-fresh": "running",
			"malformed-both":     "cancelled",
			"legacy-null-keep":   "running",
			"legacy-empty-keep":  "queued",
		}
		for id, expected := range want {
			var got string
			if err := env.store.Reader().QueryRowContext(ctx, `SELECT status FROM racer_tasks WHERE id=?`, id).Scan(&got); err != nil {
				t.Fatal(err)
			}
			if got != expected {
				t.Errorf("心跳回收任务 %s 状态=%s，期望=%s", id, got, expected)
			}
		}

		// listTasksForMode 对非首位 queued 任务保留完整日志（上限 60 条而非 12 条尾部）。
		fullLogs := make([]RacerLogEntry, 40)
		for i := range fullLogs {
			fullLogs[i] = RacerLogEntry{Seq: int64(i + 1), Type: "probe", Message: fmt.Sprintf("L%d", i+1)}
		}
		fullJSON, _ := json.Marshal(fullLogs)
		tailJSON, _ := json.Marshal(fullLogs[len(fullLogs)-12:])
		if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,created_at,logs_json,logs_tail_json) VALUES
			('sim-top','顶部结束','succeeded','simulation','2026-12-14T16:00:00Z',?,?),
			('sim-queued','排队中','queued','simulation','2026-12-14T15:00:00Z',?,?)`,
			string(fullJSON), string(tailJSON), string(fullJSON), string(tailJSON)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','')`); err != nil {
			t.Fatal(err)
		}
		items, err := env.svc.ListTasks(ctx, 10)
		if err != nil {
			t.Fatal(err)
		}
		foundQueued := false
		for _, it := range items {
			if it.ID == "sim-queued" {
				foundQueued = true
				if len(it.Logs) != 40 {
					t.Fatalf("listTasksForMode 对 queued 任务应读取完整 logs_json（40 条），实际 %d 条", len(it.Logs))
				}
			}
		}
		if !foundQueued {
			t.Fatal("未在列表结果中找到 sim-queued 任务")
		}

		// DeleteTask 在 simulation 模式下绝不能删除 live 模式的历史任务。
		if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,created_at) VALUES('live-done-protected','实机历史','succeeded','live','2026-12-14T14:00:00Z')`); err != nil {
			t.Fatal(err)
		}
		if err := env.svc.DeleteTask(ctx, "live-done-protected", "admin"); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("跨模式删除实机历史任务应返回 ErrTaskConflict，实际 %v", err)
		}
		if _, err := env.svc.GetTask(ctx, "live-done-protected"); err != nil {
			t.Fatalf("被拦截的跨模式实机历史任务应仍存在：%v", err)
		}
	})

	t.Run("RACER-P2-5合并已扫描节点同步更新新令牌过期时间且不抹除既有锁备注区域及动态模式", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		nowISO := core.UTCNowISO()
		const existingID = "node-scan-p25"
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (
				id, name, note, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
				lock_holder, locked_at, allocated_region, endpoint_url, colab_endpoint, proxy_url,
				proxy_token_encrypted, proxy_token_expires_at, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES (
				?, '旧扫描节点', '管理员备注', 'colab', 'acc-r1', 'L4-24GB', 24, 4.82, 'running',
				'existing-holder', '2026-12-14T00:00:00Z', '🇯🇵 日本', 'https://old-ep.invalid', 'm-s-p25-merge', 'https://old-proxy.invalid',
				'v2:OLD-ENC-TOKEN', '2026-12-14T01:00:00Z', 'simulation', 0, ?, ?, ?
			)`, existingID, nowISO, nowISO, nowISO); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(id,name,status,mode,owner_id,created_at) VALUES('race-p25','合并任务','running','simulation',?,?)`, env.svc.eventSource, nowISO); err != nil {
			t.Fatal(err)
		}
		winner := &winnerEntry{
			account: candidateAccount{id: "acc-r1", alias: "主力号"},
			res: &AllocateResult{
				PublicV1Beta:        true,
				AccountID:           "acc-r1",
				GPUType:             "L4-24GB",
				VRAMTotalGB:         24,
				VerifiedVRAMGB:      24,
				CUPerHour:           4.82,
				ColabEndpoint:       "m-s-p25-merge",
				ProxyToken:          "FAKE-FRESH-TOKEN-NO-EXPIRY-TEST-ONLY",
				ProxyTokenExpiresAt: "",
				AllocatedRegion:     "",
				Mode:                "simulation",
			},
		}
		gotID, err := env.svc.persistWinnerNode(ctx, "race-p25", winner, StartRacerRequest{Name: "合并任务", AutoLockHolder: ""}, true, 300, nowISO)
		if err != nil {
			t.Fatal(err)
		}
		if gotID != existingID {
			t.Fatalf("应按动态 mode='simulation' 复用已扫描节点 %s，实际新建 %s", existingID, gotID)
		}
		var note, holder, lockedAt, region, encTok, expAt string
		if err := env.store.Reader().QueryRowContext(ctx, `
			SELECT COALESCE(note,''), COALESCE(lock_holder,''), COALESCE(locked_at,''), COALESCE(allocated_region,''),
			       COALESCE(proxy_token_encrypted,''), COALESCE(proxy_token_expires_at,'')
			FROM pool_nodes WHERE id = ?`, existingID).Scan(&note, &holder, &lockedAt, &region, &encTok, &expAt); err != nil {
			t.Fatal(err)
		}
		if encTok == "" || encTok == "v2:OLD-ENC-TOKEN" {
			t.Fatalf("新代理令牌未写入覆盖旧密文：%q", encTok)
		}
		if expAt != "" {
			t.Fatalf("写入新令牌但无过期时间时必须同步清空旧过期时间防止错配，实际残留 %q", expAt)
		}
		if note != "管理员备注" || holder != "existing-holder" || lockedAt != "2026-12-14T00:00:00Z" || region != "🇯🇵 日本" {
			t.Fatalf("空备注/空锁/空区域覆写了既有有效字段：note=%q holder=%q lockedAt=%q region=%q", note, holder, lockedAt, region)
		}
	})
}

type pickOnlyRegionProvider struct {
	pickFn func(ctx context.Context, code string) (DialFunc, *RegionCandidate, error)
}

func (p *pickOnlyRegionProvider) PickRegionDialer(ctx context.Context, regionCode string) (DialFunc, *RegionCandidate, error) {
	return p.pickFn(ctx, regionCode)
}
