package recipes

import (
	"context"
	"errors"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestR29LateProbeCannotOverwriteResetOrStoppedNodeVRAM 验证 M-06：
// 20 秒无锁远端探针在途期间发生节点重置或停服，迟到探针采回的陈旧高显存绝不得写回纯净空卡。
func TestR29LateProbeCannotOverwriteResetOrStoppedNodeVRAM(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
	nodeID := "node-m06-reset"
	insertTestNode(t, store, nodeID, "A100 探针竞态卡", "A100-40GB", 40, 200, "live", core.UTCNowISO())

	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-kokoro-82m",
		NodeID:   &nodeID,
	}, "", "admin")
	if err != nil {
		t.Fatalf("部署失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'running' WHERE id = ?`, dep.ID); err != nil {
		t.Fatal(err)
	}

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
		if strings.Contains(cmd, "__NEXUS_RESET_DONE__") {
			return "__NEXUS_RESET_KILLED__:1\n__NEXUS_RESET_GPU__:0, 40960\n__NEXUS_RESET_REMAINING__:0\n__NEXUS_RESET_DONE__\n", "", 0, nil
		}
		if strings.Contains(cmd, "__NEXUS_GPU__") {
			close(probeStarted)
			<-releaseProbe
			// 迟到探针返回重置前采到的 38 GiB 满载显存（38912 MiB）
			return "__NEXUS_HTTP__:200\n__NEXUS_SERVED_MODELS__:" + dep.ModelName + "\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nok\n__NEXUS_LOG_END__\n__NEXUS_GPU__:40960, 38912, 95, 72\n", "", 0, nil
		}
		return "ok", "", 0, nil
	})

	probeDone := make(chan DeploymentLiveStatusResponse, 1)
	go func() {
		res, pErr := svc.GetDeploymentLiveStatus(ctx, dep.ID)
		if pErr != nil {
			t.Errorf("探针调用出错: %v", pErr)
		}
		probeDone <- res
	}()

	select {
	case <-probeStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("等待探针启动超时")
	}

	// 探针在途期间执行一键重置，将旧部署停服并把显存清回 0 GB
	resetRes, err := svc.ResetNode(ctx, nodeID, NodeResetRequest{}, "admin")
	if err != nil || !resetRes.OK {
		t.Fatalf("节点重置失败: err=%v res=%+v", err, resetRes)
	}

	// 放行迟到的旧探针
	close(releaseProbe)
	lateRes := <-probeDone
	if lateRes.Stage != "stopped" || lateRes.Ready {
		t.Fatalf("迟到探针应返回已停服态而非旧就绪态，实际 stage=%s ready=%t", lateRes.Stage, lateRes.Ready)
	}

	var vramUsed float64
	if err := store.Reader().QueryRowContext(ctx, `SELECT COALESCE(vram_used_gb, 0) FROM pool_nodes WHERE id = ?`, nodeID).Scan(&vramUsed); err != nil {
		t.Fatal(err)
	}
	if vramUsed > 0.5 {
		t.Fatalf("迟到探针污染了已重置空卡显存！期望 ~0 GB，实际 %.2f GB", vramUsed)
	}

	// 验证重置后的纯净卡可立即正常部署 30 GB 模型，不会假满载变砖
	bigRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "30G 模型", Category: "audio", EstimatedVRAMGB: 30, EstimatedDiskGB: 20,
		WorkflowJSON: map[string]any{"engine": "custom", "model_id": "org/big", "start_command": "echo {port}"},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.selectTargetNode(ctx, bigRec, nil, &nodeID, "live", false, false, 30, 8050); err != nil {
		t.Fatalf("纯净卡不应因迟到探针被假满载阻塞，实际失败: %v", err)
	}
}

// TestR29SSHHostPreservesExternalVRAMOnReplaceAndReconfigure 验证 M-08(1)：
// 自有 SSH 主机上存在非本站外部程序显存占用时，替换部署与唯一部署原地重配绝不可归零外部占用。
func TestR29SSHHostPreservesExternalVRAMOnReplaceAndReconfigure(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	sshNode := "node-ssh-24g"
	insertTestNode(t, store, sshNode, "自有 24G 主机", "L4", 24, 200, "simulation", core.UTCNowISO())
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET source_type = 'ssh' WHERE id = ?`, sshNode); err != nil {
		t.Fatal(err)
	}

	// 在自有主机部署 1 个 2.5 GB 的 Kokoro，并模拟外部非本站进程占用 14 GB（实测总占用 16.5 GB）
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-kokoro-82m",
		NodeID:   &sshNode,
	}, "", "admin")
	if err != nil {
		t.Fatalf("部署 Kokoro 失败: %v", err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 16.5 WHERE id = ?`, sshNode); err != nil {
		t.Fatal(err)
	}

	// 1. 预检接口应清晰保留 14.0 GB 外部占用（替换与唯一重配均不得归零）
	matReplace, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:            "model-kokoro-82m",
		IncludeNodeCapacity: true,
	})
	if err != nil {
		t.Fatalf("预检接口失败: %v", err)
	}
	var capFound bool
	for _, nc := range matReplace.NodeCapacities {
		if nc.NodeID == sshNode {
			capFound = true
			if math.Abs(nc.OccupiedVRAMGB-16.5) > 0.05 || math.Abs(nc.ReplaceOccupiedVRAMGB-14.0) > 0.05 {
				t.Fatalf("自有主机共存/替换占用核算错误：occupied=%.2f(期望 16.5) replace=%.2f(期望 14.0)", nc.OccupiedVRAMGB, nc.ReplaceOccupiedVRAMGB)
			}
		}
	}
	if !capFound {
		t.Fatal("预检结果缺少自有主机容量项")
	}

	// 2. 唯一部署原地重配：仍保留 14.0 GB 外部占用
	guardNode, err := svc.loadNodeForReconfigureGuard(ctx, sshNode, "simulation", dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if math.Abs(guardNode.OccupiedVRAMGB-14.0) > 0.05 {
		t.Fatalf("自有主机唯一部署原地重配应保留 14.0 GB 外部占用，实际 %.2f GB", guardNode.OccupiedVRAMGB)
	}

	// 3. 即使勾选替换已有部署，20 GB 模型仍超出 24*0.92 - 14 = 8.08 GB 可用安全显存，必须拦截 ErrVRAMBlocked
	bigRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "20G 模型", Category: "audio", EstimatedVRAMGB: 20, EstimatedDiskGB: 20,
		WorkflowJSON: map[string]any{"engine": "custom", "model_id": "org/big20", "start_command": "echo {port}"},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        bigRec.ID,
		NodeID:          &sshNode,
		ReplaceExisting: true,
	}, "", "admin"); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("自有主机有 14 GB 外部占用时替换部署 20 GB 模型必须拦截 ErrVRAMBlocked，实际 %v", err)
	}

	// 4. 放得下剩余安全显存（<= 8.08 GB）的 6 GB 模型替换部署必须放行
	smallRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "6G 模型", Category: "audio", EstimatedVRAMGB: 6, EstimatedDiskGB: 10,
		WorkflowJSON: map[string]any{"engine": "custom", "model_id": "org/small6", "start_command": "echo {port}"},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:        smallRec.ID,
		NodeID:          &sshNode,
		ReplaceExisting: true,
	}, "", "admin"); err != nil {
		t.Fatalf("自有主机扣除 14 GB 外部占用后 6 GB 模型应放行，实际失败: %v", err)
	}
}

// TestR29VRAMMatrixT4NativeFP8BlockAndDynamicFallback 验证 M-08(2)：
// 显存预检矩阵完整联动 T4 原生 FP8 硬件拦截与动态 FP8 自动降级 bitsandbytes 试算。
func TestR29VRAMMatrixT4NativeFP8BlockAndDynamicFallback(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. 8B 原生 FP8 仓库：显存虽小于 14.72 GB，但矩阵 T4 档必须硬拦截，且推荐 L4 而非 T4
	recNativeFP8, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "8B 原生 FP8", Category: "llm", ParamsB: 8, DefaultQuant: "fp8",
		EstimatedVRAMGB: 9.5, EstimatedDiskGB: 14, ModelRepo: "org/Mini-8B-FP8",
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/Mini-8B-FP8", "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	mNative, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: recNativeFP8.ID, ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if mNative.Tiers[0].GPUType != "T4" || mNative.Tiers[0].Status != "blocked" || !strings.Contains(mNative.Tiers[0].Reason, "原生 FP8") {
		t.Fatalf("原生 FP8 模型在预检矩阵中 T4 档必须 blocked，实际 %+v", mNative.Tiers[0])
	}
	if mNative.RecommendedGPU == nil || *mNative.RecommendedGPU != "L4" {
		t.Fatalf("原生 FP8 模型预检矩阵应推荐 L4 而非 T4，实际 %v", mNative.RecommendedGPU)
	}

	// 2. 12B 动态 FP8 模型：按 fp8 超 14.72 GB，但 T4 降级 bitsandbytes 后约 11.9 GB，矩阵 T4 档应评估为 safe/tight 并说明降级
	recDyn12B, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "12B 动态 FP8", Category: "llm", ParamsB: 12, DefaultQuant: "fp8",
		EstimatedVRAMGB: 17.5, EstimatedDiskGB: 24, ModelRepo: "org/Border-12B",
		WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/Border-12B", "quantization": "fp8", "max_model_len": 8192, "port": 8000},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	mDyn, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: recDyn12B.ID, ExtraOverheadGB: 2})
	if err != nil {
		t.Fatal(err)
	}
	if mDyn.Tiers[0].Status == "blocked" || !strings.Contains(mDyn.Tiers[0].Reason, "bitsandbytes") {
		t.Fatalf("12B 动态 FP8 在 T4 档位应自动降级 bitsandbytes 试算并放行，实际 %+v", mDyn.Tiers[0])
	}
	if mDyn.RecommendedGPU == nil || *mDyn.RecommendedGPU != "T4" {
		t.Fatalf("12B 动态 FP8 降级后 T4 应为推荐显卡，实际 %v", mDyn.RecommendedGPU)
	}
}

// TestR29LowBitQuantCalibrationAndReconfigurePreviewGuard 验证 P2-04：
// 低比特量化因子（Q2_K/IQ2_XXS/IQ1_S/MXFP4）不再误按 BF16 估算；重配预检校验空白、活跃态与节点在线态。
func TestR29LowBitQuantCalibrationAndReconfigurePreviewGuard(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	recCustomGGUF, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name: "自定义 30B GGUF", Category: "llm", ParamsB: 30, DefaultQuant: "gguf_q4",
		EstimatedVRAMGB: 20, EstimatedDiskGB: 25, ModelRepo: "example/custom-30b-gguf",
		WorkflowJSON: map[string]any{"engine": "llama-server", "model_id": "example/custom-30b-gguf", "quant_tag": "Q4_K_M", "ctx_size": 8192},
	}, "admin")
	if err != nil {
		t.Fatal(err)
	}
	q4 := EstimateDynamicVRAMGB(recCustomGGUF, map[string]any{"quant_tag": "Q4_K_M"})
	q2 := EstimateDynamicVRAMGB(recCustomGGUF, map[string]any{"quant_tag": "Q2_K"})
	iq2 := EstimateDynamicVRAMGB(recCustomGGUF, map[string]any{"quant_tag": "IQ2_XXS"})
	iq1 := EstimateDynamicVRAMGB(recCustomGGUF, map[string]any{"quant_tag": "UD-IQ1_S"})
	mxfp4 := EstimateDynamicVRAMGB(recCustomGGUF, map[string]any{"quant_tag": "MXFP4"})
	if !(iq1 < q2 && q2 < q4 && iq2 == q2 && mxfp4 <= q4+0.1) {
		t.Fatalf("低比特量化显存单调性异常：iq1=%.2f iq2=%.2f q2=%.2f mxfp4=%.2f q4=%.2f", iq1, iq2, q2, mxfp4, q4)
	}
	if q2 > 20 || iq1 > 16 {
		t.Fatalf("30B 低比特量化被误抬高为全精度：q2=%.2f iq1=%.2f", q2, iq1)
	}

	// 重配预检空白归一化、省略 recipe_id 自动回填、拦截已停服部署与离线节点
	nodeID := "node-p204"
	insertTestNode(t, store, nodeID, "重配预检卡", "A100-40GB", 40, 200, "simulation", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-kokoro-82m", NodeID: &nodeID}, "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	// 首尾空白 + 省略 recipe_id 均正常返回
	if _, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		RecipeID:                "  model-kokoro-82m  ",
		IncludeNodeCapacity:     true,
		ReconfigureDeploymentID: " " + dep.ID + " ",
	}); err != nil {
		t.Fatalf("含首尾空白的重配预检应正常放行，实际 %v", err)
	}
	if _, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		IncludeNodeCapacity:     true,
		ReconfigureDeploymentID: dep.ID,
	}); err != nil {
		t.Fatalf("省略 recipe_id 仅传 reconfigure_deployment_id 应自动补齐并放行，实际 %v", err)
	}
	// 节点离线必须拦截 ErrConflict
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status = 'stopped' WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		IncludeNodeCapacity:     true,
		ReconfigureDeploymentID: dep.ID,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("原节点已离线时重配预检必须拦截 ErrConflict，实际 %v", err)
	}
	// 部署已停服必须拦截 ErrConflict
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status = 'running' WHERE id = ?`, nodeID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'stopped' WHERE id = ?`, dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
		IncludeNodeCapacity:     true,
		ReconfigureDeploymentID: dep.ID,
	}); !errors.Is(err, ErrConflict) {
		t.Fatalf("原部署已停服时重配预检必须拦截 ErrConflict，实际 %v", err)
	}
}

// TestR29OrphanProcessCleanupOnDBWriteFailure 验证 VER-P2-02：
// 远端拉起成功但后续写库事务失败时，DeployRecipe 与 ReconfigureDeployment 均自动调用 cleanDeploymentPort 清理远端孤儿进程。
func TestR29OrphanProcessCleanupOnDBWriteFailure(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	nodeID := "node-orphan-clean"
	insertTestNode(t, store, nodeID, "孤儿清理卡", "A100-40GB", 40, 200, "live", core.UTCNowISO())

	if _, err := store.SQL.ExecContext(ctx, `CREATE TRIGGER reject_dep_insert BEFORE INSERT ON recipe_deployments BEGIN SELECT RAISE(ABORT, 'simulated db write failure'); END`); err != nil {
		t.Fatal(err)
	}
	_, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-kokoro-82m",
		NodeID:   &nodeID,
		Params:   map[string]any{"port": 8097},
	}, "", "admin")
	if err == nil {
		t.Fatal("写库触发器失败应返回错误")
	}
	execStub.mu.Lock()
	calls := append([]string(nil), execStub.calls...)
	execStub.mu.Unlock()
	if len(calls) < 2 {
		t.Fatalf("期望先下发部署脚本再自动清理孤儿端口，实际调用仅 %d 次", len(calls))
	}
	last := calls[len(calls)-1]
	if !strings.Contains(last, "NEXUS_CLEAN_PORT=8097") || !strings.Contains(last, "__NEXUS_PORT_GUARD_DONE__") {
		t.Fatalf("写库失败后未自动清理端口 8097 孤儿进程，最后一次远端命令：\n%s", last)
	}
}

// TestR29CustomAdapterSinglePassAndInjectionGuard 验证 VER-P2-03 与 M-10 适配侧：
// 单遍替换防二次展开、启用 set -f、拦截未加引号空格/通配符参数注入、托管 ASR 走隔离虚拟环境与具名脚本。
func TestR29CustomAdapterSinglePassAndInjectionGuard(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	rec := RecipeOut{
		ID:       "custom-inj",
		Name:     "自定义防注入配方",
		Category: "custom",
		WorkflowJSON: map[string]any{
			"use_custom_start_command": true,
			"start_command":            `python3 serve.py --port {port} -c {ctx_size} --a "{a}" --b "{b}"`,
			"model_id":                 "org/demo",
		},
		ExtractedParams: []map[string]any{
			{"key": "ctx_size", "type": "number", "default": 8192},
		},
	}

	// 1. 拦截未加引号数值占位符空格参数注入
	if _, err := RenderDeployScript(rec, map[string]any{
		"port":     8010,
		"ctx_size": "16384 --host 0.0.0.0 --trust-remote-code",
		"a":        "ok",
		"b":        "ok",
	}, ""); err == nil {
		t.Fatal("未加引号占位符含空格参数注入必须被拦截")
	}

	// 2. 拦截未加引号通配符展开注入
	if _, err := RenderDeployScript(rec, map[string]any{
		"port":     8010,
		"ctx_size": "8192*",
		"a":        "ok",
		"b":        "ok",
	}, ""); err == nil {
		t.Fatal("未加引号占位符含通配符 * 必须被拦截")
	}

	// 3. 单遍替换：参数 a 含字面 {b} 时绝不触发二次替换成 b 的值，且脚本开启 set -f 与私有 0700 目录
	script, err := RenderDeployScript(rec, map[string]any{
		"port":     8010,
		"ctx_size": 16384,
		"a":        "literal-{b}",
		"b":        "SECOND_PASS_LEAK",
	}, "")
	if err != nil {
		t.Fatalf("合法自定义参数渲染失败: %v", err)
	}
	if !strings.Contains(script, `--a "literal-{b}" --b "SECOND_PASS_LEAK"`) {
		t.Fatalf("单遍占位符替换失败（可能发生二次替换），脚本:\n%s", script)
	}
	if !strings.Contains(script, "set -f\n") || !strings.Contains(script, "umask 077\n") ||
		!strings.Contains(script, `NEXUS_RUN_DIR="$_nh/.cache/colab-nexus/run"`) ||
		!strings.Contains(script, `NEXUS_RUN_DIR="/tmp/colab-nexus-run-$(id -u)"`) ||
		strings.Contains(script, `chmod 700 "$_nexus_pdir"`) {
		t.Fatal("自定义启动脚本缺少 set -f / umask 077 / 拆分后的私有运行目录加固或仍残留不安全 chmod")
	}

	// 4. 托管 ASR（Whisper / SenseVoice）必须使用隔离虚拟环境与具名服务端脚本，严禁全局 pip 与匿名 python3 -
	for _, id := range []string{"model-whisper-large-v3-turbo", "model-funasr-sensevoice-small"} {
		asrRec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		asrScript, err := RenderDeployScript(asrRec, map[string]any{"port": 8091}, "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(asrScript, "python3 -m venv --system-site-packages") ||
			!strings.Contains(asrScript, `ASR_SERVER_SCRIPT="${NEXUS_RUN_DIR}/nexus_asr_server_${PORT}.py"`) ||
			!strings.Contains(asrScript, `exec "$NEXUS_ASR_PY" "$ASR_SERVER_SCRIPT"`) {
			t.Fatalf("托管 ASR %s 缺少隔离虚拟环境或具名服务端落盘启动", id)
		}
		if strings.Contains(asrScript, "python3 -m pip install -q fastapi") || strings.Contains(asrScript, "python3 - <<") {
			t.Fatalf("托管 ASR %s 不应再使用全局 pip 或匿名 python3 - 运行", id)
		}
	}
}

// TestR29All54BuiltinDefaultsFitDefaultGPU92Percent 验证 P2-01：全部 54 款内置模型的默认动态显存不超过各自推荐显卡的 92% 红线。
func TestR29All54BuiltinDefaultsFitDefaultGPU92Percent(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	all, err := svc.ListRecipes(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	gpuVRAM := map[string]float64{
		"T4": 16, "T4-16GB": 16,
		"L4": 24, "L4-24GB": 24,
		"A100-40GB": 40, "A100-80GB": 80,
		"H100-80GB": 80, "G4-Blackwell-96GB": 96,
	}
	checked := 0
	for _, rec := range all {
		if !rec.Builtin {
			continue
		}
		checked++
		capGB, ok := gpuVRAM[rec.DefaultGPU]
		if !ok {
			t.Fatalf("内置模型 %s 的推荐显卡 %q 未登记显存上限", rec.ID, rec.DefaultGPU)
		}
		need := EstimateDynamicVRAMGB(rec, mergeRecipeParams(rec, nil))
		limit := capGB * VRAMHardLimitRatio
		if need > limit {
			t.Errorf("内置模型 %s 默认动态显存 %.2f GiB 超出推荐显卡 %s 的 92%% 红线 %.2f GiB", rec.ID, need, rec.DefaultGPU, limit)
		}
	}
	if checked != catalog.ExpectedBuiltinCount {
		t.Fatalf("期望校验 %d 款内置模型，实际 %d", catalog.ExpectedBuiltinCount, checked)
	}
}

// TestR29AudioTuningASRCloneReconfigureAndMusic3 验证 P2-03：
// 语音转写不误入 TTS 仅 WAV 校验；克隆内置音频受控；重配换模型复核旧音色；MiniMax-Music3 自由曲风描述不因重名误拦。
func TestR29AudioTuningASRCloneReconfigureAndMusic3(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	nodeID := "node-p203"
	insertTestNode(t, store, nodeID, "音频热调卡", "A100-40GB", 40, 200, "simulation", core.UTCNowISO())

	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx, `
INSERT INTO voice_profiles (id, name, name_key, kind, train_model, ref_audio, created_at, updated_at)
VALUES ('vp-music-clash', '赛博电音', '赛博电音', 'LORA', 'voxcpm2', NULL, ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}

	strPtr := func(s string) *string { return &s }

	// 1. 语音转写（Whisper / SenseVoice）支持热调 json/text/srt/vtt，不再报“仅输出 WAV”
	asrDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-whisper-large-v3-turbo", NodeID: &nodeID, Params: map[string]any{"port": 8091}, ForceOverride: true,
	}, "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	for _, fmtVal := range []string{"json", "text", "srt", "vtt"} {
		if _, err := svc.UpdateDeploymentTuning(ctx, asrDep.ID, RuntimeTuningConfig{ResponseFormat: strPtr(fmtVal)}, "", "admin"); err != nil {
			t.Fatalf("语音转写应允许热调 response_format=%s，实际 err=%v", fmtVal, err)
		}
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, asrDep.ID, RuntimeTuningConfig{ResponseFormat: strPtr("wav")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("语音转写应拦截不支持的 response_format=wav，实际 err=%v", err)
	}

	// 2. 克隆内置 VoxCPM2 仍受自定义音频参数与音色校验护栏保护
	clonedVox, err := svc.CloneRecipe(ctx, "model-voxcpm2", "admin")
	if err != nil {
		t.Fatal(err)
	}
	clonedDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: clonedVox.Recipe.ID, NodeID: &nodeID, Params: map[string]any{"port": 8092}, ForceOverride: true,
	}, "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, clonedDep.ID, RuntimeTuningConfig{ResponseFormat: strPtr("mp3")}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("克隆版 VoxCPM2 必须继续拦截非 WAV 格式 mp3，实际 err=%v", err)
	}
	// 大写 LORA 归一化后仍正确放行 VoxCPM2
	if _, err := svc.UpdateDeploymentTuning(ctx, clonedDep.ID, RuntimeTuningConfig{Voice: strPtr("赛博电音")}, "", "admin"); err != nil {
		t.Fatalf("克隆版 VoxCPM2 应放行大写 kind=LORA 的 voxcpm2 训练音色，实际 err=%v", err)
	}
	// 原地重配将模型切换为 Kokoro-82M 且不传新 RuntimeTuning 时，必须重检沿用的旧音色“赛博电音”并拦截！
	if _, err := svc.ReconfigureDeployment(ctx, clonedDep.ID, DeploymentReconfigureRequest{
		Params:        map[string]any{"model_id": "hexgrad/Kokoro-82M"},
		ForceOverride: true,
	}, "", "admin"); !errors.Is(err, ErrBadRequest) {
		t.Fatalf("原地重配换模型不传 RuntimeTuning 时必须重检沿用旧音色并拦截不兼容音色，实际 err=%v", err)
	}

	// 3. MiniMax-Music3 自由曲风描述即便与训练音色同名（“赛博电音”）也应放行
	musicDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-minimax-music3", NodeID: &nodeID, Params: map[string]any{"port": 8093}, ForceOverride: true,
	}, "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.UpdateDeploymentTuning(ctx, musicDep.ID, RuntimeTuningConfig{Voice: strPtr("赛博电音")}, "", "admin"); err != nil {
		t.Fatalf("MiniMax-Music3 曲风描述与训练音色重名时不应误拦，实际 err=%v", err)
	}
}

// TestR29UnifiedPortResolutionFromAccessURL 验证 P2-06：历史部署 params_json 缺端口但 access_url 记录自定义端口时全链路一致。
func TestR29UnifiedPortResolutionFromAccessURL(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	nodeID := "node-p206"
	insertTestNode(t, store, nodeID, "端口一致卡", "A100-40GB", 40, 200, "live", core.UTCNowISO())

	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-kokoro-82m", NodeID: &nodeID, Params: map[string]any{"port": 8019},
	}, "", "admin")
	if err != nil {
		t.Fatal(err)
	}
	// 模拟历史记录 params_json 不含 port，仅 access_url 记录 8019；设置匹配探针响应以保持部署在线态
	execStub.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:hexgrad/Kokoro-82M\n"
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET params_json = '{}', access_url = 'http://127.0.0.1:8019' WHERE id = ?`, dep.ID); err != nil {
		t.Fatal(err)
	}
	live, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil || live.Port != 8019 {
		t.Fatalf("探针应从 access_url 回退解析端口 8019，实际 port=%d err=%v", live.Port, err)
	}
	if _, err := svc.StopDeployment(ctx, dep.ID, "admin"); err != nil {
		t.Fatalf("停服失败: %v", err)
	}
	execStub.mu.Lock()
	last := execStub.calls[len(execStub.calls)-1]
	execStub.mu.Unlock()
	if !strings.Contains(last, "NEXUS_CLEAN_PORT=8019") {
		t.Fatalf("停服应清理 access_url 中的端口 8019，实际命令:\n%s", last)
	}
}

func findBashForRecipesR29(t *testing.T) string {
	t.Helper()
	for _, cand := range []string{`C:\Program Files\Git\bin\bash.exe`, `C:\Program Files\Git\usr\bin\bash.exe`, "bash"} {
		if p, err := exec.LookPath(cand); err == nil {
			return p
		}
	}
	t.Skip("本机未找到 bash 可执行文件，跳过自定义脚本行为回归测试")
	return ""
}

func toPOSIXPathRecipes(p string) string {
	if runtime.GOOS != "windows" {
		return p
	}
	s := strings.ReplaceAll(p, `\`, `/`)
	if len(s) >= 2 && s[1] == ':' {
		return "/" + strings.ToLower(s[:1]) + s[2:]
	}
	return s
}

// TestR29CustomAdapterPrivateRunDirFallbackNeverChmodsTmp 实跑验证 S-03 BLOCKER-2（CustomAdapter 侧）：
// HOME=""、HOME="/tmp"、HOME="/tmp/"、HOME="/" 时绝不对 /tmp 或 / 执行 chmod 且成功回退；$HOME/.cache 为符号链接时立即拦截。
func TestR29CustomAdapterPrivateRunDirFallbackNeverChmodsTmp(t *testing.T) {
	bashBin := findBashForRecipesR29(t)
	rec := RecipeOut{
		ID:       "custom-s03-run-dir",
		Name:     "自定义私有目录测试配方",
		Category: "custom",
		WorkflowJSON: map[string]any{
			"use_custom_start_command": true,
			"start_command":            `python3 serve.py --port {port}`,
			"model_id":                 "org/demo",
		},
	}
	script, err := RenderDeployScript(rec, map[string]any{"port": 8018}, "")
	if err != nil {
		t.Fatalf("渲染自定义脚本失败: %v", err)
	}
	start := strings.Index(script, `_nh="${HOME:-}"`)
	end := strings.Index(script, "export NEXUS_RUN_DIR")
	if start < 0 || end < 0 || start >= end {
		t.Fatalf("自定义脚本缺少私有运行目录初始化块:\n%s", script)
	}
	prelude := "set -e\n" + script[start:end+len("export NEXUS_RUN_DIR")] + "\nprintf 'RESOLVED=%s\\n' \"$NEXUS_RUN_DIR\"\n"

	runCase := func(homeVal, presetRunDir, fakeSymlink string) (string, string, error) {
		td := t.TempDir()
		chmodLog := filepath.Join(td, "chmod.log")
		harness := `
TEST_CHMOD_LOG="` + toPOSIXPathRecipes(chmodLog) + `"
: > "$TEST_CHMOD_LOG"
FAKE_SYMLINK="` + fakeSymlink + `"
chmod() {
  printf '%s\n' "$*" >> "$TEST_CHMOD_LOG"
  for _arg in "$@"; do
    case "$_arg" in
      /|/tmp|/tmp/)
        echo "MOCK_CHMOD_FORBIDDEN:$_arg" >&2
        return 1
        ;;
    esac
  done
  command chmod "$@"
}
[() {
  if builtin [ -n "$FAKE_SYMLINK" ]; then
    if builtin [ "$#" -eq 4 ] && builtin [ "$1" = "!" ] && builtin [ "$2" = "-L" ] && builtin [ "$3" = "$FAKE_SYMLINK" ] && builtin [ "$4" = "]" ]; then
      return 1
    fi
    if builtin [ "$#" -eq 3 ] && builtin [ "$1" = "-L" ] && builtin [ "$2" = "$FAKE_SYMLINK" ] && builtin [ "$3" = "]" ]; then
      return 0
    fi
  fi
  builtin [ "$@"
}
export HOME="` + homeVal + `"
`
		if presetRunDir != "" {
			harness += `export NEXUS_RUN_DIR="` + presetRunDir + `"` + "\n"
		} else {
			harness += "unset NEXUS_RUN_DIR\n"
		}
		harness += strings.ReplaceAll(prelude, "/tmp/colab-nexus-run-", "./colab-nexus-run-")
		cmd := exec.Command(bashBin, "--noprofile", "--norc", "-s")
		cmd.Dir = td
		cmd.Env = []string{}
		cmd.Stdin = strings.NewReader(harness)
		out, rErr := cmd.CombinedOutput()
		rawLog, _ := os.ReadFile(chmodLog)
		return string(out), string(rawLog), rErr
	}

	validHome := toPOSIXPathRecipes(t.TempDir())
	out, clogs, rErr := runCase(validHome, "", "")
	if rErr != nil || !strings.Contains(out, "RESOLVED="+validHome+"/.cache/colab-nexus/run") {
		t.Fatalf("有效 HOME 初始化失败: err=%v out=%s chmod=%s", rErr, out, clogs)
	}
	for _, badHome := range []string{"", "/tmp", "/tmp/", "/"} {
		outF, clogsF, errF := runCase(badHome, "", "")
		if errF != nil || !strings.Contains(outF, "RESOLVED=./colab-nexus-run-") {
			t.Fatalf("HOME=%q 回退失败: err=%v out=%s chmod=%s", badHome, errF, outF, clogsF)
		}
		for _, tok := range strings.Fields(clogsF) {
			if tok == "/tmp" || tok == "/tmp/" || tok == "/" {
				t.Fatalf("HOME=%q 严禁对 %q 执行 chmod，记录: %s", badHome, tok, clogsF)
			}
		}
	}
	if _, clogsP, errP := runCase(validHome, "/tmp", ""); errP == nil || strings.TrimSpace(clogsP) != "" {
		t.Fatalf("NEXUS_RUN_DIR=/tmp 应被拦截且零次 chmod: err=%v chmod=%s", errP, clogsP)
	}
	symHome := toPOSIXPathRecipes(t.TempDir())
	if outS, clogsS, errS := runCase(symHome, "", symHome+"/.cache"); errS == nil || !strings.Contains(outS, "符号链接") || strings.TrimSpace(clogsS) != "" {
		t.Fatalf("$HOME/.cache 符号链接必须被拦截且零次 chmod: err=%v out=%s chmod=%s", errS, outS, clogsS)
	}
}
