package pool

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

type reconcileOperator struct {
	fakePoolOperator
	check func(account, endpoint string) (bool, error)
}

func (o *reconcileOperator) ConfirmRuntimeAbsent(_ context.Context, account, endpoint string) (bool, error) {
	return o.check(account, endpoint)
}

func TestReconcileOneCloudNode(t *testing.T) {
	for _, state := range []string{"running", "orphan", "stopped", "error"} {
		t.Run(state, func(t *testing.T) {
			env := stopReceiptFixture(t)
			if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET status=?,cli_session_name='' WHERE id='target'", state); err != nil {
				t.Fatal(err)
			}
			op := &reconcileOperator{}
			called := 0
			op.check = func(account, ep string) (bool, error) {
				called++
				if account != "a" || ep != "m-s-target" {
					t.Fatalf("核对了错误账号或实例：%s %s", account, ep)
				}
				return true, nil
			}
			env.svc.operator = op
			before := readStopState(t, env, "other", "b")
			path := "/api/pool/nodes/target/reconcile"
			if r := env.doJSON(t, http.MethodPost, path, nil, false); r.Code != 401 || called != 0 {
				t.Fatalf("未登录应为 401，得到 %d，核对次数 %d", r.Code, called)
			}
			r := env.doJSON(t, http.MethodPost, path, nil, true)
			var result struct {
				Removed, Online bool
				Message         string
			}
			if r.Code != 200 || json.Unmarshal(r.Body.Bytes(), &result) != nil || !result.Removed || result.Online || result.Message == "" {
				t.Fatalf("核对未成功：%d %s", r.Code, r.Body.String())
			}
			got := readStopState(t, env, "target", "a")
			// P-10：实机模式核对确认云卡已消失后，转入 72 小时停机护账留痕（不直接物理删行）；
			// 非 stopped 态同步补做停机结算，待复核 stopped 态仅升级 verified_stopped=1 不重复结算。
			wantLedger := 1
			wantBalance := 95.0
			if state == "stopped" {
				wantLedger = 0
				wantBalance = 100.0
			}
			if got.nodes != 1 || got.running != 0 || got.keepalive != 0 || got.verified != 1 || got.onlineModels != 0 || got.enabled != 0 || got.ledger != wantLedger || got.burn != 0 || got.balance != wantBalance || got.remaining != wantBalance {
				t.Fatalf("核对转入 72h 护账留痕或结算异常：%+v (wantLedger=%d wantBal=%.1f)", got, wantLedger, wantBalance)
			}
			var stoppedAt string
			if err := env.store.Reader().QueryRow("SELECT stopped_at FROM pool_nodes WHERE id='target'").Scan(&stoppedAt); err != nil || stoppedAt == "" {
				t.Fatalf("核对转停机必须写入不可变 stopped_at，实际=%q err=%v", stoppedAt, err)
			}
			requireClearCount(t, env, 1, "SELECT count(*) FROM audit_logs WHERE resource='target' AND action='pool.node_reconciled'")
			if readStopState(t, env, "other", "b") != before {
				t.Fatal("影响了其他卡")
			}
			// 对已确认停机的 72h 留痕卡再次调用核对：不访问云端，直接物理清理；第三次返回 404。
			second := env.doJSON(t, http.MethodPost, path, nil, true)
			if second.Code != 200 || called != 1 || op.releaseCalls != 0 || op.keepAliveCalls != 0 {
				t.Fatalf("二次清理已确认停机留痕应不访云端并成功，实际 HTTP %d called=%d", second.Code, called)
			}
			requireClearCount(t, env, 0, "SELECT count(*) FROM pool_nodes WHERE id='target'")
			requireClearCount(t, env, 1, "SELECT count(*) FROM audit_logs WHERE resource='target' AND action='pool.node_deleted'")
			if again := env.doJSON(t, http.MethodPost, path, nil, true); again.Code != 404 || called != 1 || op.releaseCalls != 0 || op.keepAliveCalls != 0 {
				t.Fatalf("清理应仅核对一次，不能下发停卡或心跳，重复清理响应 %d", again.Code)
			}
		})
	}
}

func TestReconcilePreservesUnconfirmedAndChangedNodes(t *testing.T) {
	for _, tc := range []struct {
		name string
		code int
	}{
		{"online", 200}, {"unavailable", 502}, {"other account", 409}, {"heartbeat", 409}, {"no endpoint", 409}, {"ssh", 409}, {"wrong mode", 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := stopReceiptFixture(t)
			update := func(sql string) {
				if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET " + sql + " WHERE id='target'"); err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "no endpoint":
				update("colab_endpoint=''")
			case "ssh":
				update("source_type='ssh'")
			case "wrong mode":
				update("mode='simulation'")
			}
			op := &reconcileOperator{}
			op.check = func(account, ep string) (bool, error) {
				switch tc.name {
				case "online":
					return false, nil
				case "unavailable":
					return false, errors.New("private upstream details")
				case "other account":
					update("account_id='b'")
				case "heartbeat":
					update("colab_presence_revision=colab_presence_revision+1")
				default:
					t.Fatal("非目标节点不应访问上游")
				}
				return true, nil
			}
			env.svc.operator = op
			before := readStopState(t, env, "target", "a")
			r := env.doJSON(t, http.MethodPost, "/api/pool/nodes/target/reconcile", nil, true)
			if r.Code != tc.code || strings.Contains(r.Body.String(), "private upstream") {
				t.Fatalf("响应异常 %d", r.Code)
			}
			if tc.code == 200 && !strings.Contains(r.Body.String(), `"online":true`) {
				t.Fatal("未告知仍在线")
			}
			if readStopState(t, env, "target", "a") != before || op.releaseCalls != 0 {
				t.Fatal("误清了尚未确认消失的云卡")
			}
		})
	}
}

func TestReconcileSimulationNeverContactsCloud(t *testing.T) {
	env := stopReceiptFixture(t)
	env.svc.mode = "simulation"
	if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET mode='simulation' WHERE id='target'"); err != nil {
		t.Fatal(err)
	}
	env.svc.operator = &reconcileOperator{check: func(_, _ string) (bool, error) { t.Fatal("演练模式不得访问云端"); return false, nil }}
	path := "/api/pool/nodes/target/reconcile"
	for _, state := range []string{"running", "stopped"} {
		if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET status=? WHERE id='target'", state); err != nil {
			t.Fatal(err)
		}
		r := env.doJSON(t, http.MethodPost, path, nil, true)
		if r.Code != 200 || strings.Contains(r.Body.String(), `"removed":true`) != (state == "stopped") {
			t.Fatalf("演练 %s 响应 %d", state, r.Code)
		}
	}
}

func TestScanCleanupRechecksUnconfirmedAndRejectsStaleResults(t *testing.T) {
	for _, scenario := range []string{"missing", "online", "deleted", "heartbeat"} {
		t.Run(scenario, func(t *testing.T) {
			env := stopReceiptFixture(t)
			if scenario == "missing" || scenario == "online" {
				if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=0,keep_alive_enabled=0 WHERE id='target'"); err != nil {
					t.Fatal(err)
				}
			}
			op := &flakyOperator{script: func(call int32) []RemoteAssignment {
				switch scenario {
				case "deleted":
					if call == 1 {
						if _, err := env.svc.StopNode(t.Context(), "target", StopNodeRequest{}, "test"); err != nil {
							t.Fatal(err)
						}
					}
					fallthrough
				case "online":
					return []RemoteAssignment{{ColabEndpoint: "m-s-target", GPUType: "G4-Blackwell-96GB", CUPerHour: 5}}
				case "heartbeat":
					if call == 2 {
						if _, err := env.store.SQL.Exec("UPDATE pool_nodes SET colab_presence_revision=colab_presence_revision+1 WHERE id='target'"); err != nil {
							t.Fatal(err)
						}
					}
				}
				return nil
			}}
			op.releaseVerified = true
			env.svc.operator = op
			out, err := env.svc.ScanAccountsForUntracked(t.Context(), []string{"a"}, "test")
			if err != nil || len(out.Errors) != 0 {
				t.Fatalf("扫描错误：%v, %v", err, out.Errors)
			}
			if scenario == "deleted" || scenario == "missing" {
				// 72 小时对账结算窗内保留已确认停机的实机记录，但绝不可残留活跃态或未核实停机态。
				requireClearCount(t, env, 0, "SELECT COUNT(*) FROM pool_nodes WHERE account_id='a' AND (status<>'stopped' OR verified_stopped=0)")
				requireClearCount(t, env, 1, "SELECT COUNT(*) FROM pool_nodes WHERE id='target' AND status='stopped' AND verified_stopped=1")
			} else {
				requireClearCount(t, env, 1, "SELECT COUNT(*) FROM pool_nodes WHERE account_id='a'")
				requireClearCount(t, env, 1, "SELECT COUNT(*) FROM pool_nodes WHERE id='target' AND status='running'")
			}
		})
	}
}
