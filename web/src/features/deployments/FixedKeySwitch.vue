<script setup lang="ts">
defineProps<{ checked: boolean; disabled?: boolean }>();
defineEmits<{ (e: "toggle"): void }>();
</script>

<template>
  <button
    type="button"
    role="switch"
    :aria-checked="checked"
    :disabled="disabled"
    class="fixed-key-switch"
    @click="$emit('toggle')"
  >
    固定密钥
    <span aria-hidden="true" />
  </button>
</template>

<style scoped>
.fixed-key-switch {
  display: inline-flex;
  align-items: center;
  justify-self: start;
  gap: .5rem;
  min-height: 1.875rem;
  font-weight: 600;
  color: var(--nexus-secondary);
  border-radius: .375rem;
}
.fixed-key-switch:focus-visible { outline: 2px solid var(--nexus-accent); outline-offset: 3px; }
.fixed-key-switch:disabled { cursor: default; }
.fixed-key-switch[aria-checked="true"], .fixed-key-switch:enabled:hover { color: var(--nexus-accent); }
.fixed-key-switch > span {
  background: var(--nexus-muted);
  border-radius: 1rem;
  width: 2rem;
  height: 1.125rem;
  padding: .1875rem;
  flex-shrink: 0;
}
.fixed-key-switch > span::before {
  display: block;
  content: "";
  width: .75rem;
  height: .75rem;
  border-radius: 50%;
  background: white;
}
.fixed-key-switch[aria-checked="true"] > span { background: var(--nexus-accent); }
.fixed-key-switch[aria-checked="true"] > span::before { transform: translateX(.875rem); }
@media (prefers-reduced-motion: no-preference) {
  .fixed-key-switch > span::before { transition: transform .15s ease; }
}
@media (pointer: coarse), (max-width: 639px) {
  .fixed-key-switch { min-height: 2.75rem; }
}
</style>
