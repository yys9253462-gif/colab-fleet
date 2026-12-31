<script setup lang="ts">
import { computed, ref } from "vue";
import { ChevronDown, ChevronUp, RotateCcw, SlidersHorizontal } from "lucide-vue-next";
import { CHAT_MAX_TOKENS_MAX, CHAT_MAX_TOKENS_MIN, validateMaxTokensInput } from "./chatReply";

defineProps<{
  streaming: boolean;
  quickPrompts: readonly { label: string; text: string }[];
}>();
const emit = defineEmits<{ send: [prompt: string] }>();

const temperatureInput = defineModel<string | number>("temperature", { required: true });
const topPInput = defineModel<string | number>("topP", { required: true });
const maxTokensInput = defineModel<string | number>("maxTokens", { required: true });
const systemPrompt = defineModel<string>("systemPrompt", { required: true });
const mobileParamsOpen = ref(false);

const ROLE_PRESETS = [
  { key: "default", label: "通用助手", prompt: "" },
  { key: "architect", label: "代码专家", prompt: "你是资深全栈与系统架构师，回答简洁准确，直接给出可运行代码与边界说明。" },
  { key: "reasoning", label: "逻辑推理", prompt: "你是严谨的数学与逻辑推理专家，先拆解条件再逐步推导，最后给出清晰结论。" },
  { key: "translator", label: "翻译润色", prompt: "你是专业中英技术翻译与文案润色专家，保留专有名词准确度，输出自然流畅的简体中文。" },
  { key: "concise", label: "精简总结", prompt: "请用极简结构化要点回答问题，直击核心结论，杜绝客套话。" }
] as const;

const hasCustomParams = computed(() =>
  [temperatureInput.value, topPInput.value, maxTokensInput.value].some((value) => value !== "")
);
const maxTokensError = computed(() => {
  const res = validateMaxTokensInput(maxTokensInput.value);
  return res.ok ? "" : res.error;
});
const activePresetKey = computed(() => {
  const cur = systemPrompt.value.trim();
  const matched = ROLE_PRESETS.find((p) => p.prompt === cur);
  return matched ? matched.key : "";
});

function resetNeutralParams(): void {
  temperatureInput.value = "";
  topPInput.value = "";
  maxTokensInput.value = "";
}
</script>

<template>
  <div class="sampling nexus-card min-w-0 rounded-2xl text-xs lg:overflow-y-auto lg:p-4">
    <!-- 移动端单行可展开摘要条 -->
    <button
      type="button"
      :aria-expanded="mobileParamsOpen"
      class="flex min-h-11 w-full items-center justify-between gap-2 px-3.5 py-2.5 text-left lg:hidden"
      @click="mobileParamsOpen = !mobileParamsOpen"
    >
      <div class="sampling-summary flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1">
        <SlidersHorizontal class="h-3.5 w-3.5 shrink-0 text-sky-500" />
        <span class="font-semibold text-nexus-text">采样参数与人设</span>
        <span
          class="whitespace-nowrap rounded-full px-2 py-0.5 text-[10px] font-medium"
          :class="
            hasCustomParams
              ? 'bg-sky-500/15 text-sky-700 dark:text-sky-300'
              : 'bg-emerald-500/12 text-emerald-700 dark:text-emerald-300'
          "
        >
          {{ hasCustomParams ? "已自定义参数" : "跟随在线热调" }}
        </span>
      </div>
      <span class="inline-flex shrink-0 items-center gap-1 text-xs text-nexus-muted">
        {{ mobileParamsOpen ? "收起" : "展开调节" }}
        <ChevronUp v-if="mobileParamsOpen" class="h-3.5 w-3.5" />
        <ChevronDown v-else class="h-3.5 w-3.5" />
      </span>
    </button>

    <div
      class="sampling-body space-y-4"
      :class="mobileParamsOpen ? 'border-t border-nexus-border p-3.5 lg:border-0 lg:p-0' : 'hidden lg:block'"
    >
      <div class="sampling-head flex flex-wrap items-center justify-between gap-2 border-b border-nexus-border pb-3">
        <span class="hidden items-center gap-1.5 text-sm font-semibold text-nexus-text lg:inline-flex">
          <SlidersHorizontal class="h-4 w-4 text-nexus-accent" />采样参数与人设预设
        </span>
        <span class="text-xs text-nexus-muted lg:hidden">参数微调</span>
        <button
          v-if="hasCustomParams"
          type="button"
          class="inline-flex min-h-[32px] items-center gap-1 rounded-md border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-xs text-nexus-muted hover:text-nexus-text sm:min-h-0 sm:px-2 sm:py-0.5 sm:text-[10px]"
          @click="resetNeutralParams"
        >
          <RotateCcw class="h-2.5 w-2.5" />
          恢复中性默认
        </button>
        <span v-else class="rounded-full bg-emerald-500/12 px-2 py-0.5 text-[10px] font-medium text-emerald-700 dark:text-emerald-300">
          跟随在线模型热调
        </span>
      </div>

      <div class="sampling-grid grid grid-cols-3 items-end gap-2">
        <label class="block min-w-0 space-y-1">
          <span class="text-xs text-nexus-muted">温度（0~2）</span>
          <input
            v-model="temperatureInput"
            type="number"
            step="0.05"
            min="0"
            max="2"
            placeholder="跟热调"
            class="nexus-input num-tabular min-w-0 px-2"
          />
        </label>
        <label class="block min-w-0 space-y-1">
          <span class="text-xs text-nexus-muted">核采样 Top-P</span>
          <input
            v-model="topPInput"
            type="number"
            step="0.05"
            min="0.05"
            max="1"
            placeholder="跟热调"
            class="nexus-input num-tabular min-w-0 px-2"
          />
        </label>
        <label class="block min-w-0 space-y-1">
          <span class="text-xs text-nexus-muted">最大输出</span>
          <input
            v-model="maxTokensInput"
            type="number"
            inputmode="numeric"
            step="1"
            :min="CHAT_MAX_TOKENS_MIN"
            :max="CHAT_MAX_TOKENS_MAX"
            :aria-invalid="Boolean(maxTokensError)"
            placeholder="不截断"
            class="nexus-input num-tabular min-w-0 px-2"
            :class="maxTokensError ? 'border-rose-500/70 focus:border-rose-500' : ''"
          />
        </label>
      </div>
      <p
        v-if="maxTokensError"
        role="alert"
        data-testid="max-tokens-error"
        class="rounded-lg border border-rose-500/35 bg-rose-500/10 px-2.5 py-1.5 text-[11px] leading-relaxed text-rose-700 dark:text-rose-300"
      >
        {{ maxTokensError }}
      </p>

      <div class="space-y-2">
        <span class="block font-medium text-nexus-secondary">系统指令</span>
        <div class="preset-grid grid grid-cols-2 gap-1.5">
          <button
            v-for="p in ROLE_PRESETS"
            :key="p.key"
            type="button"
            :aria-pressed="activePresetKey === p.key"
            class="min-h-11 rounded-lg border px-2 font-medium sm:min-h-8"
            :class="
              activePresetKey === p.key
                ? 'border-nexus-accent/40 bg-nexus-accent-soft text-nexus-accent'
                : 'border-nexus-border text-nexus-secondary hover:border-nexus-accent/40'
            "
            @click="systemPrompt = p.prompt"
          >
            {{ p.label }}
          </button>
        </div>
        <textarea
          v-model="systemPrompt"
          rows="2"
          placeholder="选填：自定义系统角色指令..."
          aria-label="系统指令"
          class="nexus-input resize-y bg-nexus-bg leading-relaxed lg:min-h-32"
        />
      </div>

      <div v-if="quickPrompts.length" class="space-y-1.5 border-t border-nexus-border pt-2.5">
        <span class="block text-xs text-nexus-muted">快捷提问</span>
        <button
          v-for="qp in quickPrompts"
          :key="qp.label"
          type="button"
          :disabled="streaming"
          class="block w-full rounded-xl border border-nexus-border bg-nexus-elevated px-2.5 py-2 text-left transition hover:border-sky-500/40 disabled:opacity-50"
          @click="emit('send', qp.text)"
        >
          <div class="font-medium text-nexus-accent">{{ qp.label }} →</div>
          <div class="mt-0.5 line-clamp-1 text-xs text-nexus-muted">{{ qp.text }}</div>
        </button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.sampling {
  container-type: inline-size;
  background-image: linear-gradient(145deg, rgb(var(--nexus-accent-rgb) / .05), transparent 35%);
  overflow-wrap: anywhere;
}
.sampling-head button { min-height: 2rem; font-size: calc(.6875rem * var(--nexus-font-scale)); }
.sampling-grid label > span, .sampling-body > div > span.block { color: var(--nexus-secondary); font-weight: 600; }
.sampling-grid input { padding-inline: .5rem; font-size: var(--studio-label); }
.sampling .preset-grid button { min-height: 2.375rem; }
.sampling .preset-grid [aria-pressed="true"] {
  color: var(--nexus-accent);
  font-weight: 650;
  border-color: var(--nexus-accent);
}
.sampling textarea:focus { background-color: var(--nexus-surface); }
@media (max-width: 639px), (pointer: coarse) {
  .sampling .preset-grid button, .sampling-head button { min-height: 2.75rem; }
}
@container (max-width: 24rem) {
  .sampling-summary svg { display: none; }
  .sampling-summary { column-gap: .375rem; }
}
.preset-grid button { overflow-wrap: anywhere; padding-block: .375rem; }
.preset-grid button:first-child { grid-column: 1/-1; }
.sampling-grid input { font-family: var(--nexus-display); }
@media (min-width: 1024px) {
  .sampling { height: var(--chat-height, auto); }
}
@container (max-width: 20rem) {
  .sampling-grid { grid-template-columns: repeat(2, minmax(0, 1fr)); }
  .sampling-grid label:last-child { grid-column: 1/-1; }
}
</style>
