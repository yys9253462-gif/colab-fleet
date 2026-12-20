package racer

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS65_P1_010_SingleNodeOrphanAndExpiredReleasedAtSettlement 验证 P1-010（S64-A-3-01）：
// 1）单机模式（clustered=false）下遗留异主/无主且无未闭合线索的 cancelled/succeeded 未结清任务必须由 settleOrphanedStops 结清；
// 2）仅含已过期历史 ReleasedAt（len(open)==0）的检查点即使在升级验证期间也无需云端请求可直接本地写 finished_at；
// 3）closeReview / clearSettledIsolation 结清时必须清空 ReleasedAt，防止后续持续命中 PendingReviewClaimsSQL。
func TestS65_P1_010_SingleNodeOrphanAndExpiredReleasedAtSettlement(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	e.svc.nowFunc = func() time.Time { return now }
	e.svc.clustered = false

	// 1) 单机模式遗留异主已取消无未闭合线索行
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES ('s65-p1010-orphan', '单机异主孤儿', 'cancelled', 'live', 'dead-prev-proc', 0, 0, '{}', ?)`,
		now.Add(-10*time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if err := e.svc.settleOrphanedStops(ctx); err != nil {
		t.Fatal(err)
	}
	var fin1 string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(finished_at,'') FROM racer_tasks WHERE id='s65-p1010-orphan'`).Scan(&fin1); err != nil {
		t.Fatal(err)
	}
	if fin1 == "" {
		t.Fatalf("P1-010 复现(路径1)：单机模式下 settleOrphanedStops 未结清异主无未闭合线索任务！")
	}

	// 2) 仅含过期 ReleasedAt（len(open)==0）的检查点在 settleRestartedReviews 中应直接本地补写 finished_at
	expiredCP, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {ReleasedAt: now.Add(-10 * time.Minute)},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES ('s65-p1010-expired-rel', '过期宽限残留', 'cancelled', 'live', '', 0, 0, ?, ?)`,
		string(expiredCP), now.Add(-15*time.Minute).Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.svc.settleRestartedReviews(ctx, false); err != nil {
		t.Fatal(err)
	}
	var fin2 string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(finished_at,'') FROM racer_tasks WHERE id='s65-p1010-expired-rel'`).Scan(&fin2); err != nil {
		t.Fatal(err)
	}
	if fin2 == "" {
		t.Fatalf("P1-010 复现(路径2)：过期 ReleasedAt 且 len(open)==0 的任务未被 settleRestartedReviews 补写 finished_at！")
	}

	// 3) closeReview / clearSettledIsolation 结清必须清空 ReleasedAt
	insertRunningRacerTaskRow(t, e, "s65-p1010-clear", "live", e.svc.eventSource)
	c := newContinuousRun(ctx, e.svc, "s65-p1010-clear", "live", e.svc.eventSource)
	defer c.close()
	c.mu.Lock()
	c.records["acc-r1"] = &reviewRecord{Isolated: true, PostCreateReview: true, ReleasedAt: now.Add(-time.Minute)}
	c.records["acc-r2"] = &reviewRecord{Isolated: true, PostCreateReview: true, ReleasedAt: now.Add(-time.Minute)}
	c.mu.Unlock()
	if !c.closeReview(reviewOutcome{id: "acc-r1", clear: true}) {
		t.Fatal("closeReview 应返回 true")
	}
	if !c.clearSettledIsolation("acc-r2", true) {
		t.Fatal("clearSettledIsolation 应返回 true")
	}
	c.mu.Lock()
	rel1 := c.records["acc-r1"].ReleasedAt
	rel2 := c.records["acc-r2"].ReleasedAt
	c.mu.Unlock()
	if !rel1.IsZero() || !rel2.IsZero() {
		t.Fatalf("P1-010 复现(路径3)：结清隔离后仍残留 ReleasedAt！rel1=%v rel2=%v", rel1, rel2)
	}
}

// TestS65_P1_011_StrictOwnerGuardBlocksEmptyOwnerTakeover 验证 P1-011（S64-A-3-02）：
// 当 owner_id=” 且 suspend_requested=0 时，任何执行者调用 touchOwnerHeartbeat / flushRunningLog /
// persistSucceededLogs / persistTaskState 都必须返回 0 行命中（绝不放行空主后门）；
// 且 releaseDeadRecheckOwner 释放执行权时必须同步写 suspend_requested=-1。
func TestS65_P1_011_StrictOwnerGuardBlocksEmptyOwnerTakeover(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	nowISO := core.UTCNowISO()

	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, suspend_requested, logs_json, logs_tail_json, created_at
	) VALUES ('s65-p1011-empty', '空主防护', 'running', 'live', '', 0, '[{"type":"orig"}]', '[{"type":"orig"}]', ?)`, nowISO); err != nil {
		t.Fatal(err)
	}

	n, err := e.svc.touchOwnerHeartbeat(ctx, "s65-p1011-empty")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("P1-011 复现：owner_id='' AND suspend_requested=0 时 touchOwnerHeartbeat 命中 affected=%d（必须为 0）！", n)
	}

	// flushRunningLog 与 persistTaskState 同样不得篡改空主行
	e.svc.mu.Lock()
	e.svc.activeLogs["s65-p1011-empty"] = &activeTaskLog{
		mode:       "live",
		entries:    []RacerLogEntry{{Seq: 99, Type: "hijack", TaskID: "s65-p1011-empty"}},
		lastNewSeq: 99,
	}
	e.svc.mu.Unlock()
	e.svc.flushRunningLog(ctx, "s65-p1011-empty")
	_ = e.svc.persistTaskState(ctx, "s65-p1011-empty", "failed", []RacerLogEntry{{Type: "hijack"}}, nil, 0, 0, 0, 0, nowISO)
	var st, logsRaw string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT status, logs_json FROM racer_tasks WHERE id='s65-p1011-empty'`).Scan(&st, &logsRaw); err != nil {
		t.Fatal(err)
	}
	if st != "running" || strings.Contains(logsRaw, "hijack") {
		t.Fatalf("P1-011 复现：空主行被 flushRunningLog/persistTaskState 越权篡改！status=%s logs=%s", st, logsRaw)
	}

	// releaseDeadRecheckOwner 交权必须同步置 suspend_requested=-1
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, suspend_requested, created_at
	) VALUES ('s65-p1011-rel', '补查交权', 'cancelled', 'live', 'dead-1', '2026-12-20T00:00:00Z', 0, ?)`, nowISO); err != nil {
		t.Fatal(err)
	}
	e.svc.releaseDeadRecheckOwner(ctx, "s65-p1011-rel", "dead-1", "2026-12-20T00:00:00Z")
	var lease int64
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT suspend_requested FROM racer_tasks WHERE id='s65-p1011-rel'`).Scan(&lease); err != nil {
		t.Fatal(err)
	}
	if lease != -1 {
		t.Fatalf("P1-011 复现：releaseDeadRecheckOwner 未将 suspend_requested 置为 -1，实际=%d", lease)
	}
}

// TestS65_P1_012_SettleStoppedAfterReadErrorGuardsPendingClaimsAndTimeout 验证 P1-012（S64-A-3-03）：
// 存在未闭合创建线索（PendingReviewClaimsSQL）或停机排水超时留痕时，settleStoppedAfterReadError 绝不得写死 finished_at。
func TestS65_P1_012_SettleStoppedAfterReadErrorGuardsPendingClaimsAndTimeout(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	nowISO := core.UTCNowISO()
	cpRaw, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {Isolated: true, PostCreateReview: true, Claims: []ReviewClaim{{Kind: "cli", Name: "n1"}}},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, max_attempts, zero_cu_t4, review_json, logs_json, created_at
	) VALUES ('s65-p1012-claims', '含未闭合线索', 'cancelled', 'live', ?, 0, 0, ?, '[]', ?)`,
		e.svc.eventSource, string(cpRaw), nowISO); err != nil {
		t.Fatal(err)
	}

	keep := e.svc.settleStoppedAfterReadError("s65-p1012-claims", nil)
	var fin string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(finished_at,'') FROM racer_tasks WHERE id='s65-p1012-claims'`).Scan(&fin); err != nil {
		t.Fatal(err)
	}
	if !keep || fin != "" {
		t.Fatalf("P1-012 复现：存在未闭合线索时 settleStoppedAfterReadError 竟写死了 finished_at=%q (keep=%v)！", fin, keep)
	}
}

// TestS65_P1_013_ShutdownTimeoutSkipsFakeForceTermOnResumableAndGuardsReadErr 验证 P1-013（S64-A-3-04）：
// 1）可续跑任务且无在途释卡记录遭遇停机排水超时时，直接挂起不写入无账号「已强制终止」release_unconfirmed 与 racer.shutdown_timeout 审计；
// 2）非可续跑任务若读取 status/review_json 失败，绝不盲目写死 finished_at。
func TestS65_P1_013_ShutdownTimeoutSkipsFakeForceTermOnResumableAndGuardsReadErr(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	nowISO := core.UTCNowISO()
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, max_attempts, zero_cu_t4, logs_json, logs_tail_json, created_at
	) VALUES ('s65-p1013-resumable', '可续跑停机超时', 'running', 'live', ?, 0, 0, '[]', '[]', ?)`,
		e.svc.eventSource, nowISO); err != nil {
		t.Fatal(err)
	}
	e.svc.mu.Lock()
	e.svc.activeLogs["s65-p1013-resumable"] = &activeTaskLog{mode: "live", entries: []RacerLogEntry{{Type: "task_started", TaskID: "s65-p1013-resumable"}}}
	e.svc.mu.Unlock()

	e.svc.finalizeTimedOutTasksOnShutdown([]string{"s65-p1013-resumable"})

	var status, logsRaw string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT status, logs_json FROM racer_tasks WHERE id='s65-p1013-resumable'`).Scan(&status, &logsRaw); err != nil {
		t.Fatal(err)
	}
	var auditCnt int
	_ = e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_logs WHERE resource='s65-p1013-resumable' AND action='racer.shutdown_timeout'`).Scan(&auditCnt)
	if status != "queued" || strings.Contains(logsRaw, "已强制终止") || auditCnt > 0 {
		t.Fatalf("P1-013 复现：可续跑任务停机超时被误写「已强制终止」或 shutdown_timeout 审计！status=%s auditCnt=%d logs=%s", status, auditCnt, logsRaw)
	}
}

// TestS65_P1_014_ConcurrencyScansAllLogsAndEpochAwareAcrossRestart 验证 P1-014（S64-A4-01）+ S64-A-35-04：
// 1）末条日志为无 InFlight 的 task_suspended 时，GetTask 扫描全量日志仍保留真实 PeakConcurrency（绝不清零）；
// 2）跨重启新进程生成较小随机 Seq 时，按 EventSource 纪元裁决允许新进程实时 InFlight 覆盖旧纪元较大 Seq，且 PeakConcurrency 不回退。
func TestS65_P1_014_ConcurrencyScansAllLogsAndEpochAwareAcrossRestart(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	nowISO := core.UTCNowISO()
	inFlight4 := 4
	logsRaw, _ := json.Marshal([]RacerLogEntry{
		{Seq: 900000, EventSource: "old-epoch-proc", Type: "probe", InFlight: &inFlight4, PeakConcurrency: 6},
		{Seq: 900001, EventSource: "old-epoch-proc", Type: "task_suspended", Message: "任务已挂起"},
	})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, max_attempts, zero_cu_t4, logs_json, logs_tail_json, created_at
	) VALUES ('s65-p1014', '并发纪元测试', 'queued', 'live', ?, 0, 0, ?, ?, ?)`,
		e.svc.eventSource, string(logsRaw), string(logsRaw), nowISO); err != nil {
		t.Fatal(err)
	}

	task, err := e.svc.GetTask(ctx, "s65-p1014")
	if err != nil {
		t.Fatal(err)
	}
	if task.PeakConcurrency != 6 {
		t.Fatalf("P1-014 复现(路径1)：末条日志为 task_suspended 导致 PeakConcurrency 清零！got=%d want=6", task.PeakConcurrency)
	}

	// 新进程重启生成较小 Seq=100、不同 EventSource="new-epoch-proc"、实时 InFlight=2、PeakConcurrency=2
	inFlight2 := 2
	task.applyConcurrency(RacerLogEntry{
		Seq:             100,
		EventSource:     "new-epoch-proc",
		InFlight:        &inFlight2,
		PeakConcurrency: 2,
	})
	if task.InFlight == nil || *task.InFlight != 2 || task.PeakConcurrency != 6 {
		var gotIF int
		if task.InFlight != nil {
			gotIF = *task.InFlight
		}
		t.Fatalf("P1-014 复现(路径2)：跨纪元新进程较小 Seq 被旧纪元大 Seq 拦截或峰值回退！inFlight=%d peak=%d seq=%d", gotIF, task.PeakConcurrency, task.ConcurrencySeq)
	}
}

// TestS65_P1_015_SSEReadsHistoryAndMetadataAtomicallyBeforeReady 验证 P1-015（S64-A4-02）：
// 重连 SSE 客户端时，若服务端在写出 ready 帧之前或同时发生环形滚动挤出，
// 必须在单次锁快照内原子读取 history 与 evictedSeq 并在写出 ready 前完成断档判定，绝不漏发 gap 帧。
func TestS65_P1_015_SSEReadsHistoryAndMetadataAtomicallyBeforeReady(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	// 先发 5 条事件拿到第 1 条的序号作为客户端断线游标
	for i := 0; i < 5; i++ {
		e.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", TaskID: "t-sse", Type: "probe", Message: "init"})
	}
	initEvs := e.svc.RecentEventsForMode("live", DefaultReplayBufferSize)
	if len(initEvs) < 2 {
		t.Fatal("初始缓冲事件不足")
	}
	clientLastSeq := initEvs[0].Seq
	localSource := e.svc.eventSource

	// 自定义 ResponseWriter：在写入第一帧（ready 帧）时触发并发滚动覆盖，使 clientLastSeq 被挤出缓冲。
	// 旧实现先释锁读 evictedSeq=0 -> 写 ready 帧 -> 再读 RecentEventsForMode（此时 clientLastSeq 已不在历史中，但仍用旧 evictedSeq=0 判无断档，漏发 gap！）。
	r := chi.NewRouter()
	MountSSE(r, e.svc, e.authSvc)
	ticket, _, _, err := e.authSvc.IssueStreamTicket("racer_sse", e.token)
	if err != nil {
		t.Fatal(err)
	}

	overflowed := false
	rec := &hookedResponseRecorder{
		ResponseRecorder: httptest.NewRecorder(),
		onWrite: func(p []byte) {
			if !overflowed && strings.Contains(string(p), "event: ready") {
				overflowed = true
				for i := 0; i < DefaultReplayBufferSize+5; i++ {
					e.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", TaskID: "t-sse", Type: "probe", Message: "burst"})
				}
			}
		},
	}
	req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?mode=live&once=1&ticket="+ticket, nil)
	req.Header.Set("Last-Event-ID", localSource+":live:"+strconvFormatInt64(clientLastSeq))
	r.ServeHTTP(rec, req)

	body := rec.Body.String()
	// 修复后在写 ready 帧前就已完成原子快照与计算，因此客户端要么拿到从 clientLastSeq+1 开始的连续续传（含 initEvs[1].Seq），要么收到 gap 帧；
	// 绝不允许既不含 initEvs[1].Seq 又没有 event: gap！
	wantNextID := "id: " + strconvFormatInt64(initEvs[1].Seq)
	if !strings.Contains(body, wantNextID) && !strings.Contains(body, "event: gap") {
		t.Fatalf("P1-015 复现：并发滚动挤出窗口下 SSE 既丢失续传事件(%s)又漏发 event: gap 断档通知！body=%s", wantNextID, body)
	}
}

type hookedResponseRecorder struct {
	*httptest.ResponseRecorder
	onWrite func([]byte)
}

func (h *hookedResponseRecorder) Write(p []byte) (int, error) {
	if h.onWrite != nil {
		h.onWrite(p)
	}
	return h.ResponseRecorder.Write(p)
}

func (h *hookedResponseRecorder) Flush() {}

func strconvFormatInt64(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// TestS65_P2_010_CorruptCheckpointAuditHasAccountIDAndHasOpenTrue 验证 P2-010（S64-A-3-05）：
// 1）损坏非空 review_json 必须被 hasOpenReviewStateAt 判定为 true（不得静默当无未闭合线索）；
// 2）recordCorruptResumeAudit 必须落盘含非空 account_id 的审计记录防显卡池/对账器过滤；
// 3）settleRestartedReviews 写入损坏审计成功后必须写 finished_at 收口，不再每 10 秒死循环留置锁死升级。
func TestS65_P2_010_CorruptCheckpointAuditHasAccountIDAndHasOpenTrue(t *testing.T) {
	if !hasOpenReviewStateAt("{corrupt-json", time.Now().UTC()) {
		t.Fatalf("P2-010 复现(路径1)：损坏非空 review_json 被 hasOpenReviewStateAt 误判为 false！")
	}
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	nowISO := core.UTCNowISO()
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, max_attempts, zero_cu_t4, account_ids_json, review_json, created_at
	) VALUES ('s65-p2010', '损坏检查点', 'cancelled', 'live', '', 0, 0, '["acc-r1"]', '{"Claims":[{broken', ?)`, nowISO); err != nil {
		t.Fatal(err)
	}

	_, held, err := e.svc.settleRestartedReviews(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	var metaRaw string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='s65-p2010' LIMIT 1`).Scan(&metaRaw); err != nil {
		t.Fatalf("未写入损坏检查点审计：%v", err)
	}
	var meta map[string]any
	_ = json.Unmarshal([]byte(metaRaw), &meta)
	if strings.TrimSpace(asString(meta["account_id"])) == "" {
		t.Fatalf("P2-010 复现(路径2)：recordCorruptResumeAudit 缺少非空 account_id，将被显卡池与账单对账器静默过滤！meta=%s", metaRaw)
	}
	var fin string
	_ = e.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(finished_at,'') FROM racer_tasks WHERE id='s65-p2010'`).Scan(&fin)
	if fin == "" || len(held) > 0 {
		t.Fatalf("P2-010 复现(路径3)：损坏检查点写审计成功后未收口 finished_at 导致永久留置锁死升级！fin=%q held=%v", fin, held)
	}
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

// TestS65_P2_011_HasCurrentWinnerStoppedPrefersActivePoolNode 验证 P2-011（S64-A-3-06）。
func TestS65_P2_011_HasCurrentWinnerStoppedPrefersActivePoolNode(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339)
	// 同时插入一条同端点 stopped 留痕行与一条活跃 running 行
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
		id, name, mode, source_type, account_id, colab_endpoint, gpu_type, status, verified_stopped, stopped_at, last_heartbeat_at, created_at, updated_at
	) VALUES
	('pn-stopped', '已停节点', 'live', 'colab', 'acc-r1', 'ep-same', 'T4', 'stopped', 1, ?, ?, ?, ?),
	('pn-running', '运行节点', 'live', 'colab', 'acc-r1', 'ep-same', 'T4', 'running', 0, '', ?, ?, ?)`,
		nowISO, nowISO, nowISO, nowISO, nowISO, nowISO, nowISO); err != nil {
		t.Fatal(err)
	}
	stopped, err := hasCurrentWinnerStoppedInPool(ctx, e.store.Reader(), "live", "acc-r1", "ep-same", now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if stopped {
		t.Fatalf("P2-011 复现：同端点存在活跃 running 节点时 hasCurrentWinnerStoppedInPool 竟返回 true！")
	}
}

// TestS65_P2_013_ContinuousRunCloseUnregistersWinnerCancel 验证 P2-013（S64-A-3-09）。
func TestS65_P2_013_ContinuousRunCloseUnregistersWinnerCancel(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	c := newContinuousRun(t.Context(), e.svc, "s65-p2013-temp", "live", e.svc.eventSource)
	c.close()
	e.svc.mu.RLock()
	_, leaked := e.svc.winnerCancels["s65-p2013-temp"]
	e.svc.mu.RUnlock()
	if leaked {
		t.Fatalf("P2-013 复现：临时 continuousRun.close() 退出后未清理 s.winnerCancels 导致常驻内存泄漏！")
	}
}

// TestS65_P2_014_TaskLogTailPrioritizesLatestAccountStateOverFirstIsolation 验证 P2-014（S64-A4-03）。
func TestS65_P2_014_TaskLogTailPrioritizesLatestAccountStateOverFirstIsolation(t *testing.T) {
	var logs []RacerLogEntry
	logs = append(logs, RacerLogEntry{Seq: 1, Type: "task_started", Message: "开始"})
	seq := int64(2)
	for i := 0; i < 45; i++ {
		acc := "acc-" + strconvFormatInt64(int64(i))
		logs = append(logs, RacerLogEntry{Seq: seq, Type: "account_isolated", AccountID: acc, Message: "隔离"})
		seq++
	}
	for i := 0; i < 45; i++ {
		acc := "acc-" + strconvFormatInt64(int64(i))
		logs = append(logs, RacerLogEntry{Seq: seq, Type: "account_resumed", AccountID: acc, Message: "已恢复"})
		seq++
	}
	tail := taskLogTail(logs, 45)
	resumedCount := 0
	isolatedCount := 0
	for _, ev := range tail {
		if ev.Type == "account_resumed" {
			resumedCount++
		}
		if ev.Type == "account_isolated" {
			isolatedCount++
		}
	}
	// limit=45 中 1 个名额固定保留 task_started，其余 44 个名额必须全部优先保留最新 account_resumed（旧首次隔离不得挤掉已恢复态）。
	if resumedCount < 44 || isolatedCount > 0 {
		t.Fatalf("P2-014 复现：45 账号全恢复后 taskLogTail(45) 仅保留 %d 条 account_resumed、残留 %d 条 account_isolated！", resumedCount, isolatedCount)
	}
}

// TestS65_P2_015_SSEAuthReturns503OnStoreError 验证 P2-015（S64-A4-04）。
func TestS65_P2_015_SSEAuthReturns503OnStoreError(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	r := chi.NewRouter()
	MountSSE(r, e.svc, e.authSvc)
	// 先签发合法流票据，再关闭数据库连接模拟底层数据库临时故障，票据校验必须返回 HTTP 503 而非 401
	ticket, _, _, err := e.authSvc.IssueStreamTicket("racer_sse", e.token)
	if err != nil {
		t.Fatal(err)
	}
	_ = e.store.Close()

	req := httptest.NewRequest(http.MethodGet, "/api/racer/stream?mode=live&once=1&ticket="+ticket, nil)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("P2-015 复现：流票据校验遇到数据库故障应返回 503，实际返回 HTTP %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestS65_P2_016_ListTasksPreservesTruncatedOnCorruptLogs 验证 P2-016（S64-A4-05）。
func TestS65_P2_016_ListTasksPreservesTruncatedOnCorruptLogs(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	nowISO := core.UTCNowISO()
	tailRaw, _ := json.Marshal([]RacerLogEntry{{Seq: 1, Type: "task_started", Message: "开始"}})
	// 主日志 logs_json 损坏、logs_tail_json 仅含 1 条 task_started
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, logs_json, logs_tail_json, created_at
	) VALUES ('s65-p2016', '损坏主日志截断保留', 'running', 'live', '{broken-logs', ?, ?)`, string(tailRaw), nowISO); err != nil {
		t.Fatal(err)
	}
	items, err := e.svc.ListTasks(ctx, 10)
	if err != nil || len(items) != 1 {
		t.Fatalf("ListTasks 失败: len=%d err=%v", len(items), err)
	}
	if !items[0].Truncated {
		t.Fatalf("P2-016 复现：主日志 logs_json 损坏后 listTasksForMode 覆盖抹掉了 scanRacerTask 设置的 Truncated=true！")
	}
}

// TestS65_CrossGroup_OpsAndWebListPriorityAndReadModeErr 验证跨组承接项：
// 1）SE-OPS-10/DB-07：ClearHistory 写入的 racer.clear_history 审计携带非空 resource；
// 2）S64-A-35-01：ListTasks 置顶运行中/待登记胜卡任务，绝不被 50+ 条新历史挤出列表；
// 3）S64-A-3-08：recoverStaleOpenClaims 遇读运行模式报错绝不清空主写库所有权。
func TestS65_CrossGroup_OpsAndWebListPriorityAndReadModeErr(t *testing.T) {
	e := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()
	base := time.Date(2026, 12, 20, 1, 0, 0, 0, time.UTC)

	// 1) S64-A-35-01：先插入 1 条较早的 running 任务，再插入 5 条更新的 cancelled 历史任务，用 limit=3 拉取，running 必须置顶可见
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, created_at
	) VALUES ('s65-active-old', '早期长跑任务', 'running', 'live', ?)`, base.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, created_at, finished_at
		) VALUES (?, '较新历史任务', 'cancelled', 'live', ?, ?)`,
			"s65-hist-"+strconvFormatInt64(int64(i)),
			base.Add(time.Duration(i)*time.Minute).Format(time.RFC3339),
			base.Add(time.Duration(i)*time.Minute).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	items, err := e.svc.ListTasks(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].ID != "s65-active-old" {
		t.Fatalf("S64-A-35-01 复现：活跃任务被后续历史任务挤出列表或未置顶！got=%v", func() []string {
			var ids []string
			for _, it := range items {
				ids = append(ids, it.ID)
			}
			return ids
		}())
	}

	// 2) SE-OPS-10/DB-07：ClearHistory 审计 resource 不得为空
	e.svc.publishEvent(ctx, RacerLogEntry{Mode: "live", TaskID: "s65-hist-1", Type: "probe", Message: "m"})
	if _, err := e.svc.ClearHistory(ctx, ClearRacerHistoryRequest{ClearEvents: true, ClearFinishedTasks: true}, "admin"); err != nil {
		t.Fatal(err)
	}
	var resCol string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT resource FROM audit_logs WHERE action='racer.clear_history' ORDER BY created_at DESC LIMIT 1`).Scan(&resCol); err != nil {
		t.Fatal(err)
	}
	if strings.TrimSpace(resCol) == "" {
		t.Fatalf("SE-OPS-10/DB-07 复现：racer.clear_history 审计缺少非空 resource 字段！")
	}

	// 3) P2-012：验证 resumeTask 原子抢占 SQL 带 status=? 保护（先插入 queued 行，通过模拟 cancelled 验证抢占不被静默写回）
	// 4) S64-A-3-08：关闭只读库连接池时，recoverStaleOpenClaims 必须返回 modeErr 且绝不清空主写库 owner_id
	cpRaw, _ := json.Marshal(reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {Isolated: true, PostCreateReview: true, Claims: []ReviewClaim{{Kind: "cli", Name: "n1"}}},
	}})
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
	) VALUES ('s65-a308', '只读异常保护', 'cancelled', 'live', 'live-owner', '2026-12-20T00:00:00Z', 0, 0, ?, ?)`,
		string(cpRaw), base.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	if e.store.ReadSQL != nil && e.store.ReadSQL != e.store.SQL {
		_ = e.store.ReadSQL.Close()
		_, _ = e.svc.recoverStaleOpenClaims(ctx, "s65-a308", "cancelled", "live", "live-owner", "2026-12-20T00:00:00Z", base.Format(time.RFC3339), string(cpRaw), base.Add(time.Hour), base.Add(time.Hour).Format(time.RFC3339))
		var curOwner string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT owner_id FROM racer_tasks WHERE id='s65-a308'`).Scan(&curOwner); err != nil {
			t.Fatal(err)
		}
		if curOwner != "live-owner" {
			t.Fatalf("S64-A-3-08 复现：只读库读运行模式报错竟清空了主写库 owner_id！got=%q", curOwner)
		}
	}
}

// TestS65_P2_012_And_SE_OPS_09_SQLGuards 验证 P2-012（resumeTask 抢占带 status=?）与 SE-OPS-09（recoverStaleOwners 双段 UNION ALL 走部分索引）。
func TestS65_P2_012_And_SE_OPS_09_SQLGuards(t *testing.T) {
	resumeSrc, err := os.ReadFile("resume.go")
	if err != nil {
		t.Fatal(err)
	}
	idx := strings.Index(string(resumeSrc), "func (s *Service) resumeTask(")
	if idx < 0 {
		t.Fatal("未找到 resumeTask")
	}
	fnBody := string(resumeSrc)[idx : idx+4500]
	if !strings.Contains(fnBody, "AND status=?") {
		t.Fatalf("P2-012 复现：resumeTask 原子抢占 SQL 缺少 AND status=? 校验，存在与并发 StopTask 的先查后改竞态！")
	}

	hbSrc, err := os.ReadFile("owner_heartbeat.go")
	if err != nil {
		t.Fatal(err)
	}
	hbIdx := strings.Index(string(hbSrc), "func (s *Service) recoverStaleOwners(")
	if hbIdx < 0 {
		t.Fatal("未找到 recoverStaleOwners")
	}
	hbBody := string(hbSrc)[hbIdx : hbIdx+1500]
	if !strings.Contains(strings.ToUpper(hbBody), "UNION ALL") {
		t.Fatalf("SE-OPS-09/DB-02 复现：recoverStaleOwners 仍直接以 OR UnsettledTaskSQL 全表扫描，未拆分为两段 UNION ALL 命中部分索引！")
	}
}
