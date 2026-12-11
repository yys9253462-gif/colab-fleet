// 模型部署日志中文智能排障诊断引擎（覆盖 9 类高频失败根因与一键修复建议，纯前端零依赖）

export type DiagnosisActionKind = "redeploy" | "workbench" | "settings" | "none";

export interface DeploymentDiagnosis {
  code:
    | "oom"
    | "hf_auth"
    | "hf_network"
    | "port_conflict"
    | "disk_full"
    | "dep_missing"
    | "multimodal_arch_compat"
    | "cuda_arch"
    | "host_oom"
    | "generic_fail";
  title: string;
  summary: string;
  suggestions: string[];
  matchedLine: string;
  actionKind: DiagnosisActionKind;
  actionLabel: string;
}

interface DiagnosisRule {
  code: DeploymentDiagnosis["code"];
  pattern: RegExp;
  errorContext?: RegExp;
  title: string;
  summary: string;
  suggestions: string[];
  actionKind: DiagnosisActionKind;
  actionLabel: string;
}

const DIAGNOSIS_RULES: readonly DiagnosisRule[] = [
  {
    code: "oom",
    pattern:
      /(cuda\s+out\s+of\s+memory|torch\.outofmemoryerror|outofmemoryerror|not\s+enough\s+(?:gpu\s+)?memory|kv\s*cache.*(?:insufficient|no\s+available|cannot\s+allocate)|free\s+memory.*less\s+than|hip\s+out\s+of\s+memory|显存不足|显存溢出)/i,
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
      /(gatedrepoerror|401\s+client\s+error|403\s+client\s+error|access\s+to\s+model.*restricted|cannot\s+access\s+gated\s+repo|repositorynotfounderror|invalid\s+user\s+token|unauthorized.*huggingface)/i,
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
    code: "cuda_arch",
    pattern:
      /((?:unsupported|insufficient|requires?)[^\n]*compute\s+capability|compute\s+capability[^\n]*(?:not\s+supported|too\s+low|insufficient)|fp8\s+is\s+not\s+supported|requires?\s+sm_?(?:80|86|89|90|100)|cuda\s+driver\s+version\s+is\s+insufficient|no\s+kernel\s+image\s+is\s+available|flash_?attn.*not\s+supported|bfloat16\s+is\s+only\s+supported\s+on\s+gpus)/i,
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
    code: "dep_missing",
    pattern: /(\b(?:modulenotfounderror|importerror)\s*:|no\s+module\s+named|\bpip3?\s+(?:install(?:ation)?\s+)?(?:failed|error)\b|command\s+not\s+found.*(?:vllm|sglang|llama))/i,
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
    code: "host_oom",
    pattern: /(oomkilled|\bkilled\b|exit\s+(?:code|status)\s*[:=]?\s*137|sigkill|cannot\s+allocate\s+memory)/i,
    title: "宿主机系统内存不足被强杀（退出码 137）",
    summary: "模型冷加载阶段主机内存（RAM）峰值超出容器配额，进程被内核回收。",
    suggestions: [
      "改选体积更小的 4bit 量化或 GGUF 版本降低加载期内存峰值。",
      "若同节点运行多个大模型，建议先下线旧模型释放内存后重部署。"
    ],
    actionKind: "redeploy",
    actionLabel: "换轻量量化重部署"
  }
];

// uv 用带符号的包名和版本记录安装、升级与卸载，包名或来源 URL 也可能含有 error 等字样。
const PACKAGE_CHANGE = /^\s*[+~-]\s+[\w.-]+(?:==\S+|\s+@\s+\S+)/;
const PYTHON_STACK_FRAME = /\bFile "[^"]+", line \d+(?:, in .*)?\s*$/;
const NON_BLOCKING_PREFLIGHT = /\[自检警告\].*不阻塞启动|\[自检提示\].*按默认启动/;

function isErrorMessage(line: string): boolean {
  return /(?:^|\s|\[)(?:ERROR|FATAL)(?:\s|[:\]]|$)/.test(line) ||
    /\b(?:[\w.]+(?:Error|Exception)\s*:|traceback\s*\(|(?:error|fatal|exception)\s*[:\]]|failed\s+to\b|(?:startup|install(?:ation)?|command|worker|process)\s+failed\b)/i.test(line);
}

/** 从远端启动和运行日志尾部识别已知故障。 */
export function diagnoseDeploymentLogs(
  logs?: string[] | null,
  status?: string
): DeploymentDiagnosis | null {
  const safeLines = Array.isArray(logs)
    ? logs.slice(-120).filter((line) =>
      !PACKAGE_CHANGE.test(line) && !PYTHON_STACK_FRAME.test(line) && !NON_BLOCKING_PREFLIGHT.test(line))
    : [];
  const lowerStatus = (status || "").toLowerCase();
  const statusFailed = lowerStatus === "failed" || lowerStatus === "error";

  // 从最后一行向前扫，优先定位最新的真实报错原因
  for (const rule of DIAGNOSIS_RULES) {
    for (let i = safeLines.length - 1; i >= 0; i -= 1) {
      const line = String(safeLines[i] || "").trim();
      if (!line) continue;
      if (rule.pattern.test(line) && (!rule.errorContext || rule.errorContext.test(line))) {
        return {
          code: rule.code,
          title: rule.title,
          summary: rule.summary,
          suggestions: rule.suggestions,
          matchedLine: line.slice(0, 220),
          actionKind: rule.actionKind,
          actionLabel: rule.actionLabel
        };
      }
    }
  }

  if (statusFailed) {
    const lastErrorLine = [...safeLines].reverse().find(isErrorMessage);
    return {
      code: "generic_fail",
      title: "远端模型进程异常退出",
      summary: lastErrorLine
        ? "进程已退出，最近的启动日志记录了以下错误。"
        : "进程已退出，最近的启动日志没有给出具体错误原因。",
      suggestions: [
        "在远端工作台查看完整启动日志，核对进程退出前的输出。"
      ],
      matchedLine: lastErrorLine?.trim().slice(0, 220) || "",
      actionKind: "workbench",
      actionLabel: "查看远端工作台"
    };
  }

  return null;
}

/** 统一日志行分级语义着色（供部署向导与在线模型卡片共用） */
export function classifyLogLineTone(line: string): string {
  if (PACKAGE_CHANGE.test(line) || PYTHON_STACK_FRAME.test(line)) return "text-slate-300";
  if (NON_BLOCKING_PREFLIGHT.test(line)) return "text-amber-300";
  const lower = (line || "").toLowerCase();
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
