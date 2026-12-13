// 本文件验证：谷歌侧已不存在的实机卡在两次扫描确认后标记为已确认停机并保留 72 小时对账结算窗，
// 超过 72 小时结算窗后再由自动清理物理删除；偶发缺失或刚登记不久的卡不会被误判。
package pool

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

type flakyOperator struct {
	fakePoolOperator
	calls  atomic.Int32
	script func(call int32) []RemoteAssignment
}

func (f *flakyOperator) ScanRemoteAssignments(_ context.Context, _ string) ([]RemoteAssignment, error) {
	return f.script(f.calls.Add(1)), nil
}

func seedRunningCardAt(t *testing.T, env *poolTestEnv, id, ep string, now time.Time, age time.Duration) {
	t.Helper()
	created := now.UTC().Add(-age).Format("2006-01-02T15:04:05Z")
	if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes (id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,keep_alive_enabled,last_heartbeat_at,created_at,updated_at)
		VALUES (?,?,'colab','acc-r16','G4-Blackwell-96GB',96,12.35,'running',?,'live',1,?,?,?)`, id, id, ep, created, created, created); err != nil {
		t.Fatal(err)
	}
}

func TestR16VanishedCardClearedAfterTwoScans(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	env.svc.SetNowFunc(func() time.Time { return now })
	seedAccountAndColabNode(t, env.store, "acc-r16", "n-base", 100, 3, now.Format(time.RFC3339), "")
	if _, err := env.store.SQL.Exec(`DELETE FROM pool_nodes WHERE id='n-base'`); err != nil {
		t.Fatal(err)
	}
	seedRunningCardAt(t, env, "node-race-gone", "gpu-gone", now, time.Hour)
	seedRunningCardAt(t, env, "node-race-flaky", "gpu-flaky", now, time.Hour)
	seedRunningCardAt(t, env, "node-race-new", "gpu-new", now, time.Minute)
	op := &flakyOperator{script: func(call int32) []RemoteAssignment {
		if call == 1 {
			return nil // 第一次列表三张都没出现
		}
		return []RemoteAssignment{{ColabEndpoint: "gpu-flaky", GPUType: "G4-Blackwell-96GB", VRAMTotalGB: 96, CUPerHour: 12.35}} // 复核时 flaky 重新出现
	}}
	env.svc.operator = op
	if _, err := env.svc.ScanAccountsForUntracked(ctx, []string{"acc-r16"}, "test"); err != nil {
		t.Fatal(err)
	}
	readStatus := func(id string) (exists bool, status string, verified int) {
		var st string
		var vf int
		if err := env.store.SQL.QueryRow(`SELECT status, verified_stopped FROM pool_nodes WHERE id = ?`, id).Scan(&st, &vf); err != nil {
			return false, "", 0
		}
		return true, st, vf
	}
	// 两次扫描都不存在的实机卡先标记停机并保留 72 小时对账结算窗，不立即物理删除。
	if ok, st, vf := readStatus("node-race-gone"); !ok || st != "stopped" || vf != 1 {
		t.Fatalf("两次扫描都不存在的卡应先标为已确认停机并保留护账窗，实际 exists=%v status=%s verified=%d", ok, st, vf)
	}
	if ok, st, _ := readStatus("node-race-flaky"); !ok || st != "running" {
		t.Fatalf("复核时重新出现的卡必须保持运行中，实际 exists=%v status=%s", ok, st)
	}
	if ok, st, _ := readStatus("node-race-new"); !ok || st != "running" {
		t.Fatalf("刚登记 1 分钟的卡不得参与消失判定，实际 exists=%v status=%s", ok, st)
	}

	// 推进时钟至恰好 72 小时边界：仍在结算窗内，不得自动删除。
	now = now.Add(72 * time.Hour)
	if removed := env.svc.PurgeStoppedCloudNodes(ctx, "test"); removed != 0 {
		t.Fatalf("恰好 72 小时边界内不得自动删除已停机实机卡，实际删除 %d 条", removed)
	}
	if ok, _, _ := readStatus("node-race-gone"); !ok {
		t.Fatal("72 小时边界内记录被过早物理删除")
	}

	// 超过 72 小时结算窗后由自动清理物理删除。
	now = now.Add(time.Second)
	if removed := env.svc.PurgeStoppedCloudNodes(ctx, "test"); removed != 1 {
		t.Fatalf("超过 72 小时结算窗后应自动删除 1 条已停机实机卡，实际删除 %d 条", removed)
	}
	if ok, _, _ := readStatus("node-race-gone"); ok {
		t.Fatal("超过 72 小时结算窗后已确认停机的实机卡应被自动删除")
	}
	if ok, st, _ := readStatus("node-race-flaky"); !ok || st != "running" {
		t.Fatal("自动清理误伤了运行中节点 node-race-flaky")
	}
	if ok, st, _ := readStatus("node-race-new"); !ok || st != "running" {
		t.Fatal("自动清理误伤了运行中节点 node-race-new")
	}
}
