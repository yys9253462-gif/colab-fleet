<script setup lang="ts">
import { computed, defineAsyncComponent, onMounted, onUnmounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation } from "@tanstack/vue-query";
import { AlertTriangle, Calculator, Coins, Flame, Plus, RefreshCw, RotateCcw, Terminal, Users, Zap } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import MetricCard from "@/shared/components/MetricCard.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import BeginnerTipBanner from "@/features/onboarding/BeginnerTipBanner.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu } from "@/shared/utils/format";
import { clearPendingOAuth, loginChangedEvent, readPendingOAuth, type OAuthStep } from "@/shared/utils/pendingOAuth";
import AccountCardsSection, { type AccountCardFilter } from "./AccountCardsSection.vue";
import { useAccountSummary, useInvalidatePoolData } from "./poolQueries";

const AccountBatchesModal = defineAsyncComponent(() => import("./AccountBatchesModal.vue"));
const AccountFormModal = defineAsyncComponent(() => import("./AccountFormModal.vue"));
const CLIAccountModal = defineAsyncComponent(() => import("./CLIAccountModal.vue"));
const OAuthPkceModal = defineAsyncComponent(() => import("./OAuthPkceModal.vue"));

type AccountOut = components["schemas"]["AccountOut"];
type SyncAllResult = components["schemas"]["SyncAllResult"];
type SyncAccountResult = components["schemas"]["SyncAccountResult"];
type DeleteAccountOutBody = components["schemas"]["DeleteAccountOutBody"];

interface ClearCooldownResult {
  ok: boolean;
  account_id?: string;
  cleared_count?: number;
  message?: string;
}

const route = useRoute();
const router = useRouter();
const ui = useUiStore();
const draftStore = useDraftStore();
const accountsQuery = useAccountSummary();
const invalidateAll = useInvalidatePoolData();

function parseAccountFilterQuery(raw: unknown): AccountCardFilter {
  if (raw === "active" || raw === "cooldown" || raw === "expiring" || raw === "unreported") {
    return raw;
  }
  return "all";
}

const initialAccountFilter = ref<AccountCardFilter>(parseAccountFilterQuery(route.query.filter));
const initialAccountKeyword = ref<string>(typeof route.query.q === "string" ? route.query.q : "");
const accountFormOpen = ref(false);
const cliAccountOpen = ref(false);
const editingAccount = ref<AccountOut | null>(null);
const oauthOpen = ref(false);
const oauthAccount = ref<AccountOut | null>(null);
const resumedStep = ref<OAuthStep | null>(null);
let pendingRestore = readPendingOAuth();
const batchesAccountId = ref("");
const batchesOpen = ref(false);
const pendingDeleteAccount = ref<AccountOut | null>(null);
const syncingAccountIds = ref(new Set<string>());
const clearingCooldownId = ref<string | null>(null);

watch(
  () => [route.query.filter, route.query.q] as const,
  ([rawFilter, rawQ]) => {
    const parsedFilter = parseAccountFilterQuery(rawFilter);
    const parsedQ = typeof rawQ === "string" ? rawQ : "";
    initialAccountFilter.value = parsedFilter;
    initialAccountKeyword.value = parsedQ;
  }
);

function openOAuth(account: AccountOut | null = null): void {
  pendingRestore = null;
  resumedStep.value = null;
  clearPendingOAuth();
  oauthAccount.value = account;
  oauthOpen.value = true;
}

function restoreOAuth(): void {
  if (!pendingRestore) return;
  if (pendingRestore === "restart") {
    pendingRestore = null;
    ui.notify("info", "授权链接无法恢复，请重新发起授权。");
    return;
  }
  if (pendingRestore === "expired" || Date.parse(pendingRestore.session.expires_at) <= Date.now()) {
    pendingRestore = null;
    clearPendingOAuth();
    ui.notify("info", "授权会话已过期", "请重新开始绑定。更新已有账号时，请从原账号卡选择「重新授权」。");
    return;
  }
  const { targetId, session } = pendingRestore;
  if (targetId && !accountsQuery.data.value) return;
  const target = accountsQuery.data.value?.items?.find((account) => account.id === targetId);
  pendingRestore = null;
  if (targetId && !target) {
    clearPendingOAuth();
    ui.notify("info", "原账号已不存在，请重新选择账号。");
    return;
  }
  oauthAccount.value = target ?? null;
  resumedStep.value = session;
  oauthOpen.value = true;
}

function closeForLoginChange(): void {
  pendingRestore = null;
  resumedStep.value = null;
  oauthOpen.value = false;
  oauthAccount.value = null;
}

watch(accountsQuery.data, restoreOAuth);
onMounted(() => {
  window.addEventListener(loginChangedEvent, closeForLoginChange);
  restoreOAuth();
});
onUnmounted(() => window.removeEventListener(loginChangedEvent, closeForLoginChange));

const syncAllMutation = useMutation({
  mutationFn: () =>
    apiFetch<SyncAllResult>("/api/accounts/sync-all", {
      method: "POST",
      body: { include_disabled: false }
    }),
  onSuccess: (res) => {
    if (res.failed > 0) {
      ui.notify("error", res.succeeded > 0 ? "部分账号同步失败" : "批量同步失败", res.message);
    } else {
      ui.notify(res.succeeded > 0 ? "success" : "info", res.message);
    }
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "全量同步失败", err instanceof Error ? err.message : "")
});
const failedSyncItems = computed(() => (syncAllMutation.data.value?.items ?? []).filter((item) => !item.ok && !item.skipped));

const syncOneMutation = useMutation({
  mutationFn: (id: string) => {
    syncingAccountIds.value.add(id);
    return apiFetch<SyncAccountResult>(`/api/accounts/${encodeURIComponent(id)}/sync`, {
      method: "POST"
    });
  },
  onSuccess: (res) => {
    if (res.ccu_info?.balance_unavailable) {
      ui.notify(
        "info",
        res.message ||
          (res.account.cli_managed && !res.account.cli_web_oauth
            ? "命令行账本余额待同步。"
            : "已同步云端实例，云端公开接口未提供计算单元余额。")
      );
    } else {
      ui.notify("success", res.message || "账号余额与节点已同步");
    }
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "单号同步失败", err instanceof Error ? err.message : ""),
  onSettled: (_data, _error, id) => {
    syncingAccountIds.value.delete(id);
  }
});

const clearCooldownMutation = useMutation({
  mutationFn: (acc: AccountOut) => {
    clearingCooldownId.value = acc.id;
    return apiFetch<ClearCooldownResult>(
      `/api/accounts/${encodeURIComponent(acc.id)}/clear-cooldown`,
      { method: "POST" }
    );
  },
  onSuccess: (res, acc) => {
    ui.notify("success", res.message || `已解除「${acc.alias}」的限流冷却`);
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "解除冷却失败", err instanceof Error ? err.message : ""),
  onSettled: () => {
    clearingCooldownId.value = null;
  }
});

const clearAllCooldownsMutation = useMutation({
  mutationFn: () =>
    apiFetch<ClearCooldownResult>("/api/accounts/clear-all-cooldowns", {
      method: "POST"
    }),
  onSuccess: (res) => {
    ui.notify("success", res.message || `已批量解除 ${res.cleared_count ?? 0} 个账号的冷却状态`);
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "批量解除冷却失败", err instanceof Error ? err.message : "")
});

const deleteAccountMutation = useMutation({
  mutationFn: (id: string) =>
    apiFetch<DeleteAccountOutBody>(`/api/accounts/${encodeURIComponent(id)}`, { method: "DELETE" }),
  onSuccess: (res) => {
    pendingDeleteAccount.value = null;
    ui.notify("success", res.message || "账号已从保险库删除");
    invalidateAll();
  },
  onError: (err) => ui.notify("error", "删除账号失败", err instanceof Error ? err.message : "")
});

const accounts = computed(() => accountsQuery.data.value?.items ?? []);
const batchesAccount = computed(() => accounts.value.find((acc) => acc.id === batchesAccountId.value) ?? null);
const isSimulationMode = computed(() => accountsQuery.data.value?.mode === "simulation");
// 入门引导直达现有表单。打开表单本身不会创建授权环境，刷新和返回也不会再次弹窗。
watch([() => route.query.connect, () => accountsQuery.data.value?.mode], ([connect, mode]) => {
  if (connect !== "colab" || !mode) return;
  if (mode === "live" && !pendingRestore && !oauthOpen.value && !route.query.cli_oauth) {
    cliAccountOpen.value = true;
  }
  const { connect: _, ...query } = route.query;
  void router.replace({ path: route.path, query, hash: route.hash });
}, { immediate: true });

const cooldownCount = computed(() => accounts.value.filter((acc) => acc.status === "cooldown").length);

const reportedAccounts = computed(() => accounts.value.filter((acc) => acc.cu_balance_reported !== false));
const unreportedBalanceCount = computed(() => accounts.value.length - reportedAccounts.value.length);
const cliBalancePending = computed(() =>
  accounts.value.some((acc) => acc.cli_managed && !acc.cli_web_oauth && acc.cu_balance_reported === false)
);

const knownTotalCu = computed(() => accountsQuery.data.value?.total_cu_balance ?? 0);

const totalBalanceDisplay = computed(() => {
  if (accounts.value.length > 0 && reportedAccounts.value.length === 0) {
    return {
      value: cliBalancePending.value ? "待核实" : "未公开",
      unit: undefined as string | undefined,
      subtitle: cliBalancePending.value
        ? "全部账号尚待同步官方计算单元余额"
        : "全部账号官方余额需在云端查看或于批次页记账"
    };
  }
  return {
    value: knownTotalCu.value.toFixed(1),
    unit: "计算单元",
    subtitle:
      unreportedBalanceCount.value > 0
        ? `${reportedAccounts.value.length} 个账号已公开余额 · 另有 ${unreportedBalanceCount.value} 个未公开`
        : "支持单号与全量官方余额自动同步"
  };
});

const expiringAccounts = computed(() =>
  accounts.value.filter((acc) => Number.isFinite(acc.expiring_soon_cu) && acc.expiring_soon_cu > 0)
);
const expiringRaceAccounts = computed(() => expiringAccounts.value.filter(
  (acc) => acc.active_gpu_count === 0 && acc.status === "active" && acc.role !== "storage"
));
const expiringTotalCu = computed(() =>
  expiringAccounts.value.reduce((sum, acc) => sum + acc.expiring_soon_cu, 0)
);

function focusExpiringAccounts(): void {
  initialAccountFilter.value = "expiring";
}

function consumeExpiringAccounts(): void {
  const targets = expiringRaceAccounts.value;
  if (!targets.length) return;
  const preferredTier = targets[0]?.recommended_gpu || "L4-24GB";
  draftStore.setRacerDraft({
    gpuTiers: [preferredTier],
    accountIds: targets.map((acc) => acc.id),
    sourceLabel: `临期算力优先消纳（${targets.length} 个账号）`
  });
  void router.push("/racer");
}

function openCreateAccount(): void {
  editingAccount.value = null;
  accountFormOpen.value = true;
}

function openEditAccount(acc: AccountOut): void {
  editingAccount.value = acc;
  accountFormOpen.value = true;
}

function openBatches(acc: AccountOut): void {
  batchesAccountId.value = acc.id;
  batchesOpen.value = true;
}

function raceWithAccount(payload: { account: AccountOut; gpuTier?: string }): void {
  const { account, gpuTier } = payload;
  if (account.active_gpu_count > 0) return;
  const chosenTier = gpuTier || account.recommended_gpu || "L4-24GB";
  draftStore.setRacerDraft({
    gpuTiers: [chosenTier],
    accountIds: [account.id],
    sourceLabel: `账号「${account.alias}」· ${chosenTier}`
  });
  void router.push("/racer");
}

function viewNodesForAccount(acc: AccountOut): void {
  void router.push({ path: "/gpu-pool", query: { account: acc.id } });
}
</script>

<template>
  <div class="flex flex-col gap-5">
    <QueryErrorBanner
      v-if="accountsQuery.isError.value && !accountsQuery.data.value"
      title="账号保险库数据加载失败"
      :message="accountsQuery.error.value instanceof Error ? accountsQuery.error.value.message : undefined"
      :retrying="accountsQuery.isFetching.value"
      @retry="accountsQuery.refetch()"
    />

    <BeginnerTipBanner
      tip-key="accounts_pool_guide"
      title="账号接入与余额管理"
      summary="通过官方原生命令行接入账号，可单独或批量同步余额。"
      :tips="[
        '账号凭据在本地加密保存。可在顶栏开启隐私模式，隐藏邮箱与代理信息。',
        '点击账号卡片上的「批次」查看计算单元到期时间，点击显卡数量查看该账号的显卡。'
      ]"
    />

    <div class="resource-metrics grid min-[360px]:grid-cols-2 sm:grid-cols-3 sm:gap-4">
      <MetricCard
        label="托管算力账号"
        :value="accounts.length"
        unit="个"
        :loading="accountsQuery.isLoading.value"
        :subtitle="
          unreportedBalanceCount
            ? `${reportedAccounts.length} 个已公开余额 · ${unreportedBalanceCount} 个${cliBalancePending ? '待核实' : '未公开'}`
            : `可调度余额 ${formatCu(accountsQuery.data.value?.usable_cu_balance ?? 0, 1)}`
        "
        tone="sky"
      >
        <template #icon><Users class="h-4 w-4" /></template>
      </MetricCard>
      <MetricCard
        label="账号总余额"
        :value="totalBalanceDisplay.value"
        :unit="totalBalanceDisplay.unit"
        :subtitle="totalBalanceDisplay.subtitle"
        :loading="accountsQuery.isLoading.value"
        tone="emerald"
      >
        <template #icon><Coins class="h-4 w-4" /></template>
      </MetricCard>
      <MetricCard
        class="min-[360px]:col-span-2 sm:col-span-1"
        :label="unreportedBalanceCount ? '账本记录费率' : '实时燃烧速率'"
        :value="(accountsQuery.data.value?.total_burn_rate_cu_per_hour ?? 0).toFixed(2)"
        unit="计算单元/时"
        :subtitle="
          accountsQuery.data.value?.pool_runway_hours_at_current_burn
            ? `预计可续航 ${accountsQuery.data.value.pool_runway_hours_at_current_burn.toFixed(1)} 小时 · 自动对账`
            : '当前零计费显卡 · 官方费率自动对账'
        "
        :loading="accountsQuery.isLoading.value"
        tone="amber"
      >
        <template #icon><Flame class="h-4 w-4" /></template>
      </MetricCard>
    </div>

    <details
      v-if="failedSyncItems.length"
      class="rounded-xl border border-rose-500/30 bg-rose-500/5 px-4 py-3 text-xs"
    >
      <summary class="cursor-pointer font-semibold text-rose-700 dark:text-rose-300">查看失败账号（{{ failedSyncItems.length }}）</summary>
      <ul class="mt-2 space-y-1 break-words">
        <li v-for="item in failedSyncItems" :key="item.account_id">
          <strong>{{ item.alias || item.account_id }}</strong> · {{ item.error || "未返回具体原因" }}
        </li>
      </ul>
    </details>

    <div
      v-if="expiringTotalCu > 0"
      class="flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-amber-500/35 bg-amber-500/10 px-4 py-3 text-xs"
    >
      <div class="flex min-w-0 items-start gap-2.5">
        <span class="mt-0.5 flex h-6 w-6 shrink-0 items-center justify-center rounded-lg bg-amber-500/15 text-amber-700 dark:text-amber-300">
          <AlertTriangle class="h-3.5 w-3.5" />
        </span>
        <div class="min-w-0">
          <div class="font-semibold text-amber-900 dark:text-amber-200">
            未来 14 天内有
            <span class="font-mono num-tabular">{{ formatCu(expiringTotalCu, 1) }}</span>
            计算单元到期（涉及 <span class="font-mono num-tabular">{{ expiringAccounts.length }}</span> 个账号）
          </div>
          <p class="mt-0.5 text-xs text-amber-800 dark:text-amber-200">
            系统遵循先进先出扣减顺序，建议优先调度临期账号进行模型推理或批处理消纳，避免计算单元过期清零。
          </p>
        </div>
      </div>
      <div class="flex flex-wrap items-center gap-2 max-sm:[&>button]:min-h-11">
        <button
          type="button"
          class="rounded-xl border border-amber-500/40 bg-nexus-surface px-3 py-1.5 font-medium text-amber-800 transition hover:bg-amber-500/15 dark:text-amber-200"
          @click="focusExpiringAccounts"
        >
          仅看临期账号
        </button>
        <button
          type="button"
          class="inline-flex items-center gap-1 rounded-xl bg-amber-700 px-3 py-1.5 font-medium text-white shadow-sm transition hover:bg-amber-800 disabled:cursor-not-allowed disabled:opacity-60"
          :disabled="!expiringRaceAccounts.length"
          :title="expiringRaceAccounts.length ? undefined : '没有可参与抢卡的空闲临期账号'"
          @click="consumeExpiringAccounts"
        >
          <Zap class="h-3.5 w-3.5" />
          一键去消纳
        </button>
      </div>
    </div>

    <div class="space-y-3.5">
      <div class="nexus-card flex flex-wrap items-center justify-between gap-x-5 gap-y-3 p-4">
        <div class="min-w-0 flex-[1_1_20rem]">
          <h2 class="text-base font-semibold text-nexus-text">接入算力账号</h2>
          <p class="mt-1 text-xs leading-relaxed text-nexus-muted">
            {{ isSimulationMode ? "演练模式支持手动建档。接入真实账号前，请先切换到真实云端。" : "通过官方 Colab 命令行授权，统一管理抢卡、保活与释放。" }}
          </p>
        </div>
        <div class="account-actions grid w-full grid-cols-2 gap-2 text-xs sm:flex sm:w-auto sm:flex-wrap sm:items-center">
          <button
            type="button"
            :disabled="syncAllMutation.isPending.value"
            class="nexus-btn-secondary min-h-11 sm:min-h-9"
            @click="syncAllMutation.mutate()"
          >
            <RefreshCw class="h-3.5 w-3.5" :class="syncAllMutation.isPending.value ? 'animate-spin text-blue-500' : ''" />
            批量同步
          </button>
          <button
            type="button"
            class="nexus-btn-secondary min-h-11 sm:min-h-9"
            @click="ui.openQuotaCalc()"
          >
            <Calculator class="h-3.5 w-3.5 text-nexus-muted" />
            算力换算器
          </button>
          <button
            v-if="cooldownCount > 0"
            type="button"
            :disabled="clearAllCooldownsMutation.isPending.value"
            class="col-span-2 inline-flex min-h-11 items-center justify-center gap-1.5 rounded-lg border border-amber-500/40 bg-amber-500/12 px-3 py-1.5 font-medium text-amber-700 transition hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300 sm:min-h-9"
            @click="clearAllCooldownsMutation.mutate()"
          >
            <RotateCcw class="h-3.5 w-3.5" :class="clearAllCooldownsMutation.isPending.value ? 'animate-spin' : ''" />
            批量解除冷却（{{ cooldownCount }}）
          </button>
          <button
            v-if="isSimulationMode"
            type="button"
            class="nexus-btn-secondary min-h-11 sm:min-h-9"
            @click="openCreateAccount"
          >
            <Plus class="h-3.5 w-3.5 text-nexus-muted" />
            手动建档（演练）
          </button>
          <button
            type="button"
            class="nexus-btn-primary min-h-11 sm:min-h-9"
            :class="{ 'col-span-2': !isSimulationMode }"
            @click="cliAccountOpen = true"
          >
            <Terminal class="h-3.5 w-3.5" aria-hidden="true" />
            原生命令行授权
          </button>
        </div>
      </div>

      <AccountCardsSection
        :accounts="accounts"
        :loading="accountsQuery.isLoading.value"
        :simulation-mode="isSimulationMode"
        :syncing-account-ids="syncingAccountIds"
        :clearing-cooldown-id="clearingCooldownId"
        :initial-filter="initialAccountFilter"
        :initial-keyword="initialAccountKeyword"
        @sync="(id) => syncOneMutation.mutate(id)"
        @clear-cooldown="(acc) => clearCooldownMutation.mutate(acc)"
        @batches="openBatches"
        @edit="openEditAccount"
        @delete="(acc) => (pendingDeleteAccount = acc)"
        @open-oauth="openOAuth()"
        @open-cli="cliAccountOpen = true"
        @reauthorize="openOAuth"
        @open-create="openCreateAccount"
        @view-nodes="viewNodesForAccount"
        @race-account="raceWithAccount"
      />
    </div>

    <AccountFormModal v-if="accountFormOpen" v-model:open="accountFormOpen" :editing="editingAccount" @saved="invalidateAll" />
    <CLIAccountModal
      v-if="cliAccountOpen || Boolean(route.query.cli_oauth)"
      v-model:open="cliAccountOpen"
      :auto-resume="!pendingRestore && !oauthOpen && !route.query.cli_oauth"
      @completed="invalidateAll"
    />
    <OAuthPkceModal v-if="oauthOpen" v-model:open="oauthOpen" :account="oauthAccount" :resume="resumedStep" @completed="invalidateAll" />
    <AccountBatchesModal v-if="batchesOpen" v-model:open="batchesOpen" :account="batchesAccount" @changed="invalidateAll" />

    <ConfirmActionModal
      :open="pendingDeleteAccount !== null"
      title="确认删除算力账号"
      :description="`确定从本地保险库删除「${pendingDeleteAccount?.alias || ''}」及其加密凭据？`"
      confirm-label="确认删除"
      :loading="deleteAccountMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteAccount = null; }"
      @confirm="pendingDeleteAccount && deleteAccountMutation.mutate(pendingDeleteAccount.id)"
    />
  </div>
</template>

<style scoped>
@media (max-width: 27rem) {
  .account-actions > button { padding-inline: .25rem; gap: .25rem; text-wrap: balance; }
  .account-actions > button > svg { display: none; }
}
</style>
