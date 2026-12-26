<script setup lang="ts">
import { Clock3, Cpu, Globe, RotateCcw, Save, Settings } from "lucide-vue-next";
import { useSettingsDraft } from "./useSettingsDraft";
import { formatDateTime } from "@/shared/utils/format";

defineProps<{ title: string; kind?: "compute" | "proxy" }>();
const { query, dirty, changedSections, save, reset, busy } = useSettingsDraft();
</script>

<template>
  <section class="draft-panel nexus-card flex min-w-0 flex-col gap-4 p-4 sm:p-5">
    <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
      <div class="setting-title">
        <span class="setting-mark" :class="kind" aria-hidden="true">
          <Cpu v-if="kind === 'compute'" /><Globe v-else-if="kind === 'proxy'" /><Settings v-else />
        </span>
        <h3 class="text-sm font-semibold text-nexus-text">{{ title }}</h3>
      </div>
      <span v-if="query.data.value?.updated_at" class="last-saved num-tabular">
        <Clock3 aria-hidden="true" />最近保存 {{ formatDateTime(query.data.value.updated_at) }}
      </span>
    </div>
    <div v-if="query.isError.value" role="alert" class="flex flex-wrap items-center gap-2 text-sm text-rose-600 dark:text-rose-300">
      <span>读取系统设置失败：{{ query.error.value?.message }}</span>
      <button type="button" class="nexus-btn-secondary" @click="query.refetch()">重试</button>
    </div>
    <div v-else-if="!query.data.value" role="status" class="space-y-3 text-sm text-nexus-muted">
      <p>正在读取系统设置…</p>
      <div class="nexus-skeleton h-10" />
      <div class="nexus-skeleton h-16" />
    </div>
    <template v-else>
      <fieldset :disabled="busy" class="min-w-0 flex-1 space-y-4"><slot /></fieldset>
      <div class="draft-actions">
        <span v-if="dirty" role="status" class="mr-auto rounded-md bg-amber-500/10 px-2 py-1 text-amber-800 dark:text-amber-300">
          有未保存改动{{ changedSections.length ? `（含：${changedSections.join("、")}）` : "" }}
        </span>
        <span v-else class="draft-hint">站点、显卡保活和默认代理共用一份草稿</span>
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
.draft-panel { container: draft / inline-size; }
.draft-panel fieldset { margin: 0; border: 0; padding: 0; }
.last-saved, .draft-actions {
  display: flex;
  align-items: center;
  flex-wrap: wrap;
  gap: .5rem;
  color: var(--nexus-muted);
  font-size: var(--panel-small);
}
.last-saved svg { width: 1.12em; height: 1.12em; }
.draft-actions {
  justify-content: end;
  border-top: 1px solid var(--nexus-border);
  padding-top: .875rem;
}
.draft-hint { margin-right: auto; }
.draft-actions .nexus-btn-primary:enabled { box-shadow: var(--nexus-shadow-glow); }
@container draft (max-width: 28rem) {
  .draft-actions span { flex-basis: 100%; }
  .draft-actions button { flex: 1 1 auto; }
}
</style>
