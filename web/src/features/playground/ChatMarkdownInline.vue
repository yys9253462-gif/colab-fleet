<script setup lang="ts">
// 统一标记文本内联节点安全渲染组件（全量覆盖行内代码、加粗、斜体、删除线与安全外链，供段落/标题/引用/列表/表格共用）
import type { InlineNode } from "./chatMarkdown";

withDefaults(
  defineProps<{
    nodes: InlineNode[];
    codeClass?: string;
    strongClass?: string;
  }>(),
  {
    codeClass: "rounded border border-nexus-border/70 bg-nexus-surface px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400",
    strongClass: "font-semibold text-nexus-text"
  }
);
</script>

<template>
  <template v-for="(n, ni) in nodes" :key="ni">
    <code v-if="n.kind === 'code'" :class="codeClass">{{ n.text }}</code>
    <strong v-else-if="n.kind === 'strong'" :class="strongClass">{{ n.text }}</strong>
    <em v-else-if="n.kind === 'em'" class="italic">{{ n.text }}</em>
    <del v-else-if="n.kind === 'del'" class="line-through opacity-75">{{ n.text }}</del>
    <a
      v-else-if="n.kind === 'link'"
      :href="n.href"
      target="_blank"
      rel="noopener noreferrer"
      class="text-sky-600 underline hover:text-sky-500 dark:text-sky-400"
    >{{ n.text }}</a>
    <template v-else>{{ n.text }}</template>
  </template>
</template>
