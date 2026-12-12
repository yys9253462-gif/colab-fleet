<script setup lang="ts">
// 单卡显存、算力负载与核心温度三合一实时遥测进度条（亮暗双色适配，支持一键刷新）
import { computed } from "vue";
import { Cpu, RefreshCw, Thermometer } from "lucide-vue-next";
import { calcPercent, formatVramPair } from "@/shared/utils/format";

const props = withDefaults(
  defineProps<{
    /** 已用显存（GB） */
    vramUsedGb?: number | null;
    /** 显存总量（GB） */
    vramTotalGb?: number | null;
    /** 后端直接下发的显存百分比（缺省则按已用/总量自动计算） */
    vramPercent?: number | null;
    /** 显卡核心算力利用率（0 ~ 100） */
    gpuUtilPercent?: number | null;
    /** 显卡核心温度（摄氏度） */
    temperatureC?: number | null;
    /** 数据来源标签（如「实时遥测」或「节点快照」） */
    sourceLabel?: string;
    /** 是否实时遥测数据源（控制标签高亮色调） */
    live?: boolean;
    /** 是否展示右侧刷新负载按钮 */
    showRefresh?: boolean;
    /** 是否正在刷新遥测 */
    refreshing?: boolean;
    /** 紧凑模式（用于窄卡或移动端列表） */
    compact?: boolean;
  }>(),
  {
    vramUsedGb: null,
    vramTotalGb: null,
    vramPercent: null,
    gpuUtilPercent: null,
    temperatureC: null,
    sourceLabel: "",
    live: true,
    showRefresh: false,
    refreshing: false,
    compact: false
  }
);

const emit = defineEmits<{
  (e: "refresh"): void;
}>();

const resolvedVramPct = computed(() => {
  if (
    props.vramPercent !== null &&
    props.vramPercent !== undefined &&
    Number.isFinite(props.vramPercent)
  ) {
    return Math.max(0, Math.min(100, props.vramPercent));
  }
  return calcPercent(props.vramUsedGb, props.vramTotalGb);
});

const hasVramData = computed(
  () =>
    (props.vramTotalGb !== null &&
      props.vramTotalGb !== undefined &&
      Number.isFinite(props.vramTotalGb) &&
      props.vramTotalGb > 0) ||
    (props.vramPercent !== null &&
      props.vramPercent !== undefined &&
      Number.isFinite(props.vramPercent))
);

const vramText = computed(() => formatVramPair(props.vramUsedGb, props.vramTotalGb));

// 三色水位渐变分级：<75% 翠绿健康、75%~90% 琥珀紧凑、>=90% 玫红高水位
const vramTone = computed(() => {
  const pct = resolvedVramPct.value;
  if (pct >= 90) {
    return {
      bar: "bg-gradient-to-r from-rose-500 to-pink-500 shadow-[0_0_8px_rgba(244,63,94,0.45)]",
      text: "text-rose-600 dark:text-rose-400"
    };
  }
  if (pct >= 75) {
    return {
      bar: "bg-gradient-to-r from-amber-500 to-orange-400 shadow-[0_0_8px_rgba(245,158,11,0.4)]",
      text: "text-amber-600 dark:text-amber-400"
    };
  }
  return {
    bar: "bg-gradient-to-r from-emerald-500 to-teal-400 shadow-[0_0_8px_rgba(16,185,129,0.35)]",
    text: "text-emerald-600 dark:text-emerald-400"
  };
});

const hasUtil = computed(
  () =>
    props.gpuUtilPercent !== null &&
    props.gpuUtilPercent !== undefined &&
    Number.isFinite(props.gpuUtilPercent)
);

const roundedUtil = computed(() =>
  hasUtil.value ? Math.max(0, Math.min(100, Math.round(props.gpuUtilPercent as number))) : 0
);

const hasTemp = computed(
  () =>
    props.temperatureC !== null &&
    props.temperatureC !== undefined &&
    Number.isFinite(props.temperatureC)
);

const roundedTemp = computed(() =>
  hasTemp.value ? Math.round(props.temperatureC as number) : 0
);

const tempToneClass = computed(() => {
  if (roundedTemp.value >= 80) return "text-rose-600 dark:text-rose-400";
  if (roundedTemp.value >= 65) return "text-amber-600 dark:text-amber-400";
  return "text-nexus-text";
});
</script>

<template>
  <div
    data-testid="gpu-telemetry-bar"
    class="telemetry flex min-w-0 max-w-full flex-wrap items-center justify-between gap-x-3 gap-y-2 overflow-hidden rounded-xl bg-nexus-elevated/75 text-xs"
    :class="compact ? 'px-3 py-2' : 'px-3.5 py-2.5'"
  >
    <!-- 左侧：显存水位、算力负载与温度指标 -->
    <div class="flex min-w-0 flex-1 flex-wrap items-center gap-x-3 gap-y-1.5">
      <!-- 显存进度条 -->
      <div class="flex items-center gap-1.5">
        <Cpu class="h-3.5 w-3.5 shrink-0 text-sky-600 dark:text-sky-400" />
        <span class="shrink-0 text-nexus-muted">显存</span>
        <span
          class="shrink-0 nexus-display font-semibold tabular-nums"
          :class="hasVramData ? vramTone.text : 'text-nexus-muted'"
        >
          {{ hasVramData ? `${Math.round(resolvedVramPct)}%` : "--" }}
        </span>
        <div
          class="h-2 shrink-0 overflow-hidden rounded-full bg-slate-200/90 dark:bg-slate-800"
          :class="compact ? 'w-14 sm:w-20' : 'w-20 sm:w-24'"
          role="progressbar"
          :aria-valuenow="Math.round(resolvedVramPct)"
          aria-valuemin="0"
          aria-valuemax="100"
          aria-label="显存占用率"
        >
          <div
            class="h-full rounded-full transition-all duration-300"
            :class="vramTone.bar"
            :style="{ width: `${hasVramData ? resolvedVramPct : 0}%` }"
          />
        </div>
        <span v-if="vramText !== '--'" class="shrink-0 nexus-display text-[11px] text-nexus-muted tabular-nums">
          {{ vramText }}
        </span>
      </div>

      <!-- 算力核心利用率 -->
      <div v-if="hasUtil" class="flex shrink-0 items-center gap-1.5">
        <span class="relative flex h-2 w-2 shrink-0">
          <span
            v-if="roundedUtil > 0"
            class="absolute inline-flex h-full w-full animate-ping rounded-full bg-sky-400 opacity-75"
          />
          <span
            class="relative inline-flex h-2 w-2 rounded-full"
            :class="roundedUtil > 0 ? 'bg-sky-500' : 'bg-slate-400'"
          />
        </span>
        <span class="text-nexus-muted">{{ compact ? "负载" : "算力负载" }}</span>
        <span
          class="nexus-display font-semibold tabular-nums"
          :class="roundedUtil > 0 ? 'text-sky-600 dark:text-sky-400' : 'text-nexus-text'"
        >
          {{ roundedUtil }}%
        </span>
        <span v-if="roundedUtil === 0 && !compact" class="text-[11px] text-nexus-muted">待命</span>
      </div>

      <!-- 显卡核心温度 -->
      <div v-if="hasTemp" class="flex items-center gap-1">
        <Thermometer class="h-3.5 w-3.5 shrink-0 text-nexus-muted" />
        <span class="nexus-display font-medium tabular-nums" :class="tempToneClass">
          {{ roundedTemp }}°C
        </span>
      </div>
    </div>

    <!-- 右侧：数据源微标与刷新按钮 -->
    <div v-if="sourceLabel || showRefresh" class="flex max-w-full shrink-0 flex-wrap items-center gap-1.5">
      <span
        v-if="sourceLabel"
        class="max-w-full truncate rounded-full border px-2 py-0.5 text-[10px] font-medium"
        :class="
          live
            ? 'border-emerald-500/30 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
            : 'border-nexus-border bg-nexus-surface text-nexus-muted'
        "
      >
        {{ sourceLabel }}
      </span>
      <button
        v-if="showRefresh"
        type="button"
        :disabled="refreshing"
        class="inline-flex min-h-11 items-center gap-1 rounded-lg border sm:min-h-7 border-nexus-border bg-nexus-surface px-2 py-1 text-[11px] font-medium text-nexus-muted transition hover:border-sky-500/40 hover:text-nexus-text disabled:cursor-not-allowed disabled:opacity-50"
        @click="emit('refresh')"
      >
        <RefreshCw class="h-3 w-3 shrink-0" :class="refreshing ? 'animate-spin' : ''" />
        {{ refreshing ? "刷新中" : "刷新负载" }}
      </button>
    </div>
  </div>
</template>

<style scoped>
.telemetry { box-shadow: inset 0 0 0 1px rgb(var(--nexus-border-rgb) / .05); }
.telemetry .nexus-display { font-size: var(--nexus-label-size); }
.telemetry [role="progressbar"] { height: 7px; }
.telemetry [role="progressbar"] > div {
  mask-image: repeating-linear-gradient(90deg, black 0 7px, rgb(0 0 0 / .4) 7px 8px);
}
</style>
