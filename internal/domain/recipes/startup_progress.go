package recipes

import (
	"math"
	"regexp"
	"strconv"
	"strings"
)

// 单次探针只解释本轮最新的启动阶段。绝不按耗时推算，也不跨进程保存上次百分比。
var (
	individualShard = regexp.MustCompile(`(?i)-\d+-of-\d+\.(?:safetensors|bin|gguf)\b`)
	compileTiming   = regexp.MustCompile(`(?i)\bcompiling\b.*\btook\s+\d`)
	progressANSI    = regexp.MustCompile(`\x1b\[[0-9;?]*[A-Za-z]`)
	httpStarted     = regexp.MustCompile("(?i)application startup complete|uvicorn running on|started server process")
	startupDone         = regexp.MustCompile(`(?i)server is listening on|llama-server.*listening|strata.*listening|basalt.*listening|engine startup complete|服务端口已就绪|模型加载完成并就绪`)
	captureProgress     = regexp.MustCompile(`(?i)\bcapturing (?:cuda ?)?graphs?\b|捕获\s*CUDA\s*图`)
	compileProgress     = regexp.MustCompile(`(?i)\bcompiling\b|\b(?:torch\.compile|compilation)\s*(?:progress|:)|编译引擎|引擎编译`)
	shardProgress       = regexp.MustCompile(`(?i)\bloading\s+(?:(?:safetensors|checkpoint|model|weight|gguf|pytorch|bin)\s+)*(?:shards?|checkpoints?|weights?)\b|加载(?:权重)?分片|正在加载权重`)
	weightProgress      = regexp.MustCompile(`(?i)\[权重下载进度\]|\[下载进度\]|\bfetching\s+\d+\s+files?\b|\bdownloading\s+(?:model\s+)?weights?\b|(?:正在下载|正在拉取)(?:模型)?权重|下载权重|拉取权重进度|(?:\.safetensors|\.gguf|\.basalt|pytorch_model\.bin)\s*:?\s*\d+(?:\.\d+)?\s*%`)
	stageDownloadMarker = regexp.MustCompile(`(?i)\[阶段\s*2/4\]|\[Basalt\s*下载\]\s*正在检索仓库`)
	stageLoadMarker     = regexp.MustCompile(`(?i)\[阶段\s*[34]/4\]|\[Basalt\s*下载\]\s*(?:模型包就绪|复用本地已完整落盘模型包)|正在载入\s*\.basalt\s*模型包|\[星穹Basalt\]\s*已生成配置`)
	loadModel           = regexp.MustCompile(`(?i)\b(?:starting to load model|loading model|loading pipeline components|load_tensors)\b|权重下载就绪|模型权重加载|正在载入模型|加载模型到显存`)
	badSource       = regexp.MustCompile(`(?i)\.whl\b|\b(?:pip|uv) install\b|installing collected packages|安装依赖|kv cache usage|compilation_config[=:]|download_dir[=:]`)
	// 匹配带冒号的进度栏或行首数字，不能把 12:30:41 或 GPU memory 90% 当成进度。
	progressPercent = regexp.MustCompile(`(?:^|[:：(（\s])([0-9]{1,3}(?:\.[0-9]+)?)\s*%`)
	progressCounts  = regexp.MustCompile(`(?:^|[|:：(\s])([0-9]+)\s*/\s*([0-9]+)(?:$|[)\s|,\]])`)
	progressSpeed   = regexp.MustCompile(`(?i)\b\d{1,8}(?:\.\d{1,6})?\s*(?:[KMGT]i?)?B/s\b`)
	progressSizes   = regexp.MustCompile(`(?i)\b\d{1,8}(?:\.\d{1,6})?\s*(?:[KMGT]i?B)?\s*/\s*\d{1,8}(?:\.\d{1,6})?\s*[KMGT]i?B\b`)
)

func latestStartupProgress(lines []string) *DeploymentStartupProgress {
	hasPipeline := false
	for _, l := range lines {
		clean := l
		if strings.ContainsRune(clean, '\x1b') {
			clean = progressANSI.ReplaceAllString(clean, "")
		}
		if strings.Contains(strings.ToLower(clean), "loading pipeline components") || strings.Contains(clean, "[星穹多模态] 开始 loading model") {
			hasPipeline = true
			break
		}
	}
	for i := len(lines) - 1; i >= 0; i-- {
		line := lines[i]
		if len(line) > 4096 {
			continue
		}
		if strings.ContainsRune(line, '\x1b') {
			line = progressANSI.ReplaceAllString(line, "")
		}
		if strings.Contains(strings.ToLower(line), "loading pipeline components") {
			return parseStageProgress(line, "loading", "steps")
		}
		if startupDone.MatchString(line) || !hasPipeline && httpStarted.MatchString(line) {
			return nil
		}
		if badSource.MatchString(line) || individualShard.MatchString(line) || compileTiming.MatchString(line) {
			continue
		}
		if at := captureProgress.FindStringIndex(line); at != nil {
			line = line[at[0]:]
			return parseStageProgress(line, "compiling", "graphs")
		}
		if at := compileProgress.FindStringIndex(line); at != nil {
			line = line[at[0]:]
			return parseStageProgress(line, "compiling", "steps")
		}
		if at := shardProgress.FindStringIndex(line); at != nil {
			line = line[at[0]:]
			return parseStageProgress(line, "loading", "shards")
		}
		if at := weightProgress.FindStringIndex(line); at != nil {
			line = line[at[0]:]
			unit := "files"
			if strings.Contains(line, "[权重下载进度] bytes ") {
				unit = "bytes"
			}
			return parseStageProgress(line, "downloading", unit)
		}
		if stageLoadMarker.MatchString(line) || loadModel.MatchString(line) {
			return &DeploymentStartupProgress{Phase: "loading"}
		}
		if stageDownloadMarker.MatchString(line) {
			return &DeploymentStartupProgress{Phase: "downloading"}
		}
	}
	return nil
}

// 只把计量数字和单位传给界面。分片比率比 tqdm 的整数百分比更精确。
func parseStageProgress(line, phase, unit string) *DeploymentStartupProgress {
	p := &DeploymentStartupProgress{Phase: phase}
	if phase == "downloading" {
		p.SpeedText = progressSpeed.FindString(line)
		p.SummaryText = progressSizes.FindString(line)
	}
	if m := progressCounts.FindStringSubmatch(line); m != nil && p.SummaryText == "" {
		current, e1 := strconv.ParseInt(m[1], 10, 64)
		total, e2 := strconv.ParseInt(m[2], 10, 64)
		if e1 != nil || e2 != nil || total <= 0 || current > total || total > 1<<53-1 {
			return p
		}
		p.Unit, p.Completed, p.Total = unit, &current, total
		percent := math.Round(float64(current)*1000/float64(total)) / 10
		if current < total && percent == 100 {
			percent = 99.9
		}
		p.Percent = &percent
		return p
	}
	if m := progressPercent.FindStringSubmatchIndex(line); m != nil {
		before := strings.ToLower(line[:m[0]])
		if strings.Contains(before, "memory") || strings.Contains(before, "utilization") {
			return p
		}
		if pct, err := strconv.ParseFloat(line[m[2]:m[3]], 64); err == nil && pct >= 0 && pct <= 100 {
			p.Percent = &pct
		}
	}
	return p
}
