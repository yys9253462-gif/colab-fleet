<script setup lang="ts">
import { useId } from "vue";

defineProps<{ source: string; inactive: boolean }>();
const id = useId();
</script>

<template>
  <svg viewBox="0 0 136 100" fill="none" aria-hidden="true" class="gpu-art"
    :class="{ owned: source === 'ssh', inactive }">
    <defs>
      <linearGradient :id="id" x1="0" y1="0" x2="1" y2=".7">
        <stop stop-color="var(--glint)" />
        <stop offset=".42" stop-color="var(--shell)" />
        <stop offset="1" stop-color="var(--edge)" />
      </linearGradient>
      <g :id="`${id}-fan`">
        <circle r="19.5" fill="var(--well)" stroke="var(--glint)" stroke-width="2" />
        <circle r="16.7" stroke="var(--shell)" stroke-width="1.5" />
        <path v-for="n in 7" :key="n" :transform="`rotate(${360 * n / 7})`"
          d="M-2-4 Q-8-8-3-15 Q2-16 6-14 Q-1-12 2-4Z" fill="var(--glint)" />
        <circle r="5.7" :fill="`url(#${id})`" stroke="var(--well)" stroke-width="2.2" />
        <circle r="2" fill="white" />
      </g>
    </defs>
    <!-- 散热鳍片、侧面出风口与背板在同一斜投影下绘制。 -->
    <g transform="matrix(1 .26 0 1 9 18)">
      <path d="M0 4 18-16H113L118-11V26L100 46H0Z" fill="var(--well)" />
      <path d="M4 0 18-16H113L99 0Z" fill="var(--glint)" />
      <path v-for="n in 15" :key="n" :d="`M${5 + n * 6}-3l9-10`"
        stroke="var(--shell)" stroke-width="3" />
      <path d="M99 0 113-16 118-11 104 5Z" fill="var(--shell)" />
      <path d="M104 5 118-11V26L104 42Z" fill="var(--edge)" />
      <path v-for="n in 5" :key="n" :d="`M107 ${n * 6}l8-9`" stroke="var(--well)" stroke-width="3.5" />
      <path d="M-4-1 11-18H21L6-1V49H-4Z" fill="#93a7c8" />
      <path d="M-4-1 11-18H21L6-1Z" fill="#d0def2" />
      <path d="M-2 0V49" stroke="#f1f6ff" stroke-width="3" />
      <path d="M12 44H78V55H31V51H27V55H12Z" fill="var(--gold)" />
      <path d="M14 51H26M33 51H77" stroke="#fff5bf" stroke-width="5" stroke-dasharray="2 3" />
      <path d="M0 4 4 0H99L104 5V41L99 46H0Z" :fill="`url(#${id})`" />
      <path d="M1 5 5 1H99L103 5" stroke="white" stroke-opacity=".7" stroke-width="2" />
      <path d="M43 1 52 11 61 1M43 45 52 35 61 45" fill="var(--glint)" opacity=".65" />
      <use v-for="x in [27, 77]" :key="x" :href="`#${id}-fan`" :x="x" y="23" />
    </g>
  </svg>
</template>

<style scoped>
.gpu-art {
  --glint: #a9e5ff;
  --shell: #337ffb;
  --edge: #4d42d8;
  --well: #152e79;
  --gold: #f3a92d;
  width: 100%;
  height: auto;
  filter: drop-shadow(0 3px 4px color-mix(in srgb, var(--shell) 22%, transparent));
}
.owned { --glint: #a8ffef; --shell: #12b8a4; --edge: #087890; --well: #084557; }
.inactive { --glint: #d5e2f2; --shell: #8297b6; --edge: #566c90; --well: #3a4a66; --gold: #b5a378; }
</style>
