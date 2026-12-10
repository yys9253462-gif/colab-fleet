<script setup lang="ts">
// 高危操作二次确认弹窗（复用 ModalDialog，支持风险勾选、口令核验、智能安全聚焦与防连点保护）
import { computed, nextTick, ref, watch } from "vue";
import { AlertTriangle, Info, ShieldAlert } from "lucide-vue-next";
import ModalDialog from "./ModalDialog.vue";

export type ConfirmTone = "danger" | "warning" | "info";

const props = withDefaults(
  defineProps<{
    /** 控制弹窗显隐（配合 v-model:open 使用） */
    open: boolean;
    /** 弹窗标题 */
    title: string;
    /** 核心风险提示说明 */
    description: string;
    /** 可选逐条影响清单 */
    bullets?: string[];
    /** 风险语义级别 */
    tone?: ConfirmTone;
    /** 确认按钮文案 */
    confirmLabel?: string;
    /** 取消按钮文案 */
    cancelLabel?: string;
    /** 可选强制勾选确认文案（传入后须先勾选才可提交） */
    requireCheckText?: string;
    /** 可选高危口令核验（传入后须原样键入该词才可提交） */
    confirmKeyword?: string;
    /** 执行中状态（防连点且锁定弹窗） */
    loading?: boolean;
  }>(),
  {
    bullets: () => [],
    tone: "danger",
    confirmLabel: "确认执行",
    cancelLabel: "取消",
    requireCheckText: "",
    confirmKeyword: "",
    loading: false
  }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
  (e: "confirm"): void;
  (e: "cancel"): void;
}>();

const checked = ref(false);
const typedKeyword = ref("");
const keywordInputRef = ref<HTMLInputElement | null>(null);
const cancelBtnRef = ref<HTMLButtonElement | null>(null);

// 每次打开弹窗自动重置防误触输入态并执行安全焦点管理（等待底层 ModalDialog 完成首帧挂载聚焦后再落焦）
watch(
  () => props.open,
  async (isOpen) => {
    if (!isOpen) return;
    checked.value = false;
    typedKeyword.value = "";
    await nextTick();
    await nextTick();
    if (!props.open) return;
    if (props.confirmKeyword) {
      keywordInputRef.value?.focus({ preventScroll: true });
    } else if (props.tone === "danger" || props.tone === "warning") {
      cancelBtnRef.value?.focus({ preventScroll: true });
    }
  }
);

const canConfirm = computed(() => {
  if (props.loading) return false;
  if (props.requireCheckText && !checked.value) return false;
  if (props.confirmKeyword && typedKeyword.value.trim() !== props.confirmKeyword.trim()) {
    return false;
  }
  return true;
});

const iconWrapClass = computed(() => {
  if (props.tone === "danger") {
    return "bg-rose-500/12 text-rose-600 dark:text-rose-400";
  }
  if (props.tone === "warning") {
    return "bg-amber-500/12 text-amber-600 dark:text-amber-400";
  }
  return "bg-sky-500/12 text-sky-600 dark:text-sky-400";
});

const confirmBtnClass = computed(() => {
  if (props.tone === "danger") {
    return "bg-rose-600 text-white hover:bg-rose-500";
  }
  if (props.tone === "warning") {
    return "bg-amber-600 text-white hover:bg-amber-500";
  }
  return "bg-gradient-to-b from-blue-600 to-indigo-600 text-white hover:from-blue-500 hover:to-indigo-500";
});

function handleCancel(): void {
  if (props.loading) return;
  emit("update:open", false);
  emit("cancel");
}

function handleConfirm(): void {
  if (!canConfirm.value) return;
  emit("confirm");
}

function handleKeywordEnter(ev: KeyboardEvent): void {
  if (ev.isComposing || ev.keyCode === 229) return;
  ev.preventDefault();
  handleConfirm();
}
</script>

<template>
  <ModalDialog
    :open="open"
    :title="title"
    size="sm"
    :busy="loading"
    :close-on-backdrop="!loading"
    @update:open="emit('update:open', $event)"
    @close="emit('cancel')"
  >
    <template #icon>
      <div
        class="flex h-7 w-7 shrink-0 items-center justify-center rounded-lg"
        :class="iconWrapClass"
      >
        <ShieldAlert v-if="tone === 'danger'" class="h-4 w-4" />
        <AlertTriangle v-else-if="tone === 'warning'" class="h-4 w-4" />
        <Info v-else class="h-4 w-4" />
      </div>
    </template>

    <div class="space-y-3.5 text-xs">
      <p class="leading-relaxed text-nexus-text">{{ description }}</p>

      <ul
        v-if="bullets.length > 0"
        class="space-y-1.5 rounded-xl border border-nexus-border bg-nexus-elevated p-3 text-nexus-muted"
      >
        <li v-for="(item, idx) in bullets" :key="idx" class="flex items-start gap-2">
          <span class="mt-1.5 h-1.5 w-1.5 shrink-0 rounded-full bg-current opacity-60" />
          <span class="leading-relaxed">{{ item }}</span>
        </li>
      </ul>

      <label
        v-if="requireCheckText"
        class="flex cursor-pointer items-start gap-2 rounded-xl border border-amber-500/30 bg-amber-500/10 p-3 text-amber-800 dark:text-amber-200"
      >
        <input
          v-model="checked"
          type="checkbox"
          :disabled="loading"
          class="mt-0.5 h-4 w-4 shrink-0 rounded accent-amber-600"
        />
        <span class="leading-relaxed font-medium">{{ requireCheckText }}</span>
      </label>

      <div v-if="confirmKeyword" class="space-y-1.5">
        <label class="block text-nexus-muted">
          请输入
          <span class="mx-1 rounded bg-nexus-elevated px-1.5 py-0.5 font-mono font-semibold text-nexus-text">
            {{ confirmKeyword }}
          </span>
          以确认继续：
        </label>
        <input
          ref="keywordInputRef"
          v-model="typedKeyword"
          type="text"
          autocomplete="off"
          :disabled="loading"
          :placeholder="`输入 ${confirmKeyword}`"
          class="nexus-input bg-nexus-bg font-mono"
          @keydown.enter="handleKeywordEnter"
        />
      </div>
    </div>

    <template #footer>
      <button
        ref="cancelBtnRef"
        type="button"
        :disabled="loading"
        class="rounded-xl border border-nexus-border bg-nexus-surface px-3.5 py-2 text-xs font-medium text-nexus-muted transition hover:text-nexus-text disabled:cursor-not-allowed disabled:opacity-45"
        @click="handleCancel"
      >
        {{ cancelLabel }}
      </button>
      <button
        type="button"
        :disabled="!canConfirm"
        class="rounded-xl px-4 py-2 text-xs font-semibold shadow-sm transition disabled:cursor-not-allowed disabled:opacity-45"
        :class="confirmBtnClass"
        @click="handleConfirm"
      >
        {{ loading ? "正在处理..." : confirmLabel }}
      </button>
    </template>
  </ModalDialog>
</template>
