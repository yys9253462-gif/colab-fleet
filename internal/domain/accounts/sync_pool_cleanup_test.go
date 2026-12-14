package accounts

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestSyncPendingStopRequiresConfirmedAbsence(t *testing.T) {
	for _, tc := range []struct {
		name       string
		rate       float64
		failSecond bool
	}{
		{"两次完整清单均已消失", 0, false},
		{"空清单但仍在计费", 3, false},
		{"复核失败", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			reads := 0
			upstream := stagedSyncResponse{balance: 100, rate: tc.rate, wait: func(context.Context) error {
				reads++
				if reads == 2 && tc.failSecond {
					return errors.New("模拟第二次查询中断")
				}
				return nil
			}}
			svc, store, vault, locks := newTestEnv(t, core.ModeLive, WithColabClientFactory(func(string) (ColabAPI, error) { return upstream, nil }))
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "待确认", Email: "pending@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{
				"access_token": "fixture", "expires_at": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,mode,status,verified_stopped,gpu_type,colab_endpoint,keep_alive_enabled,last_heartbeat_at,created_at,updated_at)
				VALUES('pending','测试卡',?,'colab','live','stopped',0,'T4-16GB','ep',0,'2000','2000','2000')`, acc.ID); err != nil {
				t.Fatal(err)
			}
			_, err = svc.SyncAccount(ctx, acc.ID, "test")
			want := tc.rate == 0 && !tc.failSecond
			var verified bool
			if e := store.Reader().QueryRow("SELECT verified_stopped FROM pool_nodes WHERE id='pending'").Scan(&verified); e != nil {
				t.Fatal(e)
			}
			if (err == nil) != want || verified != want || (tc.rate == 0 && reads != 2) {
				t.Fatalf("云端清单查询 %d 次，停机已确认 %v，预期 %v，错误 %v", reads, verified, want, err)
			}
			cards := pool.NewService(store, vault, locks, locks, core.ModeLive, nil)
			removed, err := cards.ClearStoppedNodes(ctx, []string{"pending"}, "test")
			if err != nil || (removed.Removed == 1) != want {
				t.Fatalf("删除节点 %d，预期允许清理 %v，错误 %v", removed.Removed, want, err)
			}
		})
	}
}

func TestSyncPendingStopReusesOnlyUnverifiedCard(t *testing.T) {
	for _, tc := range []struct {
		name               string
		verified, wantRows int
	}{
		{"仍在云端的待复核卡", 0, 1},
		{"同端点的已停历史记录", 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			earlier := formatISOUTC(now.Add(-time.Hour))
			upstream := stagedSyncResponse{balance: 100, rate: 3, nodes: []colab.ListedAssignment{{Endpoint: "ep", Accelerator: "T4"}}}
			svc, store, _, _ := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return upstream, nil }))
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "复核中", Email: "resume@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{
				"access_token": "fixture", "expires_at": now.Add(time.Hour).Format(time.RFC3339),
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,mode,status,verified_stopped,gpu_type,colab_endpoint,keep_alive_enabled,heartbeat_failed_at,last_heartbeat_at,created_at,updated_at,runtime_started_at)
				VALUES('old','测试卡',?,'colab','live','stopped',?,'T4-16GB','ep',0,?,?,?,?,?)`, acc.ID, tc.verified, earlier, earlier, earlier, earlier, earlier); err != nil {
				t.Fatal(err)
			}
			got, err := svc.SyncAccount(ctx, acc.ID, "test")
			if err != nil {
				t.Fatal(err)
			}
			var count int
			var status, started, created string
			var hbFailed *string
			var verified, keep int
			if err := store.Reader().QueryRow(`SELECT (SELECT COUNT(*) FROM pool_nodes WHERE account_id=?),status,verified_stopped,keep_alive_enabled,heartbeat_failed_at,runtime_started_at,created_at FROM pool_nodes WHERE id='old'`, acc.ID).
				Scan(&count, &status, &verified, &keep, &hbFailed, &started, &created); err != nil {
				t.Fatal(err)
			}
			wantKeep := 1
			if tc.verified == 1 {
				wantKeep = 0
			}
			if count != tc.wantRows || len(got.SyncedNodes) != 1 || verified != tc.verified || keep != wantKeep || started != earlier {
				t.Fatalf("原卡和新卡未正确区分，共 %d 条，在线 %d，原卡确认、保活和开卡时间 %d %d(期望 %d) %s", count, len(got.SyncedNodes), verified, keep, wantKeep, started)
			}
			if tc.verified == 0 && (status != "running" || created != formatISOUTC(now) || hbFailed != nil) {
				t.Fatalf("待复核卡未正确恢复，状态 %s，计费起点 %s，心跳失败标记 %v", status, created, hbFailed)
			}
			if tc.verified == 1 && (status != "stopped" || created != earlier) {
				t.Fatal("错误改写了已确认的历史卡")
			}
		})
	}
}

func TestSyncDiscardRemovedNodeSnapshot(t *testing.T) {
	for _, api := range []string{"legacy", "public_v1beta"} {
		t.Run(api, func(t *testing.T) {
			ctx := t.Context()
			now := time.Now().UTC().Truncate(time.Second)
			upstream := stagedSyncResponse{balance: 85, rate: 3, nodes: []colab.ListedAssignment{{Endpoint: "ep", Accelerator: "T4"}}}
			svc, store, vault, locks := newTestEnv(t, core.ModeLive, WithClock(func() time.Time { return now }), WithColabClientFactory(func(string) (ColabAPI, error) { return upstream, nil }))
			acc, err := svc.CreateAccount(ctx, AccountCreateInput{Alias: "并发清理", Email: "cleanup@example.invalid", CUBalance: 100, CredentialsJSON: map[string]any{
				"access_token": "fixture", "expires_at": now.Add(time.Hour).Format(time.RFC3339), "colab_api": api,
			}}, "test")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec(`INSERT INTO pool_nodes(id,name,account_id,source_type,mode,status,gpu_type,colab_endpoint,last_heartbeat_at,created_at,updated_at)
				VALUES('old','已移除测试卡',?,'colab','live','running','T4-16GB','ep',?,?,?)`, acc.ID, formatISOUTC(now), formatISOUTC(now), formatISOUTC(now)); err != nil {
				t.Fatal(err)
			}
			cards := pool.NewService(store, vault, locks, locks, core.ModeLive, nil)
			var afterClear syncedAccountState
			upstream.wait = func(ctx context.Context) error {
				if _, err := store.SQL.Exec("UPDATE pool_nodes SET status='stopped',verified_stopped=1 WHERE id='old'"); err != nil {
					return err
				}
				if r, err := cards.ClearStoppedNodes(ctx, []string{"old"}, "test"); err != nil || r.Removed != 1 {
					t.Fatalf("测试准备未能移除已停卡片，%+v %v", r, err)
				}
				afterClear = readSyncedState(t, store, acc.ID)
				return nil
			}
			got, err := svc.SyncAccount(ctx, acc.ID, "test")
			if err != nil {
				t.Fatal(err)
			}
			if final := readSyncedState(t, store, acc.ID); final != afterClear || got.CCUInfo.AssignmentsCount != 0 {
				t.Fatalf("迟到的清单复活旧卡或覆盖账本，移除后 %+v，回写后 %+v", afterClear, final)
			}
			// 仅丢弃这次晚到的响应，后续新清单中的实例仍须被正常纳管。
			upstream.wait = nil
			if _, err := svc.SyncAccount(ctx, acc.ID, "test"); err != nil {
				t.Fatal(err)
			}
			if latest := readSyncedState(t, store, acc.ID); latest.nodes != 1 || latest.rate != 3 {
				t.Fatalf("独立的新快照未纳管运行中的实例：%+v", latest)
			}
		})
	}
}
