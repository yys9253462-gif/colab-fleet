<script setup lang="ts">
// 多国家区域并发抢卡选择器子组件（延迟色点、单号并发区域数调节与未选国家防退化提醒）
import { AlertTriangle, Check, Gauge, Globe, ShieldCheck } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import RegionFlag from "@/shared/components/RegionFlag.vue";
import { formatLatencyMs } from "@/shared/utils/format";

type RegionItem = NonNullable<components["schemas"]["OverviewOut"]["regions"]>[number];

const props = withDefaults(
  defineProps<{
    regions: RegionItem[];
    inputError: string;
    multiRegionEnabled: boolean;
    hasNativeCli: boolean;
    regionCodes: string[];
    includeDirectRegion: boolean;
    regionProbeConcurrency?: number;
    autoKeepAlive: boolean;
  }>(),
  { regionProbeConcurrency: 3 }
);

const emit = defineEmits<{
  (e: "update:multiRegionEnabled", val: boolean): void;
  (e: "toggle-region", code: string): void;
  (e: "select-recommended"): void;
  (e: "update:includeDirectRegion", val: boolean): void;
  (e: "update:regionProbeConcurrency", val: number): void;
  (e: "update:autoKeepAlive", val: boolean): void;
  (e: "manage-proxies"): void;
}>();

const CONCURRENCY_OPTIONS = [1, 2, 3, 4, 5, 6] as const;

function latencyDotClass(r: RegionItem): string {
  if (r.healthy_nodes <= 0) return "bg-rose-500";
  const ms = r.best_latency_ms || 0;
  if (ms > 0 && ms < 600) return "bg-emerald-500";
  if (ms > 0 && ms < 1500) return "bg-amber-400";
  return "bg-rose-500";
}
</script>

<template>
  <div class="space-y-3 rounded-2xl border border-nexus-border bg-nexus-elevated/65 p-3.5">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <label class="inline-flex cursor-pointer select-none items-center gap-2 text-xs font-semibold text-nexus-text">
        <input
          :checked="props.multiRegionEnabled"
          type="checkbox"
          class="h-4 w-4 rounded accent-blue-600"
          @change="emit('update:multiRegionEnabled', ($event.target as HTMLInputElement).checked)"
        />
        <Globe class="h-3.5 w-3.5 text-blue-500" />
        多国家区域并发抢卡
      </label>
      <div class="flex items-center gap-2.5 text-[11px]">
        <button
          v-if="props.regions.length > 0 && props.multiRegionEnabled"
          type="button"
          class="font-medium text-blue-600 transition hover:underline dark:text-blue-400"
          @click="emit('select-recommended')"
        >
          全选推荐
        </button>
        <button type="button" class="text-nexus-muted transition hover:text-nexus-text" @click="emit('manage-proxies')">
          管理订阅 →
        </button>
      </div>
    </div>

    <div v-if="props.multiRegionEnabled" class="space-y-2.5">
      <p class="text-[11px] text-nexus-muted">所选地区是请求出口，实际机房由 Colab 分配。</p>
      <p v-if="props.inputError" role="alert" class="text-xs text-amber-700 dark:text-amber-300">{{ props.inputError }}</p>
      <div v-if="props.regions.length === 0" class="rounded-xl border border-dashed border-nexus-border px-3 py-2 text-[11px] leading-relaxed text-nexus-muted">
        尚无可选代理地区。{{ props.includeDirectRegion ? "当前将使用本机直连。" : "" }}可到「代理节点池」导入订阅。
      </div>
      <template v-else>
        <div class="flex flex-wrap gap-1.5">
          <button
            v-for="r in props.regions"
            :key="r.region_code"
            type="button"
            :aria-pressed="props.regionCodes.includes(r.region_code)"
            class="inline-flex items-center gap-1.5 rounded-xl border px-2.5 py-1.5 text-[11px] transition-all"
            :class="
              props.regionCodes.includes(r.region_code)
                ? 'border-emerald-500/50 bg-emerald-500/12 font-medium text-emerald-700 shadow-sm dark:text-emerald-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:border-blue-500/35 hover:text-nexus-text'
            "
            @click="emit('toggle-region', r.region_code)"
          >
            <span class="h-1.5 w-1.5 shrink-0 rounded-full" :class="latencyDotClass(r)" />
            <RegionFlag :code="r.region_code" size="xs" />
            <span class="whitespace-nowrap">{{ r.region_label }}</span>
            <span class="rounded bg-black/5 px-1 py-[2px] font-mono text-[10px] opacity-85 num-tabular dark:bg-white/10">
              {{ r.healthy_nodes > 0 ? formatLatencyMs(r.best_latency_ms) : `${r.enabled_nodes}点` }}
            </span>
            <Check v-if="props.regionCodes.includes(r.region_code)" class="h-3 w-3 shrink-0 text-emerald-500" />
          </button>
        </div>

        <!-- 防静默退化提醒：开启多区域但未勾选任何国家 -->
        <div
          v-if="props.regionCodes.length === 0 && props.includeDirectRegion"
          class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-amber-500/35 bg-amber-500/10 px-3 py-2 text-[11px] text-amber-800 dark:text-amber-200"
        >
          <span class="inline-flex items-center gap-1.5">
            <AlertTriangle class="h-3.5 w-3.5 shrink-0" />
            已允许本机直连。本次将从服务器直接申请。
          </span>
          <button
            type="button"
            class="rounded-lg bg-amber-600 px-2.5 py-0.5 text-[10px] font-semibold text-white transition hover:bg-amber-500"
            @click="emit('select-recommended')"
          >
            一键全选推荐
          </button>
        </div>

        <!-- 单号并发探测区域数（1~6） -->
        <div class="flex flex-wrap items-center justify-between gap-2 rounded-xl border border-nexus-border/75 bg-nexus-surface/70 px-3 py-2">
          <span class="inline-flex items-center gap-1.5 text-[11px] font-medium text-nexus-text">
            <Gauge class="h-3.5 w-3.5 text-indigo-500" />
            {{ props.hasNativeCli ? "每号每轮出口数" : "单号并发区域数" }}
          </span>
          <div class="inline-flex items-center gap-1.5 sm:gap-1">
            <button
              v-for="num in CONCURRENCY_OPTIONS"
              :key="num"
              type="button"
              :aria-pressed="props.regionProbeConcurrency === num"
              class="num-tabular flex h-9 w-9 items-center justify-center rounded-lg border text-xs font-semibold transition sm:h-7 sm:w-7 sm:text-[11px]"
              :class="
                props.regionProbeConcurrency === num
                  ? 'border-blue-500/50 bg-gradient-to-b from-blue-600 to-indigo-600 text-white shadow-sm'
                  : 'border-nexus-border bg-nexus-elevated text-nexus-muted hover:border-blue-500/40 hover:text-nexus-text'
              "
              :title="props.hasNativeCli ? `每个账号每轮最多尝试 ${num} 个出口` : `单个账号同时探测 ${num} 个国家/区域`"
              @click="emit('update:regionProbeConcurrency', num)"
            >
              {{ num }}
            </button>
          </div>
        </div>
        <p v-if="props.hasNativeCli" class="text-[11px] leading-relaxed text-nexus-muted">
          同一 CLI 账号按顺序尝试出口，不同账号可同时申请。遇到待核对的回执，本次任务会暂停派发新申请。
        </p>
      </template>
    </div>

    <div class="flex flex-wrap items-center justify-between gap-2 border-t border-nexus-border/70 pt-2.5 text-[11px] text-nexus-muted">
      <label v-if="props.multiRegionEnabled" class="inline-flex cursor-pointer select-none items-center gap-1.5 hover:text-nexus-text">
        <input
          :checked="props.includeDirectRegion"
          type="checkbox"
          class="h-3.5 w-3.5 rounded accent-blue-600"
          @change="emit('update:includeDirectRegion', ($event.target as HTMLInputElement).checked)"
        />
        并发富余时保留本机直连
      </label>
      <span v-else class="text-[11px] text-nexus-muted">当前使用本机直连探测</span>

      <label class="inline-flex cursor-pointer select-none items-center gap-1.5 font-medium text-nexus-text">
        <input
          :checked="props.autoKeepAlive"
          type="checkbox"
          class="h-3.5 w-3.5 rounded accent-emerald-600"
          @change="emit('update:autoKeepAlive', ($event.target as HTMLInputElement).checked)"
        />
        <ShieldCheck class="h-3.5 w-3.5 text-emerald-500" />
        胜出自动保活
      </label>
    </div>
  </div>
</template>
