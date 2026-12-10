// 本文件验证：谷歌侧已不存在的卡在两次扫描确认后标记停止并自动删除记录；
// 只在单次扫描中缺失（偶发遗漏）或刚登记不久的卡不会被误删。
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

func seedRunningCard(t *testing.T, env *poolTestEnv, id, ep string, age time.Duration) {
	t.Helper()
	created := time.Now().UTC().Add(-age).Format("2006-01-02T15:04:05Z")
	if _, err := env.store.SQL.Exec(`INSERT INTO pool_nodes (id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,colab_endpoint,mode,keep_alive_enabled,last_heartbeat_at,created_at,updated_at)
		VALUES (?,?,'colab','acc-r16','G4-Blackwell-96GB',96,12.35,'running',?,'live',1,?,?,?)`, id, id, ep, created, created, created); err != nil {
		t.Fatal(err)
	}
}

func TestR16VanishedCardClearedAfterTwoScans(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()
	seedAccountAndColabNode(t, env.store, "acc-r16", "n-base", 100, 3, time.Now().UTC().Format(time.RFC3339), "")
	if _, err := env.store.SQL.Exec(`DELETE FROM pool_nodes WHERE id='n-base'`); err != nil {
		t.Fatal(err)
	}
	seedRunningCard(t, env, "node-race-gone", "gpu-gone", time.Hour)
	seedRunningCard(t, env, "node-race-flaky", "gpu-flaky", time.Hour)
	seedRunningCard(t, env, "node-race-new", "gpu-new", time.Minute)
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
	exists := func(id string) bool {
		var n int
		_ = env.store.SQL.QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE id = ?`, id).Scan(&n)
		return n == 1
	}
	if exists("node-race-gone") {
		t.Fatal("两次扫描都不存在的卡应被删除记录")
	}
	if !exists("node-race-flaky") {
		t.Fatal("复核时重新出现的卡不得被删除")
	}
	if !exists("node-race-new") {
		t.Fatal("刚登记 1 分钟的卡不得参与消失判定")
	}
}
