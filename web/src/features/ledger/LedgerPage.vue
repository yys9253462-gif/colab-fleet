<script setup lang="ts">
// 算力账本与系统审计主页面（双口径切换、折线/峰值柱状图切换、账单导出、脱敏审计导出与历史清理）
import { computed, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import {
  Activity,
  BarChart3,
  Coins,
  Download,
  FileJson,
  Flame,
  LineChart,
  ReceiptText,
  RefreshCw,
  ShieldCheck,
  Trash2
} from "lucide-vue-next";
import { apiFetch, getStoredToken, resolveApiUrl } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import MetricCard from "@/shared/components/MetricCard.vue";
import MiniLineChart, { type ChartDataPoint } from "@/shared/components/MiniLineChart.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import BeginnerTipBanner from "@/features/onboarding/BeginnerTipBanner.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { triggerBlobDownload } from "@/shared/utils/download";
import { formatCu, formatCuRate, maskSensitive } from "@/shared/utils/format";
import { handleTabListKeydown } from "@/shared/utils/useTabKeyboard";
import AuditLogsTable from "./AuditLogsTable.vue";
import LedgerRecordsTable from "./LedgerRecordsTable.vue";
import { formatLedgerAmount, ledgerRecordParams, type LedgerGpuFilter } from "./ledgerRecords";

type LedgerSummaryOut = components["schemas"]["LedgerSummaryOut"];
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

watch(
  () => settingsQuery.data.value?.mode,
  (serverMode) => {
    if (userPickedMode.value || !serverMode) return;
    mode.value = serverMode === "simulation" ? "simulation" : "live";
  },
  { immediate: true }
);

function selectMode(next: "live" | "simulation"): void {
  userPickedMode.value = true;
  mode.value = next;
}
const days = ref<7 | 30 | 90>(30);
const chartVariant = ref<"line" | "bar">("bar");
const breakdownTab = ref<"gpu" | "account">("gpu");
const detailTab = ref<"records" | "audit">(route.query.tab === "audit" ? "audit" : "records");
const auditAction = ref("");
const auditStatus = ref("");
const drillAccountId = ref<string>(typeof route.query.account === "string" ? route.query.account : "");
const routeGpu = computed<LedgerGpuFilter>(() =>
  typeof route.query.gpu === "string" && route.query.gpu ? route.query.gpu : route.query.gpu_unassigned === "true" ? null : ""
);
const drillGpuType = ref<LedgerGpuFilter>(routeGpu.value);

watch(
  () => [route.query.tab, route.query.account] as const,
  ([rawTab, rawAcc]) => {
    if (rawTab === "audit" || rawTab === "records") {
      detailTab.value = rawTab;
    }
    if (typeof rawAcc === "string" && rawAcc) {
      drillAccountId.value = rawAcc;
      detailTab.value = "records";
    }
  }
);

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
  queryFn: () =>
    apiFetch<LedgerSummaryOut>(`/api/ledger/summary?mode=${mode.value}&days=${days.value}`)
});

const summary = computed(() => summaryQuery.data.value);

// 与顶栏及账号池保持 100% 同源口径：优先消费后端统一后的 total_cu_remaining / total_cu_balance
const poolTotalRemaining = computed(
  () => summary.value?.total_cu_remaining ?? summary.value?.total_cu_balance ?? 0
);
const dispatchableRemaining = computed(() => summary.value?.dispatchable_cu_remaining);

const curveData = computed<ChartDataPoint[]>(() =>
  (summary.value?.daily_curve ?? []).map((pt) => ({
    label: pt.date.slice(5),
    value: pt.consumed_cu,
    detail: `${pt.records_count} 笔 · ${pt.duration_minutes.toFixed(0)} 分钟`
  }))
);

const byGpuList = computed(() => summary.value?.by_gpu ?? []);
const byAccountList = computed(() => summary.value?.by_account ?? []);
const filterableAccounts = computed(() => byAccountList.value.filter(item => item.account_id));

const maxGpuSpend = computed(() => Math.max(0.01, ...byGpuList.value.map((x) => x.consumed_cu)));
const maxAccountSpend = computed(() =>
  Math.max(0.01, ...byAccountList.value.map((x) => x.consumed_cu))
);

const runwaySubtitle = computed(() => {
  const rate = summary.value?.active_burn_rate_per_hour ?? 0;
  const hrs = summary.value?.estimated_runway_hours;
  const dispPrefix =
    typeof dispatchableRemaining.value === "number" &&
    Number.isFinite(dispatchableRemaining.value) &&
    Math.abs(dispatchableRemaining.value - poolTotalRemaining.value) >= 0.1
      ? `可调度 ${formatCu(dispatchableRemaining.value, 1)} · `
      : "";
  if (rate <= 0) return `${dispPrefix}当前零计费显卡运行`;
  if (hrs !== undefined && hrs !== null && Number.isFinite(hrs)) {
    return `${dispPrefix}${formatCuRate(rate)} · 预计续航 ${hrs.toFixed(1)} 小时`;
  }
  return `${dispPrefix}当前燃速 ${formatCuRate(rate)}`;
});

function todayStamp(): string {
  const d = new Date();
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}${pad(d.getMonth() + 1)}${pad(d.getDate())}`;
}

const hasLedgerFilters = computed(() => Boolean(drillAccountId.value) || drillGpuType.value !== "");

async function exportLedgerCsv(): Promise<void> {
  if (exportingCsv.value) return;
  exportingCsv.value = true;
  try {
    const qs = ledgerRecordParams(mode.value, days.value, drillAccountId.value, drillGpuType.value);
    const scope = [mode.value === "live" ? "真实云端" : "仿真演练", `近 ${days.value} 天`];
    if (drillAccountId.value) {
      const alias = filterableAccounts.value.find(item => item.account_id === drillAccountId.value)?.account_alias;
      scope.push(`账号筛选「${maskSensitive(alias || drillAccountId.value, ui.privacyMask, 2, 1)}」`);
    }
    if (drillGpuType.value !== "") {
      scope.push(`显卡筛选「${drillGpuType.value ?? "未关联显卡"}」`);
    }
    const filename = `算力账单-${mode.value}-${days.value}天${hasLedgerFilters.value ? "-已筛选" : ""}-${todayStamp()}.csv`;
    const headers: Record<string, string> = {};
    const token = getStoredToken();
    if (token) headers.Authorization = `Bearer ${token}`;
    const res = await fetch(resolveApiUrl(`/api/ledger/export.csv?${qs.toString()}`), {
      method: "GET",
      headers
    });
    if (!res.ok) {
      throw new Error(`导出失败（状态码 ${res.status}）`);
    }
    const text = await res.text();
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
        `${scope.join(" · ")}。${counts}${partial ? "请收窄筛选范围后分批导出。" : ""}`
      );
    } else {
      ui.notify("info", "中文算力账单已导出", `${scope.join(" · ")}。服务未提供行数统计，请核对下载记录。`);
    }
  } catch (err) {
    ui.notify("error", "导出中文账单失败", err instanceof Error ? err.message : "");
  } finally {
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
  try {
    const data = await apiFetch<AuditExportOut>(`/api/ledger/audit/export?${query}`);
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
    ui.notify("error", "导出脱敏审计失败", err instanceof Error ? err.message : "");
  } finally {
    exportingAudit.value = false;
  }
}

const pruneMutation = useMutation({
  mutationFn: () =>
    apiFetch<PruneLedgerResult>("/api/ledger/records/prune", {
      method: "POST",
      body: {
        older_than_days: Math.max(1, Math.round(pruneDays.value || 90)),
        mode: mode.value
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
    void queryClient.invalidateQueries({ queryKey: ["ledger-records"] });
  },
  onError: (err) => ui.notify("error", "清理历史流水失败", err instanceof Error ? err.message : "")
});
</script>

<template>
  <div class="ledger-page min-w-0 space-y-4">
    <QueryErrorBanner
      v-if="summaryQuery.isError.value && !summaryQuery.data.value"
      title="算力账本汇总加载失败"
      :message="summaryQuery.error.value instanceof Error ? summaryQuery.error.value.message : undefined"
      :retrying="summaryQuery.isFetching.value"
      @retry="summaryQuery.refetch()"
    />

    <!-- 顶栏：口径切换 + 统计窗口 + 导出与治理（去除与顶栏重复的大 H2 标题释放首屏高度） -->
    <div class="ledger-tools nexus-card flex flex-wrap items-center justify-between gap-3 p-3">
      <div class="flex flex-wrap items-center gap-2 text-xs">
        <div class="ledger-switch inline-flex rounded-xl border border-nexus-border bg-nexus-elevated/65 p-1">
          <button
            type="button"
            class="rounded-lg px-3 py-1 font-medium transition"
            :class="
              mode === 'live'
                ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            :aria-pressed="mode === 'live'"
            @click="selectMode('live')"
          >
            真实云端
          </button>
          <button
            type="button"
            class="rounded-lg px-3 py-1 font-medium transition"
            :class="
              mode === 'simulation'
                ? 'bg-amber-500/15 text-amber-700 dark:text-amber-300'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            :aria-pressed="mode === 'simulation'"
            @click="selectMode('simulation')"
          >
            仿真演练
          </button>
        </div>

        <div class="ledger-switch inline-flex rounded-xl border border-nexus-border bg-nexus-elevated/65 p-1">
          <button
            v-for="d in ([7, 30, 90] as const)"
            :key="d"
            type="button"
            class="rounded-lg px-2.5 py-1 font-medium transition"
            :class="
              days === d
                ? 'bg-blue-500/15 text-blue-600 dark:text-blue-300'
                : 'text-nexus-muted hover:text-nexus-text'
            "
            :aria-pressed="days === d"
            @click="days = d"
          >
            近 {{ d }} 天
          </button>
        </div>
      </div>

      <div class="flex flex-wrap items-center gap-2 text-xs">
        <button
          type="button"
          :disabled="exportingCsv"
          class="nexus-btn-primary py-1.5"
          @click="exportLedgerCsv"
        >
          <Download class="h-3.5 w-3.5" />
          {{ exportingCsv ? "导出中..." : hasLedgerFilters ? "导出筛选账单" : "导出账单" }}
        </button>

        <button
          type="button"
          :disabled="exportingAudit"
          class="nexus-btn-secondary py-1.5"
          @click="exportSanitizedAudit"
        >
          <FileJson class="h-3.5 w-3.5 text-indigo-500" />
          {{ exportingAudit ? "导出中..." : auditAction.trim() || auditStatus ? "导出筛选审计" : "导出审计" }}
        </button>

        <button
          type="button"
          class="nexus-btn-danger py-1.5"
          @click="pruneOpen = true"
        >
          <Trash2 class="h-3.5 w-3.5" />
          清理历史
        </button>

        <button
          type="button"
          class="nexus-btn-secondary py-1.5"
          @click="summaryQuery.refetch()"
        >
          <RefreshCw class="h-3.5 w-3.5" :class="summaryQuery.isFetching.value ? 'animate-spin text-blue-500' : ''" />
          刷新
        </button>
      </div>
    </div>

    <BeginnerTipBanner
      tip-key="ledger_audit_guide"
      title="双口径对账与账单留档说明"
      summary="真实云端与仿真演练严格分库计量 · 支持峰值柱图切换与中文表格导出"
      :tips="[
        '真实云端与仿真演练流水严格隔离，演练压测绝不污染真实算力消耗统计。',
        '账单 CSV 按当前口径、天数及筛选条件导出。清理历史前，请核对备份是否覆盖待清理的流水。'
      ]"
    />

    <!-- 顶部四枚核心账单指标卡 -->
    <div class="ledger-metrics grid min-w-0 grid-cols-1 min-[360px]:grid-cols-2 xl:grid-cols-4">
      <MetricCard
        label="今日已耗算力"
        :value="formatLedgerAmount(summary?.today_consumed_cu ?? 0)"
        unit="计算单元"
        :subtitle="`当前口径：${mode === 'live' ? '真实云端实扣' : '仿真演练'}`"
        tone="amber"
        :loading="summaryQuery.isLoading.value"
      >
        <template #icon><Flame class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        :label="`近 ${days} 天窗口消耗`"
        :value="formatLedgerAmount(summary?.window_consumed_cu ?? 0)"
        unit="计算单元"
        :subtitle="`日均 ${((summary?.window_consumed_cu ?? 0) / days).toFixed(2)} 计算单元/天`"
        tone="sky"
        :loading="summaryQuery.isLoading.value"
      >
        <template #icon><Activity class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        label="全池剩余计算单元"
        :value="poolTotalRemaining.toFixed(1)"
        unit="计算单元"
        :subtitle="runwaySubtitle"
        tone="emerald"
        :loading="summaryQuery.isLoading.value"
      >
        <template #icon><Coins class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        label="口径累计总消耗"
        :value="(summary?.total_consumed_cu ?? 0).toFixed(2)"
        unit="计算单元"
        :subtitle="`真实 ${formatCu(summary?.live_total_cu, 1)} · 仿真 ${formatCu(summary?.simulation_total_cu, 1)}`"
        tone="indigo"
        :loading="summaryQuery.isLoading.value"
      >
        <template #icon><BarChart3 class="h-4 w-4" /></template>
      </MetricCard>
    </div>

    <!-- 中段：近 N 天消耗趋势图（折线/峰值柱状双模） + 显卡/账号分布 -->
    <div class="ledger-analysis grid grid-cols-1 gap-4 xl:grid-cols-12">
      <section class="nexus-card min-w-0 p-4 sm:p-5 xl:col-span-7">
        <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="text-base font-semibold text-nexus-text">近 {{ days }} 天每日算力消耗趋势</h3>
            <p class="mt-0.5 text-[11px] text-nexus-muted">
              {{ mode === "live" ? "按世界标准时间（UTC）自然日自动对账，峰值日以琥珀高亮标出" : "仿真演练统计曲线（按世界标准时间自然日归集）" }}
            </p>
          </div>
          <div
            role="tablist"
            aria-label="趋势图表展示形态"
            class="inline-flex rounded-lg border border-nexus-border bg-nexus-elevated p-0.5 text-[11px]"
          >
            <button
              type="button"
              role="tab"
              :aria-selected="chartVariant === 'bar'"
              :tabindex="chartVariant === 'bar' ? 0 : -1"
              class="inline-flex items-center gap-1 rounded-md px-2 py-1 font-medium transition"
              :class="
                chartVariant === 'bar'
                  ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-blue-400'
                  : 'text-nexus-muted hover:text-nexus-text'
              "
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
              class="inline-flex items-center gap-1 rounded-md px-2 py-1 font-medium transition"
              :class="
                chartVariant === 'line'
                  ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-blue-400'
                  : 'text-nexus-muted hover:text-nexus-text'
              "
              @click="chartVariant = 'line'"
              @keydown="handleTabListKeydown($event, ['bar', 'line'] as const, chartVariant, (v) => (chartVariant = v))"
            >
              <LineChart class="h-3 w-3" />
              趋势折线
            </button>
          </div>
        </div>
        <div v-if="summaryQuery.isLoading.value && curveData.length === 0" class="space-y-1.5">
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

      <section class="nexus-card min-w-0 p-4 sm:p-5 xl:col-span-5">
        <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
          <h3 class="text-base font-semibold text-nexus-text">消耗结构分布</h3>
          <div
            role="tablist"
            aria-label="消耗结构分布维度"
            class="inline-flex rounded-lg border border-nexus-border bg-nexus-elevated p-0.5 text-[11px]"
          >
            <button
              type="button"
              role="tab"
              :aria-selected="breakdownTab === 'gpu'"
              :tabindex="breakdownTab === 'gpu' ? 0 : -1"
              class="rounded-md px-2 py-0.5 font-medium transition"
              :class="
                breakdownTab === 'gpu'
                  ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-blue-400'
                  : 'text-nexus-muted hover:text-nexus-text'
              "
              @click="breakdownTab = 'gpu'"
              @keydown="handleTabListKeydown($event, ['gpu', 'account'] as const, breakdownTab, (v) => (breakdownTab = v))"
            >
              按显卡
            </button>
            <button
              type="button"
              role="tab"
              :aria-selected="breakdownTab === 'account'"
              :tabindex="breakdownTab === 'account' ? 0 : -1"
              class="rounded-md px-2 py-0.5 font-medium transition"
              :class="
                breakdownTab === 'account'
                  ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-blue-400'
                  : 'text-nexus-muted hover:text-nexus-text'
              "
              @click="breakdownTab = 'account'"
              @keydown="handleTabListKeydown($event, ['gpu', 'account'] as const, breakdownTab, (v) => (breakdownTab = v))"
            >
              按账号
            </button>
          </div>
        </div>

        <div v-if="breakdownTab === 'gpu'" class="distribution space-y-1.5">
          <EmptyState
            v-if="byGpuList.length === 0"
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
            class="distribution-row block w-full min-w-0 space-y-2 rounded-xl border px-2.5 py-2.5 text-left transition-colors"
            :class="
              drillGpuType === (item.gpu_type || null)
                ? 'border-blue-500/45 bg-blue-500/8 ring-1 ring-blue-500/20'
                : 'border-transparent hover:border-nexus-border hover:bg-nexus-elevated/60'
            "
            :aria-pressed="drillGpuType === (item.gpu_type || null)"
            :title="drillGpuType === (item.gpu_type || null) ? '再次点击取消显卡筛选' : `点击联动筛选「${item.gpu_type || '未关联显卡'}」账单流水`"
            @click="toggleGpuDrill(item.gpu_type || null)"
          >
            <div class="flex items-center justify-between gap-2 text-xs">
              <span class="truncate font-mono font-medium text-nexus-text">
                {{ item.gpu_type || "未关联显卡" }}
              </span>
              <span class="num-tabular text-xs text-nexus-secondary">
                <span class="distribution-amount">{{ formatLedgerAmount(item.consumed_cu) }}</span> 计算单元 · {{ item.duration_minutes.toFixed(0) }} 分钟
              </span>
            </div>
            <div class="h-1.5 overflow-hidden rounded-full bg-nexus-elevated">
              <div
                class="h-full rounded-full bg-nexus-accent"
                :style="{ width: `${Math.max(4, (item.consumed_cu / maxGpuSpend) * 100)}%` }"
              />
            </div>
          </button>
        </div>

        <div v-else class="distribution space-y-1.5">
          <EmptyState
            v-if="byAccountList.length === 0"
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
            class="distribution-row block w-full min-w-0 space-y-2 rounded-xl border px-2.5 py-2.5 text-left transition-colors"
            :class="
              !item.account_id
                ? 'border-transparent'
                : drillAccountId === item.account_id
                ? 'border-emerald-500/45 bg-emerald-500/8 ring-1 ring-emerald-500/20'
                : 'border-transparent hover:border-nexus-border hover:bg-nexus-elevated/60'
            "
            :title="!item.account_id ? '历史流水未保存账号编号' : drillAccountId === item.account_id ? '再次点击取消账号筛选' : '点击联动筛选该账号的算力消耗流水'"
            v-on="item.account_id ? { click: () => toggleAccountDrill(item.account_id) } : {}"
          >
            <div class="flex items-center justify-between gap-2 text-xs">
              <span class="truncate font-medium text-nexus-text">
                {{
                  item.account_alias || item.account_id
                    ? maskSensitive(item.account_alias || item.account_id, ui.privacyMask, 2, 1)
                    : "未知账号"
                }}
              </span>
              <span class="num-tabular text-xs text-nexus-secondary">
                <span class="distribution-amount">{{ formatLedgerAmount(item.consumed_cu) }}</span> 计算单元 · {{ item.records_count }} 笔
              </span>
            </div>
            <div class="h-1.5 overflow-hidden rounded-full bg-nexus-elevated">
              <div
                class="h-full rounded-full bg-emerald-500"
                :style="{ width: `${Math.max(4, (item.consumed_cu / maxAccountSpend) * 100)}%` }"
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
        class="detail-tabs inline-flex max-w-full gap-1 rounded-xl border border-nexus-border bg-nexus-surface p-1 text-sm"
      >
        <button
          type="button"
          role="tab"
          :aria-selected="detailTab === 'records'"
          :tabindex="detailTab === 'records' ? 0 : -1"
          class="inline-flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 font-medium transition"
          :class="
            detailTab === 'records'
              ? 'bg-nexus-accent-soft text-nexus-accent'
              : 'text-nexus-muted hover:text-nexus-text'
          "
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
          class="inline-flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 font-medium transition"
          :class="
            detailTab === 'audit'
              ? 'bg-nexus-accent-soft text-nexus-accent'
              : 'text-nexus-muted hover:text-nexus-text'
          "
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
        :accounts="filterableAccounts"
        :gpu-types="byGpuList"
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
      <div class="space-y-4 text-xs">
        <p class="leading-relaxed text-nexus-muted">
          CSV 只导出所选口径和时间窗口内符合筛选条件的流水。清理前请确认待清理的流水已有完整备份。
        </p>
        <div class="space-y-1.5">
          <div class="font-medium text-nexus-text">清理早于多少天前的记录</div>
          <div class="grid grid-cols-4 gap-2">
            <button
              v-for="d in ([30, 60, 90, 180] as const)"
              :key="d"
              type="button"
              :aria-pressed="pruneDays === d"
              class="num-tabular rounded-xl border py-2 text-center font-medium transition"
              :class="
                pruneDays === d
                  ? 'border-blue-500/60 bg-blue-500/12 text-blue-700 dark:text-blue-300'
                  : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:text-nexus-text'
              "
              @click="pruneDays = d"
            >
              {{ d }} 天前
            </button>
          </div>
        </div>
        <div class="flex justify-end gap-2 pt-1">
          <button type="button" class="nexus-btn-secondary py-1.5" @click="pruneOpen = false">取消</button>
          <button
            type="button"
            :disabled="pruneMutation.isPending.value"
            class="nexus-btn-danger py-1.5 font-semibold"
            @click="pruneMutation.mutate()"
          >
            {{ pruneMutation.isPending.value ? "清理中..." : `确认清理 ${pruneDays} 天前流水` }}
          </button>
        </div>
      </div>
    </ModalDialog>
  </div>
</template>

<style scoped>
.ledger-page { --ledger-font: calc(.8125rem * var(--nexus-font-scale)); }
.ledger-switch { gap: 3px; }
.ledger-switch button {
  min-height: calc(var(--nexus-control-size) - 4px);
  font-size: var(--ledger-font);
  white-space: nowrap;
}
.ledger-switch button[aria-pressed="true"] {
  font-weight: 600;
  box-shadow: var(--nexus-shadow-card);
  background: var(--nexus-surface);
}
.ledger-switch:last-child button[aria-pressed="true"] { color: var(--nexus-accent); }
.ledger-metrics {
  border-radius: var(--nexus-radius);
  overflow: hidden;
  gap: 1px;
  background-color: var(--nexus-border);
  border: 1px solid var(--nexus-border);
  box-shadow: var(--nexus-shadow-card);
}
.ledger-metrics :deep(.metric-card) {
  border: 0;
  border-radius: 0;
  box-shadow: none;
  padding: clamp(12px, 1.35vw, 20px);
  overflow-wrap: anywhere;
}
.ledger-metrics :deep(.metric-detail) { margin-top: auto; padding-top: 6px; }
.ledger-analysis > section > div:first-child {
  padding-bottom: 12px;
  border-bottom: 1px solid var(--nexus-border);
}
.ledger-analysis [role="tablist"] { padding: 3px; gap: 2px; border-radius: 10px; }
.ledger-analysis [role="tab"] {
  min-height: 32px;
  border-radius: 7px;
  justify-content: center;
}
.ledger-analysis [aria-selected="true"] { color: var(--nexus-accent); font-weight: 600; }
.distribution {
  max-height: 19rem;
  overflow-y: auto;
  padding: 2px 4px;
  scrollbar-width: thin;
}
.distribution-row { min-height: 50px; }
.distribution-row > div:first-child { flex-wrap: wrap; row-gap: 3px; font-size: var(--ledger-font); }
.distribution-row .num-tabular { font-family: var(--nexus-display); overflow-wrap: anywhere; }
.distribution-amount { color: var(--nexus-text); font-weight: 600; }
@media (min-width: 1280px) {
  /* 单一档位时把金额和时长放在图表中部，保留整行下钻入口。 */
  .ledger-analysis > section:last-child { display: flex; flex-direction: column; }
  .distribution:has(> .distribution-row:only-child) {
    display: grid;
    align-items: center;
    flex-grow: 1;
  }
  .distribution-row:only-child { padding: 1.25rem; background-color: rgb(var(--nexus-elevated-rgb) / .38); }
  .distribution-row:only-child > div:first-child { display: grid; grid-template-columns: minmax(0, 1fr); gap: 1rem; margin-bottom: 1.25rem; }
  .distribution-row:only-child > div:first-child > span:first-child { font-size: calc(1rem * var(--nexus-font-scale)); }
  .distribution-row:only-child .num-tabular { font-size: var(--ledger-font); }
  .distribution-row:only-child .distribution-amount {
    display: inline-block;
    font-size: calc(2rem * var(--nexus-font-scale));
    line-height: 1.25;
  }
  .distribution-row:only-child:hover { border-color: var(--nexus-border-strong); }
}
.distribution-row[aria-pressed="true"] { background: var(--nexus-accent-soft); border-color: var(--nexus-accent); }
.detail-tabs { margin-block-end: .75rem; }
.detail-tabs button { min-height: 38px; justify-content: center; }
.detail-tabs button[aria-selected="true"] { font-weight: 600; }
.ledger-detail :deep(.ledger-table) { min-width: 0; padding: clamp(12px, 1.5vw, 20px); }
.ledger-detail :deep(.table-tools) { padding-bottom: 14px; border-bottom: 1px solid var(--nexus-border); }
.ledger-detail :deep(.table-tools > div) { min-width: 0; max-width: 100%; }
.ledger-detail :deep(.table-tools select) { min-width: 0; max-width: min(100%, 18rem); }
.ledger-detail :deep(.table-tools .tabular-nums) {
  color: var(--nexus-secondary);
  font-family: var(--nexus-display);
  font-size: var(--ledger-font);
}
.ledger-detail :deep(thead th) {
  color: var(--nexus-secondary);
  background: var(--nexus-elevated);
  font-size: var(--ledger-font);
  font-weight: 600;
  white-space: nowrap;
}
.ledger-detail :deep(tbody td) { font-variant-numeric: tabular-nums; }
.ledger-detail :deep(tbody tr[aria-expanded="true"]),
.ledger-detail :deep(tbody tr[tabindex]:is(:focus-visible, :hover)) { background: var(--nexus-accent-soft); }
.ledger-detail :deep(tbody tr:focus-visible) { outline: 2px solid var(--nexus-accent); outline-offset: -2px; }
.ledger-detail :deep(tbody tr[aria-expanded="true"] td:first-child) { box-shadow: inset 3px 0 var(--nexus-accent); }
.ledger-detail :deep(.mobile-entry) { overflow-wrap: anywhere; }
.ledger-detail :deep(.mobile-entry:has([aria-expanded="true"])) { border-color: var(--nexus-accent); }
@media (min-width: 640px) and (max-width: 890px) {
  .ledger-tools { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .ledger-tools > div { display: grid; }
  .ledger-tools > div:last-child { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .ledger-tools > div:last-child button { min-height: 44px; padding-inline: 6px; }
  .ledger-switch button { flex: 1; padding-inline: 4px; }
}
@media (max-width: 639px), (pointer: coarse) {
  .ledger-page [role="tab"], .ledger-switch button, .ledger-detail :deep(button) { min-height: 44px; }
}
@media (max-width: 639px) {
  .ledger-tools > div { flex: 1 0 100%; min-width: 0; }
  .ledger-metrics :deep(.metric-detail p) { text-wrap: balance; }
  .ledger-switch { flex-grow: 1; }
  .ledger-switch button { flex-grow: 1; padding-inline: 6px; }
  .ledger-tools > div:last-child { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .ledger-tools > div:last-child button { min-height: 44px; padding-inline: 6px; }
  .ledger-analysis [role="tablist"], .detail-tabs { display: flex; width: 100%; }
  .ledger-analysis [role="tab"], .detail-tabs button { flex: 1; padding-inline: 4px; }
  .detail-tabs { font-size: var(--ledger-font); }
  .ledger-detail :deep(.table-tools > div) { width: 100%; justify-content: space-between; }
  .ledger-detail :deep(.table-tools select) { flex: 1 1 7rem; max-width: 100%; }
  .ledger-detail :deep(.mobile-entry > button > div) { flex-wrap: wrap; }
  .ledger-detail :deep(.mobile-entry > button > div > .shrink-0) { margin-inline-start: auto; }
}
</style>
