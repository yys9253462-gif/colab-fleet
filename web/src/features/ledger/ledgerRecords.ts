import type { components } from "@/shared/api/schema.generated";
import { formatDateTime, parseUtcTimestamp } from "@/shared/utils/format";

// 空字符串沿用全部档位，null 专指确实没有显卡档位的流水。
export type LedgerGpuFilter = string | null;

type AccountOut = components["schemas"]["AccountOut"];
type AccountSpendStat = components["schemas"]["AccountSpendStat"];
type LedgerRecordOut = components["schemas"]["LedgerRecordOut"];

/** 向后兼容后端新增的今日拆解、余额覆盖完整度与全量流水筛选账号字段 */
export type LedgerSummaryWithEstimate = components["schemas"]["LedgerSummaryOut"] & {
  today_official_consumed_cu?: number;
  today_estimated_consumed_cu?: number;
  today_includes_estimate?: boolean;
  balance_partial?: boolean;
  known_balance_accounts?: number;
  unknown_balance_accounts?: number;
  filter_accounts?: AccountSpendStat[] | null;
  record_accounts?: AccountSpendStat[] | null;
};

export interface LedgerTodaySummaryMeta {
  /** 今日卡片底部口径说明（绝不将含本地停机暂估/冲回的总计笼统标为“真实云端实扣”） */
  caption: string;
  /** 官方已确认与本地停机暂估/冲回带符号拆解明细（仿真模式或无拆解时为空字符串） */
  breakdownText: string;
  /** 是否包含待官方核对的停机估算或跨日估算冲回净额 */
  includesEstimate: boolean;
  /** 当日官方已确认净消耗（数值，便于核算加总一致） */
  officialCu?: number;
  /** 当日停机估算或冲回带符号净额（严禁钳零） */
  estimatedCu?: number;
}

const ESTIMATE_EPSILON = 1e-9;

/** 统一核算账本页「今日已耗算力」卡片的统计口径标签与带符号官方/暂估冲回拆解 */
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
  const hasTotalField =
    typeof summary?.today_consumed_cu === "number" &&
    Number.isFinite(summary.today_consumed_cu);

  // 严禁将负的跨 UTC 日停机估算冲回净额钳零，保留完整正负号确保 拆解加总 === today_consumed_cu
  const rawEstimated = hasEstimatedField ? summary!.today_estimated_consumed_cu! : 0;
  const estimatedCu = Math.abs(rawEstimated) <= ESTIMATE_EPSILON ? 0 : rawEstimated;
  const rawOfficial = hasOfficialField
    ? summary!.today_official_consumed_cu!
    : hasTotalField
    ? summary!.today_consumed_cu! - estimatedCu
    : 0;
  const officialCu = Math.abs(rawOfficial) <= ESTIMATE_EPSILON ? 0 : rawOfficial;
  const includesEstimate =
    Boolean(summary?.today_includes_estimate) || Math.abs(estimatedCu) > ESTIMATE_EPSILON;

  if (includesEstimate) {
    const isNegativeOffset = estimatedCu < -ESTIMATE_EPSILON;
    const breakdownText =
      hasOfficialField || hasEstimatedField
        ? isNegativeOffset
          ? `官方已确认 ${formatLedgerAmount(officialCu)} · 停机估算冲回 ${formatLedgerAmount(estimatedCu)}`
          : `官方已确认 ${formatLedgerAmount(officialCu)} · 停机暂估 ${formatLedgerAmount(estimatedCu)}`
        : "";
    return {
      caption: isNegativeOffset
        ? "本地净记账（含跨日停机估算冲回净额） · 按 UTC 统计"
        : "本地净记账（含待官方核对的停机估算） · 按 UTC 统计",
      breakdownText,
      includesEstimate: true,
      officialCu,
      estimatedCu
    };
  }

  if (hasOfficialField || hasEstimatedField || summary?.today_includes_estimate === false) {
    return {
      caption: "真实云端 · 官方已确认（按 UTC 统计）",
      breakdownText: "",
      includesEstimate: false,
      officialCu,
      estimatedCu: 0
    };
  }

  // 旧版接口尚未区分官方与暂估字段时，保守标明本地净记账语义，避免将潜在停机估算误标为“真实云端实扣”
  return {
    caption: "本地净记账（含停机估算，以官方核对为准） · 按 UTC 统计",
    breakdownText: "",
    includesEstimate: false
  };
}

export type LedgerCategoryCode =
  | "official_confirmed"
  | "local_stop_estimate"
  | "estimate_offset"
  | "balance_adjustment"
  | "simulation"
  | "unknown";

export type LedgerCategoryTone = "success" | "warning" | "info" | "neutral";

export interface LedgerRecordCategoryMeta {
  code: LedgerCategoryCode;
  /** 表格与窄屏卡片展示的简明统计口径徽标 */
  badgeLabel: string;
  /** 展开详情与复制使用的完整财务口径说明（非敏感，隐私开启时仍可区分官方实扣与本地暂估） */
  detailLabel: string;
  tone: LedgerCategoryTone;
}

const LEDGER_CATEGORY_MAP: Record<Exclude<LedgerCategoryCode, "unknown">, LedgerRecordCategoryMeta> = {
  official_confirmed: {
    code: "official_confirmed",
    badgeLabel: "官方实扣",
    detailLabel: "谷歌官方已确认实扣",
    tone: "info"
  },
  local_stop_estimate: {
    code: "local_stop_estimate",
    badgeLabel: "本地暂估",
    detailLabel: "本地停机估算（待官方对账）",
    tone: "warning"
  },
  estimate_offset: {
    code: "estimate_offset",
    badgeLabel: "冲回对账",
    detailLabel: "停机估算冲回",
    tone: "success"
  },
  balance_adjustment: {
    code: "balance_adjustment",
    badgeLabel: "余额调整",
    detailLabel: "账号余额调整（原因未确认）",
    tone: "neutral"
  },
  simulation: {
    code: "simulation",
    badgeLabel: "仿真记账",
    detailLabel: "仿真演练记账",
    tone: "neutral"
  }
};

/**
 * 解析单条账本流水的非敏感统计口径分类：
 * 优先消费后端 accounting_category；旧接口缺字段时仅基于余额调整、模式及已知备注前缀做保守识别，绝不把任意未知流水默认标为官方实扣。
 */
export function resolveLedgerRecordCategory(
  row: Pick<LedgerRecordOut, "mode" | "note" | "balance_adjustment_cu" | "accounting_category"> | null | undefined
): LedgerRecordCategoryMeta {
  const rawCode = (row?.accounting_category ?? "").trim().toLowerCase();
  if (rawCode && rawCode in LEDGER_CATEGORY_MAP) {
    return LEDGER_CATEGORY_MAP[rawCode as Exclude<LedgerCategoryCode, "unknown">];
  }
  if (row && typeof row.balance_adjustment_cu === "number" && Math.abs(row.balance_adjustment_cu) > ESTIMATE_EPSILON) {
    return LEDGER_CATEGORY_MAP.balance_adjustment;
  }
  if (row?.mode === "simulation") {
    return LEDGER_CATEGORY_MAP.simulation;
  }
  const note = (row?.note ?? "").trim();
  if (note.startsWith("节点停机估算")) {
    return LEDGER_CATEGORY_MAP.local_stop_estimate;
  }
  if (note.startsWith("停机估算冲回")) {
    return LEDGER_CATEGORY_MAP.estimate_offset;
  }
  if (note.startsWith("谷歌官方账单余额同步实扣")) {
    return LEDGER_CATEGORY_MAP.official_confirmed;
  }
  return {
    code: "unknown",
    badgeLabel: "口径待确认",
    detailLabel: "统计口径未标注（请以官方对账为准）",
    tone: "neutral"
  };
}

export type PoolBalanceCoverageState =
  | "simulation"
  | "unloaded"
  | "error"
  | "all_unknown"
  | "partial"
  | "complete";

export interface PoolBalanceCoverage {
  state: PoolBalanceCoverageState;
  /** 余额主卡片标题（部分未公开时严禁标为“全池剩余计算单元”，统一标为“已知余额合计”） */
  cardTitle: string;
  /** 是否存在未公开余额账号导致当前数值仅为部分合计 */
  isPartial: boolean;
  /** 是否全部活跃算力账号均未公开余额 */
  allUnknown: boolean;
  knownCount: number;
  unknownCount: number;
  /** 全未公开时的主值占位符（待核实 / 未公开） */
  maskLabel: string;
  /** 针对部分已知、全未知或未加载态的清晰范围提示 */
  coverageNote: string;
}

const DISABLED_ACCOUNT_STATUSES = new Set(["frozen", "paused", "disabled", "expired"]);

export interface PoolBalanceCoverageInput {
  mode: "live" | "simulation" | string;
  summary?: Partial<Pick<
    LedgerSummaryWithEstimate,
    "balance_partial" | "known_balance_accounts" | "unknown_balance_accounts" | "total_cu_remaining" | "total_cu_balance"
  >> | null;
  accounts?: ReadonlyArray<Pick<AccountOut, "role" | "status" | "cu_balance_reported" | "cli_managed" | "cli_web_oauth">> | null;
  accountsLoaded?: boolean;
  accountsError?: boolean;
  knownRemainingCu?: number;
}

/**
 * 账本页与总览页同源余额完整度判定：
 * 优先消费后端 balance_partial / known_balance_accounts / unknown_balance_accounts，缺失时基于活跃非存储账号列表本地兜底，
 * 杜绝将“部分已知余额合计（含 0）”误呈现为完整全池总额。
 */
export function resolvePoolBalanceCoverage(input: PoolBalanceCoverageInput): PoolBalanceCoverage {
  const activeAccounts = (input.accounts ?? []).filter(
    (acc) => acc.role !== "storage" && !DISABLED_ACCOUNT_STATUSES.has((acc.status || "").toLowerCase())
  );
  const localUnknown = activeAccounts.filter((acc) => acc.cu_balance_reported === false).length;
  const localKnown = activeAccounts.filter((acc) => acc.cu_balance_reported !== false).length;
  const maskLabel = activeAccounts.some((acc) => acc.cli_managed && !acc.cli_web_oauth) ? "待核实" : "未公开";

  if (input.mode === "simulation") {
    return {
      state: "simulation",
      cardTitle: "全池真实余额参考",
      isPartial: false,
      allUnknown: false,
      knownCount: localKnown,
      unknownCount: localUnknown,
      maskLabel,
      coverageNote: ""
    };
  }

  const hasBackendKnown =
    typeof input.summary?.known_balance_accounts === "number" &&
    Number.isFinite(input.summary.known_balance_accounts) &&
    input.summary.known_balance_accounts >= 0;
  const hasBackendUnknown =
    typeof input.summary?.unknown_balance_accounts === "number" &&
    Number.isFinite(input.summary.unknown_balance_accounts) &&
    input.summary.unknown_balance_accounts >= 0;
  const hasBackendPartial = typeof input.summary?.balance_partial === "boolean";
  const hasBackendMeta = hasBackendKnown || hasBackendUnknown || hasBackendPartial;

  if (!hasBackendMeta && input.accountsError) {
    return {
      state: "error",
      cardTitle: "全池剩余计算单元",
      isPartial: false,
      allUnknown: false,
      knownCount: 0,
      unknownCount: 0,
      maskLabel: "未公开",
      coverageNote: "账号余额覆盖范围加载失败，待核对"
    };
  }

  if (!hasBackendMeta && input.accountsLoaded === false) {
    return {
      state: "unloaded",
      cardTitle: "全池剩余计算单元",
      isPartial: false,
      allUnknown: false,
      knownCount: 0,
      unknownCount: 0,
      maskLabel: "未公开",
      coverageNote: ""
    };
  }

  const knownCount = hasBackendKnown ? Math.round(input.summary!.known_balance_accounts!) : localKnown;
  let unknownCount = hasBackendUnknown ? Math.round(input.summary!.unknown_balance_accounts!) : localUnknown;
  if (input.summary?.balance_partial === true && unknownCount <= 0) {
    unknownCount = Math.max(1, localUnknown);
  }

  // 当已确知有效计算账号中无任何已公开余额（known === 0 && unknown > 0）时，
  // 即使后端同步标记了 balance_partial: true，也必须优先判定为全未知（all_unknown），
  // 绝不能把全未公开压成“已知余额合计”或展示数值 0。
  const knownCountAuthoritative =
    hasBackendKnown || activeAccounts.length > 0 || input.accountsLoaded === true;
  if (unknownCount > 0 && knownCount === 0 && knownCountAuthoritative) {
    return {
      state: "all_unknown",
      cardTitle: "全池剩余计算单元",
      isPartial: false,
      allUnknown: true,
      knownCount: 0,
      unknownCount,
      maskLabel,
      coverageNote: `${unknownCount} 个活跃算力账号余额未公开，请在官方控制台核对`
    };
  }

  if (unknownCount > 0 || input.summary?.balance_partial === true) {
    const remaining =
      typeof input.knownRemainingCu === "number" && Number.isFinite(input.knownRemainingCu)
        ? input.knownRemainingCu
        : input.summary?.total_cu_remaining ?? input.summary?.total_cu_balance ?? 0;
    const zeroHint = remaining <= ESTIMATE_EPSILON ? "，不代表全池余额耗尽" : "";
    return {
      state: "partial",
      cardTitle: "已知余额合计",
      isPartial: true,
      allUnknown: false,
      knownCount,
      unknownCount,
      maskLabel,
      coverageNote: `已知余额合计（另有 ${unknownCount} 个账号未公开，非完整全池总额${zeroHint}）`
    };
  }

  return {
    state: "complete",
    cardTitle: "全池剩余计算单元",
    isPartial: false,
    allUnknown: false,
    knownCount,
    unknownCount: 0,
    maskLabel,
    coverageNote: ""
  };
}

export interface LedgerFilterAccountOption {
  account_id: string;
  account_alias: string;
  consumed_cu: number;
  records_count: number;
  /** records_count 是否反映包含调账在内的完整可查询流水笔数 */
  count_known: boolean;
  /** 账号来源标记：backend_all / spend_summary / observed_records / directory */
  source: "backend_all" | "spend_summary" | "observed_records" | "directory";
}

export interface MergeLedgerFilterAccountsInput {
  /** 后端若新增的完整流水账号候选（含仅余额调整与历史已删除账号） */
  backendFilterAccounts?: ReadonlyArray<AccountSpendStat> | null;
  /** 后端按账号消费分布（排除 balance_adjustment_cu != 0） */
  byAccount?: ReadonlyArray<AccountSpendStat> | null;
  /** 当前明细表已加载到的流水中出现的账号（含仅调账与历史已删除账号） */
  observedRecords?: ReadonlyArray<Pick<LedgerRecordOut, "account_id" | "account_alias" | "balance_adjustment_cu">> | null;
  /** 当前全部已加载流水是否覆盖了全量匹配结果（total <= items.length 且未按账号过滤） */
  observedRecordsComplete?: boolean;
  /** 托管账号目录（补齐最新别名及尚未翻页到的仅调账账号） */
  directoryAccounts?: ReadonlyArray<Pick<AccountOut, "id" | "alias">> | null;
}

/**
 * 合并账本明细筛选的正常账号候选清单：
 * 保持消费统计 by_account 不混入余额调整，同时确保仅含 balance_adjustment_cu 调账流水的账号与历史已删除账号均可从正常下拉选中。
 */
export function mergeLedgerFilterAccounts(
  input: MergeLedgerFilterAccountsInput
): LedgerFilterAccountOption[] {
  const byId = new Map<string, LedgerFilterAccountOption>();
  const directoryAliasMap = new Map<string, string>();
  for (const acc of input.directoryAccounts ?? []) {
    const id = (acc.id ?? "").trim();
    if (!id) continue;
    if (acc.alias?.trim()) directoryAliasMap.set(id, acc.alias.trim());
  }

  // 1. 优先消费后端权威完整筛选账号清单（如已提供）
  for (const item of input.backendFilterAccounts ?? []) {
    const id = (item.account_id ?? "").trim();
    if (!id) continue;
    byId.set(id, {
      account_id: id,
      account_alias: item.account_alias?.trim() || directoryAliasMap.get(id) || id,
      consumed_cu: item.consumed_cu ?? 0,
      records_count: Math.max(0, Number(item.records_count) || 0),
      count_known: true,
      source: "backend_all"
    });
  }

  // 2. 合并消费分布统计账号（仅在后端未提供完整筛选清单时作为主来源）
  for (const item of input.byAccount ?? []) {
    const id = (item.account_id ?? "").trim();
    if (!id) continue;
    if (!byId.has(id)) {
      byId.set(id, {
        account_id: id,
        account_alias: item.account_alias?.trim() || directoryAliasMap.get(id) || id,
        consumed_cu: item.consumed_cu ?? 0,
        records_count: Math.max(0, Number(item.records_count) || 0),
        count_known: true,
        source: "spend_summary"
      });
    } else if (!byId.get(id)!.account_alias && item.account_alias?.trim()) {
      byId.get(id)!.account_alias = item.account_alias.trim();
    }
  }

  // 3. 合并当前已加载流水中出现的所有账号（捕获仅有余额调整流水的账号与已删除历史账号）
  const observedCounts = new Map<string, { alias: string; total: number; adjCount: number }>();
  for (const rec of input.observedRecords ?? []) {
    const id = (rec.account_id ?? "").trim();
    if (!id) continue;
    const cur = observedCounts.get(id) ?? { alias: "", total: 0, adjCount: 0 };
    cur.total += 1;
    if (typeof rec.balance_adjustment_cu === "number" && Math.abs(rec.balance_adjustment_cu) > ESTIMATE_EPSILON) {
      cur.adjCount += 1;
    }
    if (!cur.alias && rec.account_alias?.trim()) {
      cur.alias = rec.account_alias.trim();
    }
    observedCounts.set(id, cur);
  }
  for (const [id, obs] of observedCounts.entries()) {
    const existing = byId.get(id);
    if (!existing) {
      byId.set(id, {
        account_id: id,
        account_alias: obs.alias || directoryAliasMap.get(id) || id,
        consumed_cu: 0,
        records_count: obs.total,
        count_known: Boolean(input.observedRecordsComplete),
        source: "observed_records"
      });
    } else if (existing.source === "spend_summary" && obs.adjCount > 0) {
      // 该账号既有消费流水又有余额调整流水，若当前流水已完整加载则直接更新为含调账的精确总笔数
      if (input.observedRecordsComplete) {
        existing.records_count = obs.total;
        existing.count_known = true;
      } else {
        existing.records_count = Math.max(existing.records_count, obs.total);
        existing.count_known = false;
      }
    }
  }

  // 4. 补入正常账号目录中尚未出现的账号（确保仅调账流水位于后续页码时也能从初始“全部账号”直接选到）
  for (const acc of input.directoryAccounts ?? []) {
    const id = (acc.id ?? "").trim();
    if (!id || byId.has(id)) continue;
    byId.set(id, {
      account_id: id,
      account_alias: acc.alias?.trim() || id,
      consumed_cu: 0,
      records_count: 0,
      count_known: false,
      source: "directory"
    });
  }

  return Array.from(byId.values());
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
  // 统一走严格 UTC 解析器：支持无时区 T/空格 SQLite 历史时间、逗号小数、小写 z 及明确偏移，并拒绝非法日历顺延。
  const parsed = parseUtcTimestamp(raw);
  return parsed ? formatDateTime(parsed) : "--";
}
