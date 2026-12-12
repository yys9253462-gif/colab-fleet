import { formatDateTime } from "@/shared/utils/format";

// 空字符串沿用全部档位，null 专指确实没有显卡档位的流水。
export type LedgerGpuFilter = string | null;

export function ledgerRecordParams(mode: string, days: number, accountId: string, gpu: LedgerGpuFilter): URLSearchParams {
  const params = new URLSearchParams({ mode, days: String(days) });
  if (accountId) params.set("account_id", accountId);
  if (gpu === null) params.set("gpu_unassigned", "true");
  else if (gpu) params.set("gpu_type", gpu);
  return params;
}

const amountFormat = new Intl.NumberFormat("zh-CN", { minimumFractionDigits: 2, maximumFractionDigits: 4 });

export function formatLedgerAmount(value: number): string {
  return Number.isFinite(value) ? amountFormat.format(value) : "--";
}

export function formatRecordTime(raw: string | null | undefined): string {
  // SQLite 的无时区时间按 UTC 入账，显式标注后再转换为浏览器本地时间。
  const stamp = raw?.trim() ?? "";
  const sqliteUTC = /^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}(?:\.\d+)?$/;
  return formatDateTime(sqliteUTC.test(stamp) ? stamp.replace(" ", "T") + "Z" : stamp);
}
