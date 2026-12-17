package pool

import (
	"encoding/json"
	"testing"
	"time"
)

// TestS55M1701KeepAliveSessionGoneAuditChecksErrorAndTrimsFields 验证 M17-01（S55-P2-41）：
// 1）保活探测返回 SessionGone 写入 pool.keep_alive_session_gone 审计失败时必须回滚事务，不得丢弃防污染证据继续提交；
// 2）account_id 与 colab_endpoint 写入审计元数据前必须 strings.TrimSpace 裁剪且仅非空写入，
//
//	保障历史记录含首尾空白时仍能被 hasStoppedEndpointAtOrAfter 精确命中拦截。
func TestS55M1701KeepAliveSessionGoneAuditChecksErrorAndTrimsFields(t *testing.T) {
	t.Run("审计写入失败必须回滚保活回收停机事务", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 13, 0, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1701-err", "n-m1701-err", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='ep-m1701-err' WHERE id='n-m1701-err'`); err != nil {
			t.Fatal(err)
		}
		if _, err := e.store.SQL.ExecContext(ctx, `
			CREATE TRIGGER trg_s55_m1701_fail_ka_audit
			BEFORE INSERT ON audit_logs
			WHEN NEW.action = 'pool.keep_alive_session_gone'
			BEGIN
				SELECT RAISE(ABORT, 'inject_ka_audit_fail');
			END;`); err != nil {
			t.Fatal(err)
		}

		e.op.keepAliveResult = KeepAliveResult{SessionGone: true}
		hb, err := e.svc.HeartbeatNode(ctx, "n-m1701-err", "admin")
		if err != nil {
			t.Fatalf("HeartbeatNode 不应返回未封装错误：%v", err)
		}
		if hb.SessionGone {
			t.Fatalf("审计写入失败时事务必须回滚，不得回报 SessionGone=true：hb=%+v", hb)
		}
		var st string
		var vf int
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT status, verified_stopped FROM pool_nodes WHERE id='n-m1701-err'`).Scan(&st, &vf); err != nil {
			t.Fatal(err)
		}
		if st != "running" || vf != 0 {
			t.Fatalf("审计写入失败后节点必须保持 running/0，实得 %s/%d", st, vf)
		}
	})

	t.Run("含首尾空白的历史端点裁剪后写入审计并命中防污染卫兵", func(t *testing.T) {
		e := newPoolTestEnv(t)
		ctx := t.Context()
		now := time.Date(2026, 12, 18, 13, 10, 0, 0, time.UTC)
		e.svc.SetNowFunc(func() time.Time { return now })

		seedAccountAndColabNode(t, e.store, "acc-m1701-trim", "n-m1701-trim", 100, 1.96, now.Add(-time.Hour).Format(time.RFC3339), "")
		// 模拟历史记录 colab_endpoint 带首尾空白。
		if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET colab_endpoint='  ep-m1701-trim  ' WHERE id='n-m1701-trim'`); err != nil {
			t.Fatal(err)
		}

		e.op.keepAliveResult = KeepAliveResult{SessionGone: true}
		hb, err := e.svc.HeartbeatNode(ctx, "n-m1701-trim", "admin")
		if err != nil || !hb.SessionGone {
			t.Fatalf("保活回收失败：hb=%+v err=%v", hb, err)
		}

		var rawMeta string
		if err := e.store.SQL.QueryRowContext(ctx, `SELECT metadata_json FROM audit_logs WHERE action='pool.keep_alive_session_gone' AND resource='n-m1701-trim' ORDER BY created_at DESC LIMIT 1`).Scan(&rawMeta); err != nil {
			t.Fatal(err)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(rawMeta), &meta); err != nil {
			t.Fatal(err)
		}
		if got, _ := meta["colab_endpoint"].(string); got != "ep-m1701-trim" {
			t.Fatalf("pool.keep_alive_session_gone 元数据 colab_endpoint 未裁剪空白：got=%q raw=%s", got, rawMeta)
		}

		// 删除 pool_nodes 留痕行后验证防污染卫兵仍能凭裁剪后的审计元数据命中。
		if _, err := e.store.SQL.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id='n-m1701-trim'`); err != nil {
			t.Fatal(err)
		}
		hit, err := hasStoppedEndpointAtOrAfter(ctx, e.store.SQL, "acc-m1701-trim", "live", "ep-m1701-trim", now.Add(-time.Minute))
		if err != nil || !hit {
			t.Fatalf("裁剪后的保活回收审计应支撑 hasStoppedEndpointAtOrAfter 命中，hit=%v err=%v raw=%s", hit, err, rawMeta)
		}
	})
}
