import type { components } from "@/shared/api/schema.generated";
import { formatDateTime } from "@/shared/utils/format";

// 空字符串沿用全部档位，null 专指确实没有显卡档位的流水。
export type LedgerGpuFilter = string | null;

/** 向后兼容后端新增的今日官方确认 vs 本地停机暂估拆解字段 */
export type LedgerSummaryWithEstimate = components["schemas"]["LedgerSummaryOut"] & {
  today_official_consumed_cu?: number;
  today_estimated_consumed_cu?: number;
  today_includes_estimate?: boolean;
};

export interface LedgerTodaySummaryMeta {
  /** 今日卡片底部口径说明（绝不将含本地停机暂估的总计笼统标为“真实云端实扣”） */
  caption: string;
  /** 官方已确认与本地停机暂估拆解明细（仿真模式或无拆解时为空字符串） */
  breakdownText: string;
  /** 是否包含待官方核对的停机估算 */
  includesEstimate: boolean;
}

/** 统一核算账本页「今日已耗算力」卡片的统计口径标签与官方/暂估拆解 */
export function resolveLedgerTodaySummaryMeta(
  summary: Partial<LedgerSummaryWithEstimate> | null | undefined,
  mode: "live" | "simulation" | string
): LedgerTodaySummaryMeta {
  if (mode === "simulation") {
    return {
      caption: "仿真演练 · 按 UTC 统计",
      breakdownText: "",
      includesEstimate: false
    };
  }

  const hasOfficialField =
    typeof summary?.today_official_consumed_cu === "number" &&
    Number.isFinite(summary.today_official_consumed_cu);
  const hasEstimatedField =
    typeof summary?.today_estimated_consumed_cu === "number" &&
    Number.isFinite(summary.today_estimated_consumed_cu);
  const estimatedCu = hasEstimatedField ? Math.max(0, summary!.today_estimated_consumed_cu!) : 0;
  const officialCu = hasOfficialField
    ? Math.max(0, summary!.today_official_consumed_cu!)
    : Math.max(0, Number(summary?.today_consumed_cu ?? 0) - estimatedCu);
  const includesEstimate = Boolean(summary?.today_includes_estimate) || estimatedCu > 0;

  if (includesEstimate) {
    const breakdownText =
      hasOfficialField || hasEstimatedField
        ? `官方已确认 ${formatLedgerAmount(officialCu)} · 停机暂估 ${formatLedgerAmount(estimatedCu)}`
        : "";
    return {
      caption: "本地净记账（含待官方核对的停机估算） · 按 UTC 统计",
      breakdownText,
      includesEstimate: true
    };
  }

  if (hasOfficialField || hasEstimatedField || summary?.today_includes_estimate === false) {
    return {
      caption: "真实云端 · 官方已确认（按 UTC 统计）",
      breakdownText: "",
      includesEstimate: false
    };
  }

  // 旧版接口尚未区分官方与暂估字段时，保守标明本地净记账语义，避免将潜在停机估算误标为“真实云端实扣”
  return {
    caption: "本地净记账（含停机估算，以官方核对为准） · 按 UTC 统计",
    breakdownText: "",
    includesEstimate: false
  };
}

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
