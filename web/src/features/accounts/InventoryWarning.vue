<script setup lang="ts">
import { computed, getCurrentInstance, onBeforeUnmount, onMounted, reactive, ref } from "vue";
import { useMutation, useQueryClient } from "@tanstack/vue-query";
import { apiFetch } from "@/shared/api/client";
import {
  Check,
  CheckCircle2,
  Clock,
  ExternalLink,
  PowerOff,
  RefreshCw,
  Server,
  ShieldAlert,
  TriangleAlert,
  X
} from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatCuRate, formatDateTime, maskAccountAlias, maskPrivacyText, type PrivacyMaskTarget } from "@/shared/utils/format";

type AccountOut = components["schemas"]["AccountOut"];
type UnlocatedWinner = components["schemas"]["UnlocatedWinner"];
type AccountVerificationGroup = components["schemas"]["AccountVerificationGroup"];
type StopResult = components["schemas"]["CloudVerifyStopInstanceResult"];
type AdoptResult = components["schemas"]["CloudVerifyAdoptInstanceResult"];

const props = defineProps<{
  accounts: AccountOut[];
  winners?: UnlocatedWinner[];
  verifications?: AccountVerificationGroup[];
}>();

const ui = useUiStore();
const query = useQueryClient();

function invalidateVerificationQueries() {
  return Promise.all([
    query.invalidateQueries({ queryKey: ["pool-nodes"] }),
    query.invalidateQueries({ queryKey: ["accounts-summary"] })
  ]);
}

// 补充遮盖 gpu-*/tpu-*/cpu-* 端点与 nexus-*/pci-nexus-* 公开会话标识，防止隐私模式下在回执、吐司或线索明细中明文露出。
const CLOUD_GPU_ENDPOINT_RE = /\b(?:gpu|tpu|cpu)-[a-z0-9]+(?:-[a-z0-9_]+){2,}\b/gi;
const CLOUD_NEXUS_SESSION_RE = /\b(?:pci-)?nexus-[a-z0-9_-]+\b/gi;

function maskCloudIdentifiers(
  text: string | null | undefined,
  extraTargets: ReadonlyArray<PrivacyMaskTarget> = []
): string {
  if (!text) return "";
  if (!ui.privacyMask) return text;
  const masked = maskPrivacyText(text, true, extraTargets);
  return masked
    .replace(CLOUD_GPU_ENDPOINT_RE, "端点已隐藏")
    .replace(CLOUD_NEXUS_SESSION_RE, "会话已隐藏");
}

const acknowledge = useMutation({
  mutationFn: (id: string) =>
    apiFetch(`/api/pool/unlocated-winners/${encodeURIComponent(id)}/acknowledge`, { method: "POST" }),
  onSuccess: () => ui.notify("success", "提示已关闭", "本次核对已记入审计日志，未执行停机。"),
  onError: (err) => ui.notify("error", "关闭提示失败", maskCloudIdentifiers(err instanceof Error ? err.message : "请稍后重试")),
  onSettled: () => invalidateVerificationQueries()
});

const recheck = useMutation({
  mutationFn: (accountId: string) =>
    apiFetch<AccountVerificationGroup>(
      `/api/pool/cloud-verifications/${encodeURIComponent(accountId)}/recheck`,
      { method: "POST" }
    ),
  onSuccess: (group) => {
    ui.notify("info", "已完成即时复核", maskGroupText(group.summary, group));
  },
  onError: (err) => {
    ui.notify("error", "即时复核失败", maskCloudIdentifiers(err instanceof Error ? err.message : "请稍后重试"));
  },
  onSettled: () => invalidateVerificationQueries()
});

const stopInstance = useMutation({
  mutationFn: (payload: { accountId: string; endpoint: string; cliSessionName?: string }) =>
    apiFetch<StopResult>(
      `/api/pool/cloud-verifications/${encodeURIComponent(payload.accountId)}/stop-instance`,
      {
        method: "POST",
        body: JSON.stringify({
          endpoint: payload.endpoint,
          cli_session_name: payload.cliSessionName || undefined
        })
      }
    ),
  onSuccess: (res, vars) => {
    ui.notify(
      "success",
      "云端实例已停机止费",
      maskCloudIdentifiers(res.message, [
        { value: res.endpoint, kind: "sensitive" },
        { value: vars.endpoint, kind: "sensitive" },
        { value: vars.cliSessionName, kind: "sensitive" }
      ])
    );
  },
  onError: (err, vars) => {
    ui.notify(
      "error",
      "停机止费未确认",
      maskCloudIdentifiers(err instanceof Error ? err.message : "请稍后重试", [
        { value: vars?.endpoint, kind: "sensitive" },
        { value: vars?.cliSessionName, kind: "sensitive" }
      ])
    );
  },
  onSettled: () => invalidateVerificationQueries()
});

const adoptInstance = useMutation({
  mutationFn: (payload: { accountId: string; endpoint: string }) =>
    apiFetch<AdoptResult>(
      `/api/pool/cloud-verifications/${encodeURIComponent(payload.accountId)}/adopt-instance`,
      {
        method: "POST",
        body: JSON.stringify({ endpoint: payload.endpoint })
      }
    ),
  onSuccess: (res, vars) => {
    ui.notify(
      "success",
      "已纳管进显卡池",
      maskCloudIdentifiers(res.message, [
        { value: res.endpoint, kind: "sensitive" },
        { value: vars.endpoint, kind: "sensitive" }
      ])
    );
  },
  onError: (err, vars) => {
    ui.notify(
      "error",
      "纳管进显卡池失败",
      maskCloudIdentifiers(err instanceof Error ? err.message : "请稍后重试", [
        { value: vars?.endpoint, kind: "sensitive" }
      ])
    );
  },
  onSettled: () => invalidateVerificationQueries()
});

const pending = computed(() => props.accounts.filter((item) => item.inventory_warning));
const dismissedReceipts = reactive(new Set<string>());
const nowTick = ref(Date.now());
let timerId: ReturnType<typeof setInterval> | null = null;

if (getCurrentInstance()) {
  onMounted(() => {
    timerId = setInterval(() => {
      nowTick.value = Date.now();
    }, 1000);
  });

  onBeforeUnmount(() => {
    if (timerId !== null) {
      clearInterval(timerId);
      timerId = null;
    }
  });
}

function receiptDismissKey(group: AccountVerificationGroup): string {
  return `${group.account_id}:${group.status}:${group.last_verified_at ?? ""}`;
}

function dismissReceipt(group: AccountVerificationGroup): void {
  dismissedReceipts.add(receiptDismissKey(group));
}

function isResolvedStatus(status: string): boolean {
  return status === "resolved_clear" || status === "resolved_adopted" || status === "resolved_stopped";
}

const visibleVerifications = computed(() => {
  const list = props.verifications ?? [];
  return list.filter((group) => !isResolvedStatus(group.status) || !dismissedReceipts.has(receiptDismissKey(group)));
});

const uncoveredPending = computed(() => {
  // 仅按当前仍可见的分组计算覆盖集合，避免收起绿色回执后误遮该账号残留的官方库存告警。
  const covered = new Set(visibleVerifications.value.map((g) => g.account_id));
  return pending.value.filter((acc) => !covered.has(acc.id));
});

function resolveAccountAlias(accountId: string | undefined, fallbackAlias: string | undefined): string {
  const raw =
    fallbackAlias?.trim() ||
    (accountId ? props.accounts.find((a) => a.id === accountId)?.alias?.trim() : "") ||
    accountId ||
    "未知账号";
  return maskAccountAlias(raw, ui.privacyMask);
}

function formatRetryCountdown(nextRetryAt: string | null | undefined): string {
  if (!nextRetryAt) return "";
  const target = Date.parse(nextRetryAt);
  if (Number.isNaN(target)) return "";
  const remainSec = Math.max(0, Math.ceil((target - nowTick.value) / 1000));
  if (remainSec <= 1) return "即将自动复核";
  if (remainSec < 60) return `${remainSec} 秒后自动复核`;
  const mins = Math.floor(remainSec / 60);
  const secs = remainSec % 60;
  return secs > 0 ? `${mins} 分 ${secs} 秒后自动复核` : `${mins} 分钟后自动复核`;
}

function resolvedTitle(status: string): string {
  switch (status) {
    case "resolved_adopted":
      return "已自动核对：实例已纳管进显卡池";
    case "resolved_stopped":
      return "已自动核对：冗余实例已停机止费";
    default:
      return "已自动核对：确认未扣费";
  }
}

function maskGroupText(text: string | null | undefined, group: AccountVerificationGroup): string {
  if (!text) return "";
  const targets: PrivacyMaskTarget[] = [
    ...(group.account_alias ? [{ value: group.account_alias, kind: "alias" as const }] : []),
    ...(group.discovered_instances ?? []).flatMap((inst) => [
      { value: inst.endpoint, kind: "sensitive" as const },
      ...(inst.cli_session_name ? [{ value: inst.cli_session_name, kind: "sensitive" as const }] : [])
    ]),
    ...(group.items ?? []).map((it) => ({ value: it.endpoint, kind: "sensitive" as const }))
  ];
  return maskCloudIdentifiers(text, targets);
}
</script>

<template>
  <div v-if="(visibleVerifications?.length ?? 0) > 0 || (verifications?.length && (uncoveredPending?.length ?? 0) > 0)" class="verify-stack" aria-label="云端实例自动核对面板">
    <article
      v-for="group in visibleVerifications"
      :key="`${group.account_id}-${group.status}`"
      class="verify-card"
      :class="`verify-card--${group.status}`"
      :role="group.status === 'found_running' || group.status === 'verify_error' || group.status === 'needs_attention' ? 'alert' : 'status'"
    >
      <!-- 状态 1：建卡/抢卡在途静默跟踪（无恐吓文案、无外链、无手工关闭） -->
      <template v-if="group.status === 'in_flight'">
        <Clock class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center gap-2">
            <strong class="font-semibold">{{ resolveAccountAlias(group.account_id, group.account_alias) }}</strong>
            <span>正在建卡/等待云端回执（自动跟踪中）</span>
          </div>
          <p class="mt-0.5 text-xs opacity-85">{{ maskGroupText(group.summary, group) }}</p>
        </div>
      </template>

      <!-- 状态 2：后台自动核对中（按账号合并多条线索，展示进度与倒计时，提供立即复核） -->
      <template v-else-if="group.status === 'verifying'">
        <RefreshCw class="mt-0.5 h-4 w-4 shrink-0 motion-safe:animate-spin" aria-hidden="true" />
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
              <strong class="font-semibold">{{ resolveAccountAlias(group.account_id, group.account_alias) }}</strong>
              <span class="font-medium">
                自动核对中<template v-if="group.checks_required > 0">（{{ group.checks_completed }}/{{ group.checks_required }}）</template>
              </span>
              <span v-if="group.notice_count > 1" class="verify-pill">合并 {{ group.notice_count }} 条并发会话线索</span>
            </div>
            <button
              type="button"
              class="nexus-btn-secondary text-xs"
              :disabled="recheck.isPending.value && recheck.variables.value === group.account_id"
              @click="recheck.mutate(group.account_id)"
            >
              <RefreshCw class="h-3.5 w-3.5" :class="{ 'motion-safe:animate-spin': recheck.isPending.value && recheck.variables.value === group.account_id }" aria-hidden="true" />
              {{ recheck.isPending.value && recheck.variables.value === group.account_id ? "正在复核…" : "立即复核" }}
            </button>
          </div>
          <p class="mt-1 text-xs opacity-90">
            {{ maskGroupText(group.summary, group) }}
            <span v-if="group.last_verified_at" class="ml-1.5 num-tabular">· 上次 {{ formatDateTime(group.last_verified_at) }}</span>
            <span v-if="formatRetryCountdown(group.next_retry_at)" class="ml-1.5 num-tabular">· {{ formatRetryCountdown(group.next_retry_at) }}</span>
          </p>
          <details v-if="group.items?.length" class="mt-2">
            <summary class="cursor-pointer text-xs font-medium opacity-85">
              展开查看 {{ group.notice_count || group.items.length }} 条关联线索明细
            </summary>
            <ul class="mt-1.5 space-y-1 border-t border-current/15 pt-1.5 text-xs">
              <li v-for="(item, idx) in group.items" :key="item.notice_id || item.endpoint || idx" class="flex flex-wrap items-center gap-1.5">
                <code v-if="item.endpoint && !item.endpoint_is_label">{{ ui.privacyMask ? "端点已隐藏" : item.endpoint }}</code>
                <span v-else>{{ maskCloudIdentifiers(item.endpoint || "未定位到实例端点") }}</span>
                <span v-if="item.created_at" class="opacity-80 num-tabular">· 登记于 {{ formatDateTime(item.created_at) }}</span>
              </li>
            </ul>
          </details>
        </div>
      </template>

      <!-- 状态 3：已定位真实云端未入池计费卡（提供一键停机止费与纳管进显卡池） -->
      <template v-else-if="group.status === 'found_running'">
        <ShieldAlert class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h3 class="font-semibold">
              {{ resolveAccountAlias(group.account_id, group.account_alias) }} · 已定位到未入池云端运行实例
            </h3>
            <button
              type="button"
              class="nexus-btn-secondary text-xs"
              :disabled="recheck.isPending.value && recheck.variables.value === group.account_id"
              @click="recheck.mutate(group.account_id)"
            >
              <RefreshCw class="h-3.5 w-3.5" aria-hidden="true" />
              重新扫描
            </button>
          </div>
          <p class="mt-1 text-xs">{{ maskGroupText(group.summary, group) }}</p>
          <p v-if="group.verify_error" class="mt-1 text-xs font-medium text-rose-700 dark:text-rose-300">
            上次操作提示：{{ maskGroupText(group.verify_error, group) }}
          </p>
          <ul v-if="group.discovered_instances?.length" class="mt-2 space-y-2">
            <li
              v-for="inst in group.discovered_instances"
              :key="inst.endpoint"
              class="verify-instance-row"
            >
              <div class="min-w-0 flex-1 space-y-0.5">
                <div class="flex flex-wrap items-center gap-2">
                  <code class="font-semibold">{{ ui.privacyMask ? "端点已隐藏" : inst.endpoint }}</code>
                  <span class="verify-pill">{{ inst.gpu_type }}<template v-if="inst.vram_total_gb > 0"> · {{ inst.vram_total_gb.toFixed(0) }} GB</template></span>
                  <span v-if="inst.region" class="text-xs opacity-85">{{ inst.region }}</span>
                  <span v-if="inst.cu_per_hour > 0" class="text-xs font-medium num-tabular">{{ formatCuRate(inst.cu_per_hour) }}</span>
                </div>
              </div>
              <div class="flex flex-wrap items-center gap-2">
                <button
                  type="button"
                  class="nexus-btn-danger text-xs"
                  :disabled="stopInstance.isPending.value || adoptInstance.isPending.value"
                  @click="stopInstance.mutate({ accountId: group.account_id, endpoint: inst.endpoint, cliSessionName: inst.cli_session_name })"
                >
                  <PowerOff class="h-3.5 w-3.5" aria-hidden="true" />
                  {{ stopInstance.isPending.value && stopInstance.variables.value?.endpoint === inst.endpoint ? "正在停机…" : "一键停机止费" }}
                </button>
                <button
                  type="button"
                  class="nexus-btn-primary text-xs"
                  :disabled="stopInstance.isPending.value || adoptInstance.isPending.value"
                  @click="adoptInstance.mutate({ accountId: group.account_id, endpoint: inst.endpoint })"
                >
                  <Server class="h-3.5 w-3.5" aria-hidden="true" />
                  {{ adoptInstance.isPending.value && adoptInstance.variables.value?.endpoint === inst.endpoint ? "正在纳管…" : "纳管进显卡池" }}
                </button>
              </div>
            </li>
          </ul>
        </div>
      </template>

      <!-- 状态 4：绿色自动核对完成回执条（无需手工点击已核对） -->
      <template v-else-if="isResolvedStatus(group.status)">
        <CheckCircle2 class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <div class="flex flex-wrap items-center gap-x-2 gap-y-0.5">
              <strong class="font-semibold">{{ resolvedTitle(group.status) }}</strong>
              <span>· {{ resolveAccountAlias(group.account_id, group.account_alias) }}<template v-if="group.notice_count > 1">（{{ group.notice_count }} 条线索）</template></span>
            </div>
            <button
              type="button"
              class="verify-dismiss"
              aria-label="收起核对回执"
              title="收起"
              @click="dismissReceipt(group)"
            >
              <X class="h-3.5 w-3.5" aria-hidden="true" />
            </button>
          </div>
          <p class="mt-0.5 text-xs opacity-90">
            {{ maskGroupText(group.summary, group) }}
            <span v-if="group.last_verified_at" class="ml-1.5 num-tabular">（{{ formatDateTime(group.last_verified_at) }}）</span>
          </p>
        </div>
      </template>

      <!-- 状态 5：核对暂时受阻（verify_error）或多次失败需人工兜底（needs_attention） -->
      <template v-else>
        <TriangleAlert class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
        <div class="min-w-0 flex-1">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h3 class="font-semibold">
              {{ resolveAccountAlias(group.account_id, group.account_alias) }} ·
              {{ group.status === "needs_attention" ? "自动核对多次受阻，需人工核对" : "自动核对暂时受阻，等待自动重试" }}
            </h3>
            <button
              type="button"
              class="nexus-btn-secondary text-xs"
              :disabled="recheck.isPending.value && recheck.variables.value === group.account_id"
              @click="recheck.mutate(group.account_id)"
            >
              <RefreshCw class="h-3.5 w-3.5" :class="{ 'motion-safe:animate-spin': recheck.isPending.value && recheck.variables.value === group.account_id }" aria-hidden="true" />
              {{ recheck.isPending.value && recheck.variables.value === group.account_id ? "正在复核…" : "立即自动复核" }}
            </button>
          </div>
          <p v-if="group.verify_error" class="mt-1 text-xs">原因：{{ maskGroupText(group.verify_error, group) }}</p>
          <p class="mt-0.5 text-xs opacity-85">
            {{ maskGroupText(group.summary, group) }}
            <span v-if="group.last_verified_at" class="ml-1.5 num-tabular">· 上次核对 {{ formatDateTime(group.last_verified_at) }}</span>
            <span v-if="formatRetryCountdown(group.next_retry_at)" class="ml-1.5 num-tabular">· {{ formatRetryCountdown(group.next_retry_at) }}</span>
          </p>
          <!-- 仅在 needs_attention 态下保留官方外链与手工归档兜底 -->
          <div v-if="group.status === 'needs_attention'" class="mt-2 border-t border-current/15 pt-2">
            <ul v-if="group.items?.length" class="space-y-1 text-xs">
              <li
                v-for="(item, idx) in group.items"
                :key="item.notice_id || item.endpoint || idx"
                class="flex flex-wrap items-center justify-between gap-2 py-0.5"
              >
                <span class="min-w-0">
                  <code v-if="item.endpoint && !item.endpoint_is_label">{{ ui.privacyMask ? "端点已隐藏" : item.endpoint }}</code>
                  <span v-else>{{ maskCloudIdentifiers(item.endpoint || "未定位到实例端点") }}</span>
                  <span v-if="item.created_at" class="ml-1.5 opacity-80 num-tabular">· 登记于 {{ formatDateTime(item.created_at) }}</span>
                </span>
                <button
                  v-if="item.notice_id"
                  type="button"
                  class="nexus-btn-secondary text-xs"
                  :disabled="acknowledge.isPending.value"
                  @click="acknowledge.mutate(item.notice_id)"
                >
                  <Check aria-hidden="true" />
                  {{ acknowledge.isPending.value && acknowledge.variables.value === item.notice_id ? "正在归档…" : "手动归档" }}
                </button>
              </li>
            </ul>
            <a
              href="https://colab.research.google.com/"
              target="_blank"
              rel="noopener noreferrer"
              class="mt-2 inline-flex items-center gap-1 text-xs font-semibold underline underline-offset-2"
            >
              打开 Colab 核对会话 <ExternalLink class="h-3.5 w-3.5" aria-hidden="true" />
            </a>
          </div>
        </div>
      </template>
    </article>

    <!-- 若仍有仅来自账号官方库存观测且未被自动核对分组覆盖的冲突提示，继续透出 -->
    <section v-if="uncoveredPending?.length" class="inventory-warning" role="alert">
      <TriangleAlert class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
      <div class="min-w-0 flex-1">
        <h3 class="font-semibold">官方用量观测待同步核对</h3>
        <p v-for="item in uncoveredPending" :key="item.id" class="mt-1">
          <strong>{{ maskAccountAlias(item.alias, ui.privacyMask) }}</strong> · {{ item.inventory_warning }}
        </p>
      </div>
    </section>
  </div>

  <!-- 兼容回退视图：当调用方仅传入旧版 winners/accounts 而未传 verifications 时，保持既有契约 100% 兼容 -->
  <section v-else-if="!(verifications?.length) && (pending.length || winners?.length)" class="inventory-warning" role="alert">
    <TriangleAlert class="mt-0.5 h-4 w-4 shrink-0" aria-hidden="true" />
    <div class="min-w-0 flex-1">
      <h3 class="font-semibold">云端实例待核对</h3>
      <p v-for="item in pending" :key="item.id" class="mt-1">
        <strong>{{ maskAccountAlias(item.alias, ui.privacyMask) }}</strong> · {{ item.inventory_warning }}
      </p>
      <div v-if="winners?.length" class="mt-2">
        <p v-if="winners.some((w) => w.source_type === 'restart_peer_recheck' || w.source_type === 'restart_stop_recheck' || w.phase === 'restart_peer_recheck')">
          以下云端实例或创建请求尚未完成核对。系统将持续自动核对，手动关闭提示不会停止云端计费。
        </p>
        <p v-else>以下实例尚未完成登记核对。手动关闭提示不会停止云端计费。</p>
        <ul class="mt-1 space-y-1">
          <li v-for="(winner, idx) in winners" :key="winner.notice_id || winner.endpoint || idx" class="flex flex-wrap items-center justify-between gap-2 py-1">
            <span class="min-w-0">
              <strong
                v-if="winner.account_alias || (winner.account_id && accounts.find((a) => a.id === winner.account_id)?.alias)"
                class="mr-1"
              >{{ maskAccountAlias(winner.account_alias || accounts.find((a) => a.id === winner.account_id)?.alias || '', ui.privacyMask) }} ·</strong>
              {{
                winner.source_type === "restart_peer_recheck" || winner.source_type === "restart_stop_recheck" || winner.phase === "restart_peer_recheck"
                  ? "重启补查待核对"
                  : "未定位实例"
              }} ·
              <code v-if="winner.endpoint && !winner.endpoint_is_label">{{ ui.privacyMask ? "端点已隐藏" : winner.endpoint }}</code>
              <span v-else>{{ maskPrivacyText(winner.endpoint || "未定位到实例端点", ui.privacyMask) }}</span>
              <span v-if="winner.created_at" class="ml-1.5 text-xs opacity-85 num-tabular">· 登记于 {{ formatDateTime(winner.created_at) }}</span>
            </span>
            <button
              v-if="winner.notice_id"
              type="button"
              class="nexus-btn-secondary text-xs"
              :disabled="acknowledge.isPending.value"
              @click="acknowledge.mutate(winner.notice_id)"
            >
              <Check aria-hidden="true" />
              {{ acknowledge.isPending.value && acknowledge.variables.value === winner.notice_id ? "正在关闭…" : "已核对，关闭提示" }}
            </button>
          </li>
        </ul>
      </div>
    </div>
  </section>
</template>

<style scoped>
.verify-stack {
  display: flex;
  flex-direction: column;
  gap: .625rem;
}

.verify-card {
  display: flex;
  gap: .625rem;
  padding: .75rem 1rem;
  border-radius: .875rem;
  border: 1px solid transparent;
  font-size: .8125rem;
  line-height: 1.55;
  overflow-wrap: anywhere;
}

.verify-card--in_flight {
  border-color: rgb(148 163 184 / .38);
  background: rgb(148 163 184 / .09);
  color: #334155;
}
html.dark .verify-card--in_flight {
  border-color: rgb(148 163 184 / .28);
  background: rgb(148 163 184 / .12);
  color: #cbd5e1;
}

.verify-card--verifying {
  border-color: rgb(14 165 233 / .35);
  background: rgb(14 165 233 / .08);
  color: #075985;
}
html.dark .verify-card--verifying {
  border-color: rgb(56 189 248 / .32);
  background: rgb(14 165 233 / .12);
  color: #bae6fd;
}

.verify-card--found_running {
  border-color: rgb(239 68 68 / .45);
  background: rgb(239 68 68 / .08);
  color: #991b1b;
}
html.dark .verify-card--found_running {
  border-color: rgb(248 113 113 / .4);
  background: rgb(239 68 68 / .14);
  color: #fecaca;
}

.verify-card--resolved_clear,
.verify-card--resolved_adopted,
.verify-card--resolved_stopped {
  border-color: rgb(16 185 129 / .38);
  background: rgb(16 185 129 / .08);
  color: #065f46;
}
html.dark .verify-card--resolved_clear,
html.dark .verify-card--resolved_adopted,
html.dark .verify-card--resolved_stopped {
  border-color: rgb(52 211 153 / .35);
  background: rgb(16 185 129 / .14);
  color: #a7f3d0;
}

.verify-card--verify_error,
.verify-card--needs_attention {
  border-color: rgb(245 158 11 / .45);
  background: rgb(245 158 11 / .09);
  color: #92400e;
}
html.dark .verify-card--verify_error,
html.dark .verify-card--needs_attention {
  color: #fcdba2;
}

.verify-pill {
  display: inline-flex;
  align-items: center;
  padding: .0625rem .45rem;
  border-radius: 9999px;
  font-size: .75rem;
  font-weight: 500;
  background: rgb(15 23 42 / .08);
}
html.dark .verify-pill {
  background: rgb(255 255 255 / .12);
}

.verify-instance-row {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  justify-content: space-between;
  gap: .5rem;
  padding: .5rem .625rem;
  border-radius: .625rem;
  border: 1px solid rgb(239 68 68 / .25);
  background: rgb(255 255 255 / .55);
}
html.dark .verify-instance-row {
  border-color: rgb(248 113 113 / .25);
  background: rgb(15 23 42 / .45);
}

.verify-dismiss {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  padding: .25rem;
  border-radius: .375rem;
  opacity: .7;
  transition: opacity .15s ease;
}
.verify-dismiss:hover {
  opacity: 1;
}

.inventory-warning {
  display: flex;
  gap: .625rem;
  padding: .875rem 1rem;
  border: 1px solid rgb(245 158 11 / .4);
  border-radius: .875rem;
  background: rgb(245 158 11 / .08);
  color: #92400e;
  font-size: .8125rem;
  line-height: 1.6;
  overflow-wrap: anywhere;
}
html.dark .inventory-warning { color: #fcdba2; }
</style>
