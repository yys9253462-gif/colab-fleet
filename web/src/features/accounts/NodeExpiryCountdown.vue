<script setup lang="ts">
import { computed } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { formatDuration, formatShortTime } from "@/shared/utils/format";
import { cloudNodeExpiryAt, displayNodeStart, isFreeZeroCuT4Node, parseNodeCreatedAt } from "./nodeRelease";

const props = defineProps<{ node: components["schemas"]["PoolNodeOut"]; nowMs: number; showHostStart?: boolean }>();
const isFreeT4 = computed(() => isFreeZeroCuT4Node(props.node));
const isRecalibratedOriginZeroCuT4 = computed(
  () =>
    props.node.zero_cu_t4 === true &&
    !isFreeT4.value &&
    typeof props.node.cu_per_hour === "number" &&
    Number.isFinite(props.node.cu_per_hour) &&
    props.node.cu_per_hour > 0
);
const isUnverifiedOriginZeroCuT4 = computed(
  () => props.node.zero_cu_t4 === true && !isFreeT4.value && !isRecalibratedOriginZeroCuT4.value
);
const expiry = computed(() => {
  const at = cloudNodeExpiryAt(props.node, props.nowMs);
  if (at == null) return null;
  const start = displayNodeStart(props.node, props.nowMs);
  return { time: formatShortTime(at), leftMs: at - props.nowMs, start: formatShortTime(start.at), source: start.source };
});
const recordedStartTime = computed(() => formatShortTime(parseNodeCreatedAt(props.node.created_at) ?? props.node.created_at));
</script>

<template>
  <span v-if="showHostStart && expiry">承载显卡{{ expiry.source === 'estimate' ? '估算开卡' : '开卡' }} {{ expiry.start }}</span>
  <span v-else-if="showHostStart && node.source_type === 'colab' && ['running', 'warm'].includes(node.status)">承载显卡纳管 {{ recordedStartTime }}</span>
  <span
    v-if="isFreeT4 && node.source_type === 'colab' && ['running', 'warm'].includes(node.status)"
    title="免费零计算单元 T4 会话由谷歌云端动态回收，通常短于付费显卡 24 小时上限，不按付费 24 小时计费"
  >
    免费 T4 会话 · 回收时长由云端动态决定（非 24 小时保障）
  </span>
  <span
    v-else-if="isRecalibratedOriginZeroCuT4 && node.source_type === 'colab' && ['running', 'warm'].includes(node.status)"
    title="该节点原以零计算单元方式建卡，现已由官方校准为按时计费，实际回收时长仍由云端动态决定（不承诺 24 小时保障）"
  >
    已校准计费（原 0CU T4）· 回收时长由云端动态决定（非 24 小时保障）
  </span>
  <span
    v-else-if="isUnverifiedOriginZeroCuT4 && node.source_type === 'colab' && ['running', 'warm'].includes(node.status)"
    title="尚未核实当前官方费率，回收时长由云端动态决定"
  >
    计费与回收时长待核实
  </span>
  <span v-else-if="expiry" :title="`开卡满 24 小时（${expiry.time}）为估算值，实际回收时间由云端决定`">
    距自动销卡还剩
    <span
      class="num-tabular font-medium"
      :class="{
        'text-rose-700 dark:text-rose-300': expiry.leftMs < 3_600_000,
        'text-amber-800 dark:text-amber-300': expiry.leftMs >= 3_600_000 && expiry.leftMs < 3 * 3_600_000,
        'text-emerald-700 dark:text-emerald-300': expiry.leftMs >= 3 * 3_600_000
      }"
    >
      {{ expiry.leftMs > 0 ? formatDuration(expiry.leftMs / 1000) : "已到预计销卡时间" }}
    </span>
    <span class="text-nexus-muted">（{{ expiry.source === "snapshot" ? "按原面板快照" : "" }}预计 {{ expiry.time }} 销卡）</span>
  </span>
  <span v-else-if="node.source_type === 'colab' && ['running', 'warm'].includes(node.status)"
    title="尚未取得开卡时间，纳管时间只表示本面板首次发现显卡的时间">自动销卡时间待核实</span>
</template>
