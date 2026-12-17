package recipes

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P223PrequantizedHubImportAndDetection 验证社区导入识别词边界 AWQ/GPTQ/INT4/INT8/4bit 预量化仓，
// 且 isPrequantizedRepo 不因 defaultQuant="bf16" 而放行原生预量化仓库。
func TestS54P223PrequantizedHubImportAndDetection(t *testing.T) {
	t.Run("isPrequantizedRepo不依赖defaultQuant且严格按词边界识别", func(t *testing.T) {
		positives := []string{
			"Qwen/Qwen3-32B-AWQ",
			"TheBloke/Llama-3-8B-GPTQ",
			"Qwen/Qwen2.5-14B-Instruct-GPTQ-Int4",
			"org/Model-Int8",
			"unsloth/Llama-3-8B-bnb-4bit",
			"nvidia/Llama-3.3-70B-Instruct-NVFP4",
		}
		for _, repo := range positives {
			if !isPrequantizedRepo(repo, "bf16") {
				t.Errorf("isPrequantizedRepo(%q, \"bf16\") 期望 true，实际 false", repo)
			}
		}
		negatives := []string{
			"Qwen/Qwen3-32B-Instruct",
			"org/Hawq-8B",
			"org/Sprint40-7B",
		}
		for _, repo := range negatives {
			if isPrequantizedRepo(repo, "bf16") {
				t.Errorf("isPrequantizedRepo(%q, \"bf16\") 不应误判为预量化仓", repo)
			}
		}
	})

	t.Run("社区一键导入AWQ_GPTQ_INT4_INT8自动设正确精度并避免显存翻倍", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"pipeline_tag":"text-generation","tags":["license:apache-2.0"]}`))
		}))
		defer srv.Close()
		svc.hubBaseURL = srv.URL
		svc.hubMirrorURL = srv.URL
		svc.hubClient = srv.Client()

		cases := []struct {
			repo      string
			wantQuant string
			maxVRAM   float64
		}{
			{"Qwen/Qwen3-32B-AWQ", "awq", 30.0},
			{"Qwen/Qwen3-32B-GPTQ", "gptq", 30.0},
			{"unsloth/Qwen3-14B-bnb-4bit", "int4", 16.0},
			{"Qwen/Qwen3-14B-Int8", "int8", 22.0},
		}
		for _, tc := range cases {
			rec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: tc.repo}, "admin")
			if err != nil {
				t.Fatalf("导入 %s 失败: %v", tc.repo, err)
			}
			if rec.DefaultQuant != tc.wantQuant {
				t.Errorf("仓库 %s default_quant 期望 %q，实际 %q", tc.repo, tc.wantQuant, rec.DefaultQuant)
			}
			if got := toString(rec.WorkflowJSON["quantization"]); got != tc.wantQuant {
				t.Errorf("仓库 %s workflow_json.quantization 期望 %q，实际 %q", tc.repo, tc.wantQuant, got)
			}
			if rec.EstimatedVRAMGB > tc.maxVRAM {
				t.Errorf("仓库 %s 估算显存过高：实际 %.1f GB，不应超过 %.1f GB", tc.repo, rec.EstimatedVRAMGB, tc.maxVRAM)
			}
		}
	})
}
