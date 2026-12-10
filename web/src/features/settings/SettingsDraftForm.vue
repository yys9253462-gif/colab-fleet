<script setup lang="ts">
import { RotateCcw, Save } from "lucide-vue-next";
import { useSettingsDraft } from "./useSettingsDraft";
import { formatDateTime } from "@/shared/utils/format";

defineProps<{ title: string }>();
const { query, dirty, save, reset, busy } = useSettingsDraft();
</script>

<template>
  <section class="nexus-card space-y-4 p-4 sm:p-5">
    <div class="flex flex-wrap items-center justify-between gap-2">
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
      <fieldset :disabled="busy" class="min-w-0 space-y-4"><slot /></fieldset>
      <div class="flex flex-wrap items-center justify-end gap-2 border-t border-nexus-border pt-3 text-xs">
        <span v-if="dirty" class="mr-auto text-amber-700 dark:text-amber-300">有未保存改动</span>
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
