package recipes

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestR33SampleAndClock(t *testing.T) {
	for _, stale := range []bool{true, false} {
		svc, store, _, _, _, dep := tuningFixture(t)
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		svc.SetNowFuncForTest(func() time.Time { return at })
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			at = at.Add(16 * time.Second)
			if stale {
				if _, err := store.SQL.Exec("UPDATE pool_nodes SET gpu_revision=gpu_revision+1,gpu_sample_revision=gpu_revision+1,vram_used_gb=38,gpu_temperature_c=60"); err != nil {
					t.Fatal(err)
				}
			}
			return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_GPU__:40960,2048,20,40", "", 0, nil
		})
		got, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.CheckedAt != at.Format(time.RFC3339) {
			t.Error("探针时间非完成时间", got.CheckedAt)
		}
		var used, temp float64
		if err := store.SQL.QueryRow("SELECT vram_used_gb,COALESCE(gpu_temperature_c,0) FROM pool_nodes").Scan(&used, &temp); err != nil {
			t.Fatal(err)
		}
		if stale && (used != 38 || temp != 60 || got.VRAMUsedGB != nil || got.GPUTemperatureC != nil) {
			t.Error("覆盖新样本", used, temp)
		}
		if !stale && (used != 2 || temp != 40) {
			t.Error("温度未随采样入库", used, temp)
		}
	}
}
func TestR33ProbeLogs(t *testing.T) {
	got := ParseLiveProbeOutput("__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n__NEXUS_GPU__:40960,40960,99,80\nLoading pipeline components: 3/7\n__NEXUS_LOG_END__\n__NEXUS_GPU__:N/A,N/A,N/A,40")
	if got.VRAMUsedGB != nil || got.GPUUtilPercent != nil || !strings.Contains(strings.Join(got.Logs, " "), "pipeline") {
		t.Error("混用日志内伪样本", got)
	}
	if reason := deploymentFailureReason(LiveProbeParsed{Logs: []string{"CUDA out of memory", "killed"}}); !strings.Contains(reason, "显存") {
		t.Error(reason)
	}
}
func TestR33PreviousReadyAndPipeline(t *testing.T) {
	if p := latestStartupProgress([]string{"Loading pipeline components: 3/7", "Uvicorn running on http://localhost"}); p == nil || p.Total != 7 {
		t.Error("多模态异步进度丢失", p)
	}
	if p := latestStartupProgress([]string{"Loading checkpoint shards: 3/7", "main: server is listening on http://localhost"}); p != nil {
		t.Error("已监听还报告旧进度")
	}
	svc, store, ex, _, _, dep := tuningFixture(t)
	if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='starting',ready_at='2026-01-01T00:00:00Z'"); err != nil {
		t.Fatal(err)
	}
	ex.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\nLoading checkpoint shards: 3/7\n__NEXUS_LOG_END__"
	if g, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID); err != nil || g.StartupProgress != nil {
		t.Error("重放进度", err)
	}
}
func TestR33CustomArgs(t *testing.T) {
	for _, v := range []string{"{a,b}", "~user", "#ignored", "notnumeric", "NaN"} {
		var fields []map[string]any
		if v == "notnumeric" || v == "NaN" {
			fields = []map[string]any{{"key": "k", "type": "number"}}
		}
		if _, err := renderCustomStartCommand("echo {k}", "x", 1, map[string]any{"k": v}, fields); err == nil {
			t.Error("接受错误参数", v)
		}
	}
}
func TestR33DefaultT4(t *testing.T) {
	p := map[string]any{}
	_, err := adaptGPUArchitecture("T4", RecipeOut{DefaultQuant: "fp8", WorkflowJSON: map[string]any{"engine": "vllm", "model_id": "org/demo"}}, p, false)
	if !errors.Is(err, ErrBadRequest) || p["quantization"] == "bitsandbytes" {
		t.Error("S68 废弃 bitsandbytes 自动降级后，T4 动态 FP8 必须直接硬件拦截：", p, err)
	}
}
func TestR33ResetAndSelect(t *testing.T) {
	s, db, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	for _, id := range []string{"a", "b"} {
		insertTestNode(t, db, id, id, "G4", 96, 250, "simulation", core.UTCNowISO())
	}
	if _, err := db.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=44,gpu_util_percent=80,vram_used_observed=TRUE,gpu_util_observed=TRUE,created_at='2026-12-28T00:00:00Z' WHERE id='a'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.ResetNode(t.Context(), "a", NodeResetRequest{}, "test"); err != nil {
		t.Fatal(err)
	}
	var stale int
	if err := db.SQL.QueryRow("SELECT COUNT(*) FROM pool_nodes WHERE id='a' AND (vram_used_gb>0 OR gpu_util_percent>0 OR vram_used_observed OR gpu_util_observed)").Scan(&stale); err != nil || stale > 0 {
		t.Error("重置后残留", stale, err)
	}
	if _, err := db.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=0"); err != nil {
		t.Fatal(err)
	}
	_, unlock, err := s.lockNodeOperation(t.Context(), "simulation", "a")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	if dep, err := s.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "test"); err != nil || dep.NodeID != "b" {
		t.Error("未顺延", err)
	}
}
func TestR33InputBounds(t *testing.T) {
	i, f := -9, 500.0
	for _, v := range []RuntimeTuningConfig{{TopP: &f}, {TopK: &i}, {PresencePenalty: &f}, {GuidanceScale: &f}, {MaxTokens: &i}} {
		if validateRuntimeTuning(&v, "openai-chat") == nil {
			t.Error("越界热调", v)
		}
	}
	s, _, _, _, _, dep := tuningFixture(t)
	if _, err := s.ImportCustomRecipe(t.Context(), RecipeImportRequest{Name: "导入", WorkflowJSON: map[string]any{"port": 70000}}, "test"); !errors.Is(err, ErrBadRequest) {
		t.Error("导入未拒绝端口", err)
	}
	if _, err := s.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{Params: map[string]any{"port": 70000}}, "", "test"); !errors.Is(err, ErrBadRequest) {
		t.Error("重配未拒绝端口", err)
	}
}
func TestR33DisabledDeploymentKey(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	svc.SetVault(core.NewVaultWithSecret(t.TempDir(), "R33-FAKE-TEST-ONLY"))
	insertTestNode(t, store, "sim", "n", "G4", 96, 250, "simulation", core.UTCNowISO())
	dep, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec("UPDATE gateway_keys SET enabled=0"); err != nil {
		t.Fatal(err)
	}
	live, err := svc.getDeploymentOut(t.Context(), dep.ID, "", nil)
	if err != nil || live.GatewayAccess == nil || live.GatewayAccess.APIKey != nil {
		t.Error("部署回显已停用密钥", err)
	}
}

func TestR33MissingGuardNode(t *testing.T) {
	status, ok := mapServiceError(errors.Join(errors.New("节点已移除"), sql.ErrNoRows)).(interface{ GetStatus() int })
	if !ok || status.GetStatus() != 404 {
		t.Error("未将节点消失映射为 404")
	}
}
