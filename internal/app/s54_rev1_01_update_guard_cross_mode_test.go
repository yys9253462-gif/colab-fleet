package app

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS54REV101PanelUpdateCrossModeHandedOffRecheckSymmetry 验证 REV1-01：
// 合入 racer-resume 对称未结清条件（cancelled 与 succeeded 含未闭合 Claims 均纳入 UnsettledTaskSQL）后：
//  1. 另一运行模式已交权、无心跳且不含待登记胜卡的 cancelled/succeeded 留置补查任务，
//     不得阻塞当前激活模式的 panelUpdateTasksIdle 与 verifyPanelRacesSuspended（保护 P2-72）；
//  2. 同模式留置任务、跨模式带心跳/执行者收尾任务、以及任意模式含待登记胜卡的任务，
//     在两处门禁中均必须严格拦截。
func TestS54REV101PanelUpdateCrossModeHandedOffRecheckSymmetry(t *testing.T) {
	// 模拟与 racer-resume 合流后包含 cancelled/succeeded 未闭合线索的对称 UnsettledTaskSQL。
	const mergedPendingClaimsSQL = `(COALESCE(review_json,'') LIKE '%"Claims":[{%')`
	mergedUnsettledSQL := "(" + racer.UnsettledTaskSQL +
		" OR (status IN ('cancelled','succeeded') AND " + mergedPendingClaimsSQL + "))"

	openClaimsJSON := `{"Claims":[{"Kind":"cli","Name":"nexus-rev101","Accelerator":"T4"}]}`
	pendingWinnerJSON := `{"Owned":{"AccountID":"acc-win","Claim":{"Kind":"cli","Endpoint":"m-s-win-rev101"}}}`

	setMode := func(t *testing.T, ctx context.Context, a *Application, mode core.RuntimeMode) {
		t.Helper()
		if _, err := a.Store.SQL.ExecContext(ctx,
			`INSERT INTO system_settings(key, value_json, updated_at) VALUES('runtime_mode', ?, ?)
			 ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at`,
			`"`+string(mode)+`"`, core.UTCNowISO()); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("跨模式已交权无心跳无胜卡留置在cancelled与succeeded下均放行当前模式升级", func(t *testing.T) {
		for _, st := range []string{"cancelled", "succeeded"} {
			t.Run(st, func(t *testing.T) {
				a := newTestApp(t, core.RoleAll, core.ModeSimulation)
				ctx := t.Context()
				setMode(t, ctx, a, core.ModeSimulation)
				if _, err := a.Store.SQL.ExecContext(ctx,
					`INSERT INTO racer_tasks(id, name, mode, status, max_attempts, zero_cu_t4, created_at, owner_id, owner_heartbeat_at, review_json)
					 VALUES('cross-handed-off', '跨模式留置补查', 'live', ?, 0, 0, ?, '', NULL, ?)`,
					st, core.UTCNowISO(), openClaimsJSON); err != nil {
					t.Fatal(err)
				}
				if err := panelUpdateTasksIdleWithUnsettled(ctx, a.Store, core.ModeSimulation, mergedUnsettledSQL); err != nil {
					t.Fatalf("跨模式已交权无心跳 %s 留置任务不应阻塞演练模式升级空闲检查：%v", st, err)
				}
				if err := verifyPanelRacesSuspendedWithUnsettled(ctx, a.Store, core.ModeSimulation, mergedUnsettledSQL); err != nil {
					t.Fatalf("跨模式已交权无心跳 %s 留置任务不应阻塞演练模式挂起核验：%v", st, err)
				}
			})
		}
	})

	t.Run("同模式无心跳未闭合留置在cancelled与succeeded下均严格拦截升级", func(t *testing.T) {
		for _, st := range []string{"cancelled", "succeeded"} {
			t.Run(st, func(t *testing.T) {
				a := newTestApp(t, core.RoleAll, core.ModeLive)
				ctx := t.Context()
				setMode(t, ctx, a, core.ModeLive)
				if _, err := a.Store.SQL.ExecContext(ctx,
					`INSERT INTO racer_tasks(id, name, mode, status, max_attempts, zero_cu_t4, created_at, owner_id, owner_heartbeat_at, review_json)
					 VALUES('same-mode-recheck', '同模式留置补查', 'live', ?, 0, 0, ?, '', NULL, ?)`,
					st, core.UTCNowISO(), openClaimsJSON); err != nil {
					t.Fatal(err)
				}
				if err := panelUpdateTasksIdleWithUnsettled(ctx, a.Store, core.ModeLive, mergedUnsettledSQL); err == nil {
					t.Fatalf("同模式 %s 未闭合留置任务必须被升级空闲检查拦截", st)
				}
				if err := verifyPanelRacesSuspendedWithUnsettled(ctx, a.Store, core.ModeLive, mergedUnsettledSQL); err == nil {
					t.Fatalf("同模式 %s 未闭合留置任务必须被挂起核验拦截", st)
				}
			})
		}
	})

	t.Run("跨模式仍带心跳或执行者收尾以及任意模式待登记胜卡均严格拦截升级", func(t *testing.T) {
		cases := []struct {
			name      string
			ownerID   string
			heartbeat any
			review    string
		}{
			{"跨模式仍持有心跳", "", core.UTCNowISO(), openClaimsJSON},
			{"跨模式仍持有执行者", "worker-live-1", nil, openClaimsJSON},
			{"跨模式无心跳但含待登记胜卡", "", nil, pendingWinnerJSON},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				a := newTestApp(t, core.RoleAll, core.ModeSimulation)
				ctx := t.Context()
				setMode(t, ctx, a, core.ModeSimulation)
				if _, err := a.Store.SQL.ExecContext(ctx,
					`INSERT INTO racer_tasks(id, name, mode, status, max_attempts, zero_cu_t4, created_at, owner_id, owner_heartbeat_at, review_json)
					 VALUES('must-block', ?, 'live', 'cancelled', 0, 0, ?, ?, ?, ?)`,
					tc.name, core.UTCNowISO(), tc.ownerID, tc.heartbeat, tc.review); err != nil {
					t.Fatal(err)
				}
				if err := panelUpdateTasksIdleWithUnsettled(ctx, a.Store, core.ModeSimulation, mergedUnsettledSQL); err == nil {
					t.Fatalf("%s 必须被升级空闲检查严格拦截", tc.name)
				}
				if err := verifyPanelRacesSuspendedWithUnsettled(ctx, a.Store, core.ModeSimulation, mergedUnsettledSQL); err == nil {
					t.Fatalf("%s 必须被挂起核验严格拦截", tc.name)
				}
			})
		}
	})

	t.Run("生产入口按默认UnsettledTaskSQL与空库模式兜底正常执行", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		ctx := t.Context()
		if err := panelUpdateTasksIdleInMode(ctx, a.Store, a.Settings.Mode); err != nil {
			t.Fatalf("空闲库 panelUpdateTasksIdleInMode 不应报错：%v", err)
		}
		if err := verifyPanelRacesSuspendedInMode(ctx, a.Store, a.Settings.Mode); err != nil {
			t.Fatalf("空闲库 verifyPanelRacesSuspendedInMode 不应报错：%v", err)
		}
	})
}
