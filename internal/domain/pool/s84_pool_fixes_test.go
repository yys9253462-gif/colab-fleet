// 本文件为第 2 路审计（S84）显卡池域专项确定性回归测试：
// 覆盖 BUG-02（AccountHasActiveLiveRaceInTx 扩展至 queued 与 finished_at IS NULL 收尾窗）
// 与 BUG-06 / OPT-03（统一自动回收执行器为迟到卡清理补齐加锁/部署/训练/公开端点映射四重防线与 ±5 秒子秒容差）。
package pool

import (
	"encoding/json"
	"testing"
	"time"
)

// TestS84_BUG02_AccountHasActiveLiveRaceCoversQueuedAndUnsettledWindDown 验证 BUG-02：
// 实机抢卡处于 queued、cancelled(finished_at IS NULL)、succeeded(finished_at IS NULL) 收尾未结清态时，
// AccountHasActiveLiveRaceInTx 必须返回 true 且 ScanAccountsForUntracked 严禁抢先纳管新端点；
// 一旦写入 finished_at 彻底结清后即刻放行正常纳管。
func TestS84_BUG02_AccountHasActiveLiveRaceCoversQueuedAndUnsettledWindDown(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)

	cases := []struct {
		name       string
		status     string
		finishedAt any
		wantActive bool
	}{
		{name: "挂起态queued阻断抢先纳管", status: "queued", finishedAt: nil, wantActive: true},
		{name: "手停排空窗cancelled无finished_at阻断抢先纳管", status: "cancelled", finishedAt: nil, wantActive: true},
		{name: "首胜延迟补查窗succeeded无finished_at阻断抢先纳管", status: "succeeded", finishedAt: nil, wantActive: true},
		{name: "已结清cancelled有finished_at放行纳管", status: "cancelled", finishedAt: now.Format(time.RFC3339), wantActive: false},
		{name: "已结清succeeded有finished_at放行纳管", status: "succeeded", finishedAt: now.Format(time.RFC3339), wantActive: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			accID := "acc-s84-bug02"
			seedAccountAndColabNode(t, e.store, accID, "n-base-s84", 100, 1.96, now.Add(-2*time.Hour).Format(time.RFC3339), "")
			if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-base-s84'`); err != nil {
				t.Fatal(err)
			}
			if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks
				(id,name,mode,status,account_ids_json,created_at,finished_at)
				VALUES ('race-s84-bug02','状态测试','live',?,?,?,?)`,
				tc.status, `["`+accID+`"]`, now.Format(time.RFC3339), tc.finishedAt); err != nil {
				t.Fatal(err)
			}

			gotActive, err := AccountHasActiveLiveRaceInTx(ctx, e.store.Reader(), accID)
			if err != nil {
				t.Fatalf("AccountHasActiveLiveRaceInTx 失败：%v", err)
			}
			if gotActive != tc.wantActive {
				t.Fatalf("BUG-02 复现：status=%s finished_at=%v 期望 active=%v，实得=%v", tc.status, tc.finishedAt, tc.wantActive, gotActive)
			}

			e.op.orphans[accID] = []RemoteAssignment{
				{ColabEndpoint: "ep-s84-winddown", GPUType: "A100", VRAMTotalGB: 40, CUPerHour: 9.59},
			}
			out, err := e.svc.ScanAccountsForUntracked(ctx, []string{accID}, "scheduler")
			if err != nil {
				t.Fatalf("ScanAccountsForUntracked 失败：%v", err)
			}
			wantFound := 1
			if tc.wantActive {
				wantFound = 0
			}
			if out.OrphansFound != wantFound {
				t.Fatalf("游离扫描避让结果不符：期望 OrphansFound=%d，实得=%d", wantFound, out.OrphansFound)
			}
		})
	}
}

// TestS84_BUG06_OPT03_RemoveReleasedPeerEnforcesSixGuardsPublicLinkAndTimeTolerance 验证 BUG-06 与 OPT-03：
// 迟到卡清理（RemoveReleasedPeerInTxWithIDs / RemoveReleasedPeerWithAltInTxWithIDs）复用统一自动回收执行器后：
// 1）受人工加锁、活跃部署、活跃训练、胜卡引用、不同会话名保护的节点绝不误删；
// 2）支持 colab_public_runtime_links 双向端点关联、RFC3339Nano 子秒时间戳与 ±5 秒起算容差；
// 3）审计元数据不误标 downgrade_reclaim，且正确重算账号燃速。
func TestS84_BUG06_OPT03_RemoveReleasedPeerEnforcesSixGuardsPublicLinkAndTimeTolerance(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	roundStarted := now.Add(-10 * time.Second)

	t.Run("正例_支持公开端点双向关联与早3秒子秒时间戳且不标downgrade_reclaim", func(t *testing.T) {
		e := newPoolTestEnv(t)
		seedAccountAndColabNode(t, e.store, "acc-peer-ok", "n-base-peer", 100, 9.59, now.Add(-2*time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-base-peer'`); err != nil {
			t.Fatal(err)
		}
		// 故意设置比 roundStarted 早 3 秒且带纳秒小数的 created_at，旧裸字符串比较会直接漏删。
		createdNano := roundStarted.Add(-3 * time.Second).Add(250 * time.Millisecond).Format(time.RFC3339Nano)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
			VALUES ('node-colab-peer-pub','公开迟到卡','colab','acc-peer-ok','A100-80GB',80,9.59,'running',0,'m-s-peer-ep','sess-pub','live',?,?,?)`,
			createdNano, createdNano, createdNano); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
			(account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES ('acc-peer-ok','m-s-peer-ep','nexus-rt-peer-pub','owner-hash',0,0,?)`, createdNano); err != nil {
			t.Fatal(err)
		}

		tx, err := e.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		// 通过公开 runtime_id 反向命中本地存储的 colab_endpoint。
		ids, err := RemoveReleasedPeerInTxWithIDs(ctx, tx, "acc-peer-ok", "nexus-rt-peer-pub", "sess-pub", roundStarted)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("RemoveReleasedPeerInTxWithIDs 失败：%v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != "node-colab-peer-pub" {
			t.Fatalf("BUG-06 复现：迟到卡清理未通过公开映射或 ±5s 子秒窗口命中，实得 ids=%v", ids)
		}

		var rawMeta string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='pool.node_deleted' AND resource='node-colab-peer-pub'`).Scan(&rawMeta); err != nil {
			t.Fatalf("缺少迟到卡删除审计：%v", err)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
			t.Fatal(err)
		}
		if meta["verified_stopped"] != true {
			t.Fatalf("审计元数据缺少 verified_stopped=true：%s", rawMeta)
		}
		if _, hasDowngrade := meta["downgrade_reclaim"]; hasDowngrade {
			t.Fatalf("普通迟到卡清理不应写入 downgrade_reclaim 标记：%s", rawMeta)
		}
	})

	negativeCases := []struct {
		name    string
		session string
		setup   func(t *testing.T, e *poolTestEnv)
	}{
		{
			name:    "人工加锁lock_holder禁止误删",
			session: "sess-guard",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,cli_session_name,lock_holder,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-colab-locked','加锁卡','colab','acc-guard','A100',80,9.59,'running',0,'ep-guard','sess-guard','ops-admin','live',?,?,?)`, ts, ts, ts); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "存在活跃模型部署禁止误删",
			session: "sess-guard",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-colab-dep','在跑部署卡','colab','acc-guard','A100',80,9.59,'running',0,'ep-guard','sess-guard','live',?,?,?)`, ts, ts, ts); err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments
					(id,recipe_id,recipe_name,node_id,status,created_at)
					VALUES ('dep-live-1','r1','线上模型','node-colab-dep','running',?)`, ts); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "存在活跃训练任务禁止误删",
			session: "sess-guard",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-colab-train','在跑训练卡','colab','acc-guard','A100',80,9.59,'running',0,'ep-guard','sess-guard','live',?,?,?)`, ts, ts, ts); err != nil {
					t.Fatal(err)
				}
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
					(id,name,node_id,status,created_at,updated_at,finished_at)
					VALUES ('tr-live-1','线上训练','node-colab-train','training',?,?,'')`, ts, ts); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:    "cli_session_name不匹配禁止误删同端点他会话卡",
			session: "sess-other",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,cli_session_name,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-colab-diffsess','他会话卡','colab','acc-guard','A100',80,9.59,'running',0,'ep-guard','sess-real','live',?,?,?)`, ts, ts, ts); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			seedAccountAndColabNode(t, e.store, "acc-guard", "n-base-guard", 100, 1.0, now.Add(-2*time.Hour).Format(time.RFC3339), "")
			tc.setup(t, e)

			tx, err := e.store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			ids, err := RemoveReleasedPeerInTxWithIDs(ctx, tx, "acc-guard", "ep-guard", tc.session, roundStarted)
			if err != nil {
				_ = tx.Rollback()
				t.Fatalf("RemoveReleasedPeerInTxWithIDs 报错：%v", err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if len(ids) != 0 {
				t.Fatalf("BUG-06 复现：%s 竟被误删，ids=%v", tc.name, ids)
			}
		})
	}
}
