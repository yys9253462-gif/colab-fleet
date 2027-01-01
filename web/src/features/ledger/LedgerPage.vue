<script setup lang="ts">
// 算力账本与系统审计主页面（双口径切换、折线/峰值柱状图切换、账单导出、脱敏审计导出与历史清理）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  BarChart3,
  Cloud,
  Coins,
  Cpu,
  FlaskConical,
  Download,
  FileJson,
  Flame,
  LineChart,
  ReceiptText,
  RefreshCw,
  ShieldCheck,
  Trash2,
  TriangleAlert,
  Users
} from "lucide-vue-next";
import { apiFetch, getStoredToken, handleUnauthorizedResponse, resolveApiUrl } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";
import MiniLineChart, { type ChartDataPoint } from "@/shared/components/MiniLineChart.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import BeginnerTipBanner from "@/features/onboarding/BeginnerTipBanner.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { triggerBlobDownload } from "@/shared/utils/download";
import { formatCu, formatCuRate, formatRunwayHoursText, maskAccountAlias } from "@/shared/utils/format";
import { handleTabListKeydown } from "@/shared/utils/useTabKeyboard";
import AuditLogsTable from "./AuditLogsTable.vue";
import LedgerRecordsTable from "./LedgerRecordsTable.vue";
import {
  formatLedgerAmount,
  ledgerRecordParams,
  mergeLedgerFilterAccounts,
  resolveLedgerTodaySummaryMeta,
  resolvePoolBalanceCoverage,
  type LedgerGpuFilter,
  type LedgerSummaryWithEstimate
} from "./ledgerRecords";

type AccountListSummary = components["schemas"]["AccountListSummary"];
type LedgerSummaryOut = LedgerSummaryWithEstimate;
type LedgerRecordOut = components["schemas"]["LedgerRecordOut"];
type AuditExportOut = components["schemas"]["AuditExportOut"];
type SystemSettingsOut = components["schemas"]["SystemSettingsOut"];

interface PruneLedgerResult {
  ok: boolean;
  deleted_count: number;
  message?: string;
}

const route = useRoute();
const router = useRouter();
const ui = useUiStore();
const queryClient = useQueryClient();

// 复用主壳层已缓存的系统设置，自动对齐当前全局运行模式（彻底根治演练模式默认查 live 看空 BUG）
const settingsQuery = useQuery({
  queryKey: ["system-settings"],
  queryFn: () => apiFetch<SystemSettingsOut>("/api/settings"),
  staleTime: 30_000
});

const userPickedMode = ref(false);
const mode = ref<"live" | "simulation">(
  settingsQuery.data.value?.mode === "simulation" ? "simulation" : "live"
);
let syncingServerMode = false;
const modeResolved = computed(
  () => userPickedMode.value || settingsQuery.isSuccess.value || settingsQuery.isError.value
);

watch(
  () => settingsQuery.data.value?.mode,
  (serverMode) => {
    if (userPickedMode.value || !serverMode) return;
    const nextMode = serverMode === "simulation" ? "simulation" : "live";
    if (mode.value !== nextMode) {
      // 首次从系统设置对齐运行模式（如演练模式）时保留 URL 传入的账号钻取参数
      syncingServerMode = true;
      mode.value = nextMode;
    }
  },
  { immediate: true }
);

function selectMode(next: "live" | "simulation"): void {
  syncingServerMode = false;
  userPickedMode.value = true;
  mode.value = next;
}
const days = ref<7 | 30 | 90>(30);
const chartVariant = ref<"line" | "bar">("bar");
const breakdownTab = ref<"gpu" | "account">("gpu");
const detailTab = ref<"records" | "audit">(route.query.tab === "audit" ? "audit" : "records");
const auditAction = ref("");
const auditStatus = ref("");
const routeAccount = computed<string>(() =>
  typeof route.query.account === "string" ? route.query.account.trim() : ""
);
const drillAccountId = ref<string>(routeAccount.value);
const routeGpu = computed<LedgerGpuFilter>(() =>
  typeof route.query.gpu === "string" && route.query.gpu ? route.query.gpu : route.query.gpu_unassigned === "true" ? null : ""
);
const drillGpuType = ref<LedgerGpuFilter>(routeGpu.value);

watch(
  () => route.query.tab,
  (rawTab) => {
    if (rawTab === "audit" || rawTab === "records") {
      detailTab.value = rawTab;
    }
  }
);

watch(routeAccount, (nextAcc, prevAcc) => {
  if (nextAcc) {
    drillAccountId.value = nextAcc;
    detailTab.value = "records";
  } else if (prevAcc) {
    // URL 中的账号深链参数被移除或清空（例如点击侧栏普通账本入口或浏览器后退），同步清空旧账号筛选
    drillAccountId.value = "";
  }
});

watch(routeGpu, (gpu) => {
  drillGpuType.value = gpu;
  if (gpu !== "") detailTab.value = "records";
});

function toggleGpuDrill(gpuType: LedgerGpuFilter): void {
  drillGpuType.value = drillGpuType.value === gpuType ? "" : gpuType;
  detailTab.value = "records";
}

function toggleAccountDrill(accountId: string): void {
  drillAccountId.value = drillAccountId.value === accountId ? "" : accountId;
  detailTab.value = "records";
}

const exportingCsv = ref(false);
const exportingAudit = ref(false);
const pruneOpen = ref(false);
const pruneDays = ref(90);

const summaryQuery = useQuery({
  queryKey: computed(() => ["ledger-summary", mode.value, days.value]),
  enabled: modeResolved,
  queryFn: () =>
    apiFetch<LedgerSummaryOut>(`/api/ledger/summary?mode=${mode.value}&days=${days.value}`)
});

// 复用全局账号列表缓存判断全池活跃算力账号是否全部未公开余额，与顶栏/总览保持同源掩码口径
const accountsSummaryQuery = useQuery({
  queryKey: ["accounts-summary"],
  enabled: modeResolved,
  queryFn: () => apiFetch<AccountListSummary>("/api/accounts"),
  staleTime: 15_000
});

// TanStack Query v5 在 enabled=false 期间 isLoading 为 false，必须叠加 !modeResolved 防止冷启空态→骨架屏→数据双闪烁
const summaryPending = computed(() => !modeResolved.value || summaryQuery.isLoading.value);
const summary = computed(() => summaryQuery.data.value);

const DISABLED_ACCOUNT_STATUSES = new Set(["frozen", "paused", "disabled", "expired"]);
const activeBalanceAccounts = computed(() =>
  (accountsSummaryQuery.data.value?.items ?? []).filter(
    (acc) => acc.role !== "storage" && !DISABLED_ACCOUNT_STATUSES.has((acc.status || "").toLowerCase())
  )
);

// 与顶栏及账号池保持 100% 同源口径：优先消费后端统一后的 total_cu_remaining / total_cu_balance
const poolTotalRemaining = computed(
  () => summary.value?.total_cu_remaining ?? summary.value?.total_cu_balance ?? 0
);
const dispatchableRemaining = computed(() => summary.value?.dispatchable_cu_remaining);

// 统一余额覆盖度判定：优先消费后端 balance_partial / known_balance_accounts / unknown_balance_accounts，缺失时按本地账号列表兜底
const poolBalanceCoverage = computed(() => {
  const input = {
    mode: mode.value,
    summary: summary.value,
    accounts: accountsSummaryQuery.data.value?.items,
    accountsLoaded: accountsSummaryQuery.isSuccess?.value ?? accountsSummaryQuery.data.value !== undefined,
    accountsError: accountsSummaryQuery.isError?.value ?? false,
    knownRemainingCu: poolTotalRemaining.value
  };
  if (typeof resolvePoolBalanceCoverage === "function") {
    return resolvePoolBalanceCoverage(input);
  }
  const unknownCount = activeBalanceAccounts.value.filter((acc) => acc.cu_balance_reported === false).length;
  const knownCount = activeBalanceAccounts.value.length - unknownCount;
  const allUnknown = mode.value === "live" && activeBalanceAccounts.value.length > 0 && unknownCount === activeBalanceAccounts.value.length;
  const isPartial = mode.value === "live" && unknownCount > 0 && knownCount > 0;
  return {
    state: mode.value === "simulation" ? "simulation" : allUnknown ? "all_unknown" : isPartial ? "partial" : "complete",
    cardTitle: mode.value === "simulation" ? "全池真实余额参考" : isPartial ? "已知余额合计" : "全池剩余计算单元",
    isPartial,
    allUnknown,
    knownCount,
    unknownCount,
    maskLabel: activeBalanceAccounts.value.some((acc) => acc.cli_managed && !acc.cli_web_oauth) ? "待核实" : "未公开",
    coverageNote: allUnknown
      ? `${unknownCount} 个活跃算力账号余额未公开，请在官方控制台核对`
      : isPartial
      ? `已知余额合计（另有 ${unknownCount} 个账号未公开，非完整全池总额${poolTotalRemaining.value <= 1e-9 ? "，不代表全池余额耗尽" : ""}）`
      : ""
  };
});
const allUnreported = computed(() => poolBalanceCoverage.value.allUnknown);
const unreportedMaskLabel = computed(() => poolBalanceCoverage.value.maskLabel);

const todaySummaryMeta = computed(() => {
  if (typeof resolveLedgerTodaySummaryMeta === "function") {
    return resolveLedgerTodaySummaryMeta(summary.value, mode.value);
  }
  if (mode.value === "simulation") {
    return { caption: "仿真演练 · 按 UTC 统计", breakdownText: "", includesEstimate: false };
  }
  const est = Number(summary.value?.today_estimated_consumed_cu ?? 0);
  const includesEst = Boolean(summary.value?.today_includes_estimate) || (Number.isFinite(est) && Math.abs(est) > 1e-9);
  return {
    caption: includesEst
      ? "本地净记账（含待官方核对的停机估算） · 按 UTC 统计"
      : "本地净记账（含停机估算，以官方核对为准） · 按 UTC 统计",
    breakdownText: "",
    includesEstimate: includesEst
  };
});

const curveData = computed<ChartDataPoint[]>(() =>
  (summary.value?.daily_curve ?? []).map((pt) => ({
    label: pt.date.slice(5),
    value: pt.consumed_cu,
    detail: `${pt.records_count} 笔 · ${pt.duration_minutes.toFixed(0)} 分钟`
  }))
);

const byGpuList = computed(() => summary.value?.by_gpu ?? []);
const byAccountList = computed(() => summary.value?.by_account ?? []);
const observedRecordsForFilter = ref<Array<Pick<LedgerRecordOut, "account_id" | "account_alias" | "balance_adjustment_cu">>>([]);
const observedRecordsComplete = ref(false);

function handleRecordsObserved(payload: {
  items: Array<Pick<LedgerRecordOut, "account_id" | "account_alias" | "balance_adjustment_cu">>;
  complete: boolean;
}): void {
  observedRecordsForFilter.value = payload.items;
  observedRecordsComplete.value = payload.complete;
}

// 合并消费汇总账号、后端筛选清单、当前流水账号（含仅有余额调整流水与历史已删除账号）与正常托管账号目录
const filterableAccounts = computed(() => {
  const backendList = summary.value?.filter_accounts ?? summary.value?.record_accounts ?? null;
  if (typeof mergeLedgerFilterAccounts === "function") {
    return mergeLedgerFilterAccounts({
      backendFilterAccounts: backendList,
      byAccount: byAccountList.value,
      observedRecords: observedRecordsForFilter.value,
      observedRecordsComplete: observedRecordsComplete.value,
      directoryAccounts: accountsSummaryQuery.data.value?.items
    });
  }
  return byAccountList.value.filter(item => item.account_id);
});

watch([mode, days], () => {
  observedRecordsForFilter.value = [];
  observedRecordsComplete.value = false;
  if (syncingServerMode) {
    syncingServerMode = false;
    return;
  }
  drillAccountId.value = "";
  drillGpuType.value = "";
});
// 后端汇总 by_account/by_gpu 排除了余额校准流水及窗口内净耗为 0 的显卡档位（如免费试用或全额冲回）；
// 汇总刷新时保留显式指定或深链传入的账号、显卡（含 null 未关联显卡）筛选，交由明细表兜底展示对应选项。

const maxGpuSpend = computed(() => Math.max(0.01, ...byGpuList.value.map((x) => Math.abs(x.consumed_cu))));
const maxAccountSpend = computed(() =>
  Math.max(0.01, ...byAccountList.value.map((x) => Math.abs(x.consumed_cu)))
);

const runwaySubtitle = computed(() => {
  const rate = summary.value?.active_burn_rate_per_hour ?? 0;
  const minHrs = summary.value?.min_active_account_runway_hours ?? summary.value?.estimated_runway_hours;
  const activePoolHrs = summary.value?.active_pool_runway_hours;
  const idleStandby = summary.value?.idle_standby_cu_balance ?? 0;
  if (mode.value === "simulation") {
    const simNote = rate > 0
      ? `仿真演练模式 · 虚拟燃速 ${formatCuRate(rate)}（不扣减真实余额）`
      : "仿真演练模式 · 真实余额仅供参考，演练不扣真实额度";
    return simNote;
  }
  if (allUnreported.value) {
    return poolBalanceCoverage.value.coverageNote || `${activeBalanceAccounts.value.length} 个活跃算力账号余额未公开，请在官方控制台核对`;
  }
  const coveragePrefix =
    poolBalanceCoverage.value.isPartial || poolBalanceCoverage.value.state === "error"
      ? `${poolBalanceCoverage.value.coverageNote} · `
      : "";
  const dispPrefix =
    typeof dispatchableRemaining.value === "number" &&
    Number.isFinite(dispatchableRemaining.value) &&
    Math.abs(dispatchableRemaining.value - poolTotalRemaining.value) >= 0.1
      ? `可调度 ${formatCu(dispatchableRemaining.value, 1)} · `
      : "";
  if (rate <= 0) return `${coveragePrefix}${dispPrefix}当前零计费显卡运行`;
  if (minHrs !== undefined && minHrs !== null && Number.isFinite(minHrs)) {
    const parts = [
      `${coveragePrefix}${dispPrefix}${formatCuRate(rate)}`,
      minHrs <= 0 ? "最快断卡 余额已耗尽" : `最快断卡 ${formatRunwayHoursText(minHrs)}`
    ];
    if (typeof activePoolHrs === "number" && Number.isFinite(activePoolHrs)) {
      parts.push(`在跑账号池可续 ${formatRunwayHoursText(activePoolHrs)}`);
    }
    if (Number.isFinite(idleStandby) && idleStandby > 0) {
      parts.push(`闲置备用 ${formatCu(idleStandby, 1)}`);
    }
    return parts.join(" · ");
  }
  return `${coveragePrefix}${dispPrefix}当前燃速 ${formatCuRate(rate)}`;
});

function todayStamp(): string {
  const d = new Date();
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}${pad(d.getMonth() + 1)}${pad(d.getDate())}`;
}

const hasLedgerFilters = computed(() => Boolean(drillAccountId.value) || drillGpuType.value !== "");
let isUnmounted = false;
let csvExportCtrl: AbortController | null = null;
let auditExportCtrl: AbortController | null = null;

async function exportLedgerCsv(): Promise<void> {
  if (!modeResolved.value || exportingCsv.value) return;
  exportingCsv.value = true;
  const controller = new AbortController();
  csvExportCtrl = controller;
  let timedOut = false;
  const timeout = window.setTimeout(() => {
    timedOut = true;
    controller.abort();
  }, 120000);
  try {
    const qs = ledgerRecordParams(mode.value, days.value, drillAccountId.value, drillGpuType.value);
    const snapshotMode = mode.value;
    const snapshotDays = days.value;
    const snapshotAccountId = drillAccountId.value;
    const alias = snapshotAccountId
      ? filterableAccounts.value.find(item => item.account_id === snapshotAccountId)?.account_alias
      : undefined;
    const snapshotGpuType = drillGpuType.value;
    // 在导出回执渲染当下实时读取 ui.privacyMask，避免发起导出到返回期间开启隐私保护后残留未掩码别名
    const buildExportScope = () => {
      const scope = [
        snapshotMode === "live" ? "真实云端（本地净记账，含待核对估算）" : "仿真演练",
        `近 ${snapshotDays} 天`
      ];
      if (snapshotAccountId) {
        scope.push(`账号筛选「${maskAccountAlias(alias || snapshotAccountId, ui.privacyMask)}」`);
      }
      if (snapshotGpuType !== "") {
        scope.push(`显卡筛选「${snapshotGpuType ?? "未关联显卡"}」`);
      }
      return scope;
    };
    const filename = `算力账单-${mode.value}-${days.value}天${hasLedgerFilters.value ? "-已筛选" : ""}-${todayStamp()}.csv`;
    const headers: Record<string, string> = {};
    const token = getStoredToken();
    if (token) headers.Authorization = `Bearer ${token}`;
    const res = await fetch(resolveApiUrl(`/api/ledger/export.csv?${qs.toString()}`), {
      method: "GET",
      headers, signal: controller.signal
    });
    if (isUnmounted || controller.signal.aborted) return;
    handleUnauthorizedResponse(res.status, token);
    if (getStoredToken() !== token) {
      throw new Error("登录状态已变更，已中止本次账单导出");
    }
    const contentType = (res.headers.get("content-type") || "").toLowerCase();
    if (!res.ok) {
      let detail = "";
      if (contentType.includes("application/json")) {
        const errBody = await res.json().catch(() => null) as { detail?: unknown; message?: unknown } | null;
        const raw = errBody?.detail ?? errBody?.message;
        if (typeof raw === "string" && raw.trim()) detail = raw.trim();
      }
      if (res.status === 401) {
        throw new Error(detail || "登录会话已失效，请重新登录后再导出");
      }
      throw new Error(detail || `导出失败（状态码 ${res.status}）`);
    }
    if (contentType.includes("text/html")) {
      throw new Error("账单导出接口返回了异常网页内容（HTML），请检查反向代理或服务状态后重试");
    }
    const text = await res.text();
    if (isUnmounted || controller.signal.aborted) return;
    if (getStoredToken() !== token) {
      throw new Error("登录状态已变更，已取消下载账单文件");
    }
    const bomText = text.startsWith("\ufeff") ? text : `\ufeff${text}`;
    const blob = new Blob([bomText], { type: "text/csv;charset=utf-8;" });
    triggerBlobDownload(blob, filename);
    const exported = Number(res.headers.get("X-Nexus-Exported-Rows") || NaN);
    const matched = Number(res.headers.get("X-Nexus-Matched-Rows") || NaN);
    if (Number.isSafeInteger(exported) && Number.isSafeInteger(matched) && exported >= 0 && matched >= exported) {
      const partial = exported < matched;
      const counts = `匹配 ${matched} 条，已导出 ${exported} 条。`;
      ui.notify(
        partial ? "info" : "success",
        partial ? "中文算力账单已部分导出" : "中文算力账单已导出",
        `${buildExportScope().join(" · ")}。${counts}${partial ? "请收窄筛选范围后分批导出。" : ""}`
      );
    } else {
      ui.notify("info", "中文算力账单已导出", `${buildExportScope().join(" · ")}。服务未提供行数统计，请核对下载记录。`);
    }
  } catch (err) {
    if (isUnmounted) return;
    if (controller.signal.aborted && !timedOut) return;
    ui.notify("error", "导出中文账单失败", timedOut ? "导出超时，请缩短统计周期后重试" : err instanceof Error ? err.message : "");
  } finally {
    window.clearTimeout(timeout);
    if (csvExportCtrl === controller) csvExportCtrl = null;
    exportingCsv.value = false;
  }
}

async function exportSanitizedAudit(): Promise<void> {
  if (exportingAudit.value) return;
  const query = new URLSearchParams({ days: String(days.value) });
  if (auditAction.value.trim()) query.set("action", auditAction.value.trim());
  if (auditStatus.value) query.set("status", auditStatus.value);
  const stamp = todayStamp();
  exportingAudit.value = true;
  const controller = new AbortController();
  auditExportCtrl = controller;
  try {
    const data = await apiFetch<AuditExportOut>(`/api/ledger/audit/export?${query}`, { signal: controller.signal });
    if (isUnmounted || controller.signal.aborted) return;
    const payload = {
      exported_at: data.exported_at,
      window_days: data.window_days,
      total: data.total,
      sanitized: data.sanitized,
      items: data.items ?? []
    };
    const blob = new Blob([JSON.stringify(payload, null, 2)], {
      type: "application/json;charset=utf-8"
    });
    triggerBlobDownload(blob, `脱敏审计日志-${payload.window_days}天-${stamp}.json`);
    ui.notify(
      payload.items.length < payload.total ? "info" : "success",
      "脱敏审计记录已导出",
      payload.items.length < payload.total
        ? `已导出 ${payload.items.length} 条（符合条件的共有 ${payload.total} 条，请收窄筛选范围后再导出）`
        : `共导出 ${payload.items.length} 条记录`
    );
  } catch (err) {
    if (isUnmounted || controller.signal.aborted) return;
    ui.notify("error", "导出脱敏审计失败", err instanceof Error ? err.message : "");
  } finally {
    if (auditExportCtrl === controller) auditExportCtrl = null;
    exportingAudit.value = false;
  }
}

onBeforeUnmount(() => {
  isUnmounted = true;
  csvExportCtrl?.abort();
  csvExportCtrl = null;
  auditExportCtrl?.abort();
  auditExportCtrl = null;
});

const pruneMutation = useMutation({
  mutationFn: (request: { days: number; mode: string }) =>
    apiFetch<PruneLedgerResult>("/api/ledger/records/prune", {
      method: "POST",
      body: {
        older_than_days: Math.max(1, Math.round(request.days || 90)),
        mode: request.mode
      }
    }),
  onSuccess: (res) => {
    pruneOpen.value = false;
    ui.notify(
      "success",
      res.message || `已清理 ${res.deleted_count} 条历史算力流水`,
      "系统操作审计与账号余额批次不受影响"
    );
    void queryClient.invalidateQueries({ queryKey: ["ledger-summary"] });
    void queryClient.invalidateQueries({ queryKey: ["ledger-summary-30d"] });
    void queryClient.invalidateQueries({ queryKey: ["ledger-records"] });
  },
  onError: (err) => ui.notify("error", "清理历史流水失败", err instanceof Error ? err.message : "")
});
</script>

<template>
  <div class="ledger-page">
    <QueryErrorBanner
      v-if="summaryQuery.isError.value"
      title="算力账本汇总加载失败"
      :message="summaryQuery.error.value instanceof Error ? summaryQuery.error.value.message : undefined"
      :retrying="summaryQuery.isFetching.value"
      @retry="summaryQuery.refetch()"
    />

    <div class="ledger-tools">
      <div class="scope-tools">
        <div class="ledger-switch" role="group" aria-label="计量口径">
          <button type="button" :aria-pressed="mode === 'live'" @click="selectMode('live')">
            <Cloud aria-hidden="true" />真实云端
          </button>
          <button type="button" :aria-pressed="mode === 'simulation'" @click="selectMode('simulation')">
            <FlaskConical aria-hidden="true" />仿真演练
          </button>
        </div>
        <div class="ledger-switch period" role="group" aria-label="统计时间">
          <button v-for="d in ([7, 30, 90] as const)" :key="d" type="button"
            :aria-pressed="days === d" @click="days = d">
            近 {{ d }} 天
          </button>
        </div>
      </div>
      <div class="export-actions" role="group" aria-label="导出与清理">
        <button type="button" :disabled="!modeResolved || exportingCsv" :aria-busy="exportingCsv"
          class="nexus-btn-primary" title="导出当前模式、时间范围及筛选条件下的 CSV 账单" @click="exportLedgerCsv">
          <Download aria-hidden="true" />
          {{ exportingCsv ? "导出中..." : hasLedgerFilters ? "导出筛选账单" : "导出账单" }}
        </button>
        <button type="button" :disabled="exportingAudit" :aria-busy="exportingAudit"
          class="nexus-btn-secondary" title="按当前时间范围和审计筛选条件导出脱敏 JSON" @click="exportSanitizedAudit">
          <FileJson aria-hidden="true" />
          {{ exportingAudit ? "导出中..." : auditAction.trim() || auditStatus ? "导出筛选审计" : "导出审计" }}
        </button>
        <button type="button" class="nexus-btn-danger" :disabled="!modeResolved || pruneMutation.isPending.value" @click="pruneOpen = true">
          <Trash2 aria-hidden="true" />清理历史
        </button>
        <button type="button" class="nexus-btn-secondary" :aria-busy="summaryQuery.isFetching.value" @click="summaryQuery.refetch()">
          <RefreshCw aria-hidden="true" :class="{ 'motion-safe:animate-spin': summaryQuery.isFetching.value }" />刷新
        </button>
      </div>
    </div>

    <BeginnerTipBanner
      tip-key="ledger_audit_guide"
      title="双口径对账与账单留档说明"
      summary="切换计量口径和统计时间，点击消耗分布可筛选对应流水。"
      :tips="[
        '真实云端与仿真演练分别统计，演练消耗不计入真实账单；真实云端汇总与曲线为本地净记账（含停机估算与同步冲回），最终实扣以官方同步对账为准。',
        '账单 CSV 按当前口径、天数及筛选条件导出（包含官方确认与待官方核对的估算明细）。清理历史前，请核对备份是否覆盖待清理的流水。'
      ]"
    />

    <section class="ledger-metrics" aria-label="账本摘要" :aria-busy="summaryPending">
      <div class="metric-card nexus-card-hover balance">
        <BalanceOrbit class="ledger-orbit" />
        <span class="metric-label" data-testid="ledger-balance-label"><span><Coins aria-hidden="true" /></span>{{ mode === 'simulation' ? '全池真实余额参考' : (poolBalanceCoverage?.cardTitle ?? '全池剩余计算单元') }}</span>
        <span v-if="summaryPending" class="nexus-skeleton h-8 w-28 max-w-full" />
        <span v-else-if="allUnreported" class="metric-amount"><strong class="metric-value">{{ unreportedMaskLabel }}</strong></span>
        <span v-else class="metric-amount"><strong class="metric-value tabular-nums">{{ poolTotalRemaining.toFixed(1) }}</strong>计算单元</span>
        <span class="metric-detail" data-testid="ledger-balance-detail">{{ summaryPending ? "正在读取…" : runwaySubtitle }}</span>
      </div>
      <div class="metric-card nexus-card-hover today">
        <span class="metric-label"><span><Flame aria-hidden="true" /></span>今日已耗算力</span>
        <span v-if="summaryPending" class="nexus-skeleton h-8 w-28 max-w-full" />
        <span v-else class="metric-amount"><strong class="metric-value tabular-nums">{{ formatLedgerAmount(summary?.today_consumed_cu ?? 0) }}</strong>计算单元</span>
        <span class="metric-detail" data-testid="ledger-today-caption">{{ todaySummaryMeta.caption }}</span>
        <span v-if="!summaryPending && todaySummaryMeta.breakdownText" class="metric-detail" data-testid="ledger-today-breakdown">{{ todaySummaryMeta.breakdownText }}</span>
      </div>
      <div class="metric-card nexus-card-hover window">
        <span class="metric-label"><span><Activity aria-hidden="true" /></span>近 {{ days }} 天窗口消耗</span>
        <span v-if="summaryPending" class="nexus-skeleton h-8 w-28 max-w-full" />
        <span v-else class="metric-amount"><strong class="metric-value tabular-nums">{{ formatLedgerAmount(summary?.window_consumed_cu ?? 0) }}</strong>计算单元</span>
        <span class="metric-detail">{{ summaryPending ? "正在读取…" : `日均 ${((summary?.window_consumed_cu ?? 0) / days).toFixed(2)} 计算单元/天` }}</span>
      </div>
      <div class="metric-card nexus-card-hover cumulative">
        <span class="metric-label"><span><BarChart3 aria-hidden="true" /></span>口径累计总消耗</span>
        <span v-if="summaryPending" class="nexus-skeleton h-8 w-28 max-w-full" />
        <span v-else class="metric-amount"><strong class="metric-value tabular-nums">{{ (summary?.total_consumed_cu ?? 0).toFixed(2) }}</strong>计算单元</span>
        <span class="metric-detail">{{ summaryPending ? "正在读取…" : `真实 ${formatCu(summary?.live_total_cu, 1)} · 仿真 ${formatCu(summary?.simulation_total_cu, 1)}` }}</span>
      </div>
    </section>

    <div class="ledger-analysis">
      <section class="analysis-card nexus-card">
        <div class="analysis-heading">
          <div>
            <h3><span class="section-icon"><Activity aria-hidden="true" /></span>近 {{ days }} 天每日算力消耗趋势</h3>
            <p>{{ mode === "live" ? "真实云端本地净记账（含停机估算与同步冲回，以官方对账为准）" : "仿真演练" }} · 按 UTC 自然日统计{{ chartVariant === 'bar' ? '，高亮标出峰值日' : '' }}</p>
          </div>
          <div
            role="tablist"
            aria-label="趋势图表展示形态"
            class="analysis-tabs"
          >
            <button
              type="button"
              role="tab"
              :aria-selected="chartVariant === 'bar'"
              :tabindex="chartVariant === 'bar' ? 0 : -1"
              @click="chartVariant = 'bar'"
              @keydown="handleTabListKeydown($event, ['bar', 'line'] as const, chartVariant, (v) => (chartVariant = v))"
            >
              <BarChart3 class="h-3 w-3" />
              峰值柱图
            </button>
            <button
              type="button"
              role="tab"
              :aria-selected="chartVariant === 'line'"
              :tabindex="chartVariant === 'line' ? 0 : -1"
              @click="chartVariant = 'line'"
              @keydown="handleTabListKeydown($event, ['bar', 'line'] as const, chartVariant, (v) => (chartVariant = v))"
            >
              <LineChart class="h-3 w-3" />
              趋势折线
            </button>
          </div>
        </div>
        <div v-if="summaryPending && curveData.length === 0" class="space-y-1.5">
          <div class="flex h-5 items-center justify-between">
            <div class="nexus-skeleton h-3.5 w-44" />
            <div class="nexus-skeleton h-3.5 w-20" />
          </div>
          <div class="nexus-skeleton h-[216px] w-full rounded-xl" />
          <div class="flex h-[15px] items-center justify-between pl-11">
            <div v-for="i in 5" :key="i" class="nexus-skeleton h-3 w-10" />
          </div>
        </div>
        <MiniLineChart
          v-else
          :data="curveData"
          :height="216"
          :variant="chartVariant"
          tone="sky"
          unit="计算单元"
          empty-text="所选窗口内暂无算力消耗记录"
        />
      </section>

      <section class="analysis-card nexus-card">
        <div class="analysis-heading">
          <div>
            <h3><span class="section-icon"><BarChart3 aria-hidden="true" /></span>消耗结构分布</h3>
            <p>点击条目筛选下方流水，再次点击取消。</p>
          </div>
          <div
            role="tablist"
            aria-label="消耗结构分布维度"
            class="analysis-tabs"
          >
            <button
              type="button"
              role="tab"
              :aria-selected="breakdownTab === 'gpu'"
              :tabindex="breakdownTab === 'gpu' ? 0 : -1"
              @click="breakdownTab = 'gpu'"
              @keydown="handleTabListKeydown($event, ['gpu', 'account'] as const, breakdownTab, (v) => (breakdownTab = v))"
            >
              <Cpu aria-hidden="true" />按显卡
            </button>
            <button
              type="button"
              role="tab"
              :aria-selected="breakdownTab === 'account'"
              :tabindex="breakdownTab === 'account' ? 0 : -1"
              @click="breakdownTab = 'account'"
              @keydown="handleTabListKeydown($event, ['gpu', 'account'] as const, breakdownTab, (v) => (breakdownTab = v))"
            >
              <Users aria-hidden="true" />按账号
            </button>
          </div>
        </div>

        <div v-if="breakdownTab === 'gpu'" class="distribution">
          <div v-if="summaryPending && byGpuList.length === 0" role="status" aria-label="正在读取显卡消耗分布" class="space-y-2.5 py-2">
            <div v-for="i in 3" :key="i" class="nexus-skeleton h-10 w-full rounded-lg" />
          </div>
          <EmptyState
            v-else-if="byGpuList.length === 0"
            compact
            illustration="chart"
            title="暂无显卡档位消耗分布"
            description="当云端显卡或仿真演练产生计费记录后，这里将按显卡档位自动归集占比。"
            primary-label="去多区域抢卡"
            :secondary-label="mode === 'live' ? '切至仿真口径' : '切至真实口径'"
            @primary="router.push('/racer')"
            @secondary="selectMode(mode === 'live' ? 'simulation' : 'live')"
          />
          <button
            v-for="item in byGpuList"
            :key="item.gpu_type"
            type="button"
            class="distribution-row gpu"
            :aria-pressed="drillGpuType === (item.gpu_type || null)"
            :title="drillGpuType === (item.gpu_type || null) ? '再次点击取消显卡筛选' : `点击联动筛选「${item.gpu_type || '未关联显卡'}」账单流水`"
            @click="toggleGpuDrill(item.gpu_type || null)"
          >
            <div class="distribution-content">
              <span class="distribution-label"><Cpu aria-hidden="true" />
                {{ item.gpu_type || "未关联显卡" }}
              </span>
              <span class="num-tabular text-xs text-nexus-secondary">
                <span v-if="item.consumed_cu < 0" class="mr-1 text-emerald-600 dark:text-emerald-400">净冲回</span>
                <span class="distribution-amount">{{ formatLedgerAmount(item.consumed_cu) }}</span> 计算单元 · {{ item.duration_minutes.toFixed(0) }} 分钟
              </span>
            </div>
            <div class="distribution-track">
              <div
                class="distribution-fill"
                :style="{ background: item.consumed_cu < 0 ? '#10b981' : undefined, width: `${Math.max(4, (Math.abs(item.consumed_cu) / maxGpuSpend) * 100)}%` }"
              />
            </div>
          </button>
        </div>

        <div v-else class="distribution">
          <div v-if="summaryPending && byAccountList.length === 0" role="status" aria-label="正在读取账号消耗分布" class="space-y-2.5 py-2">
            <div v-for="i in 3" :key="i" class="nexus-skeleton h-10 w-full rounded-lg" />
          </div>
          <EmptyState
            v-else-if="byAccountList.length === 0"
            compact
            illustration="shield"
            title="暂无账号消耗分布"
            description="托管并调度算力账号后，将自动追踪各账号的累计消耗与流水笔数。"
            primary-label="前往账号"
            :secondary-label="mode === 'live' ? '切至仿真口径' : '切至真实口径'"
            @primary="router.push('/accounts')"
            @secondary="selectMode(mode === 'live' ? 'simulation' : 'live')"
          />
          <component
            v-for="item in byAccountList"
            :is="item.account_id ? 'button' : 'div'"
            :key="item.account_id ? `id:${item.account_id}` : `alias:${item.account_alias}`"
            :type="item.account_id ? 'button' : undefined"
            :aria-pressed="item.account_id ? drillAccountId === item.account_id : undefined"
            class="distribution-row account"
            :title="!item.account_id ? '历史流水未保存账号编号' : drillAccountId === item.account_id ? '再次点击取消账号筛选' : '点击联动筛选该账号的算力消耗流水'"
            v-on="item.account_id ? { click: () => toggleAccountDrill(item.account_id) } : {}"
          >
            <div class="distribution-content">
              <span class="distribution-label"><Users aria-hidden="true" />
                {{
                  item.account_alias || item.account_id
                    ? maskAccountAlias(item.account_alias || item.account_id, ui.privacyMask)
                    : "未知账号"
                }}
              </span>
              <span class="num-tabular text-xs text-nexus-secondary">
                <span v-if="item.consumed_cu < 0" class="mr-1 text-emerald-600 dark:text-emerald-400">净冲回</span>
                <span class="distribution-amount">{{ formatLedgerAmount(item.consumed_cu) }}</span> 计算单元 · {{ item.records_count }} 笔
              </span>
            </div>
            <div class="distribution-track">
              <div
                class="distribution-fill"
                :style="{ background: item.consumed_cu < 0 ? '#10b981' : undefined, width: `${Math.max(4, (Math.abs(item.consumed_cu) / maxAccountSpend) * 100)}%` }"
              />
            </div>
          </component>
        </div>
      </section>
    </div>

    <!-- 底部双页签：算力消耗流水表 vs 系统操作审计表 -->
    <div class="ledger-detail min-w-0">
      <div
        role="tablist"
        aria-label="账本与审计明细视图"
        class="detail-tabs"
      >
        <button
          type="button"
          role="tab"
          :aria-selected="detailTab === 'records'"
          :tabindex="detailTab === 'records' ? 0 : -1"
          @click="detailTab = 'records'"
          @keydown="handleTabListKeydown($event, ['records', 'audit'] as const, detailTab, (v) => (detailTab = v))"
        >
          <ReceiptText class="h-3.5 w-3.5" />
          算力消耗流水
        </button>
        <button
          type="button"
          role="tab"
          :aria-selected="detailTab === 'audit'"
          :tabindex="detailTab === 'audit' ? 0 : -1"
          @click="detailTab = 'audit'"
          @keydown="handleTabListKeydown($event, ['records', 'audit'] as const, detailTab, (v) => (detailTab = v))"
        >
          <ShieldCheck class="h-3.5 w-3.5" />
          系统操作审计
        </button>
      </div>

      <LedgerRecordsTable
        v-if="detailTab === 'records'"
        v-model:account-filter="drillAccountId"
        v-model:gpu-filter="drillGpuType"
        :mode="mode"
        :days="days"
        :enabled="modeResolved"
        :accounts="filterableAccounts"
        :gpu-types="byGpuList"
        @records-observed="handleRecordsObserved"
        @go-racer="router.push('/racer')"
        @switch-mode="selectMode($event)"
      />
      <AuditLogsTable v-else v-model:action-filter="auditAction" v-model:status-filter="auditStatus" :days="days" />
    </div>

    <!-- 清理历史流水弹窗 -->
    <ModalDialog
      :open="pruneOpen"
      title="清理历史算力流水"
      :subtitle="`仅清理「${mode === 'live' ? '真实云端' : '仿真演练'}」口径下超过所选天数的历史账单记录`"
      size="sm"
      :busy="pruneMutation.isPending.value"
      @update:open="(v) => (pruneOpen = v)"
    >
      <template #icon><span class="section-icon prune-mark"><Trash2 aria-hidden="true" /></span></template>
      <div class="prune-panel space-y-4 text-xs">
        <p class="prune-tip"><TriangleAlert aria-hidden="true" /><span class="min-w-0">
          CSV 只导出所选口径和时间窗口内符合筛选条件的流水。清理前请确认待清理的流水已有完整备份。</span>
        </p>
        <div class="space-y-1.5">
          <div class="font-medium text-nexus-text">清理早于多少天前的记录</div>
          <div role="group" aria-label="清理期限" class="prune-period">
            <button
              v-for="d in ([30, 60, 90, 180] as const)"
              :key="d"
              type="button"
              :disabled="pruneMutation.isPending.value"
              :aria-pressed="pruneDays === d"
              @click="pruneDays = d"
            >
              {{ d }} 天前
            </button>
          </div>
        </div>
        <div class="prune-actions">
          <button type="button" class="nexus-btn-secondary py-1.5" :disabled="pruneMutation.isPending.value" @click="pruneOpen = false">取消</button>
          <button
            type="button"
            :disabled="pruneMutation.isPending.value"
            class="nexus-btn-danger py-1.5 font-semibold"
            @click="modeResolved && pruneMutation.mutate({ days: pruneDays, mode })"
          >
            {{ pruneMutation.isPending.value ? "清理中..." : `确认清理 ${pruneDays} 天前流水` }}
          </button>
        </div>
      </div>
    </ModalDialog>
  </div>
</template>

<style scoped src="./ledgerPage.css"></style>
