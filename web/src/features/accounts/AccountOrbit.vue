<script setup lang="ts">
import { useId } from "vue";

// 轨道图标只依赖账号在原列表的位置，不显示未脱敏的别名、邮箱或账号编号。
defineProps<{ index: number }>();
const id = useId();
const tilts = [-32, 21, -16, 38, -48, 5];
</script>

<template>
  <svg viewBox="0 0 56 56" aria-hidden="true" class="account-orbit">
    <defs>
      <radialGradient :id="id" cx="30%" cy="18%" r="88%">
        <stop offset="0" stop-color="var(--planet-light)" />
        <stop offset=".61" stop-color="var(--planet-main)" />
        <stop offset="1" stop-color="var(--planet-shadow)" />
      </radialGradient>
    </defs>
    <g :transform="`rotate(${tilts[index % tilts.length]} 28 28)`">
      <ellipse cx="28" cy="28" rx="27" ry="8.5" fill="none" stroke="var(--planet-main)" stroke-width="1.8" opacity=".5" />
      <circle cx="28" cy="28" r="18.5" :fill="`url(#${id})`" />
      <path d="M10 24 Q27 33 46 24 Q32 38 11 30Z" fill="white" opacity=".19" />
      <path d="M14 17 Q25 24 42 17 Q26 28 12 20Z" fill="white" opacity=".26" />
      <path d="M1 28a27 8.5 0 0 0 54 0" stroke="var(--planet-main)" stroke-width="2.6" fill="none" />
      <path d="M9 34q18 6 38 0" stroke="white" stroke-width="1.7" stroke-linecap="round" fill="none" opacity=".95" />
    </g>
    <circle :cx="index % 2 ? 47 : 8" cy="12" r="2.6" fill="var(--planet-main)" />
    <path d="M46 40q.7 5 5 5-4.3.5-5 5-.7-4.5-5-5 4.3 0 5-5" fill="var(--planet-main)" />
  </svg>
</template>

<style scoped>
.account-orbit { width: 100%; overflow: visible; filter: drop-shadow(0 3px 4px color-mix(in srgb, var(--planet-main) 22%, transparent)); }
</style>
