<script setup lang="ts">
// 零依赖旗舰级 Markdown 渲染组件（纯 Vue 模板节点安全插值、八语言语法着色、行号切换、长代码折叠与优雅排印）
import { computed, reactive } from "vue";
import { ChevronDown, ChevronUp, ListOrdered } from "lucide-vue-next";
import CopyButton from "@/shared/components/CopyButton.vue";
import HighlightedCodeBlock from "./HighlightedCodeBlock.vue";
import { normalizeCodeLang } from "./codeHighlight";

interface InlineNode {
  kind: "text" | "code" | "strong" | "em" | "del" | "link";
  text: string;
  href?: string;
}

type MdBlock =
  | { kind: "code"; lang: string; code: string }
  | { kind: "heading"; level: number; nodes: InlineNode[] }
  | { kind: "hr" }
  | { kind: "blockquote"; lines: InlineNode[][] }
  | { kind: "ul"; items: InlineNode[][] }
  | { kind: "ol"; start: number; items: InlineNode[][] }
  | { kind: "table"; headers: InlineNode[][]; rows: InlineNode[][][] }
  | { kind: "paragraph"; lines: InlineNode[][] };

const props = defineProps<{
  content: string;
}>();

function isSafeHttpUrl(raw: string): boolean {
  const trimmed = raw.trim();
  return /^https?:\/\/[^\s<>]+$/i.test(trimmed);
}

function parseInline(input: string): InlineNode[] {
  const nodes: InlineNode[] = [];
  if (!input) return nodes;
  const pattern =
    /(`[^`\n]+`|\*\*[^*\n]+?\*\*|~~[^~\n]+?~~|\*[^*\n]+?\*|\[[^\]\n]+\]\((https?:\/\/[^\s)]+)\))/g;
  let lastIdx = 0;
  let match: RegExpExecArray | null = pattern.exec(input);
  while (match !== null) {
    if (match.index > lastIdx) {
      nodes.push({ kind: "text", text: input.slice(lastIdx, match.index) });
    }
    const token = match[0];
    if (token.startsWith("`") && token.endsWith("`")) {
      nodes.push({ kind: "code", text: token.slice(1, -1) });
    } else if (token.startsWith("**") && token.endsWith("**")) {
      nodes.push({ kind: "strong", text: token.slice(2, -2) });
    } else if (token.startsWith("~~") && token.endsWith("~~")) {
      nodes.push({ kind: "del", text: token.slice(2, -2) });
    } else if (token.startsWith("*") && token.endsWith("*")) {
      nodes.push({ kind: "em", text: token.slice(1, -1) });
    } else if (token.startsWith("[")) {
      const sepIdx = token.indexOf("](");
      const label = sepIdx > 1 ? token.slice(1, sepIdx) : token;
      const href = sepIdx > 1 ? token.slice(sepIdx + 2, -1) : "";
      if (isSafeHttpUrl(href)) {
        nodes.push({ kind: "link", text: label, href });
      } else {
        nodes.push({ kind: "text", text: token });
      }
    } else {
      nodes.push({ kind: "text", text: token });
    }
    lastIdx = match.index + token.length;
    match = pattern.exec(input);
  }
  if (lastIdx < input.length) {
    nodes.push({ kind: "text", text: input.slice(lastIdx) });
  }
  return nodes;
}

function splitTableRow(line: string): string[] {
  let clean = line.trim();
  if (clean.startsWith("|")) clean = clean.slice(1);
  if (clean.endsWith("|")) clean = clean.slice(0, -1);
  return clean.split("|").map((cell) => cell.trim());
}

function isTableSeparator(line: string): boolean {
  const trimmed = line.trim();
  if (!trimmed.includes("|") || !trimmed.includes("-")) return false;
  const cells = splitTableRow(trimmed);
  return cells.length > 0 && cells.every((c) => /^:?-{3,}:?$/.test(c));
}

function isBlockStarter(line: string, nextLine?: string): boolean {
  const t = line.trim();
  if (!t) return true;
  if (/^```/.test(t)) return true;
  if (/^#{1,6}\s+/.test(t)) return true;
  if (/^([-*_])\1{2,}$/.test(t)) return true;
  if (/^>\s?/.test(t)) return true;
  if (/^[-*+]\s+/.test(t)) return true;
  if (/^\d+\.\s+/.test(t)) return true;
  if (t.includes("|") && nextLine !== undefined && isTableSeparator(nextLine)) return true;
  return false;
}

function parseMarkdown(raw: string): MdBlock[] {
  const blocks: MdBlock[] = [];
  const lines = raw.replace(/\r\n?/g, "\n").split("\n");
  let i = 0;

  while (i < lines.length) {
    const line = lines[i];
    const trimmed = line.trim();

    if (!trimmed) {
      i += 1;
      continue;
    }

    // 围栏代码块（兼容流式尚未闭合的代码块）
    const fenceMatch = /^```([^\s`]*)/.exec(trimmed);
    if (fenceMatch) {
      const lang = fenceMatch[1] || "";
      const codeLines: string[] = [];
      i += 1;
      while (i < lines.length && !/^```\s*$/.test(lines[i].trim())) {
        codeLines.push(lines[i]);
        i += 1;
      }
      if (i < lines.length && /^```\s*$/.test(lines[i].trim())) {
        i += 1;
      }
      blocks.push({ kind: "code", lang, code: codeLines.join("\n") });
      continue;
    }

    // 标题
    const headingMatch = /^(#{1,6})\s+(.+)$/.exec(trimmed);
    if (headingMatch) {
      blocks.push({
        kind: "heading",
        level: Math.min(4, headingMatch[1].length),
        nodes: parseInline(headingMatch[2].trim())
      });
      i += 1;
      continue;
    }

    // 水平分割线
    if (/^([-*_])\1{2,}$/.test(trimmed)) {
      blocks.push({ kind: "hr" });
      i += 1;
      continue;
    }

    // GFM 表格
    if (trimmed.includes("|") && i + 1 < lines.length && isTableSeparator(lines[i + 1])) {
      const headers = splitTableRow(trimmed).map((cell) => parseInline(cell));
      i += 2;
      const rows: InlineNode[][][] = [];
      while (i < lines.length && lines[i].trim().includes("|") && !/^```/.test(lines[i].trim())) {
        const cells = splitTableRow(lines[i]);
        while (cells.length < headers.length) cells.push("");
        rows.push(cells.slice(0, headers.length).map((cell) => parseInline(cell)));
        i += 1;
      }
      blocks.push({ kind: "table", headers, rows });
      continue;
    }

    // 引用块
    if (/^>\s?/.test(trimmed)) {
      const qLines: InlineNode[][] = [];
      while (i < lines.length && /^>\s?/.test(lines[i].trim())) {
        qLines.push(parseInline(lines[i].trim().replace(/^>\s?/, "")));
        i += 1;
      }
      blocks.push({ kind: "blockquote", lines: qLines });
      continue;
    }

    // 无序列表
    if (/^[-*+]\s+/.test(trimmed)) {
      const items: InlineNode[][] = [];
      while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
        items.push(parseInline(lines[i].replace(/^\s*[-*+]\s+/, "")));
        i += 1;
      }
      blocks.push({ kind: "ul", items });
      continue;
    }

    // 有序列表
    const olFirst = /^\s*(\d+)\.\s+(.+)$/.exec(line);
    if (olFirst) {
      const start = Math.max(1, Number(olFirst[1]) || 1);
      const items: InlineNode[][] = [];
      while (i < lines.length) {
        const m = /^\s*\d+\.\s+(.+)$/.exec(lines[i]);
        if (!m) break;
        items.push(parseInline(m[1]));
        i += 1;
      }
      blocks.push({ kind: "ol", start, items });
      continue;
    }

    // 普通段落
    const pLines: InlineNode[][] = [];
    while (i < lines.length) {
      if (pLines.length > 0 && isBlockStarter(lines[i], lines[i + 1])) break;
      pLines.push(parseInline(lines[i]));
      i += 1;
    }
    blocks.push({ kind: "paragraph", lines: pLines });
  }

  return blocks;
}

const blocks = computed(() => parseMarkdown(props.content || ""));

const CODE_COLLAPSE_THRESHOLD = 28;
const CODE_COLLAPSE_PREVIEW = 18;
const lineNumToggleMap = reactive<Record<number, boolean>>({});
const expandedCodeMap = reactive<Record<number, boolean>>({});

function countCodeLines(code: string): number {
  if (!code) return 0;
  return code.replace(/\r\n?/g, "\n").split("\n").length;
}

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
      <!-- 旗舰深色语法着色代码块（含规范语言徽标、行数统计、防复制行号开关与超长折叠） -->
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
              {{ countCodeLines(blk.code) }} 行
            </span>
          </div>
          <div class="flex items-center gap-1.5">
            <button
              type="button"
              :title="isLineNumbersShown(idx, countCodeLines(blk.code)) ? '隐藏左侧行号' : '显示左侧行号（复制时不带行号）'"
              class="inline-flex items-center gap-1 rounded-md border px-1.5 py-0.5 text-[10px] transition"
              :class="
                isLineNumbersShown(idx, countCodeLines(blk.code))
                  ? 'border-sky-500/45 bg-sky-500/15 text-sky-300'
                  : 'border-slate-700/80 bg-slate-800/80 text-slate-400 hover:text-slate-200'
              "
              @click="toggleLineNumbers(idx, countCodeLines(blk.code))"
            >
              <ListOrdered class="h-2.5 w-2.5" />
              行号
            </button>
            <button
              v-if="countCodeLines(blk.code) > CODE_COLLAPSE_THRESHOLD"
              type="button"
              class="inline-flex items-center gap-0.5 rounded-md border border-slate-700/80 bg-slate-800/80 px-1.5 py-0.5 text-[10px] text-slate-300 transition hover:border-sky-500/45 hover:text-white"
              @click="toggleCodeExpand(idx)"
            >
              <ChevronDown v-if="isCodeCollapsed(idx, countCodeLines(blk.code))" class="h-3 w-3" />
              <ChevronUp v-else class="h-3 w-3" />
              {{ isCodeCollapsed(idx, countCodeLines(blk.code)) ? "展开全部" : "收起" }}
            </button>
            <CopyButton :text="blk.code" label="复制" toast-target="代码块" variant="dark" size="xs" />
          </div>
        </div>
        <div class="overflow-x-auto px-3 py-2.5">
          <HighlightedCodeBlock
            :code="blk.code"
            :lang="blk.lang"
            :show-line-numbers="isLineNumbersShown(idx, countCodeLines(blk.code))"
            :max-lines="isCodeCollapsed(idx, countCodeLines(blk.code)) ? CODE_COLLAPSE_PREVIEW : 0"
          />
        </div>
        <button
          v-if="isCodeCollapsed(idx, countCodeLines(blk.code))"
          type="button"
          class="flex w-full items-center justify-center gap-1 border-t border-slate-800/80 bg-slate-900/80 py-1.5 text-[11px] font-medium text-sky-300 transition hover:bg-slate-800/90 hover:text-sky-200"
          @click="toggleCodeExpand(idx)"
        >
          <ChevronDown class="h-3.5 w-3.5" />
          展开剩余 {{ countCodeLines(blk.code) - CODE_COLLAPSE_PREVIEW }} 行代码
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
        <template v-for="(n, ni) in blk.nodes" :key="ni">
          <code v-if="n.kind === 'code'" class="rounded border border-nexus-border/70 bg-nexus-surface px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400">{{ n.text }}</code>
          <strong v-else-if="n.kind === 'strong'" class="font-semibold">{{ n.text }}</strong>
          <em v-else-if="n.kind === 'em'" class="italic">{{ n.text }}</em>
          <del v-else-if="n.kind === 'del'" class="line-through opacity-75">{{ n.text }}</del>
          <a v-else-if="n.kind === 'link'" :href="n.href" target="_blank" rel="noopener noreferrer" class="text-sky-600 underline hover:text-sky-500 dark:text-sky-400">{{ n.text }}</a>
          <template v-else>{{ n.text }}</template>
        </template>
      </h4>

      <!-- 分割线 -->
      <hr v-else-if="blk.kind === 'hr'" class="my-2 border-nexus-border/80" />

      <!-- 引用块 -->
      <blockquote
        v-else-if="blk.kind === 'blockquote'"
        class="space-y-1 rounded-r-xl border-l-[3px] border-sky-500/75 bg-nexus-surface/80 px-3 py-2 text-[11px] text-nexus-muted"
      >
        <div v-for="(lineNodes, li) in blk.lines" :key="li">
          <template v-for="(n, ni) in lineNodes" :key="ni">
            <code v-if="n.kind === 'code'" class="rounded bg-nexus-elevated px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400">{{ n.text }}</code>
            <strong v-else-if="n.kind === 'strong'" class="font-semibold text-nexus-text">{{ n.text }}</strong>
            <em v-else-if="n.kind === 'em'" class="italic">{{ n.text }}</em>
            <del v-else-if="n.kind === 'del'" class="line-through opacity-75">{{ n.text }}</del>
            <a v-else-if="n.kind === 'link'" :href="n.href" target="_blank" rel="noopener noreferrer" class="text-sky-600 underline hover:text-sky-500 dark:text-sky-400">{{ n.text }}</a>
            <template v-else>{{ n.text }}</template>
          </template>
        </div>
      </blockquote>

      <!-- 无序列表 -->
      <ul v-else-if="blk.kind === 'ul'" class="list-disc space-y-1 pl-5">
        <li v-for="(itemNodes, ii) in blk.items" :key="ii">
          <template v-for="(n, ni) in itemNodes" :key="ni">
            <code v-if="n.kind === 'code'" class="rounded bg-nexus-surface px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400">{{ n.text }}</code>
            <strong v-else-if="n.kind === 'strong'" class="font-semibold text-nexus-text">{{ n.text }}</strong>
            <em v-else-if="n.kind === 'em'" class="italic">{{ n.text }}</em>
            <del v-else-if="n.kind === 'del'" class="line-through opacity-75">{{ n.text }}</del>
            <a v-else-if="n.kind === 'link'" :href="n.href" target="_blank" rel="noopener noreferrer" class="text-sky-600 underline hover:text-sky-500 dark:text-sky-400">{{ n.text }}</a>
            <template v-else>{{ n.text }}</template>
          </template>
        </li>
      </ul>

      <!-- 有序列表 -->
      <ol v-else-if="blk.kind === 'ol'" :start="blk.start" class="list-decimal space-y-1 pl-5">
        <li v-for="(itemNodes, ii) in blk.items" :key="ii">
          <template v-for="(n, ni) in itemNodes" :key="ni">
            <code v-if="n.kind === 'code'" class="rounded bg-nexus-surface px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400">{{ n.text }}</code>
            <strong v-else-if="n.kind === 'strong'" class="font-semibold text-nexus-text">{{ n.text }}</strong>
            <em v-else-if="n.kind === 'em'" class="italic">{{ n.text }}</em>
            <del v-else-if="n.kind === 'del'" class="line-through opacity-75">{{ n.text }}</del>
            <a v-else-if="n.kind === 'link'" :href="n.href" target="_blank" rel="noopener noreferrer" class="text-sky-600 underline hover:text-sky-500 dark:text-sky-400">{{ n.text }}</a>
            <template v-else>{{ n.text }}</template>
          </template>
        </li>
      </ol>

      <!-- 表格（带温和斑马纹与表头微光） -->
      <div v-else-if="blk.kind === 'table'" class="overflow-x-auto rounded-xl border border-nexus-border">
        <table class="w-full text-left text-[11px]">
          <thead class="border-b border-nexus-border bg-nexus-surface/90 text-nexus-muted">
            <tr>
              <th v-for="(hNodes, hi) in blk.headers" :key="hi" class="whitespace-nowrap px-2.5 py-2 font-semibold">
                <template v-for="(n, ni) in hNodes" :key="ni">
                  <code v-if="n.kind === 'code'" class="rounded border border-nexus-border/70 bg-nexus-elevated px-1 font-mono text-[10px]">{{ n.text }}</code>
                  <strong v-else-if="n.kind === 'strong'">{{ n.text }}</strong>
                  <template v-else>{{ n.text }}</template>
                </template>
              </th>
            </tr>
          </thead>
          <tbody class="divide-y divide-nexus-border/70">
            <tr v-for="(row, ri) in blk.rows" :key="ri" class="even:bg-nexus-surface/40 hover:bg-sky-500/5">
              <td v-for="(cellNodes, ci) in row" :key="ci" class="px-2.5 py-1.5 align-top">
                <template v-for="(n, ni) in cellNodes" :key="ni">
                  <code v-if="n.kind === 'code'" class="rounded border border-nexus-border/70 bg-nexus-surface px-1 py-0.5 font-mono text-[10px] text-sky-600 dark:text-sky-400">{{ n.text }}</code>
                  <strong v-else-if="n.kind === 'strong'" class="font-semibold text-nexus-text">{{ n.text }}</strong>
                  <em v-else-if="n.kind === 'em'" class="italic">{{ n.text }}</em>
                  <a v-else-if="n.kind === 'link'" :href="n.href" target="_blank" rel="noopener noreferrer" class="text-sky-600 underline dark:text-sky-400">{{ n.text }}</a>
                  <template v-else>{{ n.text }}</template>
                </template>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <!-- 普通段落 -->
      <p v-else class="m-0 whitespace-pre-wrap">
        <template v-for="(lineNodes, li) in blk.lines" :key="li">
          <br v-if="li > 0" />
          <template v-for="(n, ni) in lineNodes" :key="ni">
            <code
              v-if="n.kind === 'code'"
              class="rounded border border-nexus-border/70 bg-nexus-surface px-1 py-0.5 font-mono text-[11px] text-sky-600 dark:text-sky-400"
            >{{ n.text }}</code>
            <strong v-else-if="n.kind === 'strong'" class="font-semibold text-nexus-text">{{ n.text }}</strong>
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
      </p>
    </template>
  </div>
</template>
