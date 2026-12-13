<script setup lang="ts">
import { computed } from "vue";
import { Activity, Globe2, Link2, Server } from "lucide-vue-next";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";
import type { components } from "@/shared/api/schema.generated";
import { formatLatencyMs } from "@/shared/utils/format";

const props = defineProps<{ overview?: components["schemas"]["OverviewOut"]; loading: boolean }>();

const metrics = computed(() => {
  const o = props.overview;
  const regions = o?.regions ?? [];
  const healthy = regions.filter(r => r.healthy_nodes > 0);
  const best = healthy.reduce((ms, r) => r.best_latency_ms != null && r.best_latency_ms >= 0
    ? Math.min(ms, r.best_latency_ms) : ms, Infinity);
  const feeds = o?.subscriptions ?? [];
  const links = feeds.filter(s => s.source_type === "url").length;
  return [
    {
      id: "healthy", icon: Activity, label: "谷歌测活健康", value: o?.healthy_nodes ?? 0,
      unit: "个连通", note: Number.isFinite(best) ? `最低延迟 ${formatLatencyMs(best)}` : "暂无健康线路延迟"
    },
    {
      id: "nodes", icon: Server, label: "节点总数", value: o?.total_nodes ?? 0,
      unit: "个", note: `当前启用 ${o?.enabled_nodes ?? 0} 个`
    },
    {
      id: "regions", icon: Globe2, label: "覆盖国家 / 地区", value: regions.length,
      unit: "区", note: `${healthy.length} 个地区有健康节点`
    },
    {
      id: "feeds", icon: Link2, label: "托管订阅源", value: o?.total_subscriptions ?? 0,
      unit: "个", note: `订阅链接 ${links} · 节点文本 ${feeds.length - links}`
    }
  ];
});
</script>

<template>
  <section class="proxy-overview" aria-label="代理节点概览" :aria-busy="loading">
    <div v-for="item in metrics" :key="item.id" class="metric-card nexus-card" :class="item.id">
      <BalanceOrbit v-if="item.id === 'healthy'" class="proxy-orbit" />
      <div class="metric-label">
        <span class="metric-icon"><component :is="item.icon" aria-hidden="true" /></span>
        {{ item.label }}
      </div>
      <div v-if="loading" class="nexus-skeleton h-8 w-16 max-w-full" />
      <div v-else class="metric-number">
        <span class="nexus-display num-tabular">{{ item.value }}</span>
        <span class="metric-unit">{{ item.unit }}</span>
      </div>
      <div class="metric-note">{{ loading ? "正在读取…" : item.note }}</div>
    </div>
  </section>
</template>

<style scoped>
.proxy-overview {
  display: grid;
  grid-template-columns: repeat(4, minmax(0, 1fr));
  gap: var(--nexus-section-gap);
}
.metric-card {
  isolation: isolate;
  position: relative;
  display: grid;
  align-content: start;
  min-width: 0;
  gap: .4rem;
  padding: 1rem clamp(1rem, 1.45vw, 1.5rem);
  overflow: hidden;
  background-image: radial-gradient(ellipse at top right, rgb(var(--tint) / .09), transparent 64%);
}
.healthy {
  --tint: 255 255 255;
  --icon: white;
  --nexus-text: white;
  --nexus-secondary: #edf5ff;
  --nexus-muted: #deecff;
  --nexus-skeleton-base: rgb(255 255 255 / .2);
  background: linear-gradient(115deg, #102d61, #174fc2);
  border-color: rgb(95 156 245 / .3);
}
.proxy-orbit {
  position: absolute;
  z-index: -1;
  inset: 0 0 auto auto;
  width: 58%;
  height: 100%;
  pointer-events: none;
  mask-image: linear-gradient(90deg, transparent, black 68%), linear-gradient(0deg, transparent, black 42%);
  mask-composite: intersect;
}
.nodes { --tint: 16 185 129; --icon: var(--nexus-positive); }
.regions { --tint: 88 95 244; --icon: #5343c6; }
.feeds { --tint: 245 158 11; --icon: #b45309; }
.dark .regions { --icon: #bbb4ff; }
.dark .feeds { --icon: #fbbf24; }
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
  color: var(--icon);
  background: rgb(var(--tint) / .13);
  box-shadow: inset 0 0 0 1px rgb(var(--tint) / .16);
}
.metric-icon svg { width: 1.125rem; height: 1.125rem; }
.metric-number {
  flex-wrap: wrap;
  align-items: baseline;
  gap: .125rem .375rem;
  font-size: calc(2rem * var(--nexus-font-scale));
  line-height: 1.12;
  color: var(--nexus-text);
}
.metric-unit, .metric-note {
  font-size: var(--proxy-small);
  font-weight: 500;
  line-height: 1.5;
  color: var(--nexus-muted);
  overflow-wrap: anywhere;
}
@container proxy (max-width: 52rem) {
  .proxy-overview { grid-template-columns: repeat(2, minmax(0, 1fr)); gap: .625rem; }
  .metric-card { padding: .8rem; }
  .metric-number { font-size: calc(1.5rem * var(--nexus-font-scale)); }
}
@container proxy (max-width: 36rem) {
  .proxy-overview { gap: .5rem; }
  .metric-card { padding: .625rem; gap: .25rem; }
  .proxy-orbit { opacity: .55; }
  .metric-icon { width: 1.375rem; height: 1.375rem; border-radius: 7px; }
  .metric-icon svg { width: .9375rem; height: .9375rem; }
  .metric-label { font-size: var(--proxy-small); gap: .375rem; }
  .metric-note { font-size: calc(.6875rem * var(--nexus-font-scale)); }
}
@container proxy (max-width: 21rem) {
  .metric-card { padding: .5rem; }
  .metric-icon { display: none; }
  .metric-number { font-size: calc(1.25rem * var(--nexus-font-scale)); }
}
</style>
