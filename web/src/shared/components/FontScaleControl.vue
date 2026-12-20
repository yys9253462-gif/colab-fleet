<script setup lang="ts">
// 顶栏全局字号快捷调控器（手机端视口居中防裁切 + 桌面端 w-80 磨砂浮层 + 四档预设与细轨无级滑块）
import { onBeforeUnmount, onMounted, ref, watch } from "vue";
import { isTopOverlay, pushOverlay, removeOverlay } from "@/shared/utils/overlayStack";
import { Minus, Plus, RotateCcw, Type } from "lucide-vue-next";
import {
  FONT_SCALE_DEFAULT,
  FONT_SCALE_MAX,
  FONT_SCALE_MIN,
  FONT_SCALE_PRESETS,
  useUiStore
} from "@/shared/stores/uiStore";

const props = withDefaults(
  defineProps<{
    /** 是否挂载在恒定深色背景容器（如移动端深蓝侧滑抽屉）中，确保浅色主题下选中态仍满足高对比度 */
    onDarkSurface?: boolean;
  }>(),
  { onDarkSurface: false }
);

const ui = useUiStore();
const open = ref(false);
const overlayId = Symbol("font-scale");
watch(open, visible => {
  if (visible) pushOverlay(overlayId, { lockScroll: false });
  else removeOverlay(overlayId);
}, { flush: "sync" });
const rootRef = ref<HTMLElement | null>(null);

function handleOutsideClick(ev: Event) {
  if (!open.value) return;
  if (rootRef.value && !rootRef.value.contains(ev.target as Node)) {
    open.value = false;
  }
}

function handleKeydown(ev: KeyboardEvent) {
  if (ev.key === "Escape" && open.value && isTopOverlay(overlayId)) {
    ev.preventDefault();
    ev.stopPropagation();
    open.value = false;
  }
}

onMounted(() => {
  window.addEventListener("pointerdown", handleOutsideClick);
  window.addEventListener("keydown", handleKeydown, true);
});

onBeforeUnmount(() => {
  removeOverlay(overlayId);
  window.removeEventListener("pointerdown", handleOutsideClick);
  window.removeEventListener("keydown", handleKeydown, true);
});

function handleRangeInput(ev: Event) {
  const target = ev.target as HTMLInputElement;
  ui.setFontScale(Number(target.value));
}
</script>

<template>
  <div ref="rootRef" class="relative">
    <button
      type="button"
      class="relative inline-flex h-8 items-center gap-1 rounded-xl border border-transparent px-2 text-xs font-medium text-nexus-secondary transition hover:bg-nexus-elevated hover:text-nexus-text"
      :class="
        open
          ? props.onDarkSurface
            ? 'border-sky-400/55 bg-sky-400/15 text-sky-300'
            : 'border-sky-500/45 bg-sky-500/10 text-sky-600 dark:text-sky-400'
          : ''
      "
      title="调整后台全局字体大小（支持预设与滑块无级调节）"
      aria-label="调整字体大小"
      :aria-expanded="open"
      @click="open = !open"
    >
      <Type class="h-3.5 w-3.5 shrink-0" />
      <span class="hidden font-mono text-[11px] tabular-nums xl:inline">{{ ui.fontScale }}%</span>
      <span
        v-if="ui.fontScale !== FONT_SCALE_DEFAULT"
        class="absolute right-1 top-1 h-1.5 w-1.5 rounded-full bg-sky-500 xl:hidden"
      />
    </button>

    <!-- 手机端贴边居中（绝不冲出左视口），桌面端右对齐 320px 宽完全不透明实底浮层（防顶栏嵌套模糊透穿） -->
    <div
      v-if="open"
      class="nexus-modal-in fixed inset-x-4 top-[4.5rem] z-40 w-auto rounded-2xl border border-nexus-border bg-nexus-surface p-4 shadow-2xl ring-1 sm:absolute sm:inset-x-auto sm:right-0 sm:top-full sm:mt-2 sm:w-80"
      :class="props.onDarkSurface ? 'ring-white/10' : 'ring-slate-900/10 dark:ring-white/10'"
    >
      <div class="flex items-center justify-between gap-2">
        <div>
          <div class="text-sm font-semibold text-nexus-text">界面字体大小</div>
          <div class="text-[11px] text-nexus-muted">当前：{{ ui.fontScaleLabel }}（{{ ui.fontScale }}%）</div>
        </div>
        <button
          type="button"
          :disabled="ui.fontScale === FONT_SCALE_DEFAULT"
          class="inline-flex items-center gap-1 rounded-lg border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-muted transition hover:border-sky-500/40 hover:text-nexus-text disabled:cursor-not-allowed disabled:opacity-40"
          @click="ui.resetFontScale()"
        >
          <RotateCcw class="h-3 w-3" />
          恢复默认
        </button>
      </div>

      <!-- 四档快捷预设 -->
      <div class="mt-3.5 grid grid-cols-4 gap-1.5">
        <button
          v-for="preset in FONT_SCALE_PRESETS"
          :key="preset.value"
          type="button"
          class="flex flex-col items-center rounded-xl border px-1.5 py-2 transition"
          :class="
            ui.fontScale === preset.value
              ? props.onDarkSurface
                ? 'border-sky-400/60 bg-sky-400/15 text-sky-200 shadow-sm'
                : 'border-sky-500/60 bg-sky-500/12 text-sky-700 shadow-sm dark:text-sky-300'
              : 'border-nexus-border bg-nexus-elevated/70 text-nexus-muted hover:border-sky-500/30 hover:text-nexus-text'
          "
          :title="preset.desc"
          @click="ui.setFontScale(preset.value)"
        >
          <span class="text-xs font-semibold">{{ preset.label }}</span>
          <span class="mt-0.5 font-mono text-[10px] opacity-80 num-tabular">{{ preset.value }}%</span>
        </button>
      </div>

      <!-- 连续无级微调滑块 -->
      <div class="mt-4 flex items-center gap-2.5">
        <button
          type="button"
          :disabled="ui.fontScale <= FONT_SCALE_MIN"
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated text-nexus-text transition hover:border-sky-500/50 disabled:opacity-35"
          title="缩小字号"
          @click="ui.stepFontScale(-5)"
        >
          <Minus class="h-3.5 w-3.5" />
        </button>

        <input
          type="range"
          :min="FONT_SCALE_MIN"
          :max="FONT_SCALE_MAX"
          step="1"
          :value="ui.fontScale"
          class="flex-1"
          aria-label="全局字号缩放百分比"
          @input="handleRangeInput"
        />

        <button
          type="button"
          :disabled="ui.fontScale >= FONT_SCALE_MAX"
          class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg border border-nexus-border bg-nexus-elevated text-nexus-text transition hover:border-sky-500/50 disabled:opacity-35"
          title="放大字号"
          @click="ui.stepFontScale(5)"
        >
          <Plus class="h-3.5 w-3.5" />
        </button>
      </div>

      <div class="mt-2.5 flex items-center justify-between gap-2 text-[10px] text-nexus-muted">
        <span class="shrink-0">{{ FONT_SCALE_MIN }}% 紧凑</span>
        <span class="truncate text-center">即时生效 · 自动记住</span>
        <span class="shrink-0">{{ FONT_SCALE_MAX }}% 护眼</span>
      </div>
    </div>
  </div>
</template>
