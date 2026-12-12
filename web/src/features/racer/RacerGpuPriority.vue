<script setup lang="ts">
import { ref } from "vue";
import { ArrowDown, ArrowUp, CircleAlert, GripVertical, X } from "lucide-vue-next";
import GpuIllustration from "@/features/accounts/GpuIllustration.vue";
import { GPU_TIERS } from "./useRacerDraft";

defineProps<{ numericInputError: string }>();
const gpuPriority = defineModel<string[]>("gpuPriority", { required: true });
const minVramGB = defineModel<number | "">("minVramGB", { required: true });
const intervalSeconds = defineModel<number>("intervalSeconds", { required: true });
const maxAttempts = defineModel<number>("maxAttempts", { required: true });

function gpuTierIndex(id: string): number {
  return gpuPriority.value.indexOf(id);
}

function toggleGpuTier(id: string): void {
  const idx = gpuPriority.value.indexOf(id);
  const next = [...gpuPriority.value];
  if (idx >= 0) next.splice(idx, 1);
  else next.push(id);
  gpuPriority.value = next;
}

function reorder(from: number, to: number) {
  if (from < 0 || to < 0 || from === to || to >= gpuPriority.value.length) return;
  const next = [...gpuPriority.value];
  const [tier] = next.splice(from, 1);
  next.splice(to, 0, tier);
  gpuPriority.value = next;
}

// 只有手柄接管指针。松开时才更新表单，移出列表或触摸取消时保留原顺序。
const drag = ref<{ pointer: number; tier: string; target: number } | null>(null);

function startDrag(event: PointerEvent, tier: string) {
  if (!event.isPrimary || event.button !== 0 || drag.value || gpuPriority.value.length < 2) return;
  (event.currentTarget as HTMLElement).setPointerCapture(event.pointerId);
  drag.value = { pointer: event.pointerId, tier, target: gpuTierIndex(tier) };
}

function trackDrag(event: PointerEvent) {
  if (drag.value?.pointer !== event.pointerId) return;
  const list = (event.currentTarget as HTMLElement).closest(".priority-list");
  const row = document.elementFromPoint(event.clientX, event.clientY)?.closest<HTMLElement>(".priority-item");
  drag.value.target = row && list?.contains(row) ? Number(row.dataset.position) : -1;
}

function finishDrag(event: PointerEvent) {
  if (drag.value?.pointer !== event.pointerId) return;
  if (event.type === "pointerup") {
    trackDrag(event);
    reorder(gpuTierIndex(drag.value.tier), drag.value.target);
  }
  drag.value = null;
}
</script>

<template>
  <div class="gpu-choice">
    <div class="priority-heading">
      <h3 class="race-step"><span>01</span>显卡档位优先级</h3>
      <span>可多选 · 已选 {{ gpuPriority.length }} 档</span>
    </div>

    <div class="gpu-priorities" role="group" aria-label="显卡档位">
      <button
        v-for="tier in GPU_TIERS" :key="tier.id" type="button"
        class="gpu-priority" :aria-pressed="gpuTierIndex(tier.id) >= 0"
        :aria-label="`${tier.shortName} ${gpuTierIndex(tier.id) >= 0 ? '#' + (gpuTierIndex(tier.id) + 1) : tier.badge} 显存 ${tier.vram}`"
        @click="toggleGpuTier(tier.id)"
      >
        <strong>{{ tier.shortName }}</strong>
        <span v-if="gpuTierIndex(tier.id) >= 0" class="priority-rank">#{{ gpuTierIndex(tier.id) + 1 }}</span>
        <span v-else class="tier-badge">{{ tier.badge }}</span>
        <span class="tier-vram">显存 {{ tier.vram }}</span>
        <GpuIllustration source="colab" :inactive="gpuTierIndex(tier.id) < 0" class="tier-art" />
      </button>
    </div>

    <div v-if="gpuPriority.length" class="priority-order">
      <div class="priority-heading">
        <span>申请顺序</span>
        <span v-if="gpuPriority.length > 1">拖动手柄或点击箭头调序</span>
      </div>
      <ol class="priority-list" :class="{ dragging: drag }" aria-label="显卡申请顺序">
        <li
          v-for="(tid, idx) in gpuPriority" :key="tid" class="priority-item" :data-position="idx"
          :class="{
            picked: drag?.tier === tid,
            'drop-before': drag?.target === idx && gpuTierIndex(drag.tier) > idx,
            'drop-after': drag?.target === idx && gpuTierIndex(drag.tier) < idx
          }"
        >
          <span
            v-if="gpuPriority.length > 1" class="priority-grip" title="拖动调整顺序" aria-hidden="true"
            @pointerdown="startDrag($event, tid)" @pointermove="trackDrag"
            @pointerup="finishDrag" @pointercancel="finishDrag" @lostpointercapture="finishDrag"
          ><GripVertical /></span>
          <strong class="queue-number">#{{ idx + 1 }}</strong>
          <span class="queue-name">{{ tid }}</span>
          <div class="priority-actions" role="group" :aria-label="`调整 ${tid}`">
            <button type="button" :disabled="idx === 0" title="上移优先级" aria-label="上移优先级"
              @click="reorder(idx, idx - 1)"><ArrowUp aria-hidden="true" /></button>
            <button type="button" :disabled="idx === gpuPriority.length - 1" title="下移优先级" aria-label="下移优先级"
              @click="reorder(idx, idx + 1)"><ArrowDown aria-hidden="true" /></button>
            <button type="button" class="remove-tier" title="移出队列" aria-label="移出队列"
              @click="toggleGpuTier(tid)"><X aria-hidden="true" /></button>
          </div>
        </li>
      </ol>
    </div>
    <p v-else class="queue-empty" role="status">选择至少一个显卡档位后，即可安排申请顺序。</p>

    <div class="race-limits">
      <div>
        <label for="racer-min-vram">最低显存</label>
        <div class="limit-value">
          <input id="racer-min-vram" v-model.number="minVramGB" type="number" min="0" max="128" step="any"
            :aria-invalid="numericInputError.startsWith('最低显存')" aria-describedby="racer-min-vram-hint"
            class="nexus-input num-tabular" />
          <span>GB</span>
        </div>
        <span id="racer-min-vram-hint">0 或留空均不限</span>
      </div>
      <div>
        <label for="racer-interval">轮询间隔</label>
        <div class="limit-value">
          <input id="racer-interval" v-model.number="intervalSeconds" type="number" min="1" max="3600" step="any"
            :aria-invalid="numericInputError.startsWith('轮询间隔')" aria-describedby="racer-interval-hint"
            class="nexus-input num-tabular" />
          <span>秒</span>
        </div>
        <span id="racer-interval-hint">1 至 3600 秒</span>
      </div>
      <div>
        <label for="racer-rounds">最大轮数</label>
        <div class="limit-value">
          <input id="racer-rounds" v-model.number="maxAttempts" type="number" min="0" max="100000" step="1"
            :aria-invalid="numericInputError.startsWith('最大轮数')" aria-describedby="racer-rounds-hint"
            class="nexus-input num-tabular" />
          <span>轮</span>
        </div>
        <span id="racer-rounds-hint">0 表示持续抢卡</span>
      </div>
    </div>
    <p v-if="numericInputError" role="alert" class="limit-warning">
      <CircleAlert class="h-4 w-4 shrink-0" aria-hidden="true" /> {{ numericInputError }}
    </p>
  </div>
</template>

<style scoped src="./racerPriority.css"></style>
