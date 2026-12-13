<script setup lang="ts">
import { ArrowUpRight, AudioLines, CircleCheck, Cpu } from "lucide-vue-next";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";

defineProps<{
  total: number;
  active: number;
  reviewing: number;
  archived: number;
  unconfirmed: number;
  matched: number;
  model: string;
  gpuLoading: boolean;
  jobsLoading: boolean;
  gpuUnavailable: boolean;
  jobsUnavailable: boolean;
}>();
</script>

<template>
  <section class="training-overview" aria-label="训练概览">
    <div class="metric-card nexus-card total" :aria-busy="jobsLoading">
      <BalanceOrbit class="training-orbit" />
      <span class="metric-label"><span><AudioLines /></span>音色任务总数</span>
      <span v-if="jobsLoading" class="nexus-skeleton h-7 w-20 max-w-full" />
      <span v-else class="metric-value">{{ jobsUnavailable ? "—" : total }}<small v-if="!jobsUnavailable">个</small></span>
      <span>{{ jobsLoading ? "正在读取…" : jobsUnavailable ? "任务列表暂不可用" : `进行中 ${active} 个 · 待校对 ${reviewing} 个` }}</span>
    </div>
    <button class="metric-card nexus-card-hover gpu" type="button" :aria-busy="gpuLoading" title="查看显卡池" @click="$router.push('/gpu-pool')">
      <span class="metric-label"><span><Cpu /></span>匹配模型的显卡<ArrowUpRight aria-hidden="true" /></span>
      <span v-if="gpuLoading" class="nexus-skeleton h-7 w-20 max-w-full" />
      <span v-else class="metric-value">{{ gpuUnavailable ? "—" : matched }}<small v-if="!gpuUnavailable">台</small></span>
      <span>{{ gpuLoading ? "正在读取…" : gpuUnavailable ? "显卡或模型列表暂不可用" : `已部署或正在启动 ${model}` }}</span>
    </button>
    <div class="metric-card nexus-card archived" :aria-busy="jobsLoading">
      <span class="metric-label"><span><CircleCheck /></span>已完成训练</span>
      <span v-if="jobsLoading" class="nexus-skeleton h-7 w-20 max-w-full" />
      <span v-else class="metric-value">{{ jobsUnavailable ? "—" : archived }}<small v-if="!jobsUnavailable">个</small></span>
      <span v-if="jobsLoading || jobsUnavailable">{{ jobsLoading ? "正在读取…" : "任务列表暂不可用" }}</span>
      <span v-else-if="unconfirmed" class="text-amber-800 dark:text-amber-300">另有 {{ unconfirmed }} 个待核对云盘保存位置</span>
      <span v-else>在任务详情中查看保存结果</span>
    </div>
  </section>
</template>

<style scoped>
.training-overview {
  display: grid;
  grid-template-columns: repeat(3, minmax(0,1fr));
  gap: var(--nexus-section-gap);
}
.metric-card {
  display: flex;
  position: relative;
  isolation: isolate;
  flex-direction: column;
  justify-content: space-between;
  gap: .4rem;
  min-width: 0;
  padding: 1rem clamp(1rem, 1.5vw, 1.5rem);
  overflow: hidden;
  text-align: start;
  overflow-wrap: anywhere;
  background-image: radial-gradient(ellipse at right top, rgb(var(--tint) / .1), transparent 65%);
  font-size: var(--training-small);
  color: var(--nexus-muted);
}
.total {
  --tint: 255 255 255;
  --nexus-text: white;
  --nexus-secondary: white;
  --nexus-skeleton-base: rgb(255 255 255 / .2);
  --ink: white;
  color: #e4efff;
  border-color: rgb(95 156 245 / .3);
  background: linear-gradient(115deg, #102d61, #174fc2);
}
.training-orbit {
  position: absolute;
  z-index: -1;
  inset: 0 0 auto auto;
  width: 57%;
  height: 100%;
  pointer-events: none;
  mask-image: linear-gradient(90deg, transparent, black 70%), linear-gradient(0deg, transparent, black 35%);
  mask-composite: intersect;
}
.gpu { --tint: 105 86 223; --ink: #5542bd; }
.dark .gpu { --ink: #b7adff; }
.archived { --tint: 14 173 131; --ink: var(--nexus-positive); }
.metric-label, .metric-value {
  display: flex;
  align-items: center;
  gap: .5rem;
  font-size: var(--nexus-label-size);
  color: var(--nexus-secondary);
  font-weight: 600;
}
.metric-label > svg { width: 1rem; height: 1rem; flex: none; margin-left: auto; color: var(--nexus-muted); }
.metric-label span {
  display: grid;
  place-items: center;
  flex: none;
  width: 1.875rem;
  height: 1.875rem;
  border-radius: .625rem;
  background: rgb(var(--tint) / .13);
  box-shadow: inset 0 0 0 1px rgb(var(--tint) / .15);
  color: var(--ink);
}
.metric-label span svg { width: 1.125rem; height: 1.125rem; }
.metric-value {
  align-items: baseline;
  color: var(--nexus-text);
  font: 650 calc(2.125rem * var(--nexus-font-scale))/1.12 var(--nexus-display);
  font-variant-numeric: tabular-nums;
}
.metric-value small { font-weight: 500; line-height: 1.4; font-size: var(--training-small); }
@container training (max-width: 40rem) {
  .training-overview { gap: .5rem; grid-template-columns: repeat(2,minmax(0,1fr)); }
  .metric-card { gap: .325rem; padding: .625rem; }
  .metric-label { font-size: var(--training-small); gap: .375rem; }
  .metric-label > svg { display: none; }
  .metric-label span { width: 1.375rem; height: 1.375rem; border-radius: .5rem; }
  .metric-label span svg { width: .875rem; height: .875rem; }
  .metric-value { font-size: calc(1.5rem * var(--nexus-font-scale)); }
  .total { grid-column: 1 / -1; display: grid; grid-template-columns: auto minmax(0,1fr); align-items: center; column-gap: .75rem; }
  .total > :last-child { grid-column: 1 / -1; }
  .training-orbit { width: 42%; }
}
</style>
