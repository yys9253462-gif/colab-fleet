<script setup lang="ts">
defineProps<{ category: string }>();
</script>

<template>
  <svg class="category-art" :data-category="category" aria-hidden="true" viewBox="0 0 36 36"
    fill="currentColor" stroke-linejoin="round" stroke-linecap="round">
    <g v-if="category === 'all'">
      <rect x="5" y="5" width="11" height="11" rx="3" />
      <rect x="5" y="20" width="11" height="11" rx="3" opacity=".65" />
      <rect x="20" y="20" width="11" height="11" rx="3" />
      <path d="M25.5 3Q27 9 33 10.5 27 12 25.5 18 24 12 18 10.5 24 9 25.5 3" />
    </g>
    <g v-else-if="category === 'llm'">
      <path d="M14 13h12q6 0 6 6v12l-6-3H14q-6 0-6-6v-3q0-6 6-6" opacity=".4" />
      <path d="M10 5h11a6 6 0 0 1 6 6v6a6 6 0 0 1-6 6H11l-7 4V11a6 6 0 0 1 6-6" />
      <path d="M10 12h11m-11 5h7" stroke="var(--ink)" stroke-width="2.3" />
    </g>
    <g v-else-if="category === 'uncensored'">
      <path d="M12 16v-5a7 7 0 0 1 13.7-2" fill="none" stroke="currentColor" stroke-width="3.8" opacity=".64" />
      <rect x="6" y="14" width="24" height="17" rx="5" />
      <circle cx="18" cy="21" r="2.5" fill="var(--ink)" />
      <path d="M18 21v4" stroke="var(--ink)" stroke-width="2.5" />
    </g>
    <g v-else-if="category === 'image'">
      <rect x="4" y="5" width="28" height="26" rx="6" opacity=".28" />
      <circle cx="12" cy="13" r="3.2" />
      <path d="m4 25 7-6q2-1 4 1l2 2 7-8q2-2 4 0l4 5v6q0 6-6 6H10q-6 0-6-6" />
    </g>
    <g v-else-if="category === 'video'">
      <path d="m22 16 8-5q2-1 2 1v13q0 2-2 1l-8-5" opacity=".54" />
      <rect x="3" y="8" width="21" height="21" rx="5" />
      <path d="M11 14v9l7-4.5z" fill="var(--ink)" stroke="var(--ink)" />
    </g>
    <g v-else-if="category === 'audio'" stroke="currentColor" stroke-width="4">
      <path d="M5 15v6m26-6v6M18 11v14" opacity=".53" />
      <path d="M11.5 6v24m13-21v18" />
    </g>
    <g v-else>
      <path d="m3 23 15 8 15-8M3 17l15 8 15-8" stroke="currentColor" fill="none" stroke-width="3" opacity=".6" />
      <path d="m3 11 15-8 15 8-15 8z" />
    </g>
  </svg>
</template>

<style scoped>
.category-art {
  --ink: white;
  flex: none;
  width: 2.375rem;
  color: #3573ee;
}
[data-category="llm"] { color: #6558e8; }
[data-category="uncensored"] { color: #009e92; }
[data-category="image"] { color: #a346df; }
[data-category="video"] { color: #ec6c2c; }
[data-category="audio"] { color: #dc4384; }
[data-category="custom"] { color: #1389c5; }
html.dark .category-art { filter: brightness(1.3); }
</style>
