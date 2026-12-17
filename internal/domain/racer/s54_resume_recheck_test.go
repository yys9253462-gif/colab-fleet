package racer

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

// TestS54P271RestartRecheckCountsInPoolCardAndParsesCreatedAt 验证 P2-71：
// 1. 重启补查遇到已被同步纳管入池的迟到卡时，不释放但必须计入 matched 覆盖数，消除虚假未定位告警；
// 2. 同账号两条线索 1 条已入池、1 条未定位时，仅告警未覆盖线索；
// 3. 任务 created_at 采用空格格式时改用 core.ParseUTCTimestamp 正确解析，释放迟到卡后正常推进 accounts.sync_revision。
func TestS54P271RestartRecheckCountsInPoolCardAndParsesCreatedAt(t *testing.T) {
	t.Run("已入池迟到卡计入覆盖零误报", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			card := autoCard("acc-r1", "ep-inpool")
			card.ManagedCLI = true
			card.CLISessionName = "peer-inpool"
			return ReviewSnapshot{
				Kind:        "cli",
				Endpoints:   []string{"ep-inpool"},
				Owned:       []*AllocateResult{card},
				BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-inpool", Endpoint: "ep-inpool"}},
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-inpool', '已同步池卡', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-inpool', 'peer-inpool', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-inpool"}}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('p271-inpool', '已入池不误报', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		if len(a.releasedSnapshot()) != 0 {
			t.Fatalf("已入池迟到卡不应触发云端释放，实际=%+v", a.releasedSnapshot())
		}
		var warnings int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p271-inpool'`).Scan(&warnings); err != nil {
			t.Fatal(err)
		}
		if warnings != 0 {
			t.Fatalf("已入池迟到卡覆盖全部线索后不应产生未定位告警，实际=%d", warnings)
		}
		var finished bool
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT finished_at IS NOT NULL FROM racer_tasks WHERE id='p271-inpool'`).Scan(&finished); err != nil || !finished {
			t.Fatalf("补查核清后应写入 finished_at，finished=%v err=%v", finished, err)
		}
	})

	t.Run("两条线索一条已入池一条未定位时仅告警未覆盖线索", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			card := autoCard("acc-r1", "ep-inpool")
			card.ManagedCLI = true
			card.CLISessionName = "peer-inpool"
			return ReviewSnapshot{
				Kind:        "cli",
				Endpoints:   []string{"ep-inpool"},
				Owned:       []*AllocateResult{card},
				BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-inpool", Endpoint: "ep-inpool"}},
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes(
			id, name, source_type, account_id, gpu_type, status, mode, colab_endpoint, cli_session_name,
			last_heartbeat_at, created_at, updated_at
		) VALUES ('node-inpool2', '已同步池卡', 'colab', 'acc-r1', 'T4-16GB', 'running', 'live', 'ep-inpool', 'peer-inpool', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{
				{Kind: "cli", Name: "peer-inpool"},
				{Kind: "cli", Name: "peer-missing"},
			}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('p271-partial', '部分已入池', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := e.store.Reader().QueryContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p271-partial'`)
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
		if len(metas) != 1 || strings.Contains(metas[0], "peer-inpool") || !strings.Contains(metas[0], "peer-missing") {
			t.Fatalf("应仅告警未定位的 peer-missing，不得把已入池的 peer-inpool 列入告警，实际=%v", metas)
		}
	})

	t.Run("空格格式created_at也能正确解析并推进sync_revision", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
			card := autoCard("acc-r1", "ep-late-ts")
			card.ManagedCLI = true
			card.CLISessionName = "peer-late-ts"
			return ReviewSnapshot{
				Kind:      "cli",
				Endpoints: []string{"ep-late-ts"},
				Owned:     []*AllocateResult{card},
			}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		var rev0 int64
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT sync_revision FROM accounts WHERE id='acc-r1'`).Scan(&rev0); err != nil {
			t.Fatal(err)
		}
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-late-ts"}}},
		}}
		raw, _ := json.Marshal(cp)
		// 使用常见 SQLite 空格分隔 UTC 时间戳（非 RFC3339 T/Z 格式）。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('p271-ts', '时间解析', 'succeeded', 'live', 'old-owner', '2026-01-01 00:00:05', 0, ?, '2026-01-01 00:00:00')`, string(raw)); err != nil {
			t.Fatal(err)
		}

		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		var rev1 int64
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT sync_revision FROM accounts WHERE id='acc-r1'`).Scan(&rev1); err != nil {
			t.Fatal(err)
		}
		if rev1 <= rev0 {
			t.Fatalf("空格格式 created_at 下释放迟到卡后未推进 sync_revision，前=%d 后=%d", rev0, rev1)
		}
	})
}

// TestS54P149RestartWarnPreservesRealEndpointAndNoPseudoLabel 验证 P1-49：
//  1. 未定位线索（无真实云端端点）严禁向 metadata_json.endpoint 写入中文伪端点标签，必须留空并标记 endpoint_is_label=true 及 claim_label；
//     随后执行账号同步/游离扫描的 CloseMissingWinnerNotices 绝不得误关该未定位告警；
//  2. 重启补查已定位到真实端点但双查释放失败时，必须把真实 card.ColabEndpoint 透传落库，不得丢弃成中文占位标签；
//  3. 同账号部分释放失败拿到真实端点、部分未定位时，分别精准落库真实端点告警与空端点结构化线索告警。
func TestS54P149RestartWarnPreservesRealEndpointAndNoPseudoLabel(t *testing.T) {
	t.Run("未定位线索留空endpoint写结构化标签且不被同步误关", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{}, errors.New("清单读取失败")
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Add(-time.Minute).Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-x", Accelerator: "T4"}}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('p149-unlocated', '未定位不写伪端点', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}

		var metaRaw string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p149-unlocated'`).Scan(&metaRaw); err != nil {
			t.Fatalf("缺少未定位告警：%v", err)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil {
			t.Fatalf("元数据非合法 JSON：%s", metaRaw)
		}
		ep, _ := meta["endpoint"].(string)
		if ep != "" {
			t.Fatalf("未定位线索严禁把中文占位标签写入 endpoint，实际 endpoint=%q meta=%s", ep, metaRaw)
		}
		if isLabel, _ := meta["endpoint_is_label"].(bool); !isLabel {
			t.Errorf("未定位线索应显式标记 endpoint_is_label=true，meta=%s", metaRaw)
		}
		if label, _ := meta["claim_label"].(string); label != "CLI 会话 peer-x" {
			t.Errorf("未定位线索应保留可读 claim_label，got=%q meta=%s", label, metaRaw)
		}
		// 验证后续正常同步（云端持有真实端点 m-s-real-gpu-999）不会凭中文伪标签误关该告警。
		syncAt := time.Now().UTC().Add(time.Minute)
		notices, err := pool.WinnerNoticesForSync(ctx, e.store.Reader(), "acc-r1", "r1@example.test", syncAt)
		if err != nil {
			t.Fatal(err)
		}
		tx, err := e.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := pool.CloseMissingWinnerNotices(ctx, tx, "acc-r1", "r1@example.test", notices, map[string]bool{"m-s-real-gpu-999": true}, syncAt); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		var acked int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='pool.winner_reviewed'`).Scan(&acked); err != nil {
			t.Fatal(err)
		}
		if acked != 0 {
			t.Fatalf("未定位告警在云端存在真实端点时绝不得被 CloseMissingWinnerNotices 自动误关，acked=%d", acked)
		}
	})

	t.Run("释放失败保留真实云端端点不退化为中文标签", func(t *testing.T) {
		a := &autoAllocator{
			scriptedAllocator: &scriptedAllocator{},
			read: func(ReviewRequest) (ReviewSnapshot, error) {
				card := autoCard("acc-r1", "m-s-real-gpu-999")
				card.ManagedCLI = true
				card.CLISessionName = "peer-fail"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"m-s-real-gpu-999"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-fail", Endpoint: "m-s-real-gpu-999"}},
				}, nil
			},
			stop: func(ReleaseRequest) (bool, error) {
				return false, errors.New("测试：云端停卡失败")
			},
		}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-fail", Accelerator: "T4"}}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('p149-relfail', '释放失败留真实端点', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := e.store.Reader().QueryContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p149-relfail'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var metas []map[string]any
		for rows.Next() {
			var rawM string
			if err := rows.Scan(&rawM); err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(rawM), &m); err != nil {
				t.Fatal(err)
			}
			metas = append(metas, m)
		}
		if len(metas) != 1 {
			t.Fatalf("预期仅 1 条真实端点告警，实际 %d 条：%v", len(metas), metas)
		}
		if ep, _ := metas[0]["endpoint"].(string); ep != "m-s-real-gpu-999" {
			t.Fatalf("释放失败时必须透传真实端点 m-s-real-gpu-999，实际=%q meta=%v", ep, metas[0])
		}
		if isLabel, _ := metas[0]["endpoint_is_label"].(bool); isLabel {
			t.Errorf("真实端点告警不应标 endpoint_is_label=true：%v", metas[0])
		}
	})

	t.Run("同账号一条释放失败一条未定位分别精准落库", func(t *testing.T) {
		a := &autoAllocator{
			scriptedAllocator: &scriptedAllocator{},
			read: func(ReviewRequest) (ReviewSnapshot, error) {
				card := autoCard("acc-r1", "m-s-real-1")
				card.ManagedCLI = true
				card.CLISessionName = "peer-fail"
				return ReviewSnapshot{
					Kind:        "cli",
					Endpoints:   []string{"m-s-real-1"},
					Owned:       []*AllocateResult{card},
					BoundClaims: []ReviewClaim{{Kind: "cli", Name: "peer-fail", Endpoint: "m-s-real-1"}},
				}, nil
			},
			stop: func(ReleaseRequest) (bool, error) {
				return false, errors.New("测试：停卡失败")
			},
		}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {Claims: []ReviewClaim{
				{Kind: "cli", Name: "peer-fail", Accelerator: "T4"},
				{Kind: "cli", Name: "peer-unknown", Accelerator: "L4"},
			}},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
		) VALUES ('p149-mixed', '混合告警', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		rows, err := e.store.Reader().QueryContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='p149-mixed'`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var gotReal, gotUnlocated bool
		for rows.Next() {
			var rawM string
			if err := rows.Scan(&rawM); err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			_ = json.Unmarshal([]byte(rawM), &m)
			ep, _ := m["endpoint"].(string)
			label, _ := m["claim_label"].(string)
			isLabel, _ := m["endpoint_is_label"].(bool)
			if ep == "m-s-real-1" && !isLabel {
				gotReal = true
			}
			if ep == "" && isLabel && label == "CLI 会话 peer-unknown" {
				gotUnlocated = true
			}
		}
		if !gotReal || !gotUnlocated {
			t.Fatalf("应分别落库真实端点 m-s-real-1 与空端点 peer-unknown，实际 gotReal=%v gotUnlocated=%v", gotReal, gotUnlocated)
		}
	})
}

// TestS54P277RestartWarnStructuredAccountAndSourceMetadata 验证 P2-77 后端配合契约：
// 重启补查告警在 audit_logs.metadata_json 中补充脱敏可控账号别名（account_alias，不含邮箱）与来源类型（source_type），
// 并在单账号未定位时为 review_alert 事件写入 account_id，供前端显卡池与抢卡列表精准展示归属。
func TestS54P277RestartWarnStructuredAccountAndSourceMetadata(t *testing.T) {
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
		return ReviewSnapshot{}, errors.New("清单读取失败")
	}}
	e := newRacerTestEnv(t, a, nil)
	ctx := t.Context()
	insertSucceededWithOpenClaim(t, e)

	if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
		t.Fatal(err)
	}
	var metaRaw string
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='crashed'`).Scan(&metaRaw); err != nil {
		t.Fatalf("缺少告警记录：%v", err)
	}
	if strings.Contains(metaRaw, "r1@example.test") {
		t.Fatalf("告警元数据不得泄露账号邮箱：%s", metaRaw)
	}
	var meta map[string]any
	if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil {
		t.Fatal(err)
	}
	if alias, _ := meta["account_alias"].(string); alias != "主力竞速号A" {
		t.Errorf("告警元数据缺少账号别名 account_alias='主力竞速号A'，实际=%q meta=%s", alias, metaRaw)
	}
	if src, _ := meta["source_type"].(string); src != "restart_peer_recheck" {
		t.Errorf("告警元数据缺少来源类型 source_type='restart_peer_recheck'，实际=%q meta=%s", src, metaRaw)
	}
	task, err := e.svc.GetTask(ctx, "crashed")
	if err != nil {
		t.Fatal(err)
	}
	foundAlert := false
	for _, ev := range task.Logs {
		if ev.Type == "review_alert" {
			foundAlert = true
			if ev.AccountID != "acc-r1" {
				t.Errorf("单账号未定位的 review_alert 应携带 account_id='acc-r1'，实际=%q", ev.AccountID)
			}
		}
	}
	if !foundAlert {
		t.Fatal("任务日志缺少 review_alert 事件")
	}
}

// TestS54O01RestartRecheckClearsMeasureFirst 验证 O-01 配合项：
// 重启补查属于纯释卡路径，无论显存多少均直接双查释放、绝不入池，因此必须清空 ReviewRequest.MeasureFirst，
// 防止把前轮排队等待远端实测的端点透传给 ReviewAllocation 触发多余跨洋隧道探测。
func TestS54O01RestartRecheckClearsMeasureFirst(t *testing.T) {
	var gotMeasureFirst []string
	var reads int
	a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(q ReviewRequest) (ReviewSnapshot, error) {
		reads++
		gotMeasureFirst = append([]string(nil), q.MeasureFirst...)
		return ReviewSnapshot{Kind: "cli", Owned: []*AllocateResult{autoCard("acc-r1", "ep-a100-wait")}}, nil
	}}
	e := newRacerTestEnv(t, a, nil)
	ctx := t.Context()
	now := time.Now().UTC().Format(time.RFC3339)
	cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
		"acc-r1": {
			Claims:   []ReviewClaim{{Kind: "cli", Name: "peer-a100", Endpoint: "ep-a100-wait"}},
			Deferred: []string{"ep-a100-wait"},
		},
	}}
	raw, _ := json.Marshal(cp)
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
		id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, review_json, created_at
	) VALUES ('o01-clear-measure', '清空优先实测', 'succeeded', 'live', 'old-owner', ?, 0, ?, ?)`, now, string(raw), now); err != nil {
		t.Fatal(err)
	}
	if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
		t.Fatal(err)
	}
	if reads != 1 {
		t.Fatalf("预期触发 1 次重启补查读取，实际=%d", reads)
	}
	if len(gotMeasureFirst) != 0 {
		t.Fatalf("重启补查纯释卡路径不应透传 MeasureFirst 队列，实际=%v", gotMeasureFirst)
	}
}

// TestS54REV104RestartRecheckManualEndpointGuardAndPartialUpdate 验证 REV1-04：
//  1. 重启与后台周期补查（recheckRestartedClaims）严禁凭单次清单空读清除未核销的 ManualEndpoint，
//     必须与 P2-25 停止自动核对护栏对齐，仅凭 c.manualResolved（已入池或已有 wack- 核销记录）放行；
//  2. 纯 ManualEndpoint 账号被合法核清且后续账号触发总预算超时时，必须置 partialUpdated=true 将清除成果回写 review_json。
func TestS54REV104RestartRecheckManualEndpointGuardAndPartialUpdate(t *testing.T) {
	t.Run("单次清单空读严禁静默清除未核销ManualEndpoint", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			// 模拟云端单次清单空读且归属与基线完全匹配，但端点既未入池也未被管理员 wack- 核销。
			return ReviewSnapshot{Kind: "cli", Owner: "owner-r1", Endpoints: nil, Owned: nil, Registered: nil, Rate: 0}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {
				Baseline:       &ReviewSnapshot{Kind: "cli", Owner: "owner-r1"},
				ManualEndpoint: "ep-manual-unacked",
				Isolated:       true,
			},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('rev104-empty-read', '空读护栏', 'cancelled', 'live', '', NULL, 0, 0, ?, ?)`, string(raw), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		var metaRaw string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='rev104-empty-read'`).Scan(&metaRaw); err != nil {
			t.Fatalf("REV1-04 复现：单次清单空读直接静默清除了未核销 ManualEndpoint，未登记未定位告警：%v", err)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(metaRaw), &meta); err != nil {
			t.Fatal(err)
		}
		if ep, _ := meta["endpoint"].(string); ep != "ep-manual-unacked" {
			t.Fatalf("未核销 ManualEndpoint 告警应保留真实端点 ep-manual-unacked，实际=%q meta=%s", ep, metaRaw)
		}
	})

	t.Run("纯ManualEndpoint合法核清后后续账号超预算必须回写阶段成果", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}}
			ctxAlloc := &ctxAwareReviewAllocator{
				autoAllocator: a,
				readCtx: func(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
					if q.AccountID == "acc-r1" {
						return ReviewSnapshot{Kind: "cli"}, nil
					}
					select {
					case <-ctx.Done():
						return ReviewSnapshot{}, ctx.Err()
					case <-time.After(30 * time.Second):
						return ReviewSnapshot{}, errors.New("模拟慢清单")
					}
				},
			}
			e := newRacerTestEnv(t, ctxAlloc, nil)
			now := time.Now().UTC().Format(time.RFC3339)
			// 提前写入 acc-r1 对应 ManualEndpoint 的管理员核销（wack-）记录，使 manualResolved 返回 true。
			ackMeta, _ := json.Marshal(map[string]any{
				"account_id": "acc-r1",
				"endpoint":   "ep-manual-acked",
				"mode":       "live",
			})
			if _, err := e.store.SQL.Exec(`INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
				VALUES ('aud-rev104-1','system','racer.winner_unlocated','rev104-partial','warning','人工核对',?,?),
				       ('wack-aud-rev104-1','admin','racer.winner_ack','rev104-partial','success','已核销','{}',?)`,
				string(ackMeta), now, now); err != nil {
				t.Fatal(err)
			}
			cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
				"acc-r1": {ManualEndpoint: "ep-manual-acked"},
				"acc-r2": {Claims: []ReviewClaim{{Kind: "cli", Name: "peer-slow-acc2"}}},
			}}
			raw, _ := json.Marshal(cp)
			if _, err := e.store.SQL.Exec(`INSERT INTO racer_tasks(
				id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
			) VALUES ('rev104-partial', '阶段回写', 'cancelled', 'live', 'dead-owner', ?, 0, 0, ?, ?)`, now, string(raw), now); err != nil {
				t.Fatal(err)
			}

			e.svc.startupRecheckBudget = 500 * time.Millisecond
			if _, err := e.svc.RecoverInterruptedTasks(t.Context()); err != nil {
				t.Fatal(err)
			}

			var savedRaw string
			var finNull bool
			if err := e.store.Reader().QueryRow(`SELECT review_json, finished_at IS NULL FROM racer_tasks WHERE id='rev104-partial'`).Scan(&savedRaw, &finNull); err != nil {
				t.Fatal(err)
			}
			if !finNull {
				t.Fatal("第二账号超预算留置时任务不应提前写入 finished_at")
			}
			var saved reviewCheckpoint
			if err := json.Unmarshal([]byte(savedRaw), &saved); err != nil {
				t.Fatal(err)
			}
			if saved.Accounts["acc-r1"] == nil || saved.Accounts["acc-r1"].ManualEndpoint != "" {
				t.Fatalf("REV1-04 复现：纯 ManualEndpoint 账号核清后遇后续账号超预算未置 partialUpdated 回写，实际 review_json=%s", savedRaw)
			}
			if saved.Accounts["acc-r2"] == nil || len(saved.Accounts["acc-r2"].Claims) != 1 {
				t.Fatalf("未超前核对的第二账号线索应原样保留，实际 review_json=%s", savedRaw)
			}
		})
	})

	t.Run("ManualEndpoint已登记入池时放行清除并零告警结清", func(t *testing.T) {
		a := &autoAllocator{scriptedAllocator: &scriptedAllocator{}, read: func(ReviewRequest) (ReviewSnapshot, error) {
			return ReviewSnapshot{Kind: "cli", Registered: []string{"ep-manual-pooled"}}, nil
		}}
		e := newRacerTestEnv(t, a, nil)
		ctx := t.Context()
		now := time.Now().UTC().Format(time.RFC3339)
		cp := reviewCheckpoint{Accounts: map[string]*reviewRecord{
			"acc-r1": {ManualEndpoint: "ep-manual-pooled"},
		}}
		raw, _ := json.Marshal(cp)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks(
			id, name, status, mode, owner_id, owner_heartbeat_at, max_attempts, zero_cu_t4, review_json, created_at
		) VALUES ('rev104-pooled', '已入池放行', 'cancelled', 'live', '', NULL, 0, 0, ?, ?)`, string(raw), now); err != nil {
			t.Fatal(err)
		}
		if _, err := e.svc.RecoverInterruptedTasks(ctx); err != nil {
			t.Fatal(err)
		}
		var audits int
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE action='racer.winner_unlocated' AND resource='rev104-pooled'`).Scan(&audits); err != nil || audits != 0 {
			t.Fatalf("已入池的 ManualEndpoint 应零告警结清，audits=%d err=%v", audits, err)
		}
		got, err := e.svc.GetTask(ctx, "rev104-pooled")
		if err != nil || got.FinishedAt == nil {
			t.Fatalf("已入池的 ManualEndpoint 核清后应写 finished_at，finished=%v err=%v", got.FinishedAt, err)
		}
	})
}
