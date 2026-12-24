package pool

import (
	"encoding/json"
	"testing"
	"time"
)

// TestV2276ScanOrphansDefersNewEndpointDuringActiveLiveRace 验证防线一（游离扫描避让）：
// 账号处于活跃实机抢卡任务窗口时，ScanAccountsForUntracked 严禁为新发现的云端端点新建
// node-orphan- / node-adopt- 节点；任务进入终态后下一次扫描正常恢复纳管。
func TestV2276ScanOrphansDefersNewEndpointDuringActiveLiveRace(t *testing.T) {
	e := newPoolTestEnv(t)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	seedAccountAndColabNode(t, e.store, "acc-v2276-scan", "n-base-v2276", 100, 1.96, now.Add(-2*time.Hour).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-base-v2276'`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks (id,name,mode,status,account_ids_json,created_at)
		VALUES ('race-v2276-scan','实机抢卡中','live','running','["acc-v2276-scan"]',?)`, now.Format(time.RFC3339)); err != nil {
		t.Fatal(err)
	}
	e.op.orphans["acc-v2276-scan"] = []RemoteAssignment{
		{ColabEndpoint: "ep-v2276-inflight", GPUType: "A100", VRAMTotalGB: 40, CUPerHour: 9.59},
	}

	out, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-v2276-scan"}, "scheduler")
	if err != nil {
		t.Fatalf("活跃抢卡期间游离扫描不应报错：%v", err)
	}
	if out.OrphansFound != 0 {
		t.Fatalf("防线一失效：活跃抢卡期间游离扫描提前纳管了 %d 台卡", out.OrphansFound)
	}
	var cnt int
	if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id='acc-v2276-scan' AND colab_endpoint='ep-v2276-inflight'`).Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 0 {
		t.Fatalf("期望在途端点不被写入 pool_nodes，实得行数=%d", cnt)
	}

	// 任务结束进入 failed 后，下一轮游离扫描必须正常恢复纳管。
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='failed' WHERE id='race-v2276-scan'`); err != nil {
		t.Fatal(err)
	}
	out2, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-v2276-scan"}, "scheduler")
	if err != nil || out2.OrphansFound != 1 {
		t.Fatalf("抢卡结束后游离扫描应恢复正常纳管：out=%+v err=%v", out2, err)
	}
}

// TestV2276CanReclaimAndRemoveDowngradeNodeEnforcesSixInvariants 验证防线二六项严格安全护栏：
// 正例：本轮自动纳管（含 RFC3339Nano 子秒时间戳与 colab_public_runtime_links 旁路映射）、无锁、非胜卡、
// 无活跃部署（允许历史 stopped 部署）、无活跃训练（允许历史已完成训练）允许穿透并原子清理 + 审计 + 重算燃速；
// 反例：非自动纳管前缀、本轮前旧卡、人工锁定、胜卡引用、活跃部署、活跃训练，六类高危场景全部严格拦截！
func TestV2276CanReclaimAndRemoveDowngradeNodeEnforcesSixInvariants(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Second)
	roundStarted := now.Add(-12 * time.Second)

	t.Run("正例_同轮自动纳管且无活跃业务允许安全回收并清理燃速与审计", func(t *testing.T) {
		e := newPoolTestEnv(t)
		seedAccountAndColabNode(t, e.store, "acc-ok-1", "n-base-ok-1", 100, 9.59, now.Add(-2*time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-base-ok-1'`); err != nil {
			t.Fatal(err)
		}
		// 故意写入比 roundStarted 早 4 秒且带纳秒小数的 created_at，验证 5 秒容差与子秒解析无字典序缺陷。
		createdNano := roundStarted.Add(-4 * time.Second).Add(500 * time.Millisecond).Format(time.RFC3339Nano)
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
			VALUES ('node-colab-v2276ok','抢先纳管40G','colab','acc-ok-1','A100-40GB',40,9.59,'running',0,'m-s-v2276-ok','live',?,?,?)`,
			createdNano, createdNano, createdNano); err != nil {
			t.Fatal(err)
		}
		// 写入历史终态部署与已完成训练，不应阻断回收。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments
			(id,recipe_id,recipe_name,node_id,status,created_at)
			VALUES ('dep-stopped-1','r1','历史模型','node-colab-v2276ok','stopped',?)`,
			createdNano); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
			(id,name,node_id,status,created_at,updated_at,finished_at)
			VALUES ('tr-done-1','历史训练','node-colab-v2276ok','completed',?,?,?)`,
			createdNano, createdNano, createdNano); err != nil {
			t.Fatal(err)
		}
		// 同时验证通过 colab_public_runtime_links 的 nexus- 公开运行时编号跨标识命中。
		if _, err := e.store.SQL.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
			(account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
			VALUES ('acc-ok-1','m-s-v2276-ok','nexus-rt-v2276-ok','owner-hash',0,0,?)`, createdNano); err != nil {
			t.Fatal(err)
		}

		ok, err := CanReclaimAutoAdoptedDowngradeNode(ctx, e.store.Reader(), "acc-ok-1", "nexus-rt-v2276-ok", "", roundStarted)
		if err != nil || !ok {
			t.Fatalf("满足六项安全条件且带公开映射时必须允许回收：ok=%v err=%v", ok, err)
		}

		tx, err := e.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		ids, err := RemoveReclaimedDowngradeNodesInTxWithIDs(ctx, tx, "acc-ok-1", "nexus-rt-v2276-ok", "", roundStarted)
		if err != nil {
			_ = tx.Rollback()
			t.Fatalf("RemoveReclaimedDowngradeNodesInTxWithIDs 失败：%v", err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}
		if len(ids) != 1 || ids[0] != "node-colab-v2276ok" {
			t.Fatalf("期望精确删除 node-colab-v2276ok，实得=%v", ids)
		}

		var burn float64
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id='acc-ok-1'`).Scan(&burn); err != nil {
			t.Fatal(err)
		}
		if burn != 0 {
			t.Fatalf("回收后账号燃速必须归零，实得 %.2f", burn)
		}
		var rawMeta string
		if err := e.store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='pool.node_deleted' AND resource='node-colab-v2276ok'`).Scan(&rawMeta); err != nil {
			t.Fatalf("缺少降级回收删除审计：%v", err)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
			t.Fatal(err)
		}
		if meta["downgrade_reclaim"] != true || meta["verified_stopped"] != true {
			t.Fatalf("审计元数据未记录 downgrade_reclaim/verified_stopped：%s", rawMeta)
		}
	})

	// 六类严格拦截反例。
	negativeCases := []struct {
		name  string
		setup func(t *testing.T, e *poolTestEnv)
	}{
		{
			name: "1_非自动纳管前缀node-race禁止回收",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				_, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-race-guard1','竞速正式胜卡','colab','acc-neg','A100-40GB',40,9.59,'running',0,'ep-neg','live',?,?,?)`, ts, ts, ts)
				if err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "2_本轮前已存在的存量旧卡禁止回收",
			setup: func(t *testing.T, e *poolTestEnv) {
				oldTS := roundStarted.Add(-60 * time.Second).Format(time.RFC3339)
				_, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-colab-old1','旧卡','colab','acc-neg','A100-40GB',40,9.59,'running',0,'ep-neg','live',?,?,?)`, oldTS, oldTS, oldTS)
				if err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "3_人工加锁lock_holder禁止回收",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				_, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,lock_holder,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-colab-lock1','加锁卡','colab','acc-neg','A100-40GB',40,9.59,'running',0,'ep-neg','admin-ops','live',?,?,?)`, ts, ts, ts)
				if err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "4_已被racer_tasks标记为胜卡禁止回收",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				_, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-colab-win1','胜卡引用','colab','acc-neg','A100-40GB',40,9.59,'running',0,'ep-neg','live',?,?,?)`, ts, ts, ts)
				if err != nil {
					t.Fatal(err)
				}
				_, err = e.store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks
					(id,name,mode,status,winner_node_id,created_at)
					VALUES ('race-winner-ref','历史胜卡任务','live','succeeded','node-colab-win1',?)`, ts)
				if err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "5_存在活跃模型部署禁止回收",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				_, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-orphan-dep1','有部署卡','colab','acc-neg','A100-40GB',40,9.59,'running',0,'ep-neg','live',?,?,?)`, ts, ts, ts)
				if err != nil {
					t.Fatal(err)
				}
				_, err = e.store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments
					(id,recipe_id,recipe_name,node_id,status,created_at)
					VALUES ('dep-active-1','r1','在线大模型','node-orphan-dep1','running',?)`, ts)
				if err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "6_存在活跃微调训练任务禁止回收",
			setup: func(t *testing.T, e *poolTestEnv) {
				ts := now.Format(time.RFC3339)
				_, err := e.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
					(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
					VALUES ('node-adopt-tr1','有训练卡','colab','acc-neg','A100-40GB',40,9.59,'running',0,'ep-neg','live',?,?,?)`, ts, ts, ts)
				if err != nil {
					t.Fatal(err)
				}
				_, err = e.store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
					(id,name,node_id,status,created_at,updated_at,finished_at)
					VALUES ('tr-active-1','运行中训练','node-adopt-tr1','training',?,?,'')`, ts, ts)
				if err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range negativeCases {
		t.Run(tc.name, func(t *testing.T) {
			e := newPoolTestEnv(t)
			seedAccountAndColabNode(t, e.store, "acc-neg", "n-base-neg", 100, 1.0, now.Add(-2*time.Hour).Format(time.RFC3339), "")
			if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1 WHERE id='n-base-neg'`); err != nil {
				t.Fatal(err)
			}
			tc.setup(t, e)

			ok, err := CanReclaimAutoAdoptedDowngradeNode(ctx, e.store.Reader(), "acc-neg", "ep-neg", "", roundStarted)
			if err != nil {
				t.Fatalf("安全核验不应报错：%v", err)
			}
			if ok {
				t.Fatalf("防线二护栏被击穿：%s 必须返回 false", tc.name)
			}

			tx, err := e.store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			ids, err := RemoveReclaimedDowngradeNodesInTxWithIDs(ctx, tx, "acc-neg", "ep-neg", "", roundStarted)
			if err != nil {
				_ = tx.Rollback()
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			if len(ids) != 0 {
				t.Fatalf("原子删除护栏被击穿：%s 不得删除任何节点，实得=%v", tc.name, ids)
			}
			var remain int
			if err := e.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id='acc-neg' AND colab_endpoint='ep-neg'`).Scan(&remain); err != nil {
				t.Fatal(err)
			}
			if remain != 1 {
				t.Fatalf("受保护节点应原样留存，实得行数=%d", remain)
			}
		})
	}
}
