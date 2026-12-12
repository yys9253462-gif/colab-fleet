<script setup lang="ts">
// 多账号保险库卡片网格子组件（搜索/状态快筛/余额临期排序、状态光带、余额进度条、多档显卡续航速览与单号解冷）
import { computed, onBeforeUnmount, ref, watch } from "vue";
import { Clock3, Cpu, KeyRound, Pencil, RefreshCw, RotateCcw, Search, Trash2, X, Zap } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu, maskEmail, maskSensitive } from "@/shared/utils/format";
import { ACCOUNT_RUNWAY_TIERS, GPU_TIER_SPECS, type GpuTierSpec } from "@/shared/utils/gpuTiers";

type AccountOut = components["schemas"]["AccountOut"];

export type AccountCardFilter = "all" | "active" | "cooldown" | "expiring" | "unreported";

const props = withDefaults(
  defineProps<{
    accounts: AccountOut[];
    loading: boolean;
    simulationMode?: boolean;
    syncingAccountIds: ReadonlySet<string>;
    clearingCooldownId?: string | null;
    initialFilter?: AccountCardFilter;
    initialKeyword?: string;
  }>(),
  {
    simulationMode: false,
    clearingCooldownId: null,
    initialFilter: "all",
    initialKeyword: ""
  }
);

const emit = defineEmits<{
  (e: "sync", id: string): void;
  (e: "clear-cooldown", acc: AccountOut): void;
  (e: "batches", acc: AccountOut): void;
  (e: "edit", acc: AccountOut): void;
  (e: "delete", acc: AccountOut): void;
  (e: "open-oauth"): void;
  (e: "open-cli"): void;
  (e: "reauthorize", acc: AccountOut): void;
  (e: "open-create"): void;
  (e: "view-nodes", acc: AccountOut): void;
  (e: "race-account", payload: { account: AccountOut; gpuTier?: string }): void;
}>();

const ui = useUiStore();
function displayAlias(alias: string): string {
  if (!ui.privacyMask) return alias;
  const letters = Array.from(alias);
  if (letters.length < 4) return (letters.length > 1 ? letters[0] : "") + "****";
  return letters.slice(0, 2).join("") + "****" + letters[letters.length - 1];
}
const searchKeyword = ref(props.initialKeyword || "");
const debouncedKeyword = ref((props.initialKeyword || "").trim().toLowerCase());
const statusFilter = ref<AccountCardFilter>(props.initialFilter || "all");
const sortBy = ref<"default" | "balance_desc" | "expiring_desc">(
  props.initialFilter === "expiring" ? "expiring_desc" : "default"
);

watch(
  () => props.initialFilter,
  (next) => {
    if (!next) return;
    statusFilter.value = next;
    if (next === "expiring" && sortBy.value === "default") {
      sortBy.value = "expiring_desc";
    }
  }
);

watch(
  () => props.initialKeyword,
  (next) => {
    const val = next || "";
    if (val !== searchKeyword.value) {
      searchKeyword.value = val;
      debouncedKeyword.value = val.trim().toLowerCase();
    }
  }
);

let searchTimer: number | undefined;
watch(searchKeyword, (val) => {
  window.clearTimeout(searchTimer);
  searchTimer = window.setTimeout(() => {
    debouncedKeyword.value = val.trim().toLowerCase();
  }, 180);
});
onBeforeUnmount(() => {
  window.clearTimeout(searchTimer);
});

const statusCounts = computed(() => {
  const list = props.accounts;
  return {
    all: list.length,
    active: list.filter((a) => a.status === "active").length,
    cooldown: list.filter((a) => a.status === "cooldown").length,
    expiring: list.filter((a) => (a.expiring_soon_cu || 0) > 0).length,
    unreported: list.filter((a) => a.cu_balance_reported === false).length
  };
});

const hasActiveFilter = computed(
  () => Boolean(searchKeyword.value.trim()) || statusFilter.value !== "all" || sortBy.value !== "default"
);

const filteredAccounts = computed(() => {
  const kw = debouncedKeyword.value;
  const list = props.accounts.filter((acc) => {
    if (statusFilter.value === "active" && acc.status !== "active") return false;
    if (statusFilter.value === "cooldown" && acc.status !== "cooldown") return false;
    if (statusFilter.value === "expiring" && (acc.expiring_soon_cu || 0) <= 0) return false;
    if (statusFilter.value === "unreported" && acc.cu_balance_reported !== false) return false;
    if (!kw) return true;
    return (
      acc.alias.toLowerCase().includes(kw) ||
      acc.email.toLowerCase().includes(kw) ||
      (acc.note || "").toLowerCase().includes(kw)
    );
  });
  if (sortBy.value === "balance_desc") {
    return [...list].sort((a, b) => (b.cu_balance_reported === false ? -1 : b.cu_balance || 0) - (a.cu_balance_reported === false ? -1 : a.cu_balance || 0));
  }
  if (sortBy.value === "expiring_desc") {
    return [...list].sort((a, b) => (b.expiring_soon_cu || 0) - (a.expiring_soon_cu || 0));
  }
  return list;
});

function resetFilters(): void {
  searchKeyword.value = "";
  debouncedKeyword.value = "";
  statusFilter.value = "all";
  sortBy.value = "default";
}

const TIER_LABEL: Record<string, string> = {
  free: "免费版",
  pro: "专业版",
  pro_plus: "专业加强版",
  enterprise: "企业版"
};

// 动态组装账号续航速览梯队：始终覆盖基础 4 档 + 若推荐卡为 H100/A100-80G 等更高档则自动并入并高亮对齐
function resolveRunwayTiersForAccount(acc: AccountOut): Array<{ tier: string; label: string; rate: number; recommended: boolean }> {
  const rec = (acc.recommended_gpu || "").trim();
  const baseList: GpuTierSpec[] = [...ACCOUNT_RUNWAY_TIERS];
  const h100Spec = GPU_TIER_SPECS.find((s) => s.tier === "H100-80GB");
  if (rec) {
    const matched = GPU_TIER_SPECS.find((s) => s.tier.toLowerCase() === rec.toLowerCase());
    if (matched && !baseList.some((b) => b.tier === matched.tier)) {
      baseList.push(matched);
    }
  } else if (h100Spec && acc.cu_balance >= 200 && !baseList.some((b) => b.tier === h100Spec.tier)) {
    baseList.push(h100Spec);
  }
  return baseList.map((spec) => ({
    tier: spec.tier,
    label: spec.shortName,
    rate: spec.cuPerHour,
    recommended: Boolean(rec && spec.tier.toLowerCase() === rec.toLowerCase())
  }));
}

const maxBalanceRef = computed(() => {
  const peak = props.accounts.reduce((acc, item) => Math.max(acc, item.cu_balance || 0), 0);
  return Math.max(500, peak);
});

function accountStatusMeta(status: string): { label: string; tone: StatusTone; bar: string } {
  if (status === "active") return { label: "健康可用", tone: "success", bar: "from-emerald-500/75 to-teal-400/20" };
  if (status === "cooldown") return { label: "限流冷却", tone: "warning", bar: "from-amber-500/75 to-orange-400/20" };
  if (status === "paused") return { label: "暂停调度", tone: "neutral", bar: "from-slate-400/50 to-transparent" };
  return { label: "冻结/异常", tone: "danger", bar: "from-rose-500/75 to-pink-400/20" };
}

function balancePercent(cu: number): number {
  if (!Number.isFinite(cu) || cu <= 0) return 0;
  return Math.max(4, Math.min(100, Math.round((cu / maxBalanceRef.value) * 100)));
}

function balanceBarTone(cu: number): string {
  if (cu < 30) return "from-rose-500 to-pink-500";
  if (cu < 120) return "from-amber-500 to-orange-400";
  return "from-blue-500 to-indigo-500";
}

function formatRunwayHours(cu: number, rate: number): string {
  if (!Number.isFinite(cu) || cu <= 0 || rate <= 0) return "0h";
  const hours = cu / rate;
  if (hours >= 100) return `${Math.round(hours)}h`;
  return `${hours.toFixed(1)}h`;
}
</script>

<template>
  <section class="space-y-3">
    <EmptyState
      v-if="!loading && accounts.length === 0"
      illustration="shield"
      title="保险库暂无算力账号"
      :description="
        simulationMode
          ? '当前处于仿真演练模式，可手动新建演练账号零成本跑通全链路体验。'
          : '通过官方 Colab 原生命令行授权接入你的第一个云端算力账号。'
      "
      :primary-label="simulationMode ? '手动新建演练账号' : '原生命令行授权'"
      @primary="simulationMode ? emit('open-create') : emit('open-cli')"
    />

    <div v-else-if="loading && accounts.length === 0" class="grid gap-4 lg:grid-cols-2">
      <div v-for="i in 4" :key="i" class="nexus-card space-y-3 p-4">
        <div class="nexus-skeleton h-5 w-40" />
        <div class="nexus-skeleton h-3.5 w-56" />
        <div class="nexus-skeleton h-2 w-full" />
      </div>
    </div>

    <div v-else class="space-y-3.5">
      <!-- 多账号轻量搜索、状态快筛与排序栏（账号数 >= 4 或存在筛选项时自动浮现，解决 25+ 账号翻找慢） -->
      <div
        v-if="accounts.length >= 4 || hasActiveFilter"
        class="nexus-card flex flex-wrap items-center justify-between gap-2.5 px-3.5 py-2.5 text-xs"
      >
        <div class="flex flex-wrap items-center gap-2">
          <div class="relative w-52 sm:w-60">
            <Search class="pointer-events-none absolute left-2.5 top-1/2 h-3.5 w-3.5 -translate-y-1/2 text-nexus-muted" />
            <input
              v-model="searchKeyword"
              type="text"
              placeholder="搜账号别名、邮箱或备注..."
              aria-label="搜索算力账号"
              class="nexus-input bg-nexus-bg py-1.5 pl-8 pr-7"
            />
            <button
              v-if="searchKeyword"
              type="button"
              aria-label="清空账号搜索"
              class="absolute right-2 top-1/2 -translate-y-1/2 rounded p-0.5 text-nexus-muted hover:text-nexus-text"
              @click="searchKeyword = ''; debouncedKeyword = ''"
            >
              <X class="h-3 w-3" />
            </button>
          </div>

          <div class="inline-flex max-w-full overflow-x-auto rounded-xl border border-nexus-border bg-nexus-elevated p-0.5">
            <button
              v-for="tab in ([
                { k: 'all', l: `全部 (${statusCounts.all})` },
                { k: 'active', l: `健康 (${statusCounts.active})` },
                { k: 'cooldown', l: `冷却 (${statusCounts.cooldown})` },
                { k: 'expiring', l: `临期 (${statusCounts.expiring})` },
                { k: 'unreported', l: `未公开 (${statusCounts.unreported})` }
              ] as const)"
              :key="tab.k"
              type="button"
              class="shrink-0 whitespace-nowrap rounded-lg px-2.5 py-1 text-[11px] font-medium transition"
              :class="
                statusFilter === tab.k
                  ? 'bg-nexus-surface text-nexus-text shadow-sm'
                  : 'text-nexus-muted hover:text-nexus-text'
              "
              @click="statusFilter = tab.k"
            >
              {{ tab.l }}
            </button>
          </div>
        </div>

        <div class="flex flex-wrap items-center gap-2">
          <select
            v-model="sortBy"
            aria-label="账号列表排序方式"
            class="nexus-select w-auto bg-nexus-bg px-2.5 py-1.5 text-[11px]"
          >
            <option value="default">默认排序</option>
            <option value="balance_desc">余额从高到低</option>
            <option value="expiring_desc">临期优先消纳</option>
          </select>
          <span class="font-mono text-[11px] text-nexus-muted num-tabular">
            显示 {{ filteredAccounts.length }} / {{ accounts.length }}
          </span>
          <button
            v-if="hasActiveFilter"
            type="button"
            class="text-[11px] font-medium text-sky-600 hover:underline dark:text-sky-400"
            @click="resetFilters"
          >
            重置
          </button>
        </div>
      </div>

      <EmptyState
        v-if="filteredAccounts.length === 0"
        compact
        illustration="search"
        title="未找到匹配的算力账号"
        description="可调整搜索词或状态筛选条件，一键恢复展示保险库全部账号。"
        primary-label="一键重置筛选"
        @primary="resetFilters"
      />

      <div v-else class="grid gap-4 lg:grid-cols-2">
      <div
        v-for="acc in filteredAccounts"
        :key="acc.id"
        class="nexus-card-hover relative flex min-w-0 flex-col justify-between gap-3.5 overflow-hidden p-4 sm:p-5"
      >
        <!-- 顶部健康状态微光装饰线 -->
        <span
          aria-hidden="true"
          class="pointer-events-none absolute inset-x-0 top-0 h-[2px] bg-gradient-to-r"
          :class="accountStatusMeta(acc.status).bar"
        />

        <div class="space-y-3.5">
          <div class="flex items-start justify-between gap-3">
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-1.5">
                <span class="truncate text-sm font-semibold tracking-tight text-nexus-text">{{ displayAlias(acc.alias) }}</span>
                <StatusBadge
                  :label="accountStatusMeta(acc.status).label"
                  :tone="accountStatusMeta(acc.status).tone"
                  size="xs"
                  dot
                />
                <StatusBadge
                  :label="acc.cli_managed ? '原生命令行' : TIER_LABEL[acc.tier] || acc.tier"
                  tone="accent"
                  size="xs"
                />
                <button
                  v-if="acc.active_gpu_count > 0"
                  type="button"
                  class="inline-flex items-center gap-1 rounded-full border border-emerald-500/35 bg-emerald-500/12 px-2 py-0.5 text-[11px] font-medium text-emerald-700 transition hover:bg-emerald-500/20 dark:text-emerald-300"
                  title="在显卡池查看此账号的显卡"
                  @click="emit('view-nodes', acc)"
                >
                  <Cpu class="h-3 w-3" />
                  {{ acc.active_gpu_count }} 张显卡
                </button>
              </div>
              <div class="mt-1 truncate font-mono text-xs text-nexus-muted">
                {{ ui.privacyMask ? maskEmail(acc.email, true) : acc.email }}
                <span v-if="acc.proxy_url_masked">
                  · 代理 {{ maskSensitive(acc.proxy_url_masked, ui.privacyMask) }}
                </span>
              </div>
            </div>
            <div class="shrink-0 text-right num-tabular">
              <div
                class="font-semibold tracking-tight text-nexus-text"
                :class="acc.cu_balance_reported === false ? 'text-sm' : 'text-lg'"
              >
                <template v-if="acc.cu_balance_reported !== false">{{ formatCu(acc.cu_balance, 1) }}</template>
                <template v-else-if="acc.cli_web_oauth">官方未公开</template>
                <template v-else>{{ acc.cli_managed ? "余额待同步" : "余额未公开" }}</template>
              </div>
              <div class="text-[11px] text-nexus-muted">
                {{ acc.cli_web_oauth ? "本站网页授权" : acc.cli_managed ? "原生命令行授权" : acc.has_credentials ? "已绑定加密凭据" : "未绑定凭据" }}
              </div>
            </div>
          </div>

          <!-- 算力余额健康进度条与四档续航速览 -->
          <p v-if="acc.cu_balance_reported === false" class="rounded-xl border border-nexus-border/70 bg-nexus-elevated/40 px-3 py-2 text-xs leading-relaxed text-nexus-muted">
            {{ acc.cli_managed && !acc.cli_web_oauth ? "点击下方「同步」，从官方命令行环境拉取最新计算单元余额。" : "云端公开接口未提供计算单元余额，可在云端控制台核对并在「批次」维护本地账本。" }}
          </p>
          <div v-else class="space-y-2">
            <div class="flex flex-wrap items-center justify-between gap-2 text-[11px] text-nexus-muted">
              <span>可用算力水位</span>
              <span class="num-tabular flex flex-wrap items-center gap-1.5">
                <button
                  v-if="(acc.expiring_soon_cu || 0) > 0"
                  type="button"
                  class="inline-flex items-center gap-1 rounded-full border border-amber-500/40 bg-amber-500/12 px-2 py-[1px] text-[10px] font-semibold text-amber-800 transition hover:bg-amber-500/20 dark:text-amber-300"
                  title="点击查看 14 天内临期算力批次明细"
                  @click="emit('batches', acc)"
                >
                  <Clock3 class="h-2.5 w-2.5 shrink-0" />
                  临期 {{ formatCu(acc.expiring_soon_cu, 1) }}
                </button>
                <span v-else>临期 {{ formatCu(acc.expiring_soon_cu, 1) }}</span>
                <span v-if="acc.recommended_gpu"> · 推荐 {{ acc.recommended_gpu }}</span>
              </span>
            </div>
            <div class="h-1.5 w-full overflow-hidden rounded-full bg-nexus-elevated">
              <div
                class="h-full rounded-full bg-gradient-to-r transition-all duration-300"
                :class="balanceBarTone(acc.cu_balance)"
                :style="{ width: `${balancePercent(acc.cu_balance)}%` }"
              />
            </div>
            <!-- 多档主力显卡预计续航微型速览（可点击携该账号+目标卡型一键直达抢卡） -->
            <div
              v-if="acc.cu_balance > 0"
              class="grid gap-1.5 rounded-xl border border-nexus-border/60 bg-nexus-elevated/45 px-2.5 py-2 text-center sm:py-1.5"
              :class="resolveRunwayTiersForAccount(acc).length >= 5 ? 'grid-cols-3 sm:grid-cols-5' : 'grid-cols-2 sm:grid-cols-4'"
            >
              <button
                v-for="tier in resolveRunwayTiersForAccount(acc)"
                :key="tier.tier"
                type="button"
                :disabled="acc.active_gpu_count > 0"
                class="group/tier min-w-0 cursor-pointer disabled:cursor-not-allowed rounded-lg px-1 py-0.5 text-center transition hover:bg-sky-500/12 hover:ring-1 hover:ring-sky-500/40 active:scale-[0.97]"
                :class="tier.recommended ? 'bg-sky-500/12 ring-1 ring-sky-500/35' : ''"
                :title="acc.active_gpu_count > 0 ? '此账号已有显卡' : `点击以「${displayAlias(acc.alias)}」一键抢占 ${tier.tier}${tier.recommended ? '（当前余额推荐档位）' : ''}`"
                @click="emit('race-account', { account: acc, gpuTier: tier.tier })"
              >
                <div
                  class="truncate text-[10px]"
                  :class="tier.recommended ? 'font-semibold text-sky-700 dark:text-sky-300' : 'text-nexus-muted group-hover/tier:text-sky-700 dark:group-hover/tier:text-sky-300'"
                >
                  {{ tier.label }}
                </div>
                <div class="num-tabular text-[11px] font-medium text-nexus-text">
                  {{ formatRunwayHours(acc.cu_balance, tier.rate) }}
                </div>
              </button>
            </div>
          </div>
        </div>

        <div class="flex flex-wrap items-center justify-end gap-1.5 border-t border-nexus-border/80 pt-3 text-xs">
          <button
            v-if="acc.status === 'active'"
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-sky-500/35 bg-sky-500/10 px-3 py-1.5 text-xs disabled:cursor-not-allowed disabled:opacity-60 font-medium text-sky-700 transition hover:border-sky-500/55 hover:bg-sky-500/18 dark:text-sky-300 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            :disabled="acc.active_gpu_count > 0"
            :title="acc.active_gpu_count > 0 ? '释放已有显卡后可再次抢卡' : `使用「${displayAlias(acc.alias)}」预选进入多区域抢卡`"
            @click="emit('race-account', { account: acc })"
          >
            <Zap class="h-3 w-3 shrink-0" />
            {{ acc.active_gpu_count > 0 ? "已有显卡" : "去抢卡" }}
          </button>
          <button
            v-if="acc.status === 'cooldown'"
            type="button"
            :disabled="clearingCooldownId === acc.id"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-amber-500/40 bg-amber-500/12 px-3 py-1.5 text-xs font-medium text-amber-700 transition hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('clear-cooldown', acc)"
          >
            <RotateCcw class="h-3 w-3" :class="clearingCooldownId === acc.id ? 'animate-spin' : ''" />
            解除冷却
          </button>
          <button
            type="button"
            :disabled="syncingAccountIds.has(acc.id)"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated/60 px-3 py-1.5 text-xs text-nexus-muted transition hover:border-blue-500/40 hover:text-nexus-text disabled:opacity-50 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('sync', acc.id)"
          >
            <RefreshCw class="h-3 w-3" :class="syncingAccountIds.has(acc.id) ? 'animate-spin text-blue-500' : ''" />
            同步
          </button>
          <button
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated/60 px-3 py-1.5 text-xs text-nexus-muted transition hover:border-amber-500/40 hover:text-nexus-text sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('batches', acc)"
          >
            <Clock3 class="h-3 w-3 text-amber-500" />
            批次
          </button>
          <button
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated/60 px-3 py-1.5 text-xs text-nexus-muted transition hover:border-blue-500/40 hover:text-nexus-text sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('edit', acc)"
          >
            <Pencil class="h-3 w-3" />
            编辑
          </button>
          <button
            v-if="!acc.cli_managed"
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-3 py-1.5 text-xs font-medium text-nexus-muted transition hover:border-blue-500/40 hover:text-nexus-text sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('reauthorize', acc)"
          >
            <KeyRound class="h-3 w-3" />
            重新授权
          </button>
          <button
            type="button"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-rose-500/30 bg-rose-500/10 px-3 py-1.5 text-xs text-rose-600 transition hover:bg-rose-500/20 dark:text-rose-400 sm:min-h-0 sm:px-2.5 sm:py-1 sm:text-[11px]"
            @click="emit('delete', acc)"
          >
            <Trash2 class="h-3 w-3" />
            删除
          </button>
        </div>
      </div>
      </div>
    </div>
  </section>
</template>
