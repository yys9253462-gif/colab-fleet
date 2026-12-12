<script setup lang="ts">
// 配方、在线部署和试验场共用相同的模型类型图形。
defineProps<{ kind: string }>();
</script>

<template>
  <svg viewBox="0 0 40 40" fill="currentColor" aria-hidden="true"
    class="shrink-0 rounded-xl" :data-kind="kind">
    <rect width="40" height="40" rx="10" opacity=".095" />
    <g v-if="kind === 'image'">
      <rect x="7" y="8" width="26" height="24" rx="5" opacity=".18" />
      <circle cx="14" cy="15" r="3" />
      <path d="m7 27 8-7 11 12H12a5 5 0 0 1-5-5" opacity=".56" />
      <path d="m11 32 14-16 8 9v2a5 5 0 0 1-5 5Z" />
    </g>
    <g v-else-if="kind === 'video'">
      <path d="M8 8 27 20 8 32Z" opacity=".45" />
      <path d="M16 8 35 20 16 32Z" />
    </g>
    <g v-else-if="kind === 'audio' || kind === 'transcription'" stroke="currentColor" stroke-width="3.2" stroke-linecap="round">
      <path d="M8 18v4m24-4v4" opacity=".5" />
      <path d="M14 12v16m12-14v12" opacity=".75" />
      <path d="M20 8v24" />
      <path v-if="kind === 'transcription'" d="M26 32h7" />
    </g>
    <g v-else-if="kind === 'uncensored'">
      <path d="M7 13 20 6 33 13 20 20Z" opacity=".6" />
      <path d="M7 16 19 23V35L7 28Z" />
      <path d="M22 23 34 16V28L22 35Z" opacity=".32" />
    </g>
    <g v-else-if="kind === 'custom'">
      <rect x="7" y="7" width="12" height="12" rx="3" />
      <path d="M7 21h12v12H7zm14-14h12v12H21z" opacity=".5" />
      <path d="M23 27h8m-4-4v8" fill="none" stroke="currentColor" stroke-width="3" stroke-linecap="round" />
    </g>
    <g v-else>
      <path d="m5 26 15-8 15 8-15 8Z" opacity=".3" />
      <path d="m5 20 15-8 15 8-15 8Z" opacity=".58" />
      <path d="m5 14 15-8 15 8-15 8Z" />
    </g>
  </svg>
</template>

<style scoped>
svg { color: var(--nexus-accent); }
[data-kind="image"] { color: #7c60cf; }
[data-kind="audio"], [data-kind="transcription"] { color: #0d9682; }
[data-kind="uncensored"] { color: #ce5964; }
[data-kind="video"] { color: #ca7825; }
[data-kind="custom"] { color: var(--nexus-secondary); }
</style>
