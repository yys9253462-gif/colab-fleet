<script setup lang="ts">
// 高浮雕核心指标卡（顶部流对齐消错位、顶部微光装饰条、大号等宽数值与流光骨架加载态）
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

const TOP_ACCENT_MAP: Record<MetricTone, string> = {
  default: "from-slate-400/20 via-slate-400/10 to-transparent",
  sky: "from-sky-500/60 via-indigo-500/35 to-transparent",
  emerald: "from-emerald-500/60 via-teal-400/35 to-transparent",
  amber: "from-amber-500/60 via-orange-400/35 to-transparent",
  rose: "from-rose-500/60 via-pink-400/35 to-transparent",
  indigo: "from-indigo-500/60 via-sky-400/35 to-transparent"
};

const TREND_CLASS_MAP: Record<"up" | "down" | "neutral", string> = {
  up: "bg-emerald-500/12 text-emerald-700 dark:text-emerald-300",
  down: "bg-rose-500/12 text-rose-700 dark:text-rose-300",
  neutral: "bg-nexus-elevated text-nexus-muted"
};

const iconWrapClass = computed(() => ICON_BG_MAP[props.tone]);
const topAccentClass = computed(() => TOP_ACCENT_MAP[props.tone]);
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
    class="nexus-card-hover group relative flex w-full flex-col overflow-hidden p-5 text-left"
    :class="
      clickable
        ? 'cursor-pointer focus:outline-none focus-visible:ring-2 focus-visible:ring-sky-500/50'
        : ''
    "
    @click="handleClick"
  >
    <!-- 顶部极细色调微光装饰线 -->
    <span
      aria-hidden="true"
      class="pointer-events-none absolute inset-x-0 top-0 h-[2px] bg-gradient-to-r opacity-85"
      :class="topAccentClass"
    />

    <div class="flex items-start justify-between gap-3">
      <span class="text-xs font-medium text-nexus-muted">{{ label }}</span>
      <div
        v-if="$slots.icon"
        class="flex h-8 w-8 shrink-0 items-center justify-center rounded-xl transition-transform duration-200 group-hover:scale-105"
        :class="iconWrapClass"
      >
        <slot name="icon" />
      </div>
    </div>

    <div class="mt-3 flex min-h-[34px] items-center">
      <div v-if="loading" class="nexus-skeleton h-8 w-28" />
      <div v-else class="flex w-full flex-wrap items-baseline justify-between gap-x-2 gap-y-1">
        <div class="flex flex-wrap items-baseline gap-x-1.5 gap-y-0.5">
          <span class="font-mono text-[1.4rem] font-semibold leading-tight tracking-tight text-nexus-text tabular-nums sm:text-[1.75rem]">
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

    <div v-if="loading || subtitle || $slots.footer" class="mt-2.5 min-h-[18px]">
      <div v-if="loading" class="nexus-skeleton h-3.5 w-36" />
      <p v-else-if="subtitle" class="line-clamp-2 text-xs leading-relaxed text-nexus-muted" :title="subtitle">
        {{ subtitle }}
      </p>
      <slot name="footer" />
    </div>
  </component>
</template>
