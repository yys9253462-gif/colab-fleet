<script setup lang="ts">
// 在线显卡算力态势横幅子组件（区分自有主机与云端卡、精确合并同卡多模型数量、3px 三色显存微水位条与一键直达工作台）
import { Cpu, Server, Terminal } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import StatusBadge from "@/shared/components/StatusBadge.vue";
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
}>();

const emit = defineEmits<{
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
  <div v-if="items.length > 0" class="nexus-card space-y-2 rounded-2xl p-3 text-xs sm:space-y-2.5 sm:p-4">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="inline-flex items-center gap-1.5 font-semibold text-nexus-text">
        <Cpu class="h-4 w-4 text-sky-500" />
        在线显卡算力态势（共 {{ items.length }} 张 · 空闲 {{ idleCount }} 张）
      </span>
      <span class="hidden text-[11px] text-nexus-muted sm:inline">已精确对齐单卡真实显存与同卡多模型负载；部署默认优先锁定空闲卡</span>
    </div>
    <div class="grid grid-cols-1 gap-2.5 md:grid-cols-2">
      <div
        v-for="item in items"
        :key="item.node.id"
        class="flex flex-col justify-between gap-2 rounded-xl border border-nexus-border bg-nexus-elevated px-3.5 py-2.5 sm:flex-row sm:items-center"
      >
        <div class="min-w-0 flex-1 space-y-1">
          <div class="flex flex-wrap items-center gap-x-1.5 gap-y-0.5">
            <span
              class="inline-flex shrink-0 items-center gap-1 rounded-full border px-1.5 py-0.5 text-[10px] font-semibold"
              :class="nodeSourceBadgeClass(item.node)"
            >
              <Server v-if="isSshNode(item.node)" class="h-2.5 w-2.5" />
              {{ nodeSourceShortLabel(item.node) }}
            </span>
            <span class="truncate font-semibold text-nexus-text" :title="item.node.name">{{ item.node.name }}</span>
            <span class="whitespace-nowrap font-mono text-[11px] text-nexus-muted tabular-nums">
              {{ item.usedGb.toFixed(1) }}/{{ item.totalGb.toFixed(1) }} GB
              <template v-if="item.tempC"> · {{ item.tempC }}°C</template>
            </span>
          </div>
          <!-- 3px 三色显存微水位条（绿 ≤78% / 琥珀 78~92% / 红 >92%） -->
          <div class="h-[3px] w-full overflow-hidden rounded-full bg-slate-200/80 dark:bg-slate-800">
            <div
              class="h-full rounded-full transition-all duration-300"
              :class="vramBarTone(vramPct(item))"
              :style="{ width: `${Math.max(item.usedGb > 0 ? 4 : 0, vramPct(item))}%` }"
            />
          </div>
          <div
            class="truncate text-[11px] text-nexus-muted"
            :title="item.busyModels.join('、')"
          >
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
              空闲待命 · 显存充裕
            </template>
          </div>
        </div>
        <div class="flex shrink-0 items-center gap-1.5 self-start sm:self-auto">
          <button
            type="button"
            title="前往远端工作台查看该显卡实时进程、文件与终端"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1.5 text-[11px] font-medium text-nexus-muted transition hover:border-sky-500/45 hover:text-sky-600 dark:hover:text-sky-400 sm:min-h-0 sm:px-2 sm:py-1"
            @click="emit('open-workbench', item.node)"
          >
            <Terminal class="h-3 w-3" />
            工作台
          </button>
          <button
            v-if="item.busyModels.length === 0"
            type="button"
            class="min-h-[36px] shrink-0 rounded-lg bg-emerald-600 px-2.5 py-1.5 text-[11px] font-semibold text-white hover:bg-emerald-500 sm:min-h-0 sm:py-1"
            @click="emit('pick-model', item.node)"
          >
            去挑模型 →
          </button>
          <StatusBadge
            v-else
            tone="success"
            dot
            :label="item.busyModels.length > 1 ? `服务中 · ${item.busyModels.length} 模型` : '服务中'"
            size="xs"
          />
        </div>
      </div>
    </div>
  </div>
</template>
