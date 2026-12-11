package recipes

import (
	"context"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestInferenceSpeedAcceptsIndependentNumericSamples(t *testing.T) {
	full := ParseLiveProbeOutput("__NEXUS_SPEED__:vllm_metrics,148.81,20348.0\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__")
	if full.InferenceSpeed == nil || *full.InferenceSpeed.GenerationTokensPerSecond != 148.81 || *full.InferenceSpeed.PromptTokensPerSecond != 20348 {
		t.Fatalf("两阶段数据未完整保留：%+v", full.InferenceSpeed)
	}
	for _, rate := range []string{"", "NaN", "-1", "+Inf", "0"} {
		speed := parseInferenceSpeed("llamacpp_metrics," + rate + ",894.6")
		if speed == nil || speed.GenerationTokensPerSecond != nil || *speed.PromptTokensPerSecond != 894.6 {
			t.Fatalf("缺失生成数据不应覆盖有效的提示词速度：%+v", speed)
		}
	}
	for _, raw := range []string{"vllm_metrics,,", "other,1,2", "vllm_metrics,1,2,3"} {
		if parseInferenceSpeed(raw) != nil {
			t.Errorf("无效样本应忽略：%q", raw)
		}
	}
	if got := ParseLiveProbeOutput("__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n__NEXUS_SPEED__:vllm_metrics,1,2"); got.InferenceSpeed != nil {
		t.Error("日志内容被采信为推理速度")
	}
}

func TestDeploymentSpeedRequiresReadyMatchingEngine(t *testing.T) {
	svc, _, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()
	insertTestNode(t, svc.store, "speed-test", "速度测试", "G4", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-gpt-oss-120b-gguf"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, model, metric string
		want                bool
	}{
		{"有原生指标", dep.ModelName, "llamacpp_metrics,31.5,1200", true},
		{"非本引擎", dep.ModelName, "vllm_metrics,31.5,1200", false},
		{"旧引擎未开放指标", dep.ModelName, "", false},
		{"端口报告其他模型", "different-model", "llamacpp_metrics,31.5,1200", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			executor.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + tc.model + "\n__NEXUS_SPEED__:" + tc.metric + "\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__"
			live, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			if (live.InferenceSpeed != nil) != tc.want {
				t.Errorf("速度 %+v，就绪 %v", live.InferenceSpeed, live.Ready)
			}
		})
	}
}

func TestLlamaSpeedFallbackReadsOnlySelectedDeployment(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	insertTestNode(t, store, "legacy-node", "旧引擎", "G4", 96, 236, "live", core.UTCNowISO())
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-gpt-oss-120b-gguf"}, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	const first = "2026-12-11T04:10:11.000000000Z"
	const second = "2026-12-11T04:10:12.000000000Z"
	for _, r := range []struct {
		id, deploy, sampled string
		tps                 float64
	}{
		{"a", dep.ID, first, 12.5}, {"b", dep.ID, second, 17.25}, {"c", "other", second, 99},
	} {
		_, err := store.SQL.Exec(`INSERT INTO gateway_requests(id,protocol,model,routing_strategy,created_at,
			timings_deployment_id,timings_generation_tps,timings_observed_at) VALUES (?,?,?,?,?,?,?,?)`,
			r.id, "openai-chat", dep.ModelName, "default", r.sampled, r.deploy, r.tps, r.sampled)
		if err != nil {
			t.Fatal(err)
		}
	}
	header := "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName + "\n"
	executor.probeStdout = header
	live, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	got := live.InferenceSpeed
	if got == nil || got.Source != "llamacpp_response" || got.SampledAt != second || got.GenerationTokensPerSecond == nil ||
		*got.GenerationTokensPerSecond != 17.25 || got.PromptTokensPerSecond != nil {
		t.Fatalf("期望保留该部署最近一次有效回执的原始时间与单阶段速度：%+v", got)
	}
	executor.probeStdout = header + "__NEXUS_SPEED__:llamacpp_metrics,30.11,1550.7"
	live, err = svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil || live.InferenceSpeed == nil || live.InferenceSpeed.Source != "llamacpp_metrics" {
		t.Fatalf("应优先使用当前引擎指标：%+v %v", live.InferenceSpeed, err)
	}
}
