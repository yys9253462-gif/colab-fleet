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
    plain?: boolean;
  }>(),
  {
    lang: "",
    showLineNumbers: false,
    wrapLines: false,
    maxLines: 0,
    plain: false
  }
);

const visibleLines = computed(() => {
  const code = props.maxLines > 0
    ? props.code.split(/\r\n?|\n/, props.maxLines).join("\n")
    : props.code;
  // 流式未闭合代码块先按纯文本分行直出，待围栏闭合或流结束后再执行语法着色。
  if (props.plain) {
    return (code || "").replace(/\r\n?/g, "\n").split("\n").map((line) => (line ? [{ kind: "plain" as const, text: line }] : []));
  }
  return highlightCodeLines(code, props.lang);
});
const lineNoWidthClass = computed(() => {
  const count = visibleLines.value.length;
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
