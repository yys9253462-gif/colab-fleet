<script setup lang="ts">
import { computed, onMounted, ref, watch } from "vue";
import { useMutation, useQuery, useQueryClient } from "@tanstack/vue-query";
import { useRoute } from "vue-router";
import { ArrowUpCircle, ExternalLink, RefreshCw } from "lucide-vue-next";
import { ApiError, apiFetch } from "@/shared/api/client";
import { panelUpdateQuery, updateEndpoint, type PanelUpdateStatus } from "@/shared/api/panelUpdates";
import ConfirmActionModal from "@/shared/components/ConfirmActionModal.vue";
import QueryErrorBanner from "@/shared/components/QueryErrorBanner.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";
import { useAuthStore } from "@/shared/stores/authStore";
import { formatDateTime } from "@/shared/utils/format";
import { safeHref } from "@/shared/utils/safeUrl";

const queryKey = panelUpdateQuery.queryKey;
const client = useQueryClient();
const auth = useAuthStore();
const route = useRoute();
const section = ref<HTMLElement | null>(null);
onMounted(() => {
  if (route.hash === "#software-updates") section.value?.focus();
});
const confirmTag = ref("");
const verifyingRequest = ref(false);

function installing(state?: string) {
  return state === "queued" || state === "running";
}

const query = useQuery({
  ...panelUpdateQuery,
  refetchInterval: ({ state }) =>
    verifyingRequest.value || installing(state.data?.install_state) || state.data?.checking ? 2_500 : 60_000
});
const status = query.data;
watch(query.dataUpdatedAt, () => { verifyingRequest.value = false; });
const activeInstall = computed(() => installing(status.value?.install_state));
const check = useMutation({
  mutationFn: () => apiFetch<PanelUpdateStatus>(updateEndpoint + "/check", { method: "POST" }),
  onSuccess: async (result) => {
    await client.cancelQueries({ queryKey });
    client.setQueryData(queryKey, result);
  }
});
const install = useMutation({
  mutationFn: (tag: string) => apiFetch<PanelUpdateStatus>(updateEndpoint + "/install", { method: "POST", body: { tag } }),
  onSuccess: async (result) => {
    await client.cancelQueries({ queryKey });
    client.setQueryData(queryKey, result);
  },
  onError: async (error) => {
    // 服务可能在响应抵达浏览器前重启。只重读状态，避免重复提交安装。
    verifyingRequest.value = error instanceof ApiError && (error.status === 0 || error.status >= 500);
    await query.refetch();
  },
  onSettled: () => { confirmTag.value = ""; }
});
const checking = computed(() => check.isPending.value || status.value?.checking);
const waiting = computed(() => activeInstall.value || verifyingRequest.value);
const canInstall = computed(() =>
  status.value?.comparison === "available" && !!status.value.latest && status.value.install_supported &&
  !status.value.check_error && !query.isError.value && !checking.value && !waiting.value && !install.isPending.value
);
const releases = computed(() => {
  if (status.value?.releases?.length) return status.value.releases;
  return status.value?.latest ? [status.value.latest] : [];
});
const badge = computed(() => {
  if (waiting.value) return { label: "更新进行中", tone: "info" } as const;
  if (checking.value) return { label: "检查中", tone: "info" } as const;
  if (status.value?.check_error || query.isError.value) return { label: "检查受阻", tone: "warning" } as const;
  switch (status.value?.comparison) {
    case "available": return { label: "有新版本", tone: "accent" } as const;
    case "current": return { label: "已是最新版", tone: "success" } as const;
    case "ahead": return { label: "当前版本较新", tone: "neutral" } as const;
    default: return { label: status.value?.latest ? "无法比较当前版本" : "待检查", tone: "neutral" } as const;
  }
});
const checkError = computed(() => check.error.value?.message || status.value?.check_error);
const installError = computed(() => {
  const error = install.error.value;
  if (error instanceof ApiError && (error.status === 0 || error.status >= 500)) {
    if (!waiting.value && !query.isError.value && status.value?.install_state === "idle") {
      return "连接曾中断。服务目前没有记录到安装任务，可重新检查版本后再试。";
    }
    return "";
  }
  return error?.message;
});
function checkNow() {
  install.reset();
  check.mutate();
}
function openInstall() {
  if (canInstall.value) confirmTag.value = status.value?.latest?.tag || "";
}
function confirmInstall() {
  if (!canInstall.value || confirmTag.value !== status.value?.latest?.tag) {
    confirmTag.value = "";
    return;
  }
  verifyingRequest.value = false;
  install.mutate(confirmTag.value);
}
function reloadPanel() {
  window.location.reload();
}
</script>

<template>
  <section id="software-updates" ref="section" tabindex="-1" class="nexus-card min-w-0 scroll-mt-16 space-y-4 p-4 text-xs sm:p-5" aria-labelledby="software-update-title">
    <div class="flex flex-wrap items-center justify-between gap-3">
      <div class="flex min-w-0 items-center gap-2">
        <ArrowUpCircle class="h-4 w-4 shrink-0 text-blue-600 dark:text-blue-400" />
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

    <dl class="grid grid-cols-2 gap-3 rounded-[10px] bg-nexus-elevated/60 px-4 py-3.5 sm:grid-cols-3">
      <div><dt class="text-nexus-muted">当前版本</dt><dd class="nexus-display mt-1.5 break-all text-sm font-semibold text-nexus-text">{{ status?.current_version || auth.version || "读取中" }}</dd></div>
      <div><dt class="text-nexus-muted">最新稳定版</dt><dd class="nexus-display mt-1.5 break-all text-sm font-semibold text-nexus-text">{{ status?.latest?.tag || "待获取" }}</dd></div>
      <div class="col-span-2 sm:col-span-1"><dt class="text-nexus-muted">上次成功检查</dt><dd class="mt-1.5 text-sm text-nexus-text">{{ status?.checked_at ? formatDateTime(status.checked_at) : "暂无记录" }}</dd></div>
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

    <div class="space-y-2 border-t border-nexus-border pt-3">
      <div class="flex flex-wrap items-center justify-between gap-2">
        <h4 class="font-semibold text-nexus-text">更新说明</h4>
        <a v-if="safeHref(status?.releases_url)" :href="safeHref(status?.releases_url)" target="_blank" rel="noopener noreferrer"
          class="inline-flex items-center gap-1 text-blue-600 hover:underline dark:text-blue-400">全部发行记录 <ExternalLink class="h-3 w-3" /></a>
      </div>
      <details v-for="(release, i) in releases" :key="release.tag" :open="i === 0 && status?.comparison === 'available'"
        class="min-w-0 rounded-xl border border-nexus-border px-3 py-2.5">
        <summary class="cursor-pointer break-words text-nexus-text">
          <span class="font-semibold">{{ release.tag }}</span>
          <span v-if="release.title && release.title !== release.tag" class="ml-2">{{ release.title }}</span>
          <time v-if="release.published_at" :datetime="release.published_at" class="ml-2 text-nexus-muted">{{ formatDateTime(release.published_at).slice(0, 10) }}</time>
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
