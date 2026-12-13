<script setup lang="ts">
import { Activity, KeyRound, Link2 } from "lucide-vue-next";
import BalanceOrbit from "@/features/dashboard/BalanceOrbit.vue";
import CopyButton from "@/shared/components/CopyButton.vue";

defineProps<{
  activeCount: number;
  remoteCount: number;
  coveredCount: number;
  onlineCount: number;
  idleCount: number;
  gatewayUrl: string;
  loading: boolean;
  nodesLoading: boolean;
}>();
</script>

<template>
  <section class="deployment-overview resource-metrics mobile-deployment-stats" aria-label="在线模型概览" :aria-busy="loading || nodesLoading">
    <div class="metric-card nexus-card-hover services">
      <BalanceOrbit class="service-orbit" />
      <div class="metric-label">
        <span class="metric-icon"><Activity aria-hidden="true" /></span>
        在线模型服务
      </div>
      <div class="metric-number nexus-display">
        <div v-if="loading" class="nexus-skeleton h-7 w-16" />
        <template v-else>
          {{ activeCount + remoteCount }} <span class="metric-unit">个</span>
          <span v-if="remoteCount" class="metric-unit">含远端 {{ remoteCount }} 个</span>
        </template>
      </div>
      <div class="metric-note">
        <div v-if="nodesLoading || loading" class="nexus-skeleton h-3.5 w-32 max-w-full" />
        <template v-else>在线显卡 {{ onlineCount }}<span class="hidden sm:inline"> 张</span> · 空闲 {{ idleCount }}<span class="hidden sm:inline"> 张</span></template>
      </div>
    </div>

    <div class="metric-card nexus-card-hover coverage">
      <div class="metric-label">
        <span class="metric-icon"><KeyRound aria-hidden="true" /></span>
        专属密钥覆盖
      </div>
      <div class="metric-number nexus-display">
        <div v-if="loading" class="nexus-skeleton h-7 w-20" />
        <template v-else>{{ coveredCount }} <span class="denominator">/ {{ activeCount }}</span></template>
      </div>
      <div v-if="remoteCount" class="metric-note">仅统计本面板部署的模型</div>
      <div v-else class="metric-note">停服后自动吊销<span class="hidden sm:inline">专属密钥</span></div>
    </div>

    <div class="metric-card nexus-card-hover gateway">
      <div class="metric-label">
        <span class="metric-icon"><Link2 aria-hidden="true" /></span>
        统一网关基址
      </div>
      <CopyButton :text="gatewayUrl" toast-target="统一网关基址" class="gateway-copy" />
      <code class="gateway-url" :title="gatewayUrl">{{ gatewayUrl }}</code>
      <div class="metric-note hidden sm:block">兼容 OpenAI、Cherry Studio、ChatBox 和 Cursor</div>
    </div>
  </section>
</template>

<style scoped>
.deployment-overview {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, .9fr) minmax(0, 1.4fr);
  gap: var(--nexus-section-gap);
  --metric-detail: calc(.78125rem * var(--nexus-font-scale));
}
.deployment-overview .metric-card {
  position: relative;
  isolation: isolate;
  display: flex;
  flex-direction: column;
  gap: .4rem;
  padding: 1rem clamp(1rem, 1.55vw, 1.5rem);
  overflow: hidden;
  background-image: radial-gradient(ellipse at top right, rgb(var(--tint) / .09), transparent 64%);
}
.deployment-overview .services {
  --tint: 255 255 255;
  --icon-color: white;
  --nexus-secondary: #e9f4ff;
  --nexus-text: white;
  --nexus-muted: #deecff;
  --nexus-skeleton-base: rgb(255 255 255 / .18);
  background: linear-gradient(115deg, #102d61, #174fc2);
  border-color: rgb(95 156 245 / .3);
}
.service-orbit {
  position: absolute;
  z-index: -1;
  inset: 0 0 auto auto;
  width: 58%;
  height: 100%;
  pointer-events: none;
  mask-image: linear-gradient(90deg, transparent, black 68%), linear-gradient(0deg, transparent, black 36%);
  mask-composite: intersect;
}
.coverage { --tint: 245 158 11; --icon-color: #b45309; }
html.dark .coverage { --icon-color: #fbbf24; }
.metric-label, .metric-number {
  display: flex;
  gap: .5rem;
  align-items: center;
  font-weight: 600;
  font-size: var(--nexus-label-size);
  line-height: 1.4;
  color: var(--nexus-secondary);
}
.metric-icon {
  display: grid;
  place-items: center;
  flex: none;
  width: 1.875rem;
  height: 1.875rem;
  border-radius: 10px;
  color: var(--icon-color);
  background: rgb(var(--tint) / .13);
  box-shadow: inset 0 0 0 1px rgb(var(--tint) / .16);
}
.metric-icon svg { width: 1.125rem; height: 1.125rem; }
.metric-number {
  align-items: baseline;
  gap: .4rem;
  color: var(--nexus-text);
  font-size: calc(2.125rem * var(--nexus-font-scale));
  line-height: 1.12;
}
.denominator { color: var(--nexus-muted); font-size: .65em; font-weight: 500; }
.metric-note, .metric-unit {
  font: 500 var(--metric-detail)/1.5 var(--nexus-sans);
  color: var(--nexus-muted);
  letter-spacing: normal;
  overflow-wrap: anywhere;
}
.metric-note { margin-top: auto; }
.deployment-overview .gateway {
  --tint: 16 185 129;
  --icon-color: var(--nexus-positive);
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  align-content: space-between;
}
.gateway-copy { min-height: 1.875rem; }
.gateway-url, .gateway .metric-note { grid-column: 1 / -1; }
.gateway-url {
  display: block;
  overflow-wrap: anywhere;
  padding: .5rem .625rem;
  border: 1px solid var(--nexus-border);
  border-radius: var(--nexus-control-radius);
  background: var(--nexus-bg);
  color: var(--nexus-text);
  font-size: var(--nexus-label-size);
  line-height: 1.5;
  user-select: all;
}
@media (max-width: 639px) {
  .deployment-overview {
    grid-template-columns: repeat(2, minmax(0, 1fr));
    gap: 0;
    --metric-detail: calc(.71875rem * var(--nexus-font-scale));
  }
  .deployment-overview .metric-card { padding: .75rem; gap: .25rem; }
  .service-orbit { opacity: .5; }
  .metric-label { gap: .375rem; font-size: calc(.75rem * var(--nexus-font-scale)); }
  .metric-icon { width: 1.375rem; height: 1.375rem; border-radius: 7px; }
  .metric-icon svg { width: .9375rem; height: .9375rem; }
  .metric-number { font-size: calc(1.5rem * var(--nexus-font-scale)); }
  .deployment-overview .gateway { grid-column: 1 / -1; padding-block: .5rem; gap: .125rem .5rem; }
  .gateway-copy { grid-area: 1 / 2 / 3 / 3; }
  .gateway-url {
    grid-column: 1;
    padding: 0;
    background: none;
    border: none;
    border-radius: 0;
    font-size: var(--metric-detail);
  }
  .gateway .metric-icon { display: none; }
}
@media (max-width: 359px) {
  .deployment-overview .metric-card { padding-inline: .5rem; }
  .metric-icon { display: none; }
}
@media (max-width: 639px), (pointer: coarse) {
  .gateway-copy { min-height: 2.75rem; }
}
</style>
