<script setup lang="ts">
import { onBeforeUnmount, ref, useId, watch } from "vue";
import { Ellipsis, KeyRound, Trash2 } from "lucide-vue-next";

defineProps<{ canReauthorize: boolean; reauthorizeLabel?: string }>();
const emit = defineEmits<{ reauthorize: []; delete: [] }>();
const id = useId();
const root = ref<HTMLElement>();
const trigger = ref<HTMLButtonElement>();
const open = ref(false);

function dismissOutside(event: Event) {
  if (event.target instanceof Node && !root.value?.contains(event.target)) open.value = false;
}

function close() {
  open.value = false;
  trigger.value?.focus({ preventScroll: true });
}

function unbind() {
  document.removeEventListener("pointerdown", dismissOutside);
  document.removeEventListener("focusin", dismissOutside);
}

watch(open, (value) => {
  if (!value) return unbind();
  document.addEventListener("pointerdown", dismissOutside);
  document.addEventListener("focusin", dismissOutside);
});
onBeforeUnmount(unbind);
</script>

<template>
  <div ref="root" class="more-actions" @keydown.esc.stop.prevent="close">
    <button
      ref="trigger" type="button" class="more-trigger" aria-label="更多操作"
      :aria-expanded="open" :aria-controls="id" title="更多操作" @click="open = !open"
    >
      <Ellipsis class="h-5 w-5" />
    </button>
    <div v-if="open" :id="id" class="more-popup" role="group" aria-label="账号管理">
      <button v-if="canReauthorize" type="button" @click="close(); emit('reauthorize')">
        <KeyRound class="size-4" />{{ reauthorizeLabel || "重新授权" }}
      </button>
      <button type="button" class="text-rose-700 dark:text-rose-300" @click="close(); emit('delete')">
        <Trash2 class="size-4" />删除
      </button>
    </div>
  </div>
</template>

<style scoped>
.more-actions { position: relative; }
.more-trigger {
  display: grid;
  place-items: center;
  height: 100%;
  width: 100%;
  border-radius: var(--nexus-control-radius);
}
.more-trigger:is(:hover, [aria-expanded="true"]), .more-popup button:hover {
  background: var(--nexus-elevated);
}
.more-popup {
  position: absolute;
  inset: auto 0 calc(100% + .375rem) auto;
  z-index: 2;
  width: 10.25rem;
  padding: .25rem;
  border-radius: .875rem;
  border: 1px solid var(--nexus-border-strong);
  background: var(--nexus-surface);
  box-shadow: var(--nexus-shadow-glass);
}
.more-popup button {
  display: flex;
  align-items: center;
  gap: .625rem;
  padding-inline: .75rem;
  min-height: 2.75rem;
  width: 100%;
  border-radius: .625rem;
  font-size: var(--nexus-label-size);
}
</style>
