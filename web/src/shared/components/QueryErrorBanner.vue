<script setup lang="ts">
// 轻量接口首拉失败重试横幅（在弱网/离线/服务短暂不可达时清晰反馈并提供一键重试，避免假装零数据空库）
import { AlertCircle, RefreshCw } from "lucide-vue-next";

withDefaults(
  defineProps<{
    /** 错误标题 */
    title?: string;
    /** 详细可读中文原因 */
    message?: string;
    /** 重试中状态 */
    retrying?: boolean;
  }>(),
  {
    title: "数据加载暂时失败",
    message: "网络连接波动或后端服务正在重启，请点击右侧按钮重新拉取。",
    retrying: false
  }
);

const emit = defineEmits<{
  (e: "retry"): void;
}>();
</script>

<template>
  <div
    role="alert"
    class="query-error flex flex-wrap items-center justify-between gap-3 rounded-2xl border border-rose-500/25 bg-rose-500/5 px-4 py-3.5 text-xs text-rose-700 dark:text-rose-200"
  >
    <div class="error-copy flex min-w-0 items-start gap-2.5">
      <span class="grid size-8 shrink-0 place-items-center rounded-xl bg-rose-500/10">
        <AlertCircle class="h-4 w-4" aria-hidden="true" />
      </span>
      <div class="min-w-0 space-y-0.5">
        <div class="font-semibold text-nexus-text">{{ title }}</div>
        <p class="leading-relaxed">
          {{ message || "请检查网络连通性后重试" }}
        </p>
      </div>
    </div>
    <button
      type="button"
      :disabled="retrying"
      class="inline-flex shrink-0 items-center min-h-11 gap-1.5 rounded-lg border border-rose-500/25 sm:min-h-9 bg-nexus-surface px-3 py-1.5 text-xs font-medium text-rose-600 transition hover:bg-rose-500/15 disabled:opacity-50 dark:text-rose-300"
      @click="emit('retry')"
    >
      <RefreshCw class="h-3.5 w-3.5" :class="retrying ? 'animate-spin' : ''" />
      {{ retrying ? "重试中..." : "立即重试" }}
    </button>
  </div>
</template>

<style scoped>
.error-copy { flex: 1 1 16rem; overflow-wrap: anywhere; }
.query-error button { color: inherit; }
@media (max-width: 28rem) {
  .query-error { padding: .75rem; gap: .5rem; }
  .query-error button { width: 100%; justify-content: center; }
}
</style>
