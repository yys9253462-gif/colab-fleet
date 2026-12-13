<script setup lang="ts">
import { useId } from "vue";

defineProps<{ kind: "image" | "video" | "audio" | "transcription"; busy: boolean }>();
const id = useId();
const bars = [4, 10, 18, 8, 14, 36, 24, 12, 30, 54, 26, 14, 24, 42, 16, 8, 22, 12, 6];
</script>

<template>
  <svg viewBox="0 0 180 112" aria-hidden="true" class="preview-mark" :class="{ busy }" fill="none">
    <defs>
      <linearGradient :id="id" x1="0" y1="0" x2="1" y2="1">
        <stop stop-color="var(--mark-glint)" />
        <stop offset=".5" stop-color="var(--mark-face)" />
        <stop offset="1" stop-color="var(--mark-shade)" />
      </linearGradient>
    </defs>
    <g stroke="currentColor">
      <ellipse cx="90" cy="58" rx="82" ry="27" opacity=".18" transform="rotate(-17 90 58)" />
      <ellipse cx="90" cy="58" rx="67" ry="40" opacity=".13" stroke-dasharray="2 5" />
    </g>
    <g fill="currentColor">
      <path d="M32 17l2 5 5 2-5 2-2 5-2-5-5-2 5-2zM152 66l1.5 4 4 1.5-4 1.5-1.5 4-1.5-4-4-1.5 4-1.5z" opacity=".7"/>
      <circle cx="149" cy="23" r="3" />
      <circle cx="23" cy="84" r="2.5" opacity=".65" />
    </g>
    <g v-if="kind === 'image'" transform="rotate(-8 90 54)">
      <rect x="53" y="28" width="83" height="60" rx="10" fill="currentColor" opacity=".23" transform="rotate(15 90 54)" />
      <rect x="47" y="21" width="83" height="60" rx="10" :fill="`url(#${id})`" />
      <rect x="48" y="22" width="81" height="58" rx="9" stroke="white" opacity=".48" />
      <circle cx="67" cy="39" r="7" fill="white" opacity=".87" />
      <path d="M56 64l17-14 14 11 19-23 15 19v11a5 5 0 0 1-5 5H61a5 5 0 0 1-5-5z" fill="white" opacity=".82" />
      <path d="M56 68l26-16 27 21H61a5 5 0 0 1-5-5z" fill="white" opacity=".46" />
    </g>
    <g v-else-if="kind === 'video'" transform="rotate(-7 90 54)">
      <rect x="47" y="26" width="86" height="60" rx="11" :fill="`url(#${id})`" />
      <path d="M56 34h68M56 78h68" stroke="white" stroke-width="4" stroke-dasharray="6 5" opacity=".72" />
      <path d="M81 44q0-3 3-1l20 11q3 2 0 4L84 69q-3 2-3-1z" fill="white"/>
    </g>
    <g v-else-if="kind === 'transcription'">
      <rect x="74" y="15" width="32" height="54" rx="16" :fill="`url(#${id})`" />
      <path d="M64 52a26 26 0 0 0 52 0M90 79v14m-12 0h24" stroke="currentColor" stroke-width="5.5" stroke-linecap="round" />
      <path d="M78 34h8m-8 9h8m-8 9h8" stroke="white" stroke-width="3" stroke-linecap="round" opacity=".75"/>
      <path d="M125 34h17m-17 8h11m-11 8h17" stroke="currentColor" stroke-width="3" stroke-linecap="round" opacity=".7"/>
    </g>
    <g v-else>
      <circle cx="90" cy="55" r="40" :fill="`url(#${id})`" />
      <circle cx="90" cy="55" r="39" stroke="white" opacity=".42" />
      <path v-for="(h, i) in bars" :key="i" :d="`M${36 + i * 6} ${55 - h / 2}v${h}`"
        :stroke="i < 3 || i > 15 ? 'currentColor' : 'white'" stroke-width="3.8" stroke-linecap="round" />
    </g>
  </svg>
</template>

<style scoped>
.preview-mark {
  width: min(10rem, 74%);
  color: var(--studio-color);
  --mark-face: rgb(var(--studio-tint));
  --mark-glint: color-mix(in srgb, var(--mark-face), white 60%);
  --mark-shade: color-mix(in srgb, var(--mark-face), #172879 45%);
  filter: drop-shadow(0 .5rem .65rem rgb(var(--studio-tint) / .18));
}
@media (prefers-reduced-motion: no-preference) {
  .busy { animation: pulse-mark 1.8s ease-in-out infinite alternate; }
}
@keyframes pulse-mark { to { transform: translateY(-4px); opacity: .72; } }
</style>
