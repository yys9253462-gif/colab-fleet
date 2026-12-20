package recipes

import (
	"context"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestS65P006ManagedASRVenvSymlinkCheckLinux 回归验证 P0-06（S64-A22-01）：
// 真实 Linux 环境下 python3 -m venv 创建的标准 bin/python -> python3 相对软链必须通过安全校验；
// 指向受保护系统文件（如 /etc/passwd）或越界非解释器的恶意软链必须被 _nexus_asr_py_safe 严格拦截。
func TestS65P006ManagedASRVenvSymlinkCheckLinux(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("P0-06 真实 POSIX 符号链接校验在 WSL Linux 实跑")
	}
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	asrRec, err := svc.GetRecipe(ctx, "model-whisper-large-v3-turbo")
	if err != nil {
		t.Fatal(err)
	}
	script, err := RenderDeployScript(asrRec, map[string]any{"port": 8091}, "")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(script, `[ -L "$NEXUS_ASR_ENV/bin/python" ]`) {
		t.Fatal("托管 ASR 启动脚本不得再直接用 [ -L bin/python ] 误拒标准 venv 相对软链")
	}
	if !strings.Contains(script, "_nexus_asr_py_safe()") {
		t.Fatal("托管 ASR 启动脚本缺少 _nexus_asr_py_safe 安全校验函数")
	}
	// 提取 _nexus_asr_py_safe 函数并在真实 Linux 目录中验证合法 venv 软链与越界软链。
	startIdx := strings.Index(script, "_nexus_asr_py_safe()")
	endIdx := strings.Index(script[startIdx:], "\n_nexus_asr_pick_base()")
	if startIdx < 0 || endIdx <= 0 {
		t.Fatalf("未能截取 _nexus_asr_py_safe 函数体: start=%d end=%d", startIdx, endIdx)
	}
	fnDef := script[startIdx : startIdx+endIdx]

	tmpDir := t.TempDir()
	realPy, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("缺少 python3")
	}
	// 1. 合法标准 venv 相对软链（真实模拟 python3 -m venv 创建的 pyvenv.cfg + bin/python -> python3 -> 系统 python3）
	goodEnv := filepath.Join(tmpDir, "good_venv")
	if err := os.MkdirAll(filepath.Join(goodEnv, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(goodEnv, "pyvenv.cfg"), []byte("include-system-site-packages = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realPy, filepath.Join(goodEnv, "bin", "python3")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("python3", filepath.Join(goodEnv, "bin", "python")); err != nil {
		t.Fatal(err)
	}

	// 2. 越界恶意软链（指向全局可写文件，即使存在 pyvenv.cfg 也必须被 _nexus_asr_py_safe 严格拦截）
	badEnv := filepath.Join(tmpDir, "bad_venv")
	if err := os.MkdirAll(filepath.Join(badEnv, "bin"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badEnv, "pyvenv.cfg"), []byte("include-system-site-packages = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	worldWritable := filepath.Join(tmpDir, "evil_py")
	if err := os.WriteFile(worldWritable, []byte("#!/bin/sh\necho pwn\n"), 0o777); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(worldWritable, 0o777)
	if err := os.Symlink(worldWritable, filepath.Join(badEnv, "bin", "python")); err != nil {
		t.Fatal(err)
	}

	harness := fmt.Sprintf(`set -u
%s
_nexus_asr_py_safe %q && echo "GOOD=OK" || echo "GOOD=FAIL"
_nexus_asr_py_safe %q && echo "BAD=OK" || echo "BAD=BLOCKED"
`, fnDef, goodEnv, badEnv)
	out, err := exec.Command("bash", "--noprofile", "--norc", "-c", harness).CombinedOutput()
	if err != nil {
		t.Fatalf("执行 _nexus_asr_py_safe 校验脚本报错: %v\n%s", err, string(out))
	}
	got := string(out)
	if !strings.Contains(got, "GOOD=OK") {
		t.Fatalf("标准 venv 相对软链被误拒，输出:\n%s", got)
	}
	if !strings.Contains(got, "BAD=BLOCKED") {
		t.Fatalf("全局可写越界恶意软链未被拦截，输出:\n%s", got)
	}
}

// TestS65SEOPS08FailureDiagnosisTailAndP1063RawLogScan 回归验证 SE-OPS-08 与 P1-063：
//  1. P1-063：远端错误日志头部出现真实根因、尾部有 40 行无关刷屏时，classifyDeploymentFailure 优先扫截断前完整 rawLogs 命中根因；
//  2. SE-OPS-08：未命中预置正则时，deploymentFailureEvidenceLines 必须保留脱敏后的远端最后 20 行真实错误日志（并脱敏敏感令牌与回环地址），
//     经 persistProbeTransition 落库后 currentDeploymentStatus 返回自最后一条 [部署诊断] 起的完整多行片段。
func TestS65SEOPS08FailureDiagnosisTailAndP1063RawLogScan(t *testing.T) {
	// 1. P1-063：真实根因在第 2 行，其后跟 40 行无关日志
	rawLines := []string{
		"[星穹启动] 初始化中...",
		"ValueError: No available memory for the cache blocks. Try increasing gpu_memory_utilization.",
	}
	for i := 0; i < 40; i++ {
		rawLines = append(rawLines, fmt.Sprintf("INFO worker cleanup line %02d", i))
	}
	probe := LiveProbeParsed{
		hasProcessState: true,
		ProcessAlive:    false,
		Logs:            rawLines[len(rawLines)-20:],
		rawLogs:         rawLines,
	}
	reason, matched := classifyDeploymentFailure(probe)
	if !matched || !strings.Contains(reason, "KV 缓存不足") {
		t.Fatalf("P1-063：应优先扫描完整 rawLogs 识别 KV 缓存不足，实际 matched=%v reason=%q", matched, reason)
	}

	// 2. SE-OPS-08：Click/Typer 参数错误新增识别 + 未命中规则时透传脱敏末 20 行真实输出
	clickProbe := LiveProbeParsed{
		hasProcessState: true,
		ProcessAlive:    false,
		rawLogs:         []string{"Usage: sgl-omni serve [OPTIONS]", "Error: No such option: --model-name"},
		Logs:            []string{"Usage: sgl-omni serve [OPTIONS]", "Error: No such option: --model-name"},
	}
	if r, ok := classifyDeploymentFailure(clickProbe); !ok || !strings.Contains(r, "不兼容") {
		t.Fatalf("应识别 Click No such option 参数不兼容错误，实际 ok=%v reason=%q", ok, r)
	}

	// 构造 25 行未命中预置正则的异常日志（含假 HF 令牌占位符与回环端口，验证脱敏与截尾 20 行）
	unknownRaw := make([]string, 0, 25)
	for i := 1; i <= 23; i++ {
		unknownRaw = append(unknownRaw, fmt.Sprintf("step %02d: custom init detail", i))
	}
	unknownRaw = append(unknownRaw,
		"RuntimeError: upstream custom boom token=hf_FAKE0000TEST0000SECRET0000000000",
		"Connection refused at http://127.0.0.1:45345/v1/health",
	)
	unknownProbe := LiveProbeParsed{
		hasProcessState: true,
		ProcessAlive:    false,
		Logs:            unknownRaw[len(unknownRaw)-20:],
		rawLogs:         unknownRaw,
	}
	sum, evLines := deploymentFailureEvidenceLines(unknownProbe)
	if !strings.Contains(sum, "未捕获可确认的具体错误") {
		t.Fatalf("未命中预置规则时摘要应保留未捕获说明，实际 %q", sum)
	}
	if len(evLines) < 22 || !strings.HasPrefix(evLines[0], failurePrefix) || evLines[1] != failureLogTailHeading {
		t.Fatalf("SE-OPS-08：未命中规则时必须追加诊断行 + 远端末尾日志标题 + 最多 20 行真实尾行，实际 len=%d lines=%v", len(evLines), evLines)
	}
	joinedEv := strings.Join(evLines, "\n")
	if !strings.Contains(joinedEv, "RuntimeError: upstream custom boom") {
		t.Fatalf("尾行缺失真实 Python 异常信息:\n%s", joinedEv)
	}
	if strings.Contains(joinedEv, "hf_FAKE0000TEST0000SECRET0000000000") || strings.Contains(joinedEv, "127.0.0.1:45345") {
		t.Fatalf("SE-OPS-08 透传尾行未脱敏凭据或回环地址:\n%s", joinedEv)
	}

	// 验证落库与刷新后 currentDeploymentStatus 返回完整 [部署诊断] 多行切片
	ctx := context.Background()
	svc, store, _, _, _, dep := tuningFixture(t)
	var dbStatus string
	if err := store.SQL.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id=?`, dep.ID).Scan(&dbStatus); err != nil {
		t.Fatal(err)
	}
	dep.Status = dbStatus
	if _, err := svc.persistProbeTransition(ctx, dep, "failed", core.UTCNowISO(), evLines, svc.nodeEpoch(dep.NodeID), gpuProbeTicket{}, 0); err != nil {
		t.Fatalf("persistProbeTransition 落库失败: %v", err)
	}
	latest, err := svc.getDeploymentOut(ctx, dep.ID, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	st := currentDeploymentStatus(latest, 8188, svc.nowUTC(), false)
	if st.Stage != "failed" || len(st.RecentLogs) < 22 || st.RecentLogs[0] != evLines[0] || st.RecentLogs[1] != failureLogTailHeading {
		t.Fatalf("currentDeploymentStatus 应返回从最后一条 [部署诊断] 起的完整证据切片，实际 stage=%s len=%d head=%v", st.Stage, len(st.RecentLogs), st.RecentLogs[:min(3, len(st.RecentLogs))])
	}
	_ = store
}

// TestS65RecipesCoreFixes 集中验证 P1-053/054/056/059/061/062 与 P2-049/051/052/059 等核心配方层修复。
func TestS65RecipesCoreFixes(t *testing.T) {
	ctx := context.Background()

	t.Run("P1-054_停掉节点最后一个活跃模型后立即清除陈旧高显存遥测", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET source_type='colab', vram_used_gb=86.4, vram_used_observed=TRUE WHERE id=?`, dep.NodeID); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.StopDeployment(ctx, dep.ID, "test"); err != nil {
			t.Fatalf("StopDeployment 失败: %v", err)
		}
		var used float64
		var obs bool
		if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(vram_used_gb,0), COALESCE(vram_used_observed,FALSE) FROM pool_nodes WHERE id=?`, dep.NodeID).Scan(&used, &obs); err != nil {
			t.Fatal(err)
		}
		if used != 0 || obs {
			t.Fatalf("P1-054：清空最后一个模型后 Colab 卡陈旧显存应立即归零且取消实测锁定，实际 used=%.2f obs=%v", used, obs)
		}
	})

	t.Run("P1-053_P1-061_CleanupFailed待决意图绝不反向转正为活跃部署", func(t *testing.T) {
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		insertTestNode(t, store, "node-intent", "意图卡", "G4", 96, 236, string(core.ModeSimulation), core.UTCNowISO())
		rec, err := svc.GetRecipe(ctx, "model-kokoro-82m")
		if err != nil {
			t.Fatal(err)
		}
		intent := deployIntentRecord{
			DepID:         "dep-s65-cf-01",
			Kind:          "deploy",
			RecipeID:      rec.ID,
			RecipeName:    rec.Name,
			NodeID:        "node-intent",
			ModelName:     rec.ModelRepo,
			Port:          8090,
			Mode:          string(core.ModeSimulation),
			CleanupFailed: true,
			CreatedAt:     core.UTCNowISO(),
		}
		if err := svc.recordDeployIntent(ctx, intent); err != nil {
			t.Fatal(err)
		}
		_ = svc.RecoverDeployingIntents(ctx)
		var cnt int
		if err := store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipe_deployments WHERE id=?`, intent.DepID).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != 0 {
			t.Fatalf("CleanupFailed=true 的待决意图绝不能被反向转正为活跃部署，实际 cnt=%d", cnt)
		}
	})

	t.Run("P1-056_P2-059_节点重置解析发杀前哨与nvidia-smi未知态", func(t *testing.T) {
		p1 := parseNodeResetOutput("__NEXUS_RESET_KILLING__\n__NEXUS_RESET_KILLED__:2\n__NEXUS_RESET_REMAINING__:unknown\n__NEXUS_RESET_DONE__\n")
		if !p1.KillingStarted || p1.KilledProcesses != 2 || !p1.RemainingGPUUnknown {
			t.Fatalf("重置解析未识别发杀前哨或未知显存进程态: %+v", p1)
		}
		p2 := parseNodeResetOutput("__NEXUS_RESET_KILLING__\n__NEXUS_RESET_KILLED__:1\n__NEXUS_RESET_REMAINING__:0\n__NEXUS_RESET_DONE__\n")
		if p2.RemainingGPUUnknown || p2.RemainingGPUProcess != 0 || p2.KilledProcesses != 1 {
			t.Fatalf("重置解析正常 0 残留误判: %+v", p2)
		}
	})

	t.Run("P1-059_syncExplicitServicePort双向同步port与service_port", func(t *testing.T) {
		merged := map[string]any{"port": 8000, "service_port": 8000}
		syncExplicitServicePort(map[string]any{"service_port": 8088}, merged)
		if merged["port"] != 8088 || merged["service_port"] != 8088 {
			t.Fatalf("仅传 service_port 时未同步 port: %+v", merged)
		}
		merged2 := map[string]any{"port": 8099, "service_port": 8000}
		syncExplicitServicePort(map[string]any{"port": 8099}, merged2)
		if merged2["port"] != 8099 || merged2["service_port"] != 8099 {
			t.Fatalf("仅传 port 时未同步 service_port: %+v", merged2)
		}
	})

	t.Run("P1-062_音频社区仓库按家族精确推断pipeline_kind与依赖", func(t *testing.T) {
		kind, pkgs := runtimes.InferAudioHubSpec("FunAudioLLM/Fun-CosyVoice3-0.5B-2512")
		if kind != "cosyvoice3" || len(pkgs) == 0 {
			t.Fatalf("CosyVoice3 推断错误: kind=%q pkgs=%v", kind, pkgs)
		}
		kind2, pkgs2 := runtimes.InferAudioHubSpec("fishaudio/drama-3-int4")
		if kind2 != "drama3_sglang_omni" || len(pkgs2) != 1 || pkgs2[0] != "huggingface_hub" {
			t.Fatalf("Drama-3 推断错误: kind=%q pkgs=%v", kind2, pkgs2)
		}
	})

	t.Run("P2-049_显存估算拒绝NaN与Inf且无参估算自定义配方含model_name不误判换模", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		if _, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{ModelParamsB: math.NaN()}); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("NaN ModelParamsB 应返回 ErrBadRequest，实际 %v", err)
		}
		if _, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{EstimatedDiskGB: math.Inf(1)}); !errors.Is(err, ErrBadRequest) {
			t.Fatalf("+Inf EstimatedDiskGB 应返回 ErrBadRequest，实际 %v", err)
		}
		custom := RecipeOut{
			ID:              "rec-custom-s65",
			Builtin:         false,
			EstimatedVRAMGB: 14.0,
			ParamsB:         7.0,
			DefaultQuant:    "bf16",
			WorkflowJSON:    map[string]any{"engine": "vllm", "model_name": "org/my-7b-model", "port": 8000},
		}
		est := EstimateDynamicVRAMGB(custom, nil)
		if est > 30.0 {
			t.Fatalf("无参估算仅含 model_name 的 7B 自定义配方不应误判换模飙高，实际 %.2f GB", est)
		}
	})
}
