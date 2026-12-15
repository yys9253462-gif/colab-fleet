package pool

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type inventoryOperator struct {
	*fakePoolOperator
	count int
}

func (op inventoryOperator) ScanRemoteInventory(ctx context.Context, id string) ([]RemoteAssignment, *colab.CCUInfo, error) {
	list, err := op.ScanRemoteAssignments(ctx, id)
	return list, &colab.CCUInfo{AssignmentsCount: op.count, ConsumptionRateHourly: 2.73}, err
}

func TestScanCountsUnionOfLocalAndRemoteEndpoints(t *testing.T) {
	for _, tc := range []struct {
		name, ep string
		want     bool
	}{
		{"扫描重复上报本地卡", "m-s-known", true}, {"新增可纳管卡", "another", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newPoolTestEnv(t)
			seedAccountAndColabNode(t, env.store, "owner", "known", 100, 2.73, core.UTCNowISO(), "")
			env.op.orphans["owner"] = []RemoteAssignment{{ColabEndpoint: tc.ep}}
			env.svc.operator = inventoryOperator{env.op, 2}
			res, err := env.svc.ScanOrphans(t.Context(), "test")
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(strings.Join(res.Errors, " "), "无法自动定位") != tc.want {
				t.Errorf("官方 2 台，本地 1 台，清单 1 台，预期告警 %t，实际 %v", tc.want, res.Errors)
			}
			if !tc.want && res.OrphansFound != 1 {
				t.Errorf("扫描出的新端点应纳管，实际 %d", res.OrphansFound)
			}
		})
	}
}
