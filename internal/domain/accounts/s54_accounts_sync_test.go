// 本文件收录星穹算力台二代 v2.2.54 账号同步组（accounts-sync）的 S54 专项回归测试。
package accounts

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P129VanishedStopIgnoresNonPresenceUpdatedAt 验证 P1-29：
// 1. 同步在途窗口内仅刷新 updated_at（如保活瞬时超时）不得阻断已消失云卡停机与部署级联下线；
// 2. 同步在途窗口内若 colab_presence_revision 推进（新在线证据），则须将陈旧快照判为 superseded 并整体回滚。
func TestS54P129VanishedStopIgnoresNonPresenceUpdatedAt(t *testing.T) {
	t.Run("非存在性更新时间刷新不阻断消失云卡停机", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		t0 := formatISOUTC(now.Add(-time.Hour))
		t1 := formatISOUTC(now.Add(-5 * time.Second))

		listCalls := 0
		var injected func() error
		upstream := &stagedSyncResponse{
			balance: 98.0,
			rate:    0,
			nodes:   nil,
			wait: func(context.Context) error {
				listCalls++
				if listCalls == 1 && injected != nil {
					return injected()
				}
				return nil
			},
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P129-停机乐观锁",
			Email:     "p129-a@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   now.Add(2 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, colab_presence_revision,
				last_heartbeat_at, created_at, updated_at
			) VALUES ('node-p129-a', '幽灵卡', 'colab', ?, 'T4-16GB', 1.96, 'running',
				'ep-p129-gone', 'live', 0, 0, ?, ?, ?)`,
			acc.ID, t0, t0, t0,
		); err != nil {
			t.Fatal(err)
		}
		// 挂一个运行中部署以验证消失节点会触发级联下线。
		if _, err := store.SQL.Exec(`
			INSERT INTO recipe_deployments (
				id, recipe_id, recipe_name, node_id, node_name, model_name,
				status, mode, created_at
			) VALUES ('dep-p129-a', 'rcp-1', '测试配方', 'node-p129-a', '幽灵卡', 'qwen-test',
				'running', 'live', ?)`,
			t0,
		); err != nil {
			t.Fatal(err)
		}

		// 模拟保活瞬时超时写入心跳错误并刷新 updated_at，不递增 colab_presence_revision。
		injected = func() error {
			_, execErr := store.SQL.Exec(`
				UPDATE pool_nodes
				SET last_keep_alive_error = '瞬时超时', heartbeat_failed_at = ?, updated_at = ?
				WHERE id = 'node-p129-a'`,
				t1, t1,
			)
			return execErr
		}

		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("账号同步失败：%v", err)
		}
		var nodeStatus string
		var verified bool
		var depStatus string
		var accBurn float64
		if err := store.Reader().QueryRow(`SELECT status, verified_stopped FROM pool_nodes WHERE id = 'node-p129-a'`).Scan(&nodeStatus, &verified); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT status FROM recipe_deployments WHERE id = 'dep-p129-a'`).Scan(&depStatus); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT burn_rate_per_hour FROM accounts WHERE id = ?`, acc.ID).Scan(&accBurn); err != nil {
			t.Fatal(err)
		}
		if listCalls != 2 || nodeStatus != "stopped" || !verified || depStatus != "stopped" || accBurn != 0 {
			t.Fatalf("消失节点因 updated_at 刷新被阻断停机：listCalls=%d nodeStatus=%s verified=%v depStatus=%s accBurn=%.2f",
				listCalls, nodeStatus, verified, depStatus, accBurn)
		}
	})

	t.Run("存在性版本号推进时整份陈旧快照回滚", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		t0 := formatISOUTC(now.Add(-time.Hour))
		t1 := formatISOUTC(now.Add(-2 * time.Second))

		listCalls := 0
		var injected func() error
		upstream := &stagedSyncResponse{
			balance: 77.0,
			rate:    0,
			nodes:   nil,
			wait: func(context.Context) error {
				listCalls++
				if listCalls == 1 && injected != nil {
					return injected()
				}
				return nil
			},
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P129-在线证据回滚",
			Email:     "p129-b@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   now.Add(2 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			UPDATE accounts SET burn_rate_per_hour = 1.96, last_cu_observed_balance = 100 WHERE id = ?`, acc.ID,
		); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, colab_presence_revision,
				last_heartbeat_at, created_at, updated_at
			) VALUES ('node-p129-b', '在线卡', 'colab', ?, 'T4-16GB', 1.96, 'running',
				'ep-p129-alive', 'live', 0, 0, ?, ?, ?)`,
			acc.ID, t0, t0, t0,
		); err != nil {
			t.Fatal(err)
		}

		// 模拟保活心跳成功推进存在性版本号。
		injected = func() error {
			_, execErr := store.SQL.Exec(`
				UPDATE pool_nodes
				SET colab_presence_revision = colab_presence_revision + 1, keep_alive_count = keep_alive_count + 1, updated_at = ?
				WHERE id = 'node-p129-b'`,
				t1,
			)
			return execErr
		}

		res, err := svc.SyncAccount(ctx, acc.ID, "test")
		if err != nil {
			t.Fatalf("账号同步失败：%v", err)
		}
		var nodeStatus string
		var bal, burn float64
		var auditCnt int
		if err := store.Reader().QueryRow(`SELECT status FROM pool_nodes WHERE id = 'node-p129-b'`).Scan(&nodeStatus); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT cu_balance, burn_rate_per_hour FROM accounts WHERE id = ?`, acc.ID).Scan(&bal, &burn); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE action='account.sync_live' AND resource=?`, acc.ID).Scan(&auditCnt); err != nil {
			t.Fatal(err)
		}
		if nodeStatus != "running" || bal != 100 || burn != 1.96 || auditCnt != 0 || res.CCUInfo.CurrentBalance != 100 {
			t.Fatalf("存在性版本号推进后未回滚陈旧快照：nodeStatus=%s bal=%.2f burn=%.2f auditCnt=%d resBal=%.2f",
				nodeStatus, bal, burn, auditCnt, res.CCUInfo.CurrentBalance)
		}
	})
}

// TestS54S53P223ConcurrentStoppedNodeRollbacksStaleSnapshot 验证 S53-P2-23：
// 账号同步在途期间并发新纳管并确认停机的同端点，不能仅跳过插入，必须置 superseded 回滚整份陈旧快照，
// 防止倒灌旧官方燃速与误冲回刚写入的停机估算。
func TestS54S53P223ConcurrentStoppedNodeRollbacksStaleSnapshot(t *testing.T) {
	ctx := t.Context()
	t0 := time.Date(2026, 12, 17, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(15 * time.Minute)
	curNow := t0

	upstream := &stagedSyncResponse{
		balance: 100.0,
		rate:    0,
		nodes:   nil,
	}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return curNow }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "S53P223-并发停机回滚",
		Email:     "s53p223@example.invalid",
		Tier:      "pro",
		Role:      "compute",
		CUBalance: 100,
		CredentialsJSON: map[string]any{
			"access_token": "fixture",
			"expires_at":   t0.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	// 先做一次基线同步，落好官方余额观测基准 100.0。
	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatal(err)
	}

	// 推进到 T1：本轮同步拿到了云端停机前的旧快照（余额 100.0、燃速 4.82、仍包含 ep-s53p223）。
	curNow = t1
	upstream.balance = 100.0
	upstream.rate = 4.82
	upstream.nodes = []colab.ListedAssignment{{Endpoint: "ep-s53p223", Accelerator: "L4"}}
	upstream.wait = func(context.Context) error {
		stopISO := formatISOUTC(t1)
		// 模拟同步在途期间该端点刚被并发纳管并已确认停机，同时预扣了 2.50 停机估算。
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at, stopped_at
			) VALUES ('node-s53p223', '并发停卡', 'colab', ?, 'L4-24GB', 4.82, 'stopped',
				'ep-s53p223', 'live', 1, ?, ?, ?, ?)`,
			acc.ID, stopISO, formatISOUTC(t1.Add(-30*time.Minute)), stopISO, stopISO,
		); err != nil {
			return err
		}
		if _, err := store.SQL.Exec(`UPDATE cu_batches SET remaining_cu = remaining_cu - 2.5 WHERE account_id = ?`, acc.ID); err != nil {
			return err
		}
		if _, err := store.SQL.Exec(`UPDATE accounts SET cu_balance = 97.5, burn_rate_per_hour = 0 WHERE id = ?`, acc.ID); err != nil {
			return err
		}
		if _, err := store.SQL.Exec(`
			INSERT INTO ledger_records (
				id, account_id, account_alias, node_id, gpu_type, duration_minutes,
				cu_consumed, balance_adjustment_cu, mode, note, created_at
			) VALUES ('led-est-s53p223', ?, 'S53P223-并发停机回滚', 'node-s53p223', 'L4-24GB', 30,
				2.5, 0, 'live', '节点停机估算（并发停卡）', ?)`,
			acc.ID, stopISO,
		); err != nil {
			return err
		}
		return nil
	}

	res, err := svc.SyncAccount(ctx, acc.ID, "test")
	if err != nil {
		t.Fatalf("同步失败：%v", err)
	}
	var bal, burn float64
	var offsetCnt int
	if err := store.Reader().QueryRow(`SELECT cu_balance, burn_rate_per_hour FROM accounts WHERE id = ?`, acc.ID).Scan(&bal, &burn); err != nil {
		t.Fatal(err)
	}
	if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM ledger_records WHERE account_id = ? AND note LIKE ?`, acc.ID, settlementOffsetNotePrefix+"%").Scan(&offsetCnt); err != nil {
		t.Fatal(err)
	}
	if burn != 0 || bal != 97.5 || offsetCnt != 0 || res.CCUInfo.ConsumptionRateHourly != 0 {
		t.Fatalf("并发新纳管并停机的端点未回滚陈旧快照：bal=%.2f burn=%.2f offsetCnt=%d resRate=%.2f",
			bal, burn, offsetCnt, res.CCUInfo.ConsumptionRateHourly)
	}
}

// TestS54S53P222UnknownGPUPreservesMeasuredVRAM 验证 S53-P2-22：
// 未知新型显卡（spec.VRAMGB == 0）经保活探针测得真实总显存后，下次账号同步不得将其覆写归零；
// 但切换为无卡 CPU 会话时仍须清零。
func TestS54S53P222UnknownGPUPreservesMeasuredVRAM(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
	earlier := formatISOUTC(now.Add(-time.Hour))

	upstream := &stagedSyncResponse{
		balance: 100,
		rate:    28.5,
		nodes:   []colab.ListedAssignment{{Endpoint: "ep-h200", Accelerator: "H200"}},
	}
	svc, store, _, _ := newTestEnv(
		t,
		core.ModeLive,
		WithClock(func() time.Time { return now }),
		WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
	)
	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "S53P222-未知卡显存",
		Email:     "s53p222@example.invalid",
		Tier:      "pro_plus",
		Role:      "compute",
		CUBalance: 100,
		CredentialsJSON: map[string]any{
			"access_token": "fixture",
			"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-h200', '云端实例 H200', 'colab', ?, 'H200', 141.0, 28.5, 'running',
			'ep-h200', 'live', 0, ?, ?, ?)`,
		acc.ID, earlier, earlier, earlier,
	); err != nil {
		t.Fatal(err)
	}

	if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
		t.Fatalf("账号同步失败：%v", err)
	}
	var vram float64
	var gpu string
	if err := store.Reader().QueryRow(`SELECT gpu_type, vram_total_gb FROM pool_nodes WHERE id = 'node-h200'`).Scan(&gpu, &vram); err != nil {
		t.Fatal(err)
	}
	if gpu != "H200" || vram != 141.0 {
		t.Fatalf("未知卡型经探针测出的真实总显存在同步后被覆写：gpu=%s vram=%.1f want=141.0", gpu, vram)
	}

	// 公开接口若端点切为无卡 CPU 会话，不得错误沿用旧显卡显存。
	pubUpstream := &stagedSyncResponse{
		unavailable: true,
		nodes:       []colab.ListedAssignment{{Endpoint: "ep-pub-cpu", Accelerator: "CPU"}},
	}
	pubSvc := NewService(store, svc.vault, svc.lock, svc.settings, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return *pubUpstream, nil }))
	pubAccObj, err := pubSvc.CreateAccount(ctx, AccountCreateInput{
		Alias:     "S53P222-公开无卡",
		Email:     "s53p222-pub@example.invalid",
		Tier:      "pro",
		Role:      "compute",
		CUBalance: 10,
		CredentialsJSON: map[string]any{
			"access_token": "fixture",
			"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
			"colab_api":    "public_v1beta",
		},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	pubAcc := pubAccObj.ID
	if _, err := store.SQL.Exec(`
		INSERT INTO pool_nodes (
			id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status,
			colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-pub-cpu', '旧T4', 'colab', ?, 'T4-16GB', 16.0, 1.96, 'running',
			'ep-pub-cpu', 'live', 0, ?, ?, ?)`,
		pubAcc, earlier, earlier, earlier,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := pubSvc.SyncAccount(ctx, pubAcc, "test"); err != nil {
		t.Fatalf("公开接口同步失败：%v", err)
	}
	if err := store.Reader().QueryRow(`SELECT gpu_type, vram_total_gb FROM pool_nodes WHERE id = 'node-pub-cpu'`).Scan(&gpu, &vram); err != nil {
		t.Fatal(err)
	}
	if gpu != "CPU" || vram != 0 {
		t.Fatalf("公开接口切为无卡 CPU 后显存未清零：gpu=%s vram=%.1f", gpu, vram)
	}
}

// TestS54P218SyncAccountAdoptionResolvesWinnerNotice 验证 P2-18：
// 账号同步纳管或复活在线未定位胜卡时，必须在同事务内对称写入确认记录（wack-），
// 同时不得误关换绑前的旧邮箱告警或同步在途产生的新告警。
func TestS54P218SyncAccountAdoptionResolvesWinnerNotice(t *testing.T) {
	t.Run("纳管与复活在线端点对称写入确认记录", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		earlier := formatISOUTC(now.Add(-time.Hour))

		upstream := &stagedSyncResponse{
			balance: 95,
			rate:    6.78,
			nodes: []colab.ListedAssignment{
				{Endpoint: "ep-p218-adopt", Accelerator: "T4"},
				{Endpoint: "ep-p218-revive", Accelerator: "L4"},
			},
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P218-同步纳管核销",
			Email:     "p218@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 预置一张待复核停机卡用于验证复活分支。
		if _, err := store.SQL.Exec(`
			INSERT INTO pool_nodes (
				id, name, source_type, account_id, gpu_type, cu_per_hour, status,
				colab_endpoint, mode, verified_stopped, last_heartbeat_at, created_at, updated_at
			) VALUES ('node-p218-revive', '待复核L4', 'colab', ?, 'L4-24GB', 4.82, 'stopped',
				'ep-p218-revive', 'live', 0, ?, ?, ?)`,
			acc.ID, earlier, earlier, earlier,
		); err != nil {
			t.Fatal(err)
		}
		ownerHash := core.HashToken("p218@example.invalid")
		addNotice44(t, store, "notice-p218-adopt", acc.ID, "ep-p218-adopt", ownerHash, now.Add(-5*time.Minute))
		addNotice44(t, store, "notice-p218-revive", acc.ID, "ep-p218-revive", ownerHash, now.Add(-5*time.Minute))
		// 另一条旧邮箱告警不得被误关。
		addNotice44(t, store, "notice-p218-other-owner", acc.ID, "ep-p218-adopt", core.HashToken("old@example.invalid"), now.Add(-10*time.Minute))
		// 在同步请求在途到达的新告警不得被较早快照误关。
		upstream.wait = func(context.Context) error {
			addNotice44(t, store, "notice-p218-inflight", acc.ID, "ep-p218-adopt", ownerHash, now.Add(time.Second))
			return nil
		}

		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("账号同步失败：%v", err)
		}
		var adoptAck, reviveAck, inflightAck, otherOwnerAck int
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-notice-p218-adopt'`).Scan(&adoptAck); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-notice-p218-revive'`).Scan(&reviveAck); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-notice-p218-inflight'`).Scan(&inflightAck); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-notice-p218-other-owner'`).Scan(&otherOwnerAck); err != nil {
			t.Fatal(err)
		}
		if adoptAck != 1 || reviveAck != 1 || inflightAck != 0 || otherOwnerAck != 0 {
			t.Fatalf("同步纳管/复活未对称核销未定位告警或误关旧邮箱告警：adoptAck=%d reviveAck=%d inflightAck=%d otherOwnerAck=%d", adoptAck, reviveAck, inflightAck, otherOwnerAck)
		}
	})

	t.Run("仅存旧邮箱告警时新邮箱纳管不误关", func(t *testing.T) {
		ctx := t.Context()
		now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		upstream := &stagedSyncResponse{
			balance: 95,
			rate:    1.96,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-p218-old-only", Accelerator: "T4"}},
		}
		svc, store, _, _ := newTestEnv(
			t,
			core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias:     "P218-旧邮箱隔离",
			Email:     "new-p218@example.invalid",
			Tier:      "pro",
			Role:      "compute",
			CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "fixture",
				"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		addNotice44(t, store, "notice-p218-old-only", acc.ID, "ep-p218-old-only", core.HashToken("old-p218@example.invalid"), now.Add(-5*time.Minute))
		if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
			t.Fatalf("账号同步失败：%v", err)
		}
		var oldAck int
		if err := store.Reader().QueryRow(`SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-notice-p218-old-only'`).Scan(&oldAck); err != nil {
			t.Fatal(err)
		}
		if oldAck != 0 {
			t.Fatalf("新邮箱纳管同端点时误关了旧邮箱告警：oldAck=%d", oldAck)
		}
	})
}

// TestS54P234FrozenAccountSkipsSyncErrorWriteback 验证 P2-34：
// 账号在同步在途期间被冻结或暂停后，无论是写事务命中 ErrAccountFrozen 还是上游同步报错，
// 延迟错误回写均不得向非活跃账号写入 last_error 或覆写原健康硬件权益缓存。
func TestS54P234FrozenAccountSkipsSyncErrorWriteback(t *testing.T) {
	for _, tc := range []struct {
		name        string
		targetState string
		upstreamErr error
	}{
		{"写事务命中冻结拦截不回写错误与权益", "frozen", nil},
		{"上游失败同时账号已暂停不回写错误与权益", "paused", errors.New("模拟上游瞬时超时")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)

			var freezeInFlight func() error
			upstream := &stagedSyncResponse{
				balance: 100,
				rate:    0,
				failure: tc.upstreamErr,
				wait: func(context.Context) error {
					if freezeInFlight != nil {
						return freezeInFlight()
					}
					return nil
				},
			}
			svc, store, _, _ := newTestEnv(
				t,
				core.ModeLive,
				WithClock(func() time.Time { return now }),
				WithColabClientFactory(func(string) (ColabAPI, error) { return *upstream, nil }),
			)
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{
				Alias:     "P234-冻结隔离",
				Email:     "p234@example.invalid",
				Tier:      "pro",
				Role:      "compute",
				CUBalance: 100,
				CredentialsJSON: map[string]any{
					"access_token": "fixture",
					"expires_at":   now.Add(24 * time.Hour).Format(time.RFC3339),
				},
			}, "test")
			if err != nil {
				t.Fatal(err)
			}
			healthyRights := `{"hardware_status":"ok","eligible_gpus":["T4","L4","A100"],"subscription_status":"ok"}`
			if _, err := store.SQL.Exec(`UPDATE accounts SET colab_entitlements = ?, last_error = NULL WHERE id = ?`, healthyRights, acc.ID); err != nil {
				t.Fatal(err)
			}

			freezeInFlight = func() error {
				st := tc.targetState
				_, upErr := svc.UpdateAccount(ctx, acc.ID, AccountUpdateInput{Status: &st}, "admin")
				return upErr
			}

			_, syncErr := svc.SyncAccount(ctx, acc.ID, "test")
			if tc.upstreamErr == nil && !errors.Is(syncErr, ErrAccountFrozen) {
				t.Fatalf("同步在途冻结应返回 ErrAccountFrozen，实际：%v", syncErr)
			}
			if tc.upstreamErr != nil && syncErr == nil {
				t.Fatalf("上游失败应返回错误")
			}

			var lastErr sql.NullString
			var rights string
			if err := store.Reader().QueryRow(`SELECT last_error, colab_entitlements FROM accounts WHERE id = ?`, acc.ID).Scan(&lastErr, &rights); err != nil {
				t.Fatal(err)
			}
			if lastErr.Valid && strings.TrimSpace(lastErr.String) != "" {
				t.Fatalf("非活跃账号（%s）被延迟回写了 last_error=%q", tc.targetState, lastErr.String)
			}
			if rights != healthyRights {
				t.Fatalf("非活跃账号（%s）原健康权益缓存被覆写：got=%s want=%s", tc.targetState, rights, healthyRights)
			}
		})
	}
}
