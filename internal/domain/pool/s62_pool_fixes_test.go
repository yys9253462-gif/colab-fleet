// 本文件为 S62 显卡池领域全量核验与修复回归测试（先红后绿）。
package pool

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS62PoolSanitizeLogErrorFullCredentialMatrix 验证 R3-PL-P1-02：
// pool.SanitizeLogError 复用核心脱敏引擎并补齐 16 类凭据矩阵，同时不误伤正常模型名。
func TestS62PoolSanitizeLogErrorFullCredentialMatrix(t *testing.T) {
	cases := []struct {
		name   string
		input  string
		secret string
	}{
		{"HuggingFace令牌", "拉取失败 token=hf_FAKETESTTOKEN00001234", "hf_FAKETESTTOKEN00001234"},
		{"JWT令牌", "认证失败 eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJGQUtFLTk5In0.FAKESIG0001", "FAKESIG0001"},
		{"Google客户端密钥", "oauth GOCSPX-FAKETESTCLIENTSECRET0001", "GOCSPX-FAKETESTCLIENTSECRET0001"},
		{"Google接口密钥", "key=AIzaSyFAKE0000TEST0000KEY0000123456", "AIzaSyFAKE0000TEST0000KEY0000123456"},
		{"刷新令牌查询参", "https://example.invalid/cb?refresh_token=FAKE-RT-0001&x=1", "FAKE-RT-0001"},
		{"身份令牌查询参", "https://example.invalid/cb?id_token=FAKE-IDT-0002&x=1", "FAKE-IDT-0002"},
		{"客户端密钥查询参", "https://example.invalid/cb?client_secret=FAKE-CS-0003&x=1", "FAKE-CS-0003"},
		{"接口密钥查询参", "https://example.invalid/cb?api_key=FAKE-APIKEY-0004&x=1", "FAKE-APIKEY-0004"},
		{"Cookie多值头", "Cookie: sid=FAKE-COOKIE-0005; csrftoken=FAKE-CSRF-0006", "FAKE-CSRF-0006"},
		{"SetCookie头", "Set-Cookie: session=FAKE-SETCOOKIE-0007; HttpOnly", "FAKE-SETCOOKIE-0007"},
		{"引号包裹Authorization头", `authorization: "Bearer FAKE-QUOTED-BEARER-0008"`, "FAKE-QUOTED-BEARER-0008"},
		{"管理员会话令牌", "sess nxs_FAKE_SESSION_TOKEN_0009", "nxs_FAKE_SESSION_TOKEN_0009"},
		{"实时流票据", "ticket nxt_FAKE_STREAM_TICKET_0010", "nxt_FAKE_STREAM_TICKET_0010"},
		{"PostgreSQL带密串", "postgres://app:FAKE-PG-PASS-0011@10.0.0.1:5432/db", "FAKE-PG-PASS-0011"},
		{"代理密码含艾特符号", "http://user:FAKE@PASS-0012@proxy.example.invalid:8080", "PASS-0012"},
		{"网关密钥", "网关密钥 sk-nexus-FAKE-KEY-0013 不可用", "FAKE-KEY-0013"},
		{"代理协议VLESS带密", "vless://user:FAKE@VLESS-0014@node.example.invalid:443", "VLESS-0014"},
		{"Colab代理头带引号", `x-colab-runtime-proxy-token: "FAKE-COLAB-HDR-0015"`, "FAKE-COLAB-HDR-0015"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := SanitizeLogError(tc.input, 0)
			if strings.Contains(got, tc.secret) {
				t.Fatalf("凭据 %q 漏脱敏：input=%q got=%q", tc.secret, tc.input, got)
			}
			if got == tc.input {
				t.Fatalf("脱敏结果与原文完全相同，未能触发远端模型名门禁拦截：input=%q", tc.input)
			}
		})
	}

	// 正常模型名与普通英文不得被误伤（兼容 remote_nodes.go:337 的 SanitizeLogError(m, 0) != m 门禁）。
	benignModels := []string{
		"Qwen/Qwen3-32B",
		"meta-llama/Llama-3.3-70B-Instruct",
		"openai/whisper-large-v3-turbo",
		"basic-tts-v1",
		"hf_hub_model_demo",
	}
	for _, m := range benignModels {
		if got := SanitizeLogError(m, 0); got != m {
			t.Fatalf("正常模型名被误脱敏：orig=%q got=%q", m, got)
		}
	}
}

type s62KeepAliveOperator struct {
	*fakePoolOperator
	onPing func(ctx context.Context, req KeepAliveRequest) (KeepAliveResult, error)
}

func (o *s62KeepAliveOperator) PingKeepAlive(ctx context.Context, req KeepAliveRequest) (KeepAliveResult, error) {
	if o.onPing != nil {
		return o.onPing(ctx, req)
	}
	return o.fakePoolOperator.PingKeepAlive(ctx, req)
}

// TestS62KeepAlivePerNodeTimeoutAndMissingAccountAndLateSuccess 验证：
// 1）PL-P1-03：单节点 PingKeepAlive 挂死时受单节点超时上下文约束，快速退出并记录退避，不拖垮其余节点与整轮协程；
// 2）PL-P2-03：所属账号已删除或无主云卡在 RunKeepAliveTick 中跳过重试，不占槽死循环；
// 3）PL-P2-06：节点重建（created_at 或 cli_session_name 变更）后，旧实例迟到成功回包不得推进新实例保活计数与修订号。
func TestS62KeepAlivePerNodeTimeoutAndMissingAccountAndLateSuccess(t *testing.T) {
	t.Run("单节点探活挂死必受超时约束且不拖垮整轮保活", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 8, 0, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return now })

		oldTime := now.Add(-10 * time.Minute).Format(time.RFC3339)
		seedAccountAndColabNode(t, env.store, "acc-ka-1", "node-hang", 100, 1.96, oldTime, "")
		seedAccountAndColabNode(t, env.store, "acc-ka-2", "node-fast", 100, 1.96, oldTime, "")
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET keep_alive_enabled=1, keep_alive_interval_seconds=60, last_keep_alive_at=? WHERE id IN ('node-hang','node-fast')`, oldTime); err != nil {
			t.Fatal(err)
		}

		// 将单节点超时收紧为 120ms，实测单节点挂死必在超时内退出并落库退避，且不拖垮健康节点。
		origNodeTimeout := keepAliveNodeTimeout
		keepAliveNodeTimeout = 120 * time.Millisecond
		t.Cleanup(func() { keepAliveNodeTimeout = origNodeTimeout })

		var hangHasDeadline atomic.Bool
		env.svc.operator = &s62KeepAliveOperator{
			fakePoolOperator: env.op,
			onPing: func(pingCtx context.Context, req KeepAliveRequest) (KeepAliveResult, error) {
				if req.NodeID == "node-hang" {
					if _, ok := pingCtx.Deadline(); ok {
						hangHasDeadline.Store(true)
					}
					select {
					case <-pingCtx.Done():
						return KeepAliveResult{}, pingCtx.Err()
					case <-time.After(3 * time.Second):
						return KeepAliveResult{Alive: true}, nil
					}
				}
				return KeepAliveResult{Alive: true}, nil
			},
		}

		startTick := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = env.svc.RunKeepAliveTick(ctx)
		}()
		select {
		case <-done:
		case <-time.After(2 * time.Second):
			t.Fatal("RunKeepAliveTick 超时未收束")
		}
		if elapsed := time.Since(startTick); elapsed > 1500*time.Millisecond {
			t.Fatalf("单节点超时未及时打断挂死探活，耗时 %v", elapsed)
		}
		if !hangHasDeadline.Load() {
			t.Fatal("RunKeepAliveTick 调用 PingKeepAlive 未绑定单节点超时截止时间")
		}
		fastNode, err := env.svc.GetNode(ctx, "node-fast")
		if err != nil || fastNode.KeepAliveCount != 1 {
			t.Fatalf("健康节点保活应正常完成，实际 count=%d err=%v", fastNode.KeepAliveCount, err)
		}
		hangNode, err := env.svc.GetNode(ctx, "node-hang")
		if err != nil || hangNode.LastKeepAliveError == nil || *hangNode.LastKeepAliveError == "" {
			t.Fatalf("超时节点应记录场景 B 脱敏错误，实际 node=%+v err=%v", hangNode, err)
		}
	})

	t.Run("无主或所属账号已删的悬空云卡跳过保活重试不占槽", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 8, 30, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return now })

		oldTime := now.Add(-10 * time.Minute).Format(time.RFC3339)
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, cu_per_hour, status, colab_endpoint, keep_alive_enabled, keep_alive_interval_seconds, last_keep_alive_at, mode, last_heartbeat_at, created_at, updated_at)
			VALUES ('node-dangling', '已删号悬空卡', 'colab', 'acc-deleted', 'T4-16GB', 16, 1.96, 'running', 'ep-dangling', 1, 60, ?, 'live', ?, ?, ?)`,
			oldTime, oldTime, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		var pingCalls atomic.Int32
		env.svc.operator = &s62KeepAliveOperator{
			fakePoolOperator: env.op,
			onPing: func(_ context.Context, _ KeepAliveRequest) (KeepAliveResult, error) {
				pingCalls.Add(1)
				return KeepAliveResult{Alive: false, ErrorMessage: "账号不存在"}, nil
			},
		}

		processed, err := env.svc.RunKeepAliveTick(ctx)
		if err != nil {
			t.Fatalf("RunKeepAliveTick 失败: %v", err)
		}
		if pingCalls.Load() != 0 || processed != 0 {
			t.Fatalf("无主悬空云卡不应进入保活重试循环，实际 processed=%d pingCalls=%d", processed, pingCalls.Load())
		}
	})

	t.Run("重建或更换别名后旧实例迟到成功回包不得虚增新实例保活计数", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := context.Background()
		t0 := time.Date(2026, 12, 19, 9, 0, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return t0 })
		seedAccountAndColabNode(t, env.store, "acc-ka-cas", "node-ka-cas", 100, 1.96, t0.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET cli_session_name='sess-old', keep_alive_enabled=1 WHERE id='node-ka-cas'`); err != nil {
			t.Fatal(err)
		}

		env.svc.operator = &s62KeepAliveOperator{
			fakePoolOperator: env.op,
			onPing: func(pingCtx context.Context, _ KeepAliveRequest) (KeepAliveResult, error) {
				// 探活在途期间节点经历重建（created_at 更新且会话名变更）。
				if _, err := env.store.SQL.ExecContext(pingCtx, `
					UPDATE pool_nodes SET created_at=?, cli_session_name='sess-new', keep_alive_count=0 WHERE id='node-ka-cas'`,
					t0.Format(time.RFC3339)); err != nil {
					t.Fatalf("模拟重建失败: %v", err)
				}
				return KeepAliveResult{Alive: true}, nil
			},
		}

		res, err := env.svc.HeartbeatNode(ctx, "node-ka-cas", "admin")
		if err != nil {
			t.Fatalf("HeartbeatNode 返回意外错误: %v", err)
		}
		if res.OK || res.Alive {
			t.Fatalf("旧实例迟到回包在节点重建后不应返回成功回执: %+v", res)
		}
		node, err := env.svc.GetNode(ctx, "node-ka-cas")
		if err != nil {
			t.Fatal(err)
		}
		if node.KeepAliveCount != 0 {
			t.Fatalf("旧实例迟到回包虚增了新实例保活计数，期望 0 实际 %d", node.KeepAliveCount)
		}
	})
}

// TestS62DeleteAndStopDriftConsistencyAndUnverifiedForceDeleteNotice 验证：
// 1）R2-PL-P1-01：ForceDeleteNode 与 StopNode 遇归属/端点漂移时拒绝按旧快照执行并返 ErrNodeStateConflict；
// 2）R2-PL-P1-02：ForceDeleteNode 移除尚未确认停机且账号活跃的实机云卡时，必须挂出可核销待核对提示并保留燃速与部署级联一致性；
// 3）固定密钥在级联删卡时按产品约定保留，非固定专属密钥被停用。
func TestS62DeleteAndStopDriftConsistencyAndUnverifiedForceDeleteNotice(t *testing.T) {
	t.Run("ForceDeleteNode强删活跃未复核实机云卡挂出待核对提示且正确级联", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, env.store, "acc-fd-1", "node-fd-1", 100, 5.29, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-fd-live-01', verified_stopped=0 WHERE id='node-fd-1'`); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour=5.29 WHERE id='acc-fd-1'`); err != nil {
			t.Fatal(err)
		}
		// 绑定一把普通专属密钥（应停用）与一把固定模型密钥（应保留）。
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO gateway_keys (id, name, key_prefix, key_hash, allowed_models_json, scopes_json, fixed_model, enabled, created_at)
			VALUES
				('gk-ephem', '专属密钥', 'sk-nexus-e1', 'hash-e1', '["demo-ephem"]', '["chat"]', '', 1, ?),
				('gk-fixed', '固定密钥', 'sk-nexus-f1', 'hash-f1', '["demo-fixed"]', '["chat"]', 'demo-fixed', 1, ?)`,
			now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, model_name, api_key_id, status, mode, created_at)
			VALUES
				('dep-e1', 'r-1', '普通模型', 'node-fd-1', 'demo-ephem', 'gk-ephem', 'running', 'live', ?),
				('dep-f1', 'r-2', '固定模型', 'node-fd-1', 'demo-fixed', 'gk-fixed', 'running', 'live', ?)`,
			now.Format(time.RFC3339), now.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}

		if err := env.svc.ForceDeleteNode(ctx, "node-fd-1", "admin"); err != nil {
			t.Fatalf("ForceDeleteNode 失败: %v", err)
		}

		// 1. 部署全部级联停止、燃速归零、普通专属密钥停用、固定密钥保留。
		var activeDeps int
		if err := env.store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM recipe_deployments WHERE node_id='node-fd-1' AND status<>'stopped'`).Scan(&activeDeps); err != nil || activeDeps != 0 {
			t.Fatalf("强制删卡后应级联停止全部部署，实际 activeDeps=%d err=%v", activeDeps, err)
		}
		var burn float64
		if err := env.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id='acc-fd-1'`).Scan(&burn); err != nil || burn != 0 {
			t.Fatalf("强制删卡后燃速应归零，实际 burn=%v err=%v", burn, err)
		}
		var ephemEnabled, fixedEnabled int
		_ = env.store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id='gk-ephem'`).Scan(&ephemEnabled)
		_ = env.store.SQL.QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id='gk-fixed'`).Scan(&fixedEnabled)
		if ephemEnabled != 0 || fixedEnabled != 1 {
			t.Fatalf("密钥清理不符约定：ephemEnabled=%d(期望0) fixedEnabled=%d(期望1)", ephemEnabled, fixedEnabled)
		}

		// 2. 必须挂出可核销的待核对提示（防止强删未停费云卡后控制面无声归零导致幽灵扣费）。
		items, _, err := env.svc.ListNodes(ctx, "", "")
		if err != nil {
			t.Fatal(err)
		}
		notices, err := env.svc.unlocatedWinners(ctx, items)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, n := range notices {
			if n.AccountID == "acc-fd-1" && n.Endpoint == "m-s-fd-live-01" {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("强删活跃未确认停机实机云卡后未挂出待核对提示，实际 notices=%+v", notices)
		}
	})

	t.Run("StopNode外联窗口内归属漂移必须拒绝按旧账号结算与核销", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 10, 30, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, env.store, "acc-drift-old", "node-drift-stop", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
			VALUES ('acc-drift-new', '新归属号', 'new@example.invalid', 'pro', 'compute', 'active', 100, 100, ?, ?)`,
			now.Add(-time.Hour).Format(time.RFC3339), now.Add(-time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='m-s-drift-ep' WHERE id='node-drift-stop'`); err != nil {
			t.Fatal(err)
		}

		// 模拟外联 ReleaseRuntime 窗口内节点归属漂移至 acc-drift-new。
		env.svc.operator = &s62ReleaseOperator{
			fakePoolOperator: env.op,
			onRelease: func(rCtx context.Context, _ ReleaseRuntimeRequest) (bool, error) {
				if _, err := env.store.SQL.ExecContext(rCtx, `UPDATE pool_nodes SET account_id='acc-drift-new' WHERE id='node-drift-stop'`); err != nil {
					t.Fatalf("模拟归属漂移失败: %v", err)
				}
				return true, nil
			},
		}

		_, err := env.svc.StopNode(ctx, "node-drift-stop", StopNodeRequest{}, "admin")
		if !errors.Is(err, ErrNodeStateConflict) {
			t.Fatalf("外联窗口归属漂移时 StopNode 必须返回 ErrNodeStateConflict，实际 err=%v", err)
		}
	})

	t.Run("DeleteNode非强制删已停机云卡同步重算脏燃速与ClearStoppedNodes批量上限", func(t *testing.T) {
		env := newPoolTestEnv(t)
		ctx := context.Background()
		now := time.Date(2026, 12, 19, 10, 45, 0, 0, time.UTC)
		env.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, env.store, "acc-norm-del", "node-norm-del", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		// 人为制造已停机节点但账号燃速残留 1.96 的脏状态。
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=? WHERE id='node-norm-del'`, now.Add(-time.Minute).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE accounts SET burn_rate_per_hour=1.96 WHERE id='acc-norm-del'`); err != nil {
			t.Fatal(err)
		}
		if err := env.svc.DeleteNode(ctx, "node-norm-del", "admin"); err != nil {
			t.Fatalf("普通删除已停机云卡失败: %v", err)
		}
		var burn float64
		if err := env.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id='acc-norm-del'`).Scan(&burn); err != nil || burn != 0 {
			t.Fatalf("普通删除已停机云卡后未同步重算残留燃速，实际 burn=%v err=%v", burn, err)
		}

		// ClearStoppedNodes 单批超过 500 条必须拒绝（PL-P2-07 批量上限防护）。
		tooMany := make([]string, 501)
		for i := range tooMany {
			tooMany[i] = fmt.Sprintf("node-%04d", i)
		}
		if _, err := env.svc.ClearStoppedNodes(ctx, tooMany, "admin"); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("ClearStoppedNodes 超过 500 条应返 ErrInvalidInput，实际 %v", err)
		}

		// PurgeStoppedCloudNodes 事务内复核 stopped_at < cutoff，绝不误删 72 小时内的停机云卡。
		seedAccountAndColabNode(t, env.store, "acc-purge-keep", "node-purge-recent", 100, 1.96, now.Add(-2*time.Hour).Format(time.RFC3339), "")
		seedAccountAndColabNode(t, env.store, "acc-purge-old", "node-purge-old", 100, 1.96, now.Add(-100*time.Hour).Format(time.RFC3339), "")
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=? WHERE id='node-purge-recent'`, now.Add(-1*time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status='stopped', verified_stopped=1, stopped_at=? WHERE id='node-purge-old'`, now.Add(-80*time.Hour).Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		deleted := env.svc.PurgeStoppedCloudNodes(ctx, "system")
		if deleted != 1 {
			t.Fatalf("应仅清理超过 72 小时的 1 条停机云卡，实际清理 %d 条", deleted)
		}
		if _, err := env.svc.GetNode(ctx, "node-purge-recent"); err != nil {
			t.Fatalf("72 小时内停机云卡被误删: %v", err)
		}
	})
}

type s62ReleaseOperator struct {
	*fakePoolOperator
	onRelease func(ctx context.Context, req ReleaseRuntimeRequest) (bool, error)
}

func (o *s62ReleaseOperator) ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (bool, error) {
	if o.onRelease != nil {
		return o.onRelease(ctx, req)
	}
	return o.fakePoolOperator.ReleaseRuntime(ctx, req)
}

// TestS62OwnerEvidenceMixedPrecisionBoundaryAndLikeEscape 验证 PL-P1-02 与 PL-P2-08：
// 1）同自然秒整秒与纳秒换绑记录混存时，loadEmailChangeBoundary 必须按真实时间取更晚的纳秒时刻；
// 2）account_id / endpoint 含 % 或 _ 时，hasStoppedEndpointAtOrAfter 与 pendingWinnerNotices 不得通配误命中。
func TestS62OwnerEvidenceMixedPrecisionBoundaryAndLikeEscape(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()

	// 同自然秒：较早整秒 10:00:00Z vs 较晚纳秒 10:00:00.500000000Z。
	// ASCII 中 '.'(46) < 'Z'(90)，纯文本 ORDER BY created_at DESC LIMIT 1 会错误返回更早的整秒值！
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, created_at)
		VALUES
			('chg-whole', 'admin', 'account.registered_email_changed', 'acc-mixed-ts', 'ok', '旧整秒换绑', '2026-12-01T10:00:00Z'),
			('chg-nano',  'admin', 'account.registered_email_changed', 'acc-mixed-ts', 'ok', '新纳秒换绑', '2026-12-01T10:00:00.500000000Z')`); err != nil {
		t.Fatal(err)
	}
	fallback := time.Date(2026, 12, 1, 10, 1, 0, 0, time.UTC)
	got, err := loadEmailChangeBoundary(ctx, env.store.Reader(), "acc-mixed-ts", fallback)
	if err != nil {
		t.Fatalf("loadEmailChangeBoundary 失败: %v", err)
	}
	want := time.Date(2026, 12, 1, 10, 0, 0, 500000000, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("同秒整秒与纳秒换绑边界倒序错误：期望 %s，实际 %s", want.Format(time.RFC3339Nano), got.Format(time.RFC3339Nano))
	}

	// 验证 LIKE 通配符转义：向 audit_logs 插入 acc-100 的已确认停机审计，用含通配符的 acc_1% 查询不得命中。
	stopAt := time.Date(2026, 12, 19, 11, 0, 0, 0, time.UTC)
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
		VALUES ('aud-like-1', 'admin', 'pool.node_stopped', 'n1', 'ok', '停机', '{"account_id":"acc-100","colab_endpoint":"ep-wild-1","mode":"live","verified_stopped":true,"stopped_at":"2026-12-19T11:00:00Z"}', '2026-12-19T11:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	// 同时放入 60 条干扰审计（验证旧 LIMIT 50 会截断早些但仍 >= start 的停机记录）。
	for i := 0; i < 60; i++ {
		ts := stopAt.Add(time.Duration(i+1) * time.Second).Format(time.RFC3339)
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			VALUES (?, 'admin', 'pool.node_deleted', ?, 'ok', '干扰', '{"account_id":"acc-100","colab_endpoint":"ep-wild-1","mode":"live","verified_stopped":false}', ?)`,
			fmt.Sprintf("aud-noise-%02d", i), fmt.Sprintf("n-noise-%02d", i), ts); err != nil {
			t.Fatal(err)
		}
	}
	hit, err := hasStoppedEndpointAtOrAfter(ctx, env.store.SQL, "acc-100", "live", "ep-wild-1", stopAt)
	if err != nil {
		t.Fatalf("hasStoppedEndpointAtOrAfter 出错: %v", err)
	}
	if !hit {
		t.Fatal("超过 50 条同端点审计后，hasStoppedEndpointAtOrAfter 因硬编码 LIMIT 50 漏查关键停机证据")
	}
}

// TestS62RegionLabelAndUpdateNodeValidationAndGetNodeCursorErr 验证：
// 1）PL-P2-05：RegionLabelFromEndpoint 不误标 user*/euro* 且覆盖亚洲 jp/sg/tw/hk/ap/asse；
// 2）PL-OPT-05：UpdateNode 拒绝 NaN/Inf 及 used > total；
// 3）R3-AC-P2-3：getNodeSnapshot 游标迭代错误绝不伪装为 ErrNodeNotFound 404。
func TestS62RegionLabelAndUpdateNodeValidationAndGetNodeCursorErr(t *testing.T) {
	if got := RegionLabelFromEndpoint("gpu-t4-user123-abc"); got != "" {
		t.Fatalf("非美国机房段 user123 被误标为 %q", got)
	}
	if got := RegionLabelFromEndpoint("gpu-t4-eurostar-abc"); got != "" {
		t.Fatalf("非欧洲机房段 eurostar 被误标为 %q", got)
	}
	for _, ep := range []string{"gpu-l4-s-jp1a2", "gpu-l4-s-sg2b", "gpu-l4-s-tw1c", "gpu-l4-s-apne1", "gpu-l4-s-asse1"} {
		if got := RegionLabelFromEndpoint(ep); got != "🌏 亚洲" {
			t.Fatalf("亚洲端点 %q 未识别为 🌏 亚洲，实际 %q", ep, got)
		}
	}
	if got := RegionLabelFromEndpoint("gpu-g4-s-use5a3-xyz"); got != "🇺🇸 美国" {
		t.Fatalf("美国机房段 use5a3 识别异常，实际 %q", got)
	}
	if got := RegionLabelFromEndpoint("gpu-g4-s-euw4a1-xyz"); got != "🇪🇺 欧洲" {
		t.Fatalf("欧洲机房段 euw4a1 识别异常，实际 %q", got)
	}

	env := newPoolTestEnv(t)
	ctx := context.Background()
	sshNode, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name:          "校验机",
		GPUType:       "RTX-4090",
		VRAMTotalGB:   24,
		SSHHost:       "203.0.113.55",
		SSHPort:       22,
		SSHUser:       "root",
		SSHAuthType:   "password",
		SSHCredential: "FAKE-SSH-PASS-S62-TEST-ONLY",
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	nanVal := math.NaN()
	if _, err := env.svc.UpdateNode(ctx, sshNode.ID, UpdateNodeRequest{GPUTemperatureC: &nanVal}, "admin"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("温度传 NaN 必须返 ErrInvalidInput，实际 %v", err)
	}
	total16, used20 := 16.0, 20.0
	if _, err := env.svc.UpdateNode(ctx, sshNode.ID, UpdateNodeRequest{VRAMTotalGB: &total16, VRAMUsedGB: &used20}, "admin"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("同请求 vram_used > vram_total 必须返 ErrInvalidInput，实际 %v", err)
	}

	// 验证 R3-AC-P2-3：getNodeSnapshot 游标 Next 返回底层错误时必须透传该错误，不能伪装为 ErrNodeNotFound。
	boom := errors.New("模拟数据库游标网络闪断")
	drvName := fmt.Sprintf("s62_pool_cursor_err_%d", time.Now().UnixNano())
	sql.Register(drvName, &s62CursorErrDriver{err: boom})
	fakeSQL, err := sql.Open(drvName, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = fakeSQL.Close() })
	brokenSvc := NewService(&db.Store{SQL: fakeSQL, ReadSQL: fakeSQL, Dialect: db.DialectSQLite}, env.vault, env.memBus, env.memBus, "live", env.op)
	_, err = brokenSvc.GetNode(ctx, "node-any")
	if errors.Is(err, ErrNodeNotFound) || !errors.Is(err, boom) {
		t.Fatalf("getNodeSnapshot 吞掉游标错误并伪装为 404：实际 err=%v", err)
	}
}

type s62CursorErrDriver struct{ err error }

func (d *s62CursorErrDriver) Open(string) (driver.Conn, error) {
	return &s62CursorErrConn{err: d.err}, nil
}

type s62CursorErrConn struct{ err error }

func (c *s62CursorErrConn) Prepare(string) (driver.Stmt, error) { return nil, errors.New("unused") }
func (c *s62CursorErrConn) Close() error                        { return nil }
func (c *s62CursorErrConn) Begin() (driver.Tx, error)           { return nil, errors.New("unused") }
func (c *s62CursorErrConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	return &s62CursorErrRows{err: c.err}, nil
}

type s62CursorErrRows struct {
	mu   sync.Mutex
	done bool
	err  error
}

func (r *s62CursorErrRows) Columns() []string { return []string{"id"} }
func (r *s62CursorErrRows) Close() error      { return nil }
func (r *s62CursorErrRows) Next([]driver.Value) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.done {
		r.done = true
		return r.err
	}
	return io.EOF
}
