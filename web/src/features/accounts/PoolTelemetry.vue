<script setup lang="ts">
import { computed } from "vue";
import { Activity, Cpu, Thermometer } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { calcPercent, formatVramPair } from "@/shared/utils/format";
import { missingCloudReadings } from "./remoteNode";

const props = defineProps<{ node: components["schemas"]["PoolNodeOut"] }>();

function reading(value?: number | null): number | null {
  return value != null && Number.isFinite(value) ? Math.round(value) : null;
}
function percent(value: number) {
  return Math.max(0, Math.min(100, value));
}

const meters = computed(() => {
  const n = props.node;
  const memory = missingCloudReadings(n) ? null : reading(n.vram_percent) ?? (n.vram_total_gb > 0 && Number.isFinite(n.vram_used_gb)
    ? Math.round(calcPercent(n.vram_used_gb, n.vram_total_gb)) : null);
  const load = missingCloudReadings(n) ? null : reading(n.gpu_util_percent);
  const heat = reading(n.gpu_temperature_c);
  return [
    { id: "memory", label: "显存占用", icon: Cpu, aria: "显存占用率", value: memory == null ? null : percent(memory), unit: "%",
      tone: memory != null && memory >= 90 ? "high" : memory != null && memory >= 75 ? "warn" : "" },
    { id: "load", label: "算力负载", icon: Activity, aria: "算力负载", value: load == null ? null : percent(load), unit: "%", tone: "" },
    { id: "heat", label: "核心温度", icon: Thermometer, aria: "显卡核心温度", value: heat, unit: "°C",
      tone: heat != null && heat >= 80 ? "high" : heat != null && heat >= 65 ? "warn" : "cool" }
  ];
});
</script>

<template>
  <div data-testid="gpu-telemetry-bar" role="group" aria-label="显卡运行状态" class="telemetry">
    <div class="readings">
      <div v-for="m in meters" :key="m.aria" class="meter" :data-tone="m.value == null ? 'missing' : m.tone">
        <span class="metric-label"><component :is="m.icon" aria-hidden="true" />{{ m.label }}</span>
        <div class="meter-line num-tabular">
          <strong :role="m.value == null ? 'img' : m.id === 'heat' ? 'meter' : 'progressbar'"
            :aria-label="m.value == null ? m.aria + '暂无读数' : m.aria"
            :aria-valuemin="m.value == null ? undefined : 0" :aria-valuemax="m.value == null ? undefined : m.id === 'heat' ? Math.max(120, m.value) : 100"
            :aria-valuenow="m.value == null ? undefined : m.id === 'heat' ? m.value : percent(m.value)"
            :aria-valuetext="m.value == null ? undefined : m.value + m.unit">
            {{ m.value ?? '—' }}<small v-if="m.value != null">{{ m.unit }}</small>
          </strong>
          <span v-if="m.id === 'memory' && m.value != null && node.vram_total_gb > 0 && Number.isFinite(node.vram_used_gb)" class="memory-pair">
            {{ formatVramPair(node.vram_used_gb, node.vram_total_gb) }}
          </span>
        </div>
        <div v-if="m.id === 'memory' && m.value != null" aria-hidden="true" class="track">
          <div :style="{ width: (m.value ?? 0) + '%' }" />
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.telemetry {
  container: telemetry / inline-size;
  min-width: 0;
  align-content: center;
  color: var(--nexus-text);
}
.readings {
  display: grid;
  grid-template-columns: minmax(0, 1.95fr) minmax(0, 1fr) minmax(0, .9fr);
  font-size: var(--gpu-small);
  column-gap: 1.125rem;
}
.meter { --ink: var(--nexus-accent); min-width: 0; }
.meter:first-child, .meter[data-tone="cool"] { --ink: #047d68; }
.meter[data-tone="high"] { --ink: #c3264d; }
.meter[data-tone="warn"] { --ink: #ad5505; }
.dark .meter:first-child, .dark .meter[data-tone="cool"] { --ink: #51e1bd; }
.dark .meter[data-tone="warn"] { --ink: #ffc16e; }
.dark .meter[data-tone="high"] { --ink: #ff90a2; }
.meter[data-tone="missing"] strong, .meter[data-tone="missing"] svg { color: var(--nexus-muted); }
.meter + .meter { border-inline-start: 1px solid var(--nexus-border); padding-inline-start: 1.125rem; }
.metric-label, .meter-line { display: flex; flex-wrap: wrap; align-items: center; gap: .25rem; }
.metric-label { color: var(--nexus-secondary); }
.metric-label svg { width: 1.15em; height: 1.15em; color: var(--ink); }
.meter-line { align-items: baseline; justify-content: space-between; margin-top: .25rem; }
.meter-line strong { font: 650 calc(1.25rem * var(--nexus-font-scale))/1.25 var(--nexus-display); }
.meter-line small { font-size: .76em; margin-left: .05em; }
.meter:first-child strong, .meter[data-tone="high"] strong, .meter[data-tone="warn"] strong { color: var(--ink); }
.memory-pair { color: var(--nexus-secondary); font-size: .98em; }
.track {
  height: .375rem;
  background: var(--nexus-border);
  margin-top: .28rem;
  border-radius: .4rem;
  overflow: hidden;
  mask-image: repeating-linear-gradient(90deg, black 0 calc(5% - 1.5px), transparent calc(5% - 1.5px) 5%);
}
.track div { height: 100%; background: linear-gradient(100deg, var(--ink), color-mix(in srgb, var(--ink), white 23%)); }
@container telemetry (max-width: 28rem) {
  .readings { gap: .75rem; grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .meter:first-child { grid-column: 1 / -1; display: grid; grid-template-columns: auto 1fr; align-items: center; gap: .1rem .6rem; }
  .meter:nth-child(2) { border-left: none; padding-left: 0; }
  .meter-line { margin: 0; }
  .meter-line strong { font-size: 1.45em; }
  .track { grid-column: 1 / -1; }
}
@container telemetry (max-width: 18rem) {
  .memory-pair { width: 100%; }
  .metric-label svg { display: none; }
}
</style>
