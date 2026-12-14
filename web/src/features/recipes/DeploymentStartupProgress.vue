<script setup lang="ts">
import { Cpu, Download, Layers } from "lucide-vue-next";
import type { StartupDisplay } from "./vramEstimate";

defineProps<{ progress: StartupDisplay }>();

const icons = { downloading: Download, loading: Layers, compiling: Cpu };
</script>

<template>
  <div data-testid="startup-progress" class="min-w-0 space-y-2 text-xs text-nexus-text">
    <div class="flex flex-wrap items-baseline justify-between gap-x-3 gap-y-1">
      <span class="inline-flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
        <span class="inline-flex items-center gap-1.5 font-semibold">
          <component :is="icons[progress.phase]" class="size-3.5 text-nexus-accent" aria-hidden="true" />
          {{ progress.title }}
        </span>
        <span v-if="progress.summaryText" class="tabular-nums text-nexus-secondary [overflow-wrap:anywhere]">
          {{ progress.summaryText }}
        </span>
      </span>
      <span v-if="progress.percent !== null" class="font-mono font-semibold tabular-nums text-nexus-accent">
        {{ progress.percent }}%{{ progress.speedText ? ` · ${progress.speedText}` : "" }}
      </span>
      <span v-else class="text-[11px] text-nexus-muted">
        {{ progress.speedText ? `${progress.speedText} · ` : "" }}未上报百分比
      </span>
    </div>
    <div
      role="progressbar"
      :aria-label="progress.title"
      aria-valuemin="0"
      aria-valuemax="100"
      :aria-valuenow="progress.percent ?? undefined"
      class="h-1.5 overflow-hidden rounded-full bg-slate-300/65 dark:bg-slate-700"
    >
      <div
        v-if="progress.percent !== null"
        :key="progress.phase"
        class="h-full rounded-full bg-gradient-to-r from-sky-500 to-indigo-500 motion-safe:transition-[width]"
        :style="{ width: `${progress.percent}%` }"
      />
    </div>
  </div>
</template>
