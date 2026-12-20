<script setup lang="ts">
import { Cloud, Pin, Server, Terminal, Thermometer } from "lucide-vue-next";
import NodeChip from "./NodeChip.vue";
import type { components } from "@/shared/api/schema.generated";
import { missingCloudReadings, type remoteNodeSummary } from "@/features/accounts/remoteNode";
import NodeExpiryCountdown from "@/features/accounts/NodeExpiryCountdown.vue";
import { formatNodeLabel, formatShortTime } from "@/shared/utils/format";
import { useUiStore } from "@/shared/stores/uiStore";
import {
  formatSshEndpoint,
  isExclusivelyLocked,
  isSshNode,
  nodeSourceShortLabel
} from "../recipes/nodeSource";

const ui = useUiStore();

type PoolNodeOut = components["schemas"]["PoolNodeOut"];

export interface MergedNodeStatus {
  node: PoolNodeOut;
  usedGb: number;
  totalGb: number;
  tempC: number | null;
  busyModels: string[];
  // undefined 表示普通节点，null 表示本站没有模型记录也没有原面板快照。
  remote?: ReturnType<typeof remoteNodeSummary>;
}

defineProps<{
  items: MergedNodeStatus[];
  nowMs: number;
  idleCount: number;
  deploymentsLoading?: boolean;
  pinnedId?: string;
  pinnedMode?: PoolNodeOut["mode"];
  hasPinnedResults: boolean;
}>();

const emit = defineEmits<{
  (e: "toggle-pin", node: PoolNodeOut): void;
  (e: "pick-model", node: PoolNodeOut): void;
  (e: "open-workbench", node: PoolNodeOut): void;
}>();

function vramPct(item: MergedNodeStatus): number {
  if (!item.totalGb || item.totalGb <= 0) return 0;
  return Math.min(100, Math.max(0, Math.round((item.usedGb / item.totalGb) * 100)));
}

function vramTone(pct: number): string {
  if (pct > 92) return "critical";
  if (pct > 78) return "warning";
  return "regular";
}
function toggleFromCard(event: MouseEvent, item: MergedNodeStatus) {
  if (!item.busyModels.length || (event.target as Element)?.closest("a,button,summary,details")) return;
  if (!window.getSelection()?.isCollapsed) return;
  emit("toggle-pin", item.node);
}
</script>

<template>
  <section v-if="items.length" class="online-nodes" aria-label="在线显卡">
    <div class="node-header">
      <div class="node-count">
        <h2>在线显卡</h2>
        <span class="num-tabular">
          共 {{ items.length }} 张<template v-if="deploymentsLoading"> · 核对模型占用中…</template><template v-else> · 空闲 {{ idleCount }} 张</template>
        </span>
      </div>
      <span v-if="items.some(item => item.busyModels.length)" role="status" :class="{ 'text-nexus-accent': pinnedId }">
        {{ pinnedId
          ? hasPinnedResults ? "所选显卡的模型已置顶，再次点击取消" : "当前筛选下没有这张显卡的模型"
          : "点击显卡，将该卡上的模型置顶" }}
      </span>
    </div>
    <div class="node-grid">
      <div
        v-for="item in items"
        :key="item.node.mode + ':' + item.node.id"
        class="node-summary nexus-card"
        @click="toggleFromCard($event, item)"
        :class="{ pinnable: item.busyModels.length, pinned: pinnedId === item.node.id && pinnedMode === item.node.mode }"
      >
        <div class="node-content">
          <div class="node-info">
            <NodeChip />
            <div class="min-w-0">
              <div class="node-name">
                <strong :title="ui.privacyMask ? undefined : item.node.name">{{ formatNodeLabel(item.node, ui.privacyMask) }}</strong>
                <span
                  v-if="!ui.privacyMask && item.node.gpu_type && !item.node.name.toLowerCase().includes(item.node.gpu_type.toLowerCase())"
                  class="gpu-type truncate nexus-display"
                  :title="item.node.gpu_type"
                >{{ item.node.gpu_type }}</span>
                <span class="node-source">
                  <Server v-if="isSshNode(item.node)" aria-hidden="true" />
                  <Cloud v-else aria-hidden="true" />
                  {{ nodeSourceShortLabel(item.node) }}
                </span>
              </div>
              <div v-if="item.remote !== undefined" class="remote-status">
                <template v-if="item.remote">
                  <span class="num-tabular">{{ item.remote.automatic ? "自动同步" : "原面板快照" }} · {{ formatShortTime(item.remote.capturedAt) }} · 只读</span>
                  <div>{{ item.remote.models.join("、") || "未检测到模型服务" }}</div>
                </template>
                <template v-else>远端模型待核实，面板会自动核对，可在显卡池查看原面板快照</template>
              </div>
              <div v-else class="node-load">
                <template v-if="item.busyModels.length">
                  <span class="load-state">{{ item.busyModels.length > 1 ? `${item.busyModels.length} 个模型` : "承载中" }}</span>
                  <span class="truncate" :title="item.busyModels.join('、')">{{ item.busyModels.join(" + ") }}</span>
                  <span v-if="isExclusivelyLocked(item.node)" class="load-state load-locked" :title="ui.privacyMask ? '当前由其他任务独占使用（隐私模式已隐藏持有者）' : `由「${item.node.lock_holder?.trim()}」独占使用`">已独占</span>
                </template>
                <span v-else-if="deploymentsLoading" class="load-state">正在核对模型占用…</span>
                <template v-else-if="isExclusivelyLocked(item.node)">
                  <span class="load-state load-locked" :title="ui.privacyMask ? '当前由其他任务独占使用（隐私模式已隐藏持有者）' : `当前由「${item.node.lock_holder?.trim()}」独占使用`">{{ ui.privacyMask ? "已独占" : `已独占（${item.node.lock_holder?.trim()}）` }}</span>
                </template>
                <template v-else-if="isSshNode(item.node)">
                  <span class="load-state">空闲常驻</span>
                  <span class="truncate">{{ formatSshEndpoint(item.node, ui.privacyMask) || "零计算单元托管" }}</span>
                </template>
                <span v-else class="load-state">空闲待命</span>
              </div>
            </div>
          </div>
          <div v-if="item.remote !== undefined && missingCloudReadings(item.node)" class="node-vram">
            显存占用待核实
          </div>
          <div v-else class="node-vram" :class="vramTone(vramPct(item))">
            <span>显存 <b v-if="item.totalGb > 0" class="nexus-display">{{ vramPct(item) }}%</b></span>
            <span class="vram-track" aria-hidden="true">
              <span :style="{ width: `${vramPct(item)}%` }" />
            </span>
            <span class="capacity num-tabular">
              <strong>{{ item.usedGb.toFixed(1) }}</strong>
              <template v-if="item.totalGb > 0"> / {{ item.totalGb.toFixed(1) }} GB</template>
              <template v-else> GB · 总量未上报</template>
            </span>
            <span v-if="item.tempC != null" class="node-temp num-tabular">
              <Thermometer aria-hidden="true" /><span class="sr-only">显卡温度</span>{{ item.tempC }}°C
            </span>
          </div>
          <div class="node-actions">
            <button
              type="button"
              title="前往远端工作台查看该显卡实时进程、文件与终端"
              class="node-workbench"
              @click="emit('open-workbench', item.node)"
            >
              <Terminal aria-hidden="true" />
              工作台
            </button>
            <button
              v-if="!item.busyModels.length && item.remote === undefined && !deploymentsLoading && !isExclusivelyLocked(item.node)"
              type="button"
              class="node-pick"
              @click="emit('pick-model', item.node)"
            >
              去挑模型 →
            </button>
            <button
              v-else-if="item.busyModels.length"
              type="button"
              :aria-label="`置顶 ${formatNodeLabel(item.node, ui.privacyMask)} 的模型`"
              :aria-pressed="pinnedId === item.node.id && pinnedMode === item.node.mode"
              :title="pinnedId === item.node.id && pinnedMode === item.node.mode ? '取消置顶并恢复默认顺序' : `将 ${item.busyModels.join('、')} 置顶`"
              class="node-pin"
              @click="emit('toggle-pin', item.node)"
            >
              <Pin :class="{ 'fill-current': pinnedId === item.node.id && pinnedMode === item.node.mode }" aria-hidden="true" />
              {{ pinnedId === item.node.id && pinnedMode === item.node.mode ? "已置顶" : "置顶" }}
            </button>
          </div>
          <div v-if="item.remote !== undefined" class="remote-time">
            <NodeExpiryCountdown :node="item.node" :now-ms="nowMs" show-host-start />
          </div>
        </div>
      </div>
    </div>
  </section>
</template>

<style scoped>
.online-nodes {
  container: nodes / inline-size;
  color: var(--nexus-muted);
  font-size: calc(.75rem * var(--nexus-font-scale));
  line-height: 1.45;
}
.node-header, .node-count, .node-name, .node-source, .node-load, .load-state,
.node-vram, .node-temp, .node-actions, .node-actions button {
  display: flex;
  align-items: center;
  gap: .5rem;
}
.node-header, .node-count, .node-vram { flex-wrap: wrap; row-gap: .25rem; }
.node-header { justify-content: space-between; margin-bottom: .625rem; }
.node-count { gap: .625rem; }
.node-header h2 { font-size: var(--nexus-heading-size); color: var(--nexus-text); font-weight: 650; }
.node-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: var(--nexus-section-gap);
}
.node-summary {
  position: relative;
  container: node / inline-size;
  background-image: radial-gradient(ellipse 12rem 7rem at 0 0, rgb(var(--nexus-accent-rgb) / .08), transparent);
}
.node-summary:only-child { grid-column: 1 / -1; }
.node-summary.pinned {
  border-color: var(--nexus-accent);
  box-shadow: inset 0 0 0 1px var(--nexus-accent), var(--nexus-shadow-card);
}
.node-content {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: .75rem 1rem;
  padding: .875rem 1rem;
}
.node-info {
  display: grid;
  grid-template-columns: 3.125rem minmax(0, 1fr);
  gap: .625rem;
  align-items: center;
}
.node-name { flex-wrap: wrap; row-gap: .125rem; }
.node-name strong {
  min-width: 0;
  overflow-wrap: anywhere;
  font-size: calc(1rem * var(--nexus-font-scale));
  font-weight: 650;
  color: var(--nexus-text);
}
.gpu-type { max-width: 32%; flex-shrink: 0; font-weight: 650; color: var(--nexus-accent); }
.node-source, .node-temp, .load-state { flex: none; gap: .25rem; white-space: nowrap; }
.node-source svg, .node-temp svg, .node-actions svg { width: .9375rem; height: .9375rem; }
.node-load { margin-top: .2rem; color: var(--nexus-secondary); }
.remote-status { margin-top: .2rem; overflow-wrap: anywhere; }
.remote-status div { color: var(--nexus-text); }
.remote-time {
  grid-column: 1 / -1;
  display: flex;
  flex-wrap: wrap;
  gap: .25rem .75rem;
  border-top: 1px solid var(--nexus-border);
  padding-top: .5rem;
  font-variant-numeric: tabular-nums;
}
.load-state { color: var(--nexus-muted); font-weight: 550; gap: .375rem; }
.load-state::before {
  content: "";
  width: .4rem;
  height: .4rem;
  border-radius: 50%;
  background: currentColor;
  box-shadow: 0 0 0 3px color-mix(in srgb, currentColor 10%, transparent);
}
.pinnable .load-state { color: var(--nexus-positive); }
.load-state.load-locked {
  color: #b45309;
  display: inline-block;
  flex: 0 1 auto;
  max-width: 14rem;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: middle;
}
.load-state.load-locked::before {
  display: inline-block;
  margin-right: .375rem;
  vertical-align: middle;
}
html.dark .load-state.load-locked { color: #fcd34d; }
.node-vram {
  --tone: var(--nexus-accent);
  --bar: linear-gradient(90deg, var(--nexus-primary), #369dff);
  grid-column: 1 / -1;
  gap: .375rem .625rem;
  justify-content: space-between;
}
.node-vram.warning { --tone: #a74c04; --bar: #e7981b; }
.node-vram.critical { --tone: #be123c; --bar: #f43f5e; }
html.dark .node-vram.warning { --tone: #fcd34d; }
html.dark .node-vram.critical { --tone: #fda4af; }
.node-vram b { margin-left: .125rem; font-size: var(--nexus-label-size); color: var(--tone); }
.vram-track {
  flex: 1 0 3rem;
  height: .5rem;
  border-radius: 3px;
  overflow: hidden;
  background: var(--nexus-border);
  mask-image: repeating-linear-gradient(90deg, black 0 calc(4% - min(.8%, 2px)), transparent 0 4%);
}
.vram-track > span { display: block; height: 100%; background: var(--bar); }
@media (prefers-reduced-motion: no-preference) {
  .vram-track > span { transition: width .25s; }
}
.capacity { color: var(--nexus-secondary); }
.capacity strong { color: var(--nexus-text); }
.node-temp { border-left: 1px solid var(--nexus-border-strong); padding-left: .625rem; }
.node-actions { grid-area: 1 / 2; }
.node-actions button {
  justify-content: center;
  gap: .3125rem;
  min-height: 2.125rem;
  padding: .375rem .625rem;
  border-radius: var(--nexus-control-radius);
  font-weight: 600;
  color: var(--nexus-accent);
  background: var(--nexus-accent-soft);
  transition: background-color var(--nexus-speed), box-shadow var(--nexus-speed);
}
.node-actions .node-workbench {
  position: relative;
  z-index: 2;
  background: var(--nexus-surface);
  border: 1px solid var(--nexus-border);
  color: var(--nexus-secondary);
  box-shadow: var(--nexus-shadow-control);
}
.node-pin { min-width: calc(3em + 2.5rem); }
.node-actions [aria-pressed="true"] { color: white; background: var(--nexus-primary); }
@media (hover: hover) {
  .pinnable:not(.pinned):hover { border-color: rgb(var(--nexus-accent-rgb) / .55); box-shadow: var(--nexus-shadow-card-hover); }
  .node-actions button:hover { box-shadow: inset 0 0 0 1px rgb(var(--nexus-accent-rgb) / .45); }
}
@container nodes (max-width: 42rem) {
  .node-grid { grid-template-columns: minmax(0, 1fr); gap: .625rem; }
}
@container node (min-width: 50rem) {
  .node-content { grid-template-columns: minmax(0, 1fr) minmax(0, 1.2fr) auto; }
  .node-vram { grid-column: 2; }
  .node-actions { grid-column: 3; }
}
@container node (max-width: 29rem) or (max-width: 32em) {
  .node-content { grid-template-columns: minmax(0, 1fr); padding: .75rem; gap: .625rem; }
  .node-info { grid-template-columns: 2.375rem minmax(0, 1fr); gap: .375rem; }
  .node-name strong { font-size: var(--nexus-label-size); letter-spacing: -.012em; }
  .node-source { font-size: calc(.6875rem * var(--nexus-font-scale)); }
  .node-actions { grid-area: auto; }
  .node-actions button { min-height: 2.75rem; flex: 1; }
  .vram-track { order: 1; flex-basis: 100%; }
}
@container node (max-width: 21rem) {
  .node-name, .node-vram { column-gap: .375rem; }
  .node-source svg { display: none; }
  .node-temp { padding-left: .375rem; }
  .node-actions button { padding-inline: .25rem; }
}
</style>
