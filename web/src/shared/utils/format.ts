// 星穹算力台二代统一中文格式化、隐私打码与安全剪贴板工具库
import type { components } from "@/shared/api/schema.generated";

/**
 * 格式化算力单元（CU）数值，非有限值统一回退占位符
 */
export function formatCu(value: number | null | undefined, digits = 2): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return "--";
  }
  const safeDigits = Math.max(0, Math.min(4, Math.round(digits)));
  return `${value.toLocaleString("zh-CN", {
    minimumFractionDigits: safeDigits,
    maximumFractionDigits: safeDigits
  })} 计算单元`;
}

/**
 * 格式化每小时算力消耗速率
 */
export function formatCuRate(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return "--";
  }
  return `${value.toFixed(2)} 计算单元/时`;
}

/**
 * 统一格式化预计续航小时数（全站杜绝微额正续航 0 < hours < 0.05 被四舍五入误显为 0.0 小时）
 */
export function formatRunwayHoursText(
  hours: number | null | undefined,
  options: { compact?: boolean } = {}
): string {
  if (hours === null || hours === undefined || !Number.isFinite(hours)) {
    return "--";
  }
  if (hours <= 0) {
    return "0 小时";
  }
  if (hours < 0.1) {
    return "不足 0.1 小时";
  }
  if (options.compact && hours >= 100) {
    return `${Math.round(hours)} 小时`;
  }
  return `${hours.toFixed(1)} 小时`;
}

/**
 * 格式化显存容量（GB）
 */
export function formatVram(gb: number | null | undefined, digits = 1): string {
  if (gb === null || gb === undefined || !Number.isFinite(gb) || gb < 0) {
    return "--";
  }
  const safeDigits = Math.max(0, Math.min(2, Math.round(digits)));
  return `${gb.toFixed(safeDigits)} GB`;
}

/**
 * 格式化显存已用与总量对比文案（如 32.8 / 95.6 GB）
 */
export function formatVramPair(
  usedGb: number | null | undefined,
  totalGb: number | null | undefined
): string {
  if (
    totalGb === null ||
    totalGb === undefined ||
    !Number.isFinite(totalGb) ||
    totalGb <= 0
  ) {
    return "--";
  }
  const used =
    usedGb !== null && usedGb !== undefined && Number.isFinite(usedGb)
      ? Math.max(0, usedGb)
      : 0;
  return `${used.toFixed(1)} / ${totalGb.toFixed(1)} GB`;
}

/**
 * 计算显存占用百分比（限定在 0 ~ 100 之间）
 */
export function calcPercent(
  used: number | null | undefined,
  total: number | null | undefined
): number {
  if (
    used === null ||
    used === undefined ||
    total === null ||
    total === undefined ||
    !Number.isFinite(used) ||
    !Number.isFinite(total) ||
    total <= 0
  ) {
    return 0;
  }
  return Math.max(0, Math.min(100, (used / total) * 100));
}

/**
 * 自适应格式化字节体积（支持 B / KB / MB / GB / TB）
 */
export function formatBytes(bytes: number | null | undefined): string {
  if (bytes === null || bytes === undefined || !Number.isFinite(bytes) || bytes < 0) {
    return "--";
  }
  const units = ["B", "KB", "MB", "GB", "TB"];
  let val = bytes;
  let idx = 0;
  while (val >= 1024 && idx < units.length - 1) {
    val /= 1024;
    idx += 1;
  }
  const fixed = idx === 0 ? 0 : val >= 100 ? 0 : val >= 10 ? 1 : 2;
  return `${val.toFixed(fixed)} ${units[idx]}`;
}

/**
 * 格式化秒级耗时为自然简体中文（如 45 秒、3 分 12 秒、2 时 15 分）
 */
export function formatDuration(seconds: number | null | undefined): string {
  if (seconds === null || seconds === undefined || !Number.isFinite(seconds) || seconds < 0) {
    return "--";
  }
  const totalSec = Math.round(seconds);
  if (totalSec < 60) {
    return `${totalSec} 秒`;
  }
  const days = Math.floor(totalSec / 86400);
  const hours = Math.floor((totalSec % 86400) / 3600);
  const mins = Math.floor((totalSec % 3600) / 60);
  const secs = totalSec % 60;
  if (days > 0) {
    return hours > 0 ? `${days} 天 ${hours} 时` : `${days} 天`;
  }
  if (hours > 0) {
    return mins > 0 ? `${hours} 时 ${mins} 分` : `${hours} 时`;
  }
  return secs > 0 ? `${mins} 分 ${secs} 秒` : `${mins} 分`;
}

/**
 * 格式化毫秒级接口延迟（如 320 毫秒、2.45 秒）
 */
export function formatLatencyMs(ms: number | null | undefined): string {
  if (ms === null || ms === undefined || !Number.isFinite(ms) || ms < 0) {
    return "--";
  }
  if (ms < 1000) {
    return `${Math.round(ms)} 毫秒`;
  }
  return `${(ms / 1000).toFixed(ms >= 10_000 ? 1 : 2)} 秒`;
}

/**
 * 格式化紧凑中文计数（适用于词元数、模型下载量等大数值）
 */
export function formatCompactNumber(value: number | null | undefined): string {
  if (value === null || value === undefined || !Number.isFinite(value)) {
    return "--";
  }
  const abs = Math.abs(value);
  const sign = value < 0 ? "-" : "";
  if (abs >= 100_000_000) {
    return `${sign}${(abs / 100_000_000).toFixed(2)} 亿`;
  }
  if (abs >= 10_000) {
    return `${sign}${(abs / 10_000).toFixed(abs >= 1_000_000 ? 0 : 1)} 万`;
  }
  return value.toLocaleString("zh-CN");
}

const STRICT_ISO_OR_SQLITE_RE =
  /^(\d{4})-(\d{2})-(\d{2})[ Tt](\d{2}):(\d{2}):(\d{2})(?:([.,])(\d+))?(?:([Zz])|([+-])(\d{2})(?::?(\d{2}))?)?$/;

function isLeapYear(year: number): boolean {
  return year % 4 === 0 && (year % 100 !== 0 || year % 400 === 0);
}

function daysInMonth(year: number, month: number): number {
  if (month === 2) return isLeapYear(year) ? 29 : 28;
  if (month === 4 || month === 6 || month === 9 || month === 11) return 30;
  return 31;
}

/**
 * 严格解析后端与历史数据库 UTC 时间戳（兼容空格/T/t 分隔、无时区默认按 UTC、点或逗号小数、小写 z 及 ±HH:MM / ±HHMM / ±HH 偏移，并拒绝平年 2 月 29 日等非法日历顺延）
 */
export function parseUtcTimestamp(input: string | number | Date | null | undefined): Date | null {
  if (input === null || input === undefined || input === "") {
    return null;
  }
  if (input instanceof Date) {
    return Number.isNaN(input.getTime()) ? null : input;
  }
  if (typeof input === "number") {
    if (!Number.isFinite(input)) return null;
    const d = new Date(input);
    return Number.isNaN(d.getTime()) ? null : d;
  }
  const trimmed = input.trim();
  if (!trimmed) return null;

  const match = STRICT_ISO_OR_SQLITE_RE.exec(trimmed);
  if (!match) {
    return null;
  }
  const year = Number(match[1]);
  const month = Number(match[2]);
  const day = Number(match[3]);
  const hour = Number(match[4]);
  const minute = Number(match[5]);
  const second = Number(match[6]);
  const fracDigits = match[8] ?? "";
  const tzSign = match[10];
  const tzHour = match[11] ? Number(match[11]) : 0;
  const tzMin = match[12] ? Number(match[12]) : 0;

  if (
    month < 1 || month > 12 ||
    day < 1 || day > daysInMonth(year, month) ||
    hour < 0 || hour > 23 ||
    minute < 0 || minute > 59 ||
    second < 0 || second > 59 ||
    tzHour > 23 || tzMin > 59
  ) {
    return null;
  }

  const ms = fracDigits ? Number(fracDigits.slice(0, 3).padEnd(3, "0")) : 0;
  let utcMs = Date.UTC(year, month - 1, day, hour, minute, second, ms);
  if (tzSign) {
    const offsetMs = (tzHour * 60 + tzMin) * 60_000;
    utcMs += tzSign === "+" ? -offsetMs : offsetMs;
  }
  const d = new Date(utcMs);
  return Number.isNaN(d.getTime()) ? null : d;
}

function parseDateSafe(input: string | number | Date | null | undefined): Date | null {
  if (input === null || input === undefined || input === "") {
    return null;
  }
  if (typeof input === "string") {
    const trimmed = input.trim();
    if (!trimmed) return null;
    // 凡匹配完整年月日时分秒形态的文本，一律走严格 UTC 解析，拒绝非法日历顺延并消除无时区 8 小时偏移
    if (/^\d{4}-\d{2}-\d{2}[ Tt]\d{2}:\d{2}:\d{2}/.test(trimmed)) {
      return parseUtcTimestamp(trimmed);
    }
    const d = new Date(trimmed);
    return Number.isNaN(d.getTime()) ? null : d;
  }
  const d = input instanceof Date ? input : new Date(input);
  return Number.isNaN(d.getTime()) ? null : d;
}

function pad2(num: number): string {
  return String(num).padStart(2, "0");
}

/**
 * 格式化完整本地日期时间（YYYY-MM-DD HH:mm:ss）
 */
export function formatDateTime(input: string | number | Date | null | undefined): string {
  const d = parseDateSafe(input);
  if (!d) return "--";
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}:${pad2(d.getSeconds())}`;
}

/**
 * 格式化含完整四位年份的本地分钟级时间（YYYY-MM-DD HH:mm）
 */
export function formatFullMinute(input: string | number | Date | null | undefined): string {
  const d = parseDateSafe(input);
  if (!d) return "--";
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

/**
 * 计算本地时区相对协调世界时的偏移标识（如 UTC+08:00、UTC-05:00、UTC+00:00）
 */
export function formatUtcOffset(date: Date): string {
  const offsetMin = -date.getTimezoneOffset();
  const sign = offsetMin >= 0 ? "+" : "-";
  const abs = Math.abs(offsetMin);
  return `UTC${sign}${pad2(Math.floor(abs / 60))}:${pad2(abs % 60)}`;
}

/**
 * 格式化含完整四位年份、分钟与明确时区的本地时间（如 2027-01-07 09:00 UTC+08:00）
 */
export function formatDateTimeWithTz(input: string | number | Date | null | undefined): string {
  const d = parseDateSafe(input);
  if (!d) return "--";
  return `${d.getFullYear()}-${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())} ${formatUtcOffset(d)}`;
}

/**
 * 生成算力批次真实到期日二次确认弹窗文案：完整展示四位年份、时间与明确时区，并提示相对当前时间属于已过期还是未来有效期
 */
export function buildBatchExpiryConfirmDescription(
  expiresIso: string | null | undefined,
  nowMs = Date.now()
): string {
  const d = parseDateSafe(expiresIso);
  if (!d) {
    return "确认批次真实到期时间？确认后将按此时间计算临期和续航；若日期已过，会立即清零该批次的剩余额度。不确定请取消。";
  }
  const formattedLocal = formatDateTimeWithTz(d);
  const diffMs = d.getTime() - nowMs;
  if (diffMs <= 0) {
    return `确认批次真实到期时间：${formattedLocal}（该时间早于当前时间，已过期）？确认后该批次将立即过期并清零剩余额度，且确认后不可直接修改。不确定请取消。`;
  }
  const remainingText = formatDuration(Math.max(60, Math.round(diffMs / 1000)));
  return `确认批次真实到期时间：${formattedLocal}（未来日期，距今约 ${remainingText}）？确认后将按此时间计算临期和续航，且确认后不可直接修改。不确定请取消。`;
}

/**
 * 格式化精简本地时间（MM-DD HH:mm）
 */
export function formatShortTime(input: string | number | Date | null | undefined): string {
  const d = parseDateSafe(input);
  if (!d) return "--";
  return `${pad2(d.getMonth() + 1)}-${pad2(d.getDate())} ${pad2(d.getHours())}:${pad2(d.getMinutes())}`;
}

/**
 * 格式化相对当前时间的简体中文描述（如 刚刚、5 分钟前、2 天后）
 */
export function formatRelativeTime(input: string | number | Date | null | undefined): string {
  const d = parseDateSafe(input);
  if (!d) return "--";
  const diffSec = Math.round((Date.now() - d.getTime()) / 1000);
  const future = diffSec < 0;
  const abs = Math.abs(diffSec);
  if (abs < 45) return future ? "即将" : "刚刚";
  const suffix = future ? "后" : "前";
  if (abs < 3600) return `${Math.floor(abs / 60)} 分钟${suffix}`;
  if (abs < 86400) return `${Math.floor(abs / 3600)} 小时${suffix}`;
  if (abs < 86400 * 30) return `${Math.floor(abs / 86400)} 天${suffix}`;
  return formatShortTime(d);
}

/**
 * 通用隐私打码（结合全局隐私开关使用，保留前后安全片段）
 */
export function maskSensitive(
  value: string | null | undefined,
  enabled = true,
  keepStart = 4,
  keepEnd = 4
): string {
  const text = (value ?? "").trim();
  if (!text) return "--";
  if (!enabled) return text;
  if (text.length <= keepStart + keepEnd) {
    return `${text.slice(0, Math.min(2, text.length))}****`;
  }
  return `${text.slice(0, keepStart)}****${text.slice(-keepEnd)}`;
}

// 账号别名可能只有一两个字，短别名也不能完整显示。
export function maskAccountAlias(alias: string, enabled = true): string {
  if (!enabled) return alias;
  const letters = Array.from(alias);
  if (letters.length < 4) return (letters.length > 1 ? letters[0] : "") + "****";
  return letters.slice(0, 2).join("") + "****" + letters[letters.length - 1];
}

type PoolNode = components["schemas"]["PoolNodeOut"];
type NodeLabel = Pick<PoolNode, "id" | "name" | "gpu_type"> & { mode?: string };
type DeploymentNode = Pick<components["schemas"]["RecipeDeploymentOut"], "node_id" | "node_name" | "mode">;

// 仅在本页会话内编号。同名卡、同型号卡和不同模式互不混淆，切换排序、筛选或路由不重新编号。
const nodeNumbers = new Map<string, number>();
export function resetNodeLabels(): void {
  nodeNumbers.clear();
}

export function formatNodeLabel(node: NodeLabel, privacy: boolean): string {
  if (!privacy) return node.name;
  const gpu = node.gpu_type?.trim() || "显卡";
  if (!node.id) return gpu;
  const mode = node.mode?.trim() || "";
  let key = mode + ":" + node.id;
  // 历史任务等缺少运行模式上下文时，若本会话内已有唯一同编号节点映射则优先复用，确保跨页面核对同一序号
  if (!mode && !nodeNumbers.has(key)) {
    const suffix = ":" + node.id;
    const matchedKeys: string[] = [];
    for (const existingKey of nodeNumbers.keys()) {
      if (existingKey.endsWith(suffix)) matchedKeys.push(existingKey);
    }
    if (matchedKeys.length === 1) {
      key = matchedKeys[0];
    }
  }
  if (!nodeNumbers.has(key)) nodeNumbers.set(key, nodeNumbers.size + 1);
  return `${gpu} #${String(nodeNumbers.get(key)).padStart(2, "0")}`;
}

export function formatDeploymentNode(dep: DeploymentNode, host: PoolNode | null | undefined, privacy: boolean): string {
  return formatNodeLabel({
    id: dep.node_id, mode: dep.mode, name: dep.node_name,
    gpu_type: host && host.id === dep.node_id && host.mode === dep.mode ? host.gpu_type : ""
  }, privacy);
}

// 历史部署名称可能与显卡池现名不同，节点被移除后也要覆盖原名。
export function maskDeploymentText(
  text: string | null | undefined, privacy: boolean, host?: PoolNode | null, dep?: DeploymentNode | null
): string {
  if (!text || !privacy) return text || "";
  const names = [dep?.node_name, host?.name, host?.account_alias, host?.ssh_user, host?.ssh_host, host?.colab_endpoint]
    .map(value => value?.trim() || "").filter(Boolean);
  return maskPrivacyText(text, true, names.map(value => ({ value, kind: "user" })));
}

/**
 * 面向部署向导/重配弹窗的节点容量与同卡混部禁用原因脱敏：
 * 录屏隐私开启时将后端诊断文本中的原始节点名精准替换为与下拉选项一致的匿名节点标签（或“当前节点”），
 * 并兜底清除其余节点别名、账号别名与连接端点，完整保留硬件独占/混部保护语义。
 */
export function maskNodeGuardReason(
  reason: string | null | undefined,
  privacy: boolean,
  host?: PoolNode | null,
  allNodes?: ReadonlyArray<PoolNode> | null
): string {
  const raw = (reason ?? "").trim();
  if (!raw || !privacy) return raw;
  let out = raw;
  const fallbackLabel = host ? formatNodeLabel(host, true) : "当前节点";

  // 1. 先按长度降序将当前节点及池内已知节点的原始名称替换为一致的匿名节点标签
  const candidates: PoolNode[] = [];
  if (host) candidates.push(host);
  if (Array.isArray(allNodes)) {
    for (const item of allNodes) {
      if (item && (!host || item.id !== host.id || item.mode !== host.mode)) {
        candidates.push(item);
      }
    }
  }
  const namedNodes = candidates
    .map((node) => ({ node, rawName: (node.name || "").trim() }))
    .filter((entry) => entry.rawName.length > 0)
    .sort((a, b) => b.rawName.length - a.rawName.length);

  for (const { node, rawName } of namedNodes) {
    if (out.includes(rawName)) {
      out = out.split(rawName).join(formatNodeLabel(node, true));
    }
  }

  // 2. 兜底处理后端旧字符串中残留的“节点 <未知原始名> 当前正运行/已有活跃部署”等结构
  out = out.replace(
    /(节点\s+)([^\s，。；、（）()「」【】]+)(\s*(?:当前|已有|正在|上|存在))/g,
    (full, prefix: string, captured: string, suffix: string) => {
      if (captured === "当前节点" || /^.+\s+#\d+$/.test(captured) || captured.includes("***")) {
        return full;
      }
      return `${prefix}${fallbackLabel}${suffix}`;
    }
  );

  // 3. 收集全部节点的账号别名、SSH 主机/用户与 Colab 端点做最终脱敏扫描
  const extraTargets: PrivacyMaskTarget[] = [];
  for (const node of candidates) {
    if (node.account_alias?.trim()) extraTargets.push({ value: node.account_alias, kind: "alias" });
    if (node.ssh_user?.trim()) extraTargets.push({ value: node.ssh_user, kind: "user" });
    if (node.ssh_host?.trim()) extraTargets.push({ value: node.ssh_host, kind: "sensitive" });
    if (node.colab_endpoint?.trim()) extraTargets.push({ value: node.colab_endpoint, kind: "sensitive" });
  }
  return maskPrivacyText(out, true, extraTargets);
}

/**
 * 邮箱地址专用脱敏打码（保留前缀首尾字符与域名）
 */
export function maskEmail(email: string | null | undefined, enabled = true): string {
  const text = (email ?? "").trim();
  if (!text) return "--";
  if (!enabled) return text;
  const atIndex = text.indexOf("@");
  if (atIndex <= 0 || text.lastIndexOf("@") !== atIndex) return "***";
  const local = Array.from(text.slice(0, atIndex));
  return local.slice(0, local.length <= 2 ? 1 : 2).join("") + "***" + text.slice(atIndex);
}

export interface PrivacyMaskTarget {
  value?: string | null;
  kind?: "alias" | "sensitive" | "email" | "user";
}

const PRIVACY_EMAIL_RE = /\b[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}\b/g;
const PRIVACY_COLAB_ENDPOINT_RE = /\bm-(?:s|hm|tpu|gpu)-[A-Za-z0-9_-]{4,}\b/g;
const PRIVACY_URL_RE = /\b(?:https?|wss?|socks5h?|socks4|ssh):\/\/[^\s'"<>（）()「」【】，。；]+/gi;
const PRIVACY_IPV4_RE = /\b(?:\d{1,3}\.){3}\d{1,3}\b/g;
const PRIVACY_IPV6_RE = /(?<![A-Za-z0-9_:])(?:[0-9a-f]{0,4}:){2,7}(?:(?:\d{1,3}\.){3}\d{1,3}|[0-9a-f]{0,4})(?![A-Za-z0-9_:])/gi;
const PRIVACY_QUOTED_ENTITY_RE = /(账号筛选|账号|节点|订阅|主机|自有主机|显卡|独立代理|代理)「([^」]{1,120})」/g;

function maskUrlForPrivacy(rawUrl: string): string {
  try {
    const u = new URL(rawUrl);
    const hostMasked = maskSensitive(u.hostname, true, 2, 3);
    const portPart = u.port ? `:${u.port}` : "";
    const authPart = u.username || u.password ? "***@" : "";
    return `${u.protocol}//${authPart}${hostMasked}${portPart}`;
  } catch {
    return maskSensitive(rawUrl, true, 6, 4);
  }
}

// 用户主动查看密钥的专用控件不经过此函数；错误、日志与全局通知不能泄露可直接使用的凭据。
export function redactUiSecrets(text: string | null | undefined): string {
  if (!text) return "";
  return text
    .replace(/(\bBearer\s+)[^\s"',;，；<>）)]+/gi, "$1***")
    .replace(/((?:["']?)(?:refresh[_-]?token|access[_-]?token|id[_-]?token|client[_-]?secret|api[_-]?key|password|private[_-]?key|authorization|token)(?:["']?)\s*[:=]\s*)(?:"[^"]*"|'[^']*'|[^\s,;，；<>）)]+)/gi, "$1***")
    .replace(/\b(?:sk-[A-Za-z0-9_-]{6,}|hf_[A-Za-z0-9]{6,}|ya29\.[A-Za-z0-9._-]{6,}|gh[a-z]_[A-Za-z0-9_-]{6,})\b/gi, "***")
    .replace(/(\b(?:https?|wss?|socks5h?|socks4|ssh):\/\/)[^\s/@<>"']+@/gi, "$1***@");
}

function maskIpv6Literal(value: string): string {
  if (value === "::1" || value === "::") return value;
  try {
    // 验证真实 IPv6，不能误遮盖正常时间 12:34:56 或版本号。
    new URL("http://[" + value + "]/");
    return "[IPv6已隐藏]";
  } catch {
    return value;
  }
}

/**
 * 面向日志正文、吐司回执与错误提示的统一录屏隐私脱敏管道
 */
export function maskPrivacyText(
  text: string | null | undefined,
  enabled = true,
  targets: ReadonlyArray<PrivacyMaskTarget> = []
): string {
  if (!text) return "";
  if (!enabled) return text;
  let out = redactUiSecrets(text);

  // 先按长度降序替换调用方已知的账号别名、节点名、订阅名、主机与用户名
  const normalized = targets
    .map((item) => ({
      raw: (item.value ?? "").trim(),
      kind: item.kind ?? "alias"
    }))
    .filter((item) => item.raw.length > 0)
    .sort((a, b) => b.raw.length - a.raw.length);

  const seen = new Set<string>();
  for (const item of normalized) {
    const dedupKey = `${item.kind}:${item.raw}`;
    if (seen.has(dedupKey)) continue;
    seen.add(dedupKey);
    let replacement = "";
    if (item.kind === "email") replacement = maskEmail(item.raw, true);
    else if (item.kind === "user") replacement = "***";
    else if (item.kind === "sensitive") replacement = maskSensitive(item.raw, true);
    else replacement = maskAccountAlias(item.raw, true);
    if (replacement && out.includes(item.raw)) {
      // 短别名只匹配独立词，保留 CUDA、12.1、10/31、1% 等诊断信息。
      out = /^[A-Za-z0-9]{1,3}$/.test(item.raw)
        ? out.replace(/[A-Za-z0-9]+(?:[./]\d+)*%?/g, word => word === item.raw ? replacement : word)
        : out.split(item.raw).join(replacement);
    }
  }

  // 再对正文中的网址、邮箱、云端运行时标识、网际协议地址与书名号实体兜底脱敏
  out = out.replace(PRIVACY_URL_RE, (m) => maskUrlForPrivacy(m));
  out = out.replace(PRIVACY_EMAIL_RE, (m) => maskEmail(m, true));
  out = out.replace(PRIVACY_COLAB_ENDPOINT_RE, (m) => maskSensitive(m, true, 4, 2));
  out = out.replace(PRIVACY_IPV6_RE, maskIpv6Literal);
  out = out.replace(PRIVACY_IPV4_RE, (m) => (m === "127.0.0.1" || m === "0.0.0.0" ? m : maskSensitive(m, true, 3, 2)));
  out = out.replace(PRIVACY_QUOTED_ENTITY_RE, (full, prefix: string, inner: string) => {
    if (inner.includes("****")) return full;
    return `${prefix}「${maskAccountAlias(inner, true)}」`;
  });

  return out;
}

/** At the final toast boundary secrets are always removed; screen-recording privacy additionally masks identifiers. */
export function safeToastText(text: string | undefined, privacy: boolean): string {
  return privacy ? maskPrivacyText(text, true) : redactUiSecrets(text);
}

/** OAuth 回调是一次性凭据，即使关闭录屏遮罩，也不能在错误回执中回显。 */
export function redactOAuthCode(message: string | undefined, rawCode: string): string {
  let out = redactUiSecrets(message);
  const raw = rawCode.trim();
  const candidates = [raw];
  try {
    const code = new URL(raw).searchParams.get("code");
    if (code) candidates.push(code, encodeURIComponent(code));
  } catch { /* 支持直接粘贴授权码 */ }
  for (const value of candidates) {
    if (value.length >= 4) out = out.split(value).join("***");
  }
  // 对后端回显的完整回调链接再做兜底，不影响普通错误码 error_code。
  return out.replace(/([?&]code=)[^&\s"'<>,，；]+/gi, "$1***");
}

/**
 * 跨环境安全剪贴板复制（优先现代异步接口，非加密上下文自动降级传统选区复制）
 */
export async function copyToClipboard(text: string): Promise<boolean> {
  if (!text) return false;
  if (typeof navigator !== "undefined" && navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // 权限受限或剪贴板被策略阻止时自动进入降级路径
    }
  }
  if (typeof document === "undefined") {
    return false;
  }
  const textarea = document.createElement("textarea");
  textarea.value = text;
  textarea.setAttribute("readonly", "readonly");
  textarea.style.position = "fixed";
  textarea.style.top = "-9999px";
  textarea.style.left = "-9999px";
  textarea.style.opacity = "0";
  document.body.appendChild(textarea);
  textarea.focus();
  textarea.select();
  let ok = false;
  try {
    ok = document.execCommand("copy");
  } catch {
    ok = false;
  } finally {
    document.body.removeChild(textarea);
  }
  return ok;
}
