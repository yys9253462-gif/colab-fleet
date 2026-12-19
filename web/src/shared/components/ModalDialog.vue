<script setup lang="ts">
// 顶层传送门通用模态弹窗（接入全站统一弹层栈、防退出键穿透、真焦点循环陷阱、首控聚焦与受阻关闭回调）
import { computed, nextTick, onBeforeUnmount, ref, watch } from "vue";
import { X } from "lucide-vue-next";
import { useUiStore } from "@/shared/stores/uiStore";
import {
  isTopOverlay,
  pushOverlay,
  removeOverlay,
  trapTabKeyInContainer
} from "@/shared/utils/overlayStack";

export type ModalSize = "sm" | "md" | "lg" | "xl" | "2xl";

const props = withDefaults(
  defineProps<{
    /** 控制弹窗显隐（配合 v-model:open 使用） */
    open: boolean;
    /** 弹窗标题 */
    title: string;
    /** 可选副标题说明 */
    subtitle?: string;
    /** 弹窗最大宽度规格 */
    size?: ModalSize;
    /** 可选自定义宽度类名覆盖（向后兼容 width-class 属性） */
    widthClass?: string;
    /** 是否允许点击遮罩层关闭 */
    closeOnBackdrop?: boolean;
    /** 是否允许按退出键关闭 */
    closeOnEsc?: boolean;
    /** 是否展示右上角关闭按钮 */
    showClose?: boolean;
    /** 忙碌中（阻止误触关闭） */
    busy?: boolean;
  }>(),
  {
    subtitle: "",
    size: "md",
    widthClass: "",
    closeOnBackdrop: true,
    closeOnEsc: true,
    showClose: true,
    busy: false
  }
);

const emit = defineEmits<{
  (e: "update:open", value: boolean): void;
  (e: "close"): void;
  /** 当未处于忙碌态但关闭被 close-on-esc 或 close-on-backdrop 拦截时向上通知（供外层脏表单弹放弃确认） */
  (e: "blocked-close", reason: "esc" | "backdrop"): void;
}>();

const SIZE_CLASS_MAP: Record<ModalSize, string> = {
  sm: "max-w-md",
  md: "max-w-lg",
  lg: "max-w-2xl",
  xl: "max-w-4xl",
  "2xl": "max-w-5xl"
};

const ui = useUiStore();
const panelWidthClass = computed(() => props.widthClass?.trim() || SIZE_CLASS_MAP[props.size]);
const dialog = ref<HTMLElement | null>(null);
const dialogId = Symbol("modal-dialog");
const titleId = `nexus-modal-title-${Math.random().toString(36).slice(2, 9)}`;
let opener: HTMLElement | null = null;
let countedOpen = false;
let countedBusy = false;

function syncBusyRegistration(isOpen: boolean, isBusy: boolean): void {
  const shouldCount = isOpen && isBusy;
  if (shouldCount && !countedBusy) {
    countedBusy = true;
    ui.registerModalBusy();
  } else if (!shouldCount && countedBusy) {
    countedBusy = false;
    ui.unregisterModalBusy();
  }
}

function requestClose(): void {
  if (props.busy) return;
  emit("update:open", false);
  emit("close");
}

function handleBackdropClick(): void {
  if (props.busy) return;
  if (props.closeOnBackdrop) {
    requestClose();
  } else {
    emit("blocked-close", "backdrop");
  }
}

function handleKeydown(ev: KeyboardEvent): void {
  if (!props.open || !isTopOverlay(dialogId)) return;
  if (ev.key === "Escape") {
    ev.stopImmediatePropagation();
    if (props.busy) return;
    if (props.closeOnEsc) {
      ev.preventDefault();
      requestClose();
    } else {
      ev.preventDefault();
      emit("blocked-close", "esc");
    }
    return;
  }
  if (ev.key === "Tab" && dialog.value) {
    trapTabKeyInContainer(ev, dialog.value);
  }
}

function activateDialog(): void {
  pushOverlay(dialogId);
  if (!countedOpen) {
    countedOpen = true;
    ui.registerModalOpen();
  }
  syncBusyRegistration(true, props.busy);
  opener = document.activeElement instanceof HTMLElement ? document.activeElement : null;
  window.addEventListener("keydown", handleKeydown);
  void nextTick(() => {
    if (!isTopOverlay(dialogId) || !dialog.value) return;
    const autoTarget = dialog.value.querySelector<HTMLElement>("[data-autofocus]:not([disabled])");
    if (autoTarget && autoTarget.getClientRects().length > 0) {
      autoTarget.focus({ preventScroll: true });
    } else {
      dialog.value.focus({ preventScroll: true });
    }
  });
}

function deactivateDialog(): void {
  const wasTop = removeOverlay(dialogId);
  if (countedOpen) {
    countedOpen = false;
    ui.registerModalClose();
  }
  syncBusyRegistration(false, false);
  window.removeEventListener("keydown", handleKeydown);
  if (wasTop && opener?.isConnected) {
    opener.focus({ preventScroll: true });
  }
  opener = null;
}

watch(
  () => props.open,
  (isOpen) => {
    if (typeof window === "undefined") return;
    if (isOpen) activateDialog();
    else deactivateDialog();
  },
  { immediate: true }
);

watch(
  () => props.busy,
  (isBusy) => {
    if (typeof window === "undefined") return;
    syncBusyRegistration(props.open, isBusy);
  }
);

onBeforeUnmount(deactivateDialog);
</script>

<template>
  <Teleport to="body">
    <Transition
      enter-active-class="transition duration-150 ease-out"
      enter-from-class="opacity-0"
      enter-to-class="opacity-100"
      leave-active-class="transition duration-120 ease-in"
      leave-from-class="opacity-100"
      leave-to-class="opacity-0"
    >
      <div
        v-if="open"
        ref="dialog"
        tabindex="-1"
        class="fixed inset-0 z-50 flex items-center justify-center overscroll-contain p-2.5 sm:p-5"
        role="dialog"
        aria-modal="true"
        :aria-labelledby="titleId"
      >
        <!-- 半透明磨砂背景遮罩 -->
        <div
          class="fixed inset-0 touch-none bg-slate-950/45 backdrop-blur-[5px]"
          @click="handleBackdropClick"
        />

        <!-- 弹窗主体容器（高奢玻璃层次 + 弹性微缩放入场 + 限制最大视口高度兼顾手机与 900px 屏） -->
        <div
          class="nexus-card nexus-modal-in relative z-10 flex max-h-[90dvh] w-full flex-col overflow-hidden bg-nexus-surface text-nexus-text shadow-glass sm:max-h-[88dvh]"
          :class="panelWidthClass"
        >
          <!-- 吸顶页头（手机端精简内边距释放正文视野，关闭按钮保底 36x36px 触控热区） -->
          <div
            class="modal-heading flex shrink-0 items-start justify-between gap-2.5 border-b border-nexus-border px-4 py-3 sm:gap-3 sm:px-5 sm:py-4"
          >
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-center gap-2">
                <slot name="icon" />
                <h3 :id="titleId" class="min-w-0 break-words text-base font-semibold tracking-tight text-nexus-text sm:text-lg">
                  {{ title }}
                </h3>
                <slot name="badge" />
              </div>
              <p v-if="subtitle" class="modal-subtitle mt-1 text-xs leading-relaxed text-nexus-muted">
                {{ subtitle }}
              </p>
            </div>
            <button
              v-if="showClose"
              type="button"
              :disabled="busy"
              aria-label="关闭弹窗"
              class="modal-close inline-flex h-11 w-11 shrink-0 items-center justify-center rounded-xl text-nexus-muted transition-colors hover:bg-nexus-elevated hover:text-nexus-text disabled:cursor-not-allowed disabled:opacity-40 sm:h-8 sm:w-8"
              @click="requestClose"
            >
              <X class="h-4 w-4" />
            </button>
          </div>

          <!-- 可独立纵向滚动的中间正文区域 -->
          <div class="modal-body-scroll min-h-0 flex-1 overflow-y-auto px-4 py-3.5 sm:px-5 sm:py-4">
            <slot />
          </div>

          <!-- 可选吸底页脚（兼容底部安全区防裁切提交按钮） -->
          <div
            v-if="$slots.footer"
              class="modal-actions flex shrink-0 flex-wrap items-center justify-end gap-2 border-t border-nexus-border bg-nexus-elevated/40 px-4 py-3 sm:px-5 sm:py-3.5"
            style="padding-bottom: max(0.75rem, env(safe-area-inset-bottom, 0px))"
          >
            <slot name="footer" />
          </div>
        </div>
      </div>
    </Transition>
  </Teleport>
</template>

<style scoped>
.nexus-modal-in { border-radius: calc(var(--nexus-radius) + 4px); }
.modal-heading {
  background: linear-gradient(110deg, rgb(var(--nexus-accent-rgb) / .078), transparent 70%);
  overflow-wrap: anywhere;
}
.modal-heading h3 { line-height: 1.45; }
.modal-subtitle { text-wrap: pretty; }
.modal-actions { box-shadow: 0 -5px 13px -10px rgb(12 50 93 / .16); }
.modal-close:enabled:hover { color: var(--nexus-accent); border-color: rgb(var(--nexus-accent-rgb) / .45); }
.modal-close { border: 1px solid var(--nexus-border); background: var(--nexus-surface); border-radius: 10px; }
.modal-body-scroll { scrollbar-gutter: stable; overscroll-behavior: contain; scroll-padding-block: .75rem; }
@media (max-width: 639px) {
  .modal-body-scroll { scrollbar-gutter: auto; }
  .nexus-modal-in { border-radius: var(--nexus-radius); }
}
</style>
