<script setup lang="ts">
import { RotateCcw, Save } from "lucide-vue-next";
import { useSettingsDraft } from "./useSettingsDraft";
import { formatDateTime } from "@/shared/utils/format";

defineProps<{ title: string }>();
const { query, dirty, save, reset, busy } = useSettingsDraft();
</script>

<template>
  <section class="draft-panel nexus-card flex min-w-0 flex-col gap-4 p-4 sm:p-5">
    <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
      <h3 class="text-sm font-semibold text-nexus-text">{{ title }}</h3>
      <span v-if="query.data.value?.updated_at" class="num-tabular text-xs text-nexus-muted">
        最近保存：{{ formatDateTime(query.data.value.updated_at) }}
      </span>
    </div>
    <div v-if="query.isError.value" role="alert" class="flex flex-wrap items-center gap-2 text-sm text-rose-600 dark:text-rose-300">
      <span>读取系统设置失败：{{ query.error.value?.message }}</span>
      <button type="button" class="nexus-btn-secondary" @click="query.refetch()">重试</button>
    </div>
    <p v-else-if="!query.data.value" role="status" class="text-sm text-nexus-muted">正在读取系统设置…</p>
    <template v-else>
      <fieldset :disabled="busy" class="min-w-0 flex-1 space-y-4"><slot /></fieldset>
      <div class="flex flex-wrap items-center justify-end gap-2 border-t border-nexus-border pt-3 text-xs">
        <span v-if="dirty" role="status" class="mr-auto rounded-md bg-amber-500/10 px-2 py-1 text-amber-800 dark:text-amber-300">有未保存改动</span>
        <button v-if="dirty" type="button" :disabled="busy" class="nexus-btn-secondary" @click="reset">
          <RotateCcw class="h-3.5 w-3.5" />还原更改
        </button>
        <button type="button" :disabled="busy || !dirty" class="nexus-btn-primary" @click="save.mutate()">
          <Save class="h-3.5 w-3.5" />{{ save.isPending.value ? "保存中…" : "保存设置" }}
        </button>
      </div>
    </template>
  </section>
</template>

<style scoped>
.draft-panel :deep(fieldset > label:has(input[type="checkbox"])) {
  align-items: flex-start;
  padding: 12px;
  border: 1px solid var(--nexus-border);
  border-radius: 12px;
  background: rgb(var(--nexus-elevated-rgb) / .48);
}
.draft-panel :deep(fieldset > label:has(input:checked)) {
  background: var(--nexus-accent-soft);
  border-color: rgb(var(--nexus-accent-rgb) / .24);
}
@media (max-width: 479px) {
  .draft-panel [role="status"] { flex-basis: 100%; }
  .draft-panel > div:last-child > button { flex: 1 1 auto; }
}
</style>
