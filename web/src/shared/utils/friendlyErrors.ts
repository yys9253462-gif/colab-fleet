// 统一接口报错中文人话翻译层（兼容 Huma 422 逐字段明细、/v1/* 数据面错误体与网络层异常）

export interface FieldValidationDetail {
  location?: string;
  message?: string;
  value?: unknown;
}

const FIELD_LABEL_MAP: Record<string, string> = {
  alias: "账号别名",
  email: "邮箱地址",
  password: "口令",
  current_password: "当前口令",
  new_password: "新口令",
  proxy_url: "代理地址",
  gpu_priority: "显卡档位优先级",
  min_vram_gb: "最低显存门槛",
  interval_seconds: "轮询间隔",
  keep_alive_interval_seconds: "保活周期",
  keep_alive_default_interval_seconds: "默认保活周期",
  reconcile_interval_seconds: "自动对账周期",
  routing_strategy: "路由策略",
  timeout_seconds: "请求超时",
  max_retries: "重试次数",
  circuit_breaker_threshold: "熔断阈值",
  circuit_breaker_cooldown_seconds: "熔断冷却时长",
  model: "模型标识",
  prompt: "提示词",
  input: "输入文本",
  num_frames: "生成帧数",
  steps: "推理步数",
  resolution: "分辨率",
  quantization: "量化精度",
  context_length: "上下文长度",
  presence_penalty: "重复惩罚",
  scopes: "密钥权限范围",
  name: "名称",
  host: "主机地址",
  port: "端口号",
  username: "用户名",
  url: "链接地址",
  node_id: "显卡节点",
  recipe_id: "模型配方"
};

function hasChinese(text: string): boolean {
  return /[\u4e00-\u9fff]/.test(text);
}

// 识别夹杂在报错中的底层英文数据库/网络/框架裸错，杜绝“中文前缀 + 英文 SQL/堆栈”穿透到界面
const RAW_TECHNICAL_LEAK_RE =
  /(sqlite_busy|sqlite_constraint|database is locked|unique constraint failed|foreign key constraint|not null constraint|sql:\s*no rows|no such table|no such column|syntax error|dial tcp|read tcp|write tcp|tls:\s|x509:|unexpected eof|\beof\b|connection reset|connection refused|context deadline exceeded|i\/o timeout|bad gateway|validation failed|expected length|expected number|expected string|invalid character|unmarshal|panic:|runtime error:|goroutine\s+\d+)/i;

function translateTechnicalReason(msg: string): string {
  const lower = msg.toLowerCase();
  if (lower.includes("sqlite_busy") || lower.includes("database is locked")) {
    return "本地数据库正忙于写入，请稍候 1~2 秒后重试";
  }
  if (lower.includes("unique constraint failed") || lower.includes("duplicate")) {
    return "记录已存在或关键标识重复，请核对名称、邮箱或地址后重试";
  }
  if (lower.includes("foreign key constraint")) {
    return "该记录仍被其他资源关联，请先清理关联项后再操作";
  }
  if (lower.includes("sql: no rows") || lower.includes("not found")) {
    return "目标记录不存在或已被移除，请刷新列表核对";
  }
  if (lower.includes("validation failed") || lower.includes("expected length") || lower.includes("expected number") || lower.includes("expected string")) {
    return "提交的参数格式或长度不符合要求，请核对表单输入后重试";
  }
  if (lower.includes("invalid character") || lower.includes("unmarshal") || lower.includes("syntax error")) {
    return "数据格式解析失败，请核对配置或输入内容后重试";
  }
  // Go net/http 常见 "dial tcp ...: connect: connection refused" / "i/o timeout" / 端口占用需先交由细粒度分支翻译，避免被泛化 dial tcp 抢先吞没
  if (
    lower.includes("connection refused") ||
    lower.includes("econnrefused") ||
    lower.includes("context deadline exceeded") ||
    lower.includes("i/o timeout") ||
    lower.includes("timed out") ||
    lower.includes("address already in use") ||
    lower.includes("eaddrinuse")
  ) {
    return translateKnownEnglishReason(msg);
  }
  if (lower.includes("dial tcp") || lower.includes("connection reset") || lower.includes("unexpected eof") || lower.includes("tls:")) {
    return "网络连接中断或目标节点握手失败，请检查代理连通性后重试";
  }
  return translateKnownEnglishReason(msg);
}

// 数据库与运行时崩溃类底层裸错：无论前面是否有简短中文前缀均整句替换为统一中文提示
const HARD_TECHNICAL_LEAK_RE =
  /(sqlite_busy|sqlite_constraint|database is locked|unique constraint failed|foreign key constraint|not null constraint|sql:\s*no rows|no such table|no such column|panic:|runtime error:|goroutine\s+\d+)/i;

function conciseTechnicalTailReason(snippet: string): string {
  const lower = snippet.toLowerCase();
  if (lower.includes("validation failed") || lower.includes("expected length") || lower.includes("expected number") || lower.includes("expected string")) {
    return "参数校验未通过";
  }
  if (lower.includes("invalid character") || lower.includes("unmarshal") || lower.includes("syntax error")) {
    return "格式解析失败";
  }
  if (lower.includes("context deadline exceeded") || lower.includes("i/o timeout") || lower.includes("timed out") || lower.includes("timeout")) {
    return "等待超时";
  }
  if (lower.includes("connection reset")) return "连接被重置";
  if (lower.includes("connection refused")) return "连接被拒绝";
  if (lower.includes("unexpected eof") || /\beof\b/.test(lower)) return "连接意外中断";
  if (lower.includes("tls:") || lower.includes("x509:")) return "安全握手失败";
  if (lower.includes("bad gateway")) return "上游网关未响应";
  return "底层连接异常";
}

function countChineseChars(text: string): number {
  return (text.match(/[\u4e00-\u9fff]/g) ?? []).length;
}

// 保留已具备完整中文业务警示的文本（例如工作台「未确认远端退出码」），仅将尾部或括号内泄露的底层英文片段局部转译
function sanitizeEmbeddedTechnicalTail(raw: string): string | null {
  if (HARD_TECHNICAL_LEAK_RE.test(raw)) return null;
  const cleaned = raw.replace(/([：:])\s*([^）\u4e00-\u9fff]+)(?=）|$)/g, (full, sep: string, tail: string) => {
    let core = tail;
    let trailingClose = "";
    let parenBalance = 0;
    for (const ch of tail) {
      if (ch === "(") parenBalance++;
      else if (ch === ")") parenBalance--;
    }
    while (parenBalance < 0 && core.endsWith(")")) {
      core = core.slice(0, -1);
      trailingClose += ")";
      parenBalance++;
    }
    if (!RAW_TECHNICAL_LEAK_RE.test(core)) return full;
    return `${sep}${conciseTechnicalTailReason(core)}${trailingClose}`;
  });
  if (cleaned !== raw && !RAW_TECHNICAL_LEAK_RE.test(cleaned) && countChineseChars(cleaned) >= 10) {
    return cleaned;
  }
  return null;
}

// 识别可能含敏感凭据的短英文原串，避免将其直接拼入上游排障提示
const ENGLISH_SECRET_FRAGMENT_RE = /\b(?:bearer\s+\S+|sk-[a-z0-9_-]{6,}|hf_[a-z0-9]{6,}|ya29\.\S+|gh[a-z]_\S+|password\s*[:=]\s*\S+|api[_-]?key\s*[:=]\s*\S+|token\s*[:=]\s*\S+)\b/i;

// 识别堆栈追踪、SQL 语句与源码定位帧，禁止透出至上游原因旁注
const ENGLISH_UNSAFE_LEAK_RE =
  /(?:\btraceback\s*\(|\bselect\s+.+\s+from\s+|\binsert\s+into\s+|\bupdate\s+\S+\s+set\s+|\bdelete\s+from\s+|\bdrop\s+table\s+|\bstack\s+trace\b|\bfile\s+"[^"]+",\s*line\s+\d+|\bat\s+\S+\s+\([^)]+:\d+:\d+\))/i;

/**
 * 清洗并安全截断未命中中文规则的纯英文简短上游报错（如 GatedRepoError、invalid_client），
 * 仅在确认不含堆栈、SQL、内网路径与凭据片段时保留关键线索，避免整句吞没退化为泛化提示。
 */
function formatSafeEnglishReason(rawMsg: string): string {
  const singleLine = rawMsg.replace(/[\r\n\t]+/g, " ").replace(/\s{2,}/g, " ").trim();
  if (!singleLine || hasChinese(singleLine)) return "";
  if (
    RAW_TECHNICAL_LEAK_RE.test(singleLine) ||
    ENGLISH_UNSAFE_LEAK_RE.test(singleLine) ||
    ENGLISH_SECRET_FRAGMENT_RE.test(singleLine)
  ) {
    return "";
  }
  return singleLine.length > 120 ? `${singleLine.slice(0, 117)}…` : singleLine;
}

function isDataPlaneRequestPath(requestPath?: string): boolean {
  if (!requestPath) return false;
  const clean = requestPath.trim().replace(/^\.?\//, "/");
  return clean === "/v1" || clean.startsWith("/v1/");
}

function isAdminApiRequestPath(requestPath?: string): boolean {
  if (!requestPath) return false;
  const clean = requestPath.trim().replace(/^\.?\//, "/");
  return clean === "/api" || clean.startsWith("/api/");
}

/**
 * 清洗混合中英文报错：
 * - 若含完整中文业务警示且仅尾部附带网络/超时底层英文原因，保留中文业务警示并局部清洗英文尾串；
 * - 若含底层数据库/崩溃或纯英文裸错，转为纯净中文原因；
 * - 若全为纯英文，尝试翻译常见业务原因，仍无法翻译则交由状态码与安全上游线索组合展示。
 */
function sanitizeErrorMessage(rawMsg: string): string {
  const trimmed = rawMsg.trim();
  if (!trimmed) return "";
  if (RAW_TECHNICAL_LEAK_RE.test(trimmed)) {
    const preserved = sanitizeEmbeddedTechnicalTail(trimmed);
    if (preserved) return preserved;
    const mapped = translateTechnicalReason(trimmed);
    if (mapped !== trimmed && hasChinese(mapped)) {
      return mapped;
    }
    // 保留安全中文前缀（如“系统治理操作失败”），截断后续英文堆栈/SQL 片段
    const prefix = trimmed.split(/[:：]/)[0]?.trim() || "";
    if (prefix && hasChinese(prefix) && !RAW_TECHNICAL_LEAK_RE.test(prefix)) {
      return `${prefix}，请稍后重试或查看服务日志`;
    }
    return "";
  }
  if (hasChinese(trimmed)) return trimmed;
  const translated = translateKnownEnglishReason(trimmed);
  return translated !== trimmed && hasChinese(translated) ? translated : "";
}

function cleanLocation(loc?: string): string {
  if (!loc) return "";
  const stripped = loc.replace(/^(body|query|path|header)\./i, "").trim();
  const tail = stripped.split(".").pop() || stripped;
  const cleanKey = tail.replace(/\[\d+\]$/, "");
  return FIELD_LABEL_MAP[cleanKey] || FIELD_LABEL_MAP[stripped] || stripped;
}

function translateRuleMessage(msg: string): string {
  const raw = msg.trim();
  if (!raw) return "参数格式不合法";
  if (hasChinese(raw)) return raw;
  const lower = raw.toLowerCase();
  if (lower.includes("expected required property") || lower.includes("is required")) {
    return "为必填项，请补充后再提交";
  }
  if (lower.includes("expected number <=")) {
    const num = raw.match(/<=\s*([0-9.]+)/)?.[1];
    return num ? `不能大于 ${num}` : "超出允许最大值";
  }
  if (lower.includes("expected number >=")) {
    const num = raw.match(/>=\s*([0-9.]+)/)?.[1];
    return num ? `不能小于 ${num}` : "低于允许最小值";
  }
  if (lower.includes("expected length >=")) {
    const num = raw.match(/>=\s*(\d+)/)?.[1];
    return num ? `长度不能少于 ${num} 个字符` : "内容过短";
  }
  if (lower.includes("expected length <=")) {
    const num = raw.match(/<=\s*(\d+)/)?.[1];
    return num ? `长度不能超过 ${num} 个字符` : "内容过长";
  }
  if (lower.includes("expected string to be one of") || lower.includes("must be one of")) {
    return "不在允许的可选值范围内，请重新选择";
  }
  if (lower.includes("expected integer") || lower.includes("expected number")) {
    return "请填写有效的数字";
  }
  if (lower.includes("expected boolean")) {
    return "请填写正确的开关状态";
  }
  if (lower.includes("expected array")) {
    return "格式应为列表";
  }
  if (lower.includes("invalid url") || lower.includes("format uri")) {
    return "链接地址格式不正确，请包含完整协议前缀";
  }
  return raw;
}

/**
 * 解析 Huma 422 结构化字段校验错误
 */
export function extractValidationErrors(parsed: Record<string, unknown> | null): string[] {
  if (!parsed || !Array.isArray(parsed.errors)) return [];
  const results: string[] = [];
  for (const item of parsed.errors) {
    if (!item || typeof item !== "object") continue;
    const entry = item as FieldValidationDetail;
    const loc = cleanLocation(typeof entry.location === "string" ? entry.location : "");
    const msg = translateRuleMessage(typeof entry.message === "string" ? entry.message : "");
    if (loc && msg) {
      results.push(`${loc}：${msg}`);
    } else if (msg) {
      results.push(msg);
    }
  }
  return results;
}

function extractRawMessage(parsed: Record<string, unknown> | null): string {
  if (!parsed) return "";
  if (typeof parsed.detail === "string" && parsed.detail.trim()) {
    return parsed.detail.trim();
  }
  if (parsed.error && typeof parsed.error === "object") {
    const errObj = parsed.error as Record<string, unknown>;
    if (typeof errObj.message === "string" && errObj.message.trim()) {
      return errObj.message.trim();
    }
  }
  if (typeof parsed.error === "string" && parsed.error.trim()) {
    return parsed.error.trim();
  }
  if (typeof parsed.message === "string" && parsed.message.trim()) {
    return parsed.message.trim();
  }
  if (typeof parsed.title === "string" && parsed.title.trim()) {
    return parsed.title.trim();
  }
  return "";
}

function translateKnownEnglishReason(msg: string): string {
  const lower = msg.toLowerCase();
  if (lower.includes("insufficient") && lower.includes("scope")) {
    return "当前网关密钥缺少所需权限作用域，请在「密钥与统计」中勾选对应权限重新签发";
  }
  if (lower.includes("invalid api key") || lower.includes("unauthorized")) {
    return "鉴权令牌或网关密钥无效或已过期，请重新登录或更换有效密钥";
  }
  if (lower.includes("model not found") || lower.includes("no healthy")) {
    return "未找到该模型的健康在线实例，请前往「我的在线模型」确认模型运行状态";
  }
  // 具体底层通信超时与代理超时必须在通用 timeout/deadline exceeded 之前判定，避免遮蔽成死代码
  if (lower.includes("proxy") && (lower.includes("timeout") || lower.includes("refused") || lower.includes("eof") || lower.includes("handshake"))) {
    return "代理通道握手超时或断开，请前往「代理节点池」重新测活并切换健康节点";
  }
  if (lower.includes("context deadline exceeded") || lower.includes("i/o timeout")) {
    return "与云端实例或上游接口通信超时，请检查出口代理连通性后重试";
  }
  if (lower.includes("timeout") || lower.includes("timed out") || lower.includes("deadline exceeded")) {
    return "上游模型推理响应超时，请稍后重试或在「系统设置 → 网关与智能体」适当调大超时时间";
  }
  if (/\bcircuit[ _-]+(?:breaker|(?:is )?open)\b/.test(lower)) {
    return "上游节点已触发临时熔断保护，请稍候冷却完成或刷新检查节点状态";
  }
  if (lower.includes("rate limit") || lower.includes("too many requests")) {
    return "请求过于频繁已触发限流保护，请稍等片刻再试";
  }
  if (lower.includes("bad gateway")) {
    return "上游推理服务暂未响应，请检查对应显卡节点是否仍在加载模型";
  }
  if (lower.includes("cuda out of memory") || lower.includes("out of memory") || /\boom\b/.test(lower)) {
    return "目标显卡显存不足，请调低上下文长度、换用量化档位（如 FP8/4-bit），或更换更大显存显卡";
  }
  if (lower.includes("access_denied") || lower.includes("invalid_grant") || lower.includes("token expired")) {
    return "谷歌开放授权令牌已失效或被拒绝，请前往「账号」点击「重新授权」刷新凭据";
  }
  if (lower.includes("quota") || lower.includes("compute unit") || lower.includes("cannot assign")) {
    return "当前账号配额受限或该区域显卡暂无余量，建议换选其他国家区域、切换卡型或稍后重抢";
  }
  // 端口占用分支必须早于显卡独占锁判定，避免泛化 "in use" 将端口冲突误译为显卡被锁
  if (
    lower.includes("address already in use") ||
    lower.includes("eaddrinuse") ||
    /\bport\b[^.\n]{0,40}\bin use\b/.test(lower)
  ) {
    return "目标服务端口已被占用，请更换端口或勾选「自动停用旧模型以腾出显存与端口」";
  }
  // 仅当明确出现 lock_holder 或显卡/节点上下文时才按显卡独占锁翻译，避免误伤 "alias already in use"、"account locked" 等业务提示
  const hasGpuOrNodeContext =
    /\b(?:node|gpu|device|runtime|worker|card)\b/.test(lower) || /节点|显卡|算力/.test(msg);
  if (
    lower.includes("lock_holder") ||
    (hasGpuOrNodeContext && (/\blocked\b/.test(lower) || /\bin use\b/.test(lower) || lower.includes("exclusively")))
  ) {
    return "目标显卡正被其他任务占用或尚未解锁，请先停止占用任务或确认强制释放后再操作";
  }
  if (lower.includes("connection refused") || lower.includes("econnrefused")) {
    return "远端推理服务尚未监听端口，可能仍在下载权重或冷启动，请打开实时日志查看进度";
  }
  return msg;
}

const STATUS_HINT_MAP: Record<number, { title: string; advice: string }> = {
  400: { title: "请求参数有误", advice: "请核对填写内容与选项后重新提交" },
  401: { title: "登录状态已失效或鉴权未通过", advice: "请重新登录面板，或检查网关密钥是否正确" },
  403: { title: "当前凭据权限不足", advice: "请确认网关密钥已勾选所需权限（如智能体协议或文本向量）" },
  404: { title: "请求的资源或接口不存在", advice: "请刷新页面确认目标记录是否已被移除，或确认模型已部署上线" },
  409: { title: "操作与当前状态冲突", advice: "可能存在同类任务正在执行或名称重复，请刷新状态后重试" },
  413: { title: "提交内容体积超出限制", advice: "请适当精简输入文本或分批提交" },
  422: { title: "表单参数校验未通过", advice: "请按下方字段提示修正后再试" },
  429: { title: "请求频率过高触发保护", advice: "请稍等几秒再继续操作" },
  500: { title: "服务端内部处理异常", advice: "请稍后重试，必要时前往「账本与审计」或服务日志排查原因" },
  502: { title: "上游算力或网关暂时不可达", advice: "请前往「我的在线模型」点击刷新探活，确认云端进程已启动就绪" },
  503: { title: "服务繁忙或上游算力暂时缺货", advice: "请稍后重试，或切换其他国家区域与显卡档位" },
  504: { title: "等待上游响应超时", advice: "大模型冷启动或视频推理耗时较长，请稍候查看日志或重试" }
};

/**
 * 将 HTTP 错误响应体译为清晰的中文原因与下一步操作建议
 */
export function translateHttpError(
  status: number,
  parsed: Record<string, unknown> | null,
  fallbackText?: string,
  requestPath?: string
): string {
  const fieldErrors = extractValidationErrors(parsed);
  if (status === 422 && fieldErrors.length > 0) {
    return `参数校验未通过：${fieldErrors.slice(0, 3).join("；")}`;
  }

  const isDataPlane = isDataPlaneRequestPath(requestPath);
  const isAdminPlane = isAdminApiRequestPath(requestPath);
  const rawMsg = extractRawMessage(parsed);
  if (rawMsg) {
    const cleanMsg = sanitizeErrorMessage(rawMsg);
    if (cleanMsg && hasChinese(cleanMsg)) {
      // 仅数据面（/v1/*）的 403 才追加网关密钥作用域提示，避免误导管理面 /api/* 鉴权排障
      if (status === 403 && isDataPlane && !cleanMsg.includes("权限") && !cleanMsg.includes("密钥")) {
        return `${cleanMsg}（请检查密钥权限作用域设置）`;
      }
      if (status === 502 || status === 504) {
        const hint = STATUS_HINT_MAP[status]?.advice;
        if (hint && cleanMsg.length < 48) {
          return `${cleanMsg}；${hint}`;
        }
      }
      return cleanMsg;
    }
    const safeEnglish = formatSafeEnglishReason(rawMsg);
    if (safeEnglish) {
      const mapped =
        status === 403 && isAdminPlane
          ? { title: "当前操作权限不足或请求被拒绝", advice: "请确认当前会话有效并核对来源与安全配置" }
          : STATUS_HINT_MAP[status];
      if (mapped) {
        return `${mapped.title}（上游原因：${safeEnglish}）：${mapped.advice}`;
      }
      return `请求未能完成（状态码 ${status}，上游原因：${safeEnglish}）`;
    }
  }

  if (status === 403 && isAdminPlane) {
    return "当前操作权限不足或请求被拒绝：请确认当前管理员会话有效并核对来源与安全配置";
  }

  const mapped = STATUS_HINT_MAP[status];
  if (mapped) {
    return `${mapped.title}：${mapped.advice}`;
  }

  const snippet = (fallbackText || "").trim().slice(0, 100);
  if (snippet && hasChinese(snippet) && !RAW_TECHNICAL_LEAK_RE.test(snippet)) {
    return snippet;
  }
  return `请求未能完成（状态码 ${status}），请稍后重试或刷新页面检查服务状态`;
}

/**
 * 将浏览器 fetch 网络层抛错译为易懂的中文建议
 */
export function translateNetworkError(err: unknown): string {
  const errName = err instanceof Error || (typeof DOMException !== "undefined" && err instanceof DOMException) ? err.name : "";
  if (errName === "TimeoutError" ||
      /\b(?:timeout|timed out|deadline exceeded)\b/i.test(err instanceof Error ? err.message : String(err))) {
    return "请求超时，请检查网络连接后重试";
  }
  if (errName === "AbortError") {
    return "请求已主动取消或超出等待时限";
  }
  const msg = err instanceof Error ? err.message : String(err || "");
  const lower = msg.toLowerCase();
  if (
    lower.includes("failed to fetch") ||
    lower.includes("networkerror") ||
    lower.includes("load failed") ||
    lower.includes("fetch failed")
  ) {
    return "无法连接到控制面板后端服务，请检查网络连通性、代理设置或确认服务端进程正在运行";
  }
  if (lower.includes("abort")) {
    return "请求已取消或等待超时，请稍后重试";
  }
  if (hasChinese(msg)) return msg;
  return "网络通信出现异常，请检查网络连接后重试";
}

/**
 * 面向界面统一输出可读错误文本
 */
export function formatFriendlyError(err: unknown, fallback = "操作未能完成，请稍后重试"): string {
  if (!err) return fallback;
  if (err instanceof Error) {
    const msg = err.message.trim();
    if (!msg) return fallback;
    const cleaned = sanitizeErrorMessage(msg);
    if (cleaned) return cleaned;
    return translateNetworkError(err);
  }
  const text = String(err).trim();
  const cleaned = sanitizeErrorMessage(text);
  return cleaned || fallback;
}
