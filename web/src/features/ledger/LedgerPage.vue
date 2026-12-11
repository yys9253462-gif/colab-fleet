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

type LedgerSummaryOut = components["schemas"]["LedgerSummaryOut"];
type AuditLogOut = components["schemas"]["AuditLogOut"];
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
const drillAccountId = ref<string>(typeof route.query.account === "string" ? route.query.account : "");
const drillGpuType = ref<string>(typeof route.query.gpu === "string" ? route.query.gpu : "");

watch(
  () => [route.query.tab, route.query.account, route.query.gpu] as const,
  ([rawTab, rawAcc, rawGpu]) => {
    if (rawTab === "audit" || rawTab === "records") {
      detailTab.value = rawTab;
    }
    if (typeof rawAcc === "string" && rawAcc) {
      drillAccountId.value = rawAcc;
      detailTab.value = "records";
    }
    if (typeof rawGpu === "string" && rawGpu) {
      drillGpuType.value = rawGpu;
      detailTab.value = "records";
    }
  }
);

function toggleGpuDrill(gpuType: string): void {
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

async function exportLedgerCsv(): Promise<void> {
  if (exportingCsv.value) return;
  exportingCsv.value = true;
  try {
    const qs = new URLSearchParams({
      mode: mode.value,
      days: String(days.value)
    });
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
    triggerBlobDownload(blob, `算力账单-${mode.value}-${days.value}天-${todayStamp()}.csv`);
    ui.notify("success", "中文算力账单已导出", "已包含 UTF-8 表格头，可直接用电子表格软件打开");
  } catch (err) {
    ui.notify("error", "导出中文账单失败", err instanceof Error ? err.message : "");
  } finally {
    exportingCsv.value = false;
  }
}

async function exportSanitizedAudit(): Promise<void> {
  if (exportingAudit.value) return;
  exportingAudit.value = true;
  try {
    // 接口单页最多 200 条，分页拉全（上限 50 页即 1 万条），避免窗口内审计超过 200 条时被静默截断。
    const allItems: AuditLogOut[] = [];
    let serverTotal = 0;
    for (let pageNo = 0; pageNo < 50; pageNo++) {
      const data = await apiFetch<{ items: AuditLogOut[] | null; total: number }>(
        `/api/ledger/audit?days=${days.value}&limit=200&offset=${pageNo * 200}`
      );
      serverTotal = data.total ?? 0;
      const batch = data.items ?? [];
      allItems.push(...batch);
      if (batch.length < 200 || allItems.length >= serverTotal) break;
    }
    const payload = {
      exported_at: new Date().toISOString(),
      window_days: days.value,
      total: serverTotal,
      sanitized: true,
      items: allItems.map((row) => ({
        created_at: row.created_at,
        actor: row.actor || "系统",
        action: row.action,
        resource: row.resource || "",
        status: row.status,
        detail: row.detail || ""
      }))
    };
    const blob = new Blob([JSON.stringify(payload, null, 2)], {
      type: "application/json;charset=utf-8"
    });
    triggerBlobDownload(blob, `脱敏审计日志-${days.value}天-${todayStamp()}.json`);
    ui.notify(
      payload.items.length < serverTotal ? "info" : "success",
      "脱敏审计记录已导出",
      payload.items.length < serverTotal
        ? `已导出 ${payload.items.length} 条（窗口内共 ${serverTotal} 条，超出单次导出上限，请缩短时间窗口）`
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
  <div class="space-y-5">
    <QueryErrorBanner
      v-if="summaryQuery.isError.value && !summaryQuery.data.value"
      title="算力账本汇总加载失败"
      :message="summaryQuery.error.value instanceof Error ? summaryQuery.error.value.message : undefined"
      :retrying="summaryQuery.isFetching.value"
      @retry="summaryQuery.refetch()"
    />

    <!-- 顶栏：口径切换 + 统计窗口 + 导出与治理（去除与顶栏重复的大 H2 标题释放首屏高度） -->
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex flex-wrap items-center gap-2 text-xs">
        <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-surface p-1">
          <button
            type="button"
            class="rounded-lg px-3 py-1 font-medium transition"
            :class="
              mode === 'live'
                ? 'bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                : 'text-nexus-muted hover:text-nexus-text'
            "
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
            @click="selectMode('simulation')"
          >
            仿真演练
          </button>
        </div>

        <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-surface p-1">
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
          class="nexus-btn-secondary py-1.5"
          @click="exportLedgerCsv"
        >
          <Download class="h-3.5 w-3.5 text-blue-500" />
          {{ exportingCsv ? "导出中..." : "导出账单" }}
        </button>

        <button
          type="button"
          :disabled="exportingAudit"
          class="nexus-btn-secondary py-1.5"
          @click="exportSanitizedAudit"
        >
          <FileJson class="h-3.5 w-3.5 text-indigo-500" />
          {{ exportingAudit ? "导出中..." : "导出审计" }}
        </button>

        <button
          type="button"
          class="nexus-btn-secondary py-1.5 hover:border-rose-500/40 hover:text-rose-600 dark:hover:text-rose-400"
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
        '清理历史流水前建议先点右上角「导出账单」留档；系统操作审计日志独立留痕。'
      ]"
    />

    <!-- 顶部四枚核心账单指标卡 -->
    <div class="grid grid-cols-1 gap-3 min-[360px]:grid-cols-2 sm:gap-4 xl:grid-cols-4">
      <MetricCard
        label="今日已耗算力"
        :value="(summary?.today_consumed_cu ?? 0).toFixed(2)"
        unit="计算单元"
        :subtitle="`当前口径：${mode === 'live' ? '真实云端实扣' : '仿真演练'}`"
        tone="amber"
        :loading="summaryQuery.isLoading.value"
      >
        <template #icon><Flame class="h-4 w-4" /></template>
      </MetricCard>

      <MetricCard
        :label="`近 ${days} 天窗口消耗`"
        :value="(summary?.window_consumed_cu ?? 0).toFixed(2)"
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
    <div class="grid grid-cols-1 gap-5 xl:grid-cols-12">
      <section class="nexus-card p-5 xl:col-span-7">
        <div class="mb-3 flex flex-wrap items-center justify-between gap-2">
          <div>
            <h3 class="text-sm font-semibold text-nexus-text">近 {{ days }} 天每日算力消耗趋势</h3>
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
          <div class="nexus-skeleton h-[196px] w-full rounded-xl" />
          <div class="flex h-[15px] items-center justify-between pl-11">
            <div v-for="i in 5" :key="i" class="nexus-skeleton h-3 w-10" />
          </div>
        </div>
        <MiniLineChart
          v-else
          :data="curveData"
          :height="196"
          :variant="chartVariant"
          tone="sky"
          unit="计算单元"
          empty-text="所选窗口内暂无算力消耗记录"
        />
      </section>

      <section class="nexus-card p-5 xl:col-span-5">
        <div class="mb-3 flex items-center justify-between gap-2">
          <h3 class="text-sm font-semibold text-nexus-text">消耗结构分布</h3>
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

        <div v-if="breakdownTab === 'gpu'" class="space-y-3">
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
            class="block w-full space-y-1 rounded-xl border px-2.5 py-2 text-left transition"
            :class="
              drillGpuType === (item.gpu_type || '')
                ? 'border-blue-500/45 bg-blue-500/8 ring-1 ring-blue-500/20'
                : 'border-transparent hover:border-nexus-border hover:bg-nexus-elevated/60'
            "
            :title="drillGpuType === (item.gpu_type || '') ? '再次点击取消显卡筛选' : `点击联动筛选「${item.gpu_type || '未知显卡'}」账单流水`"
            @click="toggleGpuDrill(item.gpu_type || '')"
          >
            <div class="flex items-center justify-between gap-2 text-xs">
              <span class="truncate font-mono font-medium text-nexus-text">
                {{ item.gpu_type || "未知显卡" }}
              </span>
              <span class="num-tabular shrink-0 text-[11px] text-nexus-muted">
                {{ formatCu(item.consumed_cu, 2) }} · {{ item.duration_minutes.toFixed(0) }} 分钟
              </span>
            </div>
            <div class="h-1.5 overflow-hidden rounded-full bg-nexus-elevated">
              <div
                class="h-full rounded-full bg-gradient-to-r from-blue-500 to-indigo-500 transition-all"
                :style="{ width: `${Math.max(4, (item.consumed_cu / maxGpuSpend) * 100)}%` }"
              />
            </div>
          </button>
        </div>

        <div v-else class="space-y-3">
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
            class="block w-full space-y-1 rounded-xl border px-2.5 py-2 text-left transition"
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
              <span class="num-tabular shrink-0 text-[11px] text-nexus-muted">
                {{ formatCu(item.consumed_cu, 2) }} · {{ item.records_count }} 笔
              </span>
            </div>
            <div class="h-1.5 overflow-hidden rounded-full bg-nexus-elevated">
              <div
                class="h-full rounded-full bg-gradient-to-r from-emerald-500 to-teal-400 transition-all"
                :style="{ width: `${Math.max(4, (item.consumed_cu / maxAccountSpend) * 100)}%` }"
              />
            </div>
          </component>
        </div>
      </section>
    </div>

    <!-- 底部双页签：算力消耗流水表 vs 系统操作审计表 -->
    <div class="space-y-3">
      <div
        role="tablist"
        aria-label="账本与审计明细视图"
        class="inline-flex rounded-xl border border-nexus-border bg-nexus-surface p-1 text-xs"
      >
        <button
          type="button"
          role="tab"
          :aria-selected="detailTab === 'records'"
          :tabindex="detailTab === 'records' ? 0 : -1"
          class="inline-flex items-center gap-1.5 rounded-lg px-3.5 py-1.5 font-medium transition"
          :class="
            detailTab === 'records'
              ? 'bg-gradient-to-b from-blue-600 to-indigo-600 text-white shadow-sm'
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
              ? 'bg-gradient-to-b from-blue-600 to-indigo-600 text-white shadow-sm'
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
      <AuditLogsTable v-else :days="days" />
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
          建议在导出中文账单备份后再执行清理；操作审计留痕、账号凭据与在线节点不会受到任何影响。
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
