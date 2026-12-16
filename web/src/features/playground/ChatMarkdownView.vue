<script setup lang="ts">
// 零依赖旗舰级标记文本渲染组件（纯模板节点安全插值、八语言语法着色、行号切换、长代码折叠、增量按块复用与统一内联渲染）
import { computed, reactive } from "vue";
import { ChevronDown, ChevronUp, ListOrdered } from "lucide-vue-next";
import CopyButton from "@/shared/components/CopyButton.vue";
import HighlightedCodeBlock from "./HighlightedCodeBlock.vue";
import ChatMarkdownInline from "./ChatMarkdownInline.vue";
import { parseMarkdownIncremental, type MarkdownIncrementalState } from "./chatMarkdown";
import { normalizeCodeLang } from "./codeHighlight";

const props = withDefaults(
  defineProps<{
    content: string;
    streaming?: boolean;
  }>(),
  {
    streaming: false
  }
);

let parseCache: MarkdownIncrementalState | null = null;
const blocks = computed(() => {
  parseCache = parseMarkdownIncremental(props.content || "", parseCache);
  return parseCache.blocks;
});

const CODE_COLLAPSE_THRESHOLD = 28;
const CODE_COLLAPSE_PREVIEW = 18;
const lineNumToggleMap = reactive<Record<number, boolean>>({});
const expandedCodeMap = reactive<Record<number, boolean>>({});

function isLineNumbersShown(idx: number, lineCount: number): boolean {
  if (idx in lineNumToggleMap) return lineNumToggleMap[idx];
  return lineCount >= 5;
}

function toggleLineNumbers(idx: number, lineCount: number): void {
  lineNumToggleMap[idx] = !isLineNumbersShown(idx, lineCount);
}

function isCodeCollapsed(idx: number, lineCount: number): boolean {
  return lineCount > CODE_COLLAPSE_THRESHOLD && !expandedCodeMap[idx];
}

function toggleCodeExpand(idx: number): void {
  expandedCodeMap[idx] = !expandedCodeMap[idx];
}
</script>

<template>
  <div class="space-y-2.5 break-words leading-relaxed text-nexus-text">
    <template v-for="(blk, idx) in blocks" :key="idx">
      <!-- 旗舰深色语法着色代码块（含规范语言徽标、预计算行数、防复制行号开关与超长折叠） -->
      <div
        v-if="blk.kind === 'code'"
        class="overflow-hidden rounded-xl border border-slate-300/80 bg-slate-950 text-slate-100 shadow-sm dark:border-slate-800/90"
      >
        <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-800/90 bg-slate-900/95 px-3 py-1.5">
          <div class="flex items-center gap-2">
            <span class="flex items-center gap-1" aria-hidden="true">
              <span class="h-2 w-2 rounded-full bg-rose-500/75" />
              <span class="h-2 w-2 rounded-full bg-amber-400/75" />
              <span class="h-2 w-2 rounded-full bg-emerald-400/75" />
            </span>
            <span class="font-mono text-[10px] font-semibold tracking-wide text-sky-300">
              {{ normalizeCodeLang(blk.lang).label }}
            </span>
            <span class="font-mono text-[10px] tabular-nums text-slate-500">
              {{ blk.lineCount }} 行
            </span>
          </div>
          <div class="flex items-center gap-1.5">
            <button
              type="button"
              :title="isLineNumbersShown(idx, blk.lineCount) ? '隐藏左侧行号' : '显示左侧行号（复制时不带行号）'"
              class="inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[10px] transition"
              :class="
                isLineNumbersShown(idx, blk.lineCount)
                  ? 'border-sky-500/45 bg-sky-500/15 text-sky-300'
                  : 'border-slate-700/80 bg-slate-800/80 text-slate-400 hover:text-slate-200'
              "
              @click="toggleLineNumbers(idx, blk.lineCount)"
            >
              <ListOrdered class="h-2.5 w-2.5" />
              行号
            </button>
            <button
              v-if="blk.lineCount > CODE_COLLAPSE_THRESHOLD"
              type="button"
              class="inline-flex items-center gap-0.5 rounded-md border border-slate-700/80 bg-slate-800/80 px-1.5 py-0.5 text-[10px] text-slate-300 transition hover:border-sky-500/45 hover:text-white"
              @click="toggleCodeExpand(idx)"
            >
              <ChevronDown v-if="isCodeCollapsed(idx, blk.lineCount)" class="h-3 w-3" />
              <ChevronUp v-else class="h-3 w-3" />
              {{ isCodeCollapsed(idx, blk.lineCount) ? "展开全部" : "收起" }}
            </button>
            <CopyButton :text="blk.code" label="复制" toast-target="代码块" variant="dark" size="xs" />
          </div>
        </div>
        <div class="overflow-x-auto px-3 py-2.5">
          <HighlightedCodeBlock
            :code="blk.code"
            :lang="blk.lang"
            :plain="Boolean(props.streaming && !blk.closed)"
            :show-line-numbers="isLineNumbersShown(idx, blk.lineCount)"
            :max-lines="isCodeCollapsed(idx, blk.lineCount) ? CODE_COLLAPSE_PREVIEW : 0"
          />
        </div>
        <button
          v-if="isCodeCollapsed(idx, blk.lineCount)"
          type="button"
          class="flex w-full items-center justify-center gap-1 border-t border-slate-800/80 bg-slate-900/80 py-1.5 text-[11px] font-medium text-sky-300 transition hover:bg-slate-800/90 hover:text-sky-200"
          @click="toggleCodeExpand(idx)"
        >
          <ChevronDown class="h-3.5 w-3.5" />
          展开剩余 {{ blk.lineCount - CODE_COLLAPSE_PREVIEW }} 行代码
        </button>
      </div>

      <!-- 标题（清晰层级字阶） -->
      <h4
        v-else-if="blk.kind === 'heading'"
        class="font-semibold tracking-tight text-nexus-text"
        :class="
          blk.level === 1
            ? 'border-b border-nexus-border/70 pb-1 pt-1.5 text-[15px]'
            : blk.level === 2
            ? 'pt-1 text-[13.5px]'
            : 'pt-0.5 text-xs'
        "
      >
        <ChatMarkdownInline :nodes="blk.nodes" strong-class="font-semibold" />
      </h4>

      <!-- 分割线 -->
      <hr v-else-if="blk.kind === 'hr'" class="my-2 border-nexus-border/80" />

      <!-- 引用块 -->
      <blockquote
        v-else-if="blk.kind === 'blockquote'"
        class="space-y-1 rounded-r-xl border-l-[3px] border-sky-500/75 bg-nexus-surface/80 px-3 py-2 text-[11px] text-nexus-muted"
      >
        <div v-for="(lineNodes, li) in blk.lines" :key="li">
          <ChatMarkdownInline
            :nodes="lineNodes"
            code-class="rounded bg-nexus-elevated px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400"
          />
        </div>
      </blockquote>

      <!-- 无序列表 -->
      <ul v-else-if="blk.kind === 'ul'" class="list-disc space-y-1 pl-5">
        <li v-for="(itemNodes, ii) in blk.items" :key="ii">
          <ChatMarkdownInline
            :nodes="itemNodes"
            code-class="rounded bg-nexus-surface px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400"
          />
        </li>
      </ul>

      <!-- 有序列表 -->
      <ol v-else-if="blk.kind === 'ol'" :start="blk.start" class="list-decimal space-y-1 pl-5">
        <li v-for="(itemNodes, ii) in blk.items" :key="ii">
          <ChatMarkdownInline
            :nodes="itemNodes"
            code-class="rounded bg-nexus-surface px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400"
          />
        </li>
      </ol>

      <!-- 表格（带温和斑马纹与表头微光，全量支持表头与单元格内联格式） -->
      <div v-else-if="blk.kind === 'table'" class="overflow-x-auto rounded-xl border border-nexus-border">
        <table class="w-full text-left text-[11px]">
          <thead class="border-b border-nexus-border bg-nexus-surface/90 text-nexus-muted">
            <tr>
              <th v-for="(hNodes, hi) in blk.headers" :key="hi" class="whitespace-nowrap px-2.5 py-2 font-semibold">
                <ChatMarkdownInline
                  :nodes="hNodes"
                  code-class="rounded border border-nexus-border/70 bg-nexus-elevated px-1 font-mono text-[10px]"
                  strong-class="font-semibold"
                />
              </th>
            </tr>
          </thead>
          <tbody class="divide-y divide-nexus-border/70">
            <tr v-for="(row, ri) in blk.rows" :key="ri" class="even:bg-nexus-surface/40 hover:bg-sky-500/5">
              <td v-for="(cellNodes, ci) in row" :key="ci" class="px-2.5 py-1.5 align-top">
                <ChatMarkdownInline
                  :nodes="cellNodes"
                  code-class="rounded border border-nexus-border/70 bg-nexus-surface px-1 py-0.5 font-mono text-[10px] text-sky-600 dark:text-sky-400"
                />
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- 普通段落 -->
      <p v-else class="m-0 whitespace-pre-wrap">
        <template v-for="(lineNodes, li) in blk.lines" :key="li">
          <br v-if="li > 0" />
          <ChatMarkdownInline :nodes="lineNodes" />
        </template>
      </p>
    </template>
  </div>
</template>
