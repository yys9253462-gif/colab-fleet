<script setup lang="ts">
// 零依赖高阶 SVG 趋势图组件（单调防过冲平滑曲线、全零友好徽章、智能防裁切磨砂跟随气泡、触屏点击与键盘左右切日）
import { computed, ref } from "vue";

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
    start: "#0ea5e9",
    end: "#6366f1",
    fill: "#38bdf8",
    badge: "text-sky-600 dark:text-sky-400"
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

const VIEW_W = 620;
const PAD_L = 44;
const PAD_R = 14;
const PAD_TOP = 16;
const PAD_BOTTOM = 20;

const uid = Math.random().toString(36).slice(2, 9);
const areaGradId = `nx-area-grad-${uid}`;
const strokeGradId = `nx-stroke-grad-${uid}`;
const barGradId = `nx-bar-grad-${uid}`;
const peakBarGradId = `nx-peak-bar-grad-${uid}`;

const hoveredIndex = ref<number | null>(null);
const lockedIndex = ref<number | null>(null);

const palette = computed(() => COLOR_MAP[props.tone]);
const viewHeight = computed(() => Math.max(112, props.height));

const sanitizedPoints = computed(() =>
  props.data.map((item) => ({
    label: item.label,
    value: Number.isFinite(item.value) ? Math.max(0, item.value) : 0,
    detail: item.detail
  }))
);

const rawPeak = computed(() => {
  if (sanitizedPoints.value.length === 0) return 0;
  return Math.max(...sanitizedPoints.value.map((p) => p.value));
});

const allZero = computed(() => sanitizedPoints.value.length > 0 && rawPeak.value <= 0);

const maxVal = computed(() => {
  if (rawPeak.value <= 0) return 1;
  return Math.ceil(rawPeak.value * 1.15 * 10) / 10;
});

const peakIndex = computed(() => {
  if (rawPeak.value <= 0) return -1;
  return sanitizedPoints.value.findIndex((p) => p.value === rawPeak.value);
});

const plotW = VIEW_W - PAD_L - PAD_R;
const plotH = computed(() => viewHeight.value - PAD_TOP - PAD_BOTTOM);

const coords = computed(() => {
  const pts = sanitizedPoints.value;
  const count = pts.length;
  if (count === 0) return [];
  const denom = Math.max(1, count - 1);
  return pts.map((pt, idx) => {
    const x =
      props.variant === "bar"
        ? PAD_L + ((idx + 0.5) / count) * plotW
        : count === 1
        ? PAD_L + plotW / 2
        : PAD_L + (idx / denom) * plotW;
    const ratio = allZero.value ? 0 : pt.value / maxVal.value;
    const y = PAD_TOP + (1 - ratio) * plotH.value;
    return { ...pt, x, y, index: idx };
  });
});

const barWidth = computed(() => {
  const count = Math.max(1, sanitizedPoints.value.length);
  const slot = plotW / count;
  return Math.max(6, Math.min(34, slot * 0.66));
});

/**
 * Fritsch–Carlson 单调三次贝塞尔平滑插值（平滑柔和且严格保单调，绝不在零值处下探过冲）
 */
function buildMonotonePath(pts: Array<{ x: number; y: number }>, minY: number, maxY: number): string {
  const n = pts.length;
  if (n === 0) return "";
  if (n === 1) {
    const y = pts[0].y.toFixed(1);
    return `M ${PAD_L} ${y} L ${VIEW_W - PAD_R} ${y}`;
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
  const baselineY = (PAD_TOP + plotH.value).toFixed(1);
  if (pts.length === 1) {
    const y = pts[0].y.toFixed(1);
    return `M ${PAD_L} ${baselineY} L ${PAD_L} ${y} L ${VIEW_W - PAD_R} ${y} L ${VIEW_W - PAD_R} ${baselineY} Z`;
  }
  const first = pts[0];
  const last = pts[pts.length - 1];
  return `${linePath.value} L ${last.x.toFixed(1)} ${baselineY} L ${first.x.toFixed(1)} ${baselineY} Z`;
});

const yTicks = computed(() => {
  if (allZero.value) {
    return [
      {
        ratio: 0,
        y: PAD_TOP + plotH.value,
        label: "0.0"
      }
    ];
  }
  return [0, 0.25, 0.5, 0.75, 1].map((ratio) => ({
    ratio,
    y: PAD_TOP + plotH.value * (1 - ratio),
    label: (maxVal.value * ratio).toFixed(maxVal.value >= 100 ? 0 : 1)
  }));
});

const activeIndex = computed(() => hoveredIndex.value ?? lockedIndex.value);

const activePoint = computed(() => {
  if (activeIndex.value === null) return null;
  return coords.value[activeIndex.value] ?? null;
});

// 跟随浮层定位（自动避让左右边界，绝不被容器裁切）
const tooltipStyle = computed<Record<string, string>>(() => {
  const pt = activePoint.value;
  if (!pt) {
    const empty: Record<string, string> = {};
    return empty;
  }
  const xPct = (pt.x / VIEW_W) * 100;
  const yPct = Math.max(8, ((pt.y - 10) / viewHeight.value) * 100);
  let translateX = "-50%";
  if (xPct < 18) translateX = "-10%";
  else if (xPct > 82) translateX = "-90%";
  return {
    left: `${xPct.toFixed(2)}%`,
    top: `${Math.min(62, yPct).toFixed(2)}%`,
    transform: `translate(${translateX}, -100%)`
  };
});

// 30/90 天窗口自适应 5 个均匀 X 轴日期刻度
const xTickLabels = computed(() => {
  const pts = sanitizedPoints.value;
  const count = pts.length;
  if (count === 0) return [];
  if (count <= 5) return pts.map((p) => p.label);
  const picks = [0, 0.25, 0.5, 0.75, 1].map((r) => Math.round((count - 1) * r));
  const uniqueIdx = Array.from(new Set(picks));
  return uniqueIdx.map((i) => pts[i].label);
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
      <!-- 顶部简洁汇总条（常驻防跳动，具体明细以点位跟随毛砂浮层呈现） -->
      <div class="flex h-5 items-center justify-between gap-2 text-[11px]">
        <div v-if="allZero" class="truncate text-nexus-muted">
          近 {{ sanitizedPoints.length }} 个周期均无计费消耗
        </div>
        <div v-else-if="activePoint" class="flex min-w-0 items-center gap-2 truncate">
          <span class="font-mono text-nexus-muted num-tabular">{{ activePoint.label }}</span>
          <span class="font-mono font-semibold tabular-nums" :class="palette.badge">
            {{ formatVal(activePoint.value) }}
          </span>
          <span v-if="activePoint.detail" class="hidden truncate text-nexus-muted sm:inline">
            · {{ activePoint.detail }}
          </span>
        </div>
        <div v-else class="truncate text-nexus-muted">
          悬停、点击或按 ←/→ 键查看逐日精确消耗
        </div>
        <div class="flex shrink-0 items-center gap-2.5 font-mono text-[10px] text-nexus-muted tabular-nums">
          <span v-if="variant === 'bar' && peakIndex >= 0" class="hidden items-center gap-1 sm:inline-flex">
            <span class="h-2 w-2 rounded-sm bg-amber-500" />
            峰值日
          </span>
          <span>峰值 {{ formatVal(rawPeak) }}</span>
        </div>
      </div>

      <!-- 相对定位绘图容器（支撑点位智能跟随悬浮气泡 Tooltip 与全零优雅徽章） -->
      <div class="relative" @mouseleave="hoveredIndex = null">
        <svg
          :viewBox="`0 0 ${VIEW_W} ${viewHeight}`"
          class="w-full overflow-visible"
          :style="{ height: `${viewHeight}px` }"
          role="img"
          aria-label="算力趋势图"
        >
          <defs>
            <linearGradient :id="areaGradId" x1="0" y1="0" x2="0" y2="1">
              <stop offset="0%" :stop-color="palette.fill" stop-opacity="0.32" />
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
          </defs>

          <!-- 水平参考虚线与纵轴等宽刻度（全零态仅留简洁 0.0 基线，绝不画假小数刻度） -->
          <g v-if="showGrid">
            <g v-for="tk in yTicks" :key="tk.ratio">
              <line
                :x1="PAD_L"
                :x2="VIEW_W - PAD_R"
                :y1="tk.y"
                :y2="tk.y"
                stroke="currentColor"
                :stroke-opacity="allZero ? 0.16 : 0.1"
                stroke-dasharray="3 4"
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

          <!-- 非全零时渲染真实柱状图或单调平滑折线面积图 -->
          <template v-if="!allZero">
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
                :y="pt.value > 0 ? pt.y : PAD_TOP + plotH - 2"
                :width="barWidth"
                :height="pt.value > 0 ? Math.max(3, PAD_TOP + plotH - pt.y) : 2"
                rx="4"
                :fill="pt.index === peakIndex ? `url(#${peakBarGradId})` : `url(#${barGradId})`"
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

              <!-- 悬停/锁定十字微光辅助线与发光焦点环 -->
              <g v-if="activePoint">
                <line
                  :x1="activePoint.x"
                  :x2="activePoint.x"
                  :y1="PAD_TOP"
                  :y2="PAD_TOP + plotH"
                  :stroke="palette.start"
                  stroke-opacity="0.45"
                  stroke-dasharray="3 3"
                  stroke-width="1"
                />
                <line
                  :x1="PAD_L"
                  :x2="VIEW_W - PAD_R"
                  :y1="activePoint.y"
                  :y2="activePoint.y"
                  :stroke="palette.end"
                  stroke-opacity="0.25"
                  stroke-dasharray="3 4"
                  stroke-width="1"
                />
                <circle :cx="activePoint.x" :cy="activePoint.y" r="9.5" :fill="palette.fill" fill-opacity="0.22" />
                <circle
                  :cx="activePoint.x"
                  :cy="activePoint.y"
                  r="4.3"
                  :fill="palette.start"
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
                :x="pt.x - Math.max(8, plotW / Math.max(2, coords.length * 2))"
                :y="PAD_TOP"
                :width="Math.max(16, plotW / Math.max(1, coords.length))"
                :height="plotH + 6"
                fill="transparent"
                class="cursor-crosshair"
                @mouseenter="hoveredIndex = pt.index"
                @click="handlePointClick(pt.index)"
              />
            </g>
          </template>
        </svg>

        <!-- 全零周期居中高奢零耗微光徽章 -->
        <div
          v-if="allZero"
          class="pointer-events-none absolute inset-0 flex items-center justify-center pb-3 pl-8"
        >
          <div class="inline-flex items-center gap-2 rounded-full border border-nexus-border bg-nexus-surface/90 px-3.5 py-1.5 text-xs text-nexus-muted shadow-card backdrop-blur-md">
            <span class="h-2 w-2 rounded-full bg-emerald-500/80" />
            <span>{{ zeroText }}</span>
          </div>
        </div>

        <!-- 智能跟随磨砂浮动气泡 Tooltip（防边缘裁切，附带峰值微标） -->
        <div
          v-if="!allZero && activePoint"
          class="pointer-events-none absolute z-20 min-w-[138px] max-w-[230px] rounded-xl border border-nexus-border-strong bg-nexus-surface/95 px-3 py-2 text-[11px] shadow-glass backdrop-blur-xl transition-all duration-100"
          :style="tooltipStyle"
        >
          <div class="flex items-center justify-between gap-2">
            <span class="font-mono text-[10px] text-nexus-muted num-tabular">{{ activePoint.label }}</span>
            <span
              v-if="activePoint.index === peakIndex"
              class="rounded-md bg-amber-500/15 px-1.5 py-[2px] text-[9px] font-semibold text-amber-600 dark:text-amber-300"
            >
              峰值日
            </span>
          </div>
          <div class="mt-0.5 font-mono text-xs font-semibold tabular-nums" :class="palette.badge">
            {{ formatVal(activePoint.value) }}
          </div>
          <div v-if="activePoint.detail" class="mt-0.5 truncate text-[10px] text-nexus-muted">
            {{ activePoint.detail }}
          </div>
        </div>
      </div>

      <!-- 横轴均匀日期刻度 -->
      <div class="flex items-center justify-between pl-11 font-mono text-[10px] text-nexus-muted num-tabular">
        <span v-for="(lbl, idx) in xTickLabels" :key="`${idx}-${lbl}`">{{ lbl }}</span>
      </div>
    </div>
  </div>
</template>
