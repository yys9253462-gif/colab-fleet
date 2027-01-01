package recipes

import (
	"regexp"
	"strconv"
	"strings"
)

const (
	failurePrefix         = "[部署诊断] "
	failureLogTailHeading = "--- 远端启动日志末尾（已脱敏） ---"
	failureLogTailLimit   = 20
)

// 日志来自远端。命中已确认规则时仅归档固定中文摘要及已识别数值；
// 若未命中任何预置白名单规则，则附加严格脱敏后的最后最多 20 行真实错误日志，彻底消除诊断黑洞。
var (
	kvCapacityError  = regexp.MustCompile(`(?i)GiB\s+(?:of\s+)?KV cache is needed|larger than the maximum number of tokens that can be stored in KV cache|no available memory for the cache blocks|not enough KV cache memory`)
	kvRequest        = regexp.MustCompile(`(?i)max(?:imum)? (?:seq|model) len(?:gth)?\s*\(([0-9]{1,9})\)`)
	kvRequired       = regexp.MustCompile(`(?i)\b([0-9]{1,5}(?:\.[0-9]{1,6})?)\s*GiB\s+(?:of\s+)?KV cache is needed`)
	kvAvailable      = regexp.MustCompile(`(?i)available KV cache memory\s*\(([0-9]{1,5}(?:\.[0-9]{1,6})?)\s*GiB\)`)
	kvUpperBound     = regexp.MustCompile(`(?i)(?:estimated maximum model length is\s+|maximum number of tokens that can be stored in KV cache\s*\()([0-9]{1,9})\b`)
	tokenizerFailure = regexp.MustCompile(`(?i)\[分词器(?:预检|检查)失败\]|(?:couldn['’]t|could not|cannot) instantiate the backend tokenizer|you need to have sentencepiece or tiktoken installed to convert`)
	// 常规 INFO/DEBUG 引擎日志与参数字典回显（例如 vLLM startup.py 的 non-default args: {...}）严禁参与故障归档匹配。
	benignDiagnosticLine  = regexp.MustCompile(`(?i)^\s*(?:\([^)]+\)\s+)?(?:INFO|DEBUG)(?::|\s|$)|^\s*\[(?:INFO|DEBUG)\]|^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?\s+(?:\|\s*)?(?:INFO|DEBUG)\b|\bnon-default args:\s*\{|^\s*\[(?:自检通过|分词器检查通过|解析器探测|阶段\s*\d+/\d+|Strata\s*(?:配置|下载))\]|^\s*\[Basalt\s*(?:安装|下载)\]\s*(?:硬件门禁通过|预编译包|复用|锁定版本|正在|模型包就绪)|^\s*\[星穹Basalt\]\s*已生成配置|^\s*\+\s*(?:exec\s+)?(?:vllm|python3?|llama-server|sglang|basalt|strata(?:-[a-z0-9_]+)?)\b|^\s*exec\s+(?:[^ \t]+/)?(?:basalt|strata(?:-[a-z0-9_]+)?)\b`)
	engineArgsObjectDump  = regexp.MustCompile(`\b(?:VllmConfig|EngineArgs|AsyncEngineArgs|ModelConfig|CacheConfig|SchedulerConfig|Namespace)\s*\(`)
	explicitExceptionLine = regexp.MustCompile(`(?:^|\s|\[)(?:ERROR|FATAL|CRITICAL)(?:\s|[:\]]|$)|\b[\w.]+(?:Error|Exception)\s*:`)
	loopbackAddrRedactor  = regexp.MustCompile(`(?i)\b(?:https?://)?(?:127\.0\.0\.1|localhost|0\.0\.0\.0|\[::1\])(?::\d{1,5})?\b`)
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
	{regexp.MustCompile(`(?i)is\s+not\s+a\s+resident\s+bf16\s+tensor|hc_attn_up\.weight[^\n]{0,80}bf16`), "Strata 推理预填充触发驻留 BF16 张量契约错误（hc_attn_up.weight），请确认已设置 STRATA_HC_Q8=0 并重建索引包后重试。"},
	{regexp.MustCompile(`(?i)is\s+a\s+native\s*\(iq\)\s*pack|needs\s+--native[^\n]*--spec|strata\s+native\s+iq\s*索引包[^\n]*--spec`), "Strata native 索引包启动参数不满足引擎契约（需 --native、--spec >= 2 与合法 --prefill），请将投机解码保持为 auto 或 mtp 后重试。"},
	{regexp.MustCompile(`(?i)needs\s+the\s+profile-filled\s+vram\s+expert\s+tier|no\s+vram\s+is\s+left\s+for\s+the\s+expert\s+cache`), "Strata 引擎缺少热专家轮廓表（--expert-profile）或显存不足以建立专家缓存池，请核对显存余量并重试。"},
	{regexp.MustCompile(`(?i)cuda out of memory|torch\.outofmemoryerror|cuda error:\s*oom\b|hip out of memory`), "显存不足，推理引擎无法分配显存。"},
	{regexp.MustCompile(`(?i)max_num_seqs[^\n{};]{0,120}exceeds available mamba cache blocks`), "并发序列上限超过当前可用 Mamba/线性注意力状态缓存块数，请调低并发上限（max_num_seqs）或启用 FP8/NVFP4 键值缓存后重试。"},
	{regexp.MustCompile(`(?i)mtp speculative decoding needs the checkpoint[^\n{};]{0,120}mtp\.\*[^\n{};]{0,120}weights`), "当前量化权重未保留原生投机解码（mtp.*）预测头，请将投机解码设为关闭（off）后重试。"},
	{regexp.MustCompile(`(?i)modelopt currently only supports:[^\n{};]{0,240}quantizations in vllm`), "该模型仓库使用的量化封装格式暂不被当前 vLLM 版本支持，请换用兼容的标准 NVFP4/FP8 配方。"},
	{regexp.MustCompile(`(?i)cudaerrorunsupportedptxversion|provided ptx was compiled with an unsupported toolchain`), "显卡驱动版本低于当前核函数编译工具链要求（PTX 版本不兼容），请切换兼容计算后端（如 Blackwell b12x）或使用原生全量化配方。"},
	{regexp.MustCompile(`(?i)free memory on device[^,\n{};]{0,100}less than[^,\n{};]{0,100}gpu memory utilization`), "可用显存低于引擎配置的显存占用目标。"},
	{regexp.MustCompile(`(?i)no space left on device|disk quota exceeded|磁盘空间不足拦截`), "磁盘空间不足。"},
	{regexp.MustCompile(`(?i)address already in use|eaddrinuse|errno 98\b`), "端口已被占用。"},
	{regexp.MustCompile(`(?i)gatedrepoerror|cannot access gated repo|门控模型拦截|401 client error|403 client error`), "模型仓库拒绝访问。"},
	{regexp.MustCompile(`(?i)429\s+too\s+many\s+requests|too\s+many\s+requests|cas\s+client\s+error|rate\s+limit\s+exceeded`), "HuggingFace 匿名拉取触发 429 限速，已支持自动退避并回退标准 HTTP 通道；建议在系统设置中配置免费 HF_TOKEN 提速。"},
	{regexp.MustCompile(`(?i)404 client error|repositorynotfounderror|repository not found`), "目标模型仓库不存在或已被移除，请核对仓库标识拼写与访问权限。"},
	{regexp.MustCompile(`(?i)requires a different python:\s*[^\n]+|python version\s*[^\n]*(?:not supported|incompatible|required)|unsupported python version|python\s*版本不兼容|需要\s*python\s*3\.|虚拟环境.*失败|独立隔离环境`), "目标节点 Python 版本与推理引擎要求不兼容，请切换为面板内置兼容环境或升级至最新版本后重试。"},
	{regexp.MustCompile(`(?i)compute capability\s*>=\s*8\.0|不支持\s*gptq-?marlin|gptq[_ -]?marlin[^,\n{};]{0,80}(?:not supported|requires|sm_?80)`), "目标显卡算力架构不满足该模型要求（需 Ampere sm_80 及以上，不支持 T4/V100/P100/RTX 20xx），请更换算力 >= 8.0 且显存充足的显卡（如 A100-80GB / G4-Blackwell-96GB）后重试。"},
	{regexp.MustCompile(`(?i)转写需要\s*ffmpeg|ffmpeg[^,\n{};]{0,40}(?:not found|未安装|is required)`), "目标节点缺少 FFmpeg，语音转写服务无法启动，请先在节点安装 FFmpeg 后重试。"},
	{regexp.MustCompile(`(?i)未找到\s*sgl-?omni|sgl-?omni\s*:\s*(?:command )?not found`), "节点未找到 sgl-omni 推理引擎入口，请检查 sglang-omni 独立虚拟环境是否安装完整。"},
	{regexp.MustCompile(`(?i)等待无头\s*comfyui\s*引擎就绪超时|comfyui\s*启动失败|comfyui[^\n{};]{0,80}(?:timed?\s*out|failed\s+to\s+start|connection\s+refused)`), "本地无头 ComfyUI 生图引擎启动超时或异常退出，请检查显存余量、自定义节点依赖及 ComfyUI 运行日志。"},
	{regexp.MustCompile(`(?i)(?:acestep|ace-?step)[^\n{};]{0,120}(?:weight|checkpoint|quant|planner|failed|error|not\s+found|missing)|(?:找不到|加载失败)[^\n{};]{0,60}(?:acestep|ace-?step)`), "ACE-Step 音乐模型权重加载或量化/规划器初始化失败，请确认缓存完整性与 L4 卸载配置后重试。"},
	{regexp.MustCompile(`(?i)sglang[_ -]?omni[^\n{};]{0,120}(?:mem[_ -]?fraction|out\s+of\s+memory|kv\s+cache|not\s+enough|exceeds|memory)|mem_fraction_static[^\n{};]{0,100}(?:too\s+large|invalid|exceed|out\s+of\s+memory)`), "SGLang Omni 语音引擎静态显存配额（mem_fraction_static）与当前剩余显存冲突，请清理同卡占用或换用更大显存显卡。"},
	{regexp.MustCompile(`(?i)torch\s*cuda\s*异常|torch\.cuda\.is_available\(\)\s*(?:is\s*)?false|found no nvidia driver on your system|cuda initialization:\s*unexpected error`), "PyTorch CUDA 运行环境初始化异常或未检测到可用 GPU 驱动，请核对节点显卡与 CUDA 驱动状态。"},
	{regexp.MustCompile(`(?i)resolutionimpossible|dealing-with-dependency-conflicts|no solution found when resolving dependencies|conflicting dependencies`), "推理引擎 Python 依赖版本存在冲突（依赖解析失败），请升级面板至最新版本或清理节点隔离环境后重试。"},
	{regexp.MustCompile(`(?i)modulenotfounderror:|no module named|importerror:`), "引擎依赖安装或导入失败。"},
	{regexp.MustCompile(`(?i)no kernel image is available|cuda driver version is insufficient|unsupported gpu compute capability`), "显卡架构或驱动不兼容。"},
	{regexp.MustCompile(`(?i)(?:invalid\s+choice[^,\n{};]{0,80}(?:tool-call-parser|reasoning-parser)|(?:tool-call-parser|reasoning-parser)[^,\n{};]{0,80}invalid\s+choice|\b(?:tool[_ -]?call[_ -]?parser|reasoning[_ -]?parser)\b[^,\n{};]{0,80}\b(?:not\s+registered|not\s+found|unsupported|invalid)\b|\b(?:invalid|unsupported|unknown)\s+(?:tool[_ -]?call[_ -]?parser|reasoning[_ -]?parser)\b|unrecognized\s+arguments:[^,\n{};]{0,120}(?:--enable-auto-tool-choice|--tool-call-parser|--reasoning-parser|--jinja))`), "工具或思考解析器参数与当前推理引擎版本不兼容，请更新引擎或调整配方中的解析器配置。"},
	{regexp.MustCompile(`(?i)(?:no\s+such\s+option:\s*--?[a-z0-9_-]+|unrecognized\s+arguments:\s*--?[a-z0-9_-]+)`), "启动参数与当前推理引擎版本不兼容，请更新引擎或核对部署参数。"},
	{regexp.MustCompile(`(?i)(?:ensurepip[^\n]{0,80}non-zero exit status|创建独立隔离虚拟环境失败)`), "目标节点 Python 虚拟环境初始化失败（ensurepip/venv 异常），请确认节点已安装 uv 或切换兼容环境后重试。"},
	{regexp.MustCompile(`(?i)(?:requires\s+--jinja|failed\s+to\s+parse\s+chat\s+template|error\s+rendering\s+chat\s+template|\bchat[_ ]template\b[^,\n{};]{0,80}\b(?:does\s+not\s+support|not\s+supported|invalid|syntax\s+error)\b)`), "聊天模板或 Jinja 工具调用配置异常，请检查模型内嵌模板或切换兼容模板后重试。"},
	{regexp.MustCompile(`(?i)oomkilled|out of memory: killed process`), "系统内存不足，进程被系统终止。"},
	{regexp.MustCompile(`(?i)no host memory|insufficient host memory|out of host ram|cannot allocate memory|std::bad_alloc|mmap[^\n{};]{0,60}failed|failed to mmap|mlock[^\n{};]{0,60}failed`), "主机系统内存不足或专家内存映射失败，请开启低内存模式（low_ram_mode=on）或更换更高内存云卡后重试。"},
	{regexp.MustCompile(`(?i)\[架构不兼容\][^\n]*basalt|低于\s*blackwell\s*门槛\s*12\.0|basalt[^\n{};]{0,120}(?:sm_120|compute_cap|blackwell|退出码\s*78|exit\s*(?:code|status)\s*[:=]?\s*78)|(?:exit\s*(?:code|status)\s*[:=]?\s*78|退出码\s*[:=]?\s*78)(?:\b|$)|非\s*sm_?120`), "显卡架构不兼容（退出码 78）：Basalt 引擎仅支持 NVIDIA Blackwell 架构（G4-Blackwell-96GB / sm_120 / compute_cap >= 12.0），请更换 G4 Blackwell 显卡或改用 Strata/GGUF 配方。"},
	{regexp.MustCompile(`(?i)too old for basalt|低于\s*basalt[^\n{};]{0,40}580\.95\.05|basalt[^\n{};]{0,100}(?:580\.95\.05|驱动版本过旧|驱动不兼容)`), "显卡驱动版本过旧：Basalt v0.12.0 要求 Linux NVIDIA 驱动 >= 580.95.05，请升级节点驱动或更换合规 G4 Blackwell 节点后重试。"},
	{regexp.MustCompile(`(?i)libcublas\.so\.13|nvidia-cublas-cu13`), "缺少 CUDA 13 运行库（libcublas.so.13）：节点未检测到 CUDA 13 cuBLAS 或自动补装 nvidia-cublas-cu13 失败，请检查网络连通性或安装 CUDA 13 运行库后重试。"},
	{regexp.MustCompile(`(?i)glibc_2\.\d+\s+not\s+found|too old for strata|driver[^\n{};]{0,60}(?:too old|below\s*580|version[^\n{};]{0,30}580)|libcudart\.so[^\n{};]{0,60}not found|unsupported sm_|unsupported architecture`), "节点显卡驱动过旧或系统运行库（glibc）与当前 Strata 预编译版本不兼容，请更换兼容云卡档位或升级节点驱动后重试。"},
	{regexp.MustCompile(`(?i)o_direct|direct\s*i/?o[^\n{};]{0,60}failed|invalid argument[^\n{};]{0,60}pread|engram[^\n{};]{0,60}(?:not found|failed|corrupt)|unsupported\s+engram\.embed\.weight\s+dtype|lut[^\n{};]{0,60}(?:not found|corrupt|invalid)`), "固态硬盘查表文件加载、量化格式不兼容或直接读取（O_DIRECT）初始化失败，请确认 Engram 为 IQ4_NL/Q8_0 格式并检查缓存完整性后重试。"},
	{regexp.MustCompile(`(?i)sha256\s+mismatch|checksum\s+mismatch|corrupt[^\n{};]{0,40}(?:gguf|strata|basalt)|truncated\s+file|权重下载完成后校验失败`), "推理引擎预编译包或模型权重校验失败（疑似下载中断损坏），请重置节点清理缓存后重新部署。"},
	// 通用缺包报错优先级低于精确依赖冲突/Python版本/架构规则，防止尾部通用 pip 报错遮蔽上游精确根因。
	{regexp.MustCompile(`(?i)no matching distribution found`), "引擎依赖安装或导入失败。"},
}

// 下载中断或清理阶段的进程退出经常跟在具体根因之后，只用作次级证据。
var secondaryFailureRules = []struct {
	pattern *regexp.Regexp
	reason  string
}{
	{regexp.MustCompile(`(?i)readtimeouterror|connecttimeouterror|connectionreseterror|failed to establish a new connection|权重下载异常退出`), "网络连接中断或下载超时。"},
	{regexp.MustCompile(`(?i)\bkilled\b|exit\s+(?:code|status)\s*[:=]?\s*137\b|\bsigkill\b`), "进程被强制终止，原因待核实。"},
}

func classifyDeploymentFailure(p LiveProbeParsed) (string, bool) {
	if p.HTTPCode == 200 {
		// 已响应但模型身份不一致，不能用另一个服务的日志推断失败原因。
		return "模型不匹配，端口返回的模型与部署目标不一致。", true
	}
	// 优先基于截断前的完整脱敏日志归因，避免长日志场景下先截 20 行导致根因丢失。
	scanLogs := p.rawLogs
	if len(scanLogs) == 0 {
		scanLogs = p.Logs
	}
	// 先过滤掉良性 INFO/DEBUG 与参数回显行，再按规则优先级由高到低匹配（同规则内优先命中较晚行），
	// 防止尾部通用报错（如 No matching distribution found）遮蔽前文的精确根因（如 ResolutionImpossible）。
	candidates := make([]string, 0, len(scanLogs))
	for i := len(scanLogs) - 1; i >= 0; i-- {
		line := scanLogs[i]
		trimmed := strings.TrimSpace(line)
		if trimmed == "" ||
			strings.HasPrefix(trimmed, "[自检警告]") || strings.HasPrefix(trimmed, "[自检提示]") ||
			strings.HasPrefix(trimmed, "+ ") || strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "~ ") ||
			benignDiagnosticLine.MatchString(trimmed) ||
			(engineArgsObjectDump.MatchString(trimmed) && !explicitExceptionLine.MatchString(trimmed)) {
			continue
		}
		if kvCapacityError.MatchString(line) {
			return kvFailureSummary(line), true
		}
		if matched := tokenizerFailure.FindString(line); matched != "" {
			// 只归档启动器明确给出的故障阶段，不保留 Pydantic 输入参数或远端地址。
			const summary = "分词器初始化失败。"
			if strings.HasPrefix(matched, "[分词器") {
				for _, reason := range []string{"无法下载兼容分词器", "兼容分词器文件校验失败", "兼容分词器加载失败"} {
					if strings.Contains(line, reason) {
						return summary + reason + "。", true
					}
				}
			}
			return summary + "请核对分词器文件、格式和依赖版本。", true
		}
		candidates = append(candidates, line)
	}
	for _, rule := range probeFailureRules {
		for _, line := range candidates {
			if rule.pattern.MatchString(line) {
				return rule.reason, true
			}
		}
	}
	if summary, ok := classifyStrataExitStatus(candidates); ok {
		return summary, true
	}
	for _, rule := range secondaryFailureRules {
		for _, line := range candidates {
			if rule.pattern.MatchString(line) {
				return rule.reason, true
			}
		}
	}
	return "进程已退出，探针未捕获可确认的具体错误。", false
}

var (
	strataExitStatusRe = regexp.MustCompile(`\[星穹退出\][^\n]*\bstage=([A-Za-z0-9_.-]+)[^\n]*\bexit_code=(-?\d+)[^\n]*\bsignal=([A-Za-z0-9_.-]+)[^\n]*\bcgroup_oom=([A-Za-z0-9_.-]+)[^\n]*\bcgroup_oom_kill=([A-Za-z0-9_.-]+)`)
	strataExitKVRe     = regexp.MustCompile(`\b([a-z0-9_]+)=([A-Za-z0-9_.:-]+)`)
)

func parseStrictNonNegInt(raw string) (int64, bool) {
	if raw == "" {
		return 0, false
	}
	for i := 0; i < len(raw); i++ {
		if raw[i] < '0' || raw[i] > '9' {
			return 0, false
		}
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, false
	}
	return v, true
}

// classifyStrataExitStatus 解析 Strata 监督脚本落盘的退出状态回执：
// 仅在同一 cgroup 作用域可信匹配且本次启动窗口净增 cgroup_oom_kill_delta > 0（且前后计数无回退或矛盾）时报告本窗口新增 cgroup OOM 事件；
// 对旧版无基线回执、历史累计未增加（1->1）、作用域变化、计数非数字或下降等情形，一律如实呈现退出阶段/退出码/信号与累计/未知计数，绝不误判为本次 OOM。
func classifyStrataExitStatus(candidates []string) (string, bool) {
	for _, line := range candidates {
		m := strataExitStatusRe.FindStringSubmatch(line)
		if len(m) != 6 {
			continue
		}
		stage, exitCode, sig, cgOOM, cgKill := m[1], m[2], m[3], m[4], m[5]
		kv := make(map[string]string, 12)
		for _, pair := range strataExitKVRe.FindAllStringSubmatch(line, -1) {
			if len(pair) == 3 {
				kv[pair[1]] = pair[2]
			}
		}
		scopeMatch, hasScope := kv["cgroup_scope_match"]
		killDeltaStr, hasKillDelta := kv["cgroup_oom_kill_delta"]
		killBeforeStr, hasKillBefore := kv["cgroup_oom_kill_before"]

		if hasKillDelta && (!hasScope || scopeMatch == "1") {
			if delta, ok := parseStrictNonNegInt(killDeltaStr); ok && delta > 0 {
				consistent := true
				if hasKillBefore {
					beforeVal, okB := parseStrictNonNegInt(killBeforeStr)
					afterVal, okA := parseStrictNonNegInt(cgKill)
					if !okB || !okA || afterVal < beforeVal || (afterVal-beforeVal) != delta {
						consistent = false
					}
				} else if afterVal, okA := parseStrictNonNegInt(cgKill); !okA || afterVal < delta {
					consistent = false
				}
				if consistent {
					return "本次启动窗口内所在容器 cgroup 新增 OOM 终止事件（阶段=" + stage + "，退出码=" + exitCode + "，信号=" + sig + "，窗口新增 cgroup_oom_kill_delta=" + killDeltaStr + "，累计 cgroup_oom_kill=" + cgKill + "；共享 cgroup 内不排除同容器其他进程触发，请结合脱敏引擎日志确认）。", true
				}
			}
		}
		deltaNote := "未知/无基线"
		if hasScope && scopeMatch != "1" {
			deltaNote = "作用域变化无法比对"
		} else if hasKillDelta {
			if _, ok := parseStrictNonNegInt(killDeltaStr); ok {
				deltaNote = killDeltaStr
			} else {
				deltaNote = "未知(" + killDeltaStr + ")"
			}
		}
		return "Strata 服务在阶段 " + stage + " 异常退出（退出码=" + exitCode + "，信号=" + sig + "，累计 cgroup_oom=" + cgOOM + "，累计 cgroup_oom_kill=" + cgKill + "，窗口新增=" + deltaNote + "，未确认本次 OOM 归因），请查看脱敏引擎与运行日志定位具体原因。", true
	}
	return "", false
}

func deploymentFailureReason(p LiveProbeParsed) string {
	reason, _ := classifyDeploymentFailure(p)
	return reason
}

func sanitizeFailureTailLine(line string) string {
	s := strings.TrimSpace(redactSecrets(line))
	if s == "" || s == "--- 日志末尾 ---" || s == failureLogTailHeading {
		return ""
	}
	s = loopbackAddrRedactor.ReplaceAllString(s, "[本地服务地址]")
	if runes := []rune(s); len(runes) > 300 {
		s = string(runes[:300]) + "..."
	}
	return s
}

// deploymentFailureEvidenceLines 返回用于持久化至 logs_json 与前端展示的失败证据行。
// 命中明确规则时只归档简洁中文摘要；未命中任何规则时保留并脱敏远端启动日志最后最多 20 行真实输出，根治诊断黑洞。
func deploymentFailureEvidenceLines(p LiveProbeParsed) (string, []string) {
	reason, matched := classifyDeploymentFailure(p)
	summary := failurePrefix + reason
	if matched || p.HTTPCode == 200 {
		return reason, []string{summary}
	}
	src := p.rawLogs
	if len(src) == 0 {
		src = p.Logs
	}
	// 优先用 limitProbeLogs 保留远端探针放在「--- 日志末尾 ---」之前的根因异常行，防止被尾部冗长进程退出堆栈切掉。
	trimmedSrc := limitProbeLogs(src)
	cleaned := make([]string, 0, len(trimmedSrc))
	for _, line := range trimmedSrc {
		if c := sanitizeFailureTailLine(line); c != "" {
			cleaned = append(cleaned, c)
		}
	}
	if len(cleaned) == 0 {
		return reason, []string{summary}
	}
	if len(cleaned) > failureLogTailLimit {
		cleaned = cleaned[len(cleaned)-failureLogTailLimit:]
	}
	out := make([]string, 0, len(cleaned)+2)
	out = append(out, summary, failureLogTailHeading)
	out = append(out, cleaned...)
	return reason, out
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
