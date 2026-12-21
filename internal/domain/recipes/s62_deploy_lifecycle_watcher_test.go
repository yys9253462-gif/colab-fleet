package recipes

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS62WatcherNoStarvationAndDrama3Probe 验证巡检器取消 20 条固定截断并有界并发防饿死、纳入 deploying 状态、
// 缺失配方 ASR 日志路径推导，以及 Drama-3 /v1/models 回退 /health 探活与不匹配模型拦截。
func TestS62WatcherNoStarvationAndDrama3Probe(t *testing.T) {
	ctx := context.Background()

	t.Run("超过20条启动态部署全部被巡检不饿死且纳入deploying", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		now := core.UTCNowISO()
		// 插入 5 个节点，每个节点放 5 条启动态部署（共 25 条，包含 deploying）
		for n := 0; n < 5; n++ {
			nodeID := fmt.Sprintf("node-watch-%d", n)
			insertTestNode(t, store, nodeID, fmt.Sprintf("巡检节点%d", n), "L4", 24, 195, "live", now)
			for j := 0; j < 5; j++ {
				depID := fmt.Sprintf("dep-watch-%02d-%02d", n, j)
				status := "starting"
				if n == 4 && j == 4 {
					status = "deploying"
				}
				port := 8000 + j
				created := time.Date(2026, 4, 1, 0, n*5+j, 0, 0, time.UTC).Format(time.RFC3339)
				if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES (?, 'model-deepseek-r1-qwen3-8b', 'Qwen3', ?, '巡检节点', ?, ?, ?, '[]', 'Qwen/Qwen3-8B',
          'https://example.test/v1', 'https://example.test/v1/chat/completions', 'openai-chat',
          NULL, 'sk-test', '{}', 'live', ?)`,
					depID, nodeID, status, fmt.Sprintf(`{"port":%d}`, port), fmt.Sprintf("http://127.0.0.1:%d", port), created); err != nil {
					t.Fatal(err)
				}
			}
		}

		var mu sync.Mutex
		seenNodes := map[string]int{}
		var activeCount int64
		var maxConcurrent int64
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			cur := atomic.AddInt64(&activeCount, 1)
			for {
				prev := atomic.LoadInt64(&maxConcurrent)
				if cur <= prev || atomic.CompareAndSwapInt64(&maxConcurrent, prev, cur) {
					break
				}
			}
			time.Sleep(15 * time.Millisecond)
			atomic.AddInt64(&activeCount, -1)
			return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n启动中\n__NEXUS_LOG_END__\n", "", 0, nil
		})
		// 记录每节点被探次数
		origExec := svc.executor
		svc.executor = execFuncWithNode(func(execCtx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
			mu.Lock()
			seenNodes[nodeID]++
			mu.Unlock()
			return origExec.ExecNodeCommand(execCtx, nodeID, cmd, timeout)
		})

		probed := svc.ProbeStartingDeploymentsOnce(ctx)
		if probed != 25 {
			t.Errorf("25 条启动态部署（含 deploying）均应在一轮巡检中覆盖不饿死，实际仅探测 %d 条", probed)
		}
		if atomic.LoadInt64(&maxConcurrent) < 2 {
			t.Errorf("跨节点巡检应启用有界并发，实际最大并发仅 %d", maxConcurrent)
		}
		if seenNodes["node-watch-4"] != 5 {
			t.Errorf("包含 deploying 的末尾节点应被探测 5 次，实际 %d", seenNodes["node-watch-4"])
		}
	})

	t.Run("缺失配方时audio-transcriptions日志推导为nexus_custom", func(t *testing.T) {
		got := expectedLogFileForDeployment(RecipeDeploymentOut{
			EngineType:     "",
			TuningProtocol: "audio-transcriptions",
		}, 8090)
		if got != "nexus_custom_8090.log" {
			t.Errorf("缺失配方时托管转写日志应推导为 nexus_custom_8090.log，实际 %q", got)
		}
	})

	t.Run("Drama3探活走v1_models且回退health返回200空模型时正常就绪、不匹配模型仍判失败", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		now := core.UTCNowISO()
		nodeID := "node-drama3-probe"
		insertTestNode(t, store, nodeID, "G4实卡", "G4-Blackwell-96GB", 96, 236, "live", now)
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-drama-3-int4", NodeID: &nodeID}, "", "admin")
		if err != nil {
			t.Fatalf("部署 Drama-3 失败: %v", err)
		}

		// 1. 模拟 /v1/models 404 自动回退到 /health 返回 HTTP 200 且无 ServedModels
		var probedScript string
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			probedScript = cmd
			return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n[sgl-omni] ready\n__NEXUS_LOG_END__\n__NEXUS_GPU__:98304,78000,30,45\n", "", 0, nil
		})
		live, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
		if err != nil {
			t.Fatalf("探测 Drama-3 失败: %v", err)
		}
		if !strings.Contains(probedScript, "/v1/models") {
			t.Errorf("Drama-3 探针初始路径应为 /v1/models（支持 404 回退 /health），实际脚本不含 /v1/models")
		}
		if !live.Ready || live.Stage != "ready" {
			t.Errorf("Drama-3 回退 /health 200 且进程存活应翻转为 ready，实际 stage=%q ready=%v hint=%q", live.Stage, live.Ready, live.Hint)
		}

		// 2. 端口返回了其他不匹配模型名时仍须铁血判 failed 防止串台
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:OtherOrg/Wrong-Model\n__NEXUS_LOG_START__\nok\n__NEXUS_LOG_END__\n", "", 0, nil
		})
		badLive, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
		if err != nil {
			t.Fatalf("探测不匹配模型失败: %v", err)
		}
		if badLive.Ready || badLive.Stage != "failed" {
			t.Errorf("Drama-3 端口返回他模型时应判 failed，实际 stage=%q ready=%v", badLive.Stage, badLive.Ready)
		}
	})
}

// TestS62TelemetryHealthCrossModeAndMemoryCleanup 验证跨模式 404 隔离、DeploymentHealthResponse 状态语义、
// 迟到探针不篡改 probeFails、PruneDeployments 清理内存泄漏以及 writeBackNodeGPUGuarded 三重拒绝路径。
func TestS62TelemetryHealthCrossModeAndMemoryCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("CheckDeploymentHealth停服返stopped失败返failed离线返node_offline且跨模式返404", func(t *testing.T) {
		svcSim, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-sim-h", "演练卡", "L4", 24, 195, "simulation", now)
		depSim, err := svcSim.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-deepseek-r1-qwen3-8b", Params: map[string]any{"max_model_len": 8192}}, "", "admin")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := svcSim.StopDeployment(ctx, depSim.ID, "admin"); err != nil {
			t.Fatal(err)
		}
		hStopped, err := svcSim.CheckDeploymentHealth(ctx, depSim.ID)
		if err != nil {
			t.Fatalf("查询停服部署健康度失败: %v", err)
		}
		if hStopped.Status != "stopped" || hStopped.Healthy {
			t.Errorf("主动停服部署 status 应为 stopped，实际 %q (healthy=%v)", hStopped.Status, hStopped.Healthy)
		}

		// 插入一条 failed 演练部署
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES ('dep-sim-failed', 'model-deepseek-r1-qwen3-8b', 'Qwen3', 'node-sim-h', '演练卡', 'failed',
          '{"port":8000}', 'http://127.0.0.1:8000', '["[部署诊断] 显存不足"]', 'Qwen/Qwen3-8B',
          'https://example.test/v1', 'https://example.test/v1/chat/completions', 'openai-chat',
          NULL, 'sk-test', '{}', 'simulation', ?)`, now); err != nil {
			t.Fatal(err)
		}
		hFailed, err := svcSim.CheckDeploymentHealth(ctx, "dep-sim-failed")
		if err != nil {
			t.Fatalf("查询失败部署健康度失败: %v", err)
		}
		if hFailed.Status != "failed" || hFailed.Healthy {
			t.Errorf("失败部署 status 应为 failed，实际 %q", hFailed.Status)
		}

		// 插入一条 live 模式部署，在 simulation 模式下查 live-status 和 health 必须返回 ErrNotFound（跨模式隔离）
		insertTestNode(t, store, "node-live-iso", "实盘卡", "L4", 24, 195, "live", now)
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES ('dep-live-iso', 'model-deepseek-r1-qwen3-8b', 'Qwen3', 'node-live-iso', '实盘卡', 'running',
          '{"port":8000}', 'http://127.0.0.1:8000', '[]', 'Qwen/Qwen3-8B',
          'https://example.test/v1', 'https://example.test/v1/chat/completions', 'openai-chat',
          NULL, 'sk-test', '{}', 'live', ?)`, now); err != nil {
			t.Fatal(err)
		}
		if _, err := svcSim.GetDeploymentLiveStatus(ctx, "dep-live-iso"); !errors.Is(err, ErrNotFound) {
			t.Errorf("演练模式查实盘 live-status 应返回 ErrNotFound，实际 %v", err)
		}
		if _, err := svcSim.CheckDeploymentHealth(ctx, "dep-live-iso"); !errors.Is(err, ErrNotFound) {
			t.Errorf("演练模式查实盘 health 应返回 ErrNotFound，实际 %v", err)
		}
	})

	t.Run("PruneDeployments使用nowUTC并清理probeFails与死节点nodeEpochs", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		fixedNow := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		svc.nowFunc = func() time.Time { return fixedNow }
		oldAt := fixedNow.Add(-40 * 24 * time.Hour).Format(time.RFC3339)
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES ('dep-old-stopped-leak', 'model-deepseek-r1-qwen3-8b', 'Qwen3', 'node-gone', '旧卡', 'stopped',
          '{"port":8000}', 'http://127.0.0.1:8000', '[]', 'Qwen/Qwen3-8B',
          'https://example.test/v1', 'https://example.test/v1/chat/completions', 'openai-chat',
          NULL, 'sk-test', '{}', 'simulation', ?)`, oldAt); err != nil {
			t.Fatal(err)
		}
		svc.recordProbeFailure("dep-old-stopped-leak")
		svc.bumpNodeEpoch("node-gone")

		res, err := svc.PruneDeployments(ctx, 30, "admin")
		if err != nil || res.DeletedCount != 1 {
			t.Fatalf("清理历史部署失败: err=%v res=%+v", err, res)
		}
		svc.probeMu.Lock()
		_, hasFail := svc.probeFails["dep-old-stopped-leak"]
		svc.probeMu.Unlock()
		if hasFail {
			t.Error("PruneDeployments 应清理已删除/非活跃部署残留的 probeFails")
		}
		svc.nodeEpochMu.Lock()
		_, hasEpoch := svc.nodeEpochs["node-gone"]
		svc.nodeEpochMu.Unlock()
		if hasEpoch {
			t.Error("PruneDeployments 应清理已不存在节点的 nodeEpochs")
		}
	})

	t.Run("writeBackNodeGPUGuarded三重守卫拒绝代际漂移、节点持锁与活跃集合变更", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		now := core.UTCNowISO()
		nodeID := "node-guard-3"
		insertTestNode(t, store, nodeID, "守卫卡", "G4-Blackwell-96GB", 96, 200, "live", now)
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-deepseek-r1-qwen3-8b", NodeID: &nodeID}, "", "admin")
		if err != nil {
			t.Fatal(err)
		}
		used, total, util, temp := 50.0, 96.0, 80.0, 62.0

		// 1. 代际漂移拒绝
		epoch1 := svc.nodeEpoch(nodeID)
		ticket1, err := svc.issueGPUProbe(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		svc.bumpNodeEpoch(nodeID)
		if svc.writeBackNodeGPUGuarded(ctx, dep, epoch1, []string{dep.ID}, ticket1, &used, &total, &util, &temp) {
			t.Error("节点代际已递增时 writeBackNodeGPUGuarded 必须拒绝回写")
		}

		// 2. 节点持锁拒绝
		epoch2 := svc.nodeEpoch(nodeID)
		ticket2, err := svc.issueGPUProbe(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		_, release, lockErr := svc.lockNodeOperation(ctx, "live", nodeID)
		if lockErr != nil {
			t.Fatal(lockErr)
		}
		if svc.writeBackNodeGPUGuarded(ctx, dep, epoch2, []string{dep.ID}, ticket2, &used, &total, &util, &temp) {
			release()
			t.Error("节点锁被占用时 writeBackNodeGPUGuarded 必须拒绝回写")
		}
		release()

		// 3. 活跃部署集合变更拒绝
		ticket3, err := svc.issueGPUProbe(ctx, nodeID)
		if err != nil {
			t.Fatal(err)
		}
		if svc.writeBackNodeGPUGuarded(ctx, dep, epoch2, []string{"dep-different"}, ticket3, &used, &total, &util, &temp) {
			t.Error("活跃部署集合与库内不匹配时 writeBackNodeGPUGuarded 必须拒绝回写")
		}
	})
}

// TestS62DeploymentFailureDiagnosticsNewRules 验证板报 #2387 Python 版本不兼容等 6 类新增故障诊断规则。
func TestS62DeploymentFailureDiagnosticsNewRules(t *testing.T) {
	cases := []struct {
		name string
		log  string
		want string
	}{
		{
			name: "板报2387_Python版本不兼容",
			log:  "ERROR: Package 'sglang-omni' requires a different Python: 3.13.18 not in '<3.13, >=3.11'",
			want: "Python 版本",
		},
		{
			name: "Drama3_sm80算力架构拦截",
			log:  "RuntimeError: GPTQ-Marlin requires Compute Capability >= 8.0, 不支持 GPTQ-Marlin",
			want: "算力架构",
		},
		{
			name: "404模型仓库不存在",
			log:  "huggingface_hub.errors.RepositoryNotFoundError: 404 Client Error: Repository Not Found for url",
			want: "仓库不存在",
		},
		{
			name: "托管ASR缺少FFmpeg",
			log:  "转写需要 FFmpeg，请先安装",
			want: "FFmpeg",
		},
		{
			name: "缺少sgl-omni入口",
			log:  "[多模态] 未找到 sgl-omni 可执行入口，启动终止",
			want: "sgl-omni",
		},
		{
			name: "torch_CUDA异常",
			log:  "[启动预检] torch CUDA 异常: Found no NVIDIA driver on your system",
			want: "CUDA",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := deploymentFailureReason(LiveProbeParsed{
				HTTPCode:     0,
				ProcessAlive: false,
				Logs:         []string{tc.log},
			})
			if !strings.Contains(got, tc.want) {
				t.Errorf("诊断结果期望包含 %q，实际 %q", tc.want, got)
			}
		})
	}
}

// TestS62DeployIntentWALAndSamePortReconfigGuard 验证预登记意图防重启孤儿与同端口重配断流守卫。
func TestS62DeployIntentWALAndSamePortReconfigGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("实时部署下发前写deploy_intent且不含hf_token、写库后原子清除，重启遗留意图自动收编", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		now := core.UTCNowISO()
		nodeID := "node-wal-1"
		insertTestNode(t, store, nodeID, "预登记卡", "G4-Blackwell-96GB", 96, 236, "live", now)

		var intentSeenDuringExec bool
		var intentRawDuringExec string
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			var val string
			if err := store.Reader().QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key LIKE 'deploy_intent:%' LIMIT 1`).Scan(&val); err == nil && val != "" {
				intentSeenDuringExec = true
				intentRawDuringExec = val
			}
			return "ok", "", 0, nil
		})

		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-deepseek-r1-qwen3-8b",
			NodeID:   &nodeID,
			HFToken:  "hf_TEST_SECRET_DO_NOT_PERSIST_99999",
		}, "", "admin")
		if err != nil {
			t.Fatalf("部署失败: %v", err)
		}
		if !intentSeenDuringExec {
			t.Error("实时模式调用 ExecNodeCommand 期间应在 system_settings 预登记 deploy_intent 记录")
		}
		if strings.Contains(intentRawDuringExec, "hf_TEST_SECRET") {
			t.Errorf("deploy_intent 严禁落盘 hf_token，实际内容: %s", intentRawDuringExec)
		}
		var leftover int
		if err := store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM system_settings WHERE key = ?`, "deploy_intent:"+dep.ID).Scan(&leftover); err != nil {
			t.Fatal(err)
		}
		if leftover != 0 {
			t.Errorf("部署成功提交后 deploy_intent 应被同事务原子清除，实际残留 %d 条", leftover)
		}

		// 模拟控制面在远端受理后崩溃：残留一条 deploy_intent，远端探活返回目标模型存活 -> RecoverDeployingIntents 自动收编入库
		orphanID := "dep-crash-orphan"
		intentVal, _ := json.Marshal(map[string]any{
			"dep_id":      orphanID,
			"kind":        "deploy",
			"mode":        "live",
			"node_id":     nodeID,
			"node_name":   "预登记卡",
			"recipe_id":   "model-deepseek-r1-qwen3-8b",
			"recipe_name": "Qwen3-8B",
			"model_name":  "Qwen/Qwen3-8B",
			"port":        8011,
			"protocol":    "openai-chat",
			"access_url":  "http://127.0.0.1:8011",
			"created_at":  now,
		})
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)`,
			"deploy_intent:"+orphanID, string(intentVal), now); err != nil {
			t.Fatal(err)
		}
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:Qwen/Qwen3-8B\n__NEXUS_LOG_START__\nready\n__NEXUS_LOG_END__\n", "", 0, nil
		})
		recovered := svc.RecoverDeployingIntents(ctx)
		if recovered != 1 {
			t.Fatalf("RecoverDeployingIntents 应收编 1 条重启遗留孤儿部署，实际 %d", recovered)
		}
		got, err := svc.getDeploymentOut(ctx, orphanID, "", nil)
		if err != nil {
			t.Fatalf("收编后的部署记录应已入库: %v", err)
		}
		if got.Status != "running" {
			t.Errorf("远端已就绪的孤儿部署收编后应为 running，实际 %q", got.Status)
		}
		var rem int
		_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM system_settings WHERE key = ?`, "deploy_intent:"+orphanID).Scan(&rem)
		if rem != 0 {
			t.Errorf("收编完成后应清除 deploy_intent 键，实际残留 %d", rem)
		}
	})

	t.Run("同端口换模重配超时断流丢失守卫标记时定向探活识别已切新模型并清理孤儿", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		now := core.UTCNowISO()
		nodeID := "node-reconfig-drop"
		insertTestNode(t, store, nodeID, "重配卡", "G4-Blackwell-96GB", 96, 236, "live", now)
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-deepseek-r1-qwen3-8b", NodeID: &nodeID}, "", "admin")
		if err != nil {
			t.Fatal(err)
		}

		cleanedPort := false
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if strings.Contains(cmd, "__NEXUS_HTTP__") {
				// 定向探活发现端口其实已经切成了新模型
				return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:Qwen/Qwen3-14B\n__NEXUS_LOG_START__\nready\n__NEXUS_LOG_END__\n", "", 0, nil
			}
			if strings.Contains(cmd, "RUNNER_SCRIPT") {
				// 模拟同端口重配启动脚本超时断流（stdout 为空，不含 PortGuardDoneMarker）
				return "", "timeout", -1, context.DeadlineExceeded
			}
			cleanedPort = true
			return "ok", "", 0, nil
		})

		_, err = svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
			Params: map[string]any{"model_id": "Qwen/Qwen3-14B"},
		}, "", "admin")
		if err == nil {
			t.Fatal("断流重配应返回错误")
		}
		if !cleanedPort {
			t.Error("同端口换模断流且定向探活发现已切为新模型时，必须主动清理端口回收孤儿进程")
		}
		var status string
		if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&status); err != nil {
			t.Fatal(err)
		}
		if status != "failed" {
			t.Errorf("已清理孤儿端口后原部署应落盘为 failed，实际 %q", status)
		}
	})
}

// TestS62DeploySafetyParamsKeysAndTuning 验证部署安全、参数校验、错误日志、密钥策略、热调 instructions 与时间解析修复。
func TestS62DeploySafetyParamsKeysAndTuning(t *testing.T) {
	ctx := context.Background()

	t.Run("SaveHFToken在预检失败时不覆写原全局令牌且非官方HF_ENDPOINT拦门禁模型", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		svc.SetVault(core.NewVaultWithSecret(t.TempDir(), "FAKE-MASTER-KEY-FOR-S62-TEST-ONLY-0001"))
		if err := svc.saveEncryptedHFToken(ctx, "hf_OLD_GOOD_TOKEN_11111"); err != nil {
			t.Fatal(err)
		}
		now := core.UTCNowISO()
		nodeID := "node-hf-check"
		insertTestNode(t, store, nodeID, "门禁卡", "G4-Blackwell-96GB", 96, 236, "live", now)

		// 1. executor==nil 导致预检失败时，不得覆写原 hf_token_encrypted
		svc.executor = nil
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:    "model-deepseek-r1-qwen3-8b",
			NodeID:      &nodeID,
			HFToken:     "hf_NEW_BAD_TOKEN_22222",
			SaveHFToken: true,
		}, "", "admin"); err == nil || !strings.Contains(err.Error(), "未挂载远端执行器") {
			t.Fatalf("executor==nil 时应报未挂载远端执行器，实际 %v", err)
		}
		_, curTok := svc.resolveHFEnv(ctx, "")
		if curTok != "hf_OLD_GOOD_TOKEN_11111" {
			t.Errorf("预检失败不应覆写原保存的全局令牌，实际变成了 %q", curTok)
		}

		// 2. 非官方 HF_ENDPOINT（镜像站）部署门禁模型预检返回 400 并说明令牌将被剥离
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) { return "ok", "", 0, nil })
		t.Setenv("HF_ENDPOINT", "https://hf-mirror.com")
		// 找一个 requires_hf_token=true 的门禁配方（或自建一个 gated_access=true 的配方）
		gatedRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "门禁测试模型",
			Category:        "llm",
			EstimatedVRAMGB: 16,
			EstimatedDiskGB: 20,
			ModelRepo:       "meta-llama/Llama-3.1-8B-Instruct",
			WorkflowJSON: map[string]any{
				"engine":       "vllm",
				"model_id":     "meta-llama/Llama-3.1-8B-Instruct",
				"gated_access": true,
				"port":         8000,
			},
		}, "admin")
		if err != nil {
			t.Fatal(err)
		}
		_, err = svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: gatedRec.ID,
			NodeID:   &nodeID,
			HFToken:  "hf_GATED_TOKEN_33333",
		}, "", "admin")
		if !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "剥离") {
			t.Errorf("非官方 HF_ENDPOINT 部署门禁模型应报 ErrBadRequest 并提示令牌会被剥离，实际 %v", err)
		}
	})

	t.Run("params禁止敏感键、port与service_port冲突报错、仅传service_port生效、非法steps_frames_fps报错", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-param-check", "校验卡", "G4-Blackwell-96GB", 96, 236, "simulation", now)

		// 1. 敏感键拦截
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-deepseek-r1-qwen3-8b",
			Params:   map[string]any{"hf_token": "hf_LEAK_TEST"},
		}, "", "admin"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("params 中夹带 hf_token 应返回 ErrBadRequest，实际 %v", err)
		}
		// 2. port 与 service_port 冲突
		if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-deepseek-r1-qwen3-8b",
			Params:   map[string]any{"port": 8001, "service_port": 8002},
		}, "", "admin"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("port 与 service_port 不一致应返回 ErrBadRequest，实际 %v", err)
		}
		// 3. 仅传 service_port 时应同步生效
		depSvcPort, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-deepseek-r1-qwen3-8b",
			Params:   map[string]any{"service_port": 8123},
		}, "", "admin")
		if err != nil {
			t.Fatalf("仅传 service_port 部署失败: %v", err)
		}
		if depSvcPort.AccessURL == nil || !strings.HasSuffix(*depSvcPort.AccessURL, ":8123") {
			t.Errorf("仅传 service_port=8123 时部署端口应生效为 8123，实际 access_url=%v", depSvcPort.AccessURL)
		}
		// 4. 显式传 steps=0 / frames=-5 / fps=999 均须拒 400
		for _, bad := range []map[string]any{
			{"steps": 0},
			{"steps": 999},
			{"frames": -5},
			{"fps": 2},
		} {
			if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
				RecipeID: "model-minimax-h3",
				Params:   bad,
			}, "", "admin"); !errors.Is(err, ErrBadRequest) {
				t.Errorf("非法媒体参数 %v 应返回 ErrBadRequest，实际 %v", bad, err)
			}
		}
		// 5. ReconfigureDeployment 也拦截敏感键与非法数值
		if _, err := svc.ReconfigureDeployment(ctx, depSvcPort.ID, DeploymentReconfigureRequest{
			Params: map[string]any{"api_key": "sk-leak"},
		}, "", "admin"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("重配 params 夹带敏感键应返回 ErrBadRequest，实际 %v", err)
		}
	})

	t.Run("mapServiceError不吞错且cleanDeploymentPort不打印nil", func(t *testing.T) {
		var buf bytes.Buffer
		origOut := log.Writer()
		log.SetOutput(&buf)
		defer log.SetOutput(origOut)

		joinedLaunch := errors.Join(
			&deploymentLaunchError{message: "远端启动脚本执行失败（端口 8000，退出码 1）。测试"},
			errors.New("cleanupErr: 端口 8000 清理超时"),
		)
		mapped1 := mapServiceError(joinedLaunch)
		if strings.Contains(mapped1.Error(), "cleanupErr") {
			t.Errorf("对外响应不应泄漏内部清理报错: %s", mapped1.Error())
		}
		if !strings.Contains(buf.String(), "cleanupErr") {
			t.Errorf("服务端内部日志应记录被 join 的清理错误，实际日志: %s", buf.String())
		}

		buf.Reset()
		wrappedReload := fmt.Errorf("%w: %w", errReloadWriteFailed, errors.New("sqlite_busy_detail_42"))
		mapped2 := mapServiceError(wrappedReload)
		if strings.Contains(mapped2.Error(), "sqlite_busy_detail_42") {
			t.Errorf("对外响应不应泄漏写库明细: %s", mapped2.Error())
		}
		if !strings.Contains(buf.String(), "sqlite_busy_detail_42") {
			t.Errorf("errReloadWriteFailed 服务端日志不应吞错，实际日志: %s", buf.String())
		}

		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			return "", "fuser: permission denied on port 8000", 1, nil
		})
		cleanErr := svc.cleanDeploymentPort(ctx, "n1", 8000)
		if cleanErr == nil || strings.Contains(cleanErr.Error(), "<nil>") || !strings.Contains(cleanErr.Error(), "permission denied") {
			t.Errorf("cleanDeploymentPort 退出码非零且 err==nil 时应展示脱敏 stderr 而非 <nil>，实际: %v", cleanErr)
		}
	})

	t.Run("rotateDeploymentKey保护升级密钥、普通独立密钥停用过期视图告警、固定密钥大小写防意外脱离", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		svc.SetVault(core.NewVaultWithSecret(t.TempDir(), "FAKE-MASTER-KEY-FOR-S62-TEST-ONLY-0002"))
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-key-1", "密钥卡", "G4-Blackwell-96GB", 96, 236, "simulation", now)
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-deepseek-r1-qwen3-8b"}, "", "admin")
		if err != nil {
			t.Fatal(err)
		}
		origKeyID := derefString(dep.GatewayAccess.APIKeyID)
		// 1. 将普通独立密钥设为过期，视图不得再回显明文且须给出过期原因
		past := time.Now().UTC().Add(-time.Hour).Format(time.RFC3339)
		if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET expires_at = ? WHERE id = ?`, past, origKeyID); err != nil {
			t.Fatal(err)
		}
		viewExp, err := svc.getDeploymentOut(ctx, dep.ID, "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if viewExp.GatewayAccess.APIKey != nil {
			t.Error("已过期的普通独立密钥视图绝不可继续回显明文")
		}
		if !strings.Contains(viewExp.GatewayAccess.KeyUnavailableReason, "过期") {
			t.Errorf("已过期普通独立密钥应提示过期原因，实际 %q", viewExp.GatewayAccess.KeyUnavailableReason)
		}
		// 恢复有效期并升级为全模型白名单 []，随后 revokePrevious=true 重签，升级密钥不得被误停用
		if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET expires_at = NULL, allowed_models_json = '[]' WHERE id = ?`, origKeyID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RotateDeploymentKey(ctx, dep.ID, true, "", "admin"); err != nil {
			t.Fatalf("重签部署密钥失败: %v", err)
		}
		var enabled int
		if err := store.Reader().QueryRowContext(ctx, `SELECT enabled FROM gateway_keys WHERE id = ?`, origKeyID).Scan(&enabled); err != nil {
			t.Fatal(err)
		}
		if enabled != 1 {
			t.Error("已升级为全模型白名单 [] 的旧密钥在 revokePrevious=true 重签时必须受保护保持启用")
		}

		// 2. 固定密钥仅改模型名大小写重配时，不应静默脱离固定密钥签出孤立新密钥（换用独立模型避免受上一步全模型 [] 密钥影响）
		depFixed, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:        "model-gemma4-e4b-it",
			ReplaceExisting: true,
			Params:          map[string]any{"port": 8012},
			FixedModelKey:   true,
		}, "", "admin")
		if err != nil {
			t.Fatalf("部署固定密钥模型失败: %v", err)
		}
		_, err = svc.ReconfigureDeployment(ctx, depFixed.ID, DeploymentReconfigureRequest{
			Params: map[string]any{"model_id": strings.ToLower(depFixed.ModelName)},
		}, "", "admin")
		if !errors.Is(err, ErrBadRequest) {
			t.Errorf("固定密钥模型仅改大小写重配应明确拦截 ErrBadRequest 而非意外脱离固定密钥，实际 err=%v", err)
		}
		// 3. 已停用或已过期的固定密钥触发重签必须明确拒 409（ErrConflict）
		fixedKeyID := derefString(depFixed.GatewayAccess.APIKeyID)
		if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET enabled = 0 WHERE id = ?`, fixedKeyID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RotateDeploymentKey(ctx, depFixed.ID, true, "", "admin"); !errors.Is(err, ErrConflict) {
			t.Errorf("已停用固定密钥重签应拒 ErrConflict，实际 %v", err)
		}
		if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET enabled = 1, expires_at = ? WHERE id = ?`, past, fixedKeyID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.RotateDeploymentKey(ctx, depFixed.ID, true, "", "admin"); !errors.Is(err, ErrConflict) {
			t.Errorf("已过期固定密钥重签应拒 ErrConflict，实际 %v", err)
		}
	})

	t.Run("热调instructions对CosyVoice3和MOSS放行对Kokoro拦截且ANSI启动进度正确解析", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		now := core.UTCNowISO()
		insertTestNode(t, store, "node-audio-tune", "音频卡", "G4-Blackwell-96GB", 96, 236, "simulation", now)
		depCosy, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-cosyvoice3-0.5b", Params: map[string]any{"port": 8091}}, "", "admin")
		if err != nil {
			t.Fatal(err)
		}
		depKokoro, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-kokoro-82m", Params: map[string]any{"port": 8092}}, "", "admin")
		if err != nil {
			t.Fatal(err)
		}
		ins := "请用轻快的四川话播报"
		updated, err := svc.UpdateDeploymentTuning(ctx, depCosy.ID, RuntimeTuningConfig{Instructions: &ins}, "", "admin")
		if err != nil {
			t.Fatalf("CosyVoice3 热调 instructions 应放行: %v", err)
		}
		if updated.RuntimeTuning.Instructions == nil || *updated.RuntimeTuning.Instructions != ins {
			t.Errorf("热调回读 instructions 不一致: %+v", updated.RuntimeTuning.Instructions)
		}
		if _, err := svc.UpdateDeploymentTuning(ctx, depKokoro.ID, RuntimeTuningConfig{Instructions: &ins}, "", "admin"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("Kokoro 热调 instructions 应被拒 ErrBadRequest，实际 %v", err)
		}

		// ANSI 包裹的 Loading pipeline components 不应被 Uvicorn running on 提前清空进度
		prog := latestStartupProgress([]string{
			"\x1b[32mLoading pipeline components...\x1b[0m: 2/6",
			"INFO: Uvicorn running on http://127.0.0.1:8188",
		})
		if prog == nil || prog.Phase != "loading" {
			t.Errorf("带 ANSI 颜色码的 Loading pipeline components 应识别 hasPipeline=true，实际 %+v", prog)
		}

		// cloudStartForDeployment 兼容 RFC3339Nano 与注入的 nowFunc
		fixedNow := time.Date(2026, 4, 10, 10, 0, 0, 0, time.UTC)
		svc.nowFunc = func() time.Time { return fixedNow }
		cNano := fixedNow.Add(-2 * time.Minute).Format(time.RFC3339Nano)
		sNano := fixedNow.Add(-3 * time.Minute).Add(123456 * time.Nanosecond).Format(time.RFC3339Nano)
		if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO pool_nodes (id, name, gpu_type, source_type, vram_total_gb, disk_total_gb, status, mode, runtime_started_at, last_heartbeat_at, created_at, updated_at)
VALUES ('node-colab-nano', '纳秒卡', 'L4', 'colab', 24, 195, 'running', 'live', ?, ?, ?, ?)`,
			sNano, cNano, cNano, cNano); err != nil {
			t.Fatal(err)
		}
		gotStart, err := svc.cloudStartForDeployment(ctx, "node-colab-nano", "live")
		if err != nil || gotStart.IsZero() {
			t.Errorf("cloudStartForDeployment 应兼容 RFC3339Nano 与 nowFunc，实际 time=%v err=%v", gotStart, err)
		}
	})
}

type execFuncWithNode func(ctx context.Context, nodeID, command string, timeout time.Duration) (string, string, int, error)

func (f execFuncWithNode) ExecNodeCommand(ctx context.Context, nodeID, command string, timeout time.Duration) (string, string, int, error) {
	return f(ctx, nodeID, command, timeout)
}
