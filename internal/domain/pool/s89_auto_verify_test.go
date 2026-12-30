// 本文件为未定位云端实例全自动核对（S89）后端专项回归测试：
// 覆盖图 1 在途静默防误报与 v2.2.76 保护、图 2 多区并发 4 条合并与防连坐截止保护、
// 发现真实云端计费卡三路径（自动纳管/精确败方双查停机/无名卡 found_running 人工一键操作）、
// 防假安全双重门禁、邮箱换绑边界、ErrCLIProfileBusy 不计错退避、连续 3 次失败升级 needs_attention 与演练模式零外联。
package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// s89AutoVerifyOperator 实现 ColabRuntimeOperator + inventoryScanner + runtimeAbsenceChecker + PublicIntentVerifier，
// 供 S89 确定性单测完整控制云端清单、官方用量、公开创建意向探查、缺失确认与停机双查。
type s89AutoVerifyOperator struct {
	mu sync.Mutex

	scanCalls        int
	probePublicCalls int
	confirmPubCalls  int
	persistPubCalls  int
	retirePubCalls   int
	releaseCalls     int
	lastReleaseReq   ReleaseRuntimeRequest

	onScanInventory  func(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error)
	onConfirmAbsent  func(ctx context.Context, accountID, endpoint string) (bool, error)
	onProbePublic    func(ctx context.Context, accountID, runtimeID string) (*RemoteAssignment, error)
	onConfirmPubAbs  func(ctx context.Context, accountID, runtimeID string) (bool, error)
	onPersistPublic  func(ctx context.Context, accountID, endpoint, runtimeID string) error
	onRetirePublic   func(ctx context.Context, accountID, endpoint, runtimeID string) error
	onReleaseRuntime func(ctx context.Context, req ReleaseRuntimeRequest) (bool, error)
}

func (o *s89AutoVerifyOperator) ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (bool, error) {
	o.mu.Lock()
	o.releaseCalls++
	o.lastReleaseReq = req
	fn := o.onReleaseRuntime
	o.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return true, nil
}

func (o *s89AutoVerifyOperator) PingKeepAlive(_ context.Context, _ KeepAliveRequest) (KeepAliveResult, error) {
	return KeepAliveResult{Alive: true}, nil
}

func (o *s89AutoVerifyOperator) ScanRemoteAssignments(ctx context.Context, accountID string) ([]RemoteAssignment, error) {
	list, _, err := o.ScanRemoteInventory(ctx, accountID)
	return list, err
}

func (o *s89AutoVerifyOperator) ScanRemoteInventory(ctx context.Context, accountID string) ([]RemoteAssignment, *colab.CCUInfo, error) {
	o.mu.Lock()
	o.scanCalls++
	fn := o.onScanInventory
	o.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID)
	}
	return nil, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
}

func (o *s89AutoVerifyOperator) ConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error) {
	o.mu.Lock()
	fn := o.onConfirmAbsent
	o.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID, endpoint)
	}
	return true, nil
}

func (o *s89AutoVerifyOperator) ProbePublicCreateIntent(ctx context.Context, accountID, runtimeID string) (*RemoteAssignment, error) {
	o.mu.Lock()
	o.probePublicCalls++
	fn := o.onProbePublic
	o.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID, runtimeID)
	}
	return nil, nil
}

func (o *s89AutoVerifyOperator) ConfirmPublicIntentAbsent(ctx context.Context, accountID, runtimeID string) (bool, error) {
	o.mu.Lock()
	o.confirmPubCalls++
	fn := o.onConfirmPubAbs
	o.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID, runtimeID)
	}
	return true, nil
}

func (o *s89AutoVerifyOperator) PersistPublicRuntimeMapping(ctx context.Context, accountID, endpoint, runtimeID string) error {
	o.mu.Lock()
	o.persistPubCalls++
	fn := o.onPersistPublic
	o.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID, endpoint, runtimeID)
	}
	return nil
}

func (o *s89AutoVerifyOperator) RetirePublicRuntimeIntent(ctx context.Context, accountID, endpoint, runtimeID string) error {
	o.mu.Lock()
	o.retirePubCalls++
	fn := o.onRetirePublic
	o.mu.Unlock()
	if fn != nil {
		return fn(ctx, accountID, endpoint, runtimeID)
	}
	return nil
}

func s89SeedAccount(t *testing.T, e *poolTestEnv, accID, alias, email string, now time.Time) {
	t.Helper()
	ts := now.UTC().Format(time.RFC3339)
	if _, err := e.store.SQL.ExecContext(t.Context(), `INSERT OR REPLACE INTO accounts (
		id, alias, email, tier, role, status, cu_balance, cu_total_granted,
		burn_rate_per_hour, created_at, updated_at
	) VALUES (?, ?, ?, 'pro_plus', 'compute', 'active', 100.0, 500.0, 0.0, ?, ?)`,
		accID, alias, email, ts, ts); err != nil {
		t.Fatalf("写入测试账号失败：%v", err)
	}
}

func s89InsertNotice(t *testing.T, e *poolTestEnv, id, taskID string, meta map[string]any, at time.Time) {
	t.Helper()
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(t.Context(), `INSERT INTO audit_logs
		(id,actor,action,resource,status,detail,metadata_json,created_at)
		VALUES(?,'system','racer.winner_unlocated',?,'warning','待核对测试',?,?)`,
		id, taskID, string(raw), at.UTC().Format(time.RFC3339Nano)); err != nil {
		t.Fatalf("写入未定位告警失败：%v", err)
	}
}

func s89FetchPoolBody(t *testing.T, e *poolTestEnv) (winners []UnlocatedWinner, groups []AccountVerificationGroup) {
	t.Helper()
	res := e.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
	if res.Code != http.StatusOK {
		t.Fatalf("GET /api/pool/nodes 失败：HTTP %d %s", res.Code, res.Body.String())
	}
	var body struct {
		UnlocatedWinners   []UnlocatedWinner          `json:"unlocated_winners"`
		CloudVerifications []AccountVerificationGroup `json:"cloud_verifications"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &body); err != nil {
		t.Fatalf("解析显卡池响应失败：%v", err)
	}
	return body.UnlocatedWinners, body.CloudVerifications
}

// TestS89_01_InFlightProtectionAndPublicIntentConvergence 验证测试组 1（图 1 场景防误报与 v2.2.76 保护）：
// 1）账号有活跃 live 抢卡且 pending_create=1（5 分钟内）→ 返回 in_flight，后台核对零外联、零抢先纳管、不误清 pending_create；
// 2）任务结束后若云端已在池 → 自动清零 pending_create 并转 resolved_adopted；
// 3）任务结束后若云端 404 → 未满 120s 或不足 2 次（间隔 >= 30s）绝不误清，达标后自动置 pending_create=0,released=1 并转 resolved_clear。
func TestS89_01_InFlightProtectionAndPublicIntentConvergence(t *testing.T) {
	t.Run("活跃抢卡in_flight零外联且任务结束后在池转resolved_adopted", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-b3"
		email := "b3@example.test"
		rtID := "nexus-87d63056-0001"
		pooledEP := "gpu-g4-s-use5a3-b3"
		s89SeedAccount(t, e, accID, "B3", email, now.Add(-time.Hour))
		ownerHash := core.HashToken(email)

		op := &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{ColabEndpoint: pooledEP, GPUType: "L4", VRAMTotalGB: 24, CUPerHour: 1.79}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.79}, nil
			},
			onProbePublic: func(_ context.Context, _ string, gotRT string) (*RemoteAssignment, error) {
				if gotRT != rtID {
					return nil, nil
				}
				return &RemoteAssignment{ColabEndpoint: pooledEP, GPUType: "L4", VRAMTotalGB: 24, CUPerHour: 1.79}, nil
			},
			onPersistPublic: func(pctx context.Context, aID, ep, rID string) error {
				_, err := e.store.SQL.ExecContext(pctx, `UPDATE colab_public_runtime_links SET endpoint=?, pending_create=0, released=0 WHERE account_id=? AND runtime_id=?`, ep, aID, rID)
				return err
			},
		}
		e.svc.operator = op

		// 写入活跃实机抢卡与 10 秒前的 pending_create=1。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks (id,name,mode,status,account_ids_json,created_at)
			VALUES('race-b3','抢卡中','live','running',?,?)`, `["acc-b3"]`, now.Add(-20*time.Second).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links (account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES(?,?,?,?,0,1,?)`, accID, rtID, rtID, ownerHash, now.Add(-10*time.Second).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		// 1) 活跃抢卡窗内：返回 in_flight，后台核对零外联且不误清 pending_create。
		winners, groups := s89FetchPoolBody(t, e)
		if len(groups) != 1 || groups[0].Status != VerifyStatusInFlight || groups[0].AccountID != accID {
			t.Fatalf("期望 B3 在活跃抢卡期返回 in_flight，实际=%+v", groups)
		}
		if len(winners) != 1 || winners[0].VerifyStatus != VerifyStatusInFlight {
			t.Fatalf("旧字段 unlocated_winners 应透传 verify_status=in_flight，实际=%+v", winners)
		}
		e.svc.RunUnlocatedVerifyTick(ctx)
		if op.scanCalls != 0 || op.probePublicCalls != 0 {
			t.Fatalf("红线 1 违背：活跃抢卡期间严禁外联，实测 scanCalls=%d probePublicCalls=%d", op.scanCalls, op.probePublicCalls)
		}
		var pending int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT pending_create FROM colab_public_runtime_links WHERE runtime_id=?`, rtID).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("红线 1 违背：活跃抢卡期绝不可清零 pending_create，实得=%d err=%v", pending, err)
		}

		// 2) 任务结清且云端卡已在显卡池登记 → 自动核对清零 pending_create 并转 resolved_adopted。
		now = now.Add(25 * time.Second)
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='succeeded', finished_at=? WHERE id='race-b3'`, now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES('node-b3','L4','colab',?,'L4',24,1.79,'running',?,'live',?,?,?)`,
			accID, pooledEP, now.Format(time.RFC3339), now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		group, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil {
			t.Fatalf("RecheckAccountVerification 失败：%v", err)
		}
		if group.Status != VerifyStatusResolvedAdopted {
			t.Fatalf("任务结束后在池实例期望转 resolved_adopted，实际=%+v", group)
		}
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT pending_create FROM colab_public_runtime_links WHERE runtime_id=?`, rtID).Scan(&pending); err != nil || pending != 0 {
			t.Fatalf("在池实例闭环后 pending_create 应清零，实得=%d err=%v", pending, err)
		}
		if op.persistPubCalls != 1 {
			t.Fatalf("期望调用 PersistPublicRuntimeMapping 1 次，实际=%d", op.persistPubCalls)
		}

		// 验证进程重启后（清空内存态）仍能从库内 10 分钟审计恢复绿色回执。
		e.svc.autoVerify = newAutoVerifyManager()
		_, afterRestartGroups := s89FetchPoolBody(t, e)
		if len(afterRestartGroups) != 1 || afterRestartGroups[0].Status != VerifyStatusResolvedAdopted {
			t.Fatalf("重启后应从 audit_logs 恢复 10 分钟已自动核对回执，实际=%+v", afterRestartGroups)
		}
	})

	t.Run("遗留公开意向满120秒且连续2次间隔30秒404后自动退场转resolved_clear", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
		now := t0
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-pci-404"
		email := "pci404@example.test"
		rtID := "nexus-pci-404-0002"
		s89SeedAccount(t, e, accID, "B4", email, t0.Add(-time.Hour))
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links (account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES(?,?,?,?,0,1,?)`, accID, rtID, rtID, core.HashToken(email), t0.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		op := &s89AutoVerifyOperator{
			onProbePublic:   func(_ context.Context, _, _ string) (*RemoteAssignment, error) { return nil, nil },
			onConfirmPubAbs: func(_ context.Context, _, _ string) (bool, error) { return true, nil },
			onRetirePublic: func(rctx context.Context, aID, _, rID string) error {
				_, err := e.store.SQL.ExecContext(rctx, `UPDATE colab_public_runtime_links SET pending_create=0, released=1 WHERE account_id=? AND runtime_id=?`, aID, rID)
				return err
			},
		}
		e.svc.operator = op

		// 第 1 次 404（T+30s）：不足 2 次且未满 120s → 保持 verifying。
		now = t0.Add(30 * time.Second)
		g1, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || g1.Status != VerifyStatusVerifying || g1.ChecksCompleted != 1 || g1.ChecksRequired != 2 {
			t.Fatalf("第 1 次 404 应保持 verifying (1/2)，实际=%+v err=%v", g1, err)
		}

		// 第 2 次 404（T+70s，间隔 40s >= 30s，但距创建仅 70s < 120s）→ 绝不可提前清零！
		now = t0.Add(70 * time.Second)
		g2, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || g2.Status != VerifyStatusVerifying || op.retirePubCalls != 0 {
			t.Fatalf("未满 120 秒宽限窗绝不可清零 pending_create，实际=%+v retireCalls=%d err=%v", g2, op.retirePubCalls, err)
		}

		// 第 3 次 404（T+125s，满 120s 且已有 >= 2 次间隔 >= 30s 的结构化 404）→ 自动退场转 resolved_clear！
		now = t0.Add(125 * time.Second)
		g3, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || g3.Status != VerifyStatusResolvedClear || op.retirePubCalls != 1 {
			t.Fatalf("满 120s 且连续 2 次 404 后应自动退场转 resolved_clear，实际=%+v retireCalls=%d err=%v", g3, op.retirePubCalls, err)
		}
		var pending, released int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT pending_create, released FROM colab_public_runtime_links WHERE runtime_id=?`, rtID).Scan(&pending, &released); err != nil || pending != 0 || released != 1 {
			t.Fatalf("期望 pending_create=0 released=1，实得 pending=%d released=%d err=%v", pending, released, err)
		}
	})
}

// TestS89_02_MultiRegionFourLabelsMergedAndCutoffProtected 验证测试组 2（图 2 场景）：
// 1）同账号同秒 4 条 CLI 会话标签告警合并为 1 组（notice_count=4），每轮只调 1 次 ScanRemoteInventory；
// 2）间隔 < 25s、不足 3 次或未满 90s 绝不提前关警；
// 3）满 90s 且第 3 次完整用量一致后一次性写 4 条 wack-*（actor=system_auto_verify），并清零 accounts.inventory_observation；
// 4）外联期间同账号并发新写第 5 条告警受 noticeBeforeCutoff 保护绝不被连坐误关；
// 5）事件总线 unlocated_verify_requested 秒级唤醒后台协程，演练模式零外联。
func TestS89_02_MultiRegionFourLabelsMergedAndCutoffProtected(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	t0 := time.Date(2026, 12, 29, 11, 0, 0, 0, time.UTC)
	now := t0
	e.svc.SetNowFunc(func() time.Time { return now })

	accID := "acc-a9"
	email := "a9@example.test"
	ownerHash := core.HashToken(email)
	s89SeedAccount(t, e, accID, "A9", email, t0.Add(-time.Hour))

	// 同步预置旧的来源丙库存观测冲突（unlocated=1），验证完整核对后一并清零。
	oldObs := InventoryObservation{Count: 1, Rate: 1.79, ObservedAt: t0.Add(-5 * time.Minute).Format(time.RFC3339), Unlocated: 1}.JSON()
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE accounts SET inventory_observation=? WHERE id=?`, oldObs, accID); err != nil {
		t.Fatal(err)
	}

	// 同秒写入 4 条多区并发中断的 CLI 会话标签型告警。
	for i := 1; i <= 4; i++ {
		s89InsertNotice(t, e, "aud-a9-"+string(rune('0'+i)), "task-a9", map[string]any{
			"account_id":        accID,
			"account_alias":     "A9",
			"endpoint":          "",
			"endpoint_is_label": true,
			"claim_label":       "CLI 会话 nexus-a9-00" + string(rune('0'+i)),
			"cli_session_name":  "nexus-a9-00" + string(rune('0'+i)),
			"mode":              "live",
			"source_type":       "post_winner_recheck",
			"phase":             "post_winner_recheck",
			"auto_verify_hint":  "post_cancel_grace",
			"task_id":           "task-a9",
			"owner":             ownerHash,
		}, t0)
	}

	var injectFifthOnThirdScan atomic.Bool
	op := &s89AutoVerifyOperator{
		onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
			if injectFifthOnThirdScan.Swap(false) {
				// 模拟外联期间（严格晚于冻结 observedAt）同账号并发写入第 5 条新告警！
				s89InsertNotice(t, e, "aud-a9-5", "task-a9-new", map[string]any{
					"account_id":        accID,
					"account_alias":     "A9",
					"endpoint":          "",
					"endpoint_is_label": true,
					"claim_label":       "CLI 会话 nexus-a9-005",
					"cli_session_name":  "nexus-a9-005",
					"mode":              "live",
					"source_type":       "post_winner_recheck",
					"phase":             "post_winner_recheck",
					"owner":             ownerHash,
				}, now.Add(1*time.Second))
			}
			return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
		},
	}
	e.svc.operator = op

	// 1) GET /api/pool/nodes 合并为 1 组且 notice_count = 4。
	_, groups := s89FetchPoolBody(t, e)
	if len(groups) != 1 || groups[0].AccountID != accID || groups[0].NoticeCount != 4 || groups[0].ChecksRequired != 3 {
		t.Fatalf("期望 4 条并发会话合并为 1 组(notice_count=4,checks_required=3)，实际=%+v", groups)
	}

	// 2) T+15s 第 1 轮核对：仅调 1 次 ScanRemoteInventory，进度 1/3，不提前关警。
	now = t0.Add(15 * time.Second)
	g1, err := e.svc.RecheckAccountVerification(ctx, accID)
	if err != nil || g1.Status != VerifyStatusVerifying || g1.ChecksCompleted != 1 || op.scanCalls != 1 {
		t.Fatalf("第 1 轮期望 verifying(1/3) 且 scanCalls=1，实际=%+v scanCalls=%d err=%v", g1, op.scanCalls, err)
	}

	// 3) T+20s（距上次仅 5s < 25s）立即复核：绝不可推进间隔计数！
	now = t0.Add(20 * time.Second)
	gRapid, err := e.svc.RecheckAccountVerification(ctx, accID)
	if err != nil || gRapid.Status != VerifyStatusVerifying || gRapid.ChecksCompleted != 1 {
		t.Fatalf("间隔不足 25 秒的复核不得推进连续计数，实际=%+v err=%v", gRapid, err)
	}

	// 4) T+45s（间隔 30s >= 25s）第 2 轮：进度 2/3，未满 90s 绝不提前关闭。
	now = t0.Add(45 * time.Second)
	g2, err := e.svc.RecheckAccountVerification(ctx, accID)
	if err != nil || g2.Status != VerifyStatusVerifying || g2.ChecksCompleted != 2 {
		t.Fatalf("第 2 轮期望 verifying(2/3)，实际=%+v err=%v", g2, err)
	}
	if s53Acked(t, e, "aud-a9-1") {
		t.Fatal("未满 90 秒且未达 3 次前绝不可提前关闭标签告警")
	}

	// 5) T+95s 第 3 轮（满 90s + 间隔 50s >= 25s），并在外联期间并发新写第 5 条 aud-a9-5：
	// 前 4 条一次性写入 wack-*（actor=system_auto_verify），第 5 条受 noticeBeforeCutoff 保护绝对存活！
	now = t0.Add(95 * time.Second)
	injectFifthOnThirdScan.Store(true)
	g3, err := e.svc.RecheckAccountVerification(ctx, accID)
	if err != nil {
		t.Fatalf("第 3 轮核对失败：%v", err)
	}
	for i := 1; i <= 4; i++ {
		nid := "aud-a9-" + string(rune('0'+i))
		var actor string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT actor FROM audit_logs WHERE id=?`, "wack-"+nid).Scan(&actor); err != nil || actor != AutoVerifyActor {
			t.Fatalf("期望 %s 被 system_auto_verify 核销，实得 actor=%q err=%v", nid, actor, err)
		}
	}
	if s53Acked(t, e, "aud-a9-5") {
		t.Fatal("红线 3 违背：外联期间新写的第 5 条告警 aud-a9-5 绝不可被连坐误关！")
	}
	if g3.Status != VerifyStatusVerifying || g3.NoticeCount != 1 {
		t.Fatalf("第 5 条存活时分组应保持 verifying 且仅剩 1 条，实际=%+v", g3)
	}
	// 来源丙 inventory_observation 已被同步清零。
	var rawObs string
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(inventory_observation,'') FROM accounts WHERE id=?`, accID).Scan(&rawObs); err != nil {
		t.Fatal(err)
	}
	if ReadInventoryObservation(rawObs).Unlocated != 0 {
		t.Fatalf("完整一致核对后 accounts.inventory_observation 应自动清零，实得=%s", rawObs)
	}

	// 6) 验证无新增干扰场景下完整 3/3 自动转 resolved_clear，以及事件总线即时唤醒与演练模式零外联。
	now = t0.Add(110 * time.Second)
	_, _ = e.svc.RecheckAccountVerification(ctx, accID) // 1/3 for aud-a9-5
	now = t0.Add(145 * time.Second)
	_, _ = e.svc.RecheckAccountVerification(ctx, accID) // 2/3 for aud-a9-5
	now = t0.Add(190 * time.Second)
	gFinal, err := e.svc.RecheckAccountVerification(ctx, accID)
	if err != nil || gFinal.Status != VerifyStatusResolvedClear {
		t.Fatalf("aud-a9-5 走满 90s+3/3 后期望转 resolved_clear，实际=%+v err=%v", gFinal, err)
	}

	// 验证 StartUnlocatedVerifier 响应事件总线即时唤醒并优雅停机。
	accWake := "acc-wake"
	s89SeedAccount(t, e, accWake, "W1", "w1@example.test", now.Add(-time.Hour))
	s89InsertNotice(t, e, "aud-wake-1", "task-wake", map[string]any{
		"account_id": accWake, "endpoint": "m-s-wake-1", "mode": "live", "owner": core.HashToken("w1@example.test"),
	}, now.Add(-60*time.Second))
	wakeCalled := make(chan struct{}, 4)
	e.svc.operator = &s89AutoVerifyOperator{
		onScanInventory: func(_ context.Context, gotAcc string) ([]RemoteAssignment, *colab.CCUInfo, error) {
			if gotAcc == accWake {
				select {
				case wakeCalled <- struct{}{}:
				default:
				}
			}
			return nil, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
		},
	}
	e.svc.setAutoVerifyConfig(autoVerifyConfig{pollInterval: time.Hour})
	workerCtx, cancel := context.WithCancel(ctx)
	doneCh := make(chan struct{})
	go func() {
		defer close(doneCh)
		e.svc.StartUnlocatedVerifier(workerCtx)
	}()
	e.svc.NotifyUnlocatedVerifyRequested(ctx, []string{accWake}, "unit_test")
	select {
	case <-wakeCalled:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("StartUnlocatedVerifier 未在秒级响应 unlocated_verify_requested 即时唤醒事件")
	}
	cancel()
	select {
	case <-doneCh:
	case <-time.After(2 * time.Second):
		t.Fatal("StartUnlocatedVerifier 未在 ctx 取消后优雅退出")
	}

	// 演练模式零外联校验。
	e.svc.mode = core.ModeSimulation
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT OR REPLACE INTO system_settings(key,value_json,updated_at) VALUES('runtime_mode','"simulation"',?)`, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	simOp := &s89AutoVerifyOperator{}
	e.svc.operator = simOp
	e.svc.RunUnlocatedVerifyTick(ctx)
	if simOp.scanCalls != 0 {
		t.Fatalf("演练模式严禁外联，实得 scanCalls=%d", simOp.scanCalls)
	}
}

// TestS89_03_DiscoveredCloudInstancesThreePaths 验证测试组 3（发现真实云端计费卡三路径）：
// ① 胜卡遗留命中未入池卡 → 自动纳管入池转 resolved_adopted；
// ② 精确命中败方线索且通过业务卡守卫 → 自动双查停机止费转 resolved_stopped；
// ③ 无法百分百证明归属的无名卡 → 严禁盲杀，进入 found_running 并分别验证 /stop-instance 与 /adopt-instance（含活跃抢卡 409 拦截）。
func TestS89_03_DiscoveredCloudInstancesThreePaths(t *testing.T) {
	t.Run("路径1_胜卡遗留命中未入池卡自动纳管入池", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-win-adopt"
		email := "win@example.test"
		ep := "gpu-g4-s-use5a3-win1"
		s89SeedAccount(t, e, accID, "W-Adopt", email, now.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-win-1", "task-win", map[string]any{
			"account_id": accID, "account_alias": "W-Adopt", "endpoint": ep,
			"mode": "live", "owner": core.HashToken(email),
		}, now.Add(-20*time.Second))

		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{ColabEndpoint: ep, GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 1.79}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.79}, nil
			},
		}

		group, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || group.Status != VerifyStatusResolvedAdopted {
			t.Fatalf("胜卡遗留命中未入池卡应自动纳管转 resolved_adopted，实际=%+v err=%v", group, err)
		}
		var nodeCount int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint=? AND status='running'`, accID, ep).Scan(&nodeCount); err != nil || nodeCount != 1 {
			t.Fatalf("期望自动纳管 1 张运行中显卡，实得=%d err=%v", nodeCount, err)
		}
		if !s53Acked(t, e, "aud-win-1") {
			t.Fatal("自动纳管入池后应自动核销胜卡未定位告警")
		}
	})

	t.Run("路径2_精确命中败方线索自动双查停机止费", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 12, 5, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-loser-stop"
		email := "loser@example.test"
		ep := "gpu-g4-s-euwest-loser1"
		sess := "nexus-loser-sess-1"
		s89SeedAccount(t, e, accID, "L-Stop", email, now.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-loser-1", "task-loser", map[string]any{
			"account_id":        accID,
			"account_alias":     "L-Stop",
			"endpoint":          "",
			"endpoint_is_label": true,
			"claim_label":       "CLI 会话 " + sess,
			"cli_session_name":  sess,
			"source_type":       "post_winner_recheck",
			"phase":             "post_winner_recheck",
			"auto_verify_hint":  "release_failed",
			"mode":              "live",
			"owner":             core.HashToken(email),
		}, now.Add(-20*time.Second))

		op := &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{ColabEndpoint: ep, CLISessionName: sess, GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 1.79}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.79}, nil
			},
			onReleaseRuntime: func(_ context.Context, req ReleaseRuntimeRequest) (bool, error) {
				if !req.EnforceDoubleCheck || req.ColabEndpoint != ep || req.CLISessionName != sess {
					t.Errorf("败方停机参数不匹配：%#v", req)
				}
				return true, nil
			},
		}
		e.svc.operator = op

		group, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || group.Status != VerifyStatusResolvedStopped || op.releaseCalls != 1 {
			t.Fatalf("精确命中败方线索应自动双查停机转 resolved_stopped，实际=%+v releaseCalls=%d err=%v", group, op.releaseCalls, err)
		}
		if !s53Acked(t, e, "aud-loser-1") {
			t.Fatal("自动双查停机后应自动核销对应败方告警")
		}
	})

	t.Run("路径2反例_有活跃训练任务的端点严禁自动盲杀", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 12, 7, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-biz-guard"
		email := "biz@example.test"
		ep := "gpu-g4-s-use5a3-biz1"
		s89SeedAccount(t, e, accID, "Biz-Acc", email, now.Add(-time.Hour))
		// 即使存在停机历史节点记录上挂着活跃训练任务，canAutoStopUnmanagedEndpoint 必须拦截自动盲杀！
		ts := now.Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES('node-biz-train','训练卡','colab',?,'A100',80,9.59,'stopped',?,'live',?,?,?)`, accID, ep, ts, ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO training_jobs (id,name,node_id,status,created_at,updated_at,finished_at)
			VALUES('tr-biz-1','训练中','node-biz-train','training',?,?,'')`, ts, ts); err != nil {
			t.Fatal(err)
		}
		s89InsertNotice(t, e, "aud-biz-1", "task-biz", map[string]any{
			"account_id": accID, "endpoint": ep, "source_type": "post_winner_recheck", "auto_verify_hint": "release_failed",
			"mode": "live", "owner": core.HashToken(email),
		}, now.Add(-20*time.Second))

		op := &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{ColabEndpoint: ep, GPUType: "A100-80GB", VRAMTotalGB: 80, CUPerHour: 9.59}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 9.59}, nil
			},
		}
		e.svc.operator = op

		group, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil || op.releaseCalls != 0 || group.Status != VerifyStatusFoundRunning {
			t.Fatalf("红线 6 违背：含活跃训练任务的端点严禁自动停机，期望 releaseCalls=0 且 found_running，实得 status=%s releaseCalls=%d err=%v", group.Status, op.releaseCalls, err)
		}
	})

	t.Run("路径3_无名云端计费卡进found_running并验证一键停机与受保护纳管", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 12, 10, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		// 子例 A：/stop-instance 精确命中端点告警双查停费消警，且绝不连坐关闭同账号无关标签线索。
		accStop := "acc-anon-stop"
		emailStop := "anonstop@example.test"
		epStop := "gpu-g4-s-use5a3-anon1"
		s89SeedAccount(t, e, accStop, "U-Stop", emailStop, now.Add(-time.Hour))
		// force_delete 真实端点告警会进入 found_running（不自动盲杀），点击 /stop-instance 后精准核销转 resolved_stopped。
		s89InsertNotice(t, e, "aud-anon-stop", "task-anon-1", map[string]any{
			"account_id": accStop, "account_alias": "U-Stop", "endpoint": epStop,
			"source_type": "force_delete", "phase": "pool_force_delete",
			"mode": "live", "owner": core.HashToken(emailStop),
		}, now.Add(-30*time.Second))

		op := &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, gotAcc string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if gotAcc == accStop {
					return []RemoteAssignment{{ColabEndpoint: epStop, CLISessionName: "", GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 1.79}},
						&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.79}, nil
				}
				return []RemoteAssignment{{ColabEndpoint: "gpu-g4-s-jp1-anon2", CLISessionName: "", GPUType: "A100-80GB", VRAMTotalGB: 80, CUPerHour: 9.59}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 9.59}, nil
			},
		}
		e.svc.operator = op

		gFound, err := e.svc.RecheckAccountVerification(ctx, accStop)
		if err != nil || gFound.Status != VerifyStatusFoundRunning || op.releaseCalls != 0 {
			t.Fatalf("无法证明归属的无名卡或强制删卡告警绝不可盲杀，必须进入 found_running，实际=%+v releaseCalls=%d err=%v", gFound, op.releaseCalls, err)
		}
		if len(gFound.DiscoveredInstances) != 1 || gFound.DiscoveredInstances[0].Endpoint != epStop || gFound.DiscoveredInstances[0].CUPerHour != 1.79 || gFound.DiscoveredInstances[0].Region == "" {
			t.Fatalf("found_running 应展示真实端点、燃速与地区，实际=%+v", gFound.DiscoveredInstances)
		}

		resStop := e.doJSON(t, http.MethodPost, "/api/pool/cloud-verifications/"+accStop+"/stop-instance", CloudVerifyStopInstanceRequest{
			Endpoint: epStop,
		}, true)
		if resStop.Code != http.StatusOK {
			t.Fatalf("一键停机止费接口失败：HTTP %d %s", resStop.Code, resStop.Body.String())
		}
		var stopOut CloudVerifyStopInstanceResult
		if err := json.Unmarshal(resStop.Body.Bytes(), &stopOut); err != nil || !stopOut.OK || !stopOut.VerifiedStopped || stopOut.Group.Status != VerifyStatusResolvedStopped {
			t.Fatalf("一键停机止费回执不符：%s err=%v", resStop.Body.String(), err)
		}
		if op.releaseCalls != 1 || !op.lastReleaseReq.EnforceDoubleCheck || !s53Acked(t, e, "aud-anon-stop") {
			t.Fatalf("一键停机止费应执行双查并精确消警，releaseCalls=%d acked=%v", op.releaseCalls, s53Acked(t, e, "aud-anon-stop"))
		}

		// 子例 B：/adopt-instance 受 AccountHasActiveLiveRaceInTx 保护，非抢卡窗成功纳管并精准消警。
		accAdopt := "acc-anon-adopt"
		emailAdopt := "anonadopt@example.test"
		epAdopt := "gpu-g4-s-jp1-anon2"
		s89SeedAccount(t, e, accAdopt, "U-Adopt", emailAdopt, now.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-anon-adopt", "task-anon-2", map[string]any{
			"account_id": accAdopt, "account_alias": "U-Adopt", "endpoint": epAdopt,
			"source_type": "force_delete", "phase": "pool_force_delete",
			"mode": "live", "owner": core.HashToken(emailAdopt),
		}, now.Add(-30*time.Second))

		gFoundAdopt, err := e.svc.RecheckAccountVerification(ctx, accAdopt)
		if err != nil || gFoundAdopt.Status != VerifyStatusFoundRunning {
			t.Fatalf("期望进入 found_running，实际=%+v err=%v", gFoundAdopt, err)
		}
		// 注入活跃抢卡任务 → /adopt-instance 必须被 AccountHasActiveLiveRaceInTx 拦截返回 409！
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks (id,name,mode,status,account_ids_json,created_at)
			VALUES('race-block-adopt','抢卡保护','live','running',?,?)`, `["acc-anon-adopt"]`, now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		resBlocked := e.doJSON(t, http.MethodPost, "/api/pool/cloud-verifications/"+accAdopt+"/adopt-instance", CloudVerifyAdoptInstanceRequest{
			Endpoint: epAdopt,
		}, true)
		if resBlocked.Code != http.StatusConflict {
			t.Fatalf("红线 1 违背：活跃抢卡期调用 /adopt-instance 必须返回 409 拦截，实际 HTTP %d %s", resBlocked.Code, resBlocked.Body.String())
		}
		// 结清抢卡后再次调用 → 成功纳管进显卡池并消警转 resolved_adopted！
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='cancelled', finished_at=? WHERE id='race-block-adopt'`, now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		resAdopted := e.doJSON(t, http.MethodPost, "/api/pool/cloud-verifications/"+accAdopt+"/adopt-instance", CloudVerifyAdoptInstanceRequest{
			Endpoint: epAdopt,
		}, true)
		if resAdopted.Code != http.StatusOK {
			t.Fatalf("非抢卡窗调用 /adopt-instance 失败：HTTP %d %s", resAdopted.Code, resAdopted.Body.String())
		}
		var adoptOut CloudVerifyAdoptInstanceResult
		if err := json.Unmarshal(resAdopted.Body.Bytes(), &adoptOut); err != nil || !adoptOut.OK || adoptOut.NodeID == "" || adoptOut.Group.Status != VerifyStatusResolvedAdopted {
			t.Fatalf("一键纳管回执不符：%s err=%v", resAdopted.Body.String(), err)
		}
		if !s53Acked(t, e, "aud-anon-adopt") {
			t.Fatal("一键纳管后应自动消警")
		}
	})
}

// TestS89_04_AntiFalseSafetyEmailRebindBusyAndBackoffEscalation 验证测试组 4（异常退避与防假安全反向验证）：
// ① 官方用量报未定位缺口（UnlocatedBilling!=nil）或无用量背书 → 严禁关闭标签型告警；
// ② 邮箱换绑后 → 严禁自动关闭换绑前原邮箱告警；
// ③ ErrCLIProfileBusy → 保持 verifying 且错误计数不增长；
// ④ 连续 3 次 401/网络错 → 升级 needs_attention，且 /recheck 可立即重测。
func TestS89_04_AntiFalseSafetyEmailRebindBusyAndBackoffEscalation(t *testing.T) {
	t.Run("官方用量未定位缺口与无用量背书严禁关闭标签告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 29, 13, 0, 0, 0, time.UTC)
		now := t0
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-gap"
		email := "gap@example.test"
		s89SeedAccount(t, e, accID, "Gap-Acc", email, t0.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-gap-1", "task-gap", map[string]any{
			"account_id": accID, "endpoint": "", "endpoint_is_label": true,
			"claim_label": "CLI 会话 nexus-gap-1", "mode": "live", "owner": core.HashToken(email),
		}, t0)

		// 场景 A：官方报告 2 个实例，但清单为空（UnlocatedBilling != nil）。
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 2, ConsumptionRateHourly: 3.58}, nil
			},
		}
		for step := 1; step <= 4; step++ {
			now = t0.Add(time.Duration(step*40) * time.Second)
			_, _ = e.svc.RecheckAccountVerification(ctx, accID)
		}
		if s53Acked(t, e, "aud-gap-1") {
			t.Fatal("红线 5 违背：官方用量报未定位缺口时严禁关闭标签型告警！")
		}

		// 场景 B：无官方用量背书（BalanceUnavailable=true）。
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, &colab.CCUInfo{BalanceUnavailable: true}, nil
			},
		}
		for step := 5; step <= 8; step++ {
			now = t0.Add(time.Duration(step*40) * time.Second)
			_, _ = e.svc.RecheckAccountVerification(ctx, accID)
		}
		if s53Acked(t, e, "aud-gap-1") {
			t.Fatal("红线 5 违背：无完整官方用量背书时严禁关闭标签型告警！")
		}
	})

	t.Run("邮箱换绑后严禁自动关闭换绑前原邮箱告警", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 29, 13, 10, 0, 0, time.UTC)
		now := t0.Add(3 * time.Minute)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-rebind"
		oldEmail := "old@example.test"
		newEmail := "new@example.test"
		s89SeedAccount(t, e, accID, "Rebind-Acc", newEmail, t0.Add(-time.Hour))
		// 写入换绑审计（T0+10s），并在换绑前（T0）分别写入带旧 owner 与无 owner 的两条告警。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO audit_logs (id,actor,action,resource,status,detail,created_at)
			VALUES('aud-rebind-ev','admin','account.registered_email_changed',?,'ok','换绑邮箱',?)`,
			accID, t0.Add(10*time.Second).Format(time.RFC3339Nano)); err != nil {
			t.Fatal(err)
		}
		s89InsertNotice(t, e, "aud-old-owner", "task-rebind", map[string]any{
			"account_id": accID, "endpoint": "m-s-old-ep", "mode": "live", "owner": core.HashToken(oldEmail),
		}, t0)
		s89InsertNotice(t, e, "aud-no-owner-before", "task-rebind", map[string]any{
			"account_id": accID, "endpoint": "", "endpoint_is_label": true, "claim_label": "CLI 会话 nexus-old", "mode": "live",
		}, t0)

		op := &s89AutoVerifyOperator{}
		e.svc.operator = op
		group, err := e.svc.RecheckAccountVerification(ctx, accID)
		if err != nil {
			t.Fatalf("复核异常：%v", err)
		}
		if group.Status != VerifyStatusNeedsAttention {
			t.Fatalf("邮箱换绑前原邮箱告警应升级 needs_attention 且禁止自动关闭，实际=%+v", group)
		}
		if s53Acked(t, e, "aud-old-owner") || s53Acked(t, e, "aud-no-owner-before") {
			t.Fatal("红线 4 违背：邮箱换绑后严禁自动关闭换绑前原邮箱告警！")
		}
	})

	t.Run("ErrCLIProfileBusy不计错与连续3次401升级needs_attention后可立即重测", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 29, 13, 20, 0, 0, time.UTC)
		now := t0
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-err-flow"
		email := "errflow@example.test"
		s89SeedAccount(t, e, accID, "Err-Acc", email, t0.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-err-1", "task-err", map[string]any{
			"account_id": accID, "endpoint": "m-s-err-1", "mode": "live", "owner": core.HashToken(email),
		}, t0.Add(-60*time.Second))

		// 1) 连续遇到 4 次 ErrCLIProfileBusy → 始终保持 verifying，错误计数为 0，不升级 verify_error/needs_attention。
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return nil, nil, colab.ErrCLIProfileBusy
			},
		}
		for i := 0; i < 4; i++ {
			now = now.Add(11 * time.Second)
			g, err := e.svc.RecheckAccountVerification(ctx, accID)
			if err != nil || g.Status != VerifyStatusVerifying || g.VerifyError != "" {
				t.Fatalf("红线 2 违背：ErrCLIProfileBusy 必须保持 verifying 且不计错，实际=%+v err=%v", g, err)
			}
		}

		// 2) 连续 3 次 401 鉴权错误 → 前 2 次 verify_error，第 3 次升级 needs_attention。
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return nil, nil, errors.New("HTTP 401 Unauthorized: token expired")
			},
		}
		g1, _ := e.svc.RecheckAccountVerification(ctx, accID)
		g2, _ := e.svc.RecheckAccountVerification(ctx, accID)
		g3, _ := e.svc.RecheckAccountVerification(ctx, accID)
		if g1.Status != VerifyStatusVerifyError || g2.Status != VerifyStatusVerifyError || g3.Status != VerifyStatusNeedsAttention {
			t.Fatalf("连续 3 次 401 应按 verify_error -> verify_error -> needs_attention 升级，实得 %s -> %s -> %s", g1.Status, g2.Status, g3.Status)
		}

		// 3) 恢复令牌后通过 HTTP /recheck 立即打破退避重测并成功闭环转 resolved_clear！
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
			},
		}
		resRecheck := e.doJSON(t, http.MethodPost, "/api/pool/cloud-verifications/"+accID+"/recheck", nil, true)
		if resRecheck.Code != http.StatusOK {
			t.Fatalf("/recheck 接口失败：HTTP %d %s", resRecheck.Code, resRecheck.Body.String())
		}
		var out AccountVerificationGroup
		if err := json.Unmarshal(resRecheck.Body.Bytes(), &out); err != nil || out.Status != VerifyStatusResolvedClear {
			t.Fatalf("/recheck 应立即打破退避并收敛为 resolved_clear，实得=%s err=%v", resRecheck.Body.String(), err)
		}
		if !s53Acked(t, e, "aud-err-1") {
			t.Fatal("/recheck 确认云端无实例后应自动关闭真实端点告警")
		}
	})
}

type s89NonBlockingOperator struct {
	*s89AutoVerifyOperator
	onTryConfirmAbsent func(ctx context.Context, accountID, endpoint string) (bool, error)
}

func (o *s89NonBlockingOperator) TryConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error) {
	if o.onTryConfirmAbsent != nil {
		return o.onTryConfirmAbsent(ctx, accountID, endpoint)
	}
	return true, nil
}

// TestS89_05_AuditFixesConcurrencyAndRedLines 逐项验证独立审计发现的 1 项 P0、4 项 P1 与 2 项后端 P2 缺陷彻底闭环：
// 1）P0：超并发上限（6 账号 > 上限 3）且中途取消 ctx 时绝不发生 <-sem 死锁，秒级退出；
// 2）P1-2：非阻塞 TryConfirmRuntimeAbsent 遇 ErrCLIProfileBusy 保持 verifying 且不递增错误计数；
// 3）P1-3：标签告警与 pci-* 连续计数中途出现异常/在线/局部扫描错必须立即清零并按退避升级；
// 4）P1-4：一键停机/纳管受分布式锁互斥保护，且绝不因 remainingDiscovered==0 连坐关闭无关标签或错绑无关公开意向；
// 5）P1-5：业务卡守卫覆盖 colab_public_runtime_links 双向映射与人工 lock_holder 锁卡；
// 6）P2-6/7：超 5 分钟活跃抢卡视图收敛 verifying、过期内存态被裁剪、单机单事件仅唤醒 1 次。
func TestS89_05_AuditFixesConcurrencyAndRedLines(t *testing.T) {
	t.Run("P0_超并发上限中途取消上下文零死锁退出", func(t *testing.T) {
		e := newPoolTestEnv(t)
		now := time.Date(2026, 12, 29, 14, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		var started atomic.Int32
		allThreeIn := make(chan struct{})
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(sctx context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if started.Add(1) == 3 {
					close(allThreeIn)
				}
				<-sctx.Done()
				return nil, nil, sctx.Err()
			},
		}

		accIDs := make([]string, 0, 6)
		for i := 1; i <= 6; i++ {
			id := "acc-conc-" + string(rune('0'+i))
			accIDs = append(accIDs, id)
			s89SeedAccount(t, e, id, "C"+string(rune('0'+i)), id+"@example.test", now.Add(-time.Hour))
			s89InsertNotice(t, e, "aud-conc-"+string(rune('0'+i)), "task-conc", map[string]any{
				"account_id": id, "endpoint": "m-s-conc-" + string(rune('0'+i)), "mode": "live",
				"owner": core.HashToken(id + "@example.test"),
			}, now.Add(-60*time.Second))
		}

		runCtx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() {
			defer close(done)
			e.svc.runUnlocatedVerifyAccounts(runCtx, accIDs, true)
		}()

		select {
		case <-allThreeIn:
		case <-time.After(3 * time.Second):
			cancel()
			t.Fatal("前 3 路并发未在预期时间内启动")
		}
		// 让第 4 路进入 select 阻塞等待 sem 槽位，再取消 ctx 触发原死锁路径。
		time.Sleep(30 * time.Millisecond)
		cancel()

		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("P0 死锁复现：超并发上限并取消上下文后 runUnlocatedVerifyAccounts 未退出")
		}
	})

	t.Run("P1_2_非阻塞单端点缺失确认遇ErrCLIProfileBusy不计错", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 14, 5, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-nb-busy"
		email := "nbbusy@example.test"
		s89SeedAccount(t, e, accID, "NB-Busy", email, now.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-nb-1", "task-nb", map[string]any{
			"account_id": accID, "endpoint": "m-s-nb-1", "mode": "live", "owner": core.HashToken(email),
		}, now.Add(-60*time.Second))

		e.svc.operator = &s89NonBlockingOperator{
			s89AutoVerifyOperator: &s89AutoVerifyOperator{
				onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
					return []RemoteAssignment{}, &colab.CCUInfo{BalanceUnavailable: true}, nil
				},
			},
			onTryConfirmAbsent: func(_ context.Context, _, _ string) (bool, error) {
				return false, colab.ErrCLIProfileBusy
			},
		}

		for i := 0; i < 4; i++ {
			now = now.Add(11 * time.Second)
			g, err := e.svc.RecheckAccountVerification(ctx, accID)
			if err != nil || g.Status != VerifyStatusVerifying || g.VerifyError != "" {
				t.Fatalf("TryConfirmRuntimeAbsent 锁忙应保持 verifying 且不计错，实际=%+v err=%v", g, err)
			}
		}
	})

	t.Run("P1_3_连续门禁中途异常清零与局部扫描错退避升级", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 29, 14, 10, 0, 0, time.UTC)
		now := t0
		e.svc.SetNowFunc(func() time.Time { return now })

		// 3a：标签告警 干净 1 次 → 缺官方用量 1 次（必须清零）→ 再干净 2 次（已满 90s）仍严禁关闭！第 3 次连续干净才关闭。
		accLbl := "acc-streak-lbl"
		emailLbl := "streaklbl@example.test"
		s89SeedAccount(t, e, accLbl, "S-Lbl", emailLbl, t0.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-streak-lbl", "task-sl", map[string]any{
			"account_id": accLbl, "endpoint": "", "endpoint_is_label": true,
			"claim_label": "CLI 会话 nexus-sl-1", "cli_session_name": "nexus-sl-1",
			"mode": "live", "owner": core.HashToken(emailLbl),
		}, t0)

		usageOK := true
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if !usageOK {
					return []RemoteAssignment{}, &colab.CCUInfo{BalanceUnavailable: true}, nil
				}
				return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
			},
		}
		now = t0.Add(15 * time.Second)
		_, _ = e.svc.RecheckAccountVerification(ctx, accLbl) // 干净 1
		usageOK = false
		now = t0.Add(45 * time.Second)
		_, _ = e.svc.RecheckAccountVerification(ctx, accLbl) // 缺用量中断 -> 必须清零
		usageOK = true
		now = t0.Add(75 * time.Second)
		_, _ = e.svc.RecheckAccountVerification(ctx, accLbl) // 重新连续干净 1
		now = t0.Add(105 * time.Second)
		gStillOpen, _ := e.svc.RecheckAccountVerification(ctx, accLbl) // 重新连续干净 2（虽已满 90s 但不足连续 3 次！）
		if s53Acked(t, e, "aud-streak-lbl") || gStillOpen.Status != VerifyStatusVerifying {
			t.Fatalf("P1-3 违背：中途缺用量背书后未清零连续计数导致跨异常拼满 3 次误关！status=%s acked=%v", gStillOpen.Status, s53Acked(t, e, "aud-streak-lbl"))
		}
		now = t0.Add(135 * time.Second)
		gClosed, _ := e.svc.RecheckAccountVerification(ctx, accLbl) // 重新连续干净 3 -> 此时才合法关闭
		if !s53Acked(t, e, "aud-streak-lbl") || gClosed.Status != VerifyStatusResolvedClear {
			t.Fatalf("重新连续 3 次干净后应正常关闭，status=%s acked=%v", gClosed.Status, s53Acked(t, e, "aud-streak-lbl"))
		}

		// 3b：公开意向 pci-* 404 1 次 → 探查在线/未确认缺失 1 次（清零）→ 404 1 次（已满 120s）仍严禁退场！
		accPci := "acc-streak-pci"
		emailPci := "streakpci@example.test"
		rtID := "nexus-streak-pci-1"
		s89SeedAccount(t, e, accPci, "S-Pci", emailPci, t0.Add(-time.Hour))
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links (account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES(?,?,?,?,0,1,?)`, accPci, rtID, rtID, core.HashToken(emailPci), t0.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		confirmAbsent := true
		pciOp := &s89AutoVerifyOperator{
			onProbePublic:   func(_ context.Context, _, _ string) (*RemoteAssignment, error) { return nil, nil },
			onConfirmPubAbs: func(_ context.Context, _, _ string) (bool, error) { return confirmAbsent, nil },
			onRetirePublic: func(rctx context.Context, aID, _, rID string) error {
				_, err := e.store.SQL.ExecContext(rctx, `UPDATE colab_public_runtime_links SET pending_create=0, released=1 WHERE account_id=? AND runtime_id=?`, aID, rID)
				return err
			},
		}
		e.svc.operator = pciOp
		now = t0.Add(30 * time.Second)
		_, _ = e.svc.RecheckAccountVerification(ctx, accPci) // 404 第 1 次
		confirmAbsent = false
		now = t0.Add(70 * time.Second)
		_, _ = e.svc.RecheckAccountVerification(ctx, accPci) // 缺失未确认 -> 必须清零
		confirmAbsent = true
		now = t0.Add(130 * time.Second)
		_, _ = e.svc.RecheckAccountVerification(ctx, accPci) // 重新第 1 次 404（已满 120s 但仅连续 1 次）
		if pciOp.retirePubCalls != 0 {
			t.Fatalf("P1-3 违背：pci-* 连续 404 中断后未清零，跨异常拼满 2 次提前退场！retirePubCalls=%d", pciOp.retirePubCalls)
		}
		now = t0.Add(165 * time.Second)
		_, _ = e.svc.RecheckAccountVerification(ctx, accPci) // 重新第 2 次连续 404 -> 合法退场
		if pciOp.retirePubCalls != 1 {
			t.Fatalf("重新连续 2 次 404 后应正常退场，retirePubCalls=%d", pciOp.retirePubCalls)
		}

		// 3c：局部扫描错误（remotes 非 nil 空切片 + scanErr = 401）必须退避并 3 次升级 needs_attention。
		accPartial := "acc-partial-err"
		emailPartial := "partial@example.test"
		s89SeedAccount(t, e, accPartial, "P-Err", emailPartial, t0.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-partial-1", "task-pe", map[string]any{
			"account_id": accPartial, "endpoint": "", "endpoint_is_label": true,
			"claim_label": "CLI 会话 nexus-pe-1", "mode": "live", "owner": core.HashToken(emailPartial),
		}, t0)
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{}, nil, errors.New("HTTP 401 GetCCUInfo failed")
			},
		}
		p1, _ := e.svc.RecheckAccountVerification(ctx, accPartial)
		p2, _ := e.svc.RecheckAccountVerification(ctx, accPartial)
		p3, _ := e.svc.RecheckAccountVerification(ctx, accPartial)
		if p1.Status != VerifyStatusVerifyError || p2.Status != VerifyStatusVerifyError || p3.Status != VerifyStatusNeedsAttention {
			t.Fatalf("P1-3 违背：局部扫描错误被静默吞掉，实得 %s -> %s -> %s", p1.Status, p2.Status, p3.Status)
		}
	})

	t.Run("P1_4_一键停机纳管分布式锁互斥且绝不连坐关闭无关线索或错绑公开意向", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 14, 20, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		accID := "acc-no-collateral"
		email := "nocoll@example.test"
		epAnon := "gpu-g4-s-use5a3-coll1"
		unrelatedRT := "nexus-unrelated-pci"
		s89SeedAccount(t, e, accID, "NoColl", email, now.Add(-time.Hour))
		// 写入 1 条无关标签告警 + 1 条无关公开创建意向。
		s89InsertNotice(t, e, "aud-unrelated-lbl", "task-nc", map[string]any{
			"account_id": accID, "endpoint": "", "endpoint_is_label": true,
			"claim_label": "CLI 会话 nexus-other-99", "cli_session_name": "nexus-other-99",
			"source_type": "post_winner_recheck", "mode": "live", "owner": core.HashToken(email),
		}, now.Add(-20*time.Second))
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links (account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES(?,?,?,?,0,1,?)`, accID, unrelatedRT, unrelatedRT, core.HashToken(email), now.Add(-20*time.Second).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		op := &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, _ string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				return []RemoteAssignment{{ColabEndpoint: epAnon, GPUType: "L4-24GB", VRAMTotalGB: 24, CUPerHour: 1.79}},
					&colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.79}, nil
			},
			onProbePublic: func(_ context.Context, _, _ string) (*RemoteAssignment, error) { return nil, nil },
			onConfirmPubAbs: func(_ context.Context, _, _ string) (bool, error) {
				return false, nil
			},
		}
		e.svc.operator = op
		_, _ = e.svc.RecheckAccountVerification(ctx, accID)

		// 1) 预先抢占账号分布式锁 → /stop-instance 与 /adopt-instance 必须被 409 拦截！
		release, ok, err := e.memBus.TryLock(ctx, "pool:auto_verify:"+accID, 30*time.Second)
		if err != nil || !ok {
			t.Fatalf("测试预加分布式锁失败：ok=%v err=%v", ok, err)
		}
		resBusyStop := e.doJSON(t, http.MethodPost, "/api/pool/cloud-verifications/"+accID+"/stop-instance", CloudVerifyStopInstanceRequest{Endpoint: epAnon}, true)
		resBusyAdopt := e.doJSON(t, http.MethodPost, "/api/pool/cloud-verifications/"+accID+"/adopt-instance", CloudVerifyAdoptInstanceRequest{Endpoint: epAnon}, true)
		release()
		if resBusyStop.Code != http.StatusConflict || resBusyAdopt.Code != http.StatusConflict {
			t.Fatalf("P1-4 违背：持分布式锁期间一键停机/纳管必须返回 409，实得 stop=%d adopt=%d", resBusyStop.Code, resBusyAdopt.Code)
		}

		// 2) 释放锁后调用 /adopt-instance 纳管 epAnon：无关标签告警与无关 pci 绝不可被连坐关闭或错绑！
		resAdopt := e.doJSON(t, http.MethodPost, "/api/pool/cloud-verifications/"+accID+"/adopt-instance", CloudVerifyAdoptInstanceRequest{Endpoint: epAnon}, true)
		if resAdopt.Code != http.StatusOK {
			t.Fatalf("纳管失败：HTTP %d %s", resAdopt.Code, resAdopt.Body.String())
		}
		if s53Acked(t, e, "aud-unrelated-lbl") {
			t.Fatal("P1-4 违背：纳管无名卡后绝不可连坐关闭无关标签告警！")
		}
		if op.persistPubCalls != 0 {
			t.Fatalf("P1-4 违背：绝不可把无关公开意向错绑到本次纳管端点！persistPubCalls=%d", op.persistPubCalls)
		}
		var pending int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT pending_create FROM colab_public_runtime_links WHERE runtime_id=?`, unrelatedRT).Scan(&pending); err != nil || pending != 1 {
			t.Fatalf("无关公开意向 pending_create 应仍为 1，实得=%d err=%v", pending, err)
		}
	})

	t.Run("P1_5_业务卡守卫覆盖公开运行时双向映射与人工锁卡", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 29, 14, 30, 0, 0, time.UTC)
		ts := now.Format(time.RFC3339)

		accID := "acc-guard-pub"
		email := "guardpub@example.test"
		s89SeedAccount(t, e, accID, "GuardPub", email, now.Add(-time.Hour))
		// 1) 在池隧道端点 m-s-pub-tunnel 双向映射到公开运行时 nexus-pub-mapped。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES('node-pub-1','在池公开卡','colab',?,'A100',80,9.59,'running','m-s-pub-tunnel','live',?,?,?)`, accID, ts, ts, ts); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
			(account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES(?,'m-s-pub-tunnel','nexus-pub-mapped',?,0,0,?)`, accID, core.HashToken(email), ts); err != nil {
			t.Fatal(err)
		}
		safeMapped, err := e.svc.canAutoStopUnmanagedEndpoint(ctx, accID, "nexus-pub-mapped")
		if err != nil || safeMapped {
			t.Fatalf("P1-5 违背：公开运行时双向映射命中在池节点时必须拦截停机，safe=%v err=%v", safeMapped, err)
		}

		// 2) 人工独占锁卡（lock_holder != ''）即使状态非 running 也必须拦截。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,lock_holder,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES('node-lock-1','人工锁卡','colab',?,'L4',24,1.79,'stopped','ops-admin','m-s-locked-card','live',?,?,?)`, accID, ts, ts, ts); err != nil {
			t.Fatal(err)
		}
		safeLocked, err := e.svc.canAutoStopUnmanagedEndpoint(ctx, accID, "m-s-locked-card")
		if err != nil || safeLocked {
			t.Fatalf("P1-5 违背：人工锁卡 lock_holder 非空时必须拦截停机，safe=%v err=%v", safeLocked, err)
		}
	})

	t.Run("P2_6与7_超5分钟抢卡收敛verifying、过期内存裁剪与单事件不双唤醒", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		t0 := time.Date(2026, 12, 29, 14, 40, 0, 0, time.UTC)
		now := t0
		e.svc.SetNowFunc(func() time.Time { return now })

		// 6) 超 5 分钟活跃抢卡且内存曾记为 in_flight → 视图必须收敛为 verifying，绝不回弹 in_flight。
		accOld := "acc-old-inflight"
		s89SeedAccount(t, e, accOld, "OldIF", "oldif@example.test", t0.Add(-time.Hour))
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks (id,name,mode,status,account_ids_json,created_at)
			VALUES('race-old','长抢卡','live','running',?,?)`, `["acc-old-inflight"]`, t0.Add(-6*time.Minute).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links (account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES(?,'nexus-old-if','nexus-old-if',?,0,1,?)`, accOld, core.HashToken("oldif@example.test"), t0.Add(-6*time.Minute).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		mgr := e.svc.ensureAutoVerify()
		mgr.mu.Lock()
		st := mgr.getOrCreateLocked(accOld)
		st.status = VerifyStatusInFlight
		mgr.mu.Unlock()
		_, groups := s89FetchPoolBody(t, e)
		if len(groups) != 1 || groups[0].Status != VerifyStatusVerifying {
			t.Fatalf("P2-6 违背：超 5 分钟活跃抢卡应统一收敛 verifying，实得=%+v", groups)
		}

		// 7a) 过期无待核对账号内存态必须被裁剪，防内存泄漏。
		mgr.mu.Lock()
		stale := mgr.getOrCreateLocked("acc-deleted-stale")
		stale.lastVerifiedAt = t0.Add(-20 * time.Minute)
		stale.recentOutcomeAt = t0.Add(-20 * time.Minute)
		mgr.mu.Unlock()
		mgr.pruneStaleStates(now, map[string]bool{accOld: true})
		mgr.mu.Lock()
		_, stillThere := mgr.states["acc-deleted-stale"]
		mgr.mu.Unlock()
		if stillThere {
			t.Fatal("P2-7 违背：超 10 分钟过期账号内存态未被裁剪")
		}

		// 7b) 单机下 StartUnlocatedVerifier 订阅事件总线后，单次 NotifyUnlocatedVerifyRequested 仅触发 1 次扫描，不双唤醒！
		accSingle := "acc-single-wake"
		s89SeedAccount(t, e, accSingle, "SW", "sw@example.test", t0.Add(-time.Hour))
		s89InsertNotice(t, e, "aud-sw-1", "task-sw", map[string]any{
			"account_id": accSingle, "endpoint": "", "endpoint_is_label": true,
			"claim_label": "CLI 会话 nexus-sw-1", "mode": "live", "owner": core.HashToken("sw@example.test"),
		}, t0)
		var singleCalls atomic.Int32
		e.svc.operator = &s89AutoVerifyOperator{
			onScanInventory: func(_ context.Context, gotAcc string) ([]RemoteAssignment, *colab.CCUInfo, error) {
				if gotAcc == accSingle {
					singleCalls.Add(1)
				}
				return []RemoteAssignment{}, &colab.CCUInfo{AssignmentsCount: 0, ConsumptionRateHourly: 0}, nil
			},
		}
		e.svc.setAutoVerifyConfig(autoVerifyConfig{pollInterval: time.Hour})
		wCtx, wCancel := context.WithCancel(ctx)
		wDone := make(chan struct{})
		go func() {
			defer close(wDone)
			e.svc.StartUnlocatedVerifier(wCtx)
		}()
		// 等待初始扫描完成与总线订阅就绪后清零计数，再发 1 次 NotifyUnlocatedVerifyRequested。
		deadline := time.Now().Add(2 * time.Second)
		for !e.svc.ensureAutoVerify().busSubscribed.Load() && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		time.Sleep(80 * time.Millisecond)
		singleCalls.Store(0)

		e.svc.NotifyUnlocatedVerifyRequested(ctx, []string{accSingle}, "single_wake_test")
		time.Sleep(150 * time.Millisecond)
		wCancel()
		<-wDone
		if got := singleCalls.Load(); got != 1 {
			t.Fatalf("P2-7 违背：单机下一次 NotifyUnlocatedVerifyRequested 期望仅触发 1 次扫描，实测=%d", got)
		}
	})
}
