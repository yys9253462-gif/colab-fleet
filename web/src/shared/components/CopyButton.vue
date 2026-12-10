<script setup lang="ts">
// 安全一键复制按钮（内建降级选区兜底、翠绿反馈与可选全局轻提示）
import { computed, onBeforeUnmount, ref } from "vue";
import { Check, Copy } from "lucide-vue-next";
import { copyToClipboard } from "@/shared/utils/format";
import { useUiStore } from "@/shared/stores/uiStore";

const props = withDefaults(
  defineProps<{
    /** 待复制的文本内容 */
    text: string;
    /** 默认按钮文案 */
    label?: string;
    /** 复制成功后临时文案 */
    copiedLabel?: string;
    /** 用于全局提示的名称（如「网关地址」「密钥」） */
    toastTarget?: string;
    /** 是否触发全局吐司通知 */
    showToast?: boolean;
    /** 仅展示图标不展示文字 */
    iconOnly?: boolean;
    /** 外观风格 */
    variant?: "outline" | "subtle" | "ghost" | "solid" | "dark";
    /** 按钮尺寸 */
    size?: "xs" | "sm" | "md";
    /** 禁用态 */
    disabled?: boolean;
  }>(),
  {
    label: "复制",
    copiedLabel: "已复制",
    toastTarget: "",
    showToast: true,
    iconOnly: false,
    variant: "outline",
    size: "sm",
    disabled: false
  }
);

const emit = defineEmits<{
  (e: "copied", ok: boolean): void;
}>();

const ui = useUiStore();
const copied = ref(false);
let resetTimer: number | null = null;

const VARIANT_CLASS_MAP: Record<"outline" | "subtle" | "ghost" | "solid" | "dark", string> = {
  outline:
    "border border-nexus-border bg-nexus-surface text-nexus-muted hover:border-sky-500/40 hover:text-nexus-text",
  subtle:
    "border border-transparent bg-nexus-elevated text-nexus-muted hover:text-nexus-text",
  ghost:
    "border border-transparent bg-transparent text-nexus-muted hover:bg-nexus-elevated hover:text-nexus-text",
  solid:
    "border border-blue-600 bg-gradient-to-b from-blue-600 to-indigo-600 text-white hover:from-blue-500 hover:to-indigo-500",
  dark:
    "border border-slate-700/90 bg-slate-800/90 text-slate-200 hover:border-sky-500/50 hover:bg-slate-800 hover:text-white"
};

const SIZE_CLASS_MAP: Record<"xs" | "sm" | "md", string> = {
  xs: "px-2 py-1 text-[11px] gap-1 rounded-lg",
  sm: "px-2.5 py-1.5 text-xs gap-1.5 rounded-xl",
  md: "px-3.5 py-2 text-xs gap-1.5 rounded-xl"
};

const buttonClass = computed(() => {
  if (copied.value) {
    if (props.variant === "dark") {
      return `${SIZE_CLASS_MAP[props.size]} border border-emerald-400/45 bg-emerald-500/20 text-emerald-300`;
    }
    return `${SIZE_CLASS_MAP[props.size]} border border-emerald-500/40 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300`;
  }
  return `${SIZE_CLASS_MAP[props.size]} ${VARIANT_CLASS_MAP[props.variant]}`;
});

async function handleCopy(): Promise<void> {
  if (props.disabled || !props.text) return;
  const ok = await copyToClipboard(props.text);
  emit("copied", ok);
  if (ok) {
    copied.value = true;
    if (resetTimer !== null) {
      window.clearTimeout(resetTimer);
    }
    resetTimer = window.setTimeout(() => {
      copied.value = false;
      resetTimer = null;
    }, 1800);
    if (props.showToast) {
      ui.notify("success", props.toastTarget ? `已复制${props.toastTarget}` : "已复制到剪贴板");
    }
  } else if (props.showToast) {
    ui.notify("error", "复制失败", "浏览器限制了剪贴板访问，请手动选中复制");
  }
}

onBeforeUnmount(() => {
  if (resetTimer !== null) {
    window.clearTimeout(resetTimer);
    resetTimer = null;
  }
});
</script>

<template>
  <button
    type="button"
    :disabled="disabled || !text"
    :title="copied ? copiedLabel : `复制${toastTarget || ''}`"
    :aria-label="copied ? copiedLabel : `复制${toastTarget || label}`"
    class="inline-flex shrink-0 items-center justify-center whitespace-nowrap font-medium transition-all disabled:cursor-not-allowed disabled:opacity-45"
    :class="buttonClass"
    @click.stop="handleCopy"
  >
    <Check v-if="copied" class="h-3.5 w-3.5 shrink-0" />
    <Copy v-else class="h-3.5 w-3.5 shrink-0" />
    <span v-if="!iconOnly">{{ copied ? copiedLabel : label }}</span>
  </button>
</template>
