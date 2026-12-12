<script setup lang="ts">
// 算力消耗明细分页表子组件（支持筛选、翻页防闪烁、点击行展开完整备注与一键复制、正负调账分色与空态引导）
import { computed, ref, watch } from "vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import { keepPreviousData, useQuery } from "@tanstack/vue-query";
import { ChevronDown, ChevronLeft, ChevronRight, RefreshCw } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import { useUiStore } from "@/shared/stores/uiStore";
import { maskSensitive } from "@/shared/utils/format";
import { formatLedgerAmount, formatRecordTime, ledgerRecordParams, type LedgerGpuFilter } from "./ledgerRecords";
import type { components } from "@/shared/api/schema.generated";
import CopyButton from "@/shared/components/CopyButton.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import EmptyState from "@/shared/components/EmptyState.vue";

type LedgerRecordOut = components["schemas"]["LedgerRecordOut"];
type AccountSpendStat = components["schemas"]["AccountSpendStat"];
type GPUSpendStat = components["schemas"]["GPUSpendStat"];

interface RecordsListRes {
  items: LedgerRecordOut[] | null;
  total: number;
}

const props = withDefaults(
  defineProps<{
    /** 当前口径（live 真实云端 / simulation 仿真演练） */
    mode: "live" | "simulation";
    /** 统计窗口天数 */
    days: number;
    /** 可供筛选的账号维度汇总 */
    accounts: AccountSpendStat[];
    /** 可供筛选的显卡维度汇总 */
    gpuTypes: GPUSpendStat[];
    /** 外部双向联动钻取的账号编号 */
    accountFilter?: string;
    /** 外部双向联动钻取的显卡档位 */
    gpuFilter?: LedgerGpuFilter;
  }>(),
  { accountFilter: "", gpuFilter: "" }
);

const emit = defineEmits<{
  (e: "go-racer"): void;
  (e: "switch-mode", next: "live" | "simulation"): void;
  (e: "update:accountFilter", val: string): void;
  (e: "update:gpuFilter", val: LedgerGpuFilter): void;
}>();

const ui = useUiStore();
const pageSize = ref<number>(15);
const page = ref(1);
const jumpPageInput = ref("");
const selectedAccountId = ref(props.accountFilter || "");
const selectedGpuType = ref<LedgerGpuFilter>(props.gpuFilter);
const namedGpuTypes = computed(() => props.gpuTypes.filter(gpu => gpu.gpu_type));
// 原有选项值保留实际卡型名；额外的表单选项不能占用任何历史卡型的值。
const unassignedOption = computed(() => {
  const names = new Set(namedGpuTypes.value.map(gpu => gpu.gpu_type));
  if (selectedGpuType.value) names.add(selectedGpuType.value);
  let option = "未关联显卡";
  while (names.has(option)) option += "_";
  return option;
});
const gpuSelection = computed({
  get: () => selectedGpuType.value ?? unassignedOption.value,
  set: (value: string) => { selectedGpuType.value = value === unassignedOption.value ? null : value; }
});
const expandedRowId = ref<string | null>(null);
const sectionRef = ref<HTMLElement | null>(null);

watch(
  () => props.accountFilter,
  (val) => {
    const next = val || "";
    if (next !== selectedAccountId.value) selectedAccountId.value = next;
  }
);

watch(
  () => props.gpuFilter,
  (val) => {
    if (val !== selectedGpuType.value) selectedGpuType.value = val;
  }
);

watch(selectedAccountId, (val) => {
  if (val !== (props.accountFilter || "")) emit("update:accountFilter", val);
});

watch(selectedGpuType, (val) => {
  if (val !== props.gpuFilter) emit("update:gpuFilter", val);
});

const hasActiveFilter = computed(() => Boolean(selectedAccountId.value) || selectedGpuType.value !== "");

watch(
  () => [props.mode, props.days, selectedAccountId.value, selectedGpuType.value, pageSize.value],
  () => {
    page.value = 1;
    expandedRowId.value = null;
  }
);

const queryUrl = computed(() => {
  const qs = ledgerRecordParams(props.mode, props.days, selectedAccountId.value, selectedGpuType.value);
  qs.set("limit", String(pageSize.value));
  qs.set("offset", String((page.value - 1) * pageSize.value));
  return `/api/ledger/records?${qs.toString()}`;
});

const recordsQuery = useQuery({
  queryKey: computed(() => ["ledger-records", queryUrl.value]),
  queryFn: () => apiFetch<RecordsListRes>(queryUrl.value),
  placeholderData: keepPreviousData
});

const items = computed(() => (recordsQuery.data.value?.items ?? []).map(row => ({ ...row, amount: resolveAmountDisplay(row) })));
const total = computed(() => recordsQuery.data.value?.total ?? 0);
const totalPages = computed(() => Math.max(1, Math.ceil(total.value / pageSize.value)));
// 清理或筛选后总页数变少时把当前页拉回范围内，避免停在越界空页。
watch(totalPages, (maxPage) => {
  if (page.value > maxPage) page.value = maxPage;
});

function goPage(next: number): void {
  const clamped = Math.max(1, Math.min(totalPages.value, Math.round(next)));
  if (clamped === page.value) return;
  page.value = clamped;
  expandedRowId.value = null;
  sectionRef.value?.scrollIntoView({ behavior: "smooth", block: "start" });
}

function submitJumpPage(): void {
  const parsed = Number(jumpPageInput.value);
  if (Number.isFinite(parsed) && parsed >= 1) {
    goPage(parsed);
  }
  jumpPageInput.value = "";
}

function resetFilters(): void {
  selectedAccountId.value = "";
  selectedGpuType.value = "";
}

function toggleExpand(id: string): void {
  expandedRowId.value = expandedRowId.value === id ? null : id;
}

function resolveAmountDisplay(row: LedgerRecordOut) {
  const adjustment = row.balance_adjustment_cu ?? 0;
  let kind = "";
  if (adjustment > 0) kind = "余额调增";
  else if (adjustment < 0) kind = "余额调减";
  else if (row.cu_consumed < 0) kind = row.note?.startsWith("停机估算冲回") ? "停机估算冲回" : "用量冲回";
  else if (row.cu_consumed > 0 && row.duration_minutes === 0) kind = "余额实扣";
  return {
    text: `${adjustment > 0 ? "+" : ""}${formatLedgerAmount(adjustment || row.cu_consumed)} 计算单元`,
    toneClass: adjustment > 0 || (!adjustment && row.cu_consumed < 0)
      ? "text-emerald-600 dark:text-emerald-400" : "text-amber-600 dark:text-amber-400",
    kindLabel: [row.gpu_type, kind].filter(Boolean).join(" · ") || "未关联显卡",
    duration: !adjustment && row.duration_minutes > 0 ? `${row.duration_minutes.toFixed(1)} 分钟` : ""
  };
}

function buildCopyText(row: LedgerRecordOut & { amount: ReturnType<typeof resolveAmountDisplay> }): string {
  const accName = ui.privacyMask
    ? maskSensitive(row.account_alias || row.account_id || "未知账号", true, 2, 1)
    : row.account_alias || row.account_id || "未知账号";
  const amount = row.amount;
  return `[${formatRecordTime(row.created_at)}] ${accName} | ${amount.kindLabel} | ${amount.text} | ${row.note || "无备注"}`;
}
</script>

<template>
  <section ref="sectionRef" class="ledger-table nexus-card space-y-4 rounded-2xl p-5">
    <!-- 顶部筛选条 -->
    <div class="table-tools flex flex-wrap items-center justify-between gap-3">
      <div class="flex flex-wrap items-center gap-2 text-xs">
        <select
          v-model="selectedAccountId"
          aria-label="按账号筛选账单流水"
          class="nexus-select w-auto bg-nexus-bg px-3 py-1.5"
        >
          <option value="">全部账号</option>
          <option v-for="acc in accounts" :key="acc.account_id" :value="acc.account_id">
            {{ maskSensitive(acc.account_alias || acc.account_id, ui.privacyMask, 2, 1) }}
            （{{ acc.records_count }} 笔）
          </option>
        </select>

        <select
          v-model="gpuSelection"
          aria-label="按显卡档位筛选账单流水"
          class="nexus-select w-auto bg-nexus-bg px-3 py-1.5"
        >
          <option value="">全部显卡档位</option>
          <option :value="unassignedOption">未关联显卡</option>
          <option v-for="gpu in namedGpuTypes" :key="gpu.gpu_type" :value="gpu.gpu_type">
            {{ gpu.gpu_type }}（{{ gpu.records_count }} 笔）
          </option>
        </select>

        <button
          v-if="hasActiveFilter"
          type="button"
          class="text-xs font-medium text-sky-600 hover:underline dark:text-sky-400"
          @click="resetFilters"
        >
          重置筛选
        </button>
      </div>

      <div class="flex items-center gap-2 text-xs text-nexus-muted">
        <span class="font-mono tabular-nums">共 {{ total }} 条流水</span>
        <button
          type="button"
          class="nexus-btn-secondary px-2.5 py-1.5"
          @click="recordsQuery.refetch()"
        >
          <RefreshCw class="h-3.5 w-3.5" :class="recordsQuery.isFetching.value ? 'animate-spin' : ''" />
          刷新
        </button>
      </div>
    </div>

    <QueryErrorBanner
      v-if="recordsQuery.isError.value && items.length === 0"
      :message="recordsQuery.error.value instanceof Error ? recordsQuery.error.value.message : undefined"
      :retrying="recordsQuery.isFetching.value"
      @retry="recordsQuery.refetch()"
    />
    <EmptyState
      v-else-if="!recordsQuery.isLoading.value && items.length === 0"
      :title="hasActiveFilter ? '当前筛选条件下暂无账单流水' : '所选窗口内暂无算力消耗流水'"
      :description="
        hasActiveFilter
          ? '可点击下方一键重置筛选，查看全部账号与显卡档位的对账明细。'
          : '节点运行计费与账号余额补录均会自动入账；可前往发起抢卡或切换另一运行口径查看。'
      "
      :illustration="hasActiveFilter ? 'search' : 'chart'"
      :primary-label="hasActiveFilter ? '一键重置筛选' : '前往多区域抢卡'"
      :secondary-label="hasActiveFilter ? undefined : mode === 'live' ? '切至仿真口径' : '切至真实口径'"
      compact
      @primary="hasActiveFilter ? resetFilters() : emit('go-racer')"
      @secondary="emit('switch-mode', mode === 'live' ? 'simulation' : 'live')"
    />

    <template v-else>
      <!-- 手机端零横滚高密度账单流水卡片列表（<768px） -->
      <div
        class="space-y-2.5 transition-opacity duration-150 md:hidden"
        :class="recordsQuery.isPlaceholderData.value ? 'opacity-65' : 'opacity-100'"
      >
        <div
          v-for="row in items"
          :key="row.id"
          class="mobile-entry rounded-xl border border-nexus-border bg-nexus-elevated/35 p-3.5 text-xs transition-colors"
          :class="expandedRowId === row.id ? 'border-sky-500/45 bg-sky-500/5' : ''"
        >
          <button
            type="button"
            class="w-full text-left"
            :aria-expanded="expandedRowId === row.id"
            @click="toggleExpand(row.id)"
          >
            <div class="flex items-start justify-between gap-2">
              <div class="min-w-0">
                <div class="flex flex-wrap items-center gap-1.5">
                  <span class="truncate font-semibold text-nexus-text">
                    {{
                      ui.privacyMask
                        ? maskSensitive(row.account_alias || row.account_id || "未知账号", true, 2, 1)
                        : row.account_alias || row.account_id || "未知账号"
                    }}
                  </span>
                  <StatusBadge
                    :tone="row.mode === 'live' ? 'success' : 'warning'"
                    :label="row.mode === 'live' ? '真实云端' : '仿真演练'"
                    size="xs"
                  />
                </div>
                <div class="mt-1 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-[11px] text-nexus-muted num-tabular">
                  <span class="text-nexus-secondary">{{ row.amount.kindLabel }}</span>
                  <template v-if="row.amount.duration">
                    <span>·</span>
                    <span>{{ row.amount.duration }}</span>
                  </template>
                </div>
              </div>
              <div class="flex shrink-0 items-center gap-1.5">
                <span class="font-mono text-sm font-semibold num-tabular" :class="row.amount.toneClass">
                  {{ row.amount.text }}
                </span>
                <ChevronDown
                  class="h-4 w-4 text-nexus-muted transition-transform duration-150"
                  :class="expandedRowId === row.id ? 'rotate-180 text-sky-500' : ''"
                />
              </div>
            </div>
            <div class="mt-2 flex items-center justify-between gap-2 text-[11px] text-nexus-muted">
              <span class="truncate">{{ row.note || "无备注" }}</span>
              <span class="shrink-0 font-mono num-tabular">{{ formatRecordTime(row.created_at) }}</span>
            </div>
          </button>

          <div
            v-if="expandedRowId === row.id"
            class="mt-2.5 space-y-2 border-t border-nexus-border/70 pt-2.5"
          >
            <div class="font-mono text-[10px] text-nexus-muted break-all">流水编号：{{ row.id }}</div>
            <p class="whitespace-pre-wrap break-words text-xs leading-relaxed text-nexus-text">
              {{ row.note || "该条流水未附带额外备注说明。" }}
            </p>
            <div class="flex justify-end">
              <CopyButton :text="buildCopyText(row)" label="复制流水" toast-target="算力账单流水" size="xs" />
            </div>
          </div>
        </div>
      </div>

      <!-- 平板及桌面端八列高清表格（≥768px） -->
      <div
        class="hidden overflow-x-auto rounded-xl border border-nexus-border transition-opacity duration-150 md:block"
        :class="recordsQuery.isPlaceholderData.value ? 'opacity-65' : 'opacity-100'"
      >
      <table aria-label="算力消耗流水" class="w-full min-w-[700px] border-collapse text-left text-xs">
        <thead>
          <tr class="border-b border-nexus-border bg-nexus-elevated/60 text-nexus-muted">
            <th class="w-8 px-2 py-2.5 font-medium" aria-label="展开" />
            <th class="px-3 py-2.5 font-medium">入账时间</th>
            <th class="px-3 py-2.5 font-medium">所属账号</th>
            <th class="px-3 py-2.5 font-medium">显卡档位 / 类型</th>
            <th class="px-3 py-2.5 text-right font-medium">计费时长</th>
            <th class="px-3 py-2.5 text-right font-medium">用量 / 余额调整</th>
            <th class="px-3 py-2.5 font-medium">口径</th>
            <th class="px-3 py-2.5 font-medium">流水备注（点击行展开）</th>
          </tr>
        </thead>
        <tbody class="divide-y divide-nexus-border/70">
          <template v-for="row in items" :key="row.id">
            <tr
              class="cursor-pointer transition-colors hover:bg-nexus-elevated/45"
              tabindex="0"
              :aria-expanded="expandedRowId === row.id"
              @keydown.enter.prevent="toggleExpand(row.id)"
              @keydown.space.prevent="toggleExpand(row.id)"
              :class="expandedRowId === row.id ? 'bg-sky-500/6' : ''"
              @click="toggleExpand(row.id)"
            >
              <td class="px-2 py-2.5 text-center text-nexus-muted">
                <ChevronDown
                  class="inline-block h-3.5 w-3.5 transition-transform duration-150"
                  :class="expandedRowId === row.id ? 'rotate-180 text-sky-500' : ''"
                />
              </td>
              <td class="whitespace-nowrap px-3 py-2.5 font-mono text-[11px] text-nexus-muted tabular-nums">
                {{ formatRecordTime(row.created_at) }}
              </td>
              <td class="whitespace-nowrap px-3 py-2.5 font-medium text-nexus-text">
                {{
                  ui.privacyMask
                    ? maskSensitive(row.account_alias || row.account_id || "未知账号", true, 2, 1)
                    : row.account_alias || row.account_id || "未知账号"
                }}
              </td>
              <td class="whitespace-nowrap px-3 py-2.5 font-mono text-[11px] text-nexus-text">
                {{ row.amount.kindLabel }}
              </td>
              <td class="whitespace-nowrap px-3 py-2.5 text-right font-mono text-nexus-muted tabular-nums">
                {{ row.amount.duration || "—" }}
              </td>
              <td
                class="whitespace-nowrap px-3 py-2.5 text-right font-mono font-semibold tabular-nums"
                :class="row.amount.toneClass"
              >
                {{ row.amount.text }}
              </td>
              <td class="whitespace-nowrap px-3 py-2.5">
                <StatusBadge
                  :tone="row.mode === 'live' ? 'success' : 'warning'"
                  :label="row.mode === 'live' ? '真实云端' : '仿真演练'"
                  size="xs"
                />
              </td>
              <td class="max-w-[340px] truncate px-3 py-2.5 text-nexus-muted" :title="row.note">
                {{ row.note || "--" }}
              </td>
            </tr>
            <!-- 点击展开的完整流水对账详情 -->
            <tr v-if="expandedRowId === row.id" class="bg-nexus-elevated/35">
              <td colspan="8" class="px-4 py-3">
                <div class="flex flex-wrap items-start justify-between gap-3 rounded-xl border border-nexus-border bg-nexus-surface/90 p-3 text-xs">
                  <div class="min-w-0 flex-1 space-y-1.5">
                    <div class="flex flex-wrap items-center gap-2 text-[11px] text-nexus-muted">
                      <span class="font-mono">流水编号：{{ row.id }}</span>
                      <span>·</span>
                      <span>入账时间：{{ formatRecordTime(row.created_at) }}</span>
                    </div>
                    <p class="whitespace-pre-wrap break-words leading-relaxed text-nexus-text">
                      {{ row.note || "该条流水未附带额外备注说明。" }}
                    </p>
                  </div>
                  <div class="shrink-0" @click.stop>
                    <CopyButton :text="buildCopyText(row)" label="复制流水" toast-target="算力账单流水" size="xs" />
                  </div>
                </div>
              </td>
            </tr>
          </template>
        </tbody>
      </table>
      </div>
    </template>

    <!-- 分页器（支持 15/30/50 每页条数切换、首末页与直达跳页） -->
    <div v-if="total > 15" class="flex min-w-0 flex-wrap items-center justify-between gap-3 border-t border-nexus-border pt-3 text-xs text-nexus-muted">
      <div class="flex flex-wrap items-center gap-2">
        <span class="font-mono tabular-nums">第 {{ page }} / {{ totalPages }} 页（共 {{ total }} 条）</span>
        <select
          v-model.number="pageSize"
          aria-label="每页显示账单流水条数"
          class="nexus-select w-auto rounded-lg bg-nexus-surface px-2 py-1 text-[11px]"
        >
          <option :value="15">15 条/页</option>
          <option :value="30">30 条/页</option>
          <option :value="50">50 条/页</option>
        </select>
      </div>
      <div v-if="totalPages > 1" class="flex flex-wrap items-center gap-1.5">
        <button
          type="button"
          :disabled="page <= 1"
          class="min-h-[34px] rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45 sm:min-h-0 sm:px-2"
          @click="goPage(1)"
        >
          首页
        </button>
        <button
          type="button"
          :disabled="page <= 1"
          class="inline-flex min-h-[34px] items-center gap-0.5 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45 sm:min-h-0 sm:px-2"
          @click="goPage(page - 1)"
        >
          <ChevronLeft class="h-3.5 w-3.5" />
          上一页
        </button>
        <form class="inline-flex items-center gap-1" @submit.prevent="submitJumpPage">
          <input
            v-model="jumpPageInput"
            type="number"
            min="1"
            :max="totalPages"
            placeholder="页码"
            aria-label="跳转到指定页码"
            class="nexus-input w-14 rounded-lg bg-nexus-bg px-2 py-1 text-center font-mono text-[11px] num-tabular"
          />
          <button
            type="submit"
            class="min-h-[34px] rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated sm:min-h-0 sm:px-2"
          >
            跳转
          </button>
        </form>
        <button
          type="button"
          :disabled="page >= totalPages"
          class="inline-flex min-h-[34px] items-center gap-0.5 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45 sm:min-h-0 sm:px-2"
          @click="goPage(page + 1)"
        >
          下一页
          <ChevronRight class="h-3.5 w-3.5" />
        </button>
        <button
          type="button"
          :disabled="page >= totalPages"
          class="rounded-lg border border-nexus-border bg-nexus-surface px-2 py-1 text-[11px] text-nexus-text transition hover:bg-nexus-elevated disabled:cursor-not-allowed disabled:opacity-45"
          @click="goPage(totalPages)"
        >
          末页
        </button>
      </div>
    </div>
  </section>
</template>
