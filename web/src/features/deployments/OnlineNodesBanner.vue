<script setup lang="ts">
// 每张显卡仅显示一行负载与关联部署。
import { Cpu, Pin, Server, Terminal } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import {
  formatSshEndpoint,
  isSshNode,
  nodeSourceBadgeClass,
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
}

defineProps<{
  items: MergedNodeStatus[];
  idleCount: number;
  pinnedId?: string;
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

function vramBarTone(pct: number): string {
  if (pct > 92) return "bg-rose-500";
  if (pct > 78) return "bg-amber-400";
  return "bg-emerald-500";
}
</script>

<template>
  <div v-if="items.length > 0" class="nexus-card space-y-2.5 p-3 text-xs sm:p-4">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="inline-flex items-center gap-2 text-sm font-semibold text-nexus-text">
        <Cpu class="h-4 w-4 text-nexus-accent" />
        在线显卡 <span class="num-tabular text-xs font-medium text-nexus-muted">共 {{ items.length }} 张 · 空闲 {{ idleCount }} 张</span>
      </span>
      <span v-if="items.length > idleCount" class="text-xs text-nexus-muted" role="status">
        {{ pinnedId
          ? hasPinnedResults ? "所选显卡的模型已置顶，再次点击取消" : "当前筛选下没有这张显卡的模型"
          : "点击显卡，将该卡上的模型置顶" }}
      </span>
    </div>
    <div class="node-grid grid gap-3">
      <div
        v-for="item in items"
        :key="item.node.id"
        class="node-summary relative grid min-w-0 items-center gap-3 rounded-xl border px-3.5 py-3 transition-colors"
        :class="pinnedId === item.node.id
          ? 'border-nexus-accent bg-nexus-accent-soft ring-1 ring-inset ring-nexus-accent/15'
          : item.busyModels.length ? 'border-nexus-border bg-nexus-bg hover:border-nexus-accent/50'
          : 'border-nexus-border bg-nexus-bg'"
      >
        <div class="min-w-0 space-y-1.5">
          <div class="flex flex-wrap items-center gap-x-1.5 gap-y-0.5">
            <span
              class="inline-flex shrink-0 items-center gap-1 rounded-full border px-1.5 py-0.5 text-[10px] font-semibold"
              :class="nodeSourceBadgeClass(item.node)"
            >
              <Server v-if="isSshNode(item.node)" class="h-2.5 w-2.5" />
              {{ nodeSourceShortLabel(item.node) }}
            </span>
            <span class="truncate font-semibold text-nexus-text" :title="item.node.name">{{ item.node.name }}</span>
            <span class="nexus-display ml-auto text-sm font-semibold text-nexus-secondary">
              {{ item.usedGb.toFixed(1) }} / {{ item.totalGb.toFixed(1) }} GB
              <template v-if="item.tempC"> · {{ item.tempC }}°C</template>
            </span>
          </div>
          <div class="h-1.5 w-full overflow-hidden rounded-full bg-nexus-border">
            <div
              class="h-full rounded-full transition-all duration-300"
              :class="vramBarTone(vramPct(item))"
              :style="{ width: `${Math.max(item.usedGb > 0 ? 4 : 0, vramPct(item))}%` }"
            />
          </div>
          <div
            class="truncate text-xs text-nexus-muted"
            :title="item.busyModels.join('、')"
          >
            <span v-if="item.busyModels.length" class="mr-1 inline-block h-1.5 w-1.5 rounded-full bg-emerald-500 align-middle" aria-hidden="true" />
            <template v-if="item.busyModels.length > 1">
              运行中（{{ item.busyModels.length }} 个模型）· {{ item.busyModels.join(" + ") }}
            </template>
            <template v-else-if="item.busyModels.length === 1">
              运行中 · {{ item.busyModels[0] }}
            </template>
            <template v-else-if="isSshNode(item.node)">
              空闲常驻 · {{ formatSshEndpoint(item.node, ui.privacyMask) || "零计算单元托管" }}
            </template>
            <template v-else>
              空闲待命
            </template>
          </div>
        </div>
        <div class="flex flex-wrap items-center justify-end gap-2">
          <button
            type="button"
            title="前往远端工作台查看该显卡实时进程、文件与终端"
            class="nexus-btn-secondary relative z-10 min-h-11 flex-1 sm:min-h-8 sm:flex-none sm:px-2 sm:py-1"
            @click="emit('open-workbench', item.node)"
          >
            <Terminal class="h-3 w-3" />
            工作台
          </button>
          <button
            v-if="item.busyModels.length === 0"
            type="button"
            class="nexus-btn-secondary min-h-11 flex-1 text-nexus-accent sm:min-h-8 sm:flex-none sm:px-2 sm:py-1"
            @click="emit('pick-model', item.node)"
          >
            去挑模型 →
          </button>
          <!-- 扩大原生按钮的命中区，工作台保留自己的点击与键盘操作。 -->
          <button
            v-else
            type="button"
            :aria-label="`置顶 ${item.node.name} 的模型`"
            :aria-pressed="pinnedId === item.node.id"
            :title="pinnedId === item.node.id ? '取消置顶并恢复默认顺序' : `置顶模型：${item.busyModels.join('、')}`"
            class="inline-flex min-h-11 flex-1 items-center justify-center gap-1 whitespace-nowrap rounded-lg px-2 font-medium text-nexus-accent after:absolute after:inset-0 after:rounded-xl aria-pressed:bg-[var(--nexus-primary)] aria-pressed:text-white sm:min-h-8 sm:flex-none"
            @click="emit('toggle-pin', item.node)"
          >
            <Pin class="h-3.5 w-3.5" :class="{ 'fill-current': pinnedId === item.node.id }" aria-hidden="true" />
            {{ pinnedId === item.node.id ? "已置顶" : "置顶" }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.node-grid { grid-template-columns: repeat(auto-fit, minmax(min(100%, 29rem), 1fr)); }
.node-summary { grid-template-columns: minmax(0, 1fr) auto; container-type: inline-size; }
@container (max-width: 28rem) {
  .node-summary > div { grid-column: 1/-1; }
  .node-summary > div:last-child { justify-content: space-between; }
}
</style>
