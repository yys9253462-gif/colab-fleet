<script setup lang="ts">
// 零依赖多语言语法着色代码块展示组件（纯 Vue 节点安全插值，支持防复制行号栏与自动折行切换）
import { computed } from "vue";
import { highlightCodeLines, TOKEN_COLOR_CLASS } from "./codeHighlight";

const props = withDefaults(
  defineProps<{
    code: string;
    lang?: string;
    showLineNumbers?: boolean;
    wrapLines?: boolean;
    maxLines?: number;
  }>(),
  {
    lang: "",
    showLineNumbers: false,
    wrapLines: false,
    maxLines: 0
  }
);

const allLines = computed(() => highlightCodeLines(props.code || "", props.lang));
const visibleLines = computed(() =>
  props.maxLines > 0 && allLines.value.length > props.maxLines
    ? allLines.value.slice(0, props.maxLines)
    : allLines.value
);
const lineNoWidthClass = computed(() => {
  const count = allLines.value.length;
  if (count >= 1000) return "w-10";
  if (count >= 100) return "w-8";
  return "w-6";
});
</script>

<template>
  <pre
    class="m-0 font-mono text-[11px] leading-relaxed text-slate-100"
    :class="wrapLines ? 'whitespace-pre-wrap break-all' : 'min-w-max whitespace-pre'"
  ><code class="block"><div
    v-for="(lineTokens, lineIdx) in visibleLines"
    :key="lineIdx"
    class="flex items-start"
  ><span
      v-if="showLineNumbers"
      aria-hidden="true"
      class="mr-3 shrink-0 select-none text-right font-mono text-[10px] tabular-nums text-slate-600"
      :class="lineNoWidthClass"
    >{{ lineIdx + 1 }}</span><span class="min-w-0 flex-1"><template v-if="lineTokens.length > 0"><span
        v-for="(tok, tokIdx) in lineTokens"
        :key="tokIdx"
        :class="TOKEN_COLOR_CLASS[tok.kind]"
      >{{ tok.text }}</span></template><template v-else>&nbsp;</template></span></div></code></pre>
</template>
