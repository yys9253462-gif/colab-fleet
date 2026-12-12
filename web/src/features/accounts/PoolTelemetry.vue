<script setup lang="ts">
import { computed } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { calcPercent, formatVramPair } from "@/shared/utils/format";

const props = defineProps<{ node: components["schemas"]["PoolNodeOut"] }>();

function reading(value?: number | null): number | null {
  return value != null && Number.isFinite(value) ? Math.round(value) : null;
}
function percent(value: number) {
  return Math.max(0, Math.min(100, value));
}

const meters = computed(() => {
  const n = props.node;
  const memory = reading(n.vram_percent) ?? (n.vram_total_gb > 0 && Number.isFinite(n.vram_used_gb)
    ? Math.round(calcPercent(n.vram_used_gb, n.vram_total_gb)) : null);
  const load = reading(n.gpu_util_percent);
  const heat = reading(n.gpu_temperature_c);
  return [
    { label: "显存", aria: "显存占用率", value: memory == null ? null : percent(memory), unit: "%",
      tone: memory != null && memory >= 90 ? "high" : memory != null && memory >= 75 ? "warn" : "" },
    { label: "负载", aria: "算力负载", value: load == null ? null : percent(load), unit: "%", tone: "" },
    { label: "温度", aria: "显卡核心温度", value: heat, unit: "°C",
      tone: heat != null && heat >= 80 ? "high" : heat != null && heat >= 65 ? "warn" : "cool" }
  ];
});
</script>

<template>
  <div data-testid="gpu-telemetry-bar" class="telemetry">
    <div class="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1 text-xs text-nexus-muted">
      <span class="font-semibold text-nexus-secondary">硬件状态</span>
      <span v-if="node.vram_total_gb > 0 && Number.isFinite(node.vram_used_gb)" class="num-tabular">
        已用显存 {{ formatVramPair(node.vram_used_gb, node.vram_total_gb) }}
      </span>
    </div>
    <div class="readings">
      <div v-for="m in meters" :key="m.aria" class="meter" :data-tone="m.tone">
        <div class="dial" :role="m.value == null ? 'img' : 'progressbar'"
          :aria-label="m.value == null ? m.aria + '暂无读数' : m.aria"
          :aria-valuemin="m.value == null ? undefined : 0" :aria-valuemax="m.value == null ? undefined : 100"
          :aria-valuenow="m.value == null ? undefined : percent(m.value)"
          :aria-valuetext="m.value == null ? undefined : m.value + m.unit">
          <svg viewBox="0 0 88 72" aria-hidden="true" fill="none" stroke-width="4" stroke-linecap="round">
            <path d="M 15 66 A 38 38 0 1 1 73 66" stroke="var(--nexus-border)" />
            <path v-if="m.value != null && m.value > 0" d="M 15 66 A 38 38 0 1 1 73 66" pathLength="100"
              stroke="currentColor" :stroke-dasharray="`${percent(m.value)} 100`" />
          </svg>
          <span class="nexus-display" :class="m.value == null ? 'text-nexus-muted' : 'text-nexus-text'">
            {{ m.value ?? '—' }}<small v-if="m.value != null">{{ m.unit }}</small>
          </span>
        </div>
        <span class="text-xs font-medium text-nexus-secondary">{{ m.label }}</span>
      </div>
    </div>
  </div>
</template>

<style scoped>
.telemetry {
  min-width: 0;
  display: grid;
  align-content: center;
  gap: .875rem;
}
.readings {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
}
.meter {
  display: grid;
  justify-items: center;
  align-content: start;
  min-width: 0;
  color: var(--nexus-accent);
}
.meter + .meter { border-inline-start: 1px solid var(--nexus-border); }
.meter[data-tone="cool"] { @apply text-teal-600 dark:text-teal-400; }
.meter[data-tone="warn"] { @apply text-amber-600 dark:text-amber-400; }
.meter[data-tone="high"] { @apply text-rose-600 dark:text-rose-400; }
.dial {
  display: grid;
  width: min(82%, 5.75rem);
  align-items: center;
  justify-items: center;
}
.dial > * { grid-area: 1 / 1; }
.dial svg { width: 100%; }
.dial span {
  padding-top: .5em;
  font-size: calc(1.25rem * var(--nexus-font-scale, 1));
  font-weight: 600;
  line-height: 1;
}
.dial small { font-size: .65em; margin-left: .08em; }
@container (max-width: 22rem) {
  .dial { width: min(94%, 4.75rem); }
  .dial span { font-size: calc(1rem * var(--nexus-font-scale, 1)); }
}
</style>
