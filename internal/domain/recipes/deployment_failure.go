package recipes

import (
	"regexp"
	"strings"
)

const failurePrefix = "[部署诊断] "

// 日志来自远端。只归档固定文案及已识别的数值，不持久化命令、地址、环境变量和异常原文。
var (
	kvCapacityError  = regexp.MustCompile(`(?i)GiB\s+(?:of\s+)?KV cache is needed|larger than the maximum number of tokens that can be stored in KV cache|no available memory for the cache blocks|not enough KV cache memory`)
	kvRequest        = regexp.MustCompile(`(?i)max(?:imum)? (?:seq|model) len(?:gth)?\s*\(([0-9]{1,9})\)`)
	kvRequired       = regexp.MustCompile(`(?i)\b([0-9]{1,5}(?:\.[0-9]{1,6})?)\s*GiB\s+(?:of\s+)?KV cache is needed`)
	kvAvailable      = regexp.MustCompile(`(?i)available KV cache memory\s*\(([0-9]{1,5}(?:\.[0-9]{1,6})?)\s*GiB\)`)
	kvUpperBound     = regexp.MustCompile(`(?i)(?:estimated maximum model length is\s+|maximum number of tokens that can be stored in KV cache\s*\()([0-9]{1,9})\b`)
	tokenizerFailure = regexp.MustCompile(`(?i)\[分词器(?:预检|检查)失败\]|(?:couldn['’]t|could not|cannot) instantiate the backend tokenizer|you need to have sentencepiece or tiktoken installed to convert`)
	// 常规 INFO/DEBUG 引擎日志与参数字典回显（例如 vLLM startup.py 的 non-default args: {...}）严禁参与故障归档匹配。
	benignDiagnosticLine  = regexp.MustCompile(`(?i)^\s*(?:\([^)]+\)\s+)?(?:INFO|DEBUG)(?::|\s|$)|^\s*\[(?:INFO|DEBUG)\]|^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?\s+(?:\|\s*)?(?:INFO|DEBUG)\b|\bnon-default args:\s*\{|^\s*\[(?:自检通过|分词器检查通过|解析器探测|阶段\s*\d+/\d+)\]|^\s*\+\s*(?:exec\s+)?(?:vllm|python3?|llama-server|sglang)\b`)
	engineArgsObjectDump  = regexp.MustCompile(`\b(?:VllmConfig|EngineArgs|AsyncEngineArgs|ModelConfig|CacheConfig|SchedulerConfig|Namespace)\s*\(`)
	explicitExceptionLine = regexp.MustCompile(`(?:^|\s|\[)(?:ERROR|FATAL|CRITICAL)(?:\s|[:\]]|$)|\b[\w.]+(?:Error|Exception)\s*:`)
)

func kvFailureSummary(line string) string {
	parts := make([]string, 0, 4)
	for _, field := range []struct {
		re          *regexp.Regexp
		label, unit string
	}{
		{kvRequest, "请求 ", " 个词元"},
		{kvRequired, "需 ", " GiB"},
		{kvAvailable, "可用 ", " GiB"},
		{kvUpperBound, "预计上限 ", " 个词元"},
	} {
		if m := field.re.FindStringSubmatch(line); m != nil {
			parts = append(parts, field.label+m[1]+field.unit)
		}
	}
	if len(parts) == 0 {
		return "KV 缓存不足。"
	}
	return "KV 缓存不足。" + strings.Join(parts, "，") + "。"
}

var probeFailureRules = []struct {
	pattern *regexp.Regexp
	reason  string
}{
	{regexp.MustCompile(`(?i)cuda out of memory|torch\.outofmemoryerror|cuda error:\s*oom\b|hip out of memory`), "显存不足，推理引擎无法分配显存。"},
	{regexp.MustCompile(`(?i)free memory on device[^,\n{};]{0,100}less than[^,\n{};]{0,100}gpu memory utilization`), "可用显存低于引擎配置的显存占用目标。"},
	{regexp.MustCompile(`(?i)no space left on device|disk quota exceeded|磁盘空间不足拦截`), "磁盘空间不足。"},
	{regexp.MustCompile(`(?i)address already in use|eaddrinuse|errno 98\b`), "端口已被占用。"},
	{regexp.MustCompile(`(?i)gatedrepoerror|cannot access gated repo|401 client error|403 client error`), "模型仓库拒绝访问。"},
	{regexp.MustCompile(`(?i)404 client error|repositorynotfounderror|repository not found`), "目标模型仓库不存在或已被移除，请核对仓库标识拼写与访问权限。"},
	{regexp.MustCompile(`(?i)requires a different python:\s*[^\n]+|python version\s*[^\n]*(?:not supported|incompatible|required)|unsupported python version`), "目标节点 Python 版本与推理引擎要求不兼容，请切换为面板内置兼容环境或升级至最新版本后重试。"},
	{regexp.MustCompile(`(?i)compute capability\s*>=\s*8\.0|不支持\s*gptq-?marlin|gptq[_ -]?marlin[^,\n{};]{0,80}(?:not supported|requires|sm_?80)`), "目标显卡算力架构不满足该模型要求（需 Ampere sm_80 及以上，不支持 T4），请更换 L4/A100/G4 显卡后重试。"},
	{regexp.MustCompile(`(?i)转写需要\s*ffmpeg|ffmpeg[^,\n{};]{0,40}(?:not found|未安装|is required)`), "目标节点缺少 FFmpeg，语音转写服务无法启动，请先在节点安装 FFmpeg 后重试。"},
	{regexp.MustCompile(`(?i)未找到\s*sgl-?omni|sgl-?omni\s*:\s*(?:command )?not found`), "节点未找到 sgl-omni 推理引擎入口，请检查 sglang-omni 独立虚拟环境是否安装完整。"},
	{regexp.MustCompile(`(?i)torch\s*cuda\s*异常|torch\.cuda\.is_available\(\)\s*(?:is\s*)?false|found no nvidia driver on your system|cuda initialization:\s*unexpected error`), "PyTorch CUDA 运行环境初始化异常或未检测到可用 GPU 驱动，请核对节点显卡与 CUDA 驱动状态。"},
	{regexp.MustCompile(`(?i)resolutionimpossible|dealing-with-dependency-conflicts|no solution found when resolving dependencies|conflicting dependencies`), "推理引擎 Python 依赖版本存在冲突（依赖解析失败），请升级面板至最新版本或清理节点隔离环境后重试。"},
	{regexp.MustCompile(`(?i)modulenotfounderror:|no module named|importerror:|no matching distribution found`), "引擎依赖安装或导入失败。"},
	{regexp.MustCompile(`(?i)no kernel image is available|cuda driver version is insufficient|unsupported gpu compute capability`), "显卡架构或驱动不兼容。"},
	{regexp.MustCompile(`(?i)(?:invalid\s+choice[^,\n{};]{0,80}(?:tool-call-parser|reasoning-parser)|(?:tool-call-parser|reasoning-parser)[^,\n{};]{0,80}invalid\s+choice|\b(?:tool[_ -]?call[_ -]?parser|reasoning[_ -]?parser)\b[^,\n{};]{0,80}\b(?:not\s+registered|not\s+found|unsupported|invalid)\b|\b(?:invalid|unsupported|unknown)\s+(?:tool[_ -]?call[_ -]?parser|reasoning[_ -]?parser)\b|unrecognized\s+arguments:[^,\n{};]{0,120}(?:--enable-auto-tool-choice|--tool-call-parser|--reasoning-parser|--jinja))`), "工具或思考解析器参数与当前推理引擎版本不兼容，请更新引擎或调整配方中的解析器配置。"},
	{regexp.MustCompile(`(?i)(?:requires\s+--jinja|failed\s+to\s+parse\s+chat\s+template|error\s+rendering\s+chat\s+template|\bchat[_ ]template\b[^,\n{};]{0,80}\b(?:does\s+not\s+support|not\s+supported|invalid|syntax\s+error)\b)`), "聊天模板或 Jinja 工具调用配置异常，请检查模型内嵌模板或切换兼容模板后重试。"},
	{regexp.MustCompile(`(?i)oomkilled|out of memory: killed process`), "系统内存不足，进程被系统终止。"},
}

// 下载中断或清理阶段的进程退出经常跟在具体根因之后，只用作次级证据。
var secondaryFailureRules = []struct {
	pattern *regexp.Regexp
	reason  string
}{
	{regexp.MustCompile(`(?i)readtimeouterror|connecttimeouterror|connectionreseterror|failed to establish a new connection`), "网络连接中断或下载超时。"},
	{regexp.MustCompile(`(?i)\bkilled\b|exit\s+(?:code|status)\s*[:=]?\s*137\b|\bsigkill\b`), "进程被强制终止，原因待核实。"},
}

func deploymentFailureReason(p LiveProbeParsed) string {
	if p.HTTPCode == 200 {
		// 已响应但模型身份不一致，不能用另一个服务的日志推断失败原因。
		return "模型不匹配，端口返回的模型与部署目标不一致。"
	}
	bestSecondary := len(secondaryFailureRules)
	for i := len(p.Logs) - 1; i >= 0; i-- {
		line := p.Logs[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" ||
			strings.HasPrefix(trimmed, "[自检警告]") || strings.HasPrefix(trimmed, "[自检提示]") ||
			strings.HasPrefix(trimmed, "+ ") || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "~ ") ||
			benignDiagnosticLine.MatchString(trimmed) ||
			(engineArgsObjectDump.MatchString(trimmed) && !explicitExceptionLine.MatchString(trimmed)) {
			continue
		}
		if kvCapacityError.MatchString(line) {
			return kvFailureSummary(line)
		}
		if matched := tokenizerFailure.FindString(line); matched != "" {
			// 只归档启动器明确给出的故障阶段，不保留 Pydantic 输入参数或远端地址。
			const summary = "分词器初始化失败。"
			if strings.HasPrefix(matched, "[分词器") {
				for _, reason := range []string{"无法下载兼容分词器", "兼容分词器文件校验失败", "兼容分词器加载失败"} {
					if strings.Contains(line, reason) {
						return summary + reason + "。"
					}
				}
			}
			return summary + "请核对分词器文件、格式和依赖版本。"
		}
		for _, rule := range probeFailureRules {
			if rule.pattern.MatchString(line) {
				return rule.reason
			}
		}
		for idx, rule := range secondaryFailureRules[:bestSecondary] {
			if rule.pattern.MatchString(line) {
				bestSecondary = idx
				break
			}
		}
	}
	if bestSecondary < len(secondaryFailureRules) {
		return secondaryFailureRules[bestSecondary].reason
	}
	return "进程已退出，探针未捕获可确认的具体错误。"
}

// 远端探针把关键报错放在分隔行之前。优先保留这些报错，其余位置留给末尾输出。
func limitProbeLogs(lines []string) []string {
	const limit = 20
	if len(lines) <= limit {
		return lines
	}
	for i, line := range lines[:11] {
		if i > 0 && line == "--- 日志末尾 ---" {
			keep := i + 1
			return append(lines[:keep:keep], lines[len(lines)-(limit-keep):]...)
		}
	}
	return lines[len(lines)-limit:]
}
