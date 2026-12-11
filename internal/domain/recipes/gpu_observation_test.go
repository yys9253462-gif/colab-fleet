package recipes

import (
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestDeploymentProbeRecordsOnlyMeasuredGPUFields(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	insertTestNode(t, store, "node", "本地节点", "G4", 96, 200, "live", core.UTCNowISO())
	zero := 0.0
	total := 96.0
	for i, tc := range []struct {
		used, total, util  *float64
		wantUsed, wantUtil bool
	}{
		{nil, &total, nil, false, false},
		{&zero, &total, nil, true, false},
		{nil, nil, &zero, true, true},
	} {
		svc.writeBackNodeGPU(t.Context(), "node", tc.used, tc.total, tc.util)
		var used, util bool
		err := store.Reader().QueryRowContext(t.Context(), "SELECT vram_used_observed,gpu_util_observed FROM pool_nodes WHERE id='node'").Scan(&used, &util)
		if err != nil || used != tc.wantUsed || util != tc.wantUtil {
			t.Fatalf("第 %d 次探测，显存/利用率标志 %t/%t，错误 %v", i+1, used, util, err)
		}
	}
}
