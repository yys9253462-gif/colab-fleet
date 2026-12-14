package recipes

import (
	"encoding/json"
	"testing"
)

// 在探针执行期间改变同卡其他部署，但本次部署自身的状态不变。
func TestFusionProbeRejectsStaleCardMetrics(t *testing.T) {
	for _, scenario := range []string{"节点代际变化", "同卡新增模型", "同卡替换模型", "回写出错", "回写未命中", "只有温度", "只有总量"} {
		t.Run(scenario, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			ctx := t.Context()
			exec := func(query string, args ...any) {
				t.Helper()
				if _, err := store.SQL.ExecContext(ctx, query, args...); err != nil {
					t.Fatal(err)
				}
			}
			exec("UPDATE pool_nodes SET vram_used_gb=0, gpu_util_percent=0 WHERE id=?", dep.NodeID)
			if scenario == "同卡替换模型" {
				exec("INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,status,mode,created_at) VALUES ('older','unused','旧模型',?,'running','live','')", dep.NodeID)
			}
			tempEvents := 0
			svc.SetNodeTelemetryCallback(func(string, *float64) { tempEvents++ })
			svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				gpu := "40960,38912,95,72"
				switch scenario {
				case "同卡替换模型":
					exec("UPDATE recipe_deployments SET status='stopped' WHERE id='older'")
					fallthrough
				case "同卡新增模型":
					exec("INSERT INTO recipe_deployments (id,recipe_id,recipe_name,node_id,status,mode,created_at) VALUES ('other','unused','新模型',?,'running','live','')", dep.NodeID)
				case "回写出错":
					exec("CREATE TRIGGER fail_metrics BEFORE UPDATE OF vram_used_gb ON pool_nodes BEGIN SELECT RAISE(ABORT,'模拟遥测写入失败'); END")
				case "回写未命中":
					exec("CREATE TRIGGER ignore_metrics BEFORE UPDATE OF vram_used_gb ON pool_nodes BEGIN SELECT RAISE(IGNORE); END")
				default:
					svc.bumpNodeEpoch(dep.NodeID)
					if scenario == "只有温度" {
						gpu = "N/A,N/A,N/A,72"
					}
					if scenario == "只有总量" {
						gpu = "40960,N/A,N/A,N/A"
					}
				}
				return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nLoading checkpoint shards: 18%| | 6/33\n__NEXUS_LOG_END__\n__NEXUS_GPU__:" + gpu + "\n", "", 0, nil
			})
			live, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if live.Stage != "loading" || live.StartupProgress == nil {
				t.Fatal("不应因拒绝遥测丢失有效部署进度")
			}
			if live.VRAMUsedGB != nil || live.VRAMTotalGB != nil || live.VRAMPercent != nil || live.GPUUtilPercent != nil || live.GPUTemperatureC != nil || tempEvents != 0 {
				t.Errorf("拒绝的显卡数据仍进入实时响应或温度回调（回调 %d 次）", tempEvents)
			}
			var used, util float64
			if err := store.Reader().QueryRowContext(ctx, "SELECT vram_used_gb,gpu_util_percent FROM pool_nodes WHERE id=?", dep.NodeID).Scan(&used, &util); err != nil || used != 0 || util != 0 {
				t.Errorf("节点快照被污染 %v %v %v", used, util, err)
			}
			body, _ := json.Marshal(live)
			var fields map[string]any
			if err := json.Unmarshal(body, &fields); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"vram_used_gb", "vram_total_gb", "vram_percent", "gpu_util_percent", "gpu_temperature_c"} {
				if _, present := fields[key]; present {
					t.Errorf("不应透出被拒绝的 %s", key)
					break
				}
			}
		})
	}
}

func TestFusionProbeKeepsValidPartialSample(t *testing.T) {
	svc, _, executor, _, _, dep := tuningFixture(t)
	called := 0
	svc.SetNodeTelemetryCallback(func(_ string, t *float64) {
		if t != nil && *t == 44 {
			called++
		}
	})
	executor.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_GPU__:N/A,N/A,N/A,44\n"
	s, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
	if err != nil || s.GPUTemperatureC == nil || *s.GPUTemperatureC != 44 || called != 1 || s.VRAMUsedGB != nil {
		t.Fatalf("有效温度观测应保留，回调 %d 次，错误 %v", called, err)
	}
}
