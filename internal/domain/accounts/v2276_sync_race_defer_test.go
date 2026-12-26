package accounts

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestV2276SyncDefersNewEndpointDuringActiveLiveRace 验证防线一（账号同步避让）：
// 1）当账号正处于活跃实机抢卡任务（定向账号或通配全池）的在途/显存实测窗口时，
//    SyncAccount 严禁将尚未入池的新云端实例提前 INSERT 进 pool_nodes，
//    但仍正常刷新存量已入池卡的存在版本号与账号余额，且不将未入池瞬态卡燃速错摊到旧卡；
// 2）他号抢卡、模拟模式任务或终态抢卡任务均不阻断正常自动纳管。
func TestV2276SyncDefersNewEndpointDuringActiveLiveRace(t *testing.T) {
	t.Run("定向账号活跃实机抢卡延后纳管新端点且不污染存量卡燃速", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		earlier := formatISOUTC(now.Add(-30 * time.Minute))
		upstream := stagedSyncResponse{
			balance: 88.5,
			rate:    11.20, // 模拟存量 L4(1.61) + 在途未验显存的 A100(9.59)
			nodes: []colab.ListedAssignment{
				{Endpoint: "ep-existing-l4", Accelerator: "L4"},
				{Endpoint: "ep-inflight-a100", Accelerator: "A100"},
			},
		}
		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "S1测试号", Email: "s1-race@example.invalid", CUBalance: 90,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-V2276-SYNC-TOK-TEST-ONLY",
				"expires_at":   now.Add(time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		// 写入存量已入池 L4 与活跃实机抢卡任务。
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,colab_presence_revision,last_heartbeat_at,created_at,updated_at)
			VALUES ('node-existing-l4','存量L4','colab',?,'L4-24GB',24,1.61,'running',0,'ep-existing-l4','live',1,?,?,?)`,
			acc.ID, earlier, earlier, earlier); err != nil {
			t.Fatal(err)
		}
		accIDsJSON, _ := json.Marshal([]string{acc.ID})
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks
			(id,name,mode,status,account_ids_json,created_at)
			VALUES ('race-v2276-live-1','A100-80G实机竞速','live','running',?,?)`,
			string(accIDsJSON), earlier); err != nil {
			t.Fatal(err)
		}

		got, err := svc.SyncAccount(ctx, acc.ID, "scheduler")
		if err != nil {
			t.Fatalf("活跃抢卡期间同步应成功返回：%v", err)
		}
		if math.Abs(got.Account.CUBalance-88.5) > 0.01 {
			t.Fatalf("余额未按官方回执刷新：实得 %.2f", got.Account.CUBalance)
		}
		// 1. 在途新端点严禁被抢先写入 pool_nodes。
		var newCount int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-inflight-a100'`, acc.ID).Scan(&newCount); err != nil {
			t.Fatal(err)
		}
		if newCount != 0 {
			t.Fatalf("防线一失效：活跃抢卡期间同步抢先纳管了在途新端点 ep-inflight-a100（行数=%d）", newCount)
		}
		// 2. 存量已入池 L4 仍正常刷新存在版本号，且燃速不被未入池 A100 的 11.20 污染。
		var rev int
		var rate float64
		if err := store.Reader().QueryRowContext(ctx, `SELECT colab_presence_revision, cu_per_hour FROM pool_nodes WHERE id='node-existing-l4'`).Scan(&rev, &rate); err != nil {
			t.Fatal(err)
		}
		if rev < 2 {
			t.Fatalf("存量在池节点存在版本号未推进：rev=%d", rev)
		}
		if math.Abs(rate-1.61) > 0.01 {
			t.Fatalf("存量 L4 燃速被未入池瞬态卡污染：期望 1.61，实得 %.2f", rate)
		}
		// 3. 审计日志应留痕延后纳管计数。
		var rawMeta string
		if err := store.Reader().QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='account.sync_live' AND resource=? ORDER BY id DESC LIMIT 1`, acc.ID).Scan(&rawMeta); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rawMeta, `"deferred_race_adoptions":1`) {
			t.Fatalf("同步审计缺少延后纳管记录：meta=%s", rawMeta)
		}
	})

	t.Run("通配空列表活跃抢卡延后纳管且终态或他号任务后恢复自动纳管", func(t *testing.T) {
		ctx := t.Context()
		now := time.Now().UTC().Truncate(time.Second)
		earlier := formatISOUTC(now.Add(-10 * time.Minute))
		upstream := stagedSyncResponse{
			balance: 100,
			rate:    9.59,
			nodes:   []colab.ListedAssignment{{Endpoint: "ep-wild-a100", Accelerator: "A100"}},
		}
		svc, store, _, _ := newTestEnv(t, core.ModeLive,
			WithClock(func() time.Time { return now }),
			WithColabClientFactory(func(string) (ColabAPI, error) { return upstream, nil }),
		)
		acc, err := svc.CreateAccount(ctx, AccountCreateInput{
			Alias: "通配测试号", Email: "wild-race@example.invalid", CUBalance: 100,
			CredentialsJSON: map[string]any{
				"access_token": "FAKE-V2276-WILD-TOK-TEST-ONLY",
				"expires_at":   now.Add(time.Hour).Format(time.RFC3339),
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks
			(id,name,mode,status,account_ids_json,created_at)
			VALUES ('race-v2276-wild','全池待启动实机竞速','live','pending','[]',?)`, earlier); err != nil {
			t.Fatal(err)
		}

		if _, err := svc.SyncAccount(ctx, acc.ID, "scheduler"); err != nil {
			t.Fatal(err)
		}
		var count int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-wild-a100'`, acc.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("通配空数组 pending 实机任务期间不得提前纳管，实得行数=%d", count)
		}

		// 仅标 cancelled 但 finished_at 仍为空属于手停排空收尾窗，必须继续拦截同步抢先纳管（BUG-02）。
		if _, err := store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='cancelled' WHERE id='race-v2276-wild'`); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.SyncAccount(ctx, acc.ID, "scheduler"); err != nil {
			t.Fatal(err)
		}
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-wild-a100'`, acc.ID).Scan(&count); err != nil {
			t.Fatal(err)
		}
		if count != 0 {
			t.Fatalf("手停排空收尾窗（cancelled 且 finished_at 为空）期间不得提前纳管，实得行数=%d", count)
		}

		// 写入 finished_at 彻底结清该任务，并插入他号活跃实机任务 + 本号模拟模式任务，均不应再阻塞本号正常自动纳管。
		if _, err := store.SQL.ExecContext(ctx, `UPDATE racer_tasks SET status='cancelled', finished_at=? WHERE id='race-v2276-wild'`, formatISOUTC(now)); err != nil {
			t.Fatal(err)
		}
		accJSON, _ := json.Marshal([]string{acc.ID})
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO racer_tasks (id,name,mode,status,account_ids_json,created_at) VALUES
			('race-other-acc','他号竞速','live','running','["acc-someone-else"]',?),
			('race-sim-same','本号模拟','simulated','running',?,?)`, earlier, string(accJSON), earlier); err != nil {
			t.Fatal(err)
		}

		if _, err := svc.SyncAccount(ctx, acc.ID, "scheduler"); err != nil {
			t.Fatal(err)
		}
		var adoptedID string
		if err := store.Reader().QueryRowContext(ctx, `SELECT id FROM pool_nodes WHERE account_id=? AND colab_endpoint='ep-wild-a100' AND status='running'`, acc.ID).Scan(&adoptedID); err != nil {
			t.Fatalf("实机抢卡结束后应恢复正常自动纳管：%v", err)
		}
		if !strings.HasPrefix(adoptedID, "node-colab-") {
			t.Fatalf("恢复自动纳管节点前缀异常：%s", adoptedID)
		}
	})
}
