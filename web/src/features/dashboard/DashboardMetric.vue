<script setup lang="ts">
import type { Component } from "vue";
import { ArrowUpRight, TrendingDown } from "lucide-vue-next";
import BalanceOrbit from "./BalanceOrbit.vue";

defineProps<{
  label: string;
  amount: number | string;
  unit: string;
  note: string;
  loading: boolean;
  icon: Component;
  tone: "balance" | "billing" | "spent" | "online";
  to?: string;
  trend?: string;
  warning?: boolean;
}>();
</script>

<template>
  <component
    :is="to ? 'button' : 'div'"
    :type="to ? 'button' : undefined"
    :aria-busy="loading"
    :class="['metric-card', tone, to ? 'nexus-card-hover' : 'nexus-card']"
    @click="to && $router.push(to)"
  >
    <BalanceOrbit v-if="tone === 'balance'" class="balance-orbit" />
    <span class="metric-label">
      <span class="metric-icon"><component :is="icon" aria-hidden="true" /></span>
      <span>{{ label }}</span>
      <ArrowUpRight v-if="to" class="metric-arrow" aria-hidden="true" />
    </span>
    <template v-if="loading">
      <span class="nexus-skeleton h-8 w-24 max-w-full" />
      <span class="nexus-skeleton h-4 w-3/4" />
    </template>
    <template v-else>
      <span class="metric-amount">
        <span class="metric-value tabular-nums" :class="{ 'balance-value': tone === 'balance' }">{{ amount }}</span>
        <span v-if="unit" class="unit">{{ unit }}</span>
      </span>
      <span class="metric-note" :class="{ warning }">
        <span v-if="trend" class="trend">
          <TrendingDown v-if="warning" aria-hidden="true" />{{ trend }}
        </span>
        <span>{{ note }}</span>
      </span>
      <slot />
    </template>
  </component>
</template>

<style scoped>
.metric-card {
  display: flex;
  flex-direction: column;
  align-items: stretch;
  position: relative;
  isolation: isolate;
  min-width: 0;
  padding: 1rem clamp(1rem, 1.5vw, 1.375rem);
  overflow: hidden;
  gap: .5rem;
  text-align: start;
  font-size: var(--overview-detail);
  color: var(--nexus-muted);
  background-image: radial-gradient(ellipse at top right, rgb(var(--tint) / .09), transparent 65%);
}
.balance {
  --tint: 255 255 255;
  --ink: white;
  --nexus-skeleton-base: rgb(255 255 255 / .2);
  color: #eaf4ff;
  background: linear-gradient(118deg, #102d61, #174fc2);
  border-color: rgb(95 156 245 / .3);
}
.balance-orbit {
  position: absolute;
  inset: 0 0 auto auto;
  width: 60%;
  height: 100%;
  z-index: -1;
  pointer-events: none;
  mask-image: linear-gradient(90deg, transparent, black 70%), linear-gradient(0deg, transparent, black 34%);
  mask-composite: intersect;
}
.billing { --tint: 245 158 11; --ink: #b45309; }
.spent { --tint: 90 86 235; --ink: #5440c1; }
.online { --tint: 16 185 129; --ink: var(--nexus-positive); }
.dark .billing { --ink: #ffc476; }
.dark .spent { --ink: #b6adff; }
.metric-label, .metric-amount, .metric-note, .trend { display: flex; align-items: center; gap: .5rem; }
.metric-label {
  color: var(--nexus-secondary);
  font-size: var(--nexus-label-size);
  font-weight: 600;
  line-height: 1.4;
}
.metric-icon {
  display: grid;
  place-items: center;
  width: 1.875rem;
  height: 1.875rem;
  flex: none;
  color: var(--ink);
  border-radius: 10px;
  background: rgb(var(--tint) / .12);
  box-shadow: inset 0 0 0 1px rgb(var(--tint) / .15);
}
.metric-icon svg { width: 1.125rem; height: 1.125rem; }
.metric-arrow { margin-inline-start: auto; width: 1rem; height: 1rem; flex: none; }
.metric-card:not(.balance):hover .metric-arrow { color: var(--nexus-accent); }
.metric-amount, .metric-note { flex-wrap: wrap; gap: .125rem .45rem; overflow-wrap: anywhere; }
.metric-amount { align-items: baseline; }
.metric-value {
  font: 650 calc(2.125rem * var(--nexus-font-scale))/1.15 var(--nexus-display);
  color: var(--nexus-text);
  letter-spacing: -.01em;
}
.balance .metric-label, .balance .metric-value { color: white; }
.balance-value { font-size: calc(2.375rem * var(--nexus-font-scale)); }
.unit, .metric-note { line-height: 1.55; font-weight: 500; }
.metric-note { margin-top: auto; }
.trend { gap: .25rem; padding: .075rem .4rem; color: var(--ink); background: rgb(var(--tint) / .115); border-radius: .375rem; }
.trend svg { height: 1em; width: 1em; }
.warning { @apply text-rose-700 dark:text-rose-300; }
.warning .trend { background: rgb(244 63 94 / .1); color: inherit; }
@container dashboard (max-width: 36rem) {
  .metric-card { gap: .35rem; padding: .75rem; }
  .metric-label { gap: .375rem; font-size: var(--overview-detail); }
  .metric-icon { width: 1.5rem; height: 1.5rem; border-radius: .5rem; }
  .metric-icon svg, .metric-arrow { width: .9375rem; height: .9375rem; }
  .metric-value { font-size: calc(1.5rem * var(--nexus-font-scale)); }
  .balance-value { font-size: calc(1.875rem * var(--nexus-font-scale)); }
  .balance-orbit { width: 50%; }
  .metric-card.online { display: grid; grid-template-columns: minmax(0, 1fr) auto; }
  .online .metric-amount { grid-area: 1 / 2; justify-self: end; }
  .online .metric-note { grid-column: 1 / -1; }
}
@container dashboard (max-width: 23rem) {
  .metric-card { padding-inline: .625rem; }
  .metric-arrow { display: none; }
  .metric-icon { width: 1.25rem; height: 1.25rem; border-radius: .375rem; }
}
@media (prefers-reduced-motion: no-preference) {
  .balance-orbit { transition: transform .32s var(--nexus-ease); }
  .balance:hover .balance-orbit { transform: scale(1.04); }
}
</style>
