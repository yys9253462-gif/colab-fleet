<script setup lang="ts">
import { computed } from "vue";
import { Cpu, Flame, MemoryStick } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { calcPercent } from "@/shared/utils/format";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";

const props = defineProps<{
  stats: components["schemas"]["PoolStats"] | undefined;
  loading: boolean;
  missingReadings?: number;
  stoppedRetainedCount?: number;
}>();

const metrics = computed(() => {
  const stats = props.stats;
  const runningNodes = stats?.running_nodes ?? 0;
  const warmNodes = stats?.warm_nodes ?? 0;
  const onlineNodes = runningNodes + warmNodes;
  const sshNodes = stats?.ssh_nodes ?? 0;
  const totalNodes = stats?.total_nodes ?? 0;
  const retainedStopped = props.stoppedRetainedCount ?? 0;
  const hasRunningCount = typeof stats?.running_nodes === "number";
  const inactiveNodes = hasRunningCount ? Math.max(0, totalNodes - onlineNodes) : 0;
  const runningParts: string[] = [];
  if (warmNodes > 0) {
    runningParts.push(`运行 ${runningNodes} · 热池 ${warmNodes}`);
    if (inactiveNodes > 0) {
      runningParts.push(`停用/异常 ${inactiveNodes} 台`);
    }
  } else if (hasRunningCount && inactiveNodes > 0) {
    runningParts.push(`纳管共 ${totalNodes} 台（在线 ${onlineNodes} · 停用/异常 ${inactiveNodes}）`);
  } else {
    runningParts.push(`在池活跃 ${totalNodes} 台`);
  }
  runningParts.push(`自有主机 ${sshNodes} 台`);
  if (retainedStopped > 0) {
    runningParts.push(`另保留 ${retainedStopped} 台 72h 停机记录`);
  }
  return [
    {
      key: "running", icon: Cpu, label: "在线显卡",
      value: onlineNodes, unit: "台",
      note: runningParts.join(" · ")
    },
    {
      key: "memory", icon: MemoryStick, label: "在线总显存",
      value: (stats?.total_vram_gb ?? 0).toFixed(0), unit: "GB",
      note: props.missingReadings ? `${props.missingReadings} 张显卡的占用待核实` : `已占用 ${(stats?.used_vram_gb ?? 0).toFixed(1)} GB`
    },
    {
      key: "billing", icon: Flame, label: "显卡总费率",
      value: (stats?.total_burn_rate_per_hour ?? 0).toFixed(2), unit: "计算单元/时",
      note: `${stats?.active_billing_nodes ?? 0} 台云端显卡计费中`
    }
  ];
});

const usage = computed(() => calcPercent(props.stats?.used_vram_gb, props.stats?.total_vram_gb));
</script>

<template>
  <section class="pool-overview resource-metrics" aria-label="全池显卡概览" :aria-busy="loading">
    <div v-for="item in metrics" :key="item.key" class="metric-card nexus-card-hover" :class="item.key">
      <BalanceOrbit v-if="item.key === 'running'" class="pool-orbit" />
      <div class="metric-label">
        <span class="metric-icon" aria-hidden="true"><component :is="item.icon" /></span>
        {{ item.label }}
      </div>
      <div class="metric-number">
        <div v-if="loading" class="nexus-skeleton h-7 w-20 max-w-full" />
        <template v-else>
          <span class="nexus-display tabular-nums">{{ item.value }}</span>
          <span class="metric-unit">{{ item.unit }}</span>
        </template>
      </div>
      <div class="metric-note">
        <div v-if="loading" class="nexus-skeleton h-3.5 w-32 max-w-full" />
        <template v-else>{{ item.note }}</template>
      </div>
      <div
        v-if="item.key === 'memory' && !loading && !missingReadings && stats && stats.total_vram_gb > 0"
        class="usage-dial"
        role="img"
        :aria-label="`显存占用 ${usage.toFixed(0)}%`"
      >
        <svg viewBox="0 0 72 72" fill="none" stroke-width="5" aria-hidden="true">
          <circle cx="36" cy="36" r="29" stroke="currentColor" opacity=".13" />
          <circle
            v-if="usage > 0"
            cx="36" cy="36" r="29" pathLength="100" :stroke-dasharray="`${usage} 100`"
            stroke="currentColor" stroke-linecap="round" transform="rotate(-90 36 36)"
          />
        </svg>
        <span class="nexus-display tabular-nums">{{ usage.toFixed(0) }}%</span>
      </div>
    </div>
  </section>
</template>

<style scoped>
.pool-overview {
  container: pool-overview / inline-size;
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: var(--nexus-section-gap);
  --detail-size: calc(.78125rem * var(--nexus-font-scale));
}
.pool-overview .metric-card {
  position: relative;
  isolation: isolate;
  display: flex;
  flex-direction: column;
  min-width: 0;
  gap: .4rem;
  padding: 1rem clamp(1rem, 1.55vw, 1.5rem);
  overflow: hidden;
  background-image: radial-gradient(ellipse at top right, rgb(var(--tint) / .09), transparent 64%);
}
.pool-overview .running {
  --tint: 255 255 255;
  --icon-color: white;
  --nexus-text: white;
  --nexus-secondary: #e9f4ff;
  --nexus-muted: #deecff;
  --nexus-skeleton-base: rgb(255 255 255 / .18);
  background: linear-gradient(115deg, #102d61, #174fc2);
  border-color: rgb(95 156 245 / .3);
}
.pool-orbit {
  position: absolute;
  z-index: -1;
  inset: 0 0 auto auto;
  width: 58%;
  height: 100%;
  pointer-events: none;
  mask-image: linear-gradient(90deg, transparent, black 68%), linear-gradient(0deg, transparent, black 36%);
  mask-composite: intersect;
}
.memory { --tint: 16 185 129; --icon-color: var(--nexus-positive); }
.billing { --tint: 245 158 11; --icon-color: #b45309; }
html.dark .billing { --icon-color: #fbbf24; }
.metric-label, .metric-number {
  display: flex;
  align-items: center;
  gap: .5rem;
  color: var(--nexus-secondary);
  font-size: var(--nexus-label-size);
  font-weight: 600;
  line-height: 1.4;
}
.metric-icon {
  display: grid;
  flex: none;
  place-items: center;
  width: 1.875rem;
  height: 1.875rem;
  border-radius: 10px;
  color: var(--icon-color);
  background: rgb(var(--tint) / .13);
  box-shadow: inset 0 0 0 1px rgb(var(--tint) / .16);
}
.metric-icon svg { width: 1.125rem; height: 1.125rem; }
.metric-number {
  flex-wrap: wrap;
  align-items: baseline;
  gap: .125rem .4rem;
  font-size: calc(2.125rem * var(--nexus-font-scale));
  line-height: 1.12;
  color: var(--nexus-text);
  overflow-wrap: anywhere;
}
.metric-unit, .metric-note {
  font-size: var(--detail-size);
  font-weight: 500;
  line-height: 1.5;
  color: var(--nexus-muted);
  overflow-wrap: anywhere;
}
.metric-note { margin-top: auto; text-wrap: pretty; }
.usage-dial { display: none; }
@container pool-overview (min-width: 57rem) {
  .pool-overview .memory { padding-right: calc(5.5rem * var(--nexus-font-scale)); }
  .usage-dial {
    position: absolute;
    right: 1rem;
    top: 50%;
    transform: translateY(-50%);
    display: grid;
    place-items: center;
    width: calc(4.5rem * var(--nexus-font-scale));
    color: var(--icon-color);
    font-size: calc(.9375rem * var(--nexus-font-scale));
  }
  .usage-dial > * { grid-area: 1 / 1; }
  .usage-dial svg { width: 100%; }
}
@media (max-width: 639px) {
  .pool-overview {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0;
    --detail-size: calc(.71875rem * var(--nexus-font-scale));
  }
  .pool-overview .metric-card { padding: .75rem; gap: .25rem; }
  .pool-orbit { opacity: .45; }
  .metric-icon { width: 1.375rem; height: 1.375rem; border-radius: 7px; }
  .metric-icon svg { width: .9375rem; height: .9375rem; }
  .metric-label { font-size: calc(.75rem * var(--nexus-font-scale)); gap: .375rem; }
  .metric-number { font-size: calc(1.5rem * var(--nexus-font-scale)); }
  .pool-overview .billing:last-child {
    grid-column: 1 / -1;
    display: grid;
    grid-template-columns: minmax(0, 1fr) minmax(0, auto);
    gap: .125rem .5rem;
    align-items: center;
  }
  .billing .metric-number { grid-area: 1 / 2 / 3 / 3; flex-direction: column; align-items: flex-end; }
  .billing .metric-note { margin-top: 0; }
}
@media (max-width: 359px) {
  .pool-overview .metric-card { padding-inline: .5rem; }
  .metric-icon { display: none; }
}
</style>
