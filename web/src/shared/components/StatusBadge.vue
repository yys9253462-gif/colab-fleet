<script setup lang="ts">
// 通用语义状态徽章（支持亮暗双色对比度、呼吸指示灯与多种紧凑尺寸）
import { computed } from "vue";

export type StatusTone =
  | "success"
  | "info"
  | "warning"
  | "danger"
  | "neutral"
  | "accent";

const props = withDefaults(
  defineProps<{
    /** 徽章主文本（亦可经默认插槽自定义） */
    label?: string;
    /** 语义色调 */
    tone?: StatusTone;
    /** 尺寸规格 */
    size?: "xs" | "sm" | "md";
    /** 是否显示前置圆点指示灯 */
    dot?: boolean;
    /** 指示灯是否启用脉冲呼吸动效 */
    pulse?: boolean;
  }>(),
  {
    label: "",
    tone: "neutral",
    size: "sm",
    dot: false,
    pulse: false
  }
);

const TONE_CLASS_MAP: Record<StatusTone, string> = {
  success:
    "border-emerald-500/20 bg-emerald-500/10 text-emerald-800 dark:border-emerald-400/30 dark:bg-emerald-500/15 dark:text-emerald-300",
  info:
    "border-sky-500/20 bg-sky-500/10 text-sky-800 dark:border-sky-400/30 dark:bg-sky-500/15 dark:text-sky-300",
  warning:
    "border-amber-500/20 bg-amber-500/10 text-amber-800 dark:border-amber-400/30 dark:bg-amber-500/15 dark:text-amber-300",
  danger:
    "border-rose-500/20 bg-rose-500/10 text-rose-800 dark:border-rose-400/30 dark:bg-rose-500/15 dark:text-rose-300",
  neutral:
    "border-nexus-border bg-nexus-elevated/85 text-nexus-muted dark:text-slate-300",
  accent:
    "border-indigo-500/20 bg-blue-500/10 text-blue-800 dark:border-indigo-400/30 dark:bg-indigo-500/15 dark:text-indigo-300"
};

const DOT_CLASS_MAP: Record<StatusTone, string> = {
  success: "bg-emerald-500 dark:bg-emerald-400",
  info: "bg-sky-500 dark:bg-sky-400",
  warning: "bg-amber-500 dark:bg-amber-400",
  danger: "bg-rose-500 dark:bg-rose-400",
  neutral: "bg-slate-400 dark:bg-slate-400",
  accent: "bg-indigo-500 dark:bg-indigo-400"
};

const SIZE_CLASS_MAP: Record<"xs" | "sm" | "md", string> = {
  xs: "px-2 py-0.5 text-[10px] gap-1",
  sm: "px-2.5 py-0.5 text-[11px] gap-1.5",
  md: "px-3 py-1 text-xs gap-1.5"
};

const badgeClass = computed(
  () => `${TONE_CLASS_MAP[props.tone]} ${SIZE_CLASS_MAP[props.size]}`
);
const dotClass = computed(() => DOT_CLASS_MAP[props.tone]);
</script>

<template>
  <span
    class="status-badge inline-flex max-w-full shrink-0 items-center whitespace-nowrap rounded-full border font-medium leading-tight transition-colors"
    :class="badgeClass"
  >
    <span v-if="dot" class="relative flex h-1.5 w-1.5 shrink-0">
      <span
        v-if="pulse"
        class="absolute inline-flex h-full w-full animate-ping rounded-full opacity-75"
        :class="dotClass"
      />
      <span class="relative inline-flex h-1.5 w-1.5 rounded-full" :class="dotClass" />
    </span>
    <slot name="icon" />
    <slot>{{ label }}</slot>
  </span>
</template>

<style scoped>
.status-badge {
  font-variant-numeric: tabular-nums;
  border-radius: .525rem;
  font-weight: 550;
  box-shadow: inset 0 1px 0 var(--nexus-card-highlight);
}
.status-badge > span.relative { margin-inline-end: .1rem; }
</style>
