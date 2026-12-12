<script setup lang="ts">
// 统一指标名称、数据、趋势及说明的排版
import { computed } from "vue";
import { TrendingDown, TrendingUp } from "lucide-vue-next";

export type MetricTone = "default" | "sky" | "emerald" | "amber" | "rose" | "indigo";

const props = withDefaults(
  defineProps<{
    /** 指标名称 */
    label: string;
    /** 核心数值文案 */
    value: string | number;
    /** 可选后缀单位（如 CU、GB、%） */
    unit?: string;
    /** 底部补充说明文案 */
    subtitle?: string;
    /** 可选趋势变化文案（如 +12.4%、-3.2%） */
    trend?: string;
    /** 趋势方向（正向、负向或中性） */
    trendDirection?: "up" | "down" | "neutral";
    /** 图标与点缀色调 */
    tone?: MetricTone;
    /** 骨架屏加载态 */
    loading?: boolean;
    /** 是否支持点击交互 */
    clickable?: boolean;
  }>(),
  {
    unit: "",
    subtitle: "",
    trend: "",
    trendDirection: "neutral",
    tone: "default",
    loading: false,
    clickable: false
  }
);

const emit = defineEmits<{
  (e: "click"): void;
}>();

const ICON_BG_MAP: Record<MetricTone, string> = {
  default: "bg-nexus-elevated text-nexus-muted",
  sky: "bg-sky-500/12 text-sky-600 dark:text-sky-400",
  emerald: "bg-emerald-500/12 text-emerald-600 dark:text-emerald-400",
  amber: "bg-amber-500/12 text-amber-600 dark:text-amber-400",
  rose: "bg-rose-500/12 text-rose-600 dark:text-rose-400",
  indigo: "bg-indigo-500/12 text-indigo-600 dark:text-indigo-400"
};

const TREND_CLASS_MAP: Record<"up" | "down" | "neutral", string> = {
  up: "bg-emerald-500/12 text-emerald-700 dark:text-emerald-300",
  down: "bg-rose-500/12 text-rose-700 dark:text-rose-300",
  neutral: "bg-nexus-elevated text-nexus-muted"
};

const iconWrapClass = computed(() => ICON_BG_MAP[props.tone]);
const trendClass = computed(() => TREND_CLASS_MAP[props.trendDirection]);

function handleClick(): void {
  if (props.clickable) {
    emit("click");
  }
}
</script>

<template>
  <component
    :is="clickable ? 'button' : 'div'"
    :type="clickable ? 'button' : undefined"
    class="metric-card nexus-card-hover group relative flex w-full min-w-0 flex-col overflow-hidden p-3.5 text-left sm:p-5"
    :class="
      clickable
        ? 'cursor-pointer focus:outline-none focus-visible:ring-2 focus-visible:ring-sky-500/50'
        : ''
    "
    @click="handleClick"
  >
    <div class="metric-caption flex items-center justify-between gap-1 sm:min-h-7 sm:gap-2">
      <span class="text-xs font-medium text-nexus-secondary">{{ label }}</span>
      <div
        v-if="$slots.icon"
        class="metric-mark flex size-6 shrink-0 items-center justify-center rounded-lg sm:size-8 sm:rounded-[10px] [&>svg]:size-[15px] sm:[&>svg]:size-[17px]"
        :class="iconWrapClass"
      >
        <slot name="icon" />
      </div>
    </div>

    <div class="metric-amount mt-1.5 flex min-h-[29px] min-w-0 items-center sm:min-h-[34px]">
      <div v-if="loading" class="nexus-skeleton h-8 w-28" />
      <div v-else class="flex w-full flex-wrap items-baseline justify-between gap-x-2 gap-y-1">
        <div class="flex min-w-0 flex-wrap items-baseline gap-x-1.5 gap-y-0.5">
          <span class="nexus-display break-words text-[1.5rem] font-semibold leading-tight text-nexus-text tabular-nums sm:text-[2rem]">
            {{ value }}
          </span>
          <span v-if="unit" class="shrink-0 whitespace-nowrap text-[11px] font-medium text-nexus-muted sm:text-xs">
            {{ unit }}
          </span>
        </div>
        <span
          v-if="trend"
          class="inline-flex shrink-0 items-center gap-0.5 whitespace-nowrap rounded-full px-2 py-0.5 text-[11px] font-medium tabular-nums"
          :class="trendClass"
        >
          <TrendingUp v-if="trendDirection === 'up'" class="h-3 w-3 shrink-0" />
          <TrendingDown v-else-if="trendDirection === 'down'" class="h-3 w-3 shrink-0" />
          {{ trend }}
        </span>
      </div>
    </div>

    <div v-if="loading || subtitle || $slots.footer" class="metric-detail mt-1.5 min-h-[18px]">
      <div v-if="loading" class="nexus-skeleton h-3.5 w-36" />
      <p v-else-if="subtitle" class="text-balance text-[11px] leading-relaxed text-nexus-muted sm:line-clamp-2 sm:text-xs" :title="subtitle">
        {{ subtitle }}
      </p>
      <slot name="footer" />
    </div>
  </component>
</template>
