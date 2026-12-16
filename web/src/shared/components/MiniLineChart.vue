<script setup lang="ts">
// 按容器宽度计算图上的点位，触屏与键盘共用同一组数据。
import { computed, onBeforeUnmount, onMounted, ref, watch } from "vue";

export interface ChartDataPoint {
  /** 横轴刻度标签（如 12-01） */
  label: string;
  /** 纵轴数值 */
  value: number;
  /** 可选附加中文明细说明 */
  detail?: string;
}

export type ChartTone = "sky" | "emerald" | "amber" | "rose" | "indigo";

const props = withDefaults(
  defineProps<{
    /** 趋势数据点列表 */
    data: ChartDataPoint[];
    /** 图表高度（像素） */
    height?: number;
    /** 主题主色调 */
    tone?: ChartTone;
    /** 图表形态：平滑折线面积图 或 峰值柱状图 */
    variant?: "line" | "bar";
    /** 数值单位后缀（如 单元、次） */
    unit?: string;
    /** 小数精度 */
    digits?: number;
    /** 是否绘制渐变面积填充 */
    showArea?: boolean;
    /** 是否绘制水平参考虚线与纵轴刻度 */
    showGrid?: boolean;
    /** 空数据时提示文案 */
    emptyText?: string;
    /** 全零序列提示文案 */
    zeroText?: string;
  }>(),
  {
    height: 176,
    tone: "sky",
    variant: "line",
    unit: "",
    digits: 2,
    showArea: true,
    showGrid: true,
    emptyText: "暂无趋势数据",
    zeroText: "所选窗口内零计费消耗 · 算力余额完好"
  }
);

const COLOR_MAP: Record<ChartTone, { start: string; end: string; fill: string; badge: string }> = {
  sky: {
    start: "var(--nexus-accent)",
    end: "var(--nexus-chart-end, #168cbf)",
    fill: "var(--nexus-accent)",
    badge: "text-nexus-accent"
  },
  emerald: {
    start: "#10b981",
    end: "#14b8a6",
    fill: "#10b981",
    badge: "text-emerald-600 dark:text-emerald-400"
  },
  amber: {
    start: "#f59e0b",
    end: "#ea580c",
    fill: "#f59e0b",
    badge: "text-amber-600 dark:text-amber-400"
  },
  rose: {
    start: "#f43f5e",
    end: "#ec4899",
    fill: "#f43f5e",
    badge: "text-rose-600 dark:text-rose-400"
  },
  indigo: {
    start: "#6366f1",
    end: "#3b82f6",
    fill: "#6366f1",
    badge: "text-indigo-600 dark:text-indigo-400"
  }
};

// 固定宽度的 viewBox 在手机上会连同文字一起缩小，且浮层会与曲线错位。
const plot = ref<HTMLElement | null>(null);
const viewWidth = ref(620);
let resizeObserver: ResizeObserver | undefined;
onMounted(() => {
  if (!plot.value || typeof ResizeObserver === "undefined") return;
  resizeObserver = new ResizeObserver(([entry]) => {
    if (entry.contentRect.width > 0) viewWidth.value = Math.round(entry.contentRect.width);
  });
  resizeObserver.observe(plot.value);
});
onBeforeUnmount(() => resizeObserver?.disconnect());

const PAD_L = 44;
const PAD_R = 24;
const PAD_TOP = 16;
const PAD_BOTTOM = 20;

const uid = Math.random().toString(36).slice(2, 9);
const areaGradId = `nx-area-grad-${uid}`;
const strokeGradId = `nx-stroke-grad-${uid}`;
const barGradId = `nx-bar-grad-${uid}`;
const peakBarGradId = `nx-peak-bar-grad-${uid}`;
const refundBarGradId = `nx-refund-bar-grad-${uid}`;

const hoveredIndex = ref<number | null>(null);
const lockedIndex = ref<number | null>(null);
watch(() => props.data.map(item => item.label).join("\u0000"), () => {
  hoveredIndex.value = null;
  lockedIndex.value = null;
});

const palette = computed(() => COLOR_MAP[props.tone]);
const viewHeight = computed(() => Math.max(112, props.height));

// 保留跨日结算冲回产生的负值原貌，绝不静默截零，避免图表读数与累计净耗失真矛盾。
const sanitizedPoints = computed(() =>
  props.data.map((item) => ({
    label: item.label,
    value: Number.isFinite(item.value) ? item.value : 0,
    detail: item.detail
  }))
);

const rawPeak = computed(() => {
  if (sanitizedPoints.value.length === 0) return 0;
  return Math.max(...sanitizedPoints.value.map((p) => p.value));
});

const rawMin = computed(() => {
  if (sanitizedPoints.value.length === 0) return 0;
  return Math.min(...sanitizedPoints.value.map((p) => p.value));
});

const hasNegative = computed(() => sanitizedPoints.value.some((p) => p.value < 0));

const allZero = computed(
  () => sanitizedPoints.value.length > 0 && sanitizedPoints.value.every((p) => p.value === 0)
);

const domainMax = computed(() => {
  if (allZero.value) return 1;
  if (rawPeak.value <= 0) return 0;
  return Math.ceil(rawPeak.value * 1.15 * 10) / 10;
});

const domainMin = computed(() => {
  if (!hasNegative.value || allZero.value) return 0;
  return Math.floor(rawMin.value * 1.15 * 10) / 10;
});

const domainSpan = computed(() => Math.max(0.01, domainMax.value - domainMin.value));

const peakIndex = computed(() => {
  if (rawPeak.value <= 0) return -1;
  return sanitizedPoints.value.findIndex((p) => p.value === rawPeak.value);
});

const plotWidth = computed(() => viewWidth.value - PAD_L - PAD_R);
const plotH = computed(() => viewHeight.value - PAD_TOP - PAD_BOTTOM);

function valueToY(value: number): number {
  const ratio = (value - domainMin.value) / domainSpan.value;
  return PAD_TOP + (1 - ratio) * plotH.value;
}

const zeroY = computed(() => (allZero.value ? PAD_TOP + plotH.value : valueToY(0)));

const coords = computed(() => {
  const pts = sanitizedPoints.value;
  const count = pts.length;
  if (count === 0) return [];
  const denom = Math.max(1, count - 1);
  return pts.map((pt, idx) => {
    const x =
      props.variant === "bar"
        ? PAD_L + ((idx + 0.5) / count) * plotWidth.value
        : count === 1
        ? PAD_L + plotWidth.value / 2
        : PAD_L + (idx / denom) * plotWidth.value;
    const y = allZero.value ? PAD_TOP + plotH.value : valueToY(pt.value);
    return { ...pt, x, y, index: idx };
  });
});

const barWidth = computed(() => {
  const count = Math.max(1, sanitizedPoints.value.length);
  const slot = plotWidth.value / count;
  return Math.min(34, slot * 0.66);
});

/**
 * Fritsch–Carlson 单调三次贝塞尔平滑插值（平滑柔和且严格保单调，绝不在零值处下探过冲）
 */
function buildMonotonePath(pts: Array<{ x: number; y: number }>, minY: number, maxY: number): string {
  const n = pts.length;
  if (n === 0) return "";
  if (n === 1) {
    const y = pts[0].y.toFixed(1);
    return `M ${PAD_L} ${y} L ${viewWidth.value - PAD_R} ${y}`;
  }
  if (n === 2) {
    return `M ${pts[0].x.toFixed(1)} ${pts[0].y.toFixed(1)} L ${pts[1].x.toFixed(1)} ${pts[1].y.toFixed(1)}`;
  }

  const dx: number[] = [];
  const slopes: number[] = [];
  for (let i = 0; i < n - 1; i++) {
    const d = Math.max(0.0001, pts[i + 1].x - pts[i].x);
    dx.push(d);
    slopes.push((pts[i + 1].y - pts[i].y) / d);
  }

  const m: number[] = new Array(n).fill(0);
  m[0] = slopes[0];
  m[n - 1] = slopes[n - 2];
  for (let i = 1; i < n - 1; i++) {
    if (slopes[i - 1] * slopes[i] <= 0) {
      m[i] = 0;
    } else {
      m[i] = (slopes[i - 1] + slopes[i]) / 2;
    }
  }

  for (let i = 0; i < n - 1; i++) {
    if (Math.abs(slopes[i]) < 1e-6) {
      m[i] = 0;
      m[i + 1] = 0;
    } else {
      const a = m[i] / slopes[i];
      const b = m[i + 1] / slopes[i];
      const h = Math.hypot(a, b);
      if (h > 3) {
        const t = 3 / h;
        m[i] = t * a * slopes[i];
        m[i + 1] = t * b * slopes[i];
      }
    }
  }

  const clampY = (val: number) => Math.max(minY, Math.min(maxY, val));
  let d = `M ${pts[0].x.toFixed(1)} ${pts[0].y.toFixed(1)}`;
  for (let i = 0; i < n - 1; i++) {
    const p0 = pts[i];
    const p1 = pts[i + 1];
    const seg = dx[i] / 3;
    const cp1x = p0.x + seg;
    const cp1y = clampY(p0.y + m[i] * seg);
    const cp2x = p1.x - seg;
    const cp2y = clampY(p1.y - m[i + 1] * seg);
    d += ` C ${cp1x.toFixed(1)} ${cp1y.toFixed(1)}, ${cp2x.toFixed(1)} ${cp2y.toFixed(1)}, ${p1.x.toFixed(1)} ${p1.y.toFixed(1)}`;
  }
  return d;
}

const linePath = computed(() => {
  const pts = coords.value;
  if (pts.length === 0) return "";
  return buildMonotonePath(pts, PAD_TOP, PAD_TOP + plotH.value);
});

const areaPath = computed(() => {
  const pts = coords.value;
  if (pts.length === 0) return "";
  const baselineY = zeroY.value.toFixed(1);
  if (pts.length === 1) {
    const y = pts[0].y.toFixed(1);
    return `M ${PAD_L} ${baselineY} L ${PAD_L} ${y} L ${viewWidth.value - PAD_R} ${y} L ${viewWidth.value - PAD_R} ${baselineY} Z`;
  }
  const first = pts[0];
  const last = pts[pts.length - 1];
  return `${linePath.value} L ${last.x.toFixed(1)} ${baselineY} L ${first.x.toFixed(1)} ${baselineY} Z`;
});

const yTicks = computed(() => {
  if (allZero.value) {
    return [
      {
        key: "zero",
        y: PAD_TOP + plotH.value,
        label: "0.0",
        isZero: true
      }
    ];
  }
  const absMax = Math.max(Math.abs(domainMax.value), Math.abs(domainMin.value));
  const fixedDigits = absMax >= 100 ? 0 : 1;
  const formatTick = (val: number) => (Math.abs(val) < 1e-9 ? 0 : val).toFixed(fixedDigits);

  if (!hasNegative.value) {
    return [0, 0.25, 0.5, 0.75, 1].map((ratio) => {
      const val = domainMax.value * ratio;
      return {
        key: `pos-${ratio}`,
        y: valueToY(val),
        label: formatTick(val),
        isZero: ratio === 0
      };
    });
  }

  const rawValues =
    domainMax.value > 0
      ? [domainMin.value, domainMin.value / 2, 0, domainMax.value / 2, domainMax.value]
      : [domainMin.value, domainMin.value * 0.75, domainMin.value * 0.5, domainMin.value * 0.25, 0];

  const ticks: Array<{ key: string; y: number; label: string; isZero: boolean }> = [];
  for (let i = 0; i < rawValues.length; i++) {
    const val = rawValues[i];
    const y = valueToY(val);
    const isZero = Math.abs(val) < 1e-9;
    // 跳过纵向距离过近的非零刻度，防止文字重叠；零基线刻度始终保留。
    if (!isZero && ticks.some((t) => Math.abs(t.y - y) < 12)) continue;
    ticks.push({
      key: `neg-${i}`,
      y,
      label: formatTick(val),
      isZero
    });
  }
  return ticks;
});

const activeIndex = computed(() => hoveredIndex.value ?? lockedIndex.value);

const activePoint = computed(() => {
  if (activeIndex.value === null) return null;
  return coords.value[activeIndex.value] ?? null;
});

// 在图内水平限制浮层位置，高点向下展开，低点向上展开。
const tooltipStyle = computed(() => {
  const pt = activePoint.value;
  if (!pt) return {};
  const above = pt.y > viewHeight.value / 2;
  return {
    left: `clamp(0px, ${pt.x}px - var(--tip-width) / 2, 100% - var(--tip-width))`,
    top: `${pt.y + (above ? -10 : 10)}px`,
    transform: above ? "translateY(-100%)" : "none"
  };
});

const xTicks = computed(() => {
  const pts = coords.value;
  const ticks = viewWidth.value < 300 ? 3 : 5;
  if (pts.length <= ticks) return pts;
  return Array.from({ length: ticks }, (_, i) => pts[Math.round(i * (pts.length - 1) / (ticks - 1))]);
});

const hitWidth = computed(() => {
  const slots = coords.value.length - (props.variant === "line" ? 1 : 0);
  return plotWidth.value / Math.max(1, slots);
});

function formatVal(val: number): string {
  const fixed = val.toFixed(Math.max(0, Math.min(4, props.digits)));
  return props.unit ? `${fixed} ${props.unit}` : fixed;
}

function handlePointClick(idx: number): void {
  lockedIndex.value = lockedIndex.value === idx ? null : idx;
}

function handleChartKeydown(ev: KeyboardEvent): void {
  const count = coords.value.length;
  if (count === 0 || allZero.value) return;
  if (ev.key === "Escape") {
    hoveredIndex.value = null;
    lockedIndex.value = null;
    return;
  }
  if (ev.key === "ArrowRight") {
    ev.preventDefault();
    const cur = activeIndex.value ?? -1;
    lockedIndex.value = (cur + 1) % count;
  } else if (ev.key === "ArrowLeft") {
    ev.preventDefault();
    const cur = activeIndex.value ?? count;
    lockedIndex.value = (cur - 1 + count) % count;
  }
}
</script>

<template>
  <div
    ref="plot"
    class="w-full select-none rounded-xl focus-visible:ring-2 focus-visible:ring-blue-500/70 focus-visible:ring-offset-2 focus-visible:ring-offset-nexus-surface"
    tabindex="0"
    role="region"
    aria-label="算力消耗趋势图，可使用左右方向键切换查看逐日数据"
    @keydown="handleChartKeydown"
  >
    <div
      v-if="sanitizedPoints.length === 0"
      class="flex items-center justify-center rounded-xl border border-nexus-border bg-nexus-elevated/45 text-xs text-nexus-muted"
      :style="{ height: `${viewHeight}px` }"
    >
      {{ emptyText }}
    </div>

    <div v-else class="space-y-1.5">
      <div class="flex min-h-5 flex-wrap items-center justify-between gap-x-3 gap-y-1 text-xs">
        <div v-if="allZero" class="truncate text-nexus-muted">
          近 {{ sanitizedPoints.length }} 个周期均无计费消耗
        </div>
        <div v-else-if="activePoint" class="flex min-w-0 items-center gap-2 truncate">
          <span class="font-mono text-nexus-muted num-tabular">{{ activePoint.label }}</span>
          <span
            v-if="activePoint.value < 0"
            class="shrink-0 rounded bg-emerald-500/15 px-1.5 py-[1px] text-[10px] font-semibold text-emerald-600 dark:text-emerald-400"
          >
            净冲回
          </span>
          <span
            class="font-mono font-semibold tabular-nums"
            :class="activePoint.value < 0 ? 'text-emerald-600 dark:text-emerald-400' : palette.badge"
          >
            {{ formatVal(activePoint.value) }}
          </span>
          <span v-if="activePoint.detail" class="hidden truncate text-nexus-muted sm:inline">
            · {{ activePoint.detail }}
          </span>
        </div>
        <div v-else class="truncate text-nexus-muted">
          悬停、点击或按 ←/→ 键查看逐日精确消耗
        </div>
        <div class="num-tabular flex flex-wrap items-center gap-2.5 text-nexus-secondary">
          <span v-if="variant === 'bar' && peakIndex >= 0" class="hidden items-center gap-1 sm:inline-flex">
            <span class="h-2 w-2 rounded-sm bg-amber-500" />
            峰值日
          </span>
          <span v-if="hasNegative" class="inline-flex items-center gap-1.5 font-medium text-emerald-600 dark:text-emerald-400">
            <i class="size-1.5 rounded-full bg-emerald-500" />
            净冲回 {{ formatVal(rawMin) }}
          </span>
          <span v-if="!hasNegative || rawPeak > 0" class="inline-flex items-center gap-1.5 font-medium"><i class="size-1.5 rounded-full" :style="{ background: palette.start }" />峰值 {{ formatVal(rawPeak) }}</span>
        </div>
      </div>

      <div class="relative" @mouseleave="hoveredIndex = null">
        <svg
          :viewBox="`0 0 ${viewWidth} ${viewHeight}`"
          class="w-full overflow-visible"
          :style="{ height: `${viewHeight}px` }"
          role="img"
          aria-label="算力趋势图"
        >
          <defs>
            <linearGradient :id="areaGradId" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" :stop-color="palette.fill" stop-opacity="0.2" />
              <stop offset="100%" :stop-color="palette.end" stop-opacity="0.02" />
            </linearGradient>
            <linearGradient :id="strokeGradId" x1="0" y1="0" x2="1" y2="0">
              <stop offset="0%" :stop-color="palette.start" />
              <stop offset="100%" :stop-color="palette.end" />
            </linearGradient>
            <linearGradient :id="barGradId" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" :stop-color="palette.start" stop-opacity="0.95" />
              <stop offset="100%" :stop-color="palette.end" stop-opacity="0.72" />
            </linearGradient>
            <linearGradient :id="peakBarGradId" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stop-color="#fbbf24" />
              <stop offset="100%" stop-color="#f59e0b" />
            </linearGradient>
            <linearGradient :id="refundBarGradId" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" stop-color="#10b981" stop-opacity="0.92" />
              <stop offset="100%" stop-color="#059669" stop-opacity="0.72" />
            </linearGradient>
          </defs>

          <g v-if="showGrid">
            <line
              v-for="tick in xTicks"
              :key="`grid-${tick.index}`"
              :x1="tick.x" :x2="tick.x"
              :y1="PAD_TOP" :y2="PAD_TOP + plotH"
              stroke="currentColor" stroke-opacity=".08" stroke-dasharray="3 4"
            />
            <g v-for="tk in yTicks" :key="tk.key">
              <line
                :x1="PAD_L"
                :x2="viewWidth - PAD_R"
                :y1="tk.y"
                :y2="tk.y"
                stroke="currentColor"
                :stroke-opacity="tk.isZero && hasNegative ? 0.34 : allZero ? 0.16 : 0.1"
                :stroke-dasharray="tk.isZero && hasNegative ? undefined : '3 4'"
                stroke-width="1"
              />
              <text
                :x="PAD_L - 8"
                :y="tk.y + 3.5"
                text-anchor="end"
                class="fill-nexus-muted font-mono text-[10px] num-tabular"
              >
                {{ tk.label }}
              </text>
            </g>
          </g>
          <line
            v-if="!showGrid && hasNegative && !allZero"
            :x1="PAD_L"
            :x2="viewWidth - PAD_R"
            :y1="zeroY"
            :y2="zeroY"
            stroke="currentColor"
            stroke-opacity="0.3"
            stroke-width="1"
          />

          <!-- 全零周期只画实际零点，避免给没有用量的日期虚构高度。 -->
          <g v-if="allZero" :fill="palette.start">
            <path v-if="variant === 'line'" :d="linePath" fill="none" :stroke="palette.start" stroke-opacity=".7" stroke-width="1.5" />
            <circle v-for="pt in coords" :key="pt.index" :cx="pt.x" :cy="pt.y" :r="hitWidth > 7 ? 2 : 1" />
          </g>
          <template v-else>
            <g v-if="variant === 'bar'">
              <!-- 悬停柱高亮竖向微光标尺 -->
              <line
                v-if="activePoint"
                :x1="activePoint.x"
                :x2="activePoint.x"
                :y1="PAD_TOP"
                :y2="PAD_TOP + plotH"
                :stroke="palette.start"
                stroke-opacity="0.32"
                stroke-dasharray="3 3"
                stroke-width="1"
              />
              <rect
                v-for="pt in coords"
                :key="pt.index"
                :x="pt.x - barWidth / 2"
                :y="pt.value > 0 ? pt.y : pt.value < 0 ? zeroY : Math.min(PAD_TOP + plotH - 2, zeroY - 1)"
                :width="barWidth"
                :height="pt.value > 0 ? Math.max(3, zeroY - pt.y) : pt.value < 0 ? Math.max(3, pt.y - zeroY) : 2"
                rx="4"
                :fill="pt.value < 0 ? `url(#${refundBarGradId})` : pt.index === peakIndex ? `url(#${peakBarGradId})` : `url(#${barGradId})`"
                :opacity="activeIndex === null || activeIndex === pt.index ? 1 : 0.42"
                class="transition-opacity duration-150"
              />
            </g>

            <template v-else>
              <path v-if="showArea" :d="areaPath" :fill="`url(#${areaGradId})`" />
              <path
                :d="linePath"
                fill="none"
                :stroke="`url(#${strokeGradId})`"
                stroke-width="2.4"
                stroke-linecap="round"
                stroke-linejoin="round"
              />

              <g v-if="hasNegative" aria-hidden="true" pointer-events="none">
                <circle
                  v-for="pt in coords.filter((item) => item.value < 0)"
                  :key="`neg-dot-${pt.index}`"
                  :cx="pt.x"
                  :cy="pt.y"
                  r="3.4"
                  fill="#10b981"
                  stroke="var(--nexus-card-bg)"
                  stroke-width="1.5"
                />
              </g>

              <g v-if="!activePoint && !allZero && coords.length" aria-hidden="true" pointer-events="none">
                <circle :cx="coords.at(-1)?.x" :cy="coords.at(-1)?.y" r="7" :fill="(coords.at(-1)?.value ?? 0) < 0 ? '#10b981' : palette.end" fill-opacity=".14" />
                <circle :cx="coords.at(-1)?.x" :cy="coords.at(-1)?.y" r="3.8" :fill="(coords.at(-1)?.value ?? 0) < 0 ? '#10b981' : palette.end" stroke="var(--nexus-card-bg)" stroke-width="1.6" />
              </g>
              <!-- 悬停/锁定十字微光辅助线与发光焦点环 -->
              <g v-if="activePoint">
                <line
                  :x1="activePoint.x"
                  :x2="activePoint.x"
                  :y1="PAD_TOP"
                  :y2="PAD_TOP + plotH"
                  :stroke="activePoint.value < 0 ? '#10b981' : palette.start"
                  stroke-opacity="0.45"
                  stroke-dasharray="3 3"
                  stroke-width="1"
                />
                <line
                  :x1="PAD_L"
                  :x2="viewWidth - PAD_R"
                  :y1="activePoint.y"
                  :y2="activePoint.y"
                  :stroke="activePoint.value < 0 ? '#10b981' : palette.end"
                  stroke-opacity="0.25"
                  stroke-dasharray="3 4"
                  stroke-width="1"
                />
                <circle :cx="activePoint.x" :cy="activePoint.y" r="9.5" :fill="activePoint.value < 0 ? '#10b981' : palette.fill" fill-opacity="0.22" />
                <circle
                  :cx="activePoint.x"
                  :cy="activePoint.y"
                  r="4.3"
                  :fill="activePoint.value < 0 ? '#10b981' : palette.start"
                  stroke="#ffffff"
                  stroke-width="2"
                />
              </g>
            </template>

            <!-- 隐形宽热区：支持悬停滑动与触屏轻点锁定 -->
            <g>
              <rect
                v-for="pt in coords"
                :key="`hit-${pt.index}`"
                :x="Math.max(PAD_L, pt.x - hitWidth / 2)"
                :y="PAD_TOP"
                :width="Math.min(viewWidth - PAD_R, pt.x + hitWidth / 2) - Math.max(PAD_L, pt.x - hitWidth / 2)"
                :height="plotH + 6"
                fill="transparent"
                class="cursor-crosshair"
                @mouseenter="hoveredIndex = pt.index"
                @click="handlePointClick(pt.index)"
              />
            </g>
          </template>
        </svg>

        <div
          v-if="allZero"
          class="pointer-events-none absolute inset-0 flex items-center justify-center pb-3 pl-5"
        >
          <div class="inline-flex items-center gap-2 rounded-lg bg-nexus-surface/95 px-3 py-2 text-xs text-nexus-secondary">
            <span class="h-2 w-2 shrink-0 rounded-full bg-teal-500" />
            <span>{{ zeroText }}</span>
          </div>
        </div>

        <div
          v-if="!allZero && activePoint"
          class="chart-tooltip pointer-events-none absolute z-20 rounded-lg border border-nexus-border-strong bg-nexus-surface px-3 py-2 text-xs shadow-glass"
          :style="tooltipStyle"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="font-mono text-[10px] text-nexus-muted num-tabular">{{ activePoint.label }}</span>
            <span
              v-if="activePoint.value < 0"
              class="rounded-md bg-emerald-500/15 px-1.5 py-[2px] text-[9px] font-semibold text-emerald-600 dark:text-emerald-300"
            >
              净冲回
            </span>
            <span
              v-else-if="activePoint.index === peakIndex"
              class="rounded-md bg-amber-500/15 px-1.5 py-[2px] text-[9px] font-semibold text-amber-600 dark:text-amber-300"
            >
              峰值日
            </span>
          </div>
          <div
            class="mt-0.5 font-mono text-xs font-semibold tabular-nums"
            :class="activePoint.value < 0 ? 'text-emerald-600 dark:text-emerald-400' : palette.badge"
          >
            {{ formatVal(activePoint.value) }}
          </div>
          <div v-if="activePoint.detail" class="mt-0.5 truncate text-[10px] text-nexus-muted">
            {{ activePoint.detail }}
          </div>
        </div>
      </div>

      <div class="num-tabular relative h-5 text-xs text-nexus-muted">
        <span
          v-for="tick in xTicks"
          :key="tick.index"
          class="absolute -translate-x-1/2 whitespace-nowrap"
          :style="{ left: `${tick.x}px` }"
        >{{ tick.label }}</span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.chart-tooltip {
  --tip-width: min(100%, 12rem * var(--nexus-font-scale));
  width: var(--tip-width);
}
</style>
