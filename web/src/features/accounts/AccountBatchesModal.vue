<script setup lang="ts">
// 账号 90 天算力批次查看、补录、先进先出顺位标识、精准过期/小时级临期展示、两步防误删与一键抢卡消纳弹窗
import { computed, onBeforeUnmount, reactive, ref, watch } from "vue";
import { useRouter } from "vue-router";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { AlertCircle, Clock3, Plus, Sparkles, Trash2, Zap } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import EmptyState from "@/shared/components/EmptyState.vue";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatShortTime } from "@/shared/utils/format";

type AccountOut = components["schemas"]["AccountOut"];
type AccountBatchesSummary = components["schemas"]["AccountBatchesSummary"];
type AddBatchInput = components["schemas"]["AddBatchInput"];
type CUBatchOut = components["schemas"]["CUBatchOut"];
type DeleteExpiredBatchesOutputBody = components["schemas"]["DeleteExpiredBatchesOutputBody"];

const MAX_BATCH_CU = 1_000_000;
const DAY_MS = 86_400_000;
const HOUR_MS = 3_600_000;
const EXPIRING_WINDOW_MS = 14 * DAY_MS;
const batchAmountFormat = new Intl.NumberFormat("zh-CN", {
  minimumFractionDigits: 1,
  maximumFractionDigits: 4
});

const props = defineProps<{
  open: boolean;
  account: AccountOut | null;
}>();

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
  (e: "changed"): void;
}>();

const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const queryClient = useQueryClient();
const deletingBatchIds = reactive(new Set<string>());
const confirmDeleteBatchId = ref<string | null>(null);
const cleanExpiredConfirmOpen = ref(false);
const grantedInputRef = ref<HTMLInputElement | null>(null);
const formError = ref("");
let confirmResetTimer: number | undefined;

watch(
  () => props.open,
  (isOpen) => {
    if (!isOpen) {
      confirmDeleteBatchId.value = null;
      cleanExpiredConfirmOpen.value = false;
      formError.value = "";
      window.clearTimeout(confirmResetTimer);
    }
  }
);

onBeforeUnmount(() => {
  window.clearTimeout(confirmResetTimer);
});

function requestDeleteBatch(batchId: string): void {
  if (deletingBatchIds.has(batchId) || !accountId.value) return;
  if (confirmDeleteBatchId.value === batchId) {
    confirmDeleteBatchId.value = null;
    window.clearTimeout(confirmResetTimer);
    deletingBatchIds.add(batchId);
    deleteBatchMutation.mutate({ account: accountId.value, batch: batchId });
    return;
  }
  confirmDeleteBatchId.value = batchId;
  window.clearTimeout(confirmResetTimer);
  confirmResetTimer = window.setTimeout(() => {
    if (confirmDeleteBatchId.value === batchId) {
      confirmDeleteBatchId.value = null;
    }
  }, 3500);
}

function focusGrantForm(): void {
  grantedInputRef.value?.focus({ preventScroll: true });
  grantedInputRef.value?.select();
}

const form = reactive({
  granted_cu: 100,
  valid_days: 90,
  note: ""
});

watch(
  () => [form.granted_cu, form.valid_days, form.note],
  () => {
    if (formError.value) formError.value = "";
  }
);

const accountId = computed(() => props.account?.id || "");

const batchesQuery = useQuery({
  queryKey: computed(() => ["account-batches", accountId.value]),
  queryFn: () =>
    apiFetch<AccountBatchesSummary>(
      `/api/accounts/${encodeURIComponent(accountId.value)}/batches`
    ),
  enabled: computed(() => props.open && Boolean(accountId.value))
});

function invalidateBatchRelatedQueries(account = accountId.value): void {
  void queryClient.invalidateQueries({ queryKey: ["account-batches", account] });
  // 账号卡余额来自 accounts-summary，总览与账本页来自 ledger-summary*（旧键 accounts / dashboard-overview 无任何查询使用）。
  void queryClient.invalidateQueries({ queryKey: ["accounts-summary"] });
  void queryClient.invalidateQueries({ queryKey: ["ledger-summary"] });
  void queryClient.invalidateQueries({ queryKey: ["ledger-summary-30d"] });
  void queryClient.invalidateQueries({ queryKey: ["system-preflight"] });
}

const addBatchMutation = useMutation({
  mutationFn: async () => {
    if (!accountId.value) throw new Error("未选定账号");
    const granted = Number(form.granted_cu);
    if (!Number.isFinite(granted) || granted <= 0) {
      throw new Error("请输入大于 0 的有效补录额度");
    }
    const rounded = Math.round(granted * 10_000) / 10_000;
    if (rounded === 0) {
      throw new Error("补录额度保留四位小数后至少需要 0.0001 计算单元");
    }
    if (rounded > MAX_BATCH_CU) {
      throw new Error(`单笔补录额度不能超过 ${MAX_BATCH_CU.toLocaleString("zh-CN")} 计算单元`);
    }
    const validDays = Math.round(Number(form.valid_days));
    if (!Number.isFinite(validDays) || validDays < 1 || validDays > 365) {
      throw new Error("有效天数需在 1 至 365 天之间");
    }
    const payload: AddBatchInput = {
      granted_cu: granted,
      valid_days: validDays,
      note: form.note.trim() || undefined
    };
    return apiFetch<CUBatchOut>(
      `/api/accounts/${encodeURIComponent(accountId.value)}/batches`,
      { method: "POST", body: payload }
    );
  },
  onSuccess: () => {
    form.note = "";
    formError.value = "";
    ui.notify("success", "计算单元批次已补录");
    invalidateBatchRelatedQueries();
    emit("changed");
  },
  onError: (err) => {
    const msg = err instanceof Error ? err.message : "请检查额度与有效天数";
    formError.value = msg;
    ui.notify("error", "补录批次失败", msg);
  }
});

const deleteBatchMutation = useMutation({
  mutationFn: ({ account, batch }: { account: string; batch: string }) => {
    return apiFetch<{ ok?: boolean; message?: string }>(
      `/api/accounts/${encodeURIComponent(account)}/batches/${encodeURIComponent(batch)}`,
      { method: "DELETE" }
    );
  },
  onSuccess: (res, { account }) => {
    ui.notify("success", res?.message || "算力批次已删除");
    invalidateBatchRelatedQueries(account);
    emit("changed");
  },
  onError: (err) => {
    ui.notify("error", "删除算力批次失败", err instanceof Error ? err.message : "");
  },
  onSettled: (_res, _err, { batch }) => {
    deletingBatchIds.delete(batch);
  }
});

const cleanExpiredMutation = useMutation({
  mutationFn: () => {
    if (!accountId.value) throw new Error("未选定账号");
    return apiFetch<DeleteExpiredBatchesOutputBody>(
      `/api/accounts/${encodeURIComponent(accountId.value)}/batches/expired`,
      { method: "DELETE" }
    );
  },
  onSuccess: (res) => {
    cleanExpiredConfirmOpen.value = false;
    if (res.deleted > 0) {
      ui.notify(
        "success",
        `已清理 ${res.deleted} 笔已过期/已耗尽批次`,
        "当前活跃算力余额与未到期批次均完好保留"
      );
    } else {
      ui.notify("info", "当前无需清理的历史批次", "所有批次均在有效期内且仍有余量");
    }
    invalidateBatchRelatedQueries();
    emit("changed");
  },
  onError: (err) => {
    ui.notify("error", "一键清理历史批次失败", err instanceof Error ? err.message : "请稍后重试");
  }
});

const summary = computed(() => batchesQuery.data.value);
const batches = computed(() => summary.value?.items ?? []);
const clock = ref(Date.now());

watch([() => props.open, accountId, batches], ([open, id, items], _, onCleanup) => {
  if (!open || !id) return;
  const expiries = items.map(item => ({ at: Date.parse(item.expires_at), hasBalance: item.remaining_cu > 0 }))
    .filter(expiry => Number.isFinite(expiry.at));
  const boundaries = expiries.flatMap(({ at, hasBalance }) => hasBalance ? [at - EXPIRING_WINDOW_MS, at] : [at])
    .sort((a, b) => a - b);
  let previous = batchesQuery.dataUpdatedAt.value || Date.now();
  let timer: number | undefined;
  function tick() {
    const now = Date.now();
    clock.value = now;
    if (boundaries.some(at => at > previous && at <= now)) {
      void batchesQuery.refetch({ cancelRefetch: false });
      void queryClient.invalidateQueries({ queryKey: ["accounts-summary"] });
    }
    previous = now;
    let next = boundaries.find(at => at > now) ?? Infinity;
    for (const { at, hasBalance } of expiries) {
      const remaining = at - now;
      if (remaining <= 0 || !hasBalance) continue;
      const unit = remaining <= DAY_MS ? HOUR_MS : DAY_MS;
      // 文字从 N 天（或小时）变为 N-1 时只更新本地时钟，不请求接口。
      next = Math.min(next, at - (Math.ceil(remaining / unit) - 1) * unit);
    }
    // 长于浏览器定时器上限时先唤醒重算，只有确实跨过窗口才重新取数。
    if (Number.isFinite(next)) timer = window.setTimeout(tick, Math.min(next - now, 2_147_483_647));
  }
  tick();
  onCleanup(() => window.clearTimeout(timer));
}, { immediate: true });

// 保留服务器的汇总及无批次账号的余额，只校正缓存快照中已跨过时间边界的额度。
const displayTotals = computed(() => {
  let active = summary.value?.active_balance ?? 0;
  let expiring = summary.value?.expiring_soon_cu ?? 0;
  for (const item of batches.value) {
    const remainingMs = Date.parse(item.expires_at) - clock.value;
    if (!Number.isFinite(remainingMs) || item.remaining_cu <= 0) continue;
    if (remainingMs <= 0) active -= item.remaining_cu;
    const wasExpiring = item.days_left <= 14;
    const nowExpiring = remainingMs > 0 && remainingMs <= EXPIRING_WINDOW_MS;
    if (wasExpiring !== nowExpiring) expiring += nowExpiring ? item.remaining_cu : -item.remaining_cu;
  }
  return {
    active: Math.max(0, Math.round(active * 10_000) / 10_000),
    expiring: Math.max(0, Math.round(expiring * 10_000) / 10_000)
  };
});

function isBatchExpired(item: CUBatchOut): boolean {
  const expMs = Date.parse(item.expires_at);
  if (Number.isFinite(expMs)) {
    return expMs <= clock.value;
  }
  return typeof item.days_left === "number" && item.days_left <= 0 && item.remaining_cu <= 0;
}

function isBatchActive(item: CUBatchOut): boolean {
  return !isBatchExpired(item) && item.remaining_cu > 0;
}

const activeBatchCount = computed(() => batches.value.filter(isBatchActive).length);
const inactiveBatchCount = computed(() => Math.max(0, batches.value.length - activeBatchCount.value));

// 先进先出（FIFO）有效批次扣减顺位（#1 表示下次计费最先扣减）
const fifoRankMap = computed<Record<string, number>>(() => {
  const map: Record<string, number> = {};
  let rank = 1;
  for (const item of batches.value) {
    if (isBatchActive(item)) {
      map[item.id] = rank;
      rank += 1;
    }
  }
  return map;
});

function formatBatchNote(note?: string): string {
  const raw = (note || "").trim();
  if (!raw) return "默认批次";
  return raw
    .replace(/colab\s+usage/gi, "谷歌云端算力扣减")
    .replace(/initial\s+sync/gi, "首次官方余额同步")
    .replace(/auto\s+sync/gi, "官方余额自动同步")
    .replace(/manual\s+grant/gi, "手工补录额度");
}

function formatBatchAmount(val: number): string {
  return Number.isFinite(val) ? batchAmountFormat.format(val) : "--";
}

function daysLeft(item: CUBatchOut): number {
  const ms = Date.parse(item.expires_at) - clock.value;
  return Number.isFinite(ms) ? Math.max(0, Math.ceil(ms / DAY_MS)) : Math.max(0, item.days_left || 0);
}

// 精准状态分色：优先区分「已过期」与「已耗尽」，不足 24 小时精确按小时展示，四级紧急度清晰分层
function urgencyMeta(item: CUBatchOut): {
  tone: StatusTone;
  label: string;
  bar: string;
  dimmed: boolean;
} {
  if (isBatchExpired(item)) {
    return { tone: "neutral", label: "已过期", bar: "bg-slate-400/70", dimmed: true };
  }
  if (item.remaining_cu <= 0) {
    return { tone: "neutral", label: "已耗尽", bar: "bg-slate-400", dimmed: true };
  }
  const expMs = Date.parse(item.expires_at);
  const remainMs = Number.isFinite(expMs) ? expMs - clock.value : Number.NaN;
  if (Number.isFinite(remainMs) && remainMs > 0 && remainMs <= DAY_MS) {
    const label =
      remainMs <= HOUR_MS
        ? "危急 · 不足 1 小时"
        : `危急 · 剩 ${Math.max(1, Math.ceil(remainMs / HOUR_MS))} 小时`;
    return {
      tone: "danger",
      label,
      bar: "bg-gradient-to-r from-rose-500 to-pink-500",
      dimmed: false
    };
  }
  const d = daysLeft(item);
  if (d <= 7) {
    return {
      tone: "danger",
      label: `危急 · 剩 ${d} 天`,
      bar: "bg-gradient-to-r from-rose-500 to-pink-500",
      dimmed: false
    };
  }
  if (d <= 14) {
    return {
      tone: "warning",
      label: `临期 · 剩 ${d} 天`,
      bar: "bg-gradient-to-r from-amber-500 to-orange-400",
      dimmed: false
    };
  }
  if (d <= 30) {
    return {
      tone: "info",
      label: `关注 · 剩 ${d} 天`,
      bar: "bg-gradient-to-r from-sky-500 to-indigo-500",
      dimmed: false
    };
  }
  return {
    tone: "success",
    label: `充裕 · 剩 ${d} 天`,
    bar: "bg-gradient-to-r from-emerald-500 to-teal-400",
    dimmed: false
  };
}

function remainingPct(item: CUBatchOut): number {
  if (item.granted_cu <= 0 || isBatchExpired(item)) return 0;
  const pct = (item.remaining_cu / item.granted_cu) * 100;
  if (item.remaining_cu > 0 && pct < 2) return 2;
  return Math.max(0, Math.min(100, Math.round(pct)));
}

function goConsumeInRacer(): void {
  if (!props.account || props.account.active_gpu_count > 0) return;
  draftStore.setRacerDraft({
    gpuTiers: [props.account.recommended_gpu || "L4-24GB", "T4-16GB"],
    accountIds: [props.account.id],
    sourceLabel: `优先消纳「${props.account.alias}」90 天临期批次`
  });
  emit("update:open", false);
  void router.push("/racer");
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="`90 天算力批次 · ${account?.alias || ''}`"
    subtitle="按先进先出追踪每笔额度剩余天数与四级紧急度，支持一键删除误录批次或直达抢卡消纳"
    size="lg"
    :busy="addBatchMutation.isPending.value || deletingBatchIds.size > 0 || cleanExpiredMutation.isPending.value"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <div class="flex h-7 w-7 items-center justify-center rounded-lg bg-amber-500/12 text-amber-600 dark:text-amber-400">
        <Clock3 class="h-4 w-4" />
      </div>
    </template>

    <QueryErrorBanner
      v-if="batchesQuery.isError.value"
      class="mb-4"
      :title="summary ? '批次刷新失败，当前显示上次读取的记录' : '计算单元批次读取失败'"
      :message="batchesQuery.error.value instanceof Error ? batchesQuery.error.value.message : undefined"
      :retrying="batchesQuery.isFetching.value"
      @retry="batchesQuery.refetch()"
    />

    <!-- 顶部 3 格汇总（不折行防挤压布局） -->
    <div v-if="summary" class="mb-4 grid grid-cols-1 gap-3 text-xs sm:grid-cols-3">
      <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3">
        <div class="text-nexus-muted">{{ account?.cu_balance_reported === false ? "本地批次余额" : "当前活跃余额" }}</div>
        <div class="mt-1.5 whitespace-nowrap font-mono text-base font-semibold num-tabular">
          {{ formatBatchAmount(displayTotals.active) }} 计算单元
        </div>
      </div>

      <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3">
        <div class="flex items-center justify-between gap-2">
          <span class="whitespace-nowrap text-nexus-muted">14 天内临期</span>
          <button
            v-if="displayTotals.expiring > 0 && account?.role !== 'storage'"
            type="button"
            class="inline-flex shrink-0 items-center gap-1 whitespace-nowrap rounded-lg bg-amber-500/15 px-2 py-0.5 text-[11px] font-medium text-amber-700 transition hover:bg-amber-500/25 disabled:cursor-not-allowed disabled:opacity-60 dark:text-amber-300"
            :disabled="Boolean(account?.active_gpu_count)"
            @click="goConsumeInRacer"
          >
            <Zap class="h-3 w-3 shrink-0" />
            {{ account?.active_gpu_count ? "已有显卡" : "去消纳" }}
          </button>
        </div>
        <div class="mt-1.5 whitespace-nowrap font-mono text-base font-semibold text-amber-600 dark:text-amber-400 num-tabular">
          {{ formatBatchAmount(displayTotals.expiring) }} 计算单元
        </div>
      </div>

      <div class="rounded-xl border border-nexus-border bg-nexus-elevated p-3">
        <div class="flex items-center justify-between gap-2">
          <span class="whitespace-nowrap text-nexus-muted">有效批次数</span>
          <span
            v-if="inactiveBatchCount > 0"
            class="whitespace-nowrap rounded-md bg-nexus-surface px-1.5 py-0.5 text-[10px] text-nexus-muted num-tabular"
          >
            可清理 {{ inactiveBatchCount }} 笔
          </span>
        </div>
        <div class="mt-1.5 flex items-baseline gap-1.5 whitespace-nowrap font-mono text-base font-semibold num-tabular">
          <span>{{ activeBatchCount }} 笔</span>
          <span v-if="batches.length > activeBatchCount" class="text-[11px] font-normal text-nexus-muted">
            / 共 {{ batches.length }} 笔
          </span>
        </div>
      </div>
    </div>

    <!-- 补录批次表单（两行舒展栅格：彻底杜绝字段标题与 30/60/90 天芯片折行错位） -->
    <form
      v-if="summary"
      class="mb-4 space-y-2.5 rounded-xl border border-nexus-border bg-nexus-elevated p-3.5 text-xs"
      @submit.prevent="addBatchMutation.mutate()"
    >
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
        <div>
          <label for="batch-granted-cu" class="mb-1 block whitespace-nowrap text-[11px] font-medium text-nexus-muted">
            新增额度（计算单元）
          </label>
          <input
            id="batch-granted-cu"
            ref="grantedInputRef"
            v-model.number="form.granted_cu"
            type="number"
            step="any"
            aria-describedby="batch-granted-hint"
            class="nexus-input bg-nexus-surface px-2.5 py-1.5 font-mono num-tabular"
          />
          <p id="batch-granted-hint" class="mt-1 text-[11px] text-nexus-muted">
            保留四位小数，单笔上限 {{ MAX_BATCH_CU.toLocaleString("zh-CN") }} 计算单元
          </p>
        </div>

        <div>
          <div class="mb-1 flex items-center justify-between gap-2">
            <label class="whitespace-nowrap text-[11px] font-medium text-nexus-muted">有效天数</label>
            <div class="inline-flex shrink-0 items-center gap-1">
              <button
                v-for="presetDays in ([30, 60, 90] as const)"
                :key="presetDays"
                type="button"
                :aria-pressed="form.valid_days === presetDays"
                class="whitespace-nowrap rounded-md border px-2 py-0.5 font-mono text-[10px] num-tabular transition"
                :class="
                  form.valid_days === presetDays
                    ? 'border-blue-500/45 bg-blue-500/12 font-semibold text-blue-700 dark:text-blue-300'
                    : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
                "
                @click="form.valid_days = presetDays"
              >
                {{ presetDays }} 天
              </button>
            </div>
          </div>
          <input
            v-model.number="form.valid_days"
            type="number"
            min="1"
            max="365"
            class="nexus-input bg-nexus-surface px-2.5 py-1.5 font-mono num-tabular"
          />
        </div>
      </div>

      <div class="flex flex-col gap-2.5 sm:flex-row sm:items-end">
        <div class="min-w-0 flex-1">
          <label class="mb-1 block whitespace-nowrap text-[11px] font-medium text-nexus-muted">批次备注</label>
          <input
            v-model="form.note"
            type="text"
            placeholder="例如：月度专业版额度续费"
            class="nexus-input bg-nexus-surface px-2.5 py-1.5"
          />
        </div>
        <button
          type="submit"
          :disabled="addBatchMutation.isPending.value"
          class="nexus-btn-primary shrink-0 whitespace-nowrap px-4 py-1.5"
        >
          <Plus class="h-3.5 w-3.5" />
          {{ addBatchMutation.isPending.value ? "补录中..." : "补录批次" }}
        </button>
      </div>

      <div
        v-if="formError"
        role="alert"
        class="flex items-center gap-1.5 rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-[11px] text-rose-700 dark:text-rose-300"
      >
        <AlertCircle class="h-3.5 w-3.5 shrink-0 text-rose-500" />
        <span>{{ formError }}</span>
      </div>
    </form>

    <!-- 加载骨架占位 -->
    <div v-if="batchesQuery.isLoading.value && batches.length === 0" class="space-y-2.5">
      <div v-for="i in 3" :key="i" class="rounded-xl border border-nexus-border bg-nexus-surface p-3 space-y-2.5">
        <div class="flex items-center justify-between gap-2">
          <div class="nexus-skeleton h-4 w-48" />
          <div class="nexus-skeleton h-5 w-24" />
        </div>
        <div class="nexus-skeleton h-1.5 w-full rounded-full" />
      </div>
    </div>

    <!-- 空状态 -->
    <EmptyState
      v-else-if="summary && batches.length === 0"
      compact
      illustration="inbox"
      title="暂无算力批次记录"
      description="可通过上方表单补录当前账号的 90 天计算单元有效期批次。"
      primary-label="去填写补录额度"
      @primary="focusGrantForm"
    />

    <!-- 四级紧急度可视化批次列表（带 FIFO 先进先出扣减顺位 + 一键清理过期/已耗尽批次） -->
    <div v-else-if="batches.length" class="space-y-2.5 text-xs">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <span class="text-[11px] font-medium text-nexus-muted">
          批次明细（按到期先后自动顺位扣减）
        </span>
        <button
          v-if="inactiveBatchCount > 0"
          type="button"
          :disabled="cleanExpiredMutation.isPending.value"
          class="inline-flex min-h-[30px] items-center gap-1.5 whitespace-nowrap rounded-lg border border-amber-500/35 bg-amber-500/10 px-2.5 py-1 text-[11px] font-medium text-amber-800 transition hover:bg-amber-500/18 disabled:opacity-45 dark:text-amber-300"
          @click="cleanExpiredConfirmOpen = true"
        >
          <Sparkles class="h-3 w-3 shrink-0" />
          {{
            cleanExpiredMutation.isPending.value
              ? "清理中..."
              : `清理已过期/已耗尽（${inactiveBatchCount} 笔）`
          }}
        </button>
      </div>
      <div
        v-for="item in batches"
        :key="item.id"
        class="rounded-xl border p-3 transition"
        :class="
          urgencyMeta(item).dimmed
            ? 'border-nexus-border/75 bg-nexus-elevated/45 opacity-80'
            : 'border-nexus-border bg-nexus-surface'
        "
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex min-w-0 flex-wrap items-center gap-2">
            <span
              v-if="fifoRankMap[item.id]"
              class="inline-flex shrink-0 items-center whitespace-nowrap rounded-md border px-1.5 py-0.5 font-mono text-[10px] font-semibold num-tabular"
              :class="
                fifoRankMap[item.id] === 1
                  ? 'border-sky-500/40 bg-sky-500/12 text-sky-700 dark:text-sky-300'
                  : 'border-nexus-border bg-nexus-elevated text-nexus-muted'
              "
              :title="fifoRankMap[item.id] === 1 ? '按先进先出顺序，下次计费将最先消耗该批次' : `先进先出扣减顺位第 ${fifoRankMap[item.id]} 位`"
            >
              {{ fifoRankMap[item.id] === 1 ? "#1 优先扣减" : `#${fifoRankMap[item.id]}` }}
            </span>

            <span class="whitespace-nowrap font-mono font-semibold text-nexus-text num-tabular">
              {{ formatBatchAmount(isBatchExpired(item) ? 0 : item.remaining_cu) }} / {{ formatBatchAmount(item.granted_cu) }} 计算单元
            </span>
            <StatusBadge :tone="urgencyMeta(item).tone" :label="urgencyMeta(item).label" size="xs" />
            <span class="truncate text-[11px] text-nexus-muted" :title="formatBatchNote(item.note)">
              {{ formatBatchNote(item.note) }}
            </span>
          </div>

          <div class="flex shrink-0 items-center gap-2">
            <span class="whitespace-nowrap font-mono text-[11px] text-nexus-muted num-tabular">
              {{ isBatchExpired(item) ? "已于" : "到期" }} {{ formatShortTime(item.expires_at) }}
            </span>
            <button
              type="button"
              :disabled="deletingBatchIds.has(item.id)"
              :title="confirmDeleteBatchId === item.id ? '再次点击将永久删除该批次' : '删除该算力批次（需二次点击确认）'"
              class="inline-flex min-h-[28px] items-center gap-1 whitespace-nowrap rounded-lg border px-2 py-0.5 text-[11px] font-medium transition disabled:opacity-45"
              :class="
                confirmDeleteBatchId === item.id
                  ? 'border-rose-600 bg-rose-600 text-white shadow-sm hover:bg-rose-500'
                  : 'border-rose-500/30 bg-rose-500/10 text-rose-600 hover:bg-rose-500/20 dark:text-rose-400'
              "
              @click="requestDeleteBatch(item.id)"
            >
              <Trash2 class="h-3 w-3" />
              {{ deletingBatchIds.has(item.id) ? "删除中" : confirmDeleteBatchId === item.id ? "确认删除？" : "删除" }}
            </button>
          </div>
        </div>

        <div class="mt-2 h-1.5 w-full overflow-hidden rounded-full bg-nexus-elevated">
          <div
            class="h-full rounded-full transition-all duration-300"
            :class="urgencyMeta(item).bar"
            :style="{ width: `${remainingPct(item)}%` }"
          />
        </div>
      </div>
    </div>
  </ModalDialog>

  <ConfirmActionModal
    :open="cleanExpiredConfirmOpen"
    title="一键清理已过期与已耗尽批次"
    :description="`确定清理「${account?.alias || ''}」下共 ${inactiveBatchCount} 笔已过期或余额归零的历史批次？仅移除失效记录，当前有效算力余额与未到期批次不受任何影响。`"
    confirm-label="确认清理"
    :loading="cleanExpiredMutation.isPending.value"
    @update:open="(v) => (cleanExpiredConfirmOpen = v)"
    @confirm="cleanExpiredMutation.mutate()"
  />
</template>
