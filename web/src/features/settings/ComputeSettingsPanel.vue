<script setup lang="ts">
import StatusBadge from "@/shared/components/StatusBadge.vue";
import SettingsDraftForm from "./SettingsDraftForm.vue";
import { useSettingsDraft } from "./useSettingsDraft";

const { form } = useSettingsDraft();

function formatSecondsHint(seconds: number): string {
  if (!Number.isFinite(seconds) || seconds <= 0) return "";
  if (seconds < 60) return `${Math.round(seconds)} 秒`;
  const mins = seconds / 60;
  if (mins < 60) return `约 ${Number.isInteger(mins) ? mins : mins.toFixed(1)} 分钟`;
  const hours = mins / 60;
  return `约 ${Number.isInteger(hours) ? hours : hours.toFixed(1)} 小时`;
}
</script>

<template>
  <SettingsDraftForm title="运行模式与自动化周期">
    <div class="grid grid-cols-1 gap-3 sm:grid-cols-2">
      <button
        type="button"
        class="flex min-w-0 flex-col items-start rounded-xl border p-4 text-left transition"
        :class="
          form.mode === 'live'
            ? 'border-emerald-500/55 bg-emerald-500/10 ring-1 ring-emerald-500/20'
            : 'border-nexus-border bg-nexus-elevated/45 hover:border-emerald-500/35'
        "
        :aria-pressed="form.mode === 'live'"
        @click="form.mode = 'live'"
      >
        <div class="flex w-full flex-wrap items-center justify-between gap-2">
          <span class="text-sm font-semibold text-nexus-text">真实云端模式</span>
          <StatusBadge v-if="form.mode === 'live'" tone="success" label="当前选中" size="xs" />
        </div>
        <p class="mt-2 text-xs leading-relaxed text-nexus-secondary">
          连接真实云端算力与自有显卡主机，开启官方实时燃速校准与自动对账。
        </p>
      </button>

      <button
        type="button"
        class="flex min-w-0 flex-col items-start rounded-xl border p-4 text-left transition"
        :class="
          form.mode === 'simulation'
            ? 'border-amber-500/55 bg-amber-500/10 ring-1 ring-amber-500/20'
            : 'border-nexus-border bg-nexus-elevated/45 hover:border-amber-500/35'
        "
        :aria-pressed="form.mode === 'simulation'"
        @click="form.mode = 'simulation'"
      >
        <div class="flex w-full flex-wrap items-center justify-between gap-2">
          <span class="text-sm font-semibold text-nexus-text">仿真演练模式</span>
          <StatusBadge v-if="form.mode === 'simulation'" tone="warning" label="当前选中" size="xs" />
        </div>
        <p class="mt-2 text-xs leading-relaxed text-nexus-secondary">
          全链路本地仿真演练，不触碰真实云端算力额度，适合教学与压测验收。
        </p>
      </button>
    </div>
    <div class="grid grid-cols-1 gap-4 md:grid-cols-2">
      <div>
        <div class="mb-2 flex flex-wrap items-center justify-between gap-1 text-xs">
          <label for="settings-keep-alive" class="text-nexus-muted">云端显卡默认保活心跳周期（秒，60 ~ 1800）</label>
          <span v-if="form.keep_alive_default_interval_seconds >= 60" class="num-tabular shrink-0 rounded-md bg-nexus-accent-soft px-2 py-0.5 text-xs text-nexus-accent">
            {{ formatSecondsHint(form.keep_alive_default_interval_seconds) }}
          </span>
        </div>
        <input
          id="settings-keep-alive"
          v-model.number="form.keep_alive_default_interval_seconds"
          type="number"
          min="60"
          max="1800"
          class="nexus-input font-mono num-tabular"
        />
      </div>

      <div>
        <div class="mb-2 flex flex-wrap items-center justify-between gap-1 text-xs">
          <label for="settings-reconcile" class="text-nexus-muted">官方账单与余额自动对账周期（秒，60 ~ 86400）</label>
          <span v-if="form.billing_reconcile_interval_seconds >= 60" class="num-tabular shrink-0 rounded-md bg-nexus-accent-soft px-2 py-0.5 text-xs text-nexus-accent">
            {{ formatSecondsHint(form.billing_reconcile_interval_seconds) }}
          </span>
        </div>
        <input
          id="settings-reconcile"
          v-model.number="form.billing_reconcile_interval_seconds"
          type="number"
          min="60"
          max="86400"
          class="nexus-input font-mono num-tabular"
        />
      </div>
    </div>
  </SettingsDraftForm>
</template>
