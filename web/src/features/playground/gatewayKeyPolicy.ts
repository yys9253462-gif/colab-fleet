// 统一网关密钥细粒度策略纯逻辑（有效期计算、四态生命周期徽章、MCP 读写互斥规则、模型白名单清洗与表格公式防注入）

export type ExpiryPreset = "never" | "7d" | "30d" | "90d" | "custom";

export interface PolicyGatewayKeyLike {
  id: string;
  name: string;
  key_prefix: string;
  scopes?: string[] | null;
  rate_limit_rpm: number;
  enabled: boolean;
  last_used_at?: string | null;
  created_at: string;
  allowed_models?: string[] | null;
  expires_at?: string | null;
  is_expired?: boolean;
}

// 仅发送打开确认框时的绑定和版本，URL 不包含密钥或前缀。
export function gatewayKeyPath(key: { id: string; fixed_model?: string; key_version?: string }, rotate = false): string {
  const params = new URLSearchParams({ expected_binding: key.fixed_model ? "fixed" : "independent" });
  if (key.key_version) params.set("expected_key_version", key.key_version);
  return `/api/gateway/keys/${encodeURIComponent(key.id)}${rotate ? "/rotate" : ""}?${params}`;
}

export interface KeyLifecycleStatus {
  kind: "active" | "expiring" | "expired" | "disabled";
  tone: "success" | "warning" | "danger" | "neutral";
  label: string;
  detail: string;
  daysLeft: number | null;
}

export const EXPIRY_PRESETS: ReadonlyArray<{ key: ExpiryPreset; label: string; hint: string }> = [
  { key: "never", label: "永不过期", hint: "长期有效，直到手动停用或吊销" },
  { key: "7d", label: "7 天", hint: "适合临时外借测试或短期联调" },
  { key: "30d", label: "30 天", hint: "适合月度周期轮换策略" },
  { key: "90d", label: "90 天", hint: "适合季度稳定业务接入" },
  { key: "custom", label: "自定义时间", hint: "指定精确到期日期与时刻" }
] as const;

export const STANDARD_SCOPES: ReadonlyArray<{ value: string; label: string; shortLabel: string }> = [
  { value: "chat", label: "对话补全", shortLabel: "对话" },
  { value: "messages", label: "消息协议", shortLabel: "消息" },
  { value: "images", label: "图像生成", shortLabel: "图像" },
  { value: "videos", label: "视频生成", shortLabel: "视频" },
  { value: "audio", label: "语音与转写", shortLabel: "音频" },
  { value: "embeddings", label: "文本向量", shortLabel: "向量" }
] as const;

export const SCOPE_SCENARIO_PRESETS: ReadonlyArray<{
  key: string;
  label: string;
  hint: string;
  scopes: string[];
}> = [
  {
    key: "chat_bundle",
    label: "全能对话",
    hint: "仅开放对话、消息协议与文本向量",
    scopes: ["chat", "messages", "embeddings"]
  },
  {
    key: "media_bundle",
    label: "仅限图视音",
    hint: "仅开放图像、视频与语音/转写模态",
    scopes: ["images", "videos", "audio"]
  },
  {
    key: "mcp_read_only",
    label: "仅智能体只读",
    hint: "仅允许智能体查询节点/账本/模型，禁止远端执行与释放显卡",
    scopes: ["mcp_read"]
  },
  {
    key: "all_safe",
    label: "全模态 + 只读智能体",
    hint: "开放全部推理模态与安全只读智能体协议",
    scopes: ["chat", "messages", "images", "videos", "audio", "embeddings", "mcp_read"]
  }
] as const;

const SCOPE_SHORT_MAP: Record<string, string> = {
  chat: "对话",
  messages: "消息",
  images: "图像",
  videos: "视频",
  audio: "音频",
  embeddings: "向量",
  mcp_read: "智能体只读",
  mcp: "智能体全权"
};

export function scopeShortLabel(scope: string): string {
  return SCOPE_SHORT_MAP[scope] || scope;
}

/** 切换作用域并强制执行智能体读写分级互斥规则（mcp_read 与 mcp 不可同时并存） */
export function toggleScopeWithMcpRule(current: readonly string[], target: string): string[] {
  const cleanTarget = target.trim();
  if (!cleanTarget) return [...current];
  const exists = current.includes(cleanTarget);
  if (exists) {
    return current.filter((s) => s !== cleanTarget);
  }
  const filtered =
    cleanTarget === "mcp"
      ? current.filter((s) => s !== "mcp_read")
      : cleanTarget === "mcp_read"
      ? current.filter((s) => s !== "mcp")
      : [...current];
  return [...filtered, cleanTarget];
}

/** 去重、去空白清洗模型白名单数组 */
export function normalizeAllowedModels(models: readonly string[]): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const raw of models) {
    const clean = (raw || "").trim();
    if (!clean) continue;
    const key = clean.toLowerCase();
    if (seen.has(key)) continue;
    seen.add(key);
    out.push(clean);
  }
  return out;
}

/** 按预设或自定义本地时间计算标准 RFC3339 到期时间串（空串表示永不过期，null 表示输入非法） */
export function computeExpiryIso(
  preset: ExpiryPreset,
  customLocal: string,
  nowMs = Date.now()
): string | null {
  if (preset === "never") return "";
  if (preset === "7d") return new Date(nowMs + 7 * 24 * 3600 * 1000).toISOString();
  if (preset === "30d") return new Date(nowMs + 30 * 24 * 3600 * 1000).toISOString();
  if (preset === "90d") return new Date(nowMs + 90 * 24 * 3600 * 1000).toISOString();
  const trimmed = (customLocal || "").trim();
  if (!trimmed) return null;
  const parsed = new Date(trimmed);
  if (!Number.isFinite(parsed.getTime()) || parsed.getTime() <= nowMs) {
    return null;
  }
  return parsed.toISOString();
}

/** 将 RFC3339 时间转换为 datetime-local 控件格式（YYYY-MM-DDTHH:mm） */
export function toLocalDatetimeInput(iso?: string | null): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (!Number.isFinite(d.getTime())) return "";
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** 解析密钥四态生命周期徽章（停用 / 已过期 / 3 天内临期 / 正常启用） */
export function resolveKeyLifecycle(
  key: Pick<PolicyGatewayKeyLike, "enabled" | "expires_at" | "is_expired">,
  nowMs = Date.now()
): KeyLifecycleStatus {
  if (!key.enabled) {
    return {
      kind: "disabled",
      tone: "neutral",
      label: "已停用",
      detail: "已手工停用，所有数据面请求将被拒绝",
      daysLeft: null
    };
  }
  const rawExp = (key.expires_at || "").trim();
  if (key.is_expired) {
    return {
      kind: "expired",
      tone: "danger",
      label: "已过期",
      detail: rawExp ? `已于 ${formatShortDate(rawExp)} 到期失效` : "密钥已过期失效，可一键续期恢复",
      daysLeft: 0
    };
  }
  if (!rawExp) {
    return {
      kind: "active",
      tone: "success",
      label: "启用中",
      detail: "永不过期",
      daysLeft: null
    };
  }
  const expMs = new Date(rawExp).getTime();
  if (!Number.isFinite(expMs)) {
    return {
      kind: "active",
      tone: "success",
      label: "启用中",
      detail: "永不过期",
      daysLeft: null
    };
  }
  const diffMs = expMs - nowMs;
  if (diffMs <= 0) {
    return {
      kind: "expired",
      tone: "danger",
      label: "已过期",
      detail: `已于 ${formatShortDate(rawExp)} 到期失效`,
      daysLeft: 0
    };
  }
  const hoursLeft = Math.ceil(diffMs / (3600 * 1000));
  const daysLeft = Math.ceil(diffMs / (24 * 3600 * 1000));
  if (diffMs <= 3 * 24 * 3600 * 1000) {
    const label = hoursLeft < 24 ? `临期 · 剩 ${hoursLeft} 小时` : `临期 · 剩 ${daysLeft} 天`;
    return {
      kind: "expiring",
      tone: "warning",
      label,
      detail: `将于 ${formatShortDate(rawExp)} 到期，建议提前续期`,
      daysLeft
    };
  }
  return {
    kind: "active",
    tone: "success",
    label: "启用中",
    detail: `有效期至 ${formatShortDate(rawExp)}（剩 ${daysLeft} 天）`,
    daysLeft
  };
}

function formatShortDate(iso: string): string {
  const d = new Date(iso);
  if (!Number.isFinite(d.getTime())) return iso;
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())} ${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

/** 表格导出防公式注入转义（拦截 = + - @ \t \r 开头单元格，防止表格软件执行公式） */
export function escapeCsvCellSafely(val: unknown): string {
  let str = String(val ?? "");
  const trimmedLeading = str.replace(/^[ ]+/, "");
  if (/^[=+\-@\t\r]/.test(str) || /^[=+\-@]/.test(trimmedLeading)) {
    str = `'${str}`;
  }
  return /[",\r\n]/.test(str) ? `"${str.replace(/"/g, '""')}"` : str;
}
