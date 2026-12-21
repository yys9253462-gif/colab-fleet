package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type cl64NodeRouterExec struct {
	mu      sync.Mutex
	handler func(ctx context.Context, nodeID, cmd string) (string, string, int, error)
}

func (e *cl64NodeRouterExec) ExecNodeCommand(ctx context.Context, nodeID, cmd string, _ time.Duration) (string, string, int, error) {
	return e.handler(ctx, nodeID, cmd)
}

func TestCL64B0602DeployIntentRecoveryStrictSemantics(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()
	nodeID := "node-cl64-b0602"
	insertTestNode(t, store, nodeID, "测试A100", "A100-80GB", 80, 200, "live", now)

	// 1. 截断探针（缺少 __NEXUS_ALIVE__）绝不能误删意图，必须返回 0 保留重试。
	truncID := "dep-cl64-trunc"
	if err := svc.recordDeployIntent(ctx, deployIntentRecord{
		DepID: truncID, Kind: "deploy", Mode: "live", NodeID: nodeID, NodeName: "测试A100",
		RecipeID: "model-deepseek-r1-qwen3-8b", RecipeName: "Qwen3-8B", ModelName: "Qwen/Qwen3-8B",
		Port: 8011, Protocol: "openai-chat", EngineType: "vllm", AccessURL: "http://127.0.0.1:8011", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		return "__NEXUS_HTTP__:000\n", "", 0, nil
	})
	if n := svc.RecoverDeployingIntents(ctx); n != 0 {
		t.Fatalf("截断探针不应结算意图，实际处理 %d", n)
	}
	var cnt int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM system_settings WHERE key = ?`, deployIntentKey(truncID)).Scan(&cnt)
	if cnt != 1 {
		t.Fatalf("截断探针误删了 deploy_intent，残留 %d", cnt)
	}

	// 2. 非 custom/非 Drama 3 返回 HTTP 200 但未报告 ServedModels，收编后须保持 starting 且 ready_at 为空；同时尊重 FixedModelKey=true。
	svc.deleteDeployIntent(ctx, truncID)
	fixedID := "dep-cl64-fixed"
	if err := svc.recordDeployIntent(ctx, deployIntentRecord{
		DepID: fixedID, Kind: "deploy", Mode: "live", NodeID: nodeID, NodeName: "测试A100",
		RecipeID: "model-deepseek-r1-qwen3-8b", RecipeName: "Qwen3-8B", ModelName: "Qwen/Qwen3-8B",
		Port: 8012, Protocol: "openai-chat", EngineType: "vllm", AccessURL: "http://127.0.0.1:8012",
		FixedModelKey: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nbooting\n__NEXUS_LOG_END__\n", "", 0, nil
	})
	if n := svc.RecoverDeployingIntents(ctx); n != 1 {
		t.Fatalf("期望收编 1 条，实际 %d", n)
	}
	gotFixed, err := svc.getDeploymentOut(ctx, fixedID, "", nil)
	if err != nil {
		t.Fatalf("读取收编部署失败：%v", err)
	}
	if gotFixed.Status != "starting" || gotFixed.ReadyAt != "" {
		t.Fatalf("未报告模型身份的 HTTP 200 收编应保持 starting 且 ready_at 为空，实际 status=%q ready_at=%q", gotFixed.Status, gotFixed.ReadyAt)
	}
	var fm, fmod string
	if err := store.Reader().QueryRowContext(ctx, `SELECT fixed_mode, fixed_model FROM gateway_keys WHERE id = ?`, derefString(gotFixed.GatewayAccess.APIKeyID)).Scan(&fm, &fmod); err != nil {
		t.Fatalf("查询新建密钥失败：%v", err)
	}
	if fm != "live" || fmod != "Qwen/Qwen3-8B" {
		t.Fatalf("FixedModelKey=true 收编新建密钥未写入 fixed_mode/fixed_model，实际 %q / %q", fm, fmod)
	}

	// 3. reconfigure 跨端口且新端口已死：必须将 OldDepID 一并纳入 StopActiveInTx，防止僵尸活跃路由。
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		return "ok", "", 0, nil
	})
	baseDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        "model-deepseek-r1-qwen3-8b",
		NodeID:          &nodeID,
		ReplaceExisting: true,
		Params:          map[string]any{"port": 8021},
	}, "https://gw.test", "admin")
	if err != nil {
		t.Fatalf("预置旧部署失败：%v", err)
	}
	oldKeyID := derefString(baseDep.GatewayAccess.APIKeyID)
	reconfDeadID := "dep-cl64-reconf-dead"
	if err := svc.recordDeployIntent(ctx, deployIntentRecord{
		DepID: reconfDeadID, Kind: "reconfigure", Mode: "live", NodeID: nodeID, NodeName: "测试A100",
		RecipeID: baseDep.RecipeID, RecipeName: baseDep.RecipeName, ModelName: baseDep.ModelName,
		Port: 8022, OldPort: 8021, OldDepID: baseDep.ID, Protocol: baseDep.TuningProtocol, EngineType: "vllm",
		AccessURL: "http://127.0.0.1:8022", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0\n__NEXUS_LOG_START__\nexit\n__NEXUS_LOG_END__\n", "", 0, nil
	})
	if n := svc.RecoverDeployingIntents(ctx); n != 1 {
		t.Fatalf("跨端口死意图应结算 1 条，实际 %d", n)
	}
	var oldStatus string
	_ = store.Reader().QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, baseDep.ID).Scan(&oldStatus)
	if oldStatus != "stopped" {
		t.Fatalf("跨端口重配失败结算后 OldDepID 应停服为 stopped，实际 %q", oldStatus)
	}

	// 4. reconfigure 收编优先按 OldDepID 复用 planReloadKeyInTx 继承原未受限独立密钥。
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) { return "ok", "", 0, nil })
	indDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:      "model-qwen4-35b-a3b-fp8",
		NodeID:        &nodeID,
		Params:        map[string]any{"port": 8031},
		ForceOverride: true,
	}, "https://gw.test", "admin")
	if err != nil {
		t.Fatalf("预置独立密钥部署失败：%v", err)
	}
	indKeyID := derefString(indDep.GatewayAccess.APIKeyID)
	if indKeyID == "" || indKeyID == oldKeyID {
		t.Fatalf("独立密钥编号异常：%q", indKeyID)
	}
	reconfAliveID := "dep-cl64-reconf-alive"
	if err := svc.recordDeployIntent(ctx, deployIntentRecord{
		DepID: reconfAliveID, Kind: "reconfigure", Mode: "live", NodeID: nodeID, NodeName: "测试A100",
		RecipeID: indDep.RecipeID, RecipeName: indDep.RecipeName, ModelName: indDep.ModelName,
		Port: 8032, OldPort: 8031, OldDepID: indDep.ID, Protocol: indDep.TuningProtocol, EngineType: "vllm",
		AccessURL: "http://127.0.0.1:8032", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + indDep.ModelName + "\n__NEXUS_LOG_START__\nready\n__NEXUS_LOG_END__\n", "", 0, nil
	})
	if n := svc.RecoverDeployingIntents(ctx); n != 1 {
		t.Fatalf("reconfigure 收编应处理 1 条，实际 %d", n)
	}
	recInd, err := svc.getDeploymentOut(ctx, reconfAliveID, "", nil)
	if err != nil {
		t.Fatalf("查询收编后的重配部署失败：%v", err)
	}
	if derefString(recInd.GatewayAccess.APIKeyID) != indKeyID {
		t.Fatalf("reconfigure 收编应继承原独立密钥 %q，实际得到 %q", indKeyID, derefString(recInd.GatewayAccess.APIKeyID))
	}
	if recInd.Status != "running" || recInd.ReadyAt == "" {
		t.Fatalf("端口已上报目标模型时应转为 running 且写 ready_at，实际 status=%q ready_at=%q", recInd.Status, recInd.ReadyAt)
	}
}

func TestCL64B0603SamePortModelSwapRetainsIntentWhenLoading(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()
	nodeID := "node-cl64-b0603"
	insertTestNode(t, store, nodeID, "换模A100", "A100-80GB", 80, 200, "live", now)

	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) { return "ok", "", 0, nil })
	oldDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-deepseek-r1-qwen3-8b",
		NodeID:   &nodeID,
		Params:   map[string]any{"port": 8041},
	}, "https://gw.test", "admin")
	if err != nil {
		t.Fatalf("部署旧模型失败：%v", err)
	}

	// 同端口换模重配：首次下发断流（无端口守卫标记），定向探活显示进程存活但 HTTP 503（新模型正在加载）。
	call := 0
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		call++
		if call == 1 {
			return "", "broken pipe", 255, errors.New("ssh stream closed")
		}
		return "__NEXUS_HTTP__:503\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nloading weights\n__NEXUS_LOG_END__\n", "", 0, nil
	})
	_, err = svc.ReconfigureDeployment(ctx, oldDep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"model_id": "Qwen/Qwen3-14B", "port": 8041},
	}, "https://gw.test", "admin")
	if err == nil {
		t.Fatalf("断流重配应返回错误")
	}

	var intentCount int
	_ = store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM system_settings WHERE key LIKE ?`, deployIntentKeyPrefix+"%").Scan(&intentCount)
	if intentCount != 1 {
		t.Fatalf("同端口换模进程存活但未返回 200 时绝不能删除 deploy_intent，实际残留 %d 条", intentCount)
	}

	// 在远端仍为 HTTP 503 且旧部署活跃时，巡检暂缓收编，继续保留意图。
	if n := svc.RecoverDeployingIntents(ctx); n != 0 {
		t.Fatalf("远端模型身份尚未确认前应暂缓收编，实际处理 %d", n)
	}
	// 待新模型就绪返回 HTTP 200 + 新模型标识，巡检自动收编新部署并停旧部署。
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:Qwen/Qwen3-14B\n__NEXUS_LOG_START__\nready\n__NEXUS_LOG_END__\n", "", 0, nil
	})
	if n := svc.RecoverDeployingIntents(ctx); n != 1 {
		t.Fatalf("新模型就绪后巡检应收编 1 条，实际 %d", n)
	}
	var oldSt string
	_ = store.Reader().QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, oldDep.ID).Scan(&oldSt)
	if oldSt != "stopped" {
		t.Fatalf("新模型收编后旧部署应自动停服为 stopped，实际 %q", oldSt)
	}
}

func TestCL64B0604ReconfigureHFTokenAndGatedPreflight(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()
	nodeID := "node-cl64-b0604"
	insertTestNode(t, store, nodeID, "门控G4", "G4-Blackwell-96GB", 96, 300, "live", now)

	gatedRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "门控测试配方",
		Category:        "llm",
		DefaultGPU:      "A100-40GB",
		EstimatedVRAMGB: 18,
		EstimatedDiskGB: 25,
		ModelRepo:       "gated-org/demo-gated-8b",
		ParamsB:         8,
		DefaultQuant:    "bf16",
		WorkflowJSON: map[string]any{
			"engine":        "vllm",
			"model_id":      "gated-org/demo-gated-8b",
			"port":          8051,
			"health_path":   "/v1/models",
			"max_model_len": 8192,
			"gated_access":  true,
		},
	}, "admin")
	if err != nil {
		t.Fatalf("创建测试配方失败：%v", err)
	}
	if !gatedRec.RequiresHFToken {
		t.Fatalf("gated_access=true 配方应解析出 RequiresHFToken=true")
	}

	var execCount int
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		execCount++
		return "ok", "", 0, nil
	})
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: gatedRec.ID,
		NodeID:   &nodeID,
		HFToken:  "hf_TEST_ONLY_TOKEN_INIT_1234",
	}, "https://gw.test", "admin")
	if err != nil {
		t.Fatalf("首次部署门控模型失败：%v", err)
	}

	// 1. 重配门控模型未传令牌且全局无令牌 -> 必须在清理旧端口前直接返回 ErrBadRequest（不执行任何远端命令）。
	beforeExec := execCount
	_, err = svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"port": 8052},
	}, "https://gw.test", "admin")
	if !errors.Is(err, ErrBadRequest) {
		t.Fatalf("重配门控模型缺令牌应返回 ErrBadRequest，实际：%v", err)
	}
	if execCount != beforeExec {
		t.Fatalf("令牌预检未通过前不应执行任何远端清理或启动命令，execCount 变化 %d -> %d", beforeExec, execCount)
	}

	// 2. 配置非官方镜像站 HF_ENDPOINT -> 返回 ErrBadRequest。
	t.Setenv("HF_ENDPOINT", "https://hf-mirror.example.test")
	_, err = svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params:  map[string]any{"port": 8052},
		HFToken: "hf_TEST_ONLY_TOKEN_RECONF_9999",
	}, "https://gw.test", "admin")
	if !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "镜像站") {
		t.Fatalf("非官方镜像站重配门控模型应返回 ErrBadRequest，实际：%v", err)
	}

	// 3. 清空非官方镜像站并传入 req.HFToken -> 重配成功且令牌绝不落入 params_json。
	t.Setenv("HF_ENDPOINT", "")
	res, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params:  map[string]any{"port": 8052},
		HFToken: "hf_TEST_ONLY_TOKEN_RECONF_9999",
	}, "https://gw.test", "admin")
	if err != nil {
		t.Fatalf("传合法令牌重配门控模型应成功，实际：%v", err)
	}
	var rawParams string
	_ = store.Reader().QueryRowContext(ctx, `SELECT params_json FROM recipe_deployments WHERE id = ?`, res.Deployment.ID).Scan(&rawParams)
	if strings.Contains(rawParams, "hf_TEST_ONLY_TOKEN_RECONF_9999") {
		t.Fatalf("HFToken 严禁落入 params_json：%s", rawParams)
	}
}

func TestCL64B0605FailureRulePriorityAndLaunchFailureStdout(t *testing.T) {
	// ResolutionImpossible 在前，通用 No matching distribution found 在后 -> 必须按规则优先级命中精确的依赖冲突。
	probe := LiveProbeParsed{
		HTTPCode: 0,
		rawLogs: []string{
			"ERROR: ResolutionImpossible: for help visit https://pip.pypa.io",
			"ERROR: No matching distribution found for foo==9.9.9",
		},
	}
	reason, matched := classifyDeploymentFailure(probe)
	if !matched || !strings.Contains(reason, "依赖版本存在冲突") {
		t.Fatalf("优先级匹配失败：期望命中依赖冲突，实际 matched=%v reason=%q", matched, reason)
	}

	// 中文 Python 版本不兼容日志正确命中。
	zhProbe := LiveProbeParsed{
		HTTPCode: 0,
		rawLogs:  []string{"[星穹多模态] 错误：当前节点 Python 版本不兼容，需要 Python 3.12 独立隔离环境"},
	}
	if r, ok := classifyDeploymentFailure(zhProbe); !ok || !strings.Contains(r, "Python 版本") {
		t.Fatalf("中文 Python 版本不兼容未命中：ok=%v reason=%q", ok, r)
	}

	// LIVE-BUG-11：HF Xet 429 Too Many Requests / CAS Client Error 命中清晰中文限速诊断。
	rateProbe := LiveProbeParsed{
		HTTPCode: 0,
		rawLogs: []string{
			"RuntimeError: Task error: File reconstruction error: CAS Client Error: Request error: HTTP status client error (429 Too Many Requests), domain: https://us.gcp.cdn.hf.co/xorbs/default/abc",
		},
	}
	if r, ok := classifyDeploymentFailure(rateProbe); !ok || !strings.Contains(r, "429") || !strings.Contains(r, "HF_TOKEN") {
		t.Fatalf("LIVE-BUG-11 429/CAS Client Error 未命中中文限速诊断：ok=%v reason=%q", ok, r)
	}

	// describeLaunchFailure 合并 stdout 与 stderr 并精准识别三类新增提示。
	for _, tc := range []struct {
		stdout string
		stderr string
		want   string
	}{
		{"[安全拦截] 运行目录属主异常 hf_SECRET_XYZ", "", "安全预检已拦截"},
		{"[语音转写] 转写需要 ffmpeg，请先安装", "", "缺少 FFmpeg"},
		{"", "创建独立隔离虚拟环境失败（拒绝污染宿主机环境）", "独立隔离虚拟环境失败"},
	} {
		err := describeLaunchFailure(8090, 1, tc.stdout, tc.stderr, nil, false)
		if !strings.Contains(err.Error(), tc.want) {
			t.Errorf("describeLaunchFailure 未命中 %q，实际：%q", tc.want, err.Error())
		}
		if strings.Contains(err.Error(), "hf_SECRET_XYZ") {
			t.Errorf("describeLaunchFailure 泄露了原始令牌：%q", err.Error())
		}
	}
}

func TestCL64B0608Drama3PipelineAndBelowSM80Guards(t *testing.T) {
	// 1. pipeline_kind == "drama3_sglang_omni" 即使自定义模型仓名不含 drama-3 仍须识别。
	if !isDrama3PipelineOrModel("my-org/custom-voice-int4", map[string]any{"pipeline_kind": "drama3_sglang_omni"}, nil) {
		t.Fatalf("pipeline_kind=drama3_sglang_omni 必须识别为 Drama 3")
	}

	// 2. isBelowSM80GPU 覆盖 T4/V100/P100/RTX 20xx 并放行 L4/A100/G4。
	for _, oldGPU := range []string{"T4-16GB", "Tesla V100-SXM2-16GB", "P100-16GB", "RTX 2080 Ti"} {
		if !isBelowSM80GPU(oldGPU) {
			t.Errorf("旧架构显卡 %q 应被 isBelowSM80GPU 拦截", oldGPU)
		}
	}
	for _, modernGPU := range []string{"L4-24GB", "A100-80GB", "G4-Blackwell-96GB", "H100-80GB"} {
		if isBelowSM80GPU(modernGPU) {
			t.Errorf("现代架构显卡 %q 不应被 isBelowSM80GPU 误拦", modernGPU)
		}
	}

	// 3. buildGatewayExamples 对 drama-3 输出专属有声剧与算力提示。
	curlEx, _, presets := buildGatewayExamples("https://gw.test/v1", "https://gw.test/v1/audio/speech", string(catalog.ProtocolAudioSpeech), "fishaudio/drama-3-int4", "sk-demo")
	raw, _ := json.Marshal(presets)
	if !strings.Contains(string(raw), "SGLang Omni") || !strings.Contains(string(raw), "A100-80GB") || !strings.Contains(curlEx, "有声剧") {
		t.Fatalf("Drama 3 接入示例未命中专属分支：curl=%s presets=%s", curlEx, string(raw))
	}
}

func TestCL64B0609MinFramesHubTiersAndSSHCoexistCapacity(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()
	nodeID := "node-cl64-h3"
	insertTestNode(t, store, nodeID, "视频G4", "G4-Blackwell-96GB", 96, 200, "simulation", now)

	// 1. MiniMax-H3 部署/热调/重配传入 frames=49（< 124）均返回 ErrBadRequest。
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-minimax-h3",
		NodeID:   &nodeID,
		Params:   map[string]any{"frames": 49},
	}, "https://gw.test", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("MiniMax-H3 部署传 frames=49 应返 ErrBadRequest，实际：%v", err)
	}
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-minimax-h3",
		NodeID:   &nodeID,
		Params:   map[string]any{"frames": 124},
	}, "https://gw.test", "admin")
	if err != nil {
		t.Fatalf("MiniMax-H3 部署传 frames=124 应成功：%v", err)
	}
	badFrames := 60
	if _, err := svc.UpdateDeploymentTuning(ctx, dep.ID, RuntimeTuningConfig{Frames: &badFrames}, "https://gw.test", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("MiniMax-H3 热调传 frames=60 应返 ErrBadRequest，实际：%v", err)
	}
	if _, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		Params: map[string]any{"frames": 60},
	}, "https://gw.test", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("MiniMax-H3 重配传 frames=60 应返 ErrBadRequest，实际：%v", err)
	}

	// 2. estimateHubResources 按 paramsB 分档估算社区图像/视频资源。
	vImgBig, _, gImgBig := estimateHubResources("image", "org/img-30b", 30, "bf16", false)
	vImgSmall, _, gImgSmall := estimateHubResources("image", "org/img-3b", 3, "fp16", false)
	if vImgBig <= vImgSmall || gImgBig != "A100-40GB" || gImgSmall != "T4-16GB" {
		t.Fatalf("社区图像分档异常：big=(%.1f,%s) small=(%.1f,%s)", vImgBig, gImgBig, vImgSmall, gImgSmall)
	}
	vVidBig, _, gVidBig := estimateHubResources("video", "org/vid-30b", 30, "bf16", false)
	vVidSmall, _, _ := estimateHubResources("video", "org/vid-2b", 2, "bf16", false)
	if vVidBig <= vVidSmall || gVidBig != "A100-80GB" {
		t.Fatalf("社区视频分档异常：big=(%.1f,%s) small=%.1f", vVidBig, gVidBig, vVidSmall)
	}

	// 3. SSH 主机共存重配 vLLM（gpu_memory_utilization=0.4）保守核算非本站外部进程占用。
	sshNode := candidateNode{
		ID:             "ssh-coexist",
		SourceType:     "ssh",
		VRAMTotalGB:    96.0,
		VRAMUsedGB:     80.0, // 实际占用 80GB：vLLM 最多预留 96*0.4=38.4GB + 其余音频 2.5GB => 外部进程至少占 39.1GB
		ActiveDepCount: 1,
	}
	finalizeNodeCapacity(&sshNode, nodeCapAccum{
		totalActiveDeps: 2,
		knownTotal:      40.9,
		remainingKnown:  2.5,
		excludedKnown:   38.4,
		excludedPoolCap: 38.4,
		excludedFound:   true,
		excludedIsVLLM:  true,
		anyVLLM:         true,
	})
	if math.Abs(sshNode.OccupiedVRAMGB-41.6) > 0.1 {
		t.Fatalf("SSH 主机共存重配 vLLM 应保留剩余部署(2.5) + 外部进程(39.1) = 41.6 GB，实际 %.2f GB", sshNode.OccupiedVRAMGB)
	}
}

func TestCL64B0610LeadingDashASRFallbackChainAndBoundedConcurrency(t *testing.T) {
	// 1. renderCustomStartCommand 拦截前导连字符选项注入，但允许数值型负数。
	if _, err := renderCustomStartCommand("srv --model {model_id}", "--evil-flag", 8000, map[string]any{}, nil); err == nil {
		t.Errorf("前导 '-' 的 model_id 必须被拦截")
	}
	if _, err := renderCustomStartCommand("srv --arg {tag}", "org/m", 8000, map[string]any{"tag": "--inject"}, nil); err == nil {
		t.Errorf("未加引号非数值占位符的前导 '-' 必须被拦截")
	}
	if _, err := renderCustomStartCommand("srv --temp {temp}", "org/m", 8000, map[string]any{"temp": -1}, []map[string]any{{"key": "temp", "type": "number"}}); err != nil {
		t.Errorf("合法数值负数参数不应被误拦：%v", err)
	}

	// 2. 托管 ASR 回退目录逐级校验 $HOME/.local/.local/opt/nexus-envs 与 mkdir -m 700。
	ctx := t.Context()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	asrRec, err := svc.GetRecipe(ctx, "model-whisper-large-v3-turbo")
	if err != nil {
		t.Fatal(err)
	}
	script, err := RenderDeployScript(asrRec, map[string]any{"port": 8090}, "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(script, `for _ad in "$_ah/.local" "$_ah/.local/opt" "$fb"; do`) || !strings.Contains(script, `mkdir -m 700 "$_ad"`) {
		t.Fatalf("托管 ASR 回退目录未实施逐级符号链接/属主检查与 mkdir -m 700")
	}

	// 3. RecoverDeployingIntents 跨多节点有界并发，双慢节点应并行完成而非串行叠加。
	now := core.UTCNowISO()
	insertTestNode(t, store, "node-conc-1", "并发卡1", "A100-80GB", 80, 200, "live", now)
	insertTestNode(t, store, "node-conc-2", "并发卡2", "A100-80GB", 80, 200, "live", now)
	for i, nid := range []string{"node-conc-1", "node-conc-2"} {
		if err := svc.recordDeployIntent(ctx, deployIntentRecord{
			DepID: "dep-conc-" + nid, Kind: "deploy", Mode: "live", NodeID: nid, NodeName: nid,
			RecipeID: "model-deepseek-r1-qwen3-8b", RecipeName: "Qwen3-8B", ModelName: "Qwen/Qwen3-8B",
			Port: 8060 + i, Protocol: "openai-chat", EngineType: "vllm", AccessURL: "http://127.0.0.1:8060", CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	svc.executor = &cl64NodeRouterExec{
		handler: func(ctx context.Context, nodeID, cmd string) (string, string, int, error) {
			time.Sleep(150 * time.Millisecond)
			return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0\n__NEXUS_LOG_START__\nbye\n__NEXUS_LOG_END__\n", "", 0, nil
		},
	}
	t0 := time.Now()
	if n := svc.RecoverDeployingIntents(ctx); n != 2 {
		t.Fatalf("双节点并发恢复应处理 2 条，实际 %d", n)
	}
	if elapsed := time.Since(t0); elapsed > 280*time.Millisecond {
		t.Fatalf("跨节点意图恢复疑似退化为串行执行，耗时 %v（期望 < 280ms）", elapsed)
	}
}

func TestCL64B0610RecoverDeployingIntentsCancelNoDeadlock(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()

	// 准备 6 个独立节点（> maxNodeWorkers=4），保证第 5、6 个节点阻塞在信号量 select 等待位。
	const totalNodes = 6
	for i := 0; i < totalNodes; i++ {
		nid := fmt.Sprintf("node-deadlock-%d", i)
		insertTestNode(t, store, nid, "卡-"+nid, "A100-80GB", 80, 200, "live", now)
		if err := svc.recordDeployIntent(ctx, deployIntentRecord{
			DepID: "dep-dl-" + nid, Kind: "deploy", Mode: "live", NodeID: nid, NodeName: nid,
			RecipeID: "model-deepseek-r1-qwen3-8b", RecipeName: "Qwen3-8B", ModelName: "Qwen/Qwen3-8B",
			Port: 8100 + i, Protocol: "openai-chat", EngineType: "vllm", AccessURL: "http://127.0.0.1:8100", CreatedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}

	var started atomic.Int32
	allFourEntered := make(chan struct{})
	var closeOnce sync.Once
	svc.executor = &cl64NodeRouterExec{
		handler: func(execCtx context.Context, nodeID, cmd string) (string, string, int, error) {
			if started.Add(1) == 4 {
				closeOnce.Do(func() { close(allFourEntered) })
			}
			// 阻塞至外层上下文取消后立即返回，使在途 4 个工作协程全部退出并清空 sem 通道。
			<-execCtx.Done()
			return "", "cancelled", 1, execCtx.Err()
		},
	}

	done := make(chan int, 1)
	go func() {
		done <- svc.RecoverDeployingIntents(ctx)
	}()

	select {
	case <-allFourEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("等待前 4 个工作协程占满并发槽位超时")
	}
	// 短暂让出调度确保主循环已进入第 5 个节点的 select 等待，再取消上下文触发临界竞态。
	time.Sleep(30 * time.Millisecond)
	cancel()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("RecoverDeployingIntents 在 5+ 节点占满槽位且上下文取消后发生永久死锁")
	}
}
