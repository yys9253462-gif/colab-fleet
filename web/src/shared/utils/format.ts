// 星穹算力台二代统一中文格式化、隐私打码与安全剪贴板工具库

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

function parseDateSafe(input: string | number | Date | null | undefined): Date | null {
  if (input === null || input === undefined || input === "") {
    return null;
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

/**
 * 邮箱地址专用脱敏打码（保留前缀首尾字符与域名）
 */
export function maskEmail(email: string | null | undefined, enabled = true): string {
  const text = (email ?? "").trim();
  if (!text) return "--";
  if (!enabled) return text;
  const atIndex = text.indexOf("@");
  if (atIndex <= 0) {
    return maskSensitive(text, true, 2, 2);
  }
  const local = text.slice(0, atIndex);
  const domain = text.slice(atIndex);
  const maskedLocal =
    local.length <= 2
      ? `${local.slice(0, 1)}***`
      : `${local.slice(0, 2)}***${local.slice(-1)}`;
  return `${maskedLocal}${domain}`;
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
