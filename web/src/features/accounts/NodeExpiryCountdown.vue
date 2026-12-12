<script setup lang="ts">
import { computed } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { formatDuration, formatShortTime } from "@/shared/utils/format";
import { cloudNodeExpiryAt, nodeStartInfo } from "./nodeRelease";

const props = defineProps<{ node: components["schemas"]["PoolNodeOut"]; nowMs: number; showHostStart?: boolean }>();
const expiry = computed(() => {
  const at = cloudNodeExpiryAt(props.node, props.nowMs);
  if (at == null) return null;
  const start = nodeStartInfo(props.node, props.nowMs);
  return { time: formatShortTime(at), leftMs: at - props.nowMs, start: formatShortTime(start.at), exact: start.exact };
});
</script>

<template>
  <span v-if="showHostStart && expiry">承载显卡{{ expiry.exact ? "开卡" : "纳管" }} {{ expiry.start }}</span>
  <span v-if="expiry" :title="`开卡满 24 小时（${expiry.time}）预计自动销卡`">
    距自动销卡还剩
    <span
      class="num-tabular font-medium"
      :class="{
        'text-rose-600 dark:text-rose-400': expiry.leftMs < 3_600_000,
        'text-amber-600 dark:text-amber-400': expiry.leftMs >= 3_600_000 && expiry.leftMs < 3 * 3_600_000,
        'text-emerald-600 dark:text-emerald-400': expiry.leftMs >= 3 * 3_600_000
      }"
    >
      {{ expiry.leftMs > 0 ? formatDuration(expiry.leftMs / 1000) : "已到预计销卡时间" }}
    </span>
    <span class="text-nexus-muted/80">（{{ expiry.exact ? "" : "最晚 " }}{{ expiry.time }} 销卡）</span>
  </span>
</template>
