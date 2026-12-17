package pool

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s53InventoryOperator struct {
	*fakePoolOperator
	count map[string]int
	fail  map[string]bool
}

func (op s53InventoryOperator) ScanRemoteInventory(ctx context.Context, id string) ([]RemoteAssignment, *colab.CCUInfo, error) {
	if op.fail[id] {
		return nil, nil, errors.New("网络抖动")
	}
	list, err := op.ScanRemoteAssignments(ctx, id)
	return list, &colab.CCUInfo{AssignmentsCount: op.count[id]}, err
}

// P1-26：清单里的 CPU 会话计入已知端点，不能让官方分配数多出一台被当成未定位实例。
func TestS53ScanCPUSessionNotCountedUnlocated(t *testing.T) {
	env := newPoolTestEnv(t)
	seedAccountAndColabNode(t, env.store, "acc-cpu", "gpu", 100, 2, core.UTCNowISO(), "")
	env.op.orphans["acc-cpu"] = []RemoteAssignment{{ColabEndpoint: "m-s-gpu", GPUType: "T4"}, {ColabEndpoint: "ep-cpu", GPUType: "CPU"}}
	env.svc.operator = s53InventoryOperator{fakePoolOperator: env.op, count: map[string]int{"acc-cpu": 2}}
	res, err := env.svc.ScanOrphans(t.Context(), "test")
	if err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := env.store.SQL.QueryRow(`SELECT COALESCE(inventory_observation,'') FROM accounts WHERE id='acc-cpu'`).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(res.Errors, " "), "无法自动定位") || ReadInventoryObservation(raw).Unlocated != 0 {
		t.Fatalf("CPU 会话被计成未定位实例：errors=%v observation=%s", res.Errors, raw)
	}
}

// P1-26：只含 CPU 会话的账号扫描成功，另一账号报错时整体应为部分成功（warning），不是全败。
func TestS53ScanCPUOnlyAccountCountsAsSuccessfulCheck(t *testing.T) {
	env := newPoolTestEnv(t)
	seedAccountAndColabNode(t, env.store, "acc-a", "na", 100, 2, core.UTCNowISO(), "")
	seedAccountAndColabNode(t, env.store, "acc-b", "nb", 100, 2, core.UTCNowISO(), "")
	if _, err := env.store.SQL.Exec(`DELETE FROM pool_nodes`); err != nil {
		t.Fatal(err)
	}
	env.op.orphans["acc-a"] = []RemoteAssignment{{ColabEndpoint: "ep-cpu", GPUType: "CPU"}}
	env.svc.operator = s53InventoryOperator{fakePoolOperator: env.op, count: map[string]int{"acc-a": 1}, fail: map[string]bool{"acc-b": true}}
	if _, err := env.svc.ScanOrphans(t.Context(), "test"); err != nil {
		t.Fatal(err)
	}
	var status string
	if err := env.store.SQL.QueryRow(`SELECT status FROM audit_logs WHERE action='pool.orphan_scanned' ORDER BY created_at DESC LIMIT 1`).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "warning" {
		t.Fatalf("一个账号扫描成功、一个报错，巡检审计应为 warning，实际 %s", status)
	}
}
