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
	{regexp.MustCompile(`(?i)free memory on device.*less than.*gpu memory utilization`), "可用显存低于引擎配置的显存占用目标。"},
	{regexp.MustCompile(`(?i)no space left on device|disk quota exceeded|磁盘空间不足拦截`), "磁盘空间不足。"},
	{regexp.MustCompile(`(?i)address already in use|eaddrinuse|errno 98\b`), "端口已被占用。"},
	{regexp.MustCompile(`(?i)gatedrepoerror|cannot access gated repo|401 client error|403 client error`), "模型仓库拒绝访问。"},
	{regexp.MustCompile(`(?i)modulenotfounderror:|no module named|importerror:|no matching distribution found`), "引擎依赖安装或导入失败。"},
	{regexp.MustCompile(`(?i)no kernel image is available|cuda driver version is insufficient|unsupported gpu compute capability`), "显卡架构或驱动不兼容。"},
	{regexp.MustCompile(`(?i)readtimeouterror|connecttimeouterror|connectionreseterror|failed to establish a new connection`), "网络连接中断或下载超时。"},
	{regexp.MustCompile(`(?i)oomkilled|out of memory: killed process`), "系统内存不足，进程被系统终止。"},
	{regexp.MustCompile(`(?i)\bkilled\b|exit\s+(?:code|status)\s*[:=]?\s*137\b|\bsigkill\b`), "进程被强制终止，原因待核实。"},
}

func deploymentFailureReason(p LiveProbeParsed) string {
	if p.HTTPCode == 200 {
		// 已响应但模型身份不一致，不能用另一个服务的日志推断失败原因。
		return "模型不匹配，端口返回的模型与部署目标不一致。"
	}
	fallback := "进程已退出，探针未捕获可确认的具体错误。"
	for i := len(p.Logs) - 1; i >= 0; i-- {
		line := p.Logs[i]
		if strings.HasPrefix(line, "[自检警告]") || strings.HasPrefix(line, "[自检提示]") ||
			strings.HasPrefix(line, "+ ") || strings.HasPrefix(line, "- ") || strings.HasPrefix(line, "~ ") {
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
		for idx, rule := range probeFailureRules {
			if rule.pattern.MatchString(line) {
				if idx == len(probeFailureRules)-1 {
					fallback = rule.reason
					continue
				}
				return rule.reason
			}
		}
	}
	return fallback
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
