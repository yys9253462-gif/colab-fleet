// 本文件针对 v2.2.27 审计修复项（P1-12/P1-26/P1-29 及 SSE/心跳回收 P2 项）提供真实行为单元测试。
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

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestV27PersistWinnerEncryptFailureReleasesAndDoesNotAdmitEmptyToken 验证代理令牌加密失败不得静默吞错入库空令牌，必须释放云端运行时并标记任务失败。
func TestV27PersistWinnerEncryptFailureReleasesAndDoesNotAdmitEmptyToken(t *testing.T) {
	alloc := &scriptedAllocator{
		fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			return &AllocateResult{
				PublicV1Beta:        true,
				AccountID:           req.AccountID,
				GPUType:             "L4-24GB",
				VRAMTotalGB:         24,
				VerifiedVRAMGB:      24,
				CUPerHour:           4.82,
				EndpointURL:         "https://enc-fail.invalid",
				ColabEndpoint:       "m-s-enc-fail",
				ProxyURL:            "https://proxy.enc-fail.invalid",
				ProxyToken:          "FAKE-PROXY-TOKEN-TEST-ONLY",
				ProxyTokenExpiresAt: "2026-12-31T23:59:59Z",
				Mode:                string(core.ModeLive),
			}, nil
		},
	}
	env := newRacerTestEnv(t, alloc, nil)
	env.svc.encryptTokenFn = func(string) (string, error) {
		return "", errors.New("模拟保险箱加密故障")
	}

	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
		Name:            "加密失败防吞错测试",
		AccountIDs:      []string{"acc-r1"},
		GPUPriority:     []string{"L4-24GB"},
		MaxAttempts:     1,
		IntervalSeconds: 0.05,
		ExecuteSync:     true,
	}, "tester")
	if err != nil {
		t.Fatalf("启动任务失败: %v", err)
	}
	if task.Status != "failed" {
		t.Fatalf("加密失败后任务必须落库为 failed，实际为 %s", task.Status)
	}
	rel := alloc.releasedSnapshot()
	if len(rel) != 1 || rel[0].ColabEndpoint != "m-s-enc-fail" {
		t.Fatalf("加密失败后必须安全释放云端运行时 1 次，实际释放 %+v", rel)
	}
	var nodeCount int
	if err := env.store.Reader().QueryRowContext(t.Context(), `SELECT COUNT(1) FROM pool_nodes WHERE colab_endpoint = 'm-s-enc-fail'`).Scan(&nodeCount); err != nil {
		t.Fatal(err)
	}
	if nodeCount != 0 {
		t.Fatalf("加密失败后绝不得入库空令牌节点，实际查到 %d 条", nodeCount)
	}
}

// TestV27PersistWinnerMergePreservesExistingTokenAndUpdatesKernelID 验证合并已扫描节点时若新令牌为空不覆写既有有效令牌，同时补更新 jupyter_kernel_id。
func TestV27PersistWinnerMergePreservesExistingTokenAndUpdatesKernelID(t *testing.T) {
	alloc := &scriptedAllocator{
		fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			return &AllocateResult{
				ManagedCLI:      true,
				AccountID:       req.AccountID,
				GPUType:         "A100-80GB",
				VRAMTotalGB:     80,
				VerifiedVRAMGB:  80,
				CUPerHour:       13.08,
				EndpointURL:     "",
				ColabEndpoint:   "m-s-merge-keep-token",
				ProxyURL:        "",
				ProxyToken:      "",
				JupyterKernelID: "kernel-fresh-8899",
				CLISessionName:  "cli-sess-new",
				Mode:            string(core.ModeLive),
			}, nil
		},
	}
	env := newRacerTestEnv(t, alloc, nil)
	ctx := t.Context()
	nowISO := core.UTCNowISO()
	const (
		existingNodeID  = "node-prescanned-1"
		existingURL     = "https://existing-endpoint.invalid"
		existingProxy   = "https://existing-proxy.invalid"
		existingEnc     = "v2:FAKE-EXISTING-CIPHERTEXT-TEST-ONLY"
		existingExpires = "2026-12-30T12:00:00Z"
	)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			endpoint_url, colab_endpoint, proxy_url, proxy_token_encrypted, proxy_token_expires_at,
			jupyter_kernel_id, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (?, '巡检先纳管节点', 'colab', 'acc-r1', 'A100-40GB', 40, 13.08, 'running',
		          ?, 'm-s-merge-keep-token', ?, ?, ?, '', 'live', 0, ?, ?, ?)`,
		existingNodeID, existingURL, existingProxy, existingEnc, existingExpires, nowISO, nowISO, nowISO,
	); err != nil {
		t.Fatalf("预置已扫描节点失败: %v", err)
	}
	// 先插入一条已存在任务记录以直接演练 persistWinnerNode 合并分支（跳过占用账号准入拦截）。
	const taskID = "race-merge-test"
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO racer_tasks (id, name, status, mode, owner_id, created_at)
		VALUES (?, '合并测试', 'running', 'live', ?, ?)`, taskID, env.svc.eventSource, nowISO,
	); err != nil {
		t.Fatal(err)
	}
	res, _ := alloc.Allocate(ctx, AllocateRequest{AccountID: "acc-r1"})
	winner := &winnerEntry{
		account: candidateAccount{id: "acc-r1", alias: "主力号"},
		res:     res,
	}
	nodeID, err := env.svc.persistWinnerNode(ctx, taskID, winner, StartRacerRequest{Name: "合并测试"}, true, 300, nowISO)
	if err != nil {
		t.Fatalf("合并胜出节点失败: %v", err)
	}
	if nodeID != existingNodeID {
		t.Fatalf("应复用已扫描节点 %s，实际返回 %s", existingNodeID, nodeID)
	}

	var (
		gotEndpoint, gotProxyURL, gotEnc, gotExpires, gotKernel, gotGPU string
		gotVRAM                                                         float64
	)
	if err := env.store.Reader().QueryRowContext(ctx, `
		SELECT endpoint_url, proxy_url, proxy_token_encrypted, proxy_token_expires_at, jupyter_kernel_id, gpu_type, vram_total_gb
		FROM pool_nodes WHERE id = ?`, existingNodeID,
	).Scan(&gotEndpoint, &gotProxyURL, &gotEnc, &gotExpires, &gotKernel, &gotGPU, &gotVRAM); err != nil {
		t.Fatal(err)
	}
	if gotEndpoint != existingURL || gotProxyURL != existingProxy || gotEnc != existingEnc || gotExpires != existingExpires {
		t.Fatalf("既有代理信息被空值覆写：endpoint=%q proxy=%q enc=%q exp=%q", gotEndpoint, gotProxyURL, gotEnc, gotExpires)
	}
	if gotKernel != "kernel-fresh-8899" {
		t.Fatalf("合并已扫描节点未补更新 jupyter_kernel_id，实际=%q", gotKernel)
	}
	if gotGPU != "A100-80GB" || gotVRAM != 80 {
		t.Fatalf("合并已扫描节点未更新实测 A100 规格，实际=%s %.1fGB", gotGPU, gotVRAM)
	}
}

// TestV27TaskFinishedHookCancelsQuicklyOnShutdown 验证 onTaskFinished 扫卡回调接入停机可取消上下文，服务停机时秒级取消不顶满 5 秒等待上限。
func TestV27TaskFinishedHookCancelsQuicklyOnShutdown(t *testing.T) {
	t.Run("带上下文回调收到停机取消信号立即退出", func(t *testing.T) {
		alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
			return nil, errors.New("模拟本轮无卡")
		}}
		env := newRacerTestEnv(t, alloc, nil)
		started := make(chan struct{})
		canceled := make(chan struct{})
		env.svc.SetOnTaskFinishedWithContext(func(ctx context.Context, ids []string) {
			if len(ids) == 1 && ids[0] == "acc-r1" {
				close(started)
			}
			<-ctx.Done()
			close(canceled)
		})

		if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "停机取消测试", AccountIDs: []string{"acc-r1"},
			GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "tester"); err != nil {
			t.Fatal(err)
		}

		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("未触发带上下文的兜底扫卡回调")
		}

		t0 := time.Now()
		env.svc.Shutdown()
		elapsed := time.Since(t0)

		select {
		case <-canceled:
		case <-time.After(time.Second):
			t.Fatal("服务停机后兜底扫卡回调未收到 ctx 取消信号")
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("停机应立即取消扫卡回调而非顶满 5 秒超时，实际耗时 %v", elapsed)
		}
	})

	t.Run("旧签名回调纳入任务等待组监管且遵守停机超时上限", func(t *testing.T) {
		alloc := &scriptedAllocator{fn: func(context.Context, AllocateRequest) (*AllocateResult, error) {
			return nil, errors.New("模拟本轮无卡")
		}}
		env := newRacerTestEnv(t, alloc, nil)
		env.svc.SetShutdownWait(300*time.Millisecond, 0)
		started := make(chan struct{})
		releaseLegacy := make(chan struct{})
		finished := make(chan struct{})
		env.svc.SetOnTaskFinished(func([]string) {
			close(started)
			<-releaseLegacy
			close(finished)
		})

		if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "旧回调停机测试", AccountIDs: []string{"acc-r1"},
			GPUPriority: []string{"T4-16GB"}, MaxAttempts: 1, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "tester"); err != nil {
			t.Fatal(err)
		}
		select {
		case <-started:
		case <-time.After(3 * time.Second):
			t.Fatal("未触发旧签名兜底回调")
		}

		// 在宽限窗口内放行回调，验证 Shutdown 会等待 tasksWG 内回调执行完毕再返回（不泄漏脱离监管的匿名协程）。
		go func() {
			<-env.svc.ShutdownCh()
			time.Sleep(80 * time.Millisecond)
			close(releaseLegacy)
		}()
		t0 := time.Now()
		env.svc.Shutdown()
		elapsed := time.Since(t0)
		select {
		case <-finished:
		default:
			t.Fatal("Shutdown 返回时旧签名回调尚未结束，存在脱离 tasksWG 监管的泄漏风险")
		}
		if elapsed >= 2*time.Second {
			t.Fatalf("旧签名回调已快速完成，停机耗时异常过长：%v", elapsed)
		}
	})
}

// TestV27MultiRegionTrippedSlotCooldownEvictsDialerAndStopsWithoutDirect 验证全挂地区槽位冷却不重置熔断、驱逐坏拨号器缓存并触发无可用代理止损分支。
func TestV27MultiRegionTrippedSlotCooldownEvictsDialerAndStopsWithoutDirect(t *testing.T) {
	t.Run("全挂地区禁用直连时第2轮触发止损并驱逐坏拨号器", func(t *testing.T) {
		var openCount, closeCount, allocCalls atomic.Int32
		dummyDial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("dummy") }
		alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			allocCalls.Add(1)
			return nil, &ProxyRouteError{Message: "503 代理节点离线"}
		}}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{{
			RegionCode:  "JP",
			RegionLabel: "日本",
			Candidates: []RegionCandidate{{
				NodeID:   "jp-broken-1",
				NodeName: "日本坏节点1",
				OpenDialer: func(context.Context) (DialFunc, func() error, error) {
					openCount.Add(1)
					return dummyDial, func() error {
						closeCount.Add(1)
						return nil
					}, nil
				},
			}},
		}}}
		env := newRacerTestEnv(t, alloc, regions)
		if _, err := env.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
			t.Fatal(err)
		}
		direct := false
		task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "全挂地区止损测试",
			AccountIDs:             []string{"acc-r1"},
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"JP"},
			IncludeDirectRegion:    &direct,
			RegionProbeConcurrency: 1,
			MaxAttempts:            4,
			IntervalSeconds:        0.05,
			ExecuteSync:            true,
		}, "tester")
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != "failed" {
			t.Fatalf("全挂地区应失败止损，实际状态 %s", task.Status)
		}
		if allocCalls.Load() != 1 {
			t.Fatalf("全挂地区熔断后不得每轮重置反复死磕，预期仅探测 1 次，实际 %d 次", allocCalls.Load())
		}
		if openCount.Load() != 1 || closeCount.Load() != 1 {
			t.Fatalf("损坏拨号器应在熔断时被驱逐关闭一次，open=%d close=%d", openCount.Load(), closeCount.Load())
		}
		last := task.Logs[len(task.Logs)-1]
		if !strings.Contains(last.Message, "所选地区当前没有可用代理") {
			t.Fatalf("第 2 轮应命中无可用代理止损分支，实际末条日志：%s", last.Message)
		}
	})

	t.Run("冷却期内让出并发槽位且冷却到期后重建拨号器并轮换候选", func(t *testing.T) {
		var mu sync.Mutex
		now := time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)
		getNow := func() time.Time {
			mu.Lock()
			defer mu.Unlock()
			return now
		}
		advance := func(d time.Duration) {
			mu.Lock()
			now = now.Add(d)
			mu.Unlock()
		}

		var jp1Opens, jp1Closes, jp2Opens, jp2Closes atomic.Int32
		var roundSeenMu sync.Mutex
		roundSeen := make(map[int][]string)
		dummyDial := func(context.Context, string, string) (net.Conn, error) { return nil, errors.New("dummy") }

		alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			roundSeenMu.Lock()
			roundSeen[req.AttemptIndex] = append(roundSeen[req.AttemptIndex], req.CandidateID)
			roundSeenMu.Unlock()
			if req.AttemptIndex == 1 && (req.CandidateID == "jp-1" || req.CandidateID == "jp-2") {
				return nil, &ProxyRouteError{Message: "日本线路暂时故障"}
			}
			if req.AttemptIndex == 2 && req.CandidateID == "us-1" {
				// 随第一档熔断器基线升级为 90 秒 + 跳过 2 轮，推进 95 秒，使第 4 轮 JP 冷却到期解封。
				advance(95 * time.Second)
			}
			return nil, errors.New("本轮仅测试调度")
		}}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{
			{
				RegionCode: "JP", RegionLabel: "日本",
				Candidates: []RegionCandidate{
					{
						NodeID: "jp-1", NodeName: "日本1",
						OpenDialer: func(context.Context) (DialFunc, func() error, error) {
							jp1Opens.Add(1)
							return dummyDial, func() error { jp1Closes.Add(1); return nil }, nil
						},
					},
					{
						NodeID: "jp-2", NodeName: "日本2",
						OpenDialer: func(context.Context) (DialFunc, func() error, error) {
							jp2Opens.Add(1)
							return dummyDial, func() error { jp2Closes.Add(1); return nil }, nil
						},
					},
				},
			},
			{
				RegionCode: "US", RegionLabel: "美国",
				Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美国1"}},
			},
		}}
		env := newRacerTestEnv(t, alloc, regions)
		env.svc.nowFunc = getNow
		if _, err := env.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
			t.Fatal(err)
		}
		direct := false
		if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name:                   "冷却让位与重建测试",
			AccountIDs:             []string{"acc-r1"},
			MultiRegionEnabled:     true,
			RegionCodes:            []string{"JP", "US"},
			IncludeDirectRegion:    &direct,
			RegionProbeConcurrency: 2,
			MaxAttempts:            4,
			IntervalSeconds:        0.05,
			ExecuteSync:            true,
		}, "tester"); err != nil {
			t.Fatal(err)
		}

		// 第 2、3 轮 JP 仍在冷却期（最小跳过 2 轮），只应探测健康的 us-1。
		if len(roundSeen[2]) != 1 || roundSeen[2][0] != "us-1" {
			t.Fatalf("冷却期内第 2 轮应跳过全挂 JP 仅探测 us-1，实际=%v", roundSeen[2])
		}
		if len(roundSeen[3]) != 1 || roundSeen[3][0] != "us-1" {
			t.Fatalf("冷却期内第 3 轮应跳过全挂 JP 仅探测 us-1，实际=%v", roundSeen[3])
		}
		// 第 4 轮冷却到期后 JP 恢复参与，且至少有 1 个 JP 节点重新调用了 OpenDialer（证明旧损坏拨号器已被驱逐）。
		hasJPInRound4 := false
		for _, cid := range roundSeen[4] {
			if cid == "jp-1" || cid == "jp-2" {
				hasJPInRound4 = true
			}
		}
		if !hasJPInRound4 {
			t.Fatalf("冷却到期后第 4 轮 JP 应恢复探测，实际=%v", roundSeen[4])
		}
		if jp1Opens.Load()+jp2Opens.Load() < 3 {
			t.Fatalf("熔断驱逐后冷却恢复必须重建新拨号器，实际 jp1Opens=%d jp2Opens=%d", jp1Opens.Load(), jp2Opens.Load())
		}
		if jp1Closes.Load() != jp1Opens.Load() || jp2Closes.Load() != jp2Opens.Load() {
			t.Fatalf("所有动态拨号器必须被完整关闭零泄漏，jp1=%d/%d jp2=%d/%d", jp1Opens.Load(), jp1Closes.Load(), jp2Opens.Load(), jp2Closes.Load())
		}

		// 导出函数 PlanRegionDispatch 在全挂槽位下亦不得重置 trippedNodes。
		tripped := map[string]struct{}{"jp-1": {}, "jp-2": {}}
		targets, _ := PlanRegionDispatch(
			[]candidateAccount{{id: "acc-r1"}},
			[]RegionExitSlot{{RegionCode: "JP", Candidates: []RegionCandidate{{NodeID: "jp-1"}, {NodeID: "jp-2"}}}},
			2, 0, tripped,
		)
		if len(targets) != 0 || len(tripped) != 2 {
			t.Fatalf("PlanRegionDispatch 全挂槽位应返回空且不得清空熔断表，targets=%d tripped=%v", len(targets), tripped)
		}
	})

	t.Run("未触发代理熔断时持续沿用健康最优主代理", func(t *testing.T) {
		var seen []string
		alloc := &scriptedAllocator{fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			seen = append(seen, req.CandidateID)
			return nil, errors.New("谷歌机房分配等待超时，代理通道正常")
		}}
		regions := &fakeMultiRegionProvider{slots: []RegionExitSlot{{
			RegionCode: "US", RegionLabel: "美国",
			Candidates: []RegionCandidate{
				{NodeID: "us-primary", NodeName: "主代理"},
				{NodeID: "us-backup", NodeName: "备胎代理"},
			},
		}}}
		env := newRacerTestEnv(t, alloc, regions)
		if _, err := env.store.SQL.ExecContext(t.Context(), `INSERT INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"','') ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json`); err != nil {
			t.Fatal(err)
		}
		direct := false
		if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "健康主代理不误轮换", AccountIDs: []string{"acc-r1"},
			MultiRegionEnabled: true, RegionCodes: []string{"US"},
			IncludeDirectRegion: &direct, RegionProbeConcurrency: 1,
			MaxAttempts: 2, IntervalSeconds: 0.05, ExecuteSync: true,
		}, "tester"); err != nil {
			t.Fatal(err)
		}
		if len(seen) != 2 || seen[0] != "us-primary" || seen[1] != "us-primary" {
			t.Fatalf("非代理故障时应持续沿用主代理 us-primary，实际轨迹=%v", seen)
		}
	})
}

// pgLockSpyConnector 包装 SQLite 底层驱动并模拟 PostgreSQL 锁语句拦截，用于验证集群事务锁顺序与语法。
type pgLockSpyConnector struct {
	base     driver.Driver
	dsn      string
	mu       *sync.Mutex
	executed *[]string
}

func (c pgLockSpyConnector) Driver() driver.Driver { return c.base }

func (c pgLockSpyConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &pgLockSpyConn{Conn: conn, mu: c.mu, executed: c.executed}, nil
}

type pgLockSpyConn struct {
	driver.Conn
	mu       *sync.Mutex
	executed *[]string
}

func (c *pgLockSpyConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	upper := strings.ToUpper(strings.TrimSpace(query))
	c.mu.Lock()
	*c.executed = append(*c.executed, strings.TrimSpace(query))
	c.mu.Unlock()
	if strings.HasPrefix(upper, "LOCK TABLE") || strings.Contains(upper, "PG_ADVISORY_XACT_LOCK") {
		return driver.RowsAffected(0), nil
	}
	if execer, ok := c.Conn.(driver.ExecerContext); ok {
		return execer.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

func (c *pgLockSpyConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	c.mu.Lock()
	*c.executed = append(*c.executed, strings.TrimSpace(query))
	c.mu.Unlock()
	if queryer, ok := c.Conn.(driver.QueryerContext); ok {
		return queryer.QueryContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

// TestV27StartTaskClusterLockAndTxRecheckCoversQueued 验证 PG 事务级咨询锁、事务内复查并发上限与单账号防重以及 queued 状态覆盖。
func TestV27StartTaskClusterLockAndTxRecheckCoversQueued(t *testing.T) {
	t.Run("queued 状态计入单账号防重与并发上限且允许提交胜出", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		ctx := t.Context()
		nowISO := core.UTCNowISO()
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO racer_tasks (id, name, status, account_ids_json, mode, owner_id, created_at)
			VALUES ('queued-acc-1', '排队任务', 'queued', '["acc-r1"]', 'live', ?, ?)`, env.svc.eventSource, nowISO,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := env.svc.StartTask(ctx, StartRacerRequest{
			Name: "尝试穿透排队账号", AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, ExecuteSync: true,
		}, "tester"); !errors.Is(err, ErrTaskConflict) {
			t.Fatalf("账号存在 queued 任务时必须返回 ErrTaskConflict，实际=%v", err)
		}

		// 验证 commitWinner 覆盖 queued 状态。
		nodeID, err := env.svc.persistWinnerNode(ctx, "queued-acc-1", &winnerEntry{
			account: candidateAccount{id: "acc-r1", alias: "主力号"},
			res: &AllocateResult{
				AccountID: "acc-r1", GPUType: "T4-16GB", VRAMTotalGB: 16, VerifiedVRAMGB: 16,
				CUPerHour: 1.96, ColabEndpoint: "m-s-queued-win", Mode: "live",
			},
		}, StartRacerRequest{Name: "排队任务"}, true, 300, nowISO)
		if err != nil || nodeID == "" {
			t.Fatalf("queued 任务提交胜出失败: nodeID=%q err=%v", nodeID, err)
		}
	})

	t.Run("双独立副本并发同账号启动严格仅放行 1 路", func(t *testing.T) {
		gate := make(chan struct{})
		t.Cleanup(func() { close(gate) })
		alloc := &scriptedAllocator{fn: func(ctx context.Context, _ AllocateRequest) (*AllocateResult, error) {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-gate:
				return nil, errors.New("结束")
			}
		}}
		env := newRacerTestEnv(t, alloc, nil)
		// 构造第二个共享同一底层存储但独立 startMu 的副本实例，模拟集群多副本并发。
		peerSvc := NewService(env.store, env.svc.vault, env.memBus, core.ModeLive, alloc, nil)
		t.Cleanup(func() { peerSvc.Shutdown() })

		svcs := []*Service{env.svc, peerSvc}
		barrier := make(chan struct{})
		var okCnt, conflictCnt atomic.Int32
		var wg sync.WaitGroup
		for i := 0; i < 6; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-barrier
				_, err := svcs[idx%2].StartTask(context.Background(), StartRacerRequest{
					Name:        fmt.Sprintf("跨副本并发-%d", idx),
					AccountIDs:  []string{"acc-r1"},
					MaxAttempts: 1,
				}, "cluster")
				if err == nil {
					okCnt.Add(1)
				} else if errors.Is(err, ErrTaskConflict) {
					conflictCnt.Add(1)
				}
			}(i)
		}
		close(barrier)
		wg.Wait()

		if okCnt.Load() != 1 || conflictCnt.Load() != 5 {
			t.Fatalf("跨副本并发同账号必须严格 1 成功 5 冲突，实际 ok=%d conflict=%d", okCnt.Load(), conflictCnt.Load())
		}
	})

	t.Run("PostgreSQL 方言事务内先锁表再取咨询锁并复查活跃任务", func(t *testing.T) {
		env := newRacerTestEnv(t, nil, nil)
		var spyMu sync.Mutex
		var executed []string
		baseSQL := env.store.SQL
		spyDB := sql.OpenDB(pgLockSpyConnector{base: baseSQL.Driver(), dsn: env.store.DSN, mu: &spyMu, executed: &executed})
		spyDB.SetMaxOpenConns(1)
		t.Cleanup(func() {
			env.store.SQL = baseSQL
			env.store.Dialect = db.DialectSQLite
			_ = spyDB.Close()
		})
		env.store.SQL = spyDB
		env.store.Dialect = db.DialectPostgres

		if _, err := env.svc.StartTask(t.Context(), StartRacerRequest{
			Name: "PG咨询锁验证", AccountIDs: []string{"acc-r1"}, MaxAttempts: 1, ExecuteSync: true,
		}, "tester"); err != nil {
			t.Fatalf("PG 方言启动任务失败: %v", err)
		}

		spyMu.Lock()
		defer spyMu.Unlock()
		lockTableIdx, advLockIdx, recheckIdx, insertIdx := -1, -1, -1, -1
		for i, q := range executed {
			u := strings.ToUpper(q)
			if lockTableIdx < 0 && strings.Contains(u, "LOCK TABLE SYSTEM_SETTINGS") {
				lockTableIdx = i
			}
			if advLockIdx < 0 && strings.Contains(u, "PG_ADVISORY_XACT_LOCK(1852143734, 1)") {
				advLockIdx = i
			}
			if advLockIdx >= 0 && recheckIdx < 0 && strings.Contains(u, "ACCOUNT_IDS_JSON") && strings.Contains(u, "FROM RACER_TASKS") && strings.Contains(u, "'QUEUED'") {
				recheckIdx = i
			}
			if insertIdx < 0 && strings.Contains(u, "INSERT INTO RACER_TASKS") {
				insertIdx = i
			}
		}
		if lockTableIdx < 0 || advLockIdx <= lockTableIdx || recheckIdx <= advLockIdx || insertIdx <= recheckIdx {
			t.Fatalf("PG 事务锁与复查顺序不符：lockTable=%d advLock=%d recheck=%d insert=%d", lockTableIdx, advLockIdx, recheckIdx, insertIdx)
		}
	})
}

// TestV27SSEModeIsolationIDAndSubscribeBeforeReplayDedup 验证 SSE 按运行模式隔离缓冲、下发 id、支持 Last-Event-ID 断点续传与先订阅后回放去重衔接。
func TestV27SSEModeIsolationIDAndSubscribeBeforeReplayDedup(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	MountSSE(env.router, env.svc, env.authSvc)
	ctx := t.Context()

	live1 := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t-live", Message: "实机事件一"})
	sim1 := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "simulation", Type: "probe", TaskID: "t-sim", Message: "演练事件一"})
	live2 := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "winner_locked", TaskID: "t-live", Message: "实机事件二"})

	// 1. 按模式严格隔离并下发标准 SSE id 字段。
	recLive := env.doJSON(t, http.MethodGet, "/api/racer/stream?once=true&mode=live&replay=10", nil, true)
	bodyLive := recLive.Body.String()
	if recLive.Code != http.StatusOK || !strings.Contains(bodyLive, fmt.Sprintf("id: %d\n", live1.Seq)) || !strings.Contains(bodyLive, fmt.Sprintf("id: %d\n", live2.Seq)) {
		t.Fatalf("实机流缺少标准 SSE id 字段：%s", bodyLive)
	}
	if strings.Contains(bodyLive, "演练事件一") || strings.Contains(bodyLive, fmt.Sprintf("id: %d\n", sim1.Seq)) {
		t.Fatalf("实机流串入了演练模式事件：%s", bodyLive)
	}

	// 2. Last-Event-ID 断点续传仅回放大于游标的同模式事件。
	reqResume := httptest.NewRequest(http.MethodGet, "/api/racer/stream?once=true&mode=live&replay=10", nil)
	reqResume.Header.Set("Authorization", "Bearer "+env.token)
	reqResume.Header.Set("Last-Event-ID", fmt.Sprintf("%d", live1.Seq))
	recResume := httptest.NewRecorder()
	env.router.ServeHTTP(recResume, reqResume)
	bodyResume := recResume.Body.String()
	if strings.Contains(bodyResume, "实机事件一") || !strings.Contains(bodyResume, "实机事件二") {
		t.Fatalf("Last-Event-ID 续传结果异常：%s", bodyResume)
	}

	// 3. 长连接先订阅后回放：去重游标拦截重复序号，且实时推送继续严格隔离另一运行模式。
	ts := httptest.NewServer(env.router)
	t.Cleanup(ts.Close)
	streamCtx, cancelStream := context.WithTimeout(ctx, 5*time.Second)
	defer cancelStream()
	httpReq, err := http.NewRequestWithContext(streamCtx, http.MethodGet, ts.URL+"/api/racer/stream?mode=live&replay=10", nil)
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set("Authorization", "Bearer "+env.token)
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("连接 SSE 长连接失败: %v", err)
	}
	defer resp.Body.Close()

	receivedCh := make(chan RacerLogEntry, 16)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		sc := bufio.NewScanner(resp.Body)
		var curEvent string
		for sc.Scan() {
			line := sc.Text()
			if strings.HasPrefix(line, "event: ") {
				curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			} else if strings.HasPrefix(line, "data: ") && curEvent == "racer" {
				var entry RacerLogEntry
				if json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &entry) == nil {
					receivedCh <- entry
				}
			}
		}
	}()

	// 先读取已回放的两条实机事件。
	var got []RacerLogEntry
	for len(got) < 2 {
		select {
		case e := <-receivedCh:
			got = append(got, e)
		case <-time.After(3 * time.Second):
			t.Fatalf("等待初始回放超时，仅收到 %d 条", len(got))
		}
	}

	// 模拟重复序号（旧 Seq）与跨模式实时事件注入总线，紧接着发布新实机事件 live3。
	dupRaw, _ := json.Marshal(live2)
	_ = env.memBus.Publish(ctx, TopicRacerEvents, dupRaw)
	env.svc.publishEvent(ctx, RacerLogEntry{Mode: "simulation", Type: "probe", TaskID: "t-sim", Message: "实时演练串台测试"})
	live3 := env.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", Type: "probe", TaskID: "t-live", Message: "实时实机事件三"})

	select {
	case e := <-receivedCh:
		if e.Seq != live3.Seq || e.Message != "实时实机事件三" {
			t.Fatalf("实时流应去重旧序号并过滤演练事件，直接收到 live3，实际收到 %+v", e)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("等待实时实机事件三超时")
	}
	cancelStream()
	<-readDone
}

// busyRetryConnector 前几次 UPDATE 返回 SQLITE_BUSY 以验证心跳续期与失联回收的写重试闭环。
type busyRetryConnector struct {
	base        driver.Driver
	dsn         string
	remainFails *atomic.Int32
}

func (c busyRetryConnector) Driver() driver.Driver { return c.base }

func (c busyRetryConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.base.Open(c.dsn)
	if err != nil {
		return nil, err
	}
	return &busyRetryConn{Conn: conn, remainFails: c.remainFails}, nil
}

type busyRetryConn struct {
	driver.Conn
	remainFails *atomic.Int32
}

func (c *busyRetryConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "UPDATE RACER_TASKS") {
		if c.remainFails.Add(-1) >= 0 {
			return nil, errors.New("database is locked (SQLITE_BUSY)")
		}
	}
	if execer, ok := c.Conn.(driver.ExecerContext); ok {
		return execer.ExecContext(ctx, query, args)
	}
	return nil, driver.ErrSkip
}

// TestV27OwnerHeartbeatRecoversLegacyNullAndRetriesBusy 验证历史空心跳任务保护、本机任务保护、单条失败不中断遍历与写锁重试。
func TestV27OwnerHeartbeatRecoversLegacyNullAndRetriesBusy(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	env.svc.nowFunc = func() time.Time { return now }

	staleHB := now.Add(-10 * time.Minute).Format(time.RFC3339)
	oldCreated := now.Add(-30 * time.Hour).Format(time.RFC3339)
	recentCreated := now.Add(-1 * time.Hour).Format(time.RFC3339)

	for _, row := range []struct {
		id, status, owner string
		hb                any
		created           string
	}{
		{"stale-hb", "running", "", staleHB, recentCreated},
		{"legacy-null-old", "queued", "", nil, oldCreated},
		{"legacy-empty-fresh", "pending", "", "", recentCreated},
		{"local-owned-null", "running", env.svc.eventSource, nil, oldCreated},
	} {
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO racer_tasks (id, name, status, mode, owner_id, owner_heartbeat_at, created_at)
			VALUES (?, ?, ?, 'live', ?, ?, ?)`,
			row.id, row.id, row.status, row.owner, row.hb, row.created,
		); err != nil {
			t.Fatal(err)
		}
	}
	// 登记 local-owned-null 为本机活跃任务，确认绝不被误回收。
	env.svc.RegisterActiveCancelForTest("local-owned-null", func() {})

	// 挂接前 2 次写报 SQLITE_BUSY 的连接器，验证 recoverStaleOwners 与 touchOwnerHeartbeat 经写重试后成功。
	var remainFails atomic.Int32
	remainFails.Store(2)
	baseSQL := env.store.SQL
	retryDB := sql.OpenDB(busyRetryConnector{base: baseSQL.Driver(), dsn: env.store.DSN, remainFails: &remainFails})
	retryDB.SetMaxOpenConns(1)
	t.Cleanup(func() {
		env.store.SQL = baseSQL
		_ = retryDB.Close()
	})
	env.store.SQL = retryDB

	if err := env.svc.recoverStaleOwners(ctx, now); err != nil {
		t.Fatalf("遇瞬时 SQLITE_BUSY 应通过写重试成功回收，实际报错: %v", err)
	}

	statusOf := func(id string) string {
		t.Helper()
		var st string
		if err := env.store.Reader().QueryRowContext(ctx, `SELECT status FROM racer_tasks WHERE id = ?`, id).Scan(&st); err != nil {
			t.Fatal(err)
		}
		return st
	}
	if statusOf("stale-hb") != "cancelled" {
		t.Fatalf("超时心跳任务未回收，状态=%s", statusOf("stale-hb"))
	}
	if statusOf("legacy-null-old") != "queued" {
		t.Fatalf("不能仅凭创建时间回收旧实例的排队任务，状态=%s", statusOf("legacy-null-old"))
	}
	if statusOf("legacy-empty-fresh") != "pending" {
		t.Fatalf("空心跳任务不应被误回收，状态=%s", statusOf("legacy-empty-fresh"))
	}
	if statusOf("local-owned-null") != "running" {
		t.Fatalf("本机活跃任务不应被回收，状态=%s", statusOf("local-owned-null"))
	}

	// 验证 touchOwnerHeartbeat 遇到瞬时写锁繁忙同样重试成功。
	remainFails.Store(2)
	n, err := env.svc.touchOwnerHeartbeat(ctx, "local-owned-null")
	if err != nil || n != 1 {
		t.Fatalf("心跳续期写重试失败: affected=%d err=%v", n, err)
	}
}
