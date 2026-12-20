package recipes

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// 只替换网络应答。心跳的票据签发、落库和回读均经过 pool.Service。
type pendingGPUHeartbeat struct {
	pool.ColabRuntimeOperator
	between func()
}

func (p pendingGPUHeartbeat) PingKeepAlive(context.Context, pool.KeepAliveRequest) (pool.KeepAliveResult, error) {
	temp := 83.0
	p.between()
	return pool.KeepAliveResult{Alive: true, Telemetry: &pool.TelemetrySnapshot{VRAMTotalGB: 96, VRAMUsedGB: 94, GPUUtilPercent: 98, GPUTemperatureC: &temp, DiskTotalGB: 200, DiskUsedGB: 14}}, nil
}

func TestR35LateHeartbeatAcrossDeploymentChange(t *testing.T) {
	for _, action := range []string{"首次部署", "停服", "重载", "替换", "部分清理", "替换启动失败", "重载失败", "重载换端口失去回执", "重置部分完成", "无部署重置部分完成", "重置", "进程退出", "未清理失败", "幂等停服"} {
		t.Run(action, func(t *testing.T) {
			ctx := t.Context()
			s, store, _, _, ex, _ := setupTestEnv(t, core.ModeLive)
			node := "race-fixture"
			insertTestNode(t, store, node, "测试卡", "G4", 96, 236, "live", core.UTCNowISO())
			req := RecipeDeployRequest{RecipeID: "model-voxcpm2", NodeID: &node, Params: map[string]any{"port": 9111}}
			var dep RecipeDeploymentOut
			if action != "首次部署" && action != "无部署重置部分完成" {
				var err error
				dep, err = s.DeployRecipe(ctx, req, "", "test")
				if err != nil {
					t.Fatal(err)
				}
			}
			if action == "部分清理" {
				req.Params = map[string]any{"port": 9112}
				if _, err := s.DeployRecipe(ctx, req, "", "test"); err != nil {
					t.Fatal(err)
				}
			}
			if action == "幂等停服" {
				if _, err := s.StopDeployment(ctx, dep.ID, "test"); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.SQL.Exec("UPDATE pool_nodes SET gpu_revision=7,gpu_sample_revision=7"); err != nil {
				t.Fatal(err)
			}
			op := pendingGPUHeartbeat{between: func() {
				var err error
				shouldFail := false
				switch action {
				case "首次部署", "替换", "部分清理", "替换启动失败":
					req.ReplaceExisting = action != "首次部署"
					if action == "部分清理" {
						shouldFail = true
						count := 0
						s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
							count++
							if count == 1 {
								return "ok", "", 0, nil
							}
							return "", "", 1, errors.New("第二次清理未完成")
						})
					} else if action == "替换启动失败" {
						ex.failIfContains = "RUNNER_SCRIPT"
						shouldFail = true
					}
					_, err = s.DeployRecipe(ctx, req, "", "test")
				case "重载", "重载失败", "重载换端口失去回执":
					if action == "重载失败" {
						shouldFail = true
						s.executor = cleanupExecutorFunc(func(command string) (string, string, int, error) {
							if strings.Contains(command, "RUNNER_SCRIPT") {
								return runtimes.PortGuardDoneMarker, "", 1, nil
							}
							return "ok", "", 0, nil
						})
					}
					subctx, cancel := context.WithCancel(ctx)
					defer cancel()
					if action == "重载换端口失去回执" {
						shouldFail = true
						s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) { cancel(); return "ok", "", 0, nil })
					}
					_, err = s.ReconfigureDeployment(subctx, dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 9114}}, "", "test")
				case "重置", "重置部分完成", "无部署重置部分完成":
					if action != "重置" {
						shouldFail = true
						s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) { return "__NEXUS_RESET_KILLED__:1\n", "", 1, nil })
					}
					_, err = s.ResetNode(ctx, node, NodeResetRequest{}, "test")
				case "进程退出":
					ex.probeStdout = exitedProbe("进程异常退出")
					_, err = s.GetDeploymentLiveStatus(ctx, dep.ID)
				default:
					if action == "未清理失败" {
						ex.failNext = true
						shouldFail = true
					}
					_, err = s.StopDeployment(ctx, dep.ID, "test")
				}
				if (err != nil) != shouldFail {
					t.Fatalf("意外的生命周期结果 %v", err)
				}
			}}
			heartbeat := pool.NewService(store, nil, nil, nil, core.ModeLive, op)
			hb, err := heartbeat.HeartbeatNode(ctx, node, "test")
			if err != nil || !hb.OK || hb.DiskUsedGB != 14 || hb.KeepAliveCount != 1 {
				t.Fatalf("心跳确认和磁盘数据应独立保留 %v %+v", err, hb)
			}
			var rev, applied int
			if err := store.Reader().QueryRow("SELECT gpu_revision,gpu_sample_revision FROM pool_nodes WHERE id=?", node).Scan(&rev, &applied); err != nil {
				t.Fatal(err)
			}
			if action == "未清理失败" || action == "幂等停服" {
				if (rev != 7 && rev != 8) || applied != rev || hb.VRAMUsedGB != 94 {
					t.Fatalf("未改变占用时误伤有效心跳 %d/%d %v", rev, applied, hb.VRAMUsedGB)
				}
			} else if rev <= 7 || applied <= 7 || hb.VRAMUsedGB == 94 || hb.GPUUtilPercent == 98 || hb.GPUTemperatureC != nil && *hb.GPUTemperatureC == 83 {
				t.Errorf("旧的满载采样在生命周期变化后仍写入 %d/%d 已用 %vGB 利用率 %v", rev, applied, hb.VRAMUsedGB, hb.GPUUtilPercent)
			}
		})
	}
}
func TestR35ResetGPUWithoutSMI(t *testing.T) {
	for _, info := range []string{"", "__NEXUS_RESET_GPU__:512,81920\n", "__NEXUS_RESET_GPU__:N/A,81920\n"} {
		t.Run(info, func(t *testing.T) {
			svc, store, _, _, _, dep := tuningFixture(t)
			if _, err := store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=94,gpu_temperature_c=88,gpu_util_percent=99,vram_used_observed=TRUE,gpu_util_observed=TRUE"); err != nil {
				t.Fatal(err)
			}
			svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
				return "__NEXUS_RESET_KILLED__:1\n" + info + runtimes.NodeResetDoneMarker, "", 0, nil
			})
			out, err := svc.ResetNode(t.Context(), dep.NodeID, NodeResetRequest{}, "test")
			if err != nil || !out.OK {
				t.Fatal(err)
			}
			var used, total float64
			var observed bool
			if err := store.SQL.QueryRow("SELECT vram_used_gb,vram_total_gb,vram_used_observed FROM pool_nodes WHERE gpu_temperature_c IS NULL AND gpu_util_percent=0 AND NOT gpu_util_observed").Scan(&used, &total, &observed); err != nil {
				t.Fatal(err)
			}
			if observed != (out.VRAMUsedGB != nil) || observed && used != 0.5 || !observed && used != 0 || info != "" && total != 80 {
				t.Errorf("重置显存 %v/%v 已观测 %v", used, total, observed)
			}
			nodes, err := svc.capacityNodes(t.Context(), "live", "", "")
			if err != nil || len(nodes) != 1 || nodes[0].OccupiedVRAMGB > 1 {
				t.Errorf("重置残留占用 %+v %v", nodes, err)
			}
		})
	}
}
func TestR35NoExecutorNoGPUReservation(t *testing.T) {
	s, store, _, _, _, dep := tuningFixture(t)
	s.executor = nil
	if _, err := store.SQL.Exec("UPDATE pool_nodes SET gpu_revision=7,gpu_sample_revision=6"); err != nil {
		t.Fatal(err)
	}
	res, err := s.GetDeploymentLiveStatus(t.Context(), dep.ID)
	if err != nil || res.Stage != "unknown" {
		t.Fatal(err)
	}
	var seq int
	if err := store.SQL.QueryRow("SELECT gpu_revision FROM pool_nodes").Scan(&seq); err != nil || seq != 7 {
		t.Errorf("无执行器也产生无效票据 %d %v", seq, err)
	}
}
func TestR35MultimodalAndRootCause(t *testing.T) {
	const logs = "[星穹多模态] 开始 loading model 权重进入显存：test (audio)...\nINFO: Uvicorn running on http://localhost"
	s, _, ex, _, _, dep := tuningFixture(t)
	ex.probeStdout = startupProbeLog(logs)
	if p, err := s.GetDeploymentLiveStatus(t.Context(), dep.ID); err != nil || p.Stage != "loading" || p.StartupProgress == nil {
		t.Errorf("监听后进度丢失 %s %v", p.Stage, err)
	}
	if p := latestStartupProgress([]string{"Loading pipeline components: 3/7", "[星穹多模态] 模型加载完成并就绪：backend=audio"}); p != nil {
		t.Error("已就绪还重放进度")
	}
	for root, want := range map[string]string{"CUDA out of memory": "显存不足", kvFailureLine: "KV 缓存不足", tokenizerCause: "分词器初始化失败"} {
		for _, sep := range []string{"\n", "\n--- 日志末尾 ---\n"} {
			if got := deploymentFailureReason(ParseLiveProbeOutput(exitedProbe(root + sep + "ConnectionResetError: disconnected"))); !strings.Contains(got, want) {
				t.Errorf("尾部连接错误覆盖根因 %s", root)
			}
		}
	}
}

func TestR35CrossReplicaSameDeploymentSet(t *testing.T) {
	s, store, deps := runningStopFixture(t, 9111)
	peer := NewService(store, core.Settings{Mode: core.ModeLive}, catalog.MustLoad(), bus.NewMemoryBus(), &stubExecutor{})
	s.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
		next, err := peer.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-voxcpm2", NodeID: &deps[0].NodeID, Params: map[string]any{"port": 9112}}, "", "test")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = peer.StopDeployment(t.Context(), next.ID, "test"); err != nil {
			t.Fatal(err)
		}
		return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_GPU__:98304,96256,98,83", "", 0, nil
	})
	old, err := s.GetDeploymentLiveStatus(t.Context(), deps[0].ID)
	if err != nil || old.VRAMUsedGB != nil || old.GPUTemperatureC != nil {
		t.Errorf("另一实例增删部署后旧样本仍有效: %v", err)
	}
	var used float64
	if err := store.SQL.QueryRow("SELECT vram_used_gb FROM pool_nodes").Scan(&used); err != nil || used != 0 {
		t.Fatalf("旧显存落库 %g %v", used, err)
	}
}
