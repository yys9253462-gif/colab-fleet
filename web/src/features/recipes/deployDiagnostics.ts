// 模型部署日志中文智能排障诊断引擎（覆盖部署失败原因与处理建议，纯前端零依赖）

export type DiagnosisActionKind = "redeploy" | "workbench" | "settings" | "none";

export interface DeploymentDiagnosis {
  code:
    | "kv_capacity"
    | "tokenizer"
    | "model_mismatch"
    | "oom"
    | "hf_auth"
    | "hf_network"
    | "port_conflict"
    | "disk_full"
    | "python_version"
    | "dep_conflict"
    | "dep_missing"
    | "tool_parser"
    | "chat_template"
    | "multimodal_arch_compat"
    | "basalt_arch_compat"
    | "basalt_driver_compat"
    | "basalt_cublas_missing"
    | "basalt_loading_wait"
    | "cuda_arch"
    | "strata_driver_compat"
    | "strata_integrity"
    | "strata_native_spec_contract"
    | "strata_expert_profile_vram"
    | "strata_exit_status"
    | "host_oom"
    | "terminated"
    | "generic_fail";
  title: string;
  summary: string;
  suggestions: string[];
  matchedLine: string;
  /** 失败态保留的远端启动日志末尾真实错误块（完整展示、不截断为单行，支持脱敏后直出与复制） */
  remoteTailLines?: string[];
  actionKind: DiagnosisActionKind;
  actionLabel: string;
}

interface DiagnosisRule {
  code: DeploymentDiagnosis["code"];
  pattern: RegExp;
  errorContext?: RegExp;
  /** 仅限特定引擎触发（如 basalt），防止跨引擎误判 */
  engineScope?: "basalt";
  /** 仅限尚未退出且未就绪的启动加载阶段触发（failed/running 状态严禁触发） */
  loadingOnly?: boolean;
  title: string;
  summary: string;
  suggestions: string[];
  actionKind: DiagnosisActionKind;
  actionLabel: string;
}

export interface DiagnoseLogsOptions {
  /** 部署绑定的真实引擎类型（如 basalt / vllm / llama-server / strata） */
  engineType?: string | null;
}

// 明确非 Basalt 引擎特征：若日志行带有其他引擎前缀或标识，绝不触发 Basalt 专属诊断
const NON_BASALT_ENGINE_LINE_RE =
  /(?:^|[\s[/(\-])(?:llama-server|llama\.cpp|vllm|sglang|strata(?:-[a-z0-9_]+)?|diffusers|comfyui|whisper|uvicorn|gunicorn)(?:[\s:)\]/,-]|$)/i;
// 显式 Basalt 引擎日志特征
const EXPLICIT_BASALT_LINE_RE = /\bbasalt\b|\[Basalt[^\]]*\]/i;
// Basalt 纯能力宣传/正向信息行（无拒绝/失败/不支持语境），绝不能被误判为架构不兼容
const BASALT_CAPABILITY_INFO_RE =
  /\bbasalt\s+supports?\s+(?:nvidia\s+)?(?:blackwell|sm_?12[01])/i;
// Basalt 真实架构拒绝/失败语境（排除纯能力说明）
const BASALT_ARCH_FAILURE_CONTEXT_RE =
  /(?:架构不兼容|不兼容|不支持|拒绝|not\s+supported|unsupported|incompatible|archincompatibleerror|compute\s+capability\s*\d+(?:\.\d+)?\s*<\s*12\.0|requires?\s+(?:nvidia\s+)?(?:blackwell|sm_?12[01]|compute\s+capability)|only\s+supports?\s+(?:nvidia\s+)?(?:blackwell|sm_?12[01])|exit\s+(?:code|status)\s*[:=]?\s*78\b|EX_CONFIG\s*\(?78\)?|退出码\s*[:=]?\s*78\b)/i;
// 显式退出码 78 信号（仅当目标部署引擎为 basalt 或同行含 Basalt 特征且不含他引擎时才归因 Basalt 架构拦截）
const EXIT_CODE_78_RE = /(?:exit\s+(?:code|status)\s*[:=]?\s*78\b|EX_CONFIG\s*\(?78\)?|退出码\s*[:=]?\s*78\b)/i;
// 明确缺失/加载失败的 libcublas.so.13 信号（杜绝把正常 loaded libcublas.so.13 误判为缺库）
const CUBLAS13_MISSING_RE =
  /(?:libcublas(?:Lt)?\.so\.13[^\n{};]{0,80}(?:cannot\s+open|not\s+found|missing|no\s+such\s+file|failed\s+to\s+load|缺失|找不到)|(?:cannot\s+open|error\s+while\s+loading|missing|缺少|找不到)[^\n{};]{0,80}libcublas(?:Lt)?\.so\.13|nvidia-cublas-cu13[^\n{};]{0,60}(?:missing|not\s+found|failed|缺失))/i;
// 明确成功加载动态库的健康日志（例如 llama-server: loaded libcublas.so.13）
const LIB_LOADED_OK_RE = /\b(?:successfully\s+)?loaded\s+lib[a-z0-9_.-]+\.so(?:\.\d+)?/i;

const DIAGNOSIS_RULES: readonly DiagnosisRule[] = [
  {
    code: "model_mismatch",
    pattern: /^\[部署诊断\] 模型不匹配/,
    title: "服务端口返回了其他模型",
    summary: "端口可以访问，但返回的模型标识与本次部署的目标不一致。",
    suggestions: ["核对该显卡上的服务端口和模型标识，确认目标模型使用的端口。"],
    actionKind: "workbench",
    actionLabel: "查看远端工作台"
  },
  {
    code: "oom",
    pattern:
      /(cuda\s+out\s+of\s+memory|torch\.outofmemoryerror|outofmemoryerror|not\s+enough\s+(?:gpu\s+)?memory|kv\s*cache[^,\n{};]{0,100}\b(?:insufficient|no\s+available|cannot\s+allocate)\b|free\s+memory[^,\n{};]{0,100}\bless\s+than\b|hip\s+out\s+of\s+memory|显存不足|显存溢出|可用显存低于引擎配置)/i,
    title: "显卡显存不足（CUDA OOM）",
    summary: "模型权重与上下文缓存合计超出了当前显卡可用显存上限，推理进程启动中断。",
    suggestions: [
      "优先勾选 4bit / GGUF / FP8 更低量化档位，或把上下文长度调降至 8K / 16K 后重新部署。",
      "若同卡已运行其他模型，请勾选「替换旧模型腾出显存」，或前往多区域抢卡获取更大显存显卡。"
    ],
    actionKind: "redeploy",
    actionLabel: "调低量化或换卡重部署"
  },
  {
    code: "disk_full",
    pattern: /(no\s+space\s+left\s+on\s+device|enospc|disk\s+quota\s+exceeded|磁盘空间不足|空间已满)/i,
    title: "承载节点磁盘空间耗尽",
    summary: "下载大型模型权重时单盘可用空间不足，导致写入中断失败。",
    suggestions: [
      "前往「远端工作台」运行「模型缓存与大文件盘点」并清理旧权重缓存（~/.cache/huggingface）。",
      "或改选磁盘占用更小的量化模型版本重新部署。"
    ],
    actionKind: "workbench",
    actionLabel: "去工作台清理磁盘"
  },
  {
    code: "hf_auth",
    pattern:
      /(模型仓库拒绝访问|gatedrepoerror|401\s+client\s+error|403\s+client\s+error|access\s+to\s+model[^,\n{};]{0,100}\brestricted\b|cannot\s+access\s+gated\s+repo|repositorynotfounderror|invalid\s+user\s+token|unauthorized[^,\n{};]{0,80}\bhuggingface\b)/i,
    title: "模型仓库受限或访问令牌无效（401/403）",
    summary: "该模型属于开源社区受限仓库，需要先同意协议并配置有效只读访问令牌（HF Token）。",
    suggestions: [
      "前往「系统设置」填入已获授权的开源模型社区只读访问令牌后重新部署。",
      "或改选无需令牌的同类全开放权重（如 Qwen / DeepSeek / FLUX 社区镜像）。"
    ],
    actionKind: "settings",
    actionLabel: "去系统设置配令牌"
  },
  {
    code: "port_conflict",
    pattern: /(address\s+already\s+in\s+use|eaddrinuse|bind:\s+address\s+already\s+in\s+use|端口已被占用)/i,
    title: "远端推理服务端口冲突",
    summary: "承载节点上的目标推理端口已被旧进程占用，新模型未能成功监听。",
    suggestions: [
      "返回部署向导勾选「替换旧模型（腾出全部显存）」，系统会自动清理旧进程并释放端口。",
      "也可前往「我的在线模型」先下线该卡上正在运行的冲突模型。"
    ],
    actionKind: "redeploy",
    actionLabel: "勾选替换模式重部署"
  },
  {
    code: "basalt_arch_compat",
    engineScope: "basalt",
    pattern:
      /(Basalt[^\n{};]{0,120}(?:架构不兼容|不兼容|不支持|拒绝|not\s+supported|unsupported|incompatible|archincompatibleerror|compute\s+capability\s*\d+(?:\.\d+)?\s*<\s*12\.0|requires?\s+(?:NVIDIA\s+)?(?:Blackwell|sm_?12[01]|compute\s+capability)|only\s+supports?\s+(?:NVIDIA\s+)?(?:Blackwell|sm_?12[01])|exit\s+(?:code|status)\s*[:=]?\s*78\b|EX_CONFIG\s*\(?78\)?|退出码\s*[:=]?\s*78\b)|\[Basalt\s*预检\][^\n{};]{0,120}(?:<\s*12\.0|退出码\s*[:=]?\s*78\b|exit\s+(?:code|status)\s*[:=]?\s*78\b|拒绝|不支持|不兼容)|非\s*(?:SM120|Blackwell)\s*(?:架构)?(?:拒绝|不支持)|(?:requires?|only\s+supports?)\s+(?:NVIDIA\s+)?(?:Blackwell\s+sm_?12[01]|sm_?12[01]|compute\s+capability\s*(?:>=?\s*)?12\.0)|exit\s+(?:code|status)\s*[:=]?\s*78\b|EX_CONFIG\s*\(?78\)?|退出码\s*[:=]?\s*78\b)/i,
    errorContext: BASALT_ARCH_FAILURE_CONTEXT_RE,
    title: "显卡架构不兼容 Basalt（仅支持 Blackwell sm_120）",
    summary: "Basalt 推理引擎严格依赖 NVIDIA Blackwell 架构（sm_120 / 算力 ≥ 12.0），当前显卡架构不满足门槛，已按退出码 78 拒绝启动且不可强制覆盖。",
    suggestions: [
      "请更换 G4-Blackwell-96GB（或具备 sm_120 的自有 Blackwell 显卡）后重新部署。",
      "若当前为 L4 / A100 / H100 显卡，请改选同款千问四代 llama-server（UD v3.5）或 Strata（q4_lite）配方。"
    ],
    actionKind: "redeploy",
    actionLabel: "换 G4 显卡或改选引擎"
  },
  {
    code: "basalt_driver_compat",
    engineScope: "basalt",
    pattern:
      /((?:basalt|cuda\s*13)[^\n{};]{0,80}(?:driver|驱动)[^\n{};]{0,60}(?:580\.95(?:\.05)?|too\s+old|过旧|低于)|(?:nvidia\s+)?(?:driver|驱动)[^\n{};]{0,60}(?:below|低于|<)\s*580\.95(?:\.05)?|requires?\s+(?:nvidia\s+)?driver\s*(?:>=?\s*)?580\.95\.05)/i,
    title: "显卡驱动版本低于 Basalt 最低要求（需 ≥ 580.95.05）",
    summary: "Basalt v0.12.0 基于 CUDA 13 构建，要求 Linux 显卡驱动版本不低于 580.95.05，当前节点驱动过旧无法拉起引擎。",
    suggestions: [
      "云端协作卡请换用驱动 ≥ 580.95.05 的 G4-Blackwell-96GB 节点重新部署。",
      "自有 Blackwell 主机请升级 NVIDIA Linux 驱动至 580.95.05 及以上版本后重试。"
    ],
    actionKind: "redeploy",
    actionLabel: "更换高驱动 G4 节点"
  },
  {
    code: "basalt_cublas_missing",
    engineScope: "basalt",
    pattern: CUBLAS13_MISSING_RE,
    title: "缺少 CUDA 13 动态库（libcublas.so.13）",
    summary: "Basalt 运行时未找到 CUDA 13 核心矩阵库 libcublas.so.13，动态链接加载失败。",
    suggestions: [
      "点击重新部署触发启动器自动补装 nvidia-cublas-cu13 并将库目录注入 LD_LIBRARY_PATH。",
      "若持续复现，请前往「远端工作台」检查节点 CUDA 13 运行库与磁盘空间状态。"
    ],
    actionKind: "redeploy",
    actionLabel: "补装 CUDA13 库重部署"
  },
  {
    code: "basalt_loading_wait",
    engineScope: "basalt",
    loadingOnly: true,
    pattern:
      /(basalt[^\n{};]{0,80}(?:http\s*503|status[=:\s]*503|503\s+service\s+unavailable|health-loading|loading\s+weights)|(?:http\s*503|status[=:\s]*503|503\s+service\s+unavailable)[^\n{};]{0,80}(?:basalt|health-loading)|\/health[^\n{};]{0,80}(?:http\s*503|status[=:\s]*503|503\s+service\s+unavailable)[^\n{};]{0,80}(?:basalt|health-loading))/i,
    title: "Basalt 权重加载阶段等待（HTTP 503 属正常探针响应）",
    summary: "Basalt 在加载 32~58 GiB 权重包及初始化 PLE 与 DFlash2 期间会主动对 /health 返回 HTTP 503，加载完毕后自动转为 HTTP 200 就绪。",
    suggestions: [
      "NVFP4（32.02 GiB）通常需 1~3 分钟、MXFP8（57.62 GiB）需 2~5 分钟完成加载，请稍候刷新状态。",
      "若超过 10 分钟仍停留在 503，请前往「远端工作台」排查磁盘读取速度或主机内存占用。"
    ],
    actionKind: "workbench",
    actionLabel: "查看加载日志进度"
  },
  {
    code: "cuda_arch",
    pattern:
      /(显卡架构或驱动不兼容|\b(?:unsupported|insufficient|requires?)\b[^,\n{};]{0,80}\bcompute\s+capability\b|\bcompute\s+capability\b[^,\n{};]{0,80}\b(?:not\s+supported|too\s+low|insufficient)\b|fp8\s+is\s+not\s+supported|requires?\s+sm_?(?:80|86|89|90|100)|cuda\s+driver\s+version\s+is\s+insufficient|no\s+kernel\s+image\s+is\s+available|flash_?attn[^,\n{};]{0,60}\bnot\s+supported\b|bfloat16\s+is\s+only\s+supported\s+on\s+gpus)/i,
    title: "显卡计算架构与当前精度不兼容",
    summary: "所选精度（如原生 FP8 / BF16 / FlashAttention）需要较新的 L4 / A100 / G4 架构显卡支持。",
    suggestions: [
      "若当前为老款 T4 显卡，请改选 GGUF / AWQ / FP16 等兼容量化档位重新部署。",
      "或更换 L4（24G）/ A100（40G/80G）/ G4（96G）显卡运行原生高精度权重。"
    ],
    actionKind: "redeploy",
    actionLabel: "改量化或换高阶卡"
  },
  {
    code: "hf_network",
    pattern:
      /(readtimeouterror|connecttimeouterror|connectionreseterror|maxretryerror|localentrynotfounderror|temporary\s+failure\s+in\s+name\s+resolution|failed\s+to\s+establish\s+a\s+new\s+connection|chunkedencodingerror|sslerror.*huggingface|下载超时)/i,
    title: "模型权重拉取网络超时或中断",
    summary: "远端节点访问开源模型站下载分片时发生网络抖动或连接超时。",
    suggestions: [
      "点击重新部署即可断点续传已缓存的权重分片，通常二次启动会显著加快。",
      "若持续超时，可在远端工作台运行「模型社区下载测速」确认节点外网连通性。"
    ],
    actionKind: "redeploy",
    actionLabel: "断点续传重新部署"
  },
  {
    code: "python_version",
    pattern:
      /(Python\s*版本与推理引擎要求不兼容|requires\s+a\s+different\s+python:\s*[^\n]+|unsupported\s+python\s+version)/i,
    title: "节点 Python 版本与推理引擎要求不兼容",
    summary: "承载节点默认 Python 版本超出该推理引擎允许的版本区间，需使用面板内置隔离虚拟环境。",
    suggestions: [
      "请升级面板至最新版本（已内置按引擎自动创建 Python 3.11/3.12 隔离环境）后直接点击重新部署。",
      "若旧隔离环境残缺，可先前往「远端工作台」清理 /opt/nexus-envs/ 对应目录后重试。"
    ],
    actionKind: "redeploy",
    actionLabel: "使用兼容隔离环境重部署"
  },
  {
    code: "dep_conflict",
    pattern:
      /(推理引擎\s*Python\s*依赖版本存在冲突|resolutionimpossible|dealing-with-dependency-conflicts|no\s+solution\s+found\s+when\s+resolving\s+dependencies|conflicting\s+dependencies)/i,
    title: "推理引擎依赖版本冲突（依赖解析失败）",
    summary: "部分音频或推理依赖包之间存在版本范围冲突（如 protobuf 等基础库版本锁冲突），导致隔离环境安装中断。",
    suggestions: [
      "请确认面板已升级到最新版本（已内置 uv 依赖覆写与防冲突隔离安装流程），然后直接点击重新部署。",
      "若仍复现，可前往「远端工作台」清理对应隔离环境目录（/opt/nexus-envs/）后重新拉起。"
    ],
    actionKind: "redeploy",
    actionLabel: "重新部署修复依赖"
  },
  {
    code: "dep_missing",
    pattern: /(引擎依赖安装或导入失败|\b(?:modulenotfounderror|importerror)\s*:|no\s+module\s+named|\bpip3?\s+(?:install(?:ation)?\s+)?(?:failed|error)\b|command\s+not\s+found[^,\n{};]{0,80}\b(?:vllm|sglang|llama)\b)/i,
    title: "推理引擎依赖缺失或安装中断",
    summary: "承载节点初始化阶段部分 Python 依赖包或推理引擎未能安装完整。",
    suggestions: [
      "通常是临时网络波动引起，返回向导再次触发部署可自动补装依赖。",
      "若多次复现，可前往「远端工作台」运行「核对核心推理依赖版本一览」排查环境。"
    ],
    actionKind: "redeploy",
    actionLabel: "补装依赖重新部署"
  },
  {
    code: "tool_parser",
    pattern:
      /(工具或思考解析器参数与当前推理引擎版本不兼容|invalid\s+choice[^,\n{};]{0,80}(?:tool-call-parser|reasoning-parser)|(?:tool-call-parser|reasoning-parser)[^,\n{};]{0,80}invalid\s+choice|\b(?:tool[_ -]?call[_ -]?parser|reasoning[_ -]?parser)\b[^,\n{};]{0,80}\b(?:not\s+registered|not\s+found|unsupported|invalid)\b|\b(?:invalid|unsupported|unknown)\s+(?:tool[_ -]?call[_ -]?parser|reasoning[_ -]?parser)\b|unrecognized\s+arguments:[^,\n{};]{0,120}(?:--enable-auto-tool-choice|--tool-call-parser|--reasoning-parser|--jinja))/i,
    title: "工具或思考解析器参数与当前引擎不兼容",
    summary: "启动命令指定的工具调用解析器或思考解析器未被当前推理引擎版本识别，引擎无法完成启动。",
    suggestions: [
      "优先使用平台托管配方自动探测已注册解析器，或在自定义配方工作流中将 tool_call_parser 调整为当前引擎支持的解析器（如 hermes）。",
      "若仅需纯文本对话，可在自定义工作流中设置 tool_call_parser 为 none 后重新部署。"
    ],
    actionKind: "redeploy",
    actionLabel: "调整解析器并重部署"
  },
  {
    code: "chat_template",
    pattern:
      /(聊天模板或\s*Jinja\s*工具调用配置异常|requires\s+--jinja|failed\s+to\s+parse\s+chat\s+template|error\s+rendering\s+chat\s+template|\bchat[_ ]template\b[^,\n{};]{0,80}\b(?:does\s+not\s+support|not\s+supported|invalid|syntax\s+error)\b)/i,
    title: "聊天模板或 Jinja 工具调用配置异常",
    summary: "推理引擎未能正常解析该模型的 Jinja 对话模板，或当前自定义命令未启用 --jinja。",
    suggestions: [
      "若使用了自定义 llama-server 启动命令，请确保包含 --jinja 参数；或清空自定义命令回退至平台托管脚本。",
      "若为社区二次量化 GGUF 模型内嵌模板损坏，可在高级工作流配置中指定兼容的 chat_template 后重部署。"
    ],
    actionKind: "redeploy",
    actionLabel: "核对模板并重部署"
  },
  {
    code: "multimodal_arch_compat",
    pattern: /(_get_num_multimodal_tokens|qwen4vlprocessor|qwen4moeforconditionalgeneration)/i,
    errorContext: /\b(?:has no attribute|not implemented|not supported|unsupported|not registered|does not (?:support|recognize)|unrecognized|cannot import)\b/i,
    title: "多模态新架构与旧版推理后端不兼容（千问四代 / 视觉语言架构）",
    summary: "当前节点安装的稳定版推理后端尚未原生收录该新架构，回退到通用加载层时触发多模态处理器方法缺失。",
    suggestions: [
      "新版启动脚本已内置夜间版轮子直链强装与架构自愈逻辑，请点击重新部署以拉取原生支持该架构的最新夜间后端。",
      "若因外部镜像延迟仍未生效，可在「远端工作台」检查 vllm 与 transformers 版本后再次重试。"
    ],
    actionKind: "redeploy",
    actionLabel: "切换夜间引擎自愈重部署"
  },
  {
    code: "strata_driver_compat",
    pattern:
      /(节点显卡驱动过旧或系统运行库.*strata|too\s+old\s+for\s+strata|glibc_2\.\d+\s+not\s+found|\bglibc_2\.\d+|driver[^\n{};]{0,60}(?:too\s+old|below\s*580|version[^\n{};]{0,30}580)|libcudart\.so[^\n{};]{0,60}not\s+found)/i,
    title: "节点驱动或系统运行库过旧（不兼容 Strata）",
    summary: "当前节点的 NVIDIA 显卡驱动或系统基础运行库（GLIBC）版本低于 Strata 预编译引擎的最低要求。",
    suggestions: [
      "云端协作卡请换用驱动较新的 L4 / A100 / G4 节点重新部署。",
      "自有主机请升级 NVIDIA 驱动至支持 CUDA 12/13 的新版本并确认系统 GLIBC 满足运行要求。"
    ],
    actionKind: "redeploy",
    actionLabel: "更换兼容节点重部署"
  },
  {
    code: "strata_integrity",
    pattern:
      /(固态硬盘查表文件加载(?:、量化格式不兼容)?或直接读取|Strata\s*二进制包或模型权重校验失败|o_direct|direct\s*i\/?o[^\n{};]{0,60}failed|invalid\s+argument[^\n{};]{0,60}pread|engram[^\n{};]{0,60}(?:not\s+found|failed|corrupt)|unsupported\s+engram\.embed\.weight\s+dtype|lut[^\n{};]{0,60}(?:not\s+found|corrupt|invalid)|sha256\s+mismatch|checksum\s+mismatch|corrupt[^\n{};]{0,40}(?:gguf|strata)|truncated\s+file|权重下载完成后校验失败)/i,
    title: "Strata 查表文件或权重校验损坏",
    summary: "外置查表文件（LUT/Engram）读取失败，或预编译引擎包/模型权重 SHA-256 校验未通过（疑似下载中断或磁盘直读不兼容）。",
    suggestions: [
      "前往「远端工作台」清理残缺缓存或重置显卡后重新部署，完整重新拉取权重与查表。",
      "若在特殊网络文件系统上持续触发 O_DIRECT 直读失败，请换用本地 NVMe/SSD 磁盘节点。"
    ],
    actionKind: "workbench",
    actionLabel: "去工作台清理缓存"
  },
  {
    code: "host_oom",
    pattern:
      /(主机系统内存不足或专家内存映射失败|系统内存不足，进程被系统终止|oomkilled|out of memory: killed process|no\s+host\s+memory|insufficient\s+host\s+memory|out\s+of\s+host\s+ram|cannot\s+allocate\s+memory|std::bad_alloc|mmap[^\n{};]{0,60}failed|failed\s+to\s+mmap|mlock[^\n{};]{0,60}failed)/i,
    title: "宿主机系统内存不足",
    summary: "宿主机可用系统内存不足以装载模型专家池或权重映射，触发内存分配失败或被系统终止。",
    suggestions: [
      "若部署 Strata 混合分层模型，请在部署向导将「低内存专家映射模式（low_ram_mode）」切换为 on，或更换更大内存的云卡（A100/G4/大内存自有主机）。",
      "也可改选体积更小的 4bit 量化或 GGUF 版本，或先下线同节点上的旧模型释放系统内存后重部署。"
    ],
    actionKind: "redeploy",
    actionLabel: "切低内存或换大内存卡"
  },
  {
    code: "strata_native_spec_contract",
    pattern:
      /(is\s+a\s+native\s*\(iq\)\s*pack|needs\s+--native[^\n{};]{0,120}--spec|Strata\s+native\s*(?:IQ\s*)?索引包[^\n{};]{0,120}--spec)/i,
    title: "Strata native 索引包参数不满足引擎契约",
    summary: "Strata native IQ 索引包（q4_lite / qwen38）受底层引擎硬约束必须启用 --spec >= 2 与合法 --prefill，不能关闭投机解码。",
    suggestions: [
      "请重新部署并将「投机解码模式（spec_mode）」保持为 auto 或 mtp，勿设为 off。",
      "若需复核完整启动参数，请展开下方脱敏引擎与运行日志尾行。"
    ],
    actionKind: "redeploy",
    actionLabel: "改选 auto/mtp 重部署"
  },
  {
    code: "strata_expert_profile_vram",
    pattern: /(needs\s+the\s+profile-filled\s+vram\s+expert\s+tier|no\s+vram\s+is\s+left\s+for\s+the\s+expert\s+cache)/i,
    title: "Strata 缺少专家轮廓表或显存不足建热池",
    summary: "Strata 引擎未能加载 --expert-profile 轮廓表，或剩余显存不足以分配 GPU 专家缓存池。",
    suggestions: [
      "请先清理同卡占用的其他模型，确保 Strata 整卡独占运行。",
      "也可调低上下文窗口（如 32K）或改选更小量化档位后重新部署。"
    ],
    actionKind: "redeploy",
    actionLabel: "调整配置重部署"
  },
  {
    code: "strata_exit_status",
    pattern: /(\[星穹退出\]|Strata\s+服务在阶段\s+[A-Za-z0-9_.-]+\s+异常退出)/i,
    title: "Strata 服务进程异常退出",
    summary: "已捕获 Strata 服务真实退出阶段、退出码与 cgroup 内存统计，未出现明确 OOM 击杀记录时不会武断归因内存不足。",
    suggestions: [
      "请查看下方同步归档的「引擎日志末尾」与「运行日志末尾」定位精准报错行。",
      "如 cgroup_oom_kill > 0 则属于宿主机内存不足，请开启 low_ram_mode=on 或换更大内存卡。"
    ],
    actionKind: "workbench",
    actionLabel: "查看远端日志与工作台"
  },
  {
    code: "terminated",
    pattern: /进程被强制终止|\bkilled\b|exit\s+(?:code|status)\s*[:=]?\s*137\b|\bsigkill\b/i,
    title: "模型进程被强制终止",
    summary: "日志只确认了进程被终止，无法据此判断是否内存不足。",
    suggestions: ["查看同一时段的系统内存记录和显卡会话状态，确认是否有资源回收或人工停止。"],
    actionKind: "workbench",
    actionLabel: "查看远端工作台"
  }
];

// uv 用带符号的包名和版本记录安装、升级与卸载，包名或来源 URL 也可能含有 error 等字样。
const PACKAGE_CHANGE = /^\s*[+~-]\s+[\w.-]+(?:==\S+|\s+@\s+\S+)/;
const PYTHON_STACK_FRAME = /\bFile "[^"]+", line \d+(?:, in .*)?\s*$/;
const NON_BLOCKING_PREFLIGHT = /\[自检警告\].*不阻塞启动|\[自检提示\].*按默认启动/;
// 引擎常规 INFO/DEBUG 日志、启动参数字典回显（如 vLLM startup.py 的 non-default args: {...}）
// 以及平台托管脚本的正向阶段播报绝不构成报错，必须前置排除杜绝误报。
const INFO_OR_DEBUG_LOG = /^\s*(?:\([^)]+\)\s+)?(?:INFO|DEBUG)(?::|\s|$)|^\s*\[(?:INFO|DEBUG)\]|^\s*\d{4}-\d{2}-\d{2}[ T]\d{2}:\d{2}:\d{2}(?:[.,]\d+)?\s+(?:\|\s*)?(?:INFO|DEBUG)\b/;
const STARTUP_CONFIG_DUMP = /\bnon-default args:\s*\{|^\s*\[(?:自检通过|分词器检查通过|解析器探测|阶段\s*\d+\/\d+|Strata\s*(?:配置|下载|启动|预检)|Basalt\s*(?:配置|下载|启动|预检通过))\]|^\s*\+\s*(?:exec\s+)?(?:vllm|python3?|llama-server|sglang|strata(?:-[a-z0-9_]+)?|basalt)\b|^\s*exec\s+(?:[^ \t]+\/)?(?:strata(?:-[a-z0-9_]+)?|basalt)\b|^\s*(?:Collecting|Using cached|Downloading|Successfully installed|Requirement already satisfied)\b/;
// 仅明确属于 Basalt / Strata 的真实阻断信号才可绕过常规 INFO/DEBUG 过滤，严禁裸 78 或正常 libcublas 加载绕过
const BASALT_CRITICAL_SIGNAL =
  /(?:\[Basalt\s*预检\][^\n{};]{0,120}(?:<\s*12\.0|78\b|拒绝|不支持)|basalt[^\n{};]{0,100}(?:exit\s+(?:code|status)\s*[:=]?\s*78\b|EX_CONFIG\s*\(?78\)?|退出码\s*[:=]?\s*78\b)|libcublas(?:Lt)?\.so\.13[^\n{};]{0,80}(?:cannot\s+open|not\s+found|missing|no\s+such\s+file|缺失|找不到)|(?:cannot\s+open|error\s+while\s+loading|missing|缺少|找不到)[^\n{};]{0,80}libcublas(?:Lt)?\.so\.13|(?:below|低于|<)\s*580\.95(?:\.05)?|health-loading[^\n{};]{0,60}503|HTTP\s*503[^\n{};]{0,60}basalt|basalt[^\n{};]{0,60}503|\[星穹退出\]|\[Strata 配置错误\]|is\s+a\s+native\s*\(iq\)\s*pack|needs\s+the\s+profile-filled\s+vram\s+expert\s+tier)/i;
const ENGINE_ARGS_OBJECT_DUMP = /\b(?:VllmConfig|EngineArgs|AsyncEngineArgs|ModelConfig|CacheConfig|SchedulerConfig|Namespace)\s*\(/;
const EXPLICIT_EXCEPTION_PREFIX = /(?:^|\s|\[)(?:ERROR|FATAL|CRITICAL)(?:\s|[:\]]|$)|\b[\w.]+(?:Error|Exception)\s*:/;
const HEALTHY_ENGINE_PROGRESS = /^\s*(?:\([^)]+\)\s+)?INFO\b.*(?:\[(?:vllm|kernel|model_runner|gpu_model_runner|weight_utils|core|engine|multiproc_executor|worker|loader|api_server|launcher|startup)\.py:\d+\]|Loading\s+(?:model|weights|checkpoint)|Model\s+loading\s+took|Capturing\s+CUDA|Application\s+startup\s+complete|Uvicorn\s+running|Started\s+server\s+process)|^\s*\[(?:阶段\s*[234]\/4|自检通过|(?:Strata|Basalt)\s*(?:配置|下载|启动|就绪))\]|正在启动\s+(?:vLLM|SGLang|llama-server|Strata|Basalt|strata(?:-[a-z0-9_]+)?|basalt)|(?:strata(?:-[a-z0-9_]+)?|basalt)[^\n]{0,80}(?:listening\s+on|ready|loaded\s+model|server\s+started|health\s*200)/i;
const TOKENIZER_PREFLIGHT = /\[分词器(?:预检|检查)失败\]|^\[部署诊断\] 分词器初始化失败/;
const TOKENIZER_ROOT = /(?:couldn['’]t|could not|cannot) instantiate the backend tokenizer/i;
const TOKENIZER_CONVERSION = /you need to have sentencepiece or tiktoken installed to convert/i;

function isBenignDiagnosticLine(line: string): boolean {
  const trimmed = String(line || "").trim();
  if (!trimmed) return true;
  if (trimmed.startsWith("[部署诊断]") || TOKENIZER_PREFLIGHT.test(trimmed) || BASALT_CRITICAL_SIGNAL.test(trimmed)) {
    return false;
  }
  if (
    PACKAGE_CHANGE.test(trimmed) ||
    PYTHON_STACK_FRAME.test(trimmed) ||
    NON_BLOCKING_PREFLIGHT.test(trimmed) ||
    INFO_OR_DEBUG_LOG.test(trimmed) ||
    STARTUP_CONFIG_DUMP.test(trimmed)
  ) {
    return true;
  }
  return ENGINE_ARGS_OBJECT_DUMP.test(trimmed) && !EXPLICIT_EXCEPTION_PREFIX.test(trimmed);
}

function hasHealthyProgressAfter(lines: readonly string[], matchedIndex: number): boolean {
  for (let j = matchedIndex + 1; j < lines.length; j += 1) {
    const next = String(lines[j] || "").trim();
    if (next && HEALTHY_ENGINE_PROGRESS.test(next)) {
      return true;
    }
  }
  return false;
}

function isErrorMessage(line: string): boolean {
  if (isBenignDiagnosticLine(line)) return false;
  return TOKENIZER_PREFLIGHT.test(line) || TOKENIZER_ROOT.test(line) ||
    /(?:^|\s|\[)(?:ERROR|FATAL)(?:\s|[:\]]|$)/.test(line) ||
    /\b(?:[\w.]+(?:Error|Exception)\s*:|traceback\s*\(|(?:error|fatal|exception)\s*[:\]]|failed\s+to\b|(?:startup|install(?:ation)?|command|worker|process)\s+failed\b)/i.test(line);
}

// vLLM 可能只给出转换库提示。仅在预检明确报告时区分下载、校验和加载失败。
function tokenizerDiagnosis(lines: readonly string[]): DeploymentDiagnosis | null {
  const last = [...lines].reverse();
  const preflight = last.find(line => TOKENIZER_PREFLIGHT.test(line));
  const cause = last.find(line => TOKENIZER_ROOT.test(line))?.match(TOKENIZER_ROOT)?.[0];
  if (!preflight && !cause && !last.some(line => TOKENIZER_CONVERSION.test(line))) return null;

  const result: DeploymentDiagnosis = {
    code: "tokenizer",
    title: "分词器初始化失败",
    summary: "引擎无法加载当前模型的分词器。仅凭转换提示无法确定是否缺少依赖。",
    suggestions: ["核对模型仓库的分词器文件、格式和依赖版本，再使用最新配方重新部署。"],
    // 不展示同一行中可能包含的命令、仓库地址或异常参数。
    matchedLine: cause || "",
    actionKind: "redeploy",
    actionLabel: "核对配方并重新部署"
  };
  if (preflight?.includes("无法下载兼容分词器")) {
    result.title = "兼容分词器下载失败";
    result.summary = "节点未能从模型仓库下载兼容分词器。";
    result.suggestions = ["检查节点到模型仓库的网络连接和读取权限，再重新部署。"];
  } else if (preflight?.includes("兼容分词器文件校验失败")) {
    result.title = "兼容分词器文件校验失败";
    result.summary = "获取的分词器文件未通过校验，已停止启动。";
    result.suggestions = ["核对模型仓库和镜像来源，使用配方指定的文件重新部署。"];
  } else if (preflight?.includes("兼容分词器加载失败")) {
    result.title = "兼容分词器加载失败";
    result.summary = "当前推理环境无法加载兼容分词器文件。";
    result.suggestions = ["核对节点上的 vLLM、Transformers 和 tokenizers 版本是否匹配。"];
  }
  return result;
}

type ContextPresets = readonly { value: number; label: string }[];

// 兼容实时 vLLM 日志和后端归档的中文摘要。只展示当前报错中明确出现的数值。
function kvCapacityDiagnosis(line: string, presets: ContextPresets): DeploymentDiagnosis | null {
  if (!/^\[部署诊断\] KV 缓存不足|GiB\s+(?:of\s+)?KV cache is needed|larger than the maximum number of tokens that can be stored in KV cache|no available memory for the cache blocks|not enough KV cache memory/i.test(line)) {
    return null;
  }
  const requested = /(?:max(?:imum)? (?:seq|model) len(?:gth)?\s*\(|请求\s*)(\d{1,9})\b/i.exec(line)?.[1];
  const required = /\b(\d{1,5}(?:\.\d{1,6})?)\s*GiB\s+(?:of\s+)?KV cache is needed/i.exec(line)?.[1]
    ?? /需\s*(\d{1,5}(?:\.\d{1,6})?)\s*GiB/.exec(line)?.[1];
  const available = /(?:available KV cache memory\s*\(|可用\s*)(\d{1,5}(?:\.\d{1,6})?)\s*GiB/i.exec(line)?.[1];
  const maximum = /(?:estimated maximum model length is\s+|maximum number of tokens that can be stored in KV cache\s*\(|预计上限\s*)(\d{1,9})\b/i.exec(line)?.[1];
  const details = [
    requested && `请求 ${requested} 个词元`,
    required && `缓存需要 ${required} GiB`,
    available && `实际可用 ${available} GiB`,
    maximum && `引擎预计上限为 ${maximum} 个词元`
  ].filter(Boolean);
  const preset = maximum && [...presets].reverse().find(p =>
    p.value < Number(maximum) && (!requested || p.value < Number(requested)));
  return {
    code: "kv_capacity",
    title: "上下文过长，KV 缓存不足",
    summary: details.length ? details.join("，") + "。" : "当前可用显存无法为所选上下文分配足够的 KV 缓存。",
    suggestions: [
      preset
        ? `重新部署时先把上下文调低至 ${preset.label}（${preset.value} 个词元），为显存波动留出余量。`
        : "重新部署时调低上下文长度，或选择可用显存更多的显卡。"
    ],
    matchedLine: "",
    actionKind: "redeploy",
    actionLabel: "调整上下文"
  };
}

const REMOTE_TAIL_SEPARATOR_RE = /^---\s*(?:远端启动日志末尾(?:（已脱敏）)?|日志末尾)\s*---$/;

/** 从部署日志中提取远端启动失败的真实错误尾行（优先消费后端 SE-OPS-08 追加的脱敏日志末尾块，兼容传统探针分隔线；仅在明确带分隔块或显式 fallback 时提取，防止将分词器预检等受限原文泄漏到诊断对象）。 */
export function extractFailureLogTail(logs?: readonly string[] | null, maxLines = 25, allowFallback = false): string[] {
  if (!Array.isArray(logs) || logs.length === 0) return [];
  const normalized = logs.map((line) => String(line ?? ""));
  let sepIdx = -1;
  for (let i = normalized.length - 1; i >= 0; i -= 1) {
    if (REMOTE_TAIL_SEPARATOR_RE.test(normalized[i].trim())) {
      sepIdx = i;
      break;
    }
  }
  if (sepIdx >= 0) {
    return normalized
      .slice(sepIdx + 1)
      .map((line) => line.trimEnd())
      .filter((line) => line.trim().length > 0)
      .slice(-maxLines);
  }
  if (!allowFallback) return [];
  let diagIdx = -1;
  for (let i = normalized.length - 1; i >= 0; i -= 1) {
    if (normalized[i].trim().startsWith("[部署诊断]")) {
      diagIdx = i;
      break;
    }
  }
  if (diagIdx >= 0) {
    const afterDiag = normalized
      .slice(diagIdx + 1)
      .map((line) => line.trimEnd())
      .filter((line) => {
        const t = line.trim();
        return t.length > 0 && !t.includes("远端启动脚本下发成功") && !PACKAGE_CHANGE.test(t);
      });
    if (afterDiag.length > 0) return afterDiag.slice(-maxLines);
  }
  const meaningful = normalized
    .map((line) => line.trimEnd())
    .filter((line) => {
      const t = line.trim();
      return (
        t.length > 0 &&
        !t.startsWith("[部署诊断]") &&
        !t.includes("远端启动脚本下发成功") &&
        !PACKAGE_CHANGE.test(t)
      );
    });
  return meaningful.slice(-Math.min(maxLines, 20));
}

function isBasaltRuleAllowedForLine(
  rule: DiagnosisRule,
  line: string,
  engineScope: "basalt" | "other" | "unknown",
  hasExplicitBasaltContext: boolean
): boolean {
  if (rule.engineScope !== "basalt") return true;
  // 部署已明确绑定其他引擎（llama-server / vLLM / Strata 等）时，绝对禁止触发 Basalt 专属诊断
  if (engineScope === "other") return false;
  // 即使未传 engineType，日志行自身已明确标注非 Basalt 引擎或正常加载动态库时也绝不误判为 Basalt 故障
  if (NON_BASALT_ENGINE_LINE_RE.test(line)) return false;
  if (LIB_LOADED_OK_RE.test(line)) return false;
  if (rule.code === "basalt_arch_compat") {
    // 排除纯能力说明句（如 "Basalt supports Blackwell"）
    if (BASALT_CAPABILITY_INFO_RE.test(line) && !BASALT_ARCH_FAILURE_CONTEXT_RE.test(line)) {
      return false;
    }
    // 通用退出码 78 仅在明确 Basalt 引擎或 Basalt 语境下归因 Basalt 架构拒绝
    if (EXIT_CODE_78_RE.test(line) && engineScope !== "basalt" && !EXPLICIT_BASALT_LINE_RE.test(line) && !hasExplicitBasaltContext) {
      return false;
    }
  }
  if (rule.code === "basalt_loading_wait") {
    // 未显式指定 basalt 引擎时，503 等待行必须显式带有 basalt / health-loading 专属特征
    if (engineScope !== "basalt" && !EXPLICIT_BASALT_LINE_RE.test(line) && !/health-loading/i.test(line)) {
      return false;
    }
  }
  return true;
}

/** 从远端启动和运行日志尾部识别已知故障。 */
export function diagnoseDeploymentLogs(
  logs?: string[] | null,
  status?: string,
  presets: ContextPresets = [],
  options?: DiagnoseLogsOptions
): DeploymentDiagnosis | null {
  const rawLines = Array.isArray(logs) ? logs.slice(-120) : [];
  const lowerStatus = (status || "").trim().toLowerCase();
  const statusFailed = lowerStatus === "failed" || lowerStatus === "error";
  const statusHealthyOrEnded =
    lowerStatus === "running" ||
    lowerStatus === "ready" ||
    lowerStatus === "deployed" ||
    lowerStatus === "stopped";
  const normalizedEngine = (options?.engineType || "").trim().toLowerCase();
  const engineScope: "basalt" | "other" | "unknown" = !normalizedEngine
    ? "unknown"
    : normalizedEngine.includes("basalt")
    ? "basalt"
    : "other";
  const hasExplicitBasaltContext =
    engineScope === "basalt" ||
    rawLines.some(
      (line) => EXPLICIT_BASALT_LINE_RE.test(String(line || "")) && !NON_BASALT_ENGINE_LINE_RE.test(String(line || ""))
    );

  const explicitTailLines = statusFailed ? extractFailureLogTail(rawLines, 25, false) : [];
  const withTail = (diag: DeploymentDiagnosis, lines = explicitTailLines): DeploymentDiagnosis =>
    lines.length > 0 ? { ...diag, remoteTailLines: lines } : diag;
  const candidateEntries = rawLines
    .map((line, index) => ({ line: String(line || ""), index }))
    .filter(({ line }) => !isBenignDiagnosticLine(line));
  const safeLines = candidateEntries.map((entry) => entry.line);

  // 引擎末尾的通用退出信息不能覆盖具体的缓存需求。
  for (let i = candidateEntries.length - 1; i >= 0; i--) {
    const entry = candidateEntries[i];
    if (!statusFailed && hasHealthyProgressAfter(rawLines, entry.index)) continue;
    const capacity = kvCapacityDiagnosis(entry.line, presets);
    if (capacity) return withTail(capacity);
  }
  const tokenizer = tokenizerDiagnosis(safeLines);
  let deferredTokenizer: DeploymentDiagnosis | null = null;
  if (tokenizer) {
    const latestTokIdx = [...candidateEntries].reverse().find(({ line }) =>
      TOKENIZER_PREFLIGHT.test(line) || TOKENIZER_ROOT.test(line) || TOKENIZER_CONVERSION.test(line)
    )?.index ?? -1;
    const recoveredLater = latestTokIdx >= 0 && hasHealthyProgressAfter(rawLines, latestTokIdx);
    if (!recoveredLater) {
      return withTail(tokenizer);
    }
    if (statusFailed) {
      // 失败态下若早期分词器告警之后已有健康进展，优先扫描后续致命规则，避免遮蔽显存不足/磁盘满/依赖冲突等真实死因
      deferredTokenizer = tokenizer;
    }
  }

  // 失败态优先诊断“最近一次健康推进之后”的新致命错误，防止早期已恢复/陈旧日志抢先遮蔽真实死因；
  // 若最近健康推进之后无已知规则命中，再回退全量日志匹配。
  let lastHealthyIdx = -1;
  for (let i = rawLines.length - 1; i >= 0; i -= 1) {
    if (HEALTHY_ENGINE_PROGRESS.test(String(rawLines[i] || "").trim())) {
      lastHealthyIdx = i;
      break;
    }
  }
  const scanPasses: ReadonlyArray<typeof candidateEntries> =
    statusFailed && lastHealthyIdx >= 0
      ? [
          candidateEntries.filter((entry) => entry.index > lastHealthyIdx),
          candidateEntries
        ]
      : [candidateEntries];

  for (const entries of scanPasses) {
    for (const rule of DIAGNOSIS_RULES) {
      // 进程仍存活（未退出）时，绝不把「进程被强制终止」类退出信号误判为当前故障。
      if (!statusFailed && rule.code === "terminated") continue;
      // 加载等待类提示（如 Basalt HTTP 503）仅允许在非失败、非已运行/就绪的启动阶段出现
      if (rule.loadingOnly && (statusFailed || statusHealthyOrEnded)) continue;
      for (let i = entries.length - 1; i >= 0; i -= 1) {
        const entry = entries[i];
        const line = entry.line.trim();
        if (!line) continue;
        if (!statusFailed && hasHealthyProgressAfter(rawLines, entry.index)) continue;
        if (!isBasaltRuleAllowedForLine(rule, line, engineScope, hasExplicitBasaltContext)) continue;
        // 加载等待提示若后方已有明确异常/错误日志，视为陈旧加载提示并失效
        if (rule.loadingOnly) {
          const hasFatalAfter = entries
            .slice(i + 1)
            .some((later) => isErrorMessage(later.line));
          if (hasFatalAfter) continue;
        }
        if (rule.pattern.test(line) && (!rule.errorContext || rule.errorContext.test(line))) {
          return withTail({
            code: rule.code,
            title: rule.title,
            summary: rule.summary,
            suggestions: rule.suggestions,
            matchedLine: line.startsWith("[部署诊断]") ? "" : line.slice(0, 220),
            actionKind: rule.actionKind,
            actionLabel: rule.actionLabel
          });
        }
      }
    }
  }
  if (deferredTokenizer) {
    return withTail(deferredTokenizer);
  }

  if (statusFailed) {
    const lastErrorLine = [...safeLines].reverse().find(isErrorMessage);
    const missingSnapshot = !lastErrorLine && explicitTailLines.length === 0 && safeLines.some(line => line.includes("远端启动脚本下发成功"))
      && !safeLines.some(line => line.startsWith("[部署诊断]"));
    return withTail({
      code: "generic_fail",
      title: missingSnapshot ? "缺少失败时的日志" : "模型启动失败",
      summary: lastErrorLine
        ? "启动日志中有报错，暂时无法确定更具体的原因。"
        : explicitTailLines.length > 0
        ? "进程已退出，下方已保留远端启动日志末尾真实输出，便于直接定位失败原因。"
        : missingSnapshot
        ? "这条记录只保存了部署下发信息，未保存失败时的报错。"
        : "最近的启动日志没有给出具体错误原因。",
      suggestions: [
        "若原显卡仍在线，请在重新部署前到远端工作台查看启动日志。同一端口再次部署可能覆盖旧日志。"
      ],
      matchedLine: lastErrorLine?.trim().slice(0, 220) || "",
      actionKind: "workbench",
      actionLabel: "查看远端工作台"
    });
  }

  return null;
}

/** 统一日志行分级语义着色（供部署向导与在线模型卡片共用） */
export function classifyLogLineTone(line: string): string {
  if (PACKAGE_CHANGE.test(line) || PYTHON_STACK_FRAME.test(line)) return "text-slate-300";
  if (NON_BLOCKING_PREFLIGHT.test(line)) return "text-amber-300";
  const lower = (line || "").toLowerCase();
  if (INFO_OR_DEBUG_LOG.test(line) || STARTUP_CONFIG_DUMP.test(line)) {
    if (/(ready|uvicorn running|listening on|server is listening|started|loaded)/.test(lower)) {
      return "text-emerald-300";
    }
    return "text-slate-300";
  }
  if (isErrorMessage(line) || /\b(oom|oomkilled|out of memory|killed|sigkill|exit code 137|address already in use|no space left)\b/.test(lower)) {
    return "text-rose-300";
  }
  if (/(warn|warning|retry|timeout|slow|401|403)/.test(lower)) {
    return "text-amber-300";
  }
  if (/(ready|uvicorn running|listening on|server is listening|started|loaded)/.test(lower)) {
    return "text-emerald-300";
  }
  return "text-slate-300";
}
