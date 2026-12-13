<script setup lang="ts">
import { Activity, HardDrive, MemoryStick, Thermometer } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { calcPercent, formatVramPair } from "@/shared/utils/format";
import GpuIllustration from "../accounts/GpuIllustration.vue";
import { computed } from "vue";

const props = defineProps<{ node: components["schemas"]["PoolNodeOut"] }>();

const online = computed(() => props.node.status === "running" || props.node.status === "warm");

function usage(used: number, total: number) {
  if (!online.value || !Number.isFinite(used) || !(total > 0) || !Number.isFinite(total)) return null;
  return { percent: Math.round(calcPercent(used, total)), label: formatVramPair(used, total) };
}

const memory = computed(() => usage(props.node.vram_used_gb, props.node.vram_total_gb));
const disk = computed(() => usage(props.node.disk_used_gb, props.node.disk_total_gb));

function reading(value: number | undefined, unit: string) {
  return online.value && typeof value === "number" && Number.isFinite(value) ? Math.round(value) + unit : "—";
}
</script>

<template>
  <div class="node-summary" role="group" aria-label="目标节点资源">
    <div class="node-type">
      <GpuIllustration :source="node.source_type" :inactive="!online" class="node-gpu" />
      <div>
        <span>{{ online ? "当前显卡" : node.status === "stopped" ? "已停止" : "状态待确认" }}</span>
        <strong>{{ node.gpu_type || "型号未知" }}</strong>
      </div>
    </div>
    <dl class="node-readings">
      <div class="node-value node-memory">
        <dt><MemoryStick aria-hidden="true" />显存</dt>
        <dd>
          <span>{{ memory?.label ?? "—" }}</span>
          <div v-if="memory" class="meter" role="meter" aria-label="显存使用率"
            aria-valuemin="0" aria-valuemax="100" :aria-valuenow="memory.percent">
            <div :class="{ hot: memory.percent >= 90, warm: memory.percent >= 75 && memory.percent < 90 }"
              :style="{ width: memory.percent + '%' }" />
          </div>
        </dd>
      </div>
      <div class="node-value node-disk">
        <dt><HardDrive aria-hidden="true" />磁盘</dt>
        <dd>{{ disk?.label ?? "—" }}</dd>
      </div>
      <div class="node-value">
        <dt><Activity aria-hidden="true" />负载</dt>
        <dd>{{ reading(node.gpu_util_percent, "%") }}</dd>
      </div>
      <div class="node-value">
        <dt><Thermometer aria-hidden="true" />温度</dt>
        <dd>{{ reading(node.gpu_temperature_c, "°C") }}</dd>
      </div>
    </dl>
  </div>
</template>

<style scoped>
.node-summary {
  display: grid;
  grid-template-columns: minmax(0, 1fr) minmax(0, 3.25fr);
  align-items: stretch;
  gap: .75rem;
  padding-top: .875rem;
  border-top: 1px solid var(--nexus-border);
  font-size: var(--work-small);
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
}
.node-type {
  display: flex;
  align-items: center;
  gap: .75rem;
  padding: .5rem .875rem;
  border-radius: .875rem;
  color: #d6eaff;
  background:
    radial-gradient(circle at 1.8rem -.3rem, rgb(88 158 255 / .38), transparent 6rem),
    linear-gradient(110deg,#102e62,#1e52bc);
}
.node-type strong {
  display: block;
  color: white;
  font-size: var(--work-label);
  font-weight: 650;
}
.node-type .node-gpu { width: 3.625rem; flex: none; }
.node-readings {
  display: grid;
  grid-template-columns: 1.9fr 1.4fr .85fr .85fr;
  align-items: center;
  padding: .5rem 0;
}
.node-value { min-width: 0; padding: 0 1.25rem; }
.node-value + .node-value { border-inline-start: 1px solid var(--nexus-border); }
.node-value dt { display: flex; gap: .375rem; align-items: center; color: var(--nexus-secondary); }
.node-value dt svg { width: 1.15em; height: 1.15em; color: var(--nexus-accent); flex: none; }
.node-value dd {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: .25rem .75rem;
  color: var(--nexus-text);
  font: 650 1.25em/1.4 var(--nexus-display);
  margin-top: .125rem;
}
.meter {
  height: .375rem;
  background-color: var(--nexus-border);
  flex: 1 0 min(100%,4rem);
  mask-image: repeating-linear-gradient(90deg, black 0 calc(6.25% - 1.5px),transparent calc(6.25% - 1.5px) 6.25%);
  overflow: hidden;
  border-radius: .25rem;
}
.meter div { height: 100%; background-color: #0eaf8a; }
.meter .warm { background-color: #ed8b1a; }
.meter .hot { background-color: #e2345c; }
@container work-tools (max-width: 63rem) {
  .node-summary { grid-template-columns: minmax(0,1.15fr) minmax(0,3fr); }
  .node-value { padding-inline: .625rem; }
  .node-type { gap: .5rem; padding-inline: .625rem; }
  .node-type .node-gpu { width: 2.625rem; }
  .node-readings { grid-template-columns: 1.6fr 1.6fr 1fr 1fr; }
  .node-value dd { font-size: 1.08em; }
}
@container work-tools (max-width: 44rem) {
  .node-summary { grid-template-columns: minmax(0,1fr); gap: .5rem; }
  .node-type { padding: .375rem .75rem; }
  .node-type > div { display: flex; gap: .125rem .5rem; flex-wrap: wrap; align-items: baseline; }
  .node-readings { padding: 0; }
}
@container work-tools (max-width: 31rem) {
  .node-readings { grid-template-columns: 1fr 1fr; row-gap: .5rem; }
  .node-value:nth-child(odd) { border-inline-start: 0; padding-inline-start: 0; }
  .node-value:nth-child(even) { padding-inline-end: 0; }
}
</style>
