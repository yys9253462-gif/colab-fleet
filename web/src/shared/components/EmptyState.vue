<script setup lang="ts">
// 空列表、无搜索结果与首次使用的操作入口
export type EmptyIllustration =
  | "inbox"
  | "models"
  | "nodes"
  | "search"
  | "shield"
  | "chart"
  | "terminal";

withDefaults(
  defineProps<{
    /** 主标题 */
    title: string;
    /** 补充引导说明 */
    description?: string;
    /** 预设场景矢量插画 */
    illustration?: EmptyIllustration;
    /** 主行动按钮文案 */
    primaryLabel?: string;
    /** 次行动按钮文案 */
    secondaryLabel?: string;
    /** 底部补充轻注 */
    footnote?: string;
    /** 紧凑模式（适配卡片内部或折叠区域） */
    compact?: boolean;
  }>(),
  {
    description: "",
    illustration: "inbox",
    primaryLabel: "",
    secondaryLabel: "",
    footnote: "",
    compact: false
  }
);

const emit = defineEmits<{
  (e: "primary"): void;
  (e: "secondary"): void;
}>();
</script>

<template>
  <div
    class="empty-surface relative flex flex-col items-center justify-center overflow-hidden rounded-xl border border-nexus-border bg-nexus-surface text-center"
    :class="compact ? 'px-5 py-7' : 'px-6 py-11'"
  >
    <div
      aria-hidden="true"
      class="pointer-events-none nexus-dot-matrix absolute inset-x-0 -top-8 h-48 opacity-90"
    />

    <div
      class="empty-art relative flex items-center justify-center rounded-2xl bg-nexus-accent-soft ring-4 ring-nexus-surface"
      :class="compact ? 'h-12 w-12' : 'h-16 w-16'"
    >
      <slot name="icon">
        <!-- 账号与安全护盾 -->
        <svg v-if="illustration === 'shield'" viewBox="0 0 80 80" fill="none" :class="compact ? 'h-8 w-8' : 'h-11 w-11'" aria-hidden="true">
          <circle cx="40" cy="40" r="34" class="stroke-sky-500/20" stroke-width="1.5" stroke-dasharray="4 4" />
          <path d="M40 16L58 23V38.5C58 50.2 50.3 59.8 40 64C29.7 59.8 22 50.2 22 38.5V23L40 16Z" class="fill-sky-500/10 stroke-sky-500" stroke-width="1.8" stroke-linejoin="round" />
          <circle cx="40" cy="34" r="5.5" class="stroke-indigo-500 dark:stroke-sky-300" stroke-width="1.8" />
          <path d="M31.5 49C33.2 44.8 36.2 43 40 43C43.8 43 46.8 44.8 48.5 49" class="stroke-indigo-500 dark:stroke-sky-300" stroke-width="1.8" stroke-linecap="round" />
        </svg>

        <!-- 显卡节点 -->
        <svg v-else-if="illustration === 'nodes'" viewBox="0 0 80 80" fill="none" :class="compact ? 'h-8 w-8' : 'h-11 w-11'" aria-hidden="true">
          <rect x="14" y="24" width="52" height="32" rx="7" class="fill-indigo-500/10 stroke-indigo-500 dark:stroke-sky-400" stroke-width="1.8" />
          <circle cx="30" cy="40" r="8" class="stroke-sky-500" stroke-width="1.8" />
          <circle cx="30" cy="40" r="2.4" class="fill-sky-500" />
          <circle cx="50" cy="40" r="8" class="stroke-indigo-400" stroke-width="1.8" />
          <circle cx="50" cy="40" r="2.4" class="fill-indigo-400" />
          <path d="M24 56V62M32 56V62M48 56V62M56 56V62M28 18V24M52 18V24" class="stroke-sky-500/55" stroke-width="1.8" stroke-linecap="round" />
        </svg>

        <!-- 开源模型晶格 -->
        <svg v-else-if="illustration === 'models'" viewBox="0 0 80 80" fill="none" :class="compact ? 'h-8 w-8' : 'h-11 w-11'" aria-hidden="true">
          <path d="M40 14L62 26.5V53.5L40 66L18 53.5V26.5L40 14Z" class="fill-sky-500/10 stroke-sky-500" stroke-width="1.8" stroke-linejoin="round" />
          <path d="M40 14V40M40 40L62 26.5M40 40L18 26.5M40 40V66" class="stroke-indigo-500/65 dark:stroke-sky-300/65" stroke-width="1.6" />
          <circle cx="40" cy="40" r="4" class="fill-sky-500" />
          <circle cx="62" cy="26.5" r="2.4" class="fill-emerald-400" />
          <circle cx="18" cy="26.5" r="2.4" class="fill-indigo-400" />
        </svg>

        <!-- 远端终端工作台 -->
        <svg v-else-if="illustration === 'terminal'" viewBox="0 0 80 80" fill="none" :class="compact ? 'h-8 w-8' : 'h-11 w-11'" aria-hidden="true">
          <rect x="14" y="18" width="52" height="44" rx="8" class="fill-sky-500/10 stroke-sky-500" stroke-width="1.8" />
          <path d="M14 30H66" class="stroke-sky-500/35" stroke-width="1.6" />
          <circle cx="22" cy="24" r="2" class="fill-rose-400" />
          <circle cx="29" cy="24" r="2" class="fill-amber-400" />
          <circle cx="36" cy="24" r="2" class="fill-emerald-400" />
          <path d="M25 40L32 46L25 52M38 52H53" class="stroke-indigo-500 dark:stroke-sky-300" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" />
        </svg>

        <!-- 账本与趋势图 -->
        <svg v-else-if="illustration === 'chart'" viewBox="0 0 80 80" fill="none" :class="compact ? 'h-8 w-8' : 'h-11 w-11'" aria-hidden="true">
          <rect x="18" y="16" width="44" height="48" rx="7" class="fill-emerald-500/10 stroke-emerald-500" stroke-width="1.8" />
          <path d="M27 48L35 39L42 44L53 31" class="stroke-sky-500" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" />
          <path d="M27 56H53M27 25H42" class="stroke-emerald-500/50" stroke-width="1.6" stroke-linecap="round" />
        </svg>

        <!-- 筛选无结果 -->
        <svg v-else-if="illustration === 'search'" viewBox="0 0 80 80" fill="none" :class="compact ? 'h-8 w-8' : 'h-11 w-11'" aria-hidden="true">
          <circle cx="36" cy="36" r="16" class="fill-sky-500/10 stroke-sky-500" stroke-width="1.8" />
          <path d="M48 48L62 62" class="stroke-indigo-500 dark:stroke-sky-300" stroke-width="2.4" stroke-linecap="round" />
          <path d="M30 36H42" class="stroke-sky-500/70" stroke-width="1.8" stroke-linecap="round" />
        </svg>

        <!-- 通用星穹核心（inbox 默认） -->
        <svg v-else viewBox="0 0 80 80" fill="none" :class="compact ? 'h-8 w-8' : 'h-11 w-11'" aria-hidden="true">
          <circle cx="40" cy="40" r="14" class="fill-indigo-500/12 stroke-indigo-500 dark:stroke-sky-400" stroke-width="1.8" />
          <path d="M40 16V26M40 54V64M16 40H26M54 40H64" class="stroke-sky-500" stroke-width="1.8" stroke-linecap="round" />
          <circle cx="40" cy="14" r="2.6" class="fill-sky-500" />
          <circle cx="40" cy="66" r="2.6" class="fill-emerald-400" />
          <circle cx="14" cy="40" r="2.6" class="fill-indigo-400" />
          <circle cx="66" cy="40" r="2.6" class="fill-sky-400" />
        </svg>
      </slot>
    </div>

    <h3
      class="relative mt-3.5 font-semibold tracking-tight text-nexus-text"
      :class="compact ? 'text-sm' : 'text-[15px]'"
    >
      {{ title }}
    </h3>

    <p
      v-if="description"
      class="relative mt-1.5 max-w-md text-xs leading-relaxed text-nexus-muted"
    >
      {{ description }}
    </p>

    <div
      v-if="primaryLabel || secondaryLabel || $slots.actions"
      class="relative mt-4 flex flex-wrap items-center justify-center gap-2"
    >
      <slot name="actions">
        <button
          v-if="primaryLabel"
          type="button"
          class="nexus-btn-primary px-4 py-2"
          @click="emit('primary')"
        >
          {{ primaryLabel }}
        </button>
        <button
          v-if="secondaryLabel"
          type="button"
          class="nexus-btn-secondary px-4 py-2"
          @click="emit('secondary')"
        >
          {{ secondaryLabel }}
        </button>
      </slot>
    </div>

    <p v-if="footnote" class="relative mt-3 text-[11px] text-nexus-muted/90">
      {{ footnote }}
    </p>
  </div>
</template>

<style scoped>
.empty-surface {
  border-radius: var(--nexus-radius);
  background-image: radial-gradient(ellipse at 50% 10%, rgb(var(--nexus-accent-rgb) / .055), transparent 68%);
  overflow-wrap: anywhere;
}
.empty-surface > p { text-wrap: pretty; }
.empty-surface > h3 { font-size: calc(.9375rem * var(--nexus-font-scale)); }
.empty-surface > div:last-child { max-width: 100%; }
.empty-surface .nexus-dot-matrix { background-size: 18px 18px; }
.empty-art {
  background-image: linear-gradient(140deg, rgb(var(--nexus-accent-rgb) / .07), transparent);
  box-shadow: 0 0 0 5px var(--nexus-surface), 0 0 0 6px var(--nexus-border), 0 10px 25px -8px var(--nexus-glow-primary);
}
.empty-art::before, .empty-art::after {
  content: "";
  position: absolute;
  width: 5px;
  height: 5px;
  top: 18%;
  right: -22px;
  border-radius: 50%;
  background-color: var(--nexus-accent);
  opacity: .55;
}
.empty-art::after { top: 70%; left: -23px; height: 4px; width: 4px; }
</style>
