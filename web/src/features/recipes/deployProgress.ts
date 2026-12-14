// 模型部署实时耗时计时器与四阶段可视化进度轨纯逻辑模块（供部署成功页与在线模型卡片共享复用）

export function isDeploymentFailure(status: string, stage?: string): boolean {
  return !isDeploymentStopped(status, stage) && [status, stage].some(value => ["failed", "error"].includes(value?.toLowerCase() || ""));
}

export function isDeploymentStopped(status: string, stage?: string): boolean {
  return [status, stage].some(value => value?.toLowerCase() === "stopped");
}

export interface DeployMilestone {
  step: number;
  label: string;
  shortLabel: string;
}

export const DEPLOY_MILESTONES: readonly DeployMilestone[] = [
  { step: 1, label: "下发与装引擎", shortLabel: "装引擎" },
  { step: 2, label: "架构与核函数", shortLabel: "验架构" },
  { step: 3, label: "拉取权重与显存加载", shortLabel: "载权重" },
  { step: 4, label: "端口就绪", shortLabel: "已就绪" }
] as const;

/** 安全解析时间戳（毫秒），兼容标准 ISO8601 与无时区空格时间戳 */
export function parseTimestampMs(raw?: string | null): number | null {
  const text = (raw || "").trim();
  if (!text) return null;
  let normalized = text;
  if (/^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}/.test(normalized)) {
    normalized = normalized.replace(" ", "T");
    if (!/[zZ]|[+-]\d{2}:?\d{2}$/.test(normalized)) {
      normalized += "Z";
    }
  }
  const ms = Date.parse(normalized);
  return Number.isFinite(ms) ? ms : null;
}

/** 计算已耗时整数秒（若传入冻结终点时间戳或持久化秒数则优先使用） */
export function computeElapsedSeconds(
  createdAt?: string | null,
  frozenEndMs?: number | null,
  nowMs = Date.now(),
  persistedElapsedSeconds?: number | null
): number {
  if (
    typeof persistedElapsedSeconds === "number" &&
    Number.isFinite(persistedElapsedSeconds) &&
    persistedElapsedSeconds >= 0
  ) {
    return Math.floor(persistedElapsedSeconds);
  }
  const startMs = parseTimestampMs(createdAt);
  if (startMs === null) return 0;
  const targetMs = typeof frozenEndMs === "number" && Number.isFinite(frozenEndMs) ? frozenEndMs : nowMs;
  return Math.max(0, Math.floor((targetMs - startMs) / 1000));
}

/** 推导已就绪部署的持久化启动耗时（秒）；历史老记录既无 ready_at 也无本次会话冻结终点时返回 null，避免误显 0 秒 */
export function resolvePersistedReadySeconds(
  createdAt?: string | null,
  readyAt?: string | null,
  backendElapsedSeconds?: number | null,
  frozenEndMs?: number | null
): number | null {
  const readyMs = parseTimestampMs(readyAt);
  if (readyMs !== null) {
    if (
      typeof backendElapsedSeconds === "number" &&
      Number.isFinite(backendElapsedSeconds) &&
      backendElapsedSeconds >= 0
    ) {
      return Math.floor(backendElapsedSeconds);
    }
    const startMs = parseTimestampMs(createdAt);
    if (startMs !== null) {
      return Math.max(0, Math.floor((readyMs - startMs) / 1000));
    }
    return 0;
  }
  if (typeof frozenEndMs === "number" && Number.isFinite(frozenEndMs)) {
    return computeElapsedSeconds(createdAt, frozenEndMs, frozenEndMs);
  }
  return null;
}

/** 推导部署进度卡片当前应显示的耗时（秒）：优先采信后端持久化 ready_at/elapsed_seconds，进行中则实时按 created_at 递增 */
export function resolveLiveElapsedSeconds(
  createdAt?: string | null,
  readyAt?: string | null,
  backendElapsedSeconds?: number | null,
  frozenEndMs?: number | null,
  nowMs = Date.now(),
  isTerminal = false
): number {
  const readyMs = parseTimestampMs(readyAt);
  if (readyMs !== null) {
    const persisted = resolvePersistedReadySeconds(createdAt, readyAt, backendElapsedSeconds, frozenEndMs);
    if (persisted !== null) return persisted;
  }
  if (isTerminal && typeof frozenEndMs === "number" && Number.isFinite(frozenEndMs)) {
    return computeElapsedSeconds(createdAt, frozenEndMs, frozenEndMs);
  }
  const startMs = parseTimestampMs(createdAt);
  if (startMs !== null) {
    return Math.max(0, Math.floor((nowMs - startMs) / 1000));
  }
  if (typeof backendElapsedSeconds === "number" && Number.isFinite(backendElapsedSeconds) && backendElapsedSeconds >= 0) {
    return Math.floor(backendElapsedSeconds);
  }
  return 0;
}

/** 格式化进行中实时时钟：小于 1 小时显示 mm:ss，超过 1 小时显示 H:mm:ss */
export function formatTimerClock(totalSeconds: number): string {
  const safe = Math.max(0, Math.floor(Number.isFinite(totalSeconds) ? totalSeconds : 0));
  const hours = Math.floor(safe / 3600);
  const mins = Math.floor((safe % 3600) / 60);
  const secs = safe % 60;
  const pad2 = (n: number) => String(n).padStart(2, "0");
  if (hours > 0) {
    return `${hours}:${pad2(mins)}:${pad2(secs)}`;
  }
  return `${pad2(mins)}:${pad2(secs)}`;
}

/** 格式化就绪/异常冻结总耗时（中文可读，如「3 分 42 秒」「0 分 38 秒」「1 时 02 分 18 秒」） */
export function formatHumanDuration(totalSeconds: number): string {
  const safe = Math.max(0, Math.floor(Number.isFinite(totalSeconds) ? totalSeconds : 0));
  const hours = Math.floor(safe / 3600);
  const mins = Math.floor((safe % 3600) / 60);
  const secs = safe % 60;
  if (hours > 0) {
    return `${hours} 时 ${String(mins).padStart(2, "0")} 分 ${String(secs).padStart(2, "0")} 秒`;
  }
  return `${mins} 分 ${secs} 秒`;
}

/** 根据实时状态阶段与最近脱敏日志推断当前处于 4 阶段中的哪一步（返回索引 0~3） */
export function resolveDeployMilestoneIndex(
  stage?: string | null,
  ready = false,
  logs?: readonly string[] | null
): number {
  if (ready) return 3;
  const normStage = (stage || "").trim().toLowerCase();
  if (normStage === "ready" || normStage === "running") return 3;

  const tail = Array.isArray(logs) ? logs.slice(-80).join("\n") : "";

  // 前置检查可能在下载分词器时终止，不能把之前的下载输出当成权重加载阶段。
  if (/\[分词器(?:预检|检查)失败\]|\[部署诊断\] 分词器初始化失败|instantiate the backend tokenizer|sentencepiece or tiktoken installed to convert/i.test(tail)) {
    return 1;
  }

  // 第 4 步：进程服务端口已监听就绪
  if (/(application startup complete|uvicorn running on|starting vllm api server on|listening on http)/i.test(tail)) {
    return 3;
  }

  // 第 3 步：拉取权重、装入显存、编译图缓存
  if (
    /(downloading|fetching\s+\d+\s+files|safetensors|loading\s+weights|loading\s+model|model\s+loading\s+took|kv\s+cache|capturing\s+cudagraph|torch\.compile|downloading\s+shards|已下载|拉取权重|加载权重|装入显存)/i.test(
      tail
    ) ||
    /(download|weight|load|warm|init_model|loading)/i.test(normStage)
  ) {
    return 2;
  }

  // 第 2 步：模型架构预检、夜间版轮子自愈、CUDA/核函数适配
  if (
    /(preflight|nightly|wheels\.vllm\.ai|architecture|architectures|transformers|flash.?attn|cuda\s+driver|compute\s+capability|tiktoken|架构预检|核函数|夜间版)/i.test(
      tail
    ) ||
    /(preflight|arch|compat|check|prepare)/i.test(normStage)
  ) {
    return 1;
  }

  // 第 1 步：默认处于下发脚本与安装推理引擎阶段
  return 0;
}
