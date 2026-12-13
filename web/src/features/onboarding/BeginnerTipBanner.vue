<script setup lang="ts">
// 极简单行折叠微提示条（默认收起零噪音，按 tipKey 记忆本地展开状态，点击才展示详细要点）
import { computed, ref, watch } from "vue";
import {
  AlertTriangle,
  ArrowRight,
  ChevronDown,
  ChevronUp,
  Lightbulb,
  ShieldCheck
} from "lucide-vue-next";

const STORAGE_PREFIX = "nexus_v2_tip_collapsed_";

const props = withDefaults(
  defineProps<{
    /** 本地持久化折叠状态的唯一键名 */
    tipKey: string;
    /** 单行主标题 */
    title: string;
    /** 折叠态单行短摘 */
    summary?: string;
    /** 展开后的要点列表 */
    tips?: string[];
    /** 可选右侧快捷行动按钮文案 */
    actionLabel?: string;
    /** 首次访问是否默认折叠 */
    defaultCollapsed?: boolean;
    /** 视觉语义色调 */
    tone?: "info" | "warning" | "success";
  }>(),
  {
    summary: "",
    tips: () => [],
    actionLabel: "",
    defaultCollapsed: true,
    tone: "info"
  }
);

const emit = defineEmits<{
  (e: "action"): void;
}>();

function readCollapsed(key: string, fallback: boolean): boolean {
  try {
    const saved = localStorage.getItem(`${STORAGE_PREFIX}${key}`);
    if (saved === "1") return true;
    if (saved === "0") return false;
  } catch {
    // 忽略无痕模式存储受限
  }
  return fallback;
}

const collapsed = ref<boolean>(readCollapsed(props.tipKey, props.defaultCollapsed));

watch(
  () => [props.tipKey, props.defaultCollapsed] as const,
  ([key, def]) => {
    collapsed.value = readCollapsed(key, def);
  }
);

function toggleCollapsed(): void {
  collapsed.value = !collapsed.value;
  try {
    localStorage.setItem(`${STORAGE_PREFIX}${props.tipKey}`, collapsed.value ? "1" : "0");
  } catch {
    // 忽略存储受限
  }
}

const toneMeta = computed(() => {
  if (props.tone === "warning") {
    return {
      bar: "bg-amber-500/75 dark:bg-amber-400/75",
      icon: "text-amber-600 dark:text-amber-400",
      dot: "bg-amber-500/80"
    };
  }
  if (props.tone === "success") {
    return {
      bar: "bg-emerald-500/75 dark:bg-emerald-400/75",
      icon: "text-emerald-600 dark:text-emerald-400",
      dot: "bg-emerald-500/80"
    };
  }
  return {
    bar: "bg-sky-500/75 dark:bg-sky-400/75",
    icon: "text-sky-600 dark:text-sky-400",
    dot: "bg-sky-500/80"
  };
});

const hasDetails = computed(() => props.tips.length > 0 || Boolean(props.summary));
</script>

<template>
  <aside
    :aria-label="`操作提示：${title}`"
    class="tip-banner relative overflow-hidden rounded-xl border border-nexus-border bg-nexus-card/85 px-3.5 py-2 backdrop-blur-sm transition-colors duration-200 dark:shadow-[inset_0_1px_0_rgba(255,255,255,0.05)]"
  >
    <span
      aria-hidden="true"
      class="pointer-events-none absolute inset-y-2 left-0 w-0.5 rounded-r-full"
      :class="toneMeta.bar"
    />

    <div class="tip-heading flex items-center justify-between gap-2.5 pl-1">
      <button
        type="button"
        :aria-expanded="!collapsed"
        class="flex min-w-0 flex-1 items-center gap-2 text-left"
        @click="toggleCollapsed"
      >
        <AlertTriangle v-if="tone === 'warning'" class="h-3.5 w-3.5 shrink-0" :class="toneMeta.icon" />
        <ShieldCheck v-else-if="tone === 'success'" class="h-3.5 w-3.5 shrink-0" :class="toneMeta.icon" />
        <Lightbulb v-else class="h-3.5 w-3.5 shrink-0" :class="toneMeta.icon" />
        <span class="tip-title min-w-0 text-xs font-semibold text-nexus-text">{{ title }}</span>
        <span
          v-if="collapsed && summary"
          class="hidden min-w-0 truncate text-xs text-nexus-muted sm:inline"
        >
          · {{ summary }}
        </span>
      </button>

      <div class="tip-actions flex shrink-0 items-center gap-1.5">
        <button
          v-if="actionLabel"
          type="button"
          class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-nexus-text transition hover:border-nexus-border-strong hover:bg-nexus-elevated hover:text-nexus-accent"
          @click="emit('action')"
        >
          <span>{{ actionLabel }}</span>
          <ArrowRight class="h-3 w-3" />
        </button>
        <button
          v-if="hasDetails"
          type="button"
          class="inline-flex items-center gap-0.5 rounded-lg px-2 py-1 text-[11px] font-medium text-nexus-muted transition hover:bg-nexus-elevated hover:text-nexus-text"
          :aria-label="collapsed ? '展开详细说明' : '收起详细说明'"
          @click="toggleCollapsed"
        >
          <span>{{ collapsed ? "详情" : "收起" }}</span>
          <ChevronDown v-if="collapsed" class="h-3 w-3" />
          <ChevronUp v-else class="h-3 w-3" />
        </button>
      </div>
    </div>

    <div v-if="!collapsed && hasDetails" class="mt-2 border-t border-nexus-border/70 pl-6 pr-1 pt-2">
      <p v-if="summary" class="mb-1.5 text-xs leading-relaxed text-nexus-secondary">
        {{ summary }}
      </p>
      <ul v-if="tips.length > 0" class="space-y-1">
        <li
          v-for="(tip, idx) in tips"
          :key="idx"
          class="flex items-start gap-2 text-xs leading-relaxed text-nexus-muted"
        >
          <span
            aria-hidden="true"
            class="mt-1.5 h-1 w-1 shrink-0 rounded-full"
            :class="toneMeta.dot"
          />
          <span>{{ tip }}</span>
        </li>
      </ul>
    </div>
  </aside>
</template>

<style scoped>
.tip-banner { container: tip / inline-size; overflow-wrap: anywhere; }
.tip-title { text-wrap: pretty; }
.tip-heading > button { min-height: 1.875rem; }
.tip-heading > button:enabled:hover .tip-title { color: var(--nexus-accent); }
.tip-actions button { min-height: 1.875rem; }
@container tip (max-width: 32rem) {
  .tip-actions:has(button + button) { flex-wrap: wrap; flex-shrink: 1; }
  .tip-heading:has(.tip-actions > button + button) { align-items: start; flex-wrap: wrap; }
  .tip-heading:has(.tip-actions > button + button) > button { flex-basis: 100%; }
  .tip-actions:has(button + button) { margin-left: auto; }
  .tip-heading > button, .tip-actions button { min-height: 2.5rem; }
  .tip-heading { gap: .375rem; }
}
@container tip (min-width: 32.01rem) {
  .tip-heading .tip-title { flex: none; max-width: 100%; }
}
</style>
