<script setup lang="ts">
import InventoryWarning from "./InventoryWarning.vue";
import { lazyModule } from "@/shared/lazyModule";
import { computed, defineAsyncComponent, onMounted, onUnmounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { useMutation } from "@tanstack/vue-query";
import { AlertTriangle, Calculator, Plus, RefreshCw, RotateCcw, ShieldCheck, Terminal, Zap } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import BeginnerTipBanner from "@/features/onboarding/BeginnerTipBanner.vue";
import { useDraftStore } from "@/shared/stores/draftStore";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCu, maskAccountAlias, maskPrivacyText } from "@/shared/utils/format";
import {
  clearPendingOAuth,
  hasPendingCLI,
  loginChangedEvent,
  pendingCLIDraftKey,
  pendingCLIReauthorizeAccountId,
  readPendingOAuth,
  type OAuthStep
} from "@/shared/utils/pendingOAuth";
import AccountOverview from "./AccountOverview.vue";
import AccountCardsSection, { type AccountCardFilter } from "./AccountCardsSection.vue";
import { isAccountCooling } from "../racer/racerAccounts";
import { gpuEligibility, preferredRaceTier } from "./gpuEligibility";
import * as poolQueries from "./poolQueries";
import { syncAllKey, useAccountSummary, useAccountSync, useInvalidatePoolData } from "./poolQueries";
import { setSyncDeadline, syncWaitSeconds } from "./manualSync";

const AccountBatchesModal = defineAsyncComponent(lazyModule("AccountBatchesModal", () => import("./AccountBatchesModal.vue")));
const AccountFormModal = defineAsyncComponent(lazyModule("AccountFormModal", () => import("./AccountFormModal.vue")));
const CLIAccountModal = defineAsyncComponent(lazyModule("CLIAccountModal", () => import("./CLIAccountModal.vue")));
const OAuthPkceModal = defineAsyncComponent(lazyModule("OAuthPkceModal", () => import("./OAuthPkceModal.vue")));

type AccountOut = components["schemas"]["AccountOut"];
type SyncAllResult = components["schemas"]["SyncAllResult"];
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
const accountsQuery = useAccountSummary(60_000);
const poolNodesQuery = typeof poolQueries.usePoolNodes === "function" ? poolQueries.usePoolNodes(60_000, true) : null;
const invalidateAll = useInvalidatePoolData();

function parseAccountFilterQuery(raw: unknown): AccountCardFilter {
  if (raw === "active" || raw === "cooldown" || raw === "issue" || raw === "expiring" || raw === "unreported") {
    return raw;
  }
  return "all";
}

const initialAccountFilter = ref<AccountCardFilter>(parseAccountFilterQuery(route.query.filter));
const initialAccountKeyword = ref<string>(typeof route.query.q === "string" ? route.query.q : "");
const accountFormOpen = ref(false);
const cliAccountOpen = ref(false);
const cliReauthorizeAccount = ref<AccountOut | null>(null);
const editingAccount = ref<AccountOut | null>(null);
const oauthOpen = ref(false);
const oauthAccount = ref<AccountOut | null>(null);
const resumedStep = ref<OAuthStep | null>(null);
let pendingRestore = readPendingOAuth();
const batchesAccountId = ref("");
const batchesOpen = ref(false);
const pendingDeleteAccount = ref<AccountOut | null>(null);
const { syncingAccountIds, syncAccount, syncingAll } = useAccountSync(maskAccountMessage);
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
  cliAccountOpen.value = false;
  cliReauthorizeAccount.value = null;
  handledCLIDraftKey = null;
}

function maskAccountMessage(text: string | null | undefined, acc?: Partial<AccountOut> | null): string {
  const targets = [
    ...(acc ? [
      { value: acc.alias, kind: "alias" as const },
      { value: acc.email, kind: "email" as const },
      { value: acc.proxy_url_masked, kind: "sensitive" as const }
    ] : []),
    ...accounts.value.flatMap((item) => [
      { value: item.alias, kind: "alias" as const },
      { value: item.email, kind: "email" as const },
      { value: item.proxy_url_masked, kind: "sensitive" as const }
    ])
  ];
  return maskPrivacyText(text, ui.privacyMask, targets);
}

function openCLIModal(target: AccountOut | null = null): void {
  if (isSimulationMode.value) {
    ui.notify("info", "演练模式不支持原生命令行授权", "请切换至真实云端模式，或在演练模式下使用手动建档。");
    return;
  }
  cliReauthorizeAccount.value = target;
  cliAccountOpen.value = true;
}

function handleReauthorize(acc: AccountOut): void {
  if (acc.cli_managed && !acc.cli_web_oauth) {
    openCLIModal(acc);
    return;
  }
  openOAuth(acc);
}

// 记录本页已自动恢复或手动关闭过的原生命令行草稿指纹，防止账号列表周期刷新反复把已关弹窗强行弹回。
let handledCLIDraftKey: string | null = null;

function currentPendingCLIDraftKey(): string | null {
  const key = pendingCLIDraftKey?.();
  if (key) return key;
  if (hasPendingCLI()) return "__legacy_pending_cli__";
  const reauthId = pendingCLIReauthorizeAccountId?.();
  return reauthId ? `reauth:${reauthId}` : null;
}

watch(cliAccountOpen, (open) => {
  if (!open) {
    const key = currentPendingCLIDraftKey();
    if (key) handledCLIDraftKey = key;
    cliReauthorizeAccount.value = null;
  }
});

watch(accountsQuery.data, restoreOAuth);
watch([() => accountsQuery.data.value?.mode, () => accountsQuery.data.value?.items ?? []], ([mode, list]) => {
  const draftKey = currentPendingCLIDraftKey();
  if (!draftKey) {
    handledCLIDraftKey = null;
    return;
  }
  if (mode !== "live" || pendingRestore || oauthOpen.value || cliAccountOpen.value || handledCLIDraftKey === draftKey) {
    return;
  }
  if (hasPendingCLI()) {
    handledCLIDraftKey = draftKey;
    cliReauthorizeAccount.value = null;
    cliAccountOpen.value = true;
    return;
  }
  const reauthId = pendingCLIReauthorizeAccountId?.();
  if (reauthId) {
    const target = list.find((acc) => acc.id === reauthId && acc.cli_managed && !acc.cli_web_oauth);
    if (target) {
      handledCLIDraftKey = draftKey;
      openCLIModal(target);
    }
  }
}, { immediate: true });
onMounted(() => {
  window.addEventListener(loginChangedEvent, closeForLoginChange);
  restoreOAuth();
});
onUnmounted(() => window.removeEventListener(loginChangedEvent, closeForLoginChange));

const syncAllMutation = useMutation({
  mutationKey: syncAllKey,
  mutationFn: (_ids: string[]) =>
    apiFetch<SyncAllResult>("/api/accounts/sync-all", {
      method: "POST",
      body: { include_disabled: false }
    }),
  onSuccess: (res) => {
    const now = Date.now();
    for (const item of res.items ?? []) {
      if ("retry_after_seconds" in item && typeof item.retry_after_seconds === "number") {
        setSyncDeadline(item.account_id, now + item.retry_after_seconds * 1000);
      }
    }
    const safeMsg = maskAccountMessage(res.message);
    if (res.failed > 0) {
      ui.notify("error", res.succeeded > 0 ? "部分账号同步失败" : "批量同步失败", safeMsg);
    } else {
      ui.notify(res.succeeded > 0 ? "success" : "info", safeMsg);
    }
    invalidateAll();
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "全量同步失败", maskAccountMessage(err instanceof Error ? err.message : ""));
  }
});
const failedSyncItems = computed(() => (syncAllMutation.data.value?.items ?? []).filter((item) => !item.ok && !item.skipped));

const clearCooldownMutation = useMutation({
  mutationFn: (acc: AccountOut) => {
    clearingCooldownId.value = acc.id;
    return apiFetch<ClearCooldownResult>(
      `/api/accounts/${encodeURIComponent(acc.id)}/clear-cooldown`,
      { method: "POST" }
    );
  },
  onSuccess: (res, acc) => {
    ui.notify("success", maskAccountMessage(res.message, acc) || `已解除「${maskAccountAlias(acc.alias, ui.privacyMask)}」的限流冷却`);
    invalidateAll();
  },
  onError: (err, acc) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "解除冷却失败", maskAccountMessage(err instanceof Error ? err.message : "", acc));
  },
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
    ui.notify("success", maskAccountMessage(res.message) || `已批量解除 ${res.cleared_count ?? 0} 个账号的冷却状态`);
    invalidateAll();
  },
  onError: (err) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "批量解除冷却失败", maskAccountMessage(err instanceof Error ? err.message : ""));
  }
});

const deleteAccountMutation = useMutation({
  mutationFn: (acc: AccountOut) =>
    apiFetch<DeleteAccountOutBody>(`/api/accounts/${encodeURIComponent(acc.id)}`, { method: "DELETE" }),
  onSuccess: (res, acc) => {
    pendingDeleteAccount.value = null;
    ui.notify("success", maskAccountMessage(res.message, acc) || "账号已从保险库删除");
    invalidateAll();
  },
  onError: (err, acc) => {
    if (err?.name === "AbortError") return;
    ui.notify("error", "删除账号失败", maskAccountMessage(err instanceof Error ? err.message : "", acc));
  }
});

const accounts = computed(() => accountsQuery.data.value?.items ?? []);
const syncTargets = computed(() => accounts.value.filter(a => a.status === "active" && a.role !== "storage").map(a => a.id));
const canSyncAll = computed(() => !syncingAll.value && !syncingAccountIds.value.size && syncTargets.value.some(id => !syncWaitSeconds(id)));

function syncAll() {
  if (canSyncAll.value && !syncAllMutation.isPending.value) syncAllMutation.mutate(syncTargets.value);
}
const batchesAccount = computed(() => accounts.value.find((acc) => acc.id === batchesAccountId.value) ?? null);
const isSimulationMode = computed(() => accountsQuery.data.value?.mode === "simulation");
// 入门引导直达现有表单。打开表单本身不会创建授权环境，刷新和返回也不会再次弹窗。
watch([() => route.query.connect, () => accountsQuery.data.value?.mode], ([connect, mode]) => {
  if (connect !== "colab" || !mode) return;
  if (mode === "live" && !pendingRestore && !oauthOpen.value) {
    openCLIModal();
  }
  const { connect: _, ...query } = route.query;
  void router.replace({ path: route.path, query, hash: route.hash });
}, { immediate: true });

const cooldownCount = computed(() => accounts.value.filter((acc) => isAccountCooling(acc)).length);

const DISABLED_ACCOUNT_STATUSES = new Set(["frozen", "paused", "disabled", "expired"]);
// 与总览页、后端体检保持一致：仅统计非禁用、非纯存储且已公开余额账号的已确认临期批次
const expiringAccounts = computed(() =>
  accounts.value.filter(
    (acc) =>
      acc.role !== "storage" &&
      !DISABLED_ACCOUNT_STATUSES.has((acc.status || "").toLowerCase()) &&
      acc.cu_balance_reported !== false &&
      Number.isFinite(acc.expiring_soon_cu) &&
      acc.expiring_soon_cu > 0
  )
);
const expiringRaceAccounts = computed(() => expiringAccounts.value.filter(
  (acc) => acc.active_gpu_count === 0 && acc.status === "active" && !isAccountCooling(acc) &&
    acc.role !== "storage" && preferredRaceTier(acc)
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
  const gpuTiers = [...new Set(targets.map(preferredRaceTier).filter((tier): tier is string => Boolean(tier)))];
  if (!gpuTiers.length) return;
  draftStore.setRacerDraft({
    gpuTiers,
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
  if (account.active_gpu_count > 0 || account.role === "storage" || account.status !== "active" || isAccountCooling(account)) return;
  // 余额为 0 CU 且未指定付费卡型时，分流至 0 CU 尝试 T4 专属入口，避免落入普通并发抢卡页遭 0 余额禁选锁死
  if (account.cu_balance_reported === true && account.cu_balance <= 0) {
    if ((isSimulationMode.value || account.cli_managed) && gpuEligibility(account, "T4-16GB") !== "denied") {
      void router.push({ path: "/racer", query: { zero_cu_t4: "1", account: account.id } });
    }
    return;
  }
  const chosenTier = gpuTier || preferredRaceTier(account);
  if (!chosenTier || gpuEligibility(account, chosenTier) === "denied") return;
  draftStore.setRacerDraft({
    gpuTiers: [chosenTier],
    accountIds: [account.id],
    sourceAccountId: account.id,
    sourceAccountAlias: account.alias,
    sourceGpuTier: chosenTier
  });
  void router.push("/racer");
}

function viewNodesForAccount(acc: AccountOut): void {
  void router.push({ path: "/gpu-pool", query: { account: acc.id } });
}
</script>

<template>
  <div class="account-page">
    <QueryErrorBanner
      v-if="accountsQuery.isError.value && !accountsQuery.data.value"
      title="账号保险库数据加载失败"
      :message="accountsQuery.error.value instanceof Error ? accountsQuery.error.value.message : undefined"
      :retrying="accountsQuery.isFetching.value"
      @retry="accountsQuery.refetch()"
    />

    <header class="account-header">
      <div class="account-intro">
        <div class="intro-symbol" aria-hidden="true">
          <ShieldCheck class="size-6" />
        </div>
        <div>
          <h2 class="text-lg font-semibold text-nexus-text">接入算力账号</h2>
          <p class="mt-0.5 text-xs text-nexus-muted">
            {{ isSimulationMode ? "演练模式可手动建档。接入真实账号请切换到真实云端。" : "通过 Colab 官方授权，管理账号余额和显卡。" }}
          </p>
        </div>
      </div>
      <div class="account-actions text-xs" role="group" aria-label="账号操作">
        <button
          type="button"
          :disabled="!canSyncAll"
          :aria-busy="syncingAll"
          class="nexus-btn-secondary"
          @click="syncAll"
        >
          <RefreshCw aria-hidden="true" :class="syncingAll ? 'animate-spin text-blue-500' : ''" />
          批量同步
        </button>
        <button
          type="button"
          class="nexus-btn-secondary"
          @click="ui.openQuotaCalc()"
        >
          <Calculator aria-hidden="true" />
          算力换算器
        </button>
        <button
          v-if="cooldownCount > 0"
          type="button"
          :disabled="clearAllCooldownsMutation.isPending.value"
          :aria-busy="clearAllCooldownsMutation.isPending.value"
          class="col-span-2 inline-flex items-center justify-center gap-1.5 rounded-[10px] border border-amber-500/40 bg-amber-500/10 px-3 py-2 font-medium text-amber-800 transition hover:bg-amber-500/20 disabled:opacity-50 dark:text-amber-300"
          @click="clearAllCooldownsMutation.mutate()"
        >
          <RotateCcw aria-hidden="true" :class="clearAllCooldownsMutation.isPending.value ? 'animate-spin' : ''" />
          批量解除冷却（{{ cooldownCount }}）
        </button>
        <button
          v-if="isSimulationMode"
          type="button"
          class="nexus-btn-primary col-span-2"
          @click="openCreateAccount"
        >
          <Plus aria-hidden="true" />
          手动建档（演练）
        </button>
        <button
          v-else
          type="button"
          class="nexus-btn-primary col-span-2"
          @click="openCLIModal()"
        >
          <Terminal aria-hidden="true" />
          原生命令行授权
        </button>
      </div>
    </header>

    <InventoryWarning
      :accounts="accounts"
      :winners="poolNodesQuery?.data.value?.unlocated_winners ?? []"
      :verifications="poolNodesQuery?.data.value?.cloud_verifications ?? []"
    />

    <AccountOverview :summary="accountsQuery.data.value" :loading="accountsQuery.isLoading.value" />

    <BeginnerTipBanner
      class="account-guide"
      tip-key="accounts_pool_guide"
      title="账号接入与余额管理"
      summary="点击账号右上角的「权益详情」查看套餐识别依据、预计到账和可申请的显卡。点击「批次」查看计算单元到期时间。"
      :tips="[
        '通过官方原生命令行接入账号，单独或批量同步余额及显卡申请资格。面板根据历史账单和用量推测 Google AI 套餐，优先保留你在「编辑」中的手动标注。',
        '账号凭据在本地加密保存。可在顶栏开启隐私模式，隐藏邮箱与代理信息。'
      ]"
    />

    <details
      v-if="failedSyncItems.length"
      class="rounded-2xl border border-rose-500/30 bg-rose-500/5 px-4 text-xs"
    >
      <summary class="cursor-pointer py-3 font-semibold text-rose-700 dark:text-rose-300">查看失败账号（{{ failedSyncItems.length }}）</summary>
      <ul class="space-y-2 break-words border-t border-rose-500/20 py-3">
        <li v-for="item in failedSyncItems" :key="item.account_id">
          <strong>{{ maskAccountAlias(item.alias || item.account_id, ui.privacyMask) }}</strong> · {{ ui.privacyMask ? (item.error ? maskAccountMessage(item.error, { alias: item.alias }) : "未返回具体原因") : (item.error || "未返回具体原因") }}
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
            到期（涉及 <span class="font-mono num-tabular">{{ expiringAccounts.length }}</span> 个账号）
          </div>
          <p class="mt-0.5 text-xs text-amber-800 dark:text-amber-200">
            系统优先扣减最早入账的计算单元。建议优先使用临期账号进行推理或批处理，避免余额过期。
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

    <AccountCardsSection
      :accounts="accounts"
      :loading="accountsQuery.isLoading.value"
      :simulation-mode="isSimulationMode"
      :syncing-account-ids="syncingAccountIds"
      :clearing-cooldown-id="clearingCooldownId"
      :initial-filter="initialAccountFilter"
      :initial-keyword="initialAccountKeyword"
      @sync="syncAccount"
      @clear-cooldown="(acc) => clearCooldownMutation.mutate(acc)"
      @batches="openBatches"
      @edit="openEditAccount"
      @delete="(acc) => (pendingDeleteAccount = acc)"
      @open-oauth="openOAuth()"
      @open-cli="openCLIModal()"
      @reauthorize="handleReauthorize"
      @open-create="openCreateAccount"
      @view-nodes="viewNodesForAccount"
      @race-account="raceWithAccount"
      @async-quota-updated="invalidateAll"
    />

    <AccountFormModal v-if="accountFormOpen" v-model:open="accountFormOpen" :editing="editingAccount"
      :storage-in-use="Boolean(editingAccount && accounts.some(account => account.storage_account_id === editingAccount?.id))" @saved="invalidateAll" />
    <CLIAccountModal
      v-if="cliAccountOpen"
      v-model:open="cliAccountOpen"
      :auto-resume="!pendingRestore && !oauthOpen"
      :reauthorize-account="cliReauthorizeAccount"
      @completed="invalidateAll"
    />
    <OAuthPkceModal v-if="oauthOpen" v-model:open="oauthOpen" :account="oauthAccount" :resume="resumedStep" @completed="invalidateAll" />
    <AccountBatchesModal v-if="batchesOpen" v-model:open="batchesOpen" :account="batchesAccount" @changed="invalidateAll" />

    <ConfirmActionModal
      :open="pendingDeleteAccount !== null"
      title="确认删除算力账号"
      :description="`确定从本地保险库删除「${maskAccountAlias(pendingDeleteAccount?.alias || '', ui.privacyMask)}」及其加密凭据？`"
      confirm-label="确认删除"
      :loading="deleteAccountMutation.isPending.value"
      @update:open="(v) => { if (!v) pendingDeleteAccount = null; }"
      @confirm="pendingDeleteAccount && deleteAccountMutation.mutate(pendingDeleteAccount)"
    />
  </div>
</template>

<style scoped>
.account-page { display: flex; flex-direction: column; gap: var(--nexus-section-gap); }
.account-header, .account-intro, .account-actions {
  display: flex;
  align-items: center;
  gap: .75rem;
  min-width: 0;
}
.account-header { flex-wrap: wrap; justify-content: space-between; }
.account-intro { flex: 1 1 21rem; }
.intro-symbol {
  flex: none;
  display: grid;
  place-items: center;
  width: 2.875rem;
  height: 2.875rem;
  border-radius: 14px;
  color: var(--nexus-accent);
  border: 1px solid rgb(var(--nexus-accent-rgb) / .16);
  background: linear-gradient(135deg, var(--nexus-surface), var(--nexus-accent-soft));
  box-shadow: var(--nexus-shadow-card);
}
.account-actions { flex-wrap: wrap; gap: .5rem; }
.account-actions > button { min-height: max(2.25rem, var(--nexus-control-size)); }
.account-actions > button > svg { flex: none; width: 1rem; height: 1rem; }
.account-actions .nexus-btn-primary { box-shadow: var(--nexus-shadow-glow); }
.account-guide {
  background: rgb(var(--nexus-accent-rgb) / .045);
  border-color: rgb(var(--nexus-accent-rgb) / .13);
}
.account-guide :deep(button) { min-height: 1.75rem; }
@media (max-width: 639px) {
  .account-actions { display: grid; grid-template-columns: repeat(2, minmax(0, 1fr)); width: 100%; }
  .account-actions > button { padding-inline: .25rem; gap: .25rem; text-wrap: balance; }
  .account-intro { align-items: flex-start; }
  .intro-symbol { width: 2.5rem; height: 2.5rem; border-radius: 12px; }
  .account-guide { padding-block: 0; }
  .account-guide :deep(button) { min-height: 2.75rem; }
  .account-guide :deep(ul) { margin-bottom: .75rem; }
}
@media (max-width: 639px), (pointer: coarse) {
  .account-actions > button { min-height: 2.75rem; }
}
@media (max-width: 359px) {
  .account-actions > button > svg { display: none; }
}
</style>
