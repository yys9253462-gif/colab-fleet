<script setup lang="ts">
import { computed, nextTick } from "vue";
import { useRouter } from "vue-router";
import { ArrowUpCircle, RefreshCw } from "lucide-vue-next";
import { usePanelUpdates } from "@/features/settings/usePanelUpdates";
import { useUiStore } from "@/shared/stores/uiStore";
import { formatDateTime } from "@/shared/utils/format";

defineProps<{ collapsed?: boolean }>();
const router = useRouter();
const updatePage = { path: "/settings", hash: "#software-updates" };
const ui = useUiStore();
const { status, checking, checkError, waiting, stale, available, checkNow } = usePanelUpdates();
const tag = computed(() => status.value?.latest?.tag);
const label = computed(() => {
  if (stale.value) return tag.value ? "上次查到" : "检查失败";
  return "最新";
});
const detail = computed(() => {
  const time = status.value?.checked_at;
  return [
    tag.value ? `${label.value} ${tag.value}` : "暂无版本信息",
    stale.value ? checkError.value || "读取版本失败" : "",
    time ? `上次检查成功于 ${formatDateTime(time)}` : "",
    "查看软件更新"
  ].filter(Boolean).join(" · ");
});

async function viewUpdates() {
  ui.mobileNavOpen = false;
  await router.push(updatePage);
  await nextTick();
  const section = document.getElementById("software-updates");
  section?.focus({ preventScroll: true });
  section?.scrollIntoView({ block: "start" });
}
</script>

<template>
  <div class="update-row flex min-w-0 items-center gap-1.5 text-xs" :class="collapsed ? 'justify-center' : 'justify-between'">
    <a
      v-if="!collapsed"
      :href="router.resolve(updatePage).href"
      :title="detail"
      :aria-label="detail"
      class="flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5 rounded-md py-1 pl-1.5 leading-tight transition hover:text-sky-200"
      :class="stale ? 'text-amber-300' : available ? 'text-sky-300' : 'text-nexus-secondary'"
      @click.prevent="viewUpdates"
    >
      <span class="inline-flex items-center gap-1">
        <ArrowUpCircle v-if="available" aria-hidden="true" class="size-3.5 shrink-0" />
        {{ label }}
      </span>
      <span v-if="tag || !stale" class="max-w-full break-all font-mono text-[11px] font-medium" aria-live="polite">{{ tag || "待获取" }}</span>
    </a>
    <button
      type="button"
      aria-label="检查更新"
      :aria-busy="checking"
      :disabled="checking || waiting"
      :title="waiting ? '正在更新面板' : collapsed ? '检查更新 · ' + detail : '检查 GitHub 最新正式版'"
      class="relative inline-flex shrink-0 items-center justify-center gap-1.5 rounded-lg font-medium transition disabled:cursor-wait disabled:opacity-70"
      :class="collapsed
        ? 'size-8 text-nexus-muted hover:bg-nexus-elevated hover:text-nexus-text'
        : 'min-h-11 border border-nexus-border bg-nexus-elevated/70 px-2 text-nexus-secondary hover:border-sky-400/50 hover:text-sky-200 lg:min-h-8'"
      @click="checkNow"
    >
      <RefreshCw aria-hidden="true" class="size-3.5" :class="{ 'motion-safe:animate-spin': checking }" />
      <span v-if="!collapsed">{{ waiting ? "更新中" : checking ? "检查中" : "检查更新" }}</span>
      <span v-else-if="available" class="absolute right-1 top-1 size-1.5 rounded-full bg-sky-300" />
    </button>
  </div>
</template>

<style scoped>
.update-row:has(a) { padding-top: 6px; margin-top: 4px; border-top: 1px solid var(--nexus-border); }
.update-row button:hover:not(:disabled) { background: rgb(72 132 245 / .22); }
</style>
