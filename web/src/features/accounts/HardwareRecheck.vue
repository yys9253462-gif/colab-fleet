<script setup lang="ts">
import { RefreshCw } from "lucide-vue-next";
import { computed } from "vue";
import { formatDateTime } from "@/shared/utils/format";
import { syncWaitSeconds } from "./manualSync";

const props = defineProps<{ accountId: string; checkedAt?: string; pending: boolean }>();
const wait = computed(() => syncWaitSeconds(props.accountId));
defineEmits<{ sync: [] }>();
</script>

<template>
  <div class="hardware-recheck">
    <span>
      <slot />
      清单时间
      <time v-if="checkedAt" class="num-tabular" :datetime="checkedAt">{{ formatDateTime(checkedAt) }}</time>
      <template v-else>未知</template>
    </span>
    <button type="button" :disabled="pending || wait > 0" :aria-busy="pending" @click="$emit('sync')">
      <RefreshCw aria-hidden="true" class="size-3.5" :class="{ 'motion-safe:animate-spin': pending }" />{{ wait ? `${wait} 秒后核对` : "立即重新核对" }}
    </button>
  </div>
</template>

<style scoped>
.hardware-recheck {
  display: flex;
  align-items: center;
  justify-content: space-between;
  flex-wrap: wrap;
  gap: 0 .5rem;
  font-size: calc(.75rem * var(--nexus-font-scale, 1));
  color: var(--nexus-secondary);
  line-height: 1.5;
  overflow-wrap: anywhere;
}
.hardware-recheck button {
  display: inline-flex;
  align-items: center;
  justify-content: center;
  gap: .25rem;
  min-height: 2rem;
  color: var(--nexus-accent);
  font-weight: 600;
}
.hardware-recheck button:disabled { color: var(--nexus-muted); cursor: wait; }
.hardware-recheck button:enabled:hover { text-decoration: underline; }
@media (pointer: coarse) {
  .hardware-recheck button { min-height: 2.75rem; }
}
</style>
