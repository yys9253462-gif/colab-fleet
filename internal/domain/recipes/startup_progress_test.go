package recipes

import (
	"encoding/json"
	"strings"
	"testing"
)

func startupProbeLog(lines string) string {
	return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n" + lines + "\n__NEXUS_LOG_END__\n"
}

func TestStartupProgressUsesLatestEvidence(t *testing.T) {
	cached := "Warning: Please set HF_TOKEN to enable faster downloads.\n[权重下载进度] files 33/33\n"
	shard := "Loading safetensors checkpoint shards: 18%|██ | 6/33 [01:06<04:09, 10.20s/it]"
	for _, tc := range []struct{ name, logs, stage string }{
		{"A2 分片", cached + shard, "loading"},
		{"A2 编译", cached + shard + "\r(EngineCore) Compiling graphs: 82%|███ | 41/50", "compiling"},
		{"参数不是下载", "INFO model config download_dir=None, compilation_config=..., weights_path=...", "starting"},
		{"依赖不是权重", "Downloading torch-whl-1.0.whl (998.1 MB)\r 61% 12.1 MB/s", "starting"},
		{"分词器不是权重", "[分词器预检] 检查兼容词表\nDownloading tokenizer.json: 66%", "starting"},
		{"编译告警不是进度", "Loading checkpoint shards: 50%| | 10/20\nWARNING torch.compile config, enable faster downloads", "loading"},
		{"退出前不等于就绪", "Compiling: 100%| | 12/12\nApplication startup complete.", "starting"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, ready, _ := classifyLiveStage(ParseLiveProbeOutput(startupProbeLog(tc.logs)), "model", false)
			if s != tc.stage || ready {
				t.Errorf("期望 %s 且未就绪，实际 %s ready=%t", tc.stage, s, ready)
			}
		})
	}
}

func TestLiveStartupProgressFields(t *testing.T) {
	svc, store, _, _, _, dep := tuningFixture(t)
	var log string
	svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) { return startupProbeLog(log), "", 0, nil })
	for _, tc := range []struct {
		name, logs, phase, unit string
		done, total             int64
		percent                 float64
		speed                   string
	}{
		{"总进度优先", "[权重下载进度] files 7/33\nmodel-00008-of-00033.safetensors: 99%|xxx| 3.2G/3.3G", "downloading", "files", 7, 33, 21.2, ""},
		{"进度前日志日期和阶段号", "[阶段 3/4] Compiling graphs: 82%|xxx| 41/50", "compiling", "steps", 41, 50, 82, ""},
		{"排除编译说明", "Compiling model: 62%| | 31/50\nINFO compiling for dynamic shapes took 1.21 s", "compiling", "steps", 31, 50, 62, ""},
		{"下载刚开始", "[权重下载进度] files 0/33", "downloading", "files", 0, 33, 0, ""},
		{"缓存标记", "[权重下载进度] files 7/33", "downloading", "files", 7, 33, 21.2, ""},
		{"下载字节", "[权重下载进度] bytes 2684354560/8589934592 21.6 MiB/s", "downloading", "bytes", 2684354560, 8589934592, 31.3, "21.6 MiB/s"},
		{"尚未完成", "[权重下载进度] bytes 99999/100000", "downloading", "bytes", 99999, 100000, 99.9, ""},
		{"下载合计", "Fetching 3 files: 66%|  | 2/3 [00:43<00:15]", "downloading", "files", 2, 3, 66.7, ""},
		{"GGUF", "[下载进度] 已下载 1.23 / 12.00 GB (10.2%) ｜ 实时速率 75.2 MB/s (downloading)", "downloading", "", 0, 0, 10.2, "75.2 MB/s"},
		{"总量暂缺", "[下载进度] 已下载 4.50 GB ｜ 实时速率 17.2 MB/s (downloading)", "downloading", "", 0, 0, -1, "17.2 MB/s"},
		{"分片", "Downloading weights: 100% 300 MB/s\r\u001b[32mLoading safetensors checkpoint shards: 18%| | 6/33\u001b[0m", "loading", "shards", 6, 33, 18.2, ""},
		{"日志窗口", "Loading checkpoint shards: 50%| | 1/2\n" + strings.Repeat("INFO worker online\n", 23), "loading", "shards", 1, 2, 50, ""},
		{"编译", "Loading checkpoint shards: 100% 33/33\n(EngineCore) Compiling model for different input shapes: 82%| | 41/50", "compiling", "steps", 41, 50, 82, ""},
		{"子阶段重置", "Compiling: 100% 41/41\nCapturing CUDA graphs (decode): 0%| | 0/35", "compiling", "graphs", 0, 35, 0, ""},
		{"直接上报", "Compiling: 82%|▉", "compiling", "", 0, 0, 82, ""},
		{"不能沿用上一阶段", "[权重下载进度] files 33/33\nLoading safetensors checkpoint shards", "loading", "", 0, 0, -1, ""},
		{"无计数", "Compiling engine for dynamic shapes...", "compiling", "", 0, 0, -1, ""},
		{"计数越界", "Loading checkpoint shards: 100%| | 7/6", "loading", "", 0, 0, -1, ""},
		{"越界比例", "Compiling: 110%", "compiling", "", 0, 0, -1, ""},
		{"时间不是进度", "Compiling: 7.1 seconds, GPU memory 90%", "compiling", "", 0, 0, -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log = tc.logs
			live, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
			if err != nil {
				t.Fatal(err)
			}
			raw, err := json.Marshal(live)
			if err != nil {
				t.Fatal(err)
			}
			var result struct {
				Progress *struct {
					Phase     string
					Unit      string
					Completed *int64
					Total     int64
					Percent   *float64
					SpeedText string `json:"speed_text"`
				} `json:"startup_progress"`
			}
			if err := json.Unmarshal(raw, &result); err != nil {
				t.Fatal(err)
			}
			p := result.Progress
			if p == nil || p.Phase != tc.phase || live.Stage != tc.phase || p.Unit != tc.unit || p.Total != tc.total || p.SpeedText != tc.speed || tc.total > 0 && (p.Completed == nil || *p.Completed != tc.done) || tc.percent < 0 && p.Percent != nil || tc.percent >= 0 && (p.Percent == nil || *p.Percent != tc.percent) {
				b, _ := json.Marshal(p)
				t.Errorf("进度错误，阶段 %s，实际 %s", live.Stage, b)
			}
		})
	}
	if got := readTuningState(t, store, dep.ID); got.status != "starting" {
		t.Fatalf("展示阶段不应改写部署生命周期 %s", got.status)
	}
}

func TestLiveStartupProgressTerminalPrecedence(t *testing.T) {
	svc, _, _, _, _, dep := tuningFixture(t)
	for _, tc := range []struct{ header, expected string }{
		{"__NEXUS_ALIVE__:1", "unknown"},
		{"__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1", "starting"},
		{"__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName, "ready"},
		{"__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0", "failed"},
	} {
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			return tc.header + "\n__NEXUS_LOG_START__\nCompiling: 76%\n__NEXUS_LOG_END__", "", 0, nil
		})
		live, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(live)
		var response map[string]json.RawMessage
		if err := json.Unmarshal(b, &response); err != nil {
			t.Fatal(err)
		}
		if live.Stage != tc.expected || string(response["startup_progress"]) != "null" {
			t.Errorf("意外的阶段 %s，期待 %s，无进度", live.Stage, tc.expected)
		}
	}
}
