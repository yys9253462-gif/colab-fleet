<script setup lang="ts">
import { ArrowDown, ArrowUp, X } from "lucide-vue-next";
import { GPU_TIERS } from "./useRacerDraft";

defineProps<{ numericInputError: string }>();
const gpuPriority = defineModel<string[]>("gpuPriority", { required: true });
const minVramGB = defineModel<number | "">("minVramGB", { required: true });
const intervalSeconds = defineModel<number>("intervalSeconds", { required: true });
const maxAttempts = defineModel<number>("maxAttempts", { required: true });

function gpuTierIndex(id: string): number {
  return gpuPriority.value.indexOf(id);
}

function toggleGpuTier(id: string): void {
  const idx = gpuPriority.value.indexOf(id);
  const next = [...gpuPriority.value];
  if (idx >= 0) next.splice(idx, 1);
  else next.push(id);
  gpuPriority.value = next;
}

function moveGpuTier(id: string, delta: -1 | 1): void {
  const idx = gpuPriority.value.indexOf(id);
  const next = idx + delta;
  if (idx < 0 || next < 0 || next >= gpuPriority.value.length) return;
  const copy = [...gpuPriority.value];
  [copy[idx], copy[next]] = [copy[next], copy[idx]];
  gpuPriority.value = copy;
}
</script>

<template>
  <div class="space-y-2.5">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <span class="inline-flex items-center gap-2 text-sm font-semibold text-nexus-text">
        <span class="num-tabular inline-flex h-6 w-6 items-center justify-center rounded-md bg-nexus-accent-soft text-xs text-nexus-accent">01</span>
        显卡档位优先级
      </span>
      <span class="text-xs text-nexus-muted">点击勾选 · 可下方调序</span>
    </div>

    <div class="gpu-priorities grid grid-cols-2 gap-2.5">
      <button
        v-for="tier in GPU_TIERS"
        :key="tier.id"
        type="button"
        :aria-pressed="gpuTierIndex(tier.id) >= 0"
        class="gpu-priority group relative flex min-w-0 flex-col items-start justify-between gap-2 rounded-xl border p-3 text-left transition-colors"
        :class="
          gpuTierIndex(tier.id) >= 0
            ? 'border-nexus-accent/70 bg-nexus-accent-soft'
            : 'border-nexus-border bg-nexus-surface hover:border-nexus-accent/50 hover:bg-nexus-elevated/40'
        "
        @click="toggleGpuTier(tier.id)"
      >
        <div class="flex w-full flex-wrap items-center justify-between gap-1">
          <span
            class="nexus-display min-w-0 break-words text-base font-semibold [overflow-wrap:anywhere]"
            :class="gpuTierIndex(tier.id) >= 0 ? 'text-nexus-accent' : 'text-nexus-text'"
          >
            {{ tier.shortName }}
          </span>
          <span
            v-if="gpuTierIndex(tier.id) >= 0"
            class="priority-rank nexus-display inline-flex h-5 min-w-6 items-center justify-center rounded-md px-1.5 text-xs font-semibold"
          >
            #{{ gpuTierIndex(tier.id) + 1 }}
          </span>
          <span
            v-else
            class="shrink-0 text-xs font-medium text-nexus-muted"
          >
            {{ tier.badge }}
          </span>
        </div>
        <span class="num-tabular text-xs text-nexus-secondary">显存 {{ tier.vram }}</span>
      </button>
    </div>

    <!-- 选中顺序微调条 -->
    <div v-if="gpuPriority.length > 0" class="grid grid-cols-1 gap-1 rounded-xl border border-nexus-border bg-nexus-elevated/50 p-2">
      <span class="pl-1 text-xs font-medium text-nexus-muted">顺序：</span>
      <div
        v-for="(tid, idx) in gpuPriority"
        :key="tid"
        class="num-tabular flex min-w-0 flex-wrap items-center rounded-lg border border-nexus-border bg-nexus-surface pl-2 text-xs text-nexus-text"
      >
        <span class="mr-2 font-semibold text-nexus-accent">#{{ idx + 1 }}</span>
        <span class="mr-auto min-w-0 break-words font-medium">{{ tid }}</span>
        <button
          type="button"
          :disabled="idx === 0"
          title="上移优先级"
          aria-label="上移优先级"
          class="inline-flex h-11 w-11 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-sky-500 disabled:opacity-25 sm:h-8 sm:w-8"
          @click="moveGpuTier(tid, -1)"
        >
          <ArrowUp class="h-3.5 w-3.5" />
        </button>
        <button
          type="button"
          :disabled="idx === gpuPriority.length - 1"
          title="下移优先级"
          aria-label="下移优先级"
          class="inline-flex h-11 w-11 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-nexus-elevated hover:text-sky-500 disabled:opacity-25 sm:h-8 sm:w-8"
          @click="moveGpuTier(tid, 1)"
        >
          <ArrowDown class="h-3.5 w-3.5" />
        </button>
        <button
          type="button"
          title="移出队列"
          aria-label="移出队列"
          class="inline-flex h-11 w-11 items-center justify-center rounded-lg text-nexus-muted transition hover:bg-rose-500/10 hover:text-rose-500 sm:h-8 sm:w-8"
          @click="toggleGpuTier(tid)"
        >
          <X class="h-3.5 w-3.5" />
        </button>
      </div>
    </div>

    <div class="grid grid-cols-2 gap-3 pt-0.5 sm:grid-cols-3 [&>div]:min-w-0">
      <div>
        <label for="racer-min-vram" class="mb-1 block text-xs font-semibold text-nexus-secondary">最低显存</label>
        <div class="relative">
          <input id="racer-min-vram" v-model.number="minVramGB" type="number" min="0" max="128" step="any"
            aria-describedby="racer-min-vram-hint" class="nexus-input num-tabular pl-2 pr-8 max-sm:min-h-11" />
          <span class="pointer-events-none absolute right-2.5 top-1/2 -translate-y-1/2 text-xs text-nexus-muted">GB</span>
        </div>
        <span id="racer-min-vram-hint" class="text-xs text-nexus-muted">0 或留空均不限</span>
      </div>
      <div>
        <label for="racer-interval" class="mb-1 block text-xs font-semibold text-nexus-secondary">轮询间隔</label>
        <div class="relative">
          <input id="racer-interval" v-model.number="intervalSeconds" type="number" min="1" max="3600" step="any" class="nexus-input num-tabular pl-2 pr-8 max-sm:min-h-11" />
          <span class="pointer-events-none absolute right-2.5 top-1/2 -translate-y-1/2 text-xs text-nexus-muted">秒</span>
        </div>
      </div>
      <div>
        <label for="racer-rounds" class="mb-1 block text-xs font-semibold text-nexus-secondary">最大轮数</label>
        <div class="relative">
          <input id="racer-rounds" v-model.number="maxAttempts" type="number" min="0" max="100000" step="1" class="nexus-input num-tabular pl-2 pr-2 max-sm:min-h-11" />
          <span class="text-xs text-nexus-muted">0=持续</span>
        </div>
      </div>
    </div>
    <p v-if="numericInputError" role="alert" class="text-xs text-rose-600 dark:text-rose-400">{{ numericInputError }}</p>
  </div>
</template>

<style scoped>
.priority-rank { background: var(--nexus-primary); color: white; }
.gpu-priority[aria-pressed="true"] {
  box-shadow: inset 0 0 0 1px rgb(var(--nexus-accent-rgb) / .14);
}
@container (min-width: 35rem) {
  .gpu-priorities { grid-template-columns: repeat(3, minmax(0, 1fr)); }
}
@container (max-width: 23rem) {
  .gpu-priority { padding: .625rem; gap: .25rem; }
}
</style>
