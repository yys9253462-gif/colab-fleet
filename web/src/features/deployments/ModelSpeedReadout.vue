<script setup lang="ts">
import { computed, ref, watch } from "vue";
import { Gauge } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { formatDateTime, formatShortTime } from "@/shared/utils/format";

type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];
const props = defineProps<{ liveStatus?: LiveStatus }>();

const sample = computed(() => props.liveStatus?.ready ? props.liveStatus.inference_speed : undefined);
const sourceLabel = computed(() => {
  switch (sample.value?.source) {
    case "llamacpp_metrics": return "llama.cpp · 引擎累计均值";
    case "llamacpp_response": return "llama.cpp · 最近一次有计时的请求";
    case "vllm_metrics": return "vLLM · 引擎累计均值";
    case "strata_metrics":
    case "strata_timings":
      return "Strata · 引擎累计均值";
    case "strata_response": return "Strata · 最近请求计时";
    case "basalt_metrics":
    case "basalt_timings":
      return "Basalt · 引擎累计均值";
    case "basalt_response": return "Basalt · 最近请求计时";
    default: return sample.value ? "引擎统计" : "暂无数据";
  }
});

const fromResponse = computed(() =>
  sample.value?.source === "llamacpp_response" ||
  sample.value?.source === "strata_response" ||
  sample.value?.source === "basalt_response"
);
const sourceHint = computed(() => {
  if (fromResponse.value) return "最近一次成功请求中，引擎返回的生成速度与提示词处理速度";
  if (sample.value) return "引擎记录的各阶段 token 数除以对应阶段的累计处理耗时";
  return "本次没有可用的速度样本";
});
const measuredAt = computed(() => fromResponse.value ? sample.value?.sampled_at : props.liveStatus?.checked_at);

const formatter = new Intl.NumberFormat("zh-CN", { maximumFractionDigits: 1 });
function formatRate(value?: number | null) {
  if (value == null || !Number.isFinite(value) || value < 0) return null;
  if (value > 0 && value < 0.1) return "<0.1";
  return formatter.format(value);
}

const rates = computed(() => [
  { name: "生成", value: formatRate(sample.value?.generation_tokens_per_second) },
  { name: "提示词处理", value: formatRate(sample.value?.prompt_tokens_per_second) }
]);
type SpeedPoint = { time: number; rate: number };
const history = ref<SpeedPoint[]>([]);
watch(
  [sample, measuredAt, () => props.liveStatus?.deployment_id, () => props.liveStatus?.ready_at],
  ([speed, measured, id, ready], [previous, , previousId, previousReady]) => {
    const time = Date.parse(measured ?? "");
    const rate = speed?.generation_tokens_per_second;
    if (!Number.isFinite(time) || rate == null || !Number.isFinite(rate) || rate < 0) {
      history.value = [];
      return;
    }
    const last = history.value[history.value.length - 1];
    if (!last || speed?.source !== previous?.source || id !== previousId || ready !== previousReady || time < last.time) {
      history.value = [{ time, rate }];
    } else if (time === last.time) {
      last.rate = rate;
    } else {
      history.value = [...history.value.slice(-11), { time, rate }];
    }
  },
  { immediate: true }
);

const trend = computed(() => {
  const samples = history.value;
  if (samples.length < 2) return null;
  const first = samples[0].time;
  const last = samples[samples.length - 1].time;
  const values = samples.map(p => p.rate);
  const min = Math.min(...values);
  const max = Math.max(...values);
  // 手动刷新间隔不固定，横坐标按两次观测之间的实际时差计算。
  const points = samples.map(({ time, rate }) => {
    const x = 2 + 112 * (time - first) / (last - first);
    const y = max === min ? 12 : 22 - 20 * (rate - min) / (max - min);
    return `${x.toFixed(2)},${y.toFixed(2)}`;
  }).join(" ");
  const label = `生成速度趋势 · ${samples.length} 次观测 · ${formatRate(min)}–${formatRate(max)} 词元/秒`;
  return { points, label, timeRange: `${formatDateTime(first)} 至 ${formatDateTime(last)}` };
});
</script>

<template>
  <section aria-label="推理速度" class="model-speed">
    <div class="flex flex-wrap items-center gap-x-2 gap-y-1 text-xs">
      <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
        <Gauge aria-hidden="true" class="h-3.5 w-3.5 text-nexus-accent" />推理速度
      </span>
      <span class="text-nexus-muted" :title="sourceHint">{{ sourceLabel }}</span>
    </div>
    <dl class="speed-readings">
      <div v-for="rate in rates" :key="rate.name" class="flex min-w-0 flex-wrap items-baseline gap-1.5">
        <dt class="text-xs text-nexus-muted">{{ rate.name }}</dt>
        <dd class="whitespace-nowrap">
          <template v-if="rate.value !== null">
            <strong class="nexus-display text-lg font-semibold text-nexus-text">{{ rate.value }}</strong>
            <span class="ml-1 text-[11px] text-nexus-muted">词元/秒</span>
          </template>
          <span v-else class="text-nexus-muted" aria-label="暂无数据">—</span>
        </dd>
      </div>
    </dl>
    <figure v-if="trend" class="flex max-w-full flex-wrap items-center gap-2 text-xs text-nexus-muted">
      <figcaption>生成趋势</figcaption>
      <svg role="img" :aria-label="trend.label" viewBox="0 0 116 24" class="h-7 w-32 max-w-full text-nexus-accent">
        <title>{{ trend.label }} · {{ trend.timeRange }}</title>
        <polygon :points="`2,24 ${trend.points} 114,24`" fill="currentColor" opacity=".09" />
        <polyline :points="trend.points" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" />
      </svg>
    </figure>
    <time v-if="measuredAt" :datetime="measuredAt"
      class="ml-auto text-xs tabular-nums text-nexus-muted">
      {{ fromResponse ? "请求完成" : "采样" }} {{ formatShortTime(measuredAt) }}
    </time>
  </section>
</template>

<style scoped>
.model-speed {
  padding: .75rem 1rem;
  display: flex;
  flex-wrap: wrap;
  gap: .5rem 1.5rem;
  align-items: center;
  background: linear-gradient(98deg, var(--nexus-accent-soft), var(--nexus-bg));
  border-radius: .75rem;
}
.speed-readings {
  display: flex;
  flex-wrap: wrap;
  align-items: baseline;
  gap: .5rem 1.5rem;
}
.speed-readings strong { font-size: calc(1.25rem * var(--nexus-font-scale)); font-variant-numeric: tabular-nums; }
.speed-readings div:first-child strong { color: var(--nexus-accent); }
.speed-readings dd { max-width: 100%; overflow-wrap: anywhere; white-space: normal; }
@container (max-width: 36rem) {
  .speed-readings { width: 100%; display: grid; grid-template-columns: 1fr 1fr; gap: 1rem; }
  .speed-readings div { display: grid; align-content: start; gap: .125rem; }
  .model-speed time { margin-left: 0; }
}
</style>
