<script setup lang="ts">
import { computed, nextTick, onMounted, ref, watch } from "vue";
import { useMutation, useQueryClient } from "@tanstack/vue-query";
import { useRoute } from "vue-router";
import { ArrowUpCircle, CalendarClock, ChevronDown, ExternalLink, Monitor, RefreshCw, Tag } from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import { panelUpdateQuery, updateEndpoint, type PanelUpdateStatus } from "@/shared/api/panelUpdates";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useAuthStore } from "@/shared/stores/authStore";
import { formatDateTime } from "@/shared/utils/format";
import { safeHref } from "@/shared/utils/safeUrl";
import { panelInstallKey, usePanelUpdates } from "./usePanelUpdates";

const queryKey = panelUpdateQuery.queryKey;
const client = useQueryClient();
const auth = useAuthStore();
const route = useRoute();
const section = ref<HTMLElement | null>(null);
const confirmTag = ref("");
const {
  query, status, activeInstall, verifyingRequest, verifyTargetTag, verifyUnconfirmed, checking, checkError, waiting,
  checkNow: requestCheck, startInstallVerification, stopInstallVerification
} = usePanelUpdates();

// 仅将无响应(0)与反代网关断连(502/504)视为面板重启断连；服务端明确返回的 500/503 携带真实业务原因须直接展示。
function isUpdateDisconnectError(error: unknown): boolean {
  return error instanceof ApiError && (error.status === 0 || error.status === 502 || error.status === 504);
}
function focusUpdate() {
  void nextTick(() => {
    if (route.hash !== "#software-updates") return;
    section.value?.focus({ preventScroll: true });
    section.value?.scrollIntoView({ block: "start" });
  });
}
watch(() => route.hash, focusUpdate, { flush: "post" });
onMounted(() => {
  focusUpdate();
  if (query.isStale.value && !query.isFetching.value && !checking.value) void query.refetch();
});
const install = useMutation({
  mutationKey: panelInstallKey,
  mutationFn: async (tag: string) => {
    // 发起安装前取消早先在途轮询，防止旧轮询响应覆盖安装结果或提前熄灭断连复核态。
    await client.cancelQueries({ queryKey });
    return apiFetch<PanelUpdateStatus>(updateEndpoint + "/install", { method: "POST", body: { tag } });
  },
  onSuccess: async (result) => {
    stopInstallVerification(true);
    await client.cancelQueries({ queryKey });
    client.setQueryData(queryKey, result);
  },
  onError: async (error, tag) => {
    // 仅在网络无响应或网关断连(0/502/504)时进入断连复核；后端明确返回的 500/503 直接展示原始错误原因。
    if (isUpdateDisconnectError(error)) {
      await client.cancelQueries({ queryKey });
      startInstallVerification(tag);
    } else {
      stopInstallVerification(true);
    }
    await query.refetch();
  },
  onSettled: () => { confirmTag.value = ""; }
});
const canInstall = computed(() =>
  status.value?.comparison === "available" && !!status.value.latest && status.value.install_supported &&
  !checkError.value && !query.isError.value && !checking.value && !waiting.value && !install.isPending.value
);
const releases = computed(() => {
  if (status.value?.releases?.length) return status.value.releases;
  return status.value?.latest ? [status.value.latest] : [];
});
const badge = computed(() => {
  if (waiting.value) return { label: "更新进行中", tone: "info" } as const;
  if (checking.value) return { label: "检查中", tone: "info" } as const;
  if (checkError.value || query.isError.value) return { label: "检查受阻", tone: "warning" } as const;
  switch (status.value?.comparison) {
    case "available": return { label: "有新版本", tone: "accent" } as const;
    case "current": return { label: "已是最新版", tone: "success" } as const;
    case "ahead": return { label: "当前版本较新", tone: "neutral" } as const;
    default: return { label: status.value?.latest ? "无法比较当前版本" : "待检查", tone: "neutral" } as const;
  }
});
const installError = computed(() => {
  const error = install.error.value;
  if (isUpdateDisconnectError(error)) {
    if (!waiting.value && !query.isError.value && verifyUnconfirmed.value) {
      const target = verifyTargetTag.value ? `版本 ${verifyTargetTag.value} 的` : "";
      return `连接曾中断。服务目前没有记录到${target}安装任务，可重新检查版本后再试。`;
    }
    return "";
  }
  return error?.message;
});
function checkNow() {
  stopInstallVerification(true);
  install.reset();
  requestCheck();
}
function openInstall() {
  if (canInstall.value) confirmTag.value = status.value?.latest?.tag || "";
}
function confirmInstall() {
  if (!canInstall.value || confirmTag.value !== status.value?.latest?.tag) {
    confirmTag.value = "";
    return;
  }
  stopInstallVerification(true);
  install.mutate(confirmTag.value);
}
function reloadPanel() {
  window.location.reload();
}
</script>

<template>
  <section id="software-updates" ref="section" tabindex="-1" class="nexus-card update-panel min-w-0 space-y-4 p-4 text-xs sm:p-5" aria-labelledby="software-update-title">
    <div class="panel-heading flex flex-wrap items-center justify-between gap-3">
      <div class="setting-title">
        <span class="setting-mark update"><ArrowUpCircle aria-hidden="true" /></span>
        <h3 id="software-update-title" class="text-sm font-semibold text-nexus-text">软件更新</h3>
        <StatusBadge :label="badge.label" :tone="badge.tone" size="xs" />
      </div>
      <div class="flex flex-wrap gap-2">
        <button type="button" class="nexus-btn-secondary" :disabled="checking || waiting || install.isPending.value"
          @click="checkNow">
          <RefreshCw class="h-3.5 w-3.5" :class="{ 'animate-spin': checking }" />
          {{ checking ? "正在检查" : "检查更新" }}
        </button>
        <button v-if="status?.comparison === 'available' && status.install_supported" type="button"
          class="nexus-btn-primary" :disabled="!canInstall" @click="openInstall">
          更新到 {{ status.latest?.tag }}
        </button>
      </div>
    </div>

    <dl class="version-readings">
      <div><dt><Monitor aria-hidden="true" />当前版本</dt><dd>{{ status?.current_version || auth.version || "读取中" }}</dd></div>
      <div><dt><Tag aria-hidden="true" />最新稳定版</dt><dd>{{ status?.latest?.tag || "待获取" }}</dd></div>
      <div><dt><CalendarClock aria-hidden="true" />上次成功检查</dt><dd>{{ status?.checked_at ? formatDateTime(status.checked_at) : "暂无记录" }}</dd></div>
    </dl>
    <p class="text-nexus-muted">后台每 6 小时自动检查一次，安装更新需由管理员确认。</p>

    <QueryErrorBanner v-if="query.isError.value && !waiting" title="读取更新状态失败" :message="query.error.value?.message"
      :retrying="query.isFetching.value" @retry="query.refetch()" />
    <p v-if="checkError" role="alert" class="break-words rounded-lg border border-amber-500/20 bg-amber-500/10 px-3 py-2.5 text-amber-800 dark:text-amber-200">
      检查新版本失败。{{ checkError }}<span v-if="status?.latest"> 当前显示上次成功检查的结果。</span>
    </p>
    <div v-if="waiting || status?.install_message || installError" aria-live="polite"
      class="space-y-1.5 break-words rounded-xl border border-nexus-border px-3 py-2.5 text-nexus-text">
      <p v-if="verifyingRequest || (activeInstall && query.isError.value)">正在等待面板重新连接，页面会自动检查安装结果。</p>
      <p v-else-if="status?.install_message">{{ status.install_message }}</p>
      <p v-else-if="activeInstall">正在更新到 {{ status?.install_tag }}，请稍候。</p>
      <p v-if="installError" role="alert" class="text-rose-700 dark:text-rose-300">{{ installError }}</p>
      <button v-if="status?.install_state === 'succeeded' && auth.version !== status.current_version"
        type="button" class="nexus-btn-secondary" @click="reloadPanel">刷新面板</button>
    </div>
    <p v-if="status && !status.install_supported && status.install_hint" class="whitespace-pre-line break-words text-nexus-muted">
      {{ status.install_hint }}
    </p>

    <div class="release-notes space-y-2 border-t border-nexus-border pt-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <h4 class="font-semibold text-nexus-text">更新说明</h4>
        <a v-if="safeHref(status?.releases_url)" :href="safeHref(status?.releases_url)" target="_blank" rel="noopener noreferrer"
          class="inline-flex items-center gap-1 text-blue-600 hover:underline dark:text-blue-400">全部发行记录 <ExternalLink class="h-3 w-3" /></a>
      </div>
      <details v-for="(release, i) in releases" :key="release.tag" :open="i === 0 && status?.comparison === 'available'"
        class="min-w-0 rounded-xl border border-nexus-border px-3.5 py-3 transition-colors hover:border-nexus-border-strong">
        <summary>
          <span class="release-tag">{{ release.tag }}</span>
          <span v-if="release.title && release.title !== release.tag">{{ release.title }}</span>
          <time v-if="release.published_at" :datetime="release.published_at">{{ formatDateTime(release.published_at).slice(0, 10) }}</time>
          <ChevronDown aria-hidden="true" />
        </summary>
        <p class="mt-3 max-h-64 overflow-y-auto whitespace-pre-wrap break-words leading-relaxed text-nexus-text" tabindex="0">{{ release.notes || "此版本未填写更新说明。" }}</p>
        <a v-if="safeHref(release.url)" :href="safeHref(release.url)" target="_blank" rel="noopener noreferrer"
          class="mt-2 inline-flex items-center gap-1 text-blue-600 hover:underline dark:text-blue-400">在 GitHub 查看此版本 <ExternalLink class="h-3 w-3" /></a>
      </details>
      <p v-if="!releases.length" class="text-nexus-muted">获取稳定版本后将在这里显示更新内容。</p>
    </div>

    <ConfirmActionModal :open="!!confirmTag" title="安装版本更新" tone="warning"
      :description="`将面板从 ${status?.current_version} 更新到 ${confirmTag}。安装期间面板会短暂重启，页面会自动重新连接。`"
      :confirm-label="`确认更新到 ${confirmTag}`" :loading="install.isPending.value"
      @update:open="open => { if (!open) confirmTag = '' }" @confirm="confirmInstall" />
  </section>
</template>
