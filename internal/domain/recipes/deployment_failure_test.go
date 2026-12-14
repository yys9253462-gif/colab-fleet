package recipes

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const kvFailureLine = "ValueError: To serve at least one request with the model's max seq len (1048576), (23.97 GiB KV cache is needed, which is larger than the available KV cache memory (20.91 GiB). Based on the available memory, the estimated maximum model length is 887808."

func exitedProbe(logs string) string {
	return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0\n__NEXUS_LOG_START__\n" + logs + "\n__NEXUS_LOG_END__"
}

const tokenizerCause = "Value error, Couldn't instantiate the backend tokenizer from one of:"

func TestTokenizerFailureSummary(t *testing.T) {
	const outer = "pydantic_core._pydantic_core.ValidationError: 1 validation error for VllmConfig"
	for _, line := range []string{tokenizerCause, "You need to have sentencepiece or tiktoken installed to convert a slow tokenizer to a fast one.", "[分词器检查失败]", "[分词器预检失败]"} {
		p := ParseLiveProbeOutput(exitedProbe(outer + "\n" + line + " private_detail\nRuntimeError: Engine core initialization failed"))
		got := deploymentFailureReason(p)
		if !strings.HasPrefix(got, "分词器初始化失败") || strings.Contains(got, "private_detail") || strings.Contains(got, "未安装") {
			t.Errorf("仅应归档分词器失败事实，得到 %q", got)
		}
	}
	for _, line := range []string{outer, "Collecting tiktoken", "[分词器检查通过] 已可用"} {
		if strings.Contains(deploymentFailureReason(ParseLiveProbeOutput(exitedProbe(line))), "分词器") {
			t.Errorf("不能仅凭这一行判定分词器失败：%s", line)
		}
	}
	for _, reason := range []string{"无法下载兼容分词器", "兼容分词器文件校验失败", "兼容分词器加载失败"} {
		p := ParseLiveProbeOutput(exitedProbe("[分词器预检失败] " + reason + " private_detail"))
		if got := deploymentFailureReason(p); got != "分词器初始化失败。"+reason+"。" {
			t.Errorf("失败记录应保存分词器预检阶段，得到 %q", got)
		}
	}
}

func TestTokenizerProbeRetainsCauseOutsideTail(t *testing.T) {
	bash := "bash"
	if runtime.GOOS == "windows" {
		bash = filepath.Join(os.Getenv("ProgramFiles"), "Git", "bin", "bash.exe")
	}
	if _, err := exec.LookPath(bash); err != nil {
		t.Skip("本机没有可用的 Bash 解释器")
	}
	probe, err := runtimes.RenderHealthProbe(runtimes.HealthProbeParams{Port: 8000, HealthPath: "/v1/models"})
	if err != nil {
		t.Fatal(err)
	}
	// 只运行渲染后的日志提取片段，使用测试目录中的合成日志，不访问网络或设备。
	_, section, ok := strings.Cut(probe, "echo \"__NEXUS_LOG_START__\"")
	section, _, end := strings.Cut(section, "echo \"__NEXUS_LOG_END__\"")
	if !ok || !end {
		t.Fatal("缺少探针日志边界")
	}
	dir := t.TempDir()
	for _, cause := range []string{tokenizerCause, "[分词器预检失败] 模拟故障"} {
		raw := "ValidationError: 1 validation error for VllmConfig\n" + cause + "\n" +
			strings.Repeat("RuntimeError: worker exited\n", 12) + strings.Repeat("cleanup\n", 45)
		if err := os.WriteFile(filepath.Join(dir, "probe.log"), []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		cmd := exec.Command(bash, "--noprofile", "--norc", "-s")
		cmd.Dir = dir
		cmd.Stdin = strings.NewReader("LOG_FILE=probe.log\nPROC_ALIVE=0\nHTTP_CODE=000\n" + section)
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		logs := ParseLiveProbeOutput(exitedProbe(string(out))).Logs
		if len(logs) > 20 || !strings.Contains(strings.Join(logs, "\n"), cause) {
			t.Errorf("探针窗口丢失了 %q", cause)
		}
	}
}

func TestFailureProbeKeepsRootCauseBeforeTail(t *testing.T) {
	logs := kvFailureLine + "\n" + strings.Repeat("RuntimeError: worker stopped\n", 9) +
		"--- 日志末尾 ---\n" + strings.Repeat("cleanup\n", 17) + "RuntimeError: Engine core initialization failed"
	probe := ParseLiveProbeOutput(exitedProbe(logs))
	if len(probe.Logs) > 20 || !strings.Contains(strings.Join(probe.Logs, "\n"), "887808") {
		t.Fatal("探针的二十行窗口丢掉了末尾清理日志前的上下文报错")
	}
}

func TestFailureSnapshotOnlyReportsConfirmedEvidence(t *testing.T) {
	for _, tc := range []struct{ raw, want string }{
		{"CUDA out of memory", "显存不足"},
		{"No space left on device", "磁盘空间不足"},
		{"[自检警告] ReadTimeoutError，不阻塞启动\n+ oomkilled==1.0", "未捕获"},
		{"exit code 137", "强制终止"},
		{"RuntimeError: Engine core initialization failed", "未捕获"},
		{"ValueError: No available memory for the cache blocks", "KV 缓存不足"},
		{"RuntimeError: The model's max seq len (131072) is larger than the maximum number of tokens that can be stored in KV cache (95000).", "预计上限 95000"},
	} {
		got := deploymentFailureReason(ParseLiveProbeOutput(exitedProbe(tc.raw + " private_detail")))
		if !strings.Contains(got, tc.want) || strings.Contains(got, "private_detail") {
			t.Errorf("归档诊断应仅保留 %s 对应的信息", tc.want)
		}
	}
}

func TestWatcherPersistsFailureEvidenceAcrossRefresh(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	ctx := t.Context()
	insertTestNode(t, store, "reason-node", "诊断演练", "G4", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	executor.probeStdout = exitedProbe("unexpected_private_detail\n" + kvFailureLine +
		" other_private_detail\nRuntimeError: Engine core initialization failed")
	if svc.ProbeStartingDeploymentsOnce(ctx) != 1 {
		t.Fatal("没有执行启动巡检")
	}
	list, err := svc.ListDeployments(ctx, 20, false, "")
	if err != nil || len(list) != 1 || list[0].Status != "failed" {
		t.Fatal("未转为失败记录")
	}
	got := strings.Join(list[0].Logs, "\n")
	for _, want := range []string{dep.Logs[0], "[部署诊断] KV 缓存不足", "请求 1048576", "需 23.97 GiB", "可用 20.91 GiB", "预计上限 887808"} {
		if !strings.Contains(got, want) {
			t.Errorf("刷新历史缺少 %s", want)
		}
	}
	if strings.Contains(got, "private_detail") {
		t.Fatal("不应落库远端原始输出")
	}
	calls := len(executor.calls)
	executor.probeStdout = exitedProbe("CUDA out of memory")
	again, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil || again.Stage != "failed" || len(executor.calls) != calls ||
		!strings.Contains(strings.Join(again.RecentLogs, " "), "887808") {
		t.Fatal("失败记录被同端口后续任务覆盖，或没有使用已存证据")
	}
}

func TestFailureReasonNeverUsesWrongPortLogs(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	insertTestNode(t, store, "identity-node", "身份演练", "G4", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	executor.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:different_model\n__NEXUS_LOG_START__\nCUDA out of memory\n__NEXUS_LOG_END__"
	res, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
	if err != nil || res.Stage != "failed" {
		t.Fatal("应判为模型不匹配")
	}
	var logs string
	if err = store.Reader().QueryRowContext(t.Context(), "SELECT logs_json FROM recipe_deployments WHERE id=?", dep.ID).Scan(&logs); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "模型不匹配") || strings.Contains(logs, "CUDA") || strings.Contains(strings.Join(res.RecentLogs, " "), "CUDA") {
		t.Fatal("应记录端口模型不匹配，不能把另一个模型的显存错误归给本次部署")
	}
}
