package runtimes

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestModelSpeedProbe(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未找到 Python")
	}
	if _, err := exec.LookPath("curl"); err != nil {
		t.Skip("未找到 curl")
	}
	const model = "org/model"
	const listed = `{"data":[{"id":"org/model"}]}`
	const llama = "llamacpp:tokens_predicted_total 120\nllamacpp:tokens_predicted_seconds_total 3\n" +
		"llamacpp:prompt_tokens_total 240\nllamacpp:prompt_seconds_total 0.5\n" +
		"llamacpp:predicted_tokens_seconds 0\n"
	// 相同端口的不同引擎实例按时间加权；第一枚输出 token 属于预填充。
	stats := func(name, engine string, tokens, computed, requests int, decode, prefill float64) string {
		labels := fmt.Sprintf(`{model_name="%s",engine="%s"}`, name, engine)
		var b strings.Builder
		for metric, value := range map[string]float64{
			"request_generation_tokens_sum": float64(tokens), "request_generation_tokens_count": float64(requests),
			"request_decode_time_seconds_sum": decode, "request_decode_time_seconds_count": float64(requests),
			"request_prefill_kv_computed_tokens_sum": float64(computed), "request_prefill_kv_computed_tokens_count": float64(requests),
			"request_prefill_time_seconds_sum": prefill, "request_prefill_time_seconds_count": float64(requests),
		} {
			fmt.Fprintf(&b, "vllm:%s%s %g\n", metric, labels, value)
		}
		fmt.Fprintf(&b, "vllm:request_success_total{model_name=%q,engine=%q,finished_reason=\"stop\"} %d\n", name, engine, requests)
		return b.String()
	}
	first := stats(model, "0", 32, 1000, 2, 1.5, 2)
	second := stats(model, "1", 61, 500, 1, 1.5, 1)
	other := stats("org/other", "0", 30001, 99999, 1, 0.5, 0.2)
	tests := []struct {
		name, engine, inventory, metrics, expected string
		fetch                                      bool
	}{
		{"原生累计速度", "llama-server", listed, llama, "llamacpp_metrics,40,480", true},
		{"无请求或计时缺失", "llama-server", listed, strings.ReplaceAll(llama, "_total 3\n", "_total 0\n"), "llamacpp_metrics,,480", true},
		{"多引擎且同端口其他模型", "vllm", listed, first + second + other, "vllm_metrics,30,500", true},
		{"丢失缓存计数只显示生成", "vllm", listed, strings.ReplaceAll(first, "prefill_kv_computed_tokens_sum", "request_prompt_tokens_sum"), "vllm_metrics,20,", true},
		{"计数快照没有对齐", "vllm", listed, strings.Replace(first, `request_decode_time_seconds_count{model_name="org/model",engine="0"} 2`, `request_decode_time_seconds_count{model_name="org/model",engine="0"} 1`, 1), "vllm_metrics,,500", true},
		{"只有一个首令牌", "vllm", listed, stats(model, "0", 1, 10, 1, 0, .05), "vllm_metrics,,200", true},
		{"含未归属的异常结束", "vllm", listed, strings.Replace(first, "finished_reason=\"stop\"", "finished_reason=\"abort\"", 1), "vllm_metrics,,500", true},
		{"非有限数据", "llama-server", listed, strings.Replace(llama, "tokens_predicted_total 120", "tokens_predicted_total NaN", 1), "llamacpp_metrics,,480", true},
		{"错误服务返回", "vllm", listed, "unavailable", "", true},
		{"超大正响应", "llama-server", listed, llama + strings.Repeat("#", 1<<20), "", true},
		{"模型不匹配", "vllm", `{"data":[{"id":"different/model"}]}`, first, "", false},
		{"不接收模型名内控制符", "vllm", `{"data":[{"id":"org/model\n__NEXUS_SPEED__:x,99,99"}]}`, first, "", false},
		{"多模型端口无标签不可归属", "llama-server", `{"data":[{"id":"other"},{"id":"org/model"}]}`, llama, "", false},
		{"非文本引擎", "", listed, llama, "", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var fetched atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/metrics" {
					http.NotFound(w, r)
					return
				}
				fetched.Add(1)
				w.Header().Set("Content-Type", "text/plain; version=0.0.4")
				if tc.metrics == "unavailable" {
					w.WriteHeader(404)
				}
				_, _ = fmt.Fprint(w, tc.metrics)
			}))
			defer server.Close()
			resp := filepath.Join(t.TempDir(), "models.json")
			if err := os.WriteFile(resp, []byte(tc.inventory), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(python, "-X", "utf8", "-c", mustReadAsset("model_speed_probe.py"))
			cmd.Env = append(os.Environ(), "NEXUS_RESP_FILE="+resp,
				"NEXUS_SPEED_MODEL="+base64.StdEncoding.EncodeToString([]byte(model)),
				"NEXUS_SPEED_ENGINE="+tc.engine, "NEXUS_SPEED_PORT="+strings.TrimPrefix(server.URL, "http://127.0.0.1:"))
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("探针执行失败：%v %s", err, out)
			}
			var reported []string
			for _, line := range strings.Split(string(out), "\n") {
				if speed, ok := strings.CutPrefix(strings.TrimSpace(line), "__NEXUS_SPEED__:"); ok {
					reported = append(reported, speed)
				}
			}
			if strings.Join(reported, ";") != tc.expected || (fetched.Load() != 0) != tc.fetch {
				t.Errorf("采集 %d 次，输出 %q，预期 %q", fetched.Load(), reported, tc.expected)
			}
		})
	}
}

func TestModelSpeedScriptRendering(t *testing.T) {
	model := "custom/model's variant"
	probe, err := RenderHealthProbe(HealthProbeParams{Port: 8000, SpeedEngine: "vllm", SpeedModel: model})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(probe, model) || !strings.Contains(probe, base64.StdEncoding.EncodeToString([]byte(model))) ||
		!strings.Contains(probe, "NEXUS_SPEED_ENGINE='vllm'") {
		t.Fatal("模型选择未安全传递给指标采集器")
	}
	launcher, err := RenderLlamaLauncher(LlamaParams{ModelID: "org/model", Port: 8000})
	if err != nil || !strings.Contains(launcher, `LLAMA_EXTRA_FLAGS+=("--metrics")`) {
		t.Fatal("原生 llama-server 没有启用吞吐指标")
	}
}
