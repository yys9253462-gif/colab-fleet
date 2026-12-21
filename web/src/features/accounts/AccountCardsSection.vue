<script setup lang="ts">
// 多账号保险库卡片网格子组件（搜索/状态快筛/余额临期排序、余额进度条、多档显卡续航速览与单号解冷）
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import {
  ArrowUpDown, ArrowUpRight, ChevronRight, Clock3, Cpu, Crown, Hourglass, LockKeyhole, Pencil, RefreshCw,
  RotateCcw, Search, ShieldCheck, ShieldAlert, Sparkles, Timer, X, Zap
} from "lucide-vue-next";
import AccountOrbit from "./AccountOrbit.vue";
import AccountEntitlements from "./AccountEntitlements.vue";
import AccountAsyncQuotaBar from "./AccountAsyncQuotaBar.vue";
import HardwareRecheck from "./HardwareRecheck.vue";
import { syncWaitSeconds } from "./manualSync";
import { accountPlan, googlePlans, matchesPlanFilter } from "./accountPlans";
import { deniedFamilies, gpuEligibility, gpuFamilies, preferredRaceTier } from "./gpuEligibility";
import AccountMoreActions from "./AccountMoreActions.vue";
import type { components } from "@/shared/api/schema.generated";
import EmptyState from "@/shared/components/EmptyState.vue";
import StatusBadge, { type StatusTone } from "@/shared/components/StatusBadge.vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu, formatCuRate, formatRunwayHoursText, maskAccountAlias, maskEmail, maskPrivacyText, maskSensitive } from "@/shared/utils/format";
import { ACCOUNT_RUNWAY_TIERS, GPU_TIER_SPECS, type GpuTierSpec } from "@/shared/utils/gpuTiers";
import { isAccountCooling } from "../racer/racerAccounts";

type AccountOut = components["schemas"]["AccountOut"];

export type AccountCardFilter = "all" | "active" | "cooldown" | "issue" | "expiring" | "unreported";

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
  (e: "async-quota-updated", res: unknown): void;
}>();

const ui = useUiStore();
function displayAlias(alias: string): string {
  return maskAccountAlias(alias, ui.privacyMask);
}
const searchKeyword = ref(props.initialKeyword || "");
const debouncedKeyword = ref((props.initialKeyword || "").trim().toLowerCase());
const planFilter = ref("");
const gpuFilter = ref("");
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

function isIssueAccount(acc: AccountOut): boolean {
  return (
    acc.status === "paused" ||
    acc.status === "frozen" ||
    acc.status === "expired" ||
    Boolean(acc.last_error?.trim())
  );
}

function formatAccountLastError(acc: AccountOut): string {
  const raw = (acc.last_error ?? "").trim();
  if (!raw) return "";
  return maskPrivacyText(raw, ui.privacyMask, [
    { value: acc.alias, kind: "alias" },
    { value: acc.email, kind: "email" },
    { value: acc.proxy_url_masked, kind: "sensitive" }
  ]);
}

const DISABLED_EXPIRY_STATUSES = new Set(["frozen", "paused", "disabled", "expired"]);
function hasEligibleExpiringBalance(acc: AccountOut): boolean {
  return (
    acc.role !== "storage" &&
    !DISABLED_EXPIRY_STATUSES.has((acc.status || "").toLowerCase()) &&
    acc.cu_balance_reported !== false &&
    Number.isFinite(acc.expiring_soon_cu) &&
    (acc.expiring_soon_cu || 0) > 0
  );
}

const statusCounts = computed(() => {
  const list = props.accounts;
  return {
    all: list.length,
    active: list.filter((a) => a.status === "active" && !isAccountCooling(a)).length,
    cooldown: list.filter((a) => isAccountCooling(a)).length,
    issue: list.filter(isIssueAccount).length,
    expiring: list.filter(hasEligibleExpiringBalance).length,
    unreported: list.filter((a) => a.cu_balance_reported === false).length
  };
});

const hasActiveFilter = computed(
  () => Boolean(searchKeyword.value.trim() || planFilter.value || gpuFilter.value) ||
    statusFilter.value !== "all" || sortBy.value !== "default"
);

const filteredAccounts = computed(() => {
  const kw = debouncedKeyword.value;
  const list = props.accounts.filter((acc) => {
    if (statusFilter.value === "active" && (acc.status !== "active" || isAccountCooling(acc))) return false;
    if (statusFilter.value === "cooldown" && !isAccountCooling(acc)) return false;
    if (statusFilter.value === "issue" && !isIssueAccount(acc)) return false;
    if (statusFilter.value === "expiring" && !hasEligibleExpiringBalance(acc)) return false;
    if (statusFilter.value === "unreported" && acc.cu_balance_reported !== false) return false;
    if (planFilter.value && !matchesPlanFilter(acc, planFilter.value)) return false;
    if (gpuFilter.value && gpuEligibility(acc, gpuFilter.value) !== "allowed") return false;
    if (!kw) return true;
    return (
      maskAccountAlias(acc.alias, ui.privacyMask).toLowerCase().includes(kw) ||
      maskEmail(acc.email, ui.privacyMask).toLowerCase().includes(kw) ||
      (!ui.privacyMask && (acc.note || "").toLowerCase().includes(kw))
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
  planFilter.value = "";
  gpuFilter.value = "";
  statusFilter.value = "all";
  sortBy.value = "default";
}

function recommendation(acc: AccountOut): string {
  const model = acc.recommended_gpu?.trim();
  return model && gpuEligibility(acc, model) !== "denied" ? model : "";
}

// 有硬件清单时并列展示全部可选档位。旧版账号仍沿用原四档与推荐型号。
function resolveRunwayTiersForAccount(acc: AccountOut) {
  const rec = recommendation(acc);
  const rights = acc.entitlements;
  const hasInventory = Array.isArray(rights?.eligible_gpus) || Boolean(rights?.ineligible_gpus?.length);
  const baseList: GpuTierSpec[] = hasInventory ? [...GPU_TIER_SPECS] : [...ACCOUNT_RUNWAY_TIERS];
  if (!hasInventory && rec) {
    const matched = GPU_TIER_SPECS.find((s) => s.tier.toLowerCase() === rec.toLowerCase());
    if (matched && !baseList.some((b) => b.tier === matched.tier)) baseList.push(matched);
  }
  return baseList.map((spec) => ({
    tier: spec.tier,
    alias: spec.alias,
    label: spec.shortName,
    rate: spec.cuPerHour,
    backendHours: lookupEstimatedHoursByGpu(acc, { tier: spec.tier, alias: spec.alias, label: spec.shortName }),
    denied: gpuEligibility(acc, spec.tier) === "denied",
    recommended: Boolean(rec && spec.tier.toLowerCase() === rec.toLowerCase())
  }));
}

// 先给原序列分配视觉标识，筛选和排序时跟随同一账号。
const accountIndex = computed(() => new Map(props.accounts.map((a, i) => [a.id, i])));

const cards = computed(() => filteredAccounts.value.map(acc => ({
  acc,
  cooling: isAccountCooling(acc),
  index: accountIndex.value.get(acc.id) ?? 0,
  tiers: resolveRunwayTiersForAccount(acc),
  denied: deniedFamilies(acc),
  recommended: GPU_TIER_SPECS.find(spec => spec.tier === recommendation(acc))?.shortName,
  plan: accountPlan(acc),
  noEligibleTier: !preferredRaceTier(acc),
  status: accountStatusMeta(acc),
  eligibleExpiring: hasEligibleExpiringBalance(acc),
  currentRunwaySummary: formatCurrentRunwaySummary(acc),
  balance: Number.isFinite(acc.cu_balance)
    ? acc.cu_balance.toLocaleString("zh-CN", { minimumFractionDigits: 1, maximumFractionDigits: 1 })
    : "--",
  authorization: acc.cli_web_oauth ? "本站网页授权" : acc.cli_managed ? "原生命令行授权" : acc.has_credentials ? "已绑定加密凭据" : "未绑定凭据"
})));

// 仅保存 ID。刷新账号列表后，详情、编辑均指向同一账号的最新值。
const rightsId = ref<string | null>(null);
const selected = computed(() => rightsId.value === null ? undefined :
  cards.value.find(({ acc }) => acc.id === rightsId.value && acc.role !== "storage")
);
watch(selected, current => {
  if (!current) rightsId.value = null;
});
async function editPlan() {
  const account = selected.value?.acc;
  rightsId.value = null;
  await nextTick();
  if (account) emit("edit", account);
}

const maxBalanceRef = computed(() => {
  const peak = props.accounts.reduce((acc, item) => Math.max(acc, item.cu_balance || 0), 0);
  return Math.max(500, peak);
});

function accountStatusMeta(acc: AccountOut): { label: string; tone: StatusTone } {
  if (acc.status === "paused") return { label: "暂停调度", tone: "neutral" };
  if (acc.status === "expired") return { label: "需重新授权", tone: "danger" };
  if (acc.status === "frozen") return { label: "冻结/异常", tone: "danger" };
  if (isAccountCooling(acc)) return { label: "限流冷却", tone: "warning" };
  if (acc.status === "active") return { label: "健康可用", tone: "success" };
  return { label: "冻结/异常", tone: "danger" };
}

function canQuickRaceAccount(acc: AccountOut): boolean {
  return acc.status === "active" && !isAccountCooling(acc) && acc.active_gpu_count === 0 && acc.role !== "storage";
}

function quickRaceDisabledTitle(acc: AccountOut, fallback: string): string {
  if (acc.role === "storage") return "纯存储号仅用于挂载云盘，如需抢卡请改为算力号或存算一体号";
  if (acc.active_gpu_count > 0) return "此账号已有显卡";
  if (isAccountCooling(acc)) return "此账号正处于限流冷却期，请先解除冷却";
  if (acc.status !== "active") return "此账号当前处于暂停、冻结或过期状态，暂无法发起抢卡";
  return fallback;
}

function balancePercent(cu: number): number {
  if (!Number.isFinite(cu) || cu <= 0) return 0;
  return Math.max(4, Math.min(100, Math.round((cu / maxBalanceRef.value) * 100)));
}

function balanceBarTone(cu: number): string {
  if (cu < 30) return "low";
  if (cu < 120) return "notice";
  return "regular";
}

function canZeroCuT4Account(acc: AccountOut): boolean {
  return (
    acc.status === "active" &&
    !isAccountCooling(acc) &&
    acc.active_gpu_count === 0 &&
    acc.role !== "storage" &&
    acc.cu_balance_reported === true &&
    acc.cu_balance <= 0 &&
    (props.simulationMode || Boolean(acc.cli_managed)) &&
    gpuEligibility(acc, "T4-16GB") !== "denied"
  );
}

function isZeroCuBlockedAccount(acc: AccountOut): boolean {
  return (
    acc.role !== "storage" &&
    acc.cu_balance_reported === true &&
    acc.cu_balance <= 0 &&
    !canZeroCuT4Account(acc)
  );
}

// 兼容后端规范键名（T4-16GB / L4-24GB）与旧简写键名（T4 / L4）；纯存储账号固定返回 0，杜绝同卡分裂。
function lookupEstimatedHoursByGpu(
  acc: AccountOut,
  tier: { tier: string; alias?: string; label: string }
): number | undefined {
  if (acc.role === "storage") return 0;
  const map = acc.estimated_hours_by_gpu;
  if (!map) return undefined;
  const candidates = [tier.tier, tier.alias, tier.label].filter((k): k is string => Boolean(k));
  for (const key of candidates) {
    const val = map[key];
    if (typeof val === "number" && Number.isFinite(val)) return val;
  }
  return undefined;
}

function formatRunwayHours(cu: number, rate: number, backendHours?: number, role?: string): string {
  if (role === "storage") return "0 小时";
  if (typeof backendHours === "number" && Number.isFinite(backendHours) && backendHours >= 0) {
    return formatRunwayHoursText(backendHours, { compact: true });
  }
  if (!Number.isFinite(cu) || cu <= 0 || rate <= 0) return "0 小时";
  return formatRunwayHoursText(cu / rate, { compact: true });
}

function formatCurrentRunwaySummary(acc: AccountOut): string {
  if (acc.role === "storage" || acc.cu_balance_reported === false) return "";
  const rate = acc.burn_rate_per_hour;
  const runway = acc.current_runway_hours;
  if (typeof runway === "number" && Number.isFinite(runway) && runway >= 0) {
    const runwayText = formatRunwayHoursText(runway);
    return Number.isFinite(rate) && rate > 0
      ? `实时 ${formatCuRate(rate)} · 预计可用 ${runwayText}`
      : `当前实时预计可用 ${runwayText}`;
  }
  if (acc.active_gpu_count > 0 && Number.isFinite(rate) && rate > 0) {
    return `实时 ${formatCuRate(rate)}`;
  }
  return "";
}
</script>

<template>
  <section class="account-directory space-y-3" aria-label="算力账号列表">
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

    <div v-else-if="loading && accounts.length === 0" class="resource-grid">
      <div v-for="i in 6" :key="i" class="nexus-card grid gap-4 p-5" aria-hidden="true">
        <div class="flex items-center gap-3">
          <div class="nexus-skeleton size-11 rounded-full" />
          <div class="grid flex-1 gap-2">
            <div class="nexus-skeleton h-4 w-1/2" />
            <div class="nexus-skeleton h-3 w-2/3" />
          </div>
        </div>
        <div class="nexus-skeleton h-8 w-1/3" />
        <div class="nexus-skeleton h-2" />
        <div class="grid grid-cols-4 gap-2">
          <div v-for="tier in 4" :key="tier" class="nexus-skeleton h-16" />
        </div>
        <div class="nexus-skeleton h-10" />
      </div>
    </div>

    <div v-else class="space-y-3.5">
      <!-- 多账号轻量搜索、状态快筛与排序栏（账号数 >= 4 或存在筛选项时自动浮现，解决 25+ 账号翻找慢） -->
      <div
        v-if="accounts.length >= 4 || hasActiveFilter || accounts.some(a => a.entitlements)"
        class="nexus-card account-toolbar text-xs"
      >
        <div class="account-search relative min-w-0">
          <Search class="pointer-events-none absolute left-2.5 top-1/2 h-4 w-4 -translate-y-1/2 text-nexus-muted" />
          <input
            v-model="searchKeyword"
            type="text"
            placeholder="搜账号别名、邮箱或备注..."
            aria-label="搜索算力账号"
            class="nexus-input min-h-11 pl-9 pr-10 sm:min-h-10"
          />
          <button
            v-if="searchKeyword"
            type="button"
            aria-label="清空账号搜索"
            class="absolute inset-y-0 right-0 grid w-11 place-items-center rounded-lg text-nexus-muted hover:text-nexus-text"
            @click="searchKeyword = ''; debouncedKeyword = ''"
          >
            <X class="h-3 w-3" />
          </button>
        </div>

        <div class="account-filters" role="group" aria-label="账号状态">
          <button
            v-for="tab in ([
              { k: 'all', l: '全部' },
              { k: 'active', l: '健康' },
              { k: 'cooldown', l: '冷却' },
              { k: 'issue', l: '异常/暂停' },
              { k: 'expiring', l: '临期' },
              { k: 'unreported', l: '未公开' }
            ] as const)"
            :key="tab.k"
            type="button"
            :aria-label="`${tab.l} (${statusCounts[tab.k]})`"
            :aria-pressed="statusFilter === tab.k"
            @click="statusFilter = tab.k"
          >
            {{ tab.l }} <span class="num-tabular">{{ statusCounts[tab.k] }}</span>
          </button>
        </div>

        <div class="access-filters">
          <select v-model="planFilter" class="nexus-select" aria-label="按 Google AI 套餐筛选">
            <option value="">全部 AI 套餐</option>
            <optgroup label="已确认套餐">
              <option v-for="item in googlePlans" :key="item.value" :value="item.value">{{ item.label }}</option>
            </optgroup>
            <optgroup label="自动识别">
              <option value="suggested">全部推测</option>
              <option value="high">高可信推测</option>
              <option value="initial">初步推测</option>
              <option value="review">待核对</option>
              <option value="unknown">待确认</option>
            </optgroup>
          </select>
          <select v-model="gpuFilter" class="nexus-select" aria-label="按 GPU 申请资格筛选">
            <option value="">全部 GPU 权限</option>
            <option v-for="model in gpuFamilies" :key="model" :value="model">可申请 {{ model }}</option>
          </select>
        </div>

        <div class="account-order">
          <label class="relative min-w-0">
            <ArrowUpDown class="pointer-events-none absolute left-3 top-1/2 size-3.5 -translate-y-1/2 text-nexus-muted" />
            <select
              v-model="sortBy"
              aria-label="账号列表排序方式"
              class="nexus-select min-h-11 w-auto max-w-full pl-9 sm:min-h-10"
            >
              <option value="default">默认排序</option>
              <option value="balance_desc">余额从高到低</option>
              <option value="expiring_desc">临期优先消纳</option>
            </select>
          </label>
          <span class="text-nexus-muted num-tabular">
            显示 {{ filteredAccounts.length }} / {{ accounts.length }}
          </span>
          <button
            v-if="hasActiveFilter"
            type="button"
            class="min-h-11 min-w-11 font-medium text-nexus-accent hover:underline sm:min-h-9"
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
        description="请尝试其他关键词，或重置筛选查看全部账号。"
        primary-label="一键重置筛选"
        @primary="resetFilters"
      />

      <div v-else class="resource-grid">
        <article
          v-for="({ acc, cooling, tiers, denied, index, status, authorization, balance, recommended, plan, noEligibleTier, eligibleExpiring, currentRunwaySummary }, order) in cards"
          :key="acc.id"
          class="nexus-card-hover account-card"
          :data-planet="index % 6"
          :style="{ '--card-order': Math.min(order, 5) }"
        >
          <header class="account-header">
            <div class="account-symbol">
              <AccountOrbit :index="index" />
            </div>
            <div class="identity">
              <div class="identity-line">
                <span class="truncate font-semibold" :title="displayAlias(acc.alias)">{{ displayAlias(acc.alias) }}</span>
                <StatusBadge :label="status.label" :tone="status.tone" size="xs" dot />
                <StatusBadge v-if="acc.role === 'storage'" label="纯存储号" tone="info" size="xs" />
              </div>
              <div class="account-email truncate" :title="maskEmail(acc.email, ui.privacyMask)">
                {{ maskEmail(acc.email, ui.privacyMask) }}
                <span v-if="acc.proxy_url_masked"> · 代理 {{ maskSensitive(acc.proxy_url_masked, ui.privacyMask) }}</span>
              </div>
            </div>
            <button v-if="acc.role !== 'storage'" type="button" class="plan-link" aria-haspopup="dialog"
              :aria-label="`查看账号权益详情 · ${displayAlias(acc.alias)} · ${plan.label} ${plan.source}`"
              @click="rightsId = acc.id">
              <span class="plan-name" :data-plan="plan.filter" :data-confidence="plan.confidence">
                <Crown class="size-3.5" aria-hidden="true" />
                {{ plan.label }}
                <small v-if="plan.source">{{ plan.source }}</small>
              </span>
              <span class="plan-hint">
                <span v-if="acc.entitlements?.hardware_status === 'unavailable'" class="sync-warning">同步失败</span>
                <span v-else-if="acc.entitlements?.hardware_status === 'ok' && !acc.entitlements.hardware_fresh">权限待更新</span>
                权益详情<ChevronRight class="size-3.5" aria-hidden="true" />
              </span>
            </button>
            <span v-else class="auth-method">
              <ShieldCheck class="size-3.5" aria-hidden="true" />{{ authorization }}
            </span>
          </header>

          <div class="account-body">
            <div class="credit-line">
              <div class="account-credit num-tabular">
                <template v-if="acc.cu_balance_reported !== false">
                  <strong class="balance-amount">{{ balance }}</strong> 计算单元
                </template>
                <strong v-else class="text-base text-nexus-secondary">
                  {{ acc.cli_web_oauth ? "官方未公开" : acc.cli_managed ? "余额待同步" : "余额未公开" }}
                </strong>
              </div>
              <button
                v-if="acc.active_gpu_count > 0"
                type="button"
                class="gpu-link"
                title="在显卡池查看此账号的显卡"
                @click="emit('view-nodes', acc)"
              >
                <Cpu class="size-3.5" />{{ acc.active_gpu_count }} 张显卡<ArrowUpRight class="size-3.5" />
              </button>
              <span v-else-if="!acc.cli_managed && !acc.has_credentials && !simulationMode && acc.role !== 'storage'" class="auth-method">
                <ShieldAlert class="size-3.5" />{{ authorization }}
              </span>
              <span v-else-if="acc.status === 'active' && !cooling" class="gpu-idle">
                <Cpu class="size-3.5" />空闲
              </span>
            </div>
            <div v-if="formatAccountLastError(acc)" role="status" class="mb-2 flex items-start gap-1.5 rounded-lg border border-rose-500/30 bg-rose-500/10 px-2.5 py-2 text-xs text-rose-800 dark:text-rose-200">
              <ShieldAlert class="mt-0.5 size-3.5 shrink-0 text-rose-600 dark:text-rose-400" aria-hidden="true" />
              <span class="min-w-0 break-words">最近故障：{{ formatAccountLastError(acc) }}</span>
            </div>
            <div v-if="acc.cu_balance_reported === false" class="account-message">
              <RefreshCw v-if="acc.cli_managed && !acc.cli_web_oauth" />
              <ShieldAlert v-else />
              <span>{{ acc.cli_managed && !acc.cli_web_oauth
                ? "点击「同步」，从官方命令行环境获取余额。"
                : "官方接口未公开余额，可在云端控制台核对并在「批次」中记账。" }}</span>
            </div>
            <template v-else>
              <div class="balance-track" :title="`余额对比，满格按 ${formatCu(maxBalanceRef, 1)} 计算`" aria-hidden="true">
                <span :class="balanceBarTone(acc.cu_balance)" :style="{ width: `${balancePercent(acc.cu_balance)}%` }" />
              </div>
              <div v-if="currentRunwaySummary" class="mb-1.5 flex items-center gap-1.5 text-[11px] font-medium text-sky-700 dark:text-sky-300 num-tabular">
                <Clock3 class="size-3 shrink-0" aria-hidden="true" />
                <span>{{ currentRunwaySummary }}</span>
              </div>
              <div class="tier-caption">
                <span><Timer class="size-3.5" />{{ acc.role === "storage" ? "纯存储模式" : "各档参考续航" }}</span>
                <button
                  v-if="eligibleExpiring"
                  type="button" class="expiry" title="点击查看 14 天内已确认到期日的临期算力批次明细"
                  @click="emit('batches', acc)"
                >
                  <Hourglass class="size-3" />临期 {{ formatCu(acc.expiring_soon_cu, 1) }}
                </button>
                <button
                  v-else-if="acc.has_unconfirmed_expiry && acc.cu_balance > 0"
                  type="button"
                  class="inline-flex items-center gap-1 rounded-md bg-amber-500/12 px-1.5 py-0.5 text-[11px] font-medium text-amber-800 transition hover:bg-amber-500/20 dark:text-amber-300"
                  title="含官方自动同步批次，未包含未知到期日风险，可点击前往批次核对或补录到期日"
                  @click="emit('batches', acc)"
                >
                  <Clock3 class="size-3" />到期日待确认
                </button>
                <span v-else-if="acc.role !== 'storage' && recommended && acc.cu_balance > 0" class="recommended">
                  <Sparkles class="size-3.5" />推荐 {{ recommended }}
                </span>
              </div>
              <div v-if="acc.role === 'storage'" class="account-message">
                <ShieldCheck /><span>纯存储号仅用于挂载云盘，不参与付费显卡调度与续航折算。</span>
              </div>
              <div
                v-else-if="acc.cu_balance > 0"
                class="account-tiers"
                :class="{ 'has-five': tiers.length === 5, 'has-six': tiers.length === 6 }"
                role="group" aria-label="各显卡档位预计可用时长"
              >
                <button
                  v-for="tier in tiers" :key="tier.tier" type="button"
                  :disabled="tier.denied || !canQuickRaceAccount(acc)"
                  :class="{ suggested: tier.recommended, restricted: tier.denied }"
                  :title="tier.denied ? '官方清单显示该账号暂无此型号的申请权限' : quickRaceDisabledTitle(acc, `点击以「${displayAlias(acc.alias)}」一键抢占 ${tier.tier}${tier.recommended ? '（当前余额推荐档位）' : ''}`)"
                  @click="emit('race-account', { account: acc, gpuTier: tier.tier })"
                >
                  <span>{{ tier.label }}</span>
                  <span v-if="tier.denied" class="tier-lock"><LockKeyhole class="size-3" aria-hidden="true" />无权限</span>
                  <strong v-else class="num-tabular">{{ formatRunwayHours(acc.cu_balance, tier.rate, tier.backendHours, acc.role) }}</strong>
                  <span v-if="tier.recommended" class="sr-only">推荐档位</span>
                </button>
              </div>
              <div v-else class="account-message"><Clock3 /><span>当前余额为零，暂无付费显卡可用时长。</span></div>
            </template>
            <HardwareRecheck v-if="acc.role !== 'storage' && denied.length" :account-id="acc.id"
              :checked-at="acc.entitlements?.hardware_checked_at" :pending="syncingAccountIds.has(acc.id)"
              @sync="emit('sync', acc.id)">
              <span v-if="!acc.cu_balance_reported || acc.cu_balance <= 0">{{ denied.join("、") }} 无权限 · </span>
            </HardwareRecheck>
            <AccountAsyncQuotaBar
              :account="acc"
              :simulation-mode="simulationMode"
              @updated="emit('async-quota-updated', $event)"
            />
          </div>

          <footer class="action-group">
            <button
              v-if="acc.status === 'active' && !cooling" type="button"
              class="lead-action"
              :disabled="acc.role === 'storage' || acc.active_gpu_count > 0 || isZeroCuBlockedAccount(acc) || (!canZeroCuT4Account(acc) && noEligibleTier)"
              :title="
                acc.role === 'storage'
                  ? '纯存储号仅用于挂载云盘，如需抢卡请先在编辑中改为算力号或存算一体号'
                  : acc.active_gpu_count > 0
                    ? '释放已有显卡后可再次抢卡'
                    : canZeroCuT4Account(acc)
                      ? `使用「${displayAlias(acc.alias)}」直达零计算单元尝试 T4 专属入口`
                      : isZeroCuBlockedAccount(acc)
                        ? '当前账号余额为 0 计算单元，暂不满足免费 T4 尝试条件（需原生命令行授权且具备 T4 权限）'
                        : noEligibleTier
                          ? '当前没有可申请的显卡，请同步账号权限'
                          : `使用「${displayAlias(acc.alias)}」预选进入多区域抢卡`
              "
              @click="emit('race-account', { account: acc })"
            >
              <Cpu v-if="acc.active_gpu_count > 0" /><Zap v-else />
              {{
                acc.role === "storage"
                  ? "纯存储号"
                  : acc.active_gpu_count > 0
                    ? "已有显卡"
                    : canZeroCuT4Account(acc)
                      ? "试免费 T4"
                      : isZeroCuBlockedAccount(acc)
                        ? "余额为零"
                        : noEligibleTier
                          ? "暂无权限"
                          : "去抢卡"
              }}
            </button>
            <button
              v-if="cooling" type="button"
              :disabled="clearingCooldownId === acc.id"
              class="lead-action cooldown"
              @click="emit('clear-cooldown', acc)"
            >
              <RotateCcw :class="{ 'animate-spin': clearingCooldownId === acc.id }" />解除冷却
            </button>
            <button
              type="button" :disabled="syncingAccountIds.has(acc.id) || syncWaitSeconds(acc.id) > 0" :aria-busy="syncingAccountIds.has(acc.id)"
              @click="emit('sync', acc.id)"
            >
              <RefreshCw :class="{ 'animate-spin text-nexus-accent': syncingAccountIds.has(acc.id) }" />
              <span v-if="syncWaitSeconds(acc.id)" class="num-tabular">{{ syncWaitSeconds(acc.id) }}秒<span class="sr-only">后同步</span></span>
              <template v-else>同步</template>
            </button>
            <button type="button" @click="emit('batches', acc)"><Clock3 />批次</button>
            <button type="button" @click="emit('edit', acc)"><Pencil />编辑</button>
            <AccountMoreActions
              :can-reauthorize="true"
              :reauthorize-label="acc.cli_managed && !acc.cli_web_oauth ? '重新命令行授权' : '重新授权'"
              @reauthorize="emit('reauthorize', acc)"
              @delete="emit('delete', acc)"
            />
          </footer>
        </article>
      </div>
    </div>
    <AccountEntitlements
      v-if="selected"
      :account="selected.acc"
      :alias="displayAlias(selected.acc.alias)"
      :authorization="selected.authorization"
      :syncing="syncingAccountIds.has(selected.acc.id)"
      @sync="emit('sync', selected.acc.id)"
      @close="rightsId = null"
      @edit="editPlan"
    />
  </section>
</template>

<style scoped src="./accountCards.css"></style>
