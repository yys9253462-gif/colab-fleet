package pool

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type stopReceiptOperator struct {
	fakePoolOperator
	release func(context.Context, ReleaseRuntimeRequest) (bool, error)
}

func (o *stopReceiptOperator) ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (bool, error) {
	return o.release(ctx, req)
}

func stopReceiptFixture(t *testing.T) *poolTestEnv {
	t.Helper()
	env := newPoolTestEnv(t)
	start := time.Date(2026, 1, 2, 10, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return start.Add(time.Hour) })
	seedAccountAndColabNode(t, env.store, "a", "target", 100, 5, start.Format(time.RFC3339), "")
	seedAccountAndColabNode(t, env.store, "b", "other", 80, 2, start.Format(time.RFC3339), "")
	for _, id := range []string{"target", "other"} {
		modelName := "model-" + id
		allowedJSON := `["` + modelName + `"]`
		if _, err := env.store.SQL.Exec(`INSERT INTO gateway_keys(id,name,key_prefix,key_hash,allowed_models_json,scopes_json,rate_limit_rpm,enabled,created_at) VALUES (?,?,?,?,?,'["chat"]',60,1,?)`, id, id, id, id, allowedJSON, start.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.Exec(`INSERT INTO recipe_deployments(id,recipe_id,recipe_name,model_name,node_id,status,api_key_id,mode,created_at) VALUES (?,'test','测试',?,?,'running',?,'live',?)`, id, modelName, id, id, start.Format(time.RFC3339)); err != nil {
			t.Fatal(err)
		}
	}
	return env
}

type stoppedLocalState struct {
	nodes, running, keepalive, verified, onlineModels, enabled, ledger, audits int
	balance, remaining, cost, burn                                             float64
}

func readStopState(t *testing.T, env *poolTestEnv, id, account string) stoppedLocalState {
	t.Helper()
	var s stoppedLocalState
	err := env.store.Reader().QueryRow(`SELECT
		(SELECT COUNT(*) FROM pool_nodes WHERE id=?),
		(SELECT COUNT(*) FROM pool_nodes WHERE id=? AND status='running'),
		(SELECT COUNT(*) FROM pool_nodes WHERE id=? AND keep_alive_enabled=1),
		(SELECT COUNT(*) FROM pool_nodes WHERE id=? AND verified_stopped=1),
		(SELECT COUNT(*) FROM recipe_deployments WHERE node_id=? AND status='running'),
		(SELECT enabled FROM gateway_keys WHERE id=?),
		(SELECT COUNT(*) FROM ledger_records WHERE node_id=?),
		(SELECT COUNT(*) FROM audit_logs WHERE resource=? AND action='pool.node_stopped'),
		(SELECT cu_balance FROM accounts WHERE id=?),
		(SELECT SUM(remaining_cu) FROM cu_batches WHERE account_id=?),
		(SELECT COALESCE(SUM(cu_consumed),0) FROM ledger_records WHERE node_id=?),
		(SELECT burn_rate_per_hour FROM accounts WHERE id=?)`, id, id, id, id, id, id, id, id, account, account, id, account).Scan(&s.nodes, &s.running, &s.keepalive, &s.verified, &s.onlineModels, &s.enabled, &s.ledger, &s.audits, &s.balance, &s.remaining, &s.cost, &s.burn)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestStopNodeRecordsAcceptedReleaseAfterDisconnect(t *testing.T) {
	for _, tc := range []struct {
		name              string
		verified, enforce bool
		err               error
	}{
		{"已确认释放", true, true, nil}, {"已接收但未复核", false, false, nil},
		{"要求复核但没有确认", false, true, nil}, {"上游拒绝释放", false, false, errors.New("模拟上游拒绝")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := stopReceiptFixture(t)
			ctx, disconnect := context.WithCancel(t.Context())
			defer disconnect()
			before := readStopState(t, env, "target", "a")
			other := readStopState(t, env, "other", "b")
			env.svc.operator = &stopReceiptOperator{release: func(context.Context, ReleaseRuntimeRequest) (bool, error) {
				disconnect()
				return tc.verified, tc.err
			}}
			res, err := env.svc.StopNode(ctx, "target", StopNodeRequest{EnforceDoubleCheck: &tc.enforce}, "test")
			state := readStopState(t, env, "target", "a")
			if tc.err != nil || tc.enforce && !tc.verified {
				if err == nil || state != before {
					t.Errorf("未获准的释放不应停用路由或结算，状态=%+v，错误=%v", state, err)
				}
				return
			}
			wantVerified := 0
			// An accepted release is not proof that billing has ended.
			wantBurn := 5.0
			if tc.verified {
				wantVerified = 1
				wantBurn = 0
			}
			if err != nil || !res.OK || res.VerifiedStopped != tc.verified || res.SettledCU != 5 || res.CascadedDeployments != 1 {
				t.Errorf("已接收的释放没有正确回执：已验证=%t，结算=%.2f，模型=%d，错误=%v", res.VerifiedStopped, res.SettledCU, res.CascadedDeployments, err)
			}
			// 实机已确认停机节点在 72 小时对账结算窗内保留为 status='stopped', verified_stopped=1。
			if state.nodes != 1 || state.running != 0 || state.keepalive != 0 || state.verified != wantVerified || state.onlineModels != 0 || state.enabled != 0 || state.ledger != 1 || state.cost != 5 || state.balance != 95 || state.remaining != 95 || state.burn != wantBurn || state.audits != 1 {
				t.Errorf("远端释放后的本地记录不一致：%+v", state)
			}
			if got := readStopState(t, env, "other", "b"); got != other {
				t.Error("清理已释放节点改变了其他卡的模型或账本")
			}
			if !tc.verified {
				env.svc.operator = &stopReceiptOperator{release: func(context.Context, ReleaseRuntimeRequest) (bool, error) { return true, nil }}
				again, err := env.svc.StopNode(t.Context(), "target", StopNodeRequest{}, "test")
				after := readStopState(t, env, "target", "a")
				if err != nil || !again.VerifiedStopped || again.SettledCU != 0 || again.CascadedDeployments != 0 || after.ledger != 1 || after.balance != 95 || after.remaining != 95 || after.cost != 5 || after.nodes != 1 || after.verified != 1 || after.burn != 0 {
					t.Errorf("再次确认不应重复结算且应保留 72 小时对账留痕：%+v，错误=%v", after, err)
				}
			}
		})
	}
}

func TestStopNodeDelayedReceiptDoesNotRepeatConfirmedStop(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		oldVerified, newVerified bool
	}{
		{"未确认回执晚于确认", false, true}, {"两次均已确认", true, true}, {"两次均仅接收", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := stopReceiptFixture(t)
			var calls atomic.Int32
			entered, release := make(chan struct{}), make(chan struct{})
			resume := sync.OnceFunc(func() { close(release) })
			defer resume()
			env.svc.operator = &stopReceiptOperator{release: func(context.Context, ReleaseRuntimeRequest) (bool, error) {
				if calls.Add(1) == 1 {
					close(entered)
					<-release
					return tc.oldVerified, nil
				}
				return tc.newVerified, nil
			}}
			type response struct {
				res StopNodeResult
				err error
			}
			late := make(chan response, 1)
			off := false
			go func() {
				res, err := env.svc.StopNode(t.Context(), "target", StopNodeRequest{EnforceDoubleCheck: &off}, "test-old")
				late <- response{res, err}
			}()
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("首个释放未抵达模拟节点")
			}
			first, err := env.svc.StopNode(t.Context(), "target", StopNodeRequest{EnforceDoubleCheck: &tc.newVerified}, "test-new")
			if err != nil || first.VerifiedStopped != tc.newVerified {
				t.Fatal("较新的释放未成功")
			}
			before := readStopState(t, env, "target", "a")
			resume()
			old := <-late
			after := readStopState(t, env, "target", "a")
			if before != after || after.ledger != 1 || after.audits != 1 {
				t.Errorf("迟到回执再次结算或写了重复停机审计：之前 %+v，之后 %+v", before, after)
			}
			if old.err == nil && (old.res.VerifiedStopped != tc.newVerified || old.res.SettledCU != 0 || tc.newVerified && strings.Contains(old.res.Message, "尚待确认")) {
				t.Error("迟到回执未返回当前停机状态")
			}
			if old.err != nil && !(tc.newVerified && !tc.oldVerified && errors.Is(old.err, ErrNodeNotFound)) {
				t.Errorf("重复确认返回意外错误：%v", old.err)
			}
		})
	}
}
