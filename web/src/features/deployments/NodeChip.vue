<script setup lang="ts">
import { useId } from "vue";

const id = useId();
</script>

<template>
  <svg viewBox="0 0 64 54" fill="none" aria-hidden="true" class="node-chip">
    <defs>
      <linearGradient :id="`${id}-base`" x1="0" y1="0" x2="1" y2="1">
        <stop stop-color="#d3efff" />
        <stop offset="1" stop-color="#6faaff" />
      </linearGradient>
      <linearGradient :id="`${id}-die`" x1="0" y1="0" x2="1" y2="1">
        <stop stop-color="#4cafff" />
        <stop offset=".55" stop-color="#2868eb" />
        <stop offset="1" stop-color="#1c3db5" />
      </linearGradient>
    </defs>
    <!-- 斜投影下的基板、焊脚和四块计算单元。 -->
    <path d="M6 21h52v9L32 45 6 30z" fill="#2149ad" />
    <path d="M6 21 32 36v9L6 30z" fill="#3778df" />
    <g stroke-linecap="round" stroke-width="2" stroke="#79b6ff">
      <path v-for="n in 5" :key="n"
        :d="`M${5 + n*4.5} ${26 + n*2.6}v5l-4 2.4 M${59 - n*4.5} ${26 + n*2.6}v5l4 2.4`" />
    </g>
    <g transform="matrix(1 .577 -1 .577 32 6)">
      <rect width="26" height="26" rx="2" :fill="`url(#${id}-base)`" stroke="#619dff" />
      <rect x="2.5" y="2.5" width="21" height="21" rx="1.5" stroke="#ecf7ff" stroke-width=".85" />
      <rect x="4" y="4" width="18" height="18" rx="1.5" fill="#13378b" />
      <rect x="1" y="1" width="18" height="18" rx="1.5" :fill="`url(#${id}-die)`" stroke="#b4daff" stroke-width=".8" />
      <path d="M4 4h5v5H4zM11 4h5v5h-5zM4 11h5v5H4zM11 11h5v5h-5z" fill="#e1faff" opacity=".9" />
    </g>
  </svg>
</template>

<style scoped>
.node-chip { width: 100%; filter: drop-shadow(0 3px 4px rgb(37 91 224 / .17)); }
</style>
